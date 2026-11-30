package claudecode

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/majorcontext/harness/internal/admit"
	"github.com/majorcontext/harness/internal/provider"
	"github.com/majorcontext/harness/internal/turn"
	"github.com/majorcontext/harness/protocol"
)

// envelope is one stream-json frame of the Claude Code CLI.
type envelope struct {
	Type            string                `json:"type"`
	Subtype         string                `json:"subtype,omitempty"`
	SessionID       string                `json:"session_id,omitempty"`
	Message         json.RawMessage       `json:"message,omitempty"`
	IsError         bool                  `json:"is_error,omitempty"`
	NumTurns        *int                  `json:"num_turns,omitempty"`
	Result          string                `json:"result,omitempty"`
	Errors          []string              `json:"errors,omitempty"`
	LocalCommand    string                `json:"local_command,omitempty"`
	Usage           *usage                `json:"usage,omitempty"`
	TotalCostUSD    float64               `json:"total_cost_usd,omitempty"`
	DurationMillis  int64                 `json:"duration_ms,omitempty"`
	TTFTMillis      int64                 `json:"ttft_ms,omitempty"`
	CompactMetadata *compactMetadata      `json:"compact_metadata,omitempty"`
	Status          string                `json:"status,omitempty"`
	CompactResult   string                `json:"compact_result,omitempty"`
	Model           string                `json:"model,omitempty"`
	ModelUsage      map[string]modelUsage `json:"modelUsage,omitempty"`
	Tools           *[]string             `json:"tools,omitempty"`
	FilePath        string                `json:"filePath,omitempty"`
	Entries         []json.RawMessage     `json:"entries,omitempty"`
	RateLimitInfo   *rateLimitInfo        `json:"rate_limit_info,omitempty"`
	StopReason      string                `json:"stop_reason,omitempty"`
	Event           *streamEvent          `json:"event,omitempty"`
	ToolUseResult   json.RawMessage       `json:"tool_use_result,omitempty"`
}

// streamEvent is the API stream event of a stream_event frame, which the CLI
// prints with --include-partial-messages.
type streamEvent struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message *struct {
		ID string `json:"id"`
	} `json:"message,omitempty"`
	ContentBlock *struct {
		Type string `json:"type"`
	} `json:"content_block,omitempty"`
	Delta *struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Thinking string `json:"thinking"`
	} `json:"delta,omitempty"`
}

// rateLimitInfo is the subscription limit signal of a rate_limit_event frame.
type rateLimitInfo struct {
	Status          string                     `json:"status,omitempty"`
	ResetsAt        int64                      `json:"resetsAt,omitempty"`
	OverageStatus   string                     `json:"overageStatus,omitempty"`
	OverageResetsAt int64                      `json:"overageResetsAt,omitempty"`
	IsUsingOverage  bool                       `json:"isUsingOverage,omitempty"`
	UnifiedWindows  map[string]rateLimitWindow `json:"unifiedWindows,omitempty"`
}

// rateLimitWindow is one window of a rate_limit_event, as a share of 0 to 1.
type rateLimitWindow struct {
	Utilization float64 `json:"utilization"`
	ResetsAt    int64   `json:"resetsAt"`
}

// windowLabels name the windows that the CLI sends. Another key is its own label.
var windowLabels = map[string]string{
	"five_hour":                  "5-hour",
	"seven_day":                  "Weekly",
	"seven_day_opus":             "Weekly Opus",
	"seven_day_sonnet":           "Weekly Sonnet",
	"seven_day_overage_included": "Weekly Fable",
}

// subscription maps the event to a snapshot of the claude lane. The event
// has no plan, and the actor stamps the capture time. Windows are sorted by
// key, so a snapshot is the same from one turn to the next.
func (i *rateLimitInfo) subscription() *protocol.SubscriptionUsage {
	if i == nil {
		return nil
	}
	u := &protocol.SubscriptionUsage{Provider: "claude", Windows: []protocol.SubscriptionUsageWindow{}}
	for _, k := range slices.Sorted(maps.Keys(i.UnifiedWindows)) {
		w := i.UnifiedWindows[k]
		u.Windows = append(u.Windows, protocol.SubscriptionUsageWindow{Key: k, Label: cmp.Or(windowLabels[k], k), UsedPercent: w.Utilization * 100, ResetsAt: w.ResetsAt})
	}
	if i.IsUsingOverage || i.OverageStatus != "" {
		u.Overage = &protocol.SubscriptionOverage{InUse: i.IsUsingOverage, Status: i.OverageStatus, ResetsAt: i.OverageResetsAt}
	}
	return u
}

// rejected reports a usage limit that refuses the requests of the run. The
// CLI sets this status only from the unified usage limit headers of a 429,
// never for a transient throttle, and a run on overage is not refused.
func (i *rateLimitInfo) rejected() bool {
	return i != nil && i.Status == "rejected" && !i.IsUsingOverage
}

// exhausted is the error of a run that failed after the limit refused it.
func (i *rateLimitInfo) exhausted(failure error) *provider.Error {
	return &provider.Error{Kind: provider.ErrKindProviderExhausted, Raw: failure.Error(),
		RecoverHint: provider.ResetHint(i.ResetsAt), ResetsAt: i.ResetsAt}
}

type modelUsage struct {
	ContextWindow            int64 `json:"contextWindow,omitempty"`
	InputTokens              int64 `json:"inputTokens,omitempty"`
	OutputTokens             int64 `json:"outputTokens,omitempty"`
	CacheReadInputTokens     int64 `json:"cacheReadInputTokens,omitempty"`
	CacheCreationInputTokens int64 `json:"cacheCreationInputTokens,omitempty"`
}

// totalModelUsage sums the token counts of every model.
func totalModelUsage(m map[string]modelUsage) protocol.Usage {
	var u protocol.Usage
	for _, mu := range m {
		u.InputTokens += mu.InputTokens
		u.OutputTokens += mu.OutputTokens
		u.CacheReadTokens += mu.CacheReadInputTokens
		u.CacheWriteTokens += mu.CacheCreationInputTokens
	}
	return u
}

type compactMetadata struct {
	Trigger    string `json:"trigger,omitempty"`
	PreTokens  int64  `json:"pre_tokens,omitempty"`
	PostTokens int64  `json:"post_tokens,omitempty"`
}

// usage is the usage of a result frame (the turn) or of an assistant frame
// (one API call).
type usage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreation            struct {
		Ephemeral1h int64 `json:"ephemeral_1h_input_tokens"`
		Ephemeral5m int64 `json:"ephemeral_5m_input_tokens"`
	} `json:"cache_creation"`
}

// cacheTTLSeconds is the cache lifetime that the call states: 1h when it wrote 1h tokens, 5m when it wrote only 5m tokens, else 0.
func (u *usage) cacheTTLSeconds() int64 {
	switch {
	case u == nil:
	case u.CacheCreation.Ephemeral1h > 0:
		return 3600
	case u.CacheCreation.Ephemeral5m > 0:
		return 300
	}
	return 0
}

func (u *usage) usage() protocol.Usage {
	if u == nil {
		return protocol.Usage{}
	}
	return protocol.Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
		CacheReadTokens: u.CacheReadInputTokens, CacheWriteTokens: u.CacheCreationInputTokens}
}

// prompt is the size of the prompt that one API call sent.
func (u *usage) prompt() int64 {
	if u == nil {
		return 0
	}
	return u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
}

// wireMessage is the message of an assistant or user frame. Content is a string
// or an array of blocks.
type wireMessage struct {
	ID      string          `json:"id,omitempty"`
	Content json.RawMessage `json:"content"`
	Usage   *usage          `json:"usage,omitempty"`
}

type block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
	Thinking  string          `json:"thinking,omitempty"`
	Signature string          `json:"signature,omitempty"`
}

// reasoningFamily tags the signature of a thinking block, as the anthropic
// provider names its family.
const reasoningFamily = "anthropic"

func decodeMessage(raw json.RawMessage) wireMessage {
	var m wireMessage
	_ = json.Unmarshal(raw, &m)
	return m
}

func decodeBlocks(raw json.RawMessage) []block {
	if len(raw) == 0 {
		return nil
	}
	var blocks []block
	if err := json.Unmarshal(raw, &blocks); err == nil {
		return blocks
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil && text != "" {
		return []block{{Type: "text", Text: text}}
	}
	return nil
}

// contentText flattens the content of a tool_result block. An unknown shape
// is kept as its raw JSON.
func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var blocks []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ToolName string `json:"tool_name"`
	}
	if json.Unmarshal(raw, &blocks) == nil && blocks != nil {
		var texts []string
		for _, b := range blocks {
			switch {
			case b.Text != "":
				texts = append(texts, b.Text)
			case b.Type == "tool_reference" && b.ToolName != "":
				texts = append(texts, b.ToolName)
			}
		}
		return strings.Join(texts, "\n")
	}
	return string(raw)
}

// assistantParts maps the blocks of an assistant message to parts in order.
func assistantParts(m wireMessage) []protocol.LogPart {
	var parts []protocol.LogPart
	for _, b := range decodeBlocks(m.Content) {
		switch b.Type {
		case "text":
			if b.Text != "" {
				parts = append(parts, protocol.LogPart{Type: protocol.LogPartText, Text: b.Text})
			}
		case "thinking":
			data, _ := json.Marshal(struct {
				Signature string `json:"signature,omitempty"`
			}{b.Signature})
			parts = append(parts, protocol.LogPart{Type: protocol.LogPartReasoning, Text: b.Thinking,
				ProviderData: map[string]json.RawMessage{reasoningFamily: data}})
		case "tool_use":
			args := b.Input
			if len(args) == 0 {
				args = json.RawMessage("{}")
			}
			parts = append(parts, protocol.LogPart{Type: protocol.LogPartToolCall, CallID: b.ID, Name: b.Name, Arguments: args})
		}
	}
	return parts
}

// toolResults maps the tool_result blocks of a user message to parts. A
// user frame with no tool_result block has none.
func toolResults(m wireMessage, names map[string]string) []protocol.LogPart {
	var parts []protocol.LogPart
	for _, b := range decodeBlocks(m.Content) {
		if b.Type == "tool_result" {
			parts = append(parts, protocol.LogPart{Type: protocol.LogPartToolResult, CallID: b.ToolUseID,
				Name: names[b.ToolUseID], Text: contentText(b.Content), IsError: b.IsError})
		}
	}
	return parts
}

// failure is the text of a failed result. A result that carries text, such as
// a model error, reports it in result; an interrupted or failed run reports
// it in errors and sends no result text.
func (e envelope) failure() string {
	if e.Result != "" {
		return e.Result
	}
	return strings.Join(e.Errors, "; ")
}

// noConversationText is the failure text of the Claude Code CLI, seen on
// version 2.1.330, for a --resume of a session whose transcript is not in its
// config directory. The CLI offers no other signal: no init frame, and no
// error code.
const noConversationText = "No conversation found with session ID: "

// noConversation reports a result that says only that the CLI holds no
// transcript of the session id. Any other failure text is a different error.
func noConversation(env envelope, id string) bool {
	return env.IsError && env.Subtype == "error_during_execution" && env.Result == "" &&
		len(env.Errors) == 1 && env.Errors[0] == noConversationText+id
}

// retryable reports whether a failed result is transient. A credential
// failure is refused, not busy, so it is not.
func retryable(subtype, failure string) bool {
	hay := strings.ToLower(subtype + " " + failure)
	switch {
	case strings.Contains(hay, "credential resolution failed"):
		return false
	case strings.Contains(hay, "rate_limit"), strings.Contains(hay, "rate limit"), strings.Contains(hay, "overloaded"):
		return true
	}
	return subtype == "error_during_execution"
}

type input struct {
	Type    string       `json:"type"`
	Message inputMessage `json:"message"`
}

type inputMessage struct {
	Role string `json:"role"`
	// Content is the text of a message with no attachment, else its content
	// blocks: the text, then one image or document block for each attachment.
	Content any `json:"content"`
}

type contentBlock struct {
	Type   string       `json:"type"`
	Text   string       `json:"text,omitempty"`
	Source *blockSource `json:"source,omitempty"`
}

// blockSource is the inline base64 payload of an attachment block.
type blockSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      []byte `json:"data"`
}

// userLine is the stdin line of one user message. read returns the bytes of
// an attachment, and workDir holds the files that the model reads from disk.
func userLine(m protocol.LogMessage, workDir string, read func(key string) ([]byte, error)) (input, error) {
	var texts []string
	var attachments []contentBlock
	for _, p := range m.Parts {
		switch p.Type {
		case protocol.LogPartText, protocol.LogPartEngineContext:
			texts = append(texts, p.Text)
		case protocol.LogPartBlob:
			if !admit.IsNative(p.MediaType) {
				note, err := turn.AttachmentNote(workDir, p, read)
				if err != nil {
					return input{}, fmt.Errorf("claudecode: %w", err)
				}
				texts = append(texts, note)
				continue
			}
			data, err := read(p.BlobKey)
			if err != nil {
				return input{}, fmt.Errorf("claudecode: attachment %s: %w", p.BlobKey, err)
			}
			kind := "document"
			if strings.HasPrefix(p.MediaType, "image/") {
				kind = "image"
			}
			attachments = append(attachments, contentBlock{Type: kind, Source: &blockSource{Type: "base64", MediaType: p.MediaType, Data: data}})
		}
	}
	text := strings.Join(texts, "\n\n")
	var content any = text
	switch {
	case len(attachments) > 0 && text == "":
		content = attachments
	case len(attachments) > 0:
		content = append([]contentBlock{{Type: "text", Text: text}}, attachments...)
	}
	return input{Type: "user", Message: inputMessage{Role: "user", Content: content}}, nil
}
