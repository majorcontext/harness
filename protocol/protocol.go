// Package protocol holds the data types that the Go API and HTTP share.
package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

// Input part types.
const (
	PartText = "text"
	PartBlob = "blob"
)

// CreateSession is the request that creates a session.
type CreateSession struct {
	// ID is minted by the client, or by the runtime when it is empty.
	ID string `json:"id,omitempty"`
	// Model is a provider/model ref. Empty selects the configured default.
	Model       string `json:"model" optional:"true"`
	Effort      string `json:"effort,omitempty"`
	ServiceTier string `json:"service_tier,omitempty"`
	Origin      string `json:"origin,omitempty"`
	// AllowedTools lists embedder and backend tools, and `mcp__<server>__*` allows every tool of one MCP server: nil allows all, empty allows none; an unknown tool of an owned-loop backend fails Create.
	AllowedTools []string `json:"allowed_tools,omitzero"`
	// MaxSteps caps the model requests of each turn. Zero is no cap; a negative value is invalid.
	MaxSteps int `json:"max_steps,omitempty"`
	// CodeMode starts the session in code mode. It is invalid_request while the runtime has no code tool.
	CodeMode bool `json:"code_mode,omitempty"`
	// SystemBlocks replaces the session prompt; nil uses defaults, empty clears it, and empty strings are invalid.
	SystemBlocks []string `json:"system_blocks,omitzero"`
	// SystemCacheBreakpoint selects a zero-based session system block on Anthropic; nil caches the last block, including MCP guidance.
	SystemCacheBreakpoint *int `json:"system_cache_breakpoint,omitempty"`
}

// effortOrder lists the effort levels, lowest first.
var effortOrder = []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}

// HigherEffort returns the higher of two effort levels. An unset level is below every other.
func HigherEffort(a, b string) string {
	if slices.Index(effortOrder, b) > slices.Index(effortOrder, a) {
		return b
	}
	return a
}

// ToolSpec describes a tool to the model.
type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
	ReadOnly    bool            `json:"read_only,omitempty"`
}

// ToolCall is one call of a tool by the model. ID is the model's call ID.
type ToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// Blob is binary content of a tool result, such as an image.
type Blob struct {
	MediaType string `json:"media_type"`
	Data      []byte `json:"data"`
}

// ToolResult is what a tool call returns to the model. The model reads each
// blob after the text.
type ToolResult struct {
	Text    string `json:"text"`
	IsError bool   `json:"is_error,omitempty"`
	Blobs   []Blob `json:"blobs,omitempty"`
}

// Usage counts tokens.
type Usage struct {
	InputTokens       int64 `json:"input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
	CacheReadTokens   int64 `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens  int64 `json:"cache_write_tokens,omitempty"`
	WebSearchRequests int64 `json:"web_search_requests,omitempty"`
}

// Context is the context gauge of a session: the prompt size of the newest
// model call that measured one, and the window of its model. Zero means unknown.
// WindowEstimated marks a window that is the default for a model that nothing
// states, so a client must not show it as exact.
type Context struct {
	Tokens          int64 `json:"tokens"`
	Window          int64 `json:"window"`
	WindowEstimated bool  `json:"window_estimated,omitempty"`
	CompactAt       int64 `json:"compact_at,omitempty"` // compaction_threshold times the window; 0: window unknown
}

// LastTurn is the outcome of the newest turn that ended: the stop reason, typed
// cause, and masked error message of its turn.ended record.
type LastTurn struct {
	TurnID     string     `json:"turn_id"`
	StopReason StopReason `json:"stop_reason"`
	Cause      Cause      `json:"cause,omitempty"`
	Error      string     `json:"error,omitempty"`
}

// SubscriptionUsage is the subscription limit snapshot that a provider
// reported with the newest model call that carried one. Provider is claude
// or codex, and CapturedAt is in Unix seconds.
type SubscriptionUsage struct {
	Provider       string                    `json:"provider"`
	Account        string                    `json:"account,omitempty"`
	Plan           string                    `json:"plan"`
	Windows        []SubscriptionUsageWindow `json:"windows"`
	Overage        *SubscriptionOverage      `json:"overage,omitempty"`
	CapturedAt     int64                     `json:"captured_at"`
	SessionCostUSD *float64                  `json:"session_cost_usd,omitempty"`
}

// SubscriptionUsageWindow is one rate-limit window of a SubscriptionUsage.
type SubscriptionUsageWindow struct {
	Key         string  `json:"key"`
	Label       string  `json:"label"`
	UsedPercent float64 `json:"used_percent"`
	ResetsAt    int64   `json:"resets_at"`
}

// SubscriptionOverage is the pay-as-you-go state of a subscription.
type SubscriptionOverage struct {
	InUse    bool   `json:"in_use"`
	Status   string `json:"status"`
	ResetsAt int64  `json:"resets_at"`
}

// Session is a view of one session at HeadSeq. Title is the newest rename, else the title that the first prompt gives, else empty. Usage sums every model and
// summary call, but no goal evaluator call. SubscriptionUsage is null until a
// call carries a snapshot. Plugins lists each configured plugin as the runtime
// that serves the view knows it; the log does not hold it. Agent is the agent
// profile that a task child was spawned with; a root session has none.
type Session struct {
	ID                string             `json:"id"`
	ParentID          string             `json:"parent_id,omitempty"`
	Agent             string             `json:"agent,omitempty"`
	Origin            string             `json:"origin"`
	WorkDir           string             `json:"work_dir,omitempty"`
	Model             string             `json:"model"`
	AllowedTools      []string           `json:"allowed_tools,omitzero"`
	MaxSteps          int                `json:"max_steps,omitempty"`
	Title             string             `json:"title,omitempty"`
	Effort            string             `json:"effort,omitempty"`
	ServiceTier       string             `json:"service_tier,omitempty"`
	CodeMode          bool               `json:"code_mode,omitempty"`
	Status            Status             `json:"status"`
	TurnID            string             `json:"turn_id,omitempty"`
	Queued            []string           `json:"queued,omitempty"`
	Goal              *GoalView          `json:"goal,omitempty"`
	Usage             Usage              `json:"usage"`
	Context           Context            `json:"context"`
	LastTurn          *LastTurn          `json:"last_turn,omitempty"`
	CompactionCount   int                `json:"compaction_count,omitempty"`
	CacheExpiresAt    time.Time          `json:"cache_expires_at,omitzero"` // when the prompt cache expires; zero: unknown
	SubscriptionUsage *SubscriptionUsage `json:"subscription_usage"`
	Plugins           []Plugin           `json:"plugins,omitempty"`
	HeadSeq           uint64             `json:"head_seq"`
	SyncedSeq         uint64             `json:"synced_seq"`
	CreatedAt         time.Time          `json:"created_at"`
	UpdatedAt         time.Time          `json:"updated_at"`
}

// Plugin is a configured plugin. State is not-spawned, running, or errored.
type Plugin struct {
	Name  string   `json:"name"`
	State string   `json:"state"`
	Tools []string `json:"tools"`
	Hooks []string `json:"hooks"`
}

// Goal is a condition that the session works toward, turn after turn,
// until an evaluator judges it met. MaxTurns bounds the goal turns; 0 is
// unlimited.
type Goal struct {
	Condition string `json:"condition"`
	MaxTurns  int    `json:"max_turns,omitempty"`
}

// GoalView is the goal of a session. State is active, paused, blocked,
// achieved, failed, exhausted, or cleared. Turns counts the judged turns;
// Verdict is the last verdict; Pauses, those since it. A paused goal runs again at RetryAt or an input.
type GoalView struct {
	Goal
	State   GoalState `json:"state"`
	Turns   int       `json:"turns"`
	Pauses  int       `json:"pauses,omitempty"`
	Verdict Verdict   `json:"verdict,omitempty"`
	Reason  string    `json:"reason,omitempty"`
	RetryAt time.Time `json:"retry_at,omitzero"`
}

// Part is one piece of input content. A blob part carries one attachment in Data
// and the original file name in Name, which a type outside png, jpeg, gif, webp, and pdf needs.
type Part struct {
	Type      string `json:"type"`
	Text      string `json:"text,omitempty"`
	MediaType string `json:"media_type,omitempty"`
	Name      string `json:"name,omitempty"`
	Data      []byte `json:"data,omitempty"`
}

// Input is a client input. The client mints ID; a repeat of the same ID is idempotent.
type Input struct {
	ID       string   `json:"id"`
	Parts    []Part   `json:"parts"`
	Delivery Delivery `json:"delivery,omitempty"`
	// Effort is the effort of the turn that runs this input. A turn whose inputs all set one uses the highest; any other turn uses the effort of the session.
	Effort string `json:"effort,omitempty"`
	Source string `json:"source,omitempty"`
	// SourceID names the instance of Source, at most 128 printable ASCII bytes. SourceLabel is a name for a reader, valid UTF-8, cut at 256 bytes.
	SourceID    string `json:"source_id,omitempty"`
	SourceLabel string `json:"source_label,omitempty"`
	// ExpectedTurnID makes a steer input fail unless that turn is running.
	ExpectedTurnID string `json:"expected_turn_id,omitempty"`
	// Traceparent and Tracestate are the W3C trace context of the request that sent the input. A turn that starts from this input alone continues that trace; a turn that starts from several inputs links to each.
	Traceparent string `json:"traceparent,omitempty"`
	Tracestate  string `json:"tracestate,omitempty"`
	// TurnContext is text that the model reads as engine context in the turn that takes the input, at most MaxTurnContext bytes. It is not part of the input: no event or read holds it, and a repeat of the input ID keeps the text of its first admission and does not compare it.
	TurnContext string `json:"turn_context,omitempty"`
}

// MaxTurnContext is the largest Input.TurnContext in bytes.
const MaxTurnContext = 4096

// QueuedInput is an input that no turn has taken. Its parts hold the text of each text part and, for an attachment, its media type, size, and Key, never its data.
type QueuedInput struct {
	ID          string        `json:"id"`
	Parts       []MessagePart `json:"parts"`
	Delivery    Delivery      `json:"delivery"`
	Source      string        `json:"source"`
	SourceID    string        `json:"source_id,omitempty"`
	SourceLabel string        `json:"source_label,omitempty"`
}

// Admitted is the receipt of an input: the seq of its input.admitted
// record. A typed slash command has no input.admitted record: Seq is its
// first command.recorded record, and Command is its newest status. Repeat
// is true when the session had already admitted the input; it is not part of
// the wire body.
type Admitted struct {
	InputID string `json:"input_id"`
	Seq     uint64 `json:"seq"`
	Command string `json:"command,omitempty"`
	Repeat  bool   `json:"-"`
}

// Interrupt stops the running turn, or only the named turn when TurnID is
// set. Tree also stops the turn of each descendant of the session.
type Interrupt struct {
	TurnID string `json:"turn_id,omitempty"`
	Tree   bool   `json:"tree,omitempty"`
}

// Compact folds the turns before the newest KeepTurns, or before the
// newest compaction_keep_turns when KeepTurns is nil. KeepTurns is at least 1.
type Compact struct {
	KeepTurns *int `json:"keep_turns,omitempty"`
	// ExpectedTurnID, when set, makes the compaction run only if the newest ended turn has this ID.
	ExpectedTurnID string `json:"expected_turn_id,omitempty"`
}

// Compacted is the result of a compaction. Folded is false when the session
// had too few turns to fold, and then nothing else is set. A compaction by
// the backend of the session has only ByBackend and Folded.
type Compacted struct {
	FromSeq   uint64 `json:"from_seq,omitempty"`
	ToSeq     uint64 `json:"to_seq,omitempty"`
	ByBackend bool   `json:"by_backend,omitempty"`
	Folded    bool   `json:"folded"`
}

// Resolution answers an open request with the answer of the user as JSON, or
// dismisses it. Exactly one is set. A question takes a map of question to choice.
// Source, SourceID, and SourceLabel name who resolved it, as for an Input.
// Response is free text in place of the answers, as in Claude Code.
type Resolution struct {
	Answer      json.RawMessage `json:"answer,omitempty"`
	Dismiss     bool            `json:"dismiss,omitempty"`
	Response    string          `json:"response,omitempty"`
	Source      string          `json:"source,omitempty"`
	SourceID    string          `json:"source_id,omitempty"`
	SourceLabel string          `json:"source_label,omitempty"`
}

// Validate reports a Resolution that does not hold exactly one of an answer,
// a response, and a dismissal, or an answer that is not valid JSON. An answer
// of null, {}, or "" counts as no answer, and a response of blanks as no response.
func (r Resolution) Validate() error {
	n := 0
	for _, set := range []bool{r.Dismiss, hasAnswer(r.Answer), strings.TrimSpace(r.Response) != ""} {
		if set {
			n++
		}
	}
	if n != 1 {
		return errors.New("a resolution holds one answer, one response, or a dismissal")
	}
	if !hasAnswer(r.Answer) {
		return nil
	}
	if !json.Valid(r.Answer) {
		return errors.New("the answer of a resolution is not valid JSON")
	}
	return nil
}

// hasAnswer reports whether answer is a JSON value other than null, an empty
// object, or an empty string, whatever whitespace surrounds it.
func hasAnswer(answer json.RawMessage) bool {
	var b bytes.Buffer
	if json.Compact(&b, answer) != nil {
		return len(answer) > 0
	}
	return !slices.Contains([]string{"", "null", "{}", `""`}, b.String())
}

// Resolved is the receipt of a Resolution: the seq of its request.resolved
// record, and whether an answer started a turn.
type Resolved struct {
	Seq    uint64 `json:"seq"`
	Status string `json:"status"`
}

// The Status of a Resolved: an answer starts a turn, and a dismissal starts none.
const (
	ResolvedStarted   = "started"
	ResolvedDismissed = "dismissed"
)

// Event is one durable record of a session log, or an ephemeral frame of a
// live subscription. An ephemeral frame is never stored; its Seq is the last
// durable seq when it was sent.
type Event struct {
	Seq       uint64          `json:"seq"`
	Time      time.Time       `json:"t"`
	Kind      string          `json:"k"`
	Data      json.RawMessage `json:"d"`
	Ephemeral bool            `json:"ephemeral,omitempty"`
}

// Ephemeral frame kinds.
const (
	KindItemStarted        = "item.started"
	KindItemDelta          = "item.delta"
	KindItemDiscarded      = "item.discarded"
	KindToolBlockStarted   = "tool_block.started"
	KindToolBlockAvailable = "tool_block.available"
	KindStatus             = "status"
)

// ItemFrame is the data of an item.started, item.delta, or item.discarded
// frame. ItemID is the item_id of the item.completed record that ends the
// item, unless a failed attempt started the item: that item never completes,
// and an item.discarded frame says to remove it.
type ItemFrame struct {
	ItemID string `json:"item_id"`
	TurnID string `json:"turn_id"`
	// Type is "text" or "reasoning" in an item.delta frame.
	Type string `json:"type,omitempty"`
	Text string `json:"text,omitempty"`
}

// ToolBlockFrame is the data of a tool block lifecycle frame.
type ToolBlockFrame struct {
	ItemID string          `json:"item_id"`
	TurnID string          `json:"turn_id"`
	CallID string          `json:"call_id"`
	Name   string          `json:"name"`
	Input  json.RawMessage `json:"input,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// StatusFrame is the data of a status frame. A retrying turn waits until
// NextAt before its attempt number Attempt; an item that the failed attempt started never completes.
// A compacting frame, and the frame that ends it, carry the ID of the compaction in TurnID.
// Error is the reason of a compaction_failed frame in words for a person, or empty.
type StatusFrame struct {
	Status  Status    `json:"status"`
	TurnID  string    `json:"turn_id"`
	Attempt int       `json:"attempt,omitempty"`
	NextAt  time.Time `json:"next_at,omitzero"`
	Error   string    `json:"error,omitempty"`
}

// ListSessions selects a page of sessions in creation order, or newest first when Newest is true. A non-empty Parents lists only the children of those sessions. After names the last session of the previous page in the same order.
type ListSessions struct {
	After   string   `json:"after,omitempty"`
	Parents []string `json:"parents,omitempty"`
	Newest  bool     `json:"newest,omitempty"`
	Limit   int      `json:"limit,omitempty"`
}

// SessionPage is one page of sessions. Next is the After of the next page, or empty. Parents echoes the parent filter that the page applied, so a client can tell a harness that applies it from one that ignores it.
type SessionPage struct {
	Sessions []Session `json:"sessions"`
	Next     string    `json:"next,omitempty"`
	Parents  []string  `json:"parents,omitempty"`
}

// Model is a model that a configured provider serves. ProviderName, Name, and Description are human labels and are empty when unknown. Efforts are the effort levels the model supports; none means that the model has no effort control.
type Model struct {
	ID           string   `json:"id"`
	Provider     string   `json:"provider"`
	ProviderName string   `json:"provider_name,omitempty"`
	Name         string   `json:"name,omitempty"`
	Description  string   `json:"description,omitempty"`
	Efforts      []string `json:"efforts,omitempty"`
	// ContextWindow is 0 when the backend reports the window during a turn.
	ContextWindow int `json:"context_window"`
}

// SettingsPatch changes session settings; an empty accounts map clears every selection.
type SettingsPatch struct {
	Model       *string            `json:"model,omitempty"`
	Effort      *string            `json:"effort,omitempty"`
	ServiceTier *string            `json:"service_tier,omitempty"`
	Accounts    *map[string]string `json:"accounts,omitempty"`
	Title       *string            `json:"title,omitempty"`
	// CodeMode is invalid_request while the declaration of the session lacks the code tool.
	CodeMode *bool `json:"code_mode,omitempty"`
}

// EventPage is one page of durable events. Next is the after of the next
// page, or 0 when the page reaches the head.
type EventPage struct {
	Events []Event `json:"events"`
	Next   uint64  `json:"next,omitempty"`
}
