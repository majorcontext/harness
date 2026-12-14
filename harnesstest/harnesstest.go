// Package harnesstest provides scripted Anthropic Messages, OpenAI
// chat-completions, and OpenAI Responses servers for tests.
package harnesstest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.majorcontext.com/harness/internal/prompt"
)

// Step is one scripted reply and the requests it answers.
type Step struct {
	Name   string  // key for Release; names the step in failure messages
	Match  Matcher // nil matches every request
	Reply  Reply
	Repeat bool // stays available after it matches, and may go unused
}

// Reply is what the server sends when a Step matches.
type Reply struct {
	// TextChunkRunes splits Anthropic text into deltas of at most this many runes. Zero sends one delta.
	TextChunkRunes int
	Text           string
	ToolCalls      []ToolCall // emitted as tool_use blocks after Text
	// TruncateToolStart ends the Anthropic stream after the first tool block starts.
	TruncateToolStart bool
	// TextAfterTools emits a text block after the tool calls on the Anthropic wire.
	TextAfterTools string
	// Calls, when set, replaces ToolCalls with the calls that it returns for
	// the request, so a reply can name an ID that only the conversation holds.
	Calls      func(Request) []ToolCall
	StopReason string // default "end_turn", or "tool_use" when ToolCalls is set; "max_tokens" ends the turn at the output limit
	Usage      Usage  // default {Input: 5, Output: 3}; Input past a context-window threshold triggers auto-compaction
	HTTPStatus int    // non-zero: reply with this status and an Anthropic error body
	// ErrorMessage is the message of the error body of an HTTPStatus reply.
	// The default is "harnesstest: scripted error".
	ErrorMessage string
	// ErrorBody, when set, is the exact HTTP error response body.
	ErrorBody *string
	// RetryAfter is the Retry-After header value of an HTTPStatus reply.
	RetryAfter string
	// Hangup closes the connection with no response. It sets no status. The websocket transport of the Responses server ignores it.
	Hangup bool
	// Tail is text that the Anthropic and chat-completions servers stream as a second text delta
	// after Text, and after Release when Block is set.
	Tail string
	// TailBlock makes the reply wait after Tail for Release of the step name plus ":tail".
	TailBlock bool
	// Block waits for Release or client cancel: after the first content delta on the Anthropic and chat servers, after
	// response.created on the Responses server. A Repeat step blocks only until its first Release.
	Block bool
	// EndBlock makes the Anthropic server wait, after it streams every content block, for Release of the step name plus ":end"
	// before it sends the end of the message.
	EndBlock bool
	// Reasoning is streamed before Text: as reasoning_content deltas by the
	// chat-completions server (NewChat), and as a signed thinking block by the
	// Anthropic server.
	Reasoning string
	// StreamError is a JSON error object that the chat-completions server sends as a data frame after Reasoning. The
	// stream then ends with no [DONE], as a gateway ends it.
	StreamError string
	// ErrorCode is the error.code of an HTTPStatus reply, for example
	// "context_length_exceeded". The chat and Responses servers send it.
	ErrorCode string
	// WebSearch is a search that the provider runs inside the model call. The
	// Anthropic and Responses servers stream it before Text, and Text cites each
	// source of the search. The chat-completions server has no search.
	WebSearch *WebSearch
}

// WebSearch is a server-side web search in a Reply.
type WebSearch struct {
	ID      string // the call ID; default "srvtoolu_1" on the Anthropic wire, "ws_1" on the Responses wire
	Query   string
	Sources []Source
	// Error is the error code of a failed search. Only the Anthropic server sends it.
	Error string
	// StepInput is the input tokens of the search steps. The usage of message_delta counts them with the prompt, as the real API does. Only the Anthropic server sends it.
	StepInput int
	// Pending streams the search call and no result, as a paused response ends. Only the Anthropic server sends it.
	Pending bool
}

// Source is a page that a WebSearch found and the reply cites.
type Source struct{ Title, URL string }

// ContextOverflowMessage is the error message Anthropic sends for a prompt
// over the context window. Use it as Reply.ErrorMessage with HTTPStatus 400.
const ContextOverflowMessage = "prompt is too long: 205102 tokens > 200000 maximum"

// ToolCall is a tool_use block in a Reply.
type ToolCall struct {
	ID, Name string
	Input    map[string]any
	RawInput string
}

// Usage is the token usage a Reply reports. Cached is the part of Input that the
// provider read from its prompt cache; only the chat wire reports it.
type Usage struct{ Input, Output, Cached int }

// ToolSpec is the description and the JSON schema of one tool in a request.
type ToolSpec struct {
	Description string
	InputSchema json.RawMessage
}

// Request is a decoded model request.
type Request struct {
	System         string
	Model          string
	MaxTokens      int // the response cap; 0 when the request sends none
	ThinkingType   string
	ThinkingBudget int
	// Effort is the output_config effort. Only the Anthropic wire fills it.
	Effort      string
	ServiceTier string
	// Temperature and TopP are nil when the request sends none. Only the Anthropic wire fills them.
	Temperature, TopP *float64
	Messages          []Message
	// CacheBreakpoints holds the cache_control markers in wire order. Only the Anthropic wire fills it.
	CacheBreakpoints []CacheBreakpoint
	Tools            []string // sorted names
	// DeferredTools are the sorted names of the tools that carry defer_loading. Only the Anthropic wire fills it.
	DeferredTools []string
	// ToolSpecs holds the description and the input schema of each tool by name. Only the Anthropic wire fills it.
	ToolSpecs map[string]ToolSpec
	// Header holds the HTTP request headers. Only NewChat and NewAnthropic fill it.
	Header http.Header
	// raw is the body of the request, after the removal of any content encoding. RawRequests reads it.
	raw []byte
	// Chat-completions requests only.
	ReasoningEffort string // top-level reasoning_effort
	User            string // top-level user
	PromptCacheKey  string // top-level prompt_cache_key
}

// CacheBreakpoint is the place of one cache_control marker: Message indexes Request.Messages, or is -1 for the system prompt, and Block indexes the content blocks.
type CacheBreakpoint struct{ Message, Block int }

// Message is one conversation turn in a Request.
type Message struct {
	Role  string
	Parts []Part
}

// Part is one content block of a Message.
type Part struct {
	Kind      string // "text" | "thinking" | "tool_use" | "tool_result" | "web_search" (Text is the query) | "web_search_result" (Text is the source URLs) | "image" | "document" (Text is its URL or data URI)
	Text      string
	ToolName  string
	ToolInput map[string]any
	ToolUseID string
	// Signature is the signature of a thinking block.
	Signature string
	IsError   bool
	// Images holds the data URI of each image block inside a tool_result.
	Images []string
}

// LastUserText is the text of the last user message that has a text part.
// A message made only of engine context does not count: the chat wire sends
// it as its own user message, where the Anthropic wire folds it into the
// previous one.
func (r Request) LastUserText() string {
	for i := len(r.Messages) - 1; i >= 0; i-- {
		if r.Messages[i].Role != "user" {
			continue
		}
		var texts []string
		engineOnly := true
		for _, p := range r.Messages[i].Parts {
			if p.Kind == "text" {
				texts = append(texts, p.Text)
				engineOnly = engineOnly && strings.HasPrefix(p.Text, prompt.EngineContextOpenTag)
			}
		}
		if len(texts) > 0 && !engineOnly {
			return strings.Join(texts, "\n")
		}
	}
	return ""
}

// codec is the wire format of a Server.
type codec struct {
	decode     func(body []byte, h http.Header) (Request, error)
	stream     func(s *Server, w http.ResponseWriter, r *http.Request, n int, name string, rep Reply)
	writeError func(w http.ResponseWriter, status int, msg string)
	replyError func(w http.ResponseWriter, rep Reply)
	// pathSuffix, when set, is the end of the only path the server answers.
	pathSuffix string
}

var anthropicCodec = codec{
	decode: func(body []byte, h http.Header) (Request, error) {
		req, err := decodeRequest(body)
		req.Header = h.Clone()
		if err == nil {
			err = checkToolChanges(req)
		}
		return req, err
	},
	stream: (*Server).stream, writeError: writeError, replyError: writeReplyError,
}

func (s *Server) wire() codec {
	if s.codec == nil {
		return anthropicCodec
	}
	return *s.codec
}

// Server is a scripted model server.
type Server struct {
	codec   *codec // nil speaks the Anthropic wire
	srv     *httptest.Server
	closing chan struct{}
	inj     *injectedState // non-nil: the server is a credential-injecting server

	selMu     sync.Mutex // serializes step selection; held while Match runs, never with mu
	mu        sync.Mutex
	steps     []Step
	consumed  []bool
	requests  []Request
	unmatched []Request
	undecoded []string
	releases  map[string]chan struct{}
	blocked   map[string]chan struct{}
	canceled  map[string]chan struct{}
	arrived   chan struct{} // closed and replaced when a request is recorded
}

func newServer(steps []Step) *Server {
	steps = append([]Step(nil), steps...)
	for i := range steps {
		if steps[i].Match == nil {
			steps[i].Match = func(Request) bool { return true }
		}
	}
	return &Server{
		closing:  make(chan struct{}),
		steps:    steps,
		consumed: make([]bool, len(steps)),
		releases: map[string]chan struct{}{},
		blocked:  map[string]chan struct{}{},
		canceled: map[string]chan struct{}{},
		arrived:  make(chan struct{}),
	}
}

// NewAnthropic starts a Server that answers each request with the first step, in
// declaration order, that has not been consumed and whose Match accepts it.
// A step without Repeat is consumed when it matches.
//
// A request that no step matches gets HTTP 500. A request whose body does
// not decode gets HTTP 400. At cleanup NewAnthropic fails t for each such
// request and for each non-Repeat step that never matched, unless t has
// already failed.
func NewAnthropic(t testing.TB, steps ...Step) *Server {
	t.Helper()
	return start(t, anthropicCodec, steps)
}

func start(t testing.TB, c codec, steps []Step) *Server {
	t.Helper()
	s := newServer(steps)
	s.codec = &c
	s.srv = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(func() {
		close(s.closing)
		s.srv.Close()
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, msg := range s.undecoded {
			t.Errorf("harnesstest: undecodable request body: %s", msg)
		}
		if !t.Failed() {
			for i, st := range s.steps {
				if !st.Repeat && !s.consumed[i] {
					t.Errorf("harnesstest: step %d %q never matched a request", i, st.Name)
				}
			}
		}
		for _, r := range s.unmatched {
			sys := r.System
			if len(sys) > 80 {
				sys = sys[:80]
			}
			t.Errorf("harnesstest: no step matched request: last user text %q, system prefix %q", r.LastUserText(), sys)
		}
	})
	return s
}

// URL is the base URL of the server.
func (s *Server) URL() string { return s.srv.URL }

// Requests returns a copy of every request received so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := append([]Request(nil), s.requests...)
	for i := range out {
		out[i].raw = nil
	}
	return out
}

// RawRequests returns the body of each request, in arrival order, after the removal of any content encoding.
func (s *Server) RawRequests() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]byte, len(s.requests))
	for i, r := range s.requests {
		out[i] = r.raw
	}
	return out
}

// Release lets the named Block step finish. A Release before the request arrives still counts.
func (s *Server) Release(stepName string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	closeOnce(s.chanFor(s.releases, stepName))
}

// blockedCh is closed once a request for the named Block step is waiting.
func (s *Server) blockedCh(stepName string) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.chanFor(s.blocked, stepName)
}

// canceledCh is closed once the client has dropped a waiting request for the named Block step.
func (s *Server) canceledCh(stepName string) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.chanFor(s.canceled, stepName)
}

// AwaitCanceled reports whether the client dropped a waiting request for the
// named Block step within bound. It stays false for a request that Release
// or server close ended.
func (s *Server) AwaitCanceled(stepName string, bound time.Duration) bool {
	return s.awaitClosed(s.canceledCh(stepName), bound)
}

// AwaitBlocked reports whether a request for the named Block step is waiting
// within bound.
func (s *Server) AwaitBlocked(stepName string, bound time.Duration) bool {
	return s.awaitClosed(s.blockedCh(stepName), bound)
}

func (s *Server) awaitClosed(ch <-chan struct{}, bound time.Duration) bool {
	timer := time.NewTimer(bound)
	defer timer.Stop()
	select {
	case <-ch:
		return true
	case <-timer.C:
		return false
	case <-s.closing:
		return false
	}
}

func closeOnce(ch chan struct{}) {
	select {
	case <-ch:
	default:
		close(ch)
	}
}

// AwaitRequests reports whether the server has received at least n requests
// within bound. It reads the recorded total, so it does not depend on the
// order in which concurrent handlers finish.
func (s *Server) AwaitRequests(n int, bound time.Duration) bool {
	timer := time.NewTimer(bound)
	defer timer.Stop()
	for {
		s.mu.Lock()
		got, arrived := len(s.requests), s.arrived
		s.mu.Unlock()
		if got >= n {
			return true
		}
		select {
		case <-arrived:
		case <-timer.C:
			return false
		case <-s.closing:
			return false
		}
	}
}

func (s *Server) chanFor(m map[string]chan struct{}, name string) chan struct{} {
	ch, ok := m[name]
	if !ok {
		ch = make(chan struct{})
		m[name] = ch
	}
	return ch
}

func (s *Server) block(ctx context.Context, name string) bool {
	s.mu.Lock()
	release := s.chanFor(s.releases, name)
	closeOnce(s.chanFor(s.blocked, name))
	s.mu.Unlock()
	select {
	case <-release:
		return true
	case <-ctx.Done():
		s.mu.Lock()
		closeOnce(s.chanFor(s.canceled, name))
		s.mu.Unlock()
	case <-s.closing:
	}
	return false
}

func (s *Server) selectStep(req Request) int {
	s.selMu.Lock()
	defer s.selMu.Unlock()
	s.mu.Lock()
	var candidates []int
	for i := range s.steps {
		if !s.consumed[i] {
			candidates = append(candidates, i)
		}
	}
	s.mu.Unlock()
	for _, i := range candidates {
		if !s.steps[i].Match(req) {
			continue
		}
		s.mu.Lock()
		ok := !s.consumed[i]
		s.consumed[i] = !s.steps[i].Repeat
		s.mu.Unlock()
		if ok {
			return i
		}
	}
	return -1
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	if s.inj != nil && s.injectedServe(w, r) {
		return
	}
	if suffix := s.wire().pathSuffix; suffix != "" && !strings.HasSuffix(r.URL.Path, suffix) {
		s.mu.Lock()
		s.undecoded = append(s.undecoded, fmt.Sprintf("request path %q does not end in %q", r.URL.Path, suffix))
		s.mu.Unlock()
		s.wire().writeError(w, http.StatusNotFound, "harnesstest: unknown path")
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		s.wire().writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req, err := s.wire().decode(body, r.Header)
	req.raw = body
	if err != nil {
		s.mu.Lock()
		s.undecoded = append(s.undecoded, fmt.Sprintf("%v (body prefix %q)", err, body[:min(len(body), 80)]))
		s.mu.Unlock()
		s.wire().writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.mu.Lock()
	s.requests = append(s.requests, req)
	n := len(s.requests)
	close(s.arrived)
	s.arrived = make(chan struct{})
	s.mu.Unlock()

	matched := s.selectStep(req)

	s.mu.Lock()
	var step Step
	if matched < 0 {
		s.unmatched = append(s.unmatched, req)
	} else {
		step = s.steps[matched]
	}
	s.mu.Unlock()

	switch {
	case matched < 0:
		s.wire().writeError(w, http.StatusInternalServerError, "harnesstest: no step matched")
	case step.Reply.Hangup:
		panic(http.ErrAbortHandler)
	case step.Reply.HTTPStatus != 0:
		s.wire().replyError(w, step.Reply)
	default:
		if step.Reply.Calls != nil {
			step.Reply.ToolCalls = step.Reply.Calls(req)
		}
		s.wire().stream(s, w, r, n, step.Name, step.Reply)
	}
}
