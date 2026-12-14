// Package openaicompat is a generic provider adapter for the OpenAI
// chat-completions wire format spoken by OpenRouter, Ollama, vLLM, and
// similar deployments — not OpenAI's own Responses API, which
// internal/provider/openai implements.
//
// Family (the ModelRef.Provider value and ProviderData tag) is configurable
// because many unrelated deployments speak this same wire, each under its
// own provider family name in config.
package openaicompat

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"go.majorcontext.com/harness/internal/message"
	"go.majorcontext.com/harness/internal/modelref"
	"go.majorcontext.com/harness/internal/provider"
)

// Client is a provider.Provider for OpenAI-compatible chat-completions
// endpoints. The zero value plus Family, APIKey, and BaseURL is usable;
// nothing touches the network until Stream.
type Client struct {
	// Family is the provider family key: it becomes ModelRef.Provider and
	// the ProviderData tag this adapter reads. It is configurable (rather
	// than a package constant, as in internal/provider/openai and
	// internal/provider/anthropic) because many distinct deployments — OpenRouter,
	// Ollama, vLLM, and others — all speak this same wire under their own
	// family name.
	Family string
	// APIKey may be empty when HTTPClient sets the credentials.
	APIKey string
	// NoKeyReason says why APIKey is empty. The error of an empty APIKey names it.
	NoKeyReason string
	// NoKey says that an empty APIKey is no error: the entry is keyless or its headers carry the credential.
	NoKey bool
	// BaseURL is the API root; the client POSTs to BaseURL+"/chat/completions".
	BaseURL string
	// HTTPClient defaults to http.DefaultClient.
	HTTPClient *http.Client
	// ExtraHeaders are sent verbatim on every request, e.g. OpenRouter's
	// HTTP-Referer and X-Title attribution headers.
	ExtraHeaders map[string]string
	// NoPromptCacheKey omits the top-level prompt_cache_key field. The
	// default (false) sends it, set from Request.SessionKey, because it is
	// the cache-affinity hint an OpenAI-shaped upstream behind a gateway
	// reads. Set it for a strict upstream that rejects an unknown top-level
	// parameter. It suppresses that ONE field: "user" keeps carrying the
	// session key either way.
	NoPromptCacheKey bool
	RequestRetries   int // see provider.Do
}

// transcodeOptions renders this client's wire choices for the transcoder.
func (c *Client) transcodeOptions() transcodeOptions {
	return transcodeOptions{noPromptCacheKey: c.NoPromptCacheKey}
}

func (c *Client) Name() string { return c.Family }

func (c *Client) Stream(ctx context.Context, req *provider.Request) (provider.Stream, error) {
	if c.Family == "" {
		return nil, fmt.Errorf("openaicompat: no Family configured")
	}
	if c.APIKey == "" && c.HTTPClient == nil && !c.NoKey {
		return nil, provider.NoKeyError("openaicompat("+c.Family+")", c.NoKeyReason)
	}
	wire, err := transcodeRequestOpts(req, c.Family, c.transcodeOptions())
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(wire)
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if c.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	for k, v := range c.ExtraHeaders {
		httpReq.Header.Set(k, v)
	}

	hc := c.HTTPClient
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := provider.Do(ctx, hc, httpReq, c.RequestRetries)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, apiError(c.Family, resp)
	}
	return &stream{
		requestID:       requestID(resp.Header),
		body:            resp.Body,
		r:               bufio.NewReader(resp.Body),
		model:           req.Model,
		family:          c.Family,
		requestMetadata: measureBody(body, wire.MaxTokens),
	}, nil
}

// measureBody sizes the parts of a serialized request body of maxTokens output tokens.
// The system messages are the instructions and the other messages are the history.
func measureBody(body []byte, maxTokens int) *provider.RequestMetadata {
	parts := provider.BodyParts(body)
	md := &provider.RequestMetadata{RequestBytes: len(body), MaxOutputTokens: maxTokens, ToolsBytes: len(parts["tools"])}
	var messages []json.RawMessage
	_ = json.Unmarshal(parts["messages"], &messages)
	for _, m := range messages {
		if bytes.HasPrefix(m, []byte(`{"role":"system"`)) {
			md.InstructionsBytes += len(m)
		} else {
			md.HistoryBytes += len(m)
		}
	}
	return md
}

// requestID is the id that the upstream or the gateway gave the request.
func requestID(h http.Header) string {
	return cmp.Or(h.Get("X-Request-Id"), h.Get("X-Bifrost-Request-Id"))
}

// wireCode renders a wire error code, a string or a number, as text.
func wireCode(raw json.RawMessage) string {
	var code string
	if json.Unmarshal(raw, &code) == nil {
		return code
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	return ""
}

func apiError(family string, resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var body struct {
		Error struct {
			Message string          `json:"message"`
			Type    string          `json:"type"`
			Code    json.RawMessage `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &body) != nil {
		body.Error.Message = ""
	}
	code := wireCode(body.Error.Code)
	return provider.MarkWire(apiErrorOf(family, resp, raw, body.Error.Message, body.Error.Type, code), body.Error.Type, code, requestID(resp.Header))
}

func apiErrorOf(family string, resp *http.Response, raw []byte, message, typ, code string) error {
	var err error
	if message != "" {
		msg := fmt.Sprintf("openaicompat(%s): %s (%s, HTTP %d)", family, message, typ, resp.StatusCode)
		// Context overflow is deterministic and disjoint from the retryable
		// statuses below — classify it first so it never reaches the
		// retryable mark.
		if promptTokens, limit, ok := parseContextOverflow(resp.StatusCode, code, message); ok {
			return &provider.Error{
				Kind:         provider.ErrKindContextOverflow,
				Raw:          msg,
				PromptTokens: promptTokens,
				TokenLimit:   limit,
			}
		}
		err = errors.New(msg)
	} else {
		err = provider.HTTPError(fmt.Sprintf("openaicompat(%s)", family), resp.StatusCode, raw)
	}
	if class, ok := classifyStatus(resp.StatusCode); ok {
		return provider.MarkRetryableHTTP(err, class, resp)
	}
	return err
}

// classifyStatus classifies an HTTP response status into a
// provider.RetryableClass (see GitHub issue #61): 429 is a rate limit, any
// other 5xx is a generic server error — both transient provider weather
// worth the goal loop's long backoff. Every other status
// (400s, auth) reports ok=false and stays a deterministic, fail-fast error
// exactly as before. Unlike internal/provider/anthropic, this generic wire has no
// dedicated "overloaded" status distinct from a plain 5xx.
func classifyStatus(status int) (provider.RetryableClass, bool) {
	switch {
	case status == http.StatusTooManyRequests:
		return provider.RetryableRateLimited, true
	case status == 529:
		// Not a registered status, but OpenRouter proxies Anthropic's 529
		// overload responses through verbatim — classify it the same way
		// the anthropic adapter does rather than as a generic 5xx.
		return provider.RetryableOverloaded, true
	case status >= 500 && status <= 599:
		return provider.RetryableServerError, true
	default:
		return "", false
	}
}

// classifyWireCode classifies a mid-stream error "code", which is an int
// HTTP status on some wires (OpenRouter) and a string constant on others
// (OpenAI: "rate_limit_exceeded", "server_error"). Unknown or null codes
// classify as nothing — the error still surfaces, just without a
// retryable mark.
func classifyWireCode(raw json.RawMessage) (provider.RetryableClass, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", false
	}
	var status int
	if err := json.Unmarshal(raw, &status); err == nil {
		return classifyStatus(status)
	}
	var code string
	if err := json.Unmarshal(raw, &code); err == nil {
		switch code {
		case "rate_limit_exceeded", "rate_limited":
			return provider.RetryableRateLimited, true
		case "server_error", "internal_server_error":
			return provider.RetryableServerError, true
		case "overloaded", "overloaded_error":
			return provider.RetryableOverloaded, true
		}
	}
	return "", false
}

// contextLimitPattern and contextResultPattern extract the model's input
// limit and the request's actual size from OpenAI's context-overflow
// message text, e.g. "This model's maximum context length is 8192 tokens.
// However, your messages resulted in 10191 tokens." Used both to enrich the
// structural (code-based) classification below with token counts, and as
// the sole classifier for compat deployments (self-hosted vLLM/Ollama/etc.)
// that emit this same wording but omit the "code" field OpenAI itself sets
// — the message-matching fallback the adapter (never the runtime) tolerates.
var (
	contextLimitPattern  = regexp.MustCompile(`maximum context length is (\d+) tokens`)
	contextResultPattern = regexp.MustCompile(`resulted in (\d+) tokens`)
)

// parseContextOverflow classifies an OpenAI-compatible error as a context/
// prompt overflow. It prefers the structural signal the OpenAI API
// contract guarantees — code == "context_length_exceeded" on a 400 — over
// any message inspection; when that structural signal is present but the
// token counts can't be parsed from the message (a wording OpenAI hasn't
// used yet), it still classifies, just without PromptTokens/TokenLimit
// detail. Only when the structural signal is ABSENT does it fall back to
// message-matching the same wording other compat deployments echo,
// tolerated here inside the adapter per provider.Error's doc comment.
func parseContextOverflow(status int, code, message string) (promptTokens, limit int, ok bool) {
	if status != http.StatusBadRequest {
		return 0, 0, false
	}
	structural := code == "context_length_exceeded"
	limitMatch := contextLimitPattern.FindStringSubmatch(message)
	resultMatch := contextResultPattern.FindStringSubmatch(message)
	if !structural && (limitMatch == nil || resultMatch == nil) {
		return 0, 0, false
	}
	if limitMatch != nil {
		limit, _ = strconv.Atoi(limitMatch[1])
	}
	if resultMatch != nil {
		promptTokens, _ = strconv.Atoi(resultMatch[1])
	}
	return promptTokens, limit, true
}

// assembledToolCall accumulates one tool_calls fragment stream, keyed by its
// wire "index".
type assembledToolCall struct {
	id   string
	name string
	args bytes.Buffer
}

func (tc *assembledToolCall) toolCall() *message.ToolCall {
	args := tc.args.Bytes()
	if len(args) == 0 {
		args = []byte(`{}`)
	}
	return &message.ToolCall{
		CallID:    tc.id,
		Name:      tc.name,
		Arguments: json.RawMessage(bytes.Clone(args)),
	}
}

// stream implements provider.Stream over the chat-completions SSE protocol:
// lines "data: {json}" terminated by a final "data: [DONE]". It forwards
// deltas as they arrive and assembles the canonical assistant message,
// delivered with EventDone once [DONE] is seen (or once usage/finish_reason
// close the response out).
type stream struct {
	// requestID is the id that the upstream gave the request, or "".
	requestID string
	body      io.Closer
	r         *bufio.Reader
	model     modelref.ModelRef
	family    string
	// requestMetadata holds the sizes of the request of the call.
	requestMetadata *provider.RequestMetadata

	id        string
	createdAt time.Time
	text      bytes.Buffer
	// reasoningText accumulates reasoning deltas into a Reasoning part,
	// from whichever encoding a chunk carries: reasoning_details
	// (structured), reasoning_content, or reasoning. Compat endpoints carry
	// no signed/opaque reasoning payload the way Anthropic's thinking
	// blocks or OpenAI Responses' encrypted reasoning items do, so this
	// part never gets a ProviderData entry — there is no reasoning replay
	// on this wire, ever.
	reasoningText bytes.Buffer
	haveReasoning bool
	haveText      bool

	toolOrder []int
	toolCalls map[int]*assembledToolCall
	emitted   bool // tool call events already queued

	usage      provider.Usage
	haveUsage  bool
	rawUsage   provider.RawUsage
	stopReason provider.StopReason
	haveFinish bool

	queue []provider.Event
	done  bool
}

func (s *stream) Close() error { return s.body.Close() }

func (s *stream) Next() (provider.Event, error) {
	for {
		if len(s.queue) > 0 {
			ev := s.queue[0]
			s.queue = s.queue[1:]
			return ev, nil
		}
		if s.done {
			return provider.Event{}, io.EOF
		}
		line, err := s.readDataLine()
		if err != nil {
			// Reaching this read at all means the [DONE] sentinel has not
			// been seen (s.done, checked above, would have returned the
			// normal end-of-iteration io.EOF) — so any read failure here
			// is the stream dying mid-response: transient, classified
			// retryable.
			return provider.Event{}, provider.MarkWire(provider.MarkStreamTruncated(err), "", "", s.requestID)
		}
		if line == nil {
			// readDataLine's comment marker: a keepalive heartbeat, wire
			// activity with no payload — never handed to handle.
			return provider.Event{Type: provider.EventActivity, Keepalive: true}, nil
		}
		if err := s.handle(line); err != nil {
			return provider.Event{}, provider.MarkWire(err, "", "", s.requestID)
		}
		if len(s.queue) == 0 && !s.done {
			// Handled but queued nothing consumer-visible (a chunk whose
			// only content is tool_call argument deltas, buffered until
			// the finish chunk): surface as activity so idle-watchdog
			// consumers see the wire is alive — see
			// provider.EventActivity and internal/provider/anthropic's Next.
			return provider.Event{Type: provider.EventActivity}, nil
		}
	}
}

// readDataLine reads lines until it finds a non-empty "data: ..." line,
// returning its payload. Blank lines (event separators) and any other
// field lines are skipped, per SSE.
func (s *stream) readDataLine() ([]byte, error) {
	for {
		line, err := s.r.ReadString('\n')
		if err != nil {
			// A data line whose newline never arrived is DISCARDED, per
			// the SSE spec — see internal/provider/anthropic's readSSE for why
			// handing the fragment up dodged truncation classification
			// ("bad chunk: unexpected end of JSON input", deterministic-
			// looking, from what was really a mid-flush connection cut).
			return nil, err
		}
		line = trimEOL(line)
		if payload, ok := dataPayload(line); ok {
			return payload, nil
		}
		if line != "" && line[0] == ':' {
			// Keepalive heartbeat comment — see internal/provider/anthropic's
			// readSSE. A nil payload with nil error is the comment
			// marker; Next surfaces it as EventActivity so idle
			// watchdogs see the wire is alive.
			return nil, nil
		}
		// Blank lines and non-"data:" fields ("event:", ...) are ignored:
		// this wire never sends anything but data lines in practice, but
		// skipping keeps the reader spec-compliant.
	}
}

func dataPayload(line string) ([]byte, bool) {
	if len(line) < 5 || line[:5] != "data:" {
		return nil, false
	}
	return []byte(trimSpaceLeft(line[5:])), true
}

func trimEOL(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}

func trimSpaceLeft(s string) string {
	for len(s) > 0 && s[0] == ' ' {
		s = s[1:]
	}
	return s
}

// wireChunk is one "data: {...}" SSE payload.
type wireChunk struct {
	ID string `json:"id"`
	// Error is the OpenAI-compat mid-stream error shape ({"error":{...}}
	// as an SSE data payload) — how OpenRouter and friends report a
	// failure that begins after response headers were already sent.
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		// Code is an int on some wires (OpenRouter proxies upstream HTTP
		// statuses: 429, 529, 502...) and a string on others (OpenAI's
		// "rate_limit_exceeded", "server_error"), or null — RawMessage so
		// neither shape can fail the chunk unmarshal and resurrect the
		// silent-swallow this field exists to close.
		Code json.RawMessage `json:"code"`
	} `json:"error"`
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			// Reasoning is OpenRouter's field name for the same data
			// reasoning_content carries on DeepSeek/Bifrost. A gateway sends
			// one or the other, never both, so handle both fields.
			Reasoning string `json:"reasoning"`
			// ReasoningDetails is Vertex/Gemini via Bifrost: an array of
			// {"index":0,"type":"reasoning.text","text":"..."} blocks.
			ReasoningDetails []struct {
				Text string `json:"text"`
			} `json:"reasoning_details"`
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		CompletionTokensDetails struct {
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	} `json:"usage"`
}

func (s *stream) handle(data []byte) error {
	if string(data) == "[DONE]" {
		s.finish()
		return nil
	}

	var chunk wireChunk
	if err := json.Unmarshal(data, &chunk); err != nil {
		return fmt.Errorf("openaicompat(%s): bad chunk: %w", s.family, err)
	}
	if chunk.Error != nil {
		// Never swallow a mid-stream error: before this branch existed the
		// chunk fell through the no-choices return below and the turn
		// ended silently, indistinguishable from success — so a mid-stream
		// overload never engaged the goal loop's retryable backoff.
		if string(chunk.Error.Code) == `"output_budget_exhausted"` {
			return provider.MarkPermanent(provider.MarkWire(provider.ErrOutputBudgetExhausted, chunk.Error.Type, wireCode(chunk.Error.Code), s.requestID))
		}
		err := provider.MarkWire(fmt.Errorf("openaicompat(%s): stream error: %s (type=%q code=%s)",
			s.family, chunk.Error.Message, chunk.Error.Type, chunk.Error.Code), chunk.Error.Type, wireCode(chunk.Error.Code), s.requestID)
		if class, ok := classifyWireCode(chunk.Error.Code); ok {
			return provider.MarkRetryable(err, class)
		}
		return err
	}
	if chunk.ID != "" {
		s.id = chunk.ID
		if s.createdAt.IsZero() {
			s.createdAt = time.Now().UTC()
		}
	}
	if chunk.Usage != nil {
		cached := min(max(chunk.Usage.PromptTokensDetails.CachedTokens, 0), chunk.Usage.PromptTokens)
		s.usage.InputTokens = chunk.Usage.PromptTokens - cached
		s.usage.CacheReadTokens = cached
		s.rawUsage = provider.RawUsage{Input: chunk.Usage.PromptTokens, Output: chunk.Usage.CompletionTokens, Cached: chunk.Usage.PromptTokensDetails.CachedTokens,
			Reasoning: chunk.Usage.CompletionTokensDetails.ReasoningTokens}
		s.usage.OutputTokens = chunk.Usage.CompletionTokens
		s.haveUsage = true
	}
	if len(chunk.Choices) == 0 {
		// A terminal usage chunk carries no choices.
		return nil
	}

	choice := chunk.Choices[0]
	if choice.Delta.Content != "" {
		s.haveText = true
		s.text.WriteString(choice.Delta.Content)
		s.queue = append(s.queue, provider.Event{Type: provider.EventTextDelta, Text: choice.Delta.Content, ID: s.id, CreatedAt: s.createdAt})
	}
	// A gateway carries reasoning in reasoning_content (DeepSeek/Bifrost) or
	// reasoning (OpenRouter), and Gemini via Bifrost delivers structured
	// reasoning_details. Kimi-k3 via Fireworks/Bifrost echoes the same text
	// in reasoning_content and reasoning_details at once; only a verbatim
	// repeat is deduped, and distinct texts stay additive.
	hasDetailText := false
	detailJoined := ""
	for _, rd := range choice.Delta.ReasoningDetails {
		if rd.Text != "" {
			hasDetailText = true
			s.haveReasoning = true
			s.reasoningText.WriteString(rd.Text)
			s.queue = append(s.queue, provider.Event{Type: provider.EventReasoningDelta, Text: rd.Text, ID: s.id, CreatedAt: s.createdAt})
			detailJoined += rd.Text
		}
	}
	// Structured text wins only when it repeats the alias verbatim (the
	// kimi-k3 echo shape); distinct texts from both encodings are additive.
	alias := choice.Delta.ReasoningContent
	if alias == "" {
		alias = choice.Delta.Reasoning
	}
	if hasDetailText && alias == detailJoined {
		// nothing else: the structured text repeated the alias verbatim
	} else if rc := choice.Delta.ReasoningContent; rc != "" {
		s.haveReasoning = true
		s.reasoningText.WriteString(rc)
		s.queue = append(s.queue, provider.Event{Type: provider.EventReasoningDelta, Text: rc, ID: s.id, CreatedAt: s.createdAt})
	} else if rc := choice.Delta.Reasoning; rc != "" {
		s.haveReasoning = true
		s.reasoningText.WriteString(rc)
		s.queue = append(s.queue, provider.Event{Type: provider.EventReasoningDelta, Text: rc, ID: s.id, CreatedAt: s.createdAt})
	}
	for _, tc := range choice.Delta.ToolCalls {
		if s.toolCalls == nil {
			s.toolCalls = make(map[int]*assembledToolCall)
		}
		cur, ok := s.toolCalls[tc.Index]
		if !ok {
			cur = &assembledToolCall{}
			s.toolCalls[tc.Index] = cur
			s.toolOrder = append(s.toolOrder, tc.Index)
		}
		if tc.ID != "" {
			cur.id = tc.ID
		}
		if tc.Function.Name != "" {
			cur.name = tc.Function.Name
		}
		cur.args.WriteString(tc.Function.Arguments)
	}
	if choice.FinishReason != "" {
		s.stopReason = mapFinishReason(choice.FinishReason)
		s.haveFinish = true
		s.emitToolCalls()
	}
	return nil
}

// emitToolCalls queues an EventToolCall for each accumulated tool call, in
// the order each first appeared, if not already emitted.
func (s *stream) emitToolCalls() {
	if s.emitted {
		return
	}
	s.emitted = true
	for _, idx := range s.toolOrder {
		call := s.toolCalls[idx].toolCall()
		if call.CallID != "" && call.Name != "" {
			s.queue = append(s.queue, provider.Event{Type: provider.EventToolCallStarted, ToolCall: &message.ToolCall{CallID: call.CallID, Name: call.Name}})
		}
		s.queue = append(s.queue, provider.Event{Type: provider.EventToolCall, ToolCall: call})
	}
}

// finish is called on [DONE]: it emits any tool calls a server that omitted
// finish_reason never surfaced, then queues the terminal EventDone.
func (s *stream) finish() {
	s.emitToolCalls()
	if s.createdAt.IsZero() {
		s.createdAt = time.Now().UTC()
	}
	stop := s.stopReason
	if !s.haveFinish {
		if len(s.toolOrder) > 0 {
			stop = provider.StopToolUse
		} else {
			stop = provider.StopEndTurn
		}
	}
	var md provider.RequestMetadata
	if s.requestMetadata != nil {
		md = *s.requestMetadata
	}
	md.ResponseID, md.RequestID = s.id, s.requestID
	if s.haveUsage {
		raw := s.rawUsage
		md.ProviderUsage = &raw
	}
	s.queue = append(s.queue, provider.Event{
		Type:            provider.EventDone,
		Message:         s.assemble(),
		StopReason:      stop,
		Usage:           s.usage,
		RequestMetadata: &md,
	})
	s.done = true
}

// assemble builds the canonical assistant message from accumulated state.
// Ordering mirrors the sibling adapters: reasoning, then text, then tool
// calls.
func (s *stream) assemble() *message.Message {
	msg := &message.Message{
		ID:        s.id,
		Role:      message.RoleAssistant,
		Model:     s.model,
		CreatedAt: s.createdAt,
	}
	if s.haveReasoning {
		msg.Parts = append(msg.Parts, &message.Reasoning{Text: s.reasoningText.String()})
	}
	if s.haveText {
		msg.Parts = append(msg.Parts, &message.Text{Text: s.text.String()})
	}
	for _, idx := range s.toolOrder {
		msg.Parts = append(msg.Parts, s.toolCalls[idx].toolCall())
	}
	return msg
}

func mapFinishReason(reason string) provider.StopReason {
	switch reason {
	case "stop":
		return provider.StopEndTurn
	case "tool_calls":
		return provider.StopToolUse
	case "length":
		return provider.StopMaxTokens
	case "content_filter":
		return provider.StopRefusal
	default:
		return provider.StopOther
	}
}
