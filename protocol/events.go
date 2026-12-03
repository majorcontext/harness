package protocol

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"
)

// EnvelopeVersion is the v of each stored record {v, seq, t, k, d}.
const EnvelopeVersion = 1

// Status is the status of a session.
type Status string

// Session statuses. StatusRetrying, StatusCompacting, StatusCompactionFailed, and StatusCompactionCanceled appear only in status frames.
const (
	StatusIdle               Status = "idle"
	StatusRunning            Status = "running"
	StatusWaiting            Status = "waiting"
	StatusRetrying           Status = "retrying"
	StatusCompacting         Status = "compacting"
	StatusCompactionFailed   Status = "compaction_failed"
	StatusCompactionCanceled Status = "compaction_canceled"
)

// Delivery says when an admitted input joins a turn. An input with no delivery is steer.
type Delivery string

// Deliveries.
const (
	DeliveryQueue Delivery = "queue"
	DeliverySteer Delivery = "steer"
)

// Payload is the typed data of a durable event.
type Payload interface{ Kind() string }

// StopReason says how a turn ended.
type StopReason string

// Stop reasons.
const (
	StopCompleted     StopReason = "completed"
	StopInterrupted   StopReason = "interrupted"
	StopFailed        StopReason = "failed"
	StopAwaitingInput StopReason = "awaiting_input"
	StopStepLimit     StopReason = "step_limit"
)

// Cause says why a turn stopped early.
type Cause string

// Causes. Only CauseHandoff suspends a turn and only CauseProviderExhausted
// fails it; the others interrupt it. CauseEnded marks a turn that the end of
// a session stopped in one of its descendants.
const (
	CauseStopped           Cause = "stopped"
	CauseEnded             Cause = "ended"
	CauseGoalCleared       Cause = "goal_cleared"
	CauseHandoff           Cause = "handoff"
	CauseCrashed           Cause = "crashed"
	CauseProviderExhausted Cause = "provider_exhausted"
)

// ErrorClass types the error of a failed turn, so a reader never parses the
// text of the error. A retryable failure holds the class name of the
// provider, such as overloaded or server_error.
type ErrorClass string

// Error classes that do not name a retryable class of the provider.
const (
	ErrorPermanent   ErrorClass = "permanent"
	ErrorTimedOut    ErrorClass = "timed_out"
	ErrorRateLimited ErrorClass = "rate_limited"
	ErrorUnrecovered ErrorClass = "unrecovered"
	// ErrorLoginRequired types a failure that only a new login of the user resolves.
	ErrorLoginRequired ErrorClass = "login_required"
)

// ResolutionKind says how a request closed.
type ResolutionKind string

// Resolution kinds.
const (
	ResolutionAnswered  ResolutionKind = "answered"
	ResolutionDismissed ResolutionKind = "dismissed"
)

// DismissedQuestionText is the text of the error result that closes the call of a dismissed question.
const DismissedQuestionText = "The user dismissed this question without answering."

// DismissalText is the text of the error result of a question that label dismissed, or DismissedQuestionText for no label.
func DismissalText(label string) string {
	if label == "" {
		return DismissedQuestionText
	}
	return label + " dismissed this question without answering."
}

// GoalState is the state of the session goal.
type GoalState string

// Goal states.
const (
	GoalActive    GoalState = "active"
	GoalPaused    GoalState = "paused"
	GoalBlocked   GoalState = "blocked"
	GoalAchieved  GoalState = "achieved"
	GoalFailed    GoalState = "failed"
	GoalExhausted GoalState = "exhausted"
	GoalCleared   GoalState = "cleared"
)

// Verdict is the evaluator result for one goal turn.
type Verdict string

// Verdicts.
const (
	VerdictMet        Verdict = "met"
	VerdictNotMet     Verdict = "not_met"
	VerdictImpossible Verdict = "impossible"
)

// TitleSource says who wrote a session title.
type TitleSource string

// Title sources.
const (
	TitleUser  TitleSource = "user"
	TitleModel TitleSource = "model"
	// TitleDerived marks the title that the first prompt gives; it changes no state.
	TitleDerived TitleSource = "derived"
)

// Outcome is how a child session settled.
type Outcome string

// Outcomes.
const (
	OutcomeDone     Outcome = "done"
	OutcomeFailed   Outcome = "failed"
	OutcomeCanceled Outcome = "canceled"
)

// Durable event kinds.
const (
	KindSessionCreated     = "session.created"
	KindOwnerAcquired      = "owner.acquired"
	KindSettingsChanged    = "settings.changed"
	KindSessionTitled      = "session.titled"
	KindInputAdmitted      = "input.admitted"
	KindInputPromoted      = "input.promoted"
	KindInputWithdrawn     = "input.withdrawn"
	KindTurnStarted        = "turn.started"
	KindStepStarted        = "step.started"
	KindStepEnded          = "step.ended"
	KindItemCompleted      = "item.completed"
	KindTurnSuspended      = "turn.suspended"
	KindTurnResumed        = "turn.resumed"
	KindTurnEnded          = "turn.ended"
	KindRequestOpened      = "request.opened"
	KindRequestResolved    = "request.resolved"
	KindGoalSet            = "goal.set"
	KindGoalEvaluated      = "goal.evaluated"
	KindGoalChanged        = "goal.changed"
	KindCompactionApplied  = "compaction.applied"
	KindChildSpawned       = "child.spawned"
	KindChildSettled       = "child.settled"
	KindCommandRecorded    = "command.recorded"
	KindContextMeasured    = "context.measured"
	KindBackendState       = "backend.state"
	KindToolResultRetained = "tool_result.retained"
	KindPinRecorded        = "pin.recorded"
	KindPrefixDeclared     = "prefix.declared"
	KindNestedCall         = "nested_call.recorded"
)

// Settings are the session settings other than the model.
type Settings struct {
	Effort      string            `json:"effort,omitempty"`
	ServiceTier string            `json:"service_tier,omitempty"`
	Accounts    map[string]string `json:"accounts,omitempty"`
	CodeMode    bool              `json:"code_mode,omitempty"`
}

// Log part types.
const (
	LogPartText          = "text"
	LogPartReasoning     = "reasoning"
	LogPartToolCall      = "tool_call"
	LogPartToolResult    = "tool_result"
	LogPartBlob          = "blob"
	LogPartTaskReport    = "task_report"
	LogPartEngineContext = "engine_context"
	LogPartWebSearch     = "web_search"
)

// Citation is a source that a provider cited for a text part, with the cited passage when the wire gives one.
type Citation struct {
	URL   string `json:"url"`
	Title string `json:"title,omitempty"`
	Quote string `json:"quote,omitempty"`
}

// SearchResult is one source that a web search found.
type SearchResult struct {
	Title string `json:"title,omitempty"`
	URL   string `json:"url"`
}

// LogPart is one piece of message or input content in the log.
type LogPart struct {
	Type          string          `json:"type"`
	Text          string          `json:"text,omitempty"`
	CallID        string          `json:"call_id,omitempty"`
	Name          string          `json:"name,omitempty"`
	Arguments     json.RawMessage `json:"arguments,omitempty"`
	ArgumentsText string          `json:"arguments_text,omitempty"` // the arguments as the model wrote them, when the JSON encoding of Arguments changes the bytes
	IsError       bool            `json:"is_error,omitempty"`
	// MediaType, BlobKey, and Bytes describe a blob part, whose bytes the
	// Store holds under BlobKey. Blobs are the blob parts of a tool_result.
	MediaType string    `json:"media_type,omitempty"`
	BlobKey   string    `json:"blob_key,omitempty"`
	Bytes     int       `json:"bytes,omitempty"`
	Blobs     []LogPart `json:"blobs,omitempty"`
	// ProviderData holds the opaque, provider-tagged payload of a reasoning,
	// web_search, text, or tool_call part, which the provider replays on the next request.
	ProviderData map[string]json.RawMessage `json:"provider_data,omitempty"`
	Citations    []Citation                 `json:"citations,omitempty"`
	// A web_search part holds its call ID in CallID, the error code of a failed search in Text with IsError set, and:
	Query   string         `json:"query,omitempty"`
	Results []SearchResult `json:"results,omitempty"`
}

// Message roles.
const (
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleTool      = "tool"
)

// LogMessage is one completed conversation item.
type LogMessage struct {
	Role  string    `json:"role"`
	Parts []LogPart `json:"parts"`
}

// SessionCreated is the first record of every session.
type SessionCreated struct {
	ParentID string `json:"parent_id,omitempty"`
	// Agent names the profile of a child session.
	Agent    string   `json:"agent,omitempty"`
	Model    string   `json:"model"`
	Settings Settings `json:"settings"`
	Origin   string   `json:"origin"`
	// WorkDir is the work directory of the runtime that created the session.
	WorkDir string `json:"work_dir,omitempty"`
	// AllowedTools names the embedder, runtime, plugin, MCP, and backend tools, and `mcp__<server>__*` names every tool of one MCP server; nil allows all.
	AllowedTools []string `json:"allowed_tools,omitzero"`
	// MaxSteps caps the model requests of each turn; zero is no cap.
	MaxSteps int `json:"max_steps,omitempty"`
	// SystemBlocks records the copied session prompt override; nil uses defaults and empty clears it.
	SystemBlocks []string `json:"system_blocks,omitzero"`
	// SystemCacheBreakpoint records the zero-based system cache selection; nil uses the last block.
	SystemCacheBreakpoint *int `json:"system_cache_breakpoint,omitempty"`
}

// OwnerAcquired fences every earlier owner of the session.
type OwnerAcquired struct {
	Epoch uint64 `json:"epoch"`
	Owner string `json:"owner"`
}

// SettingsChanged changes each non-nil setting; an empty accounts map clears every selection.
type SettingsChanged struct {
	Model       *string            `json:"model,omitempty"`
	Effort      *string            `json:"effort,omitempty"`
	ServiceTier *string            `json:"service_tier,omitempty"`
	Accounts    *map[string]string `json:"accounts,omitempty"`
	// AllowedTools is embedder-only; a nil slice allows all tools, and an empty list allows none.
	AllowedTools *[]string `json:"allowed_tools,omitempty" jsonschema:"nullable"`
	// MaxSteps is embedder-only; it replaces the cap of model requests for each turn, and zero clears the cap.
	MaxSteps *int  `json:"max_steps,omitempty"`
	CodeMode *bool `json:"code_mode,omitempty"`
}

// SessionTitled sets a non-empty title with no control characters; a person's title always wins, and a derived record changes no state.
type SessionTitled struct {
	Title  string      `json:"title"`
	Source TitleSource `json:"source"`
}

// InputAdmitted queues an input.
type InputAdmitted struct {
	InputID     string    `json:"input_id"`
	Delivery    Delivery  `json:"delivery"`
	Effort      string    `json:"effort,omitempty"`
	Source      string    `json:"source"`
	SourceID    string    `json:"source_id,omitempty"`
	SourceLabel string    `json:"source_label,omitempty"`
	Parts       []LogPart `json:"parts"`
	Traceparent string    `json:"traceparent,omitempty"`
	Tracestate  string    `json:"tracestate,omitempty"`
}

// InputPromoted moves a queued steer input into the running turn.
type InputPromoted struct {
	InputID string `json:"input_id"`
	TurnID  string `json:"turn_id"`
}

// InputWithdrawn removes a queued input.
type InputWithdrawn struct {
	InputID string `json:"input_id"`
}

// TurnStarted starts a turn and promotes the listed queued inputs.
type TurnStarted struct {
	TurnID   string   `json:"turn_id"`
	InputIDs []string `json:"input_ids"`
}

// StepStarted starts one logical model step of a turn.
type StepStarted struct {
	TurnID string `json:"turn_id"`
	Index  int    `json:"index"`
}

// StepEnded ends a logical model step after its results are recorded.
type StepEnded struct {
	TurnID       string `json:"turn_id"`
	Index        int    `json:"index"`
	FinishReason string `json:"finish_reason"`
}

// ItemCompleted records one finished message of a running turn.
type ItemCompleted struct {
	ItemID  string     `json:"item_id"`
	TurnID  string     `json:"turn_id"`
	Message LogMessage `json:"message"`
}

// TurnSuspended pauses a turn at an item boundary for the next owner.
type TurnSuspended struct {
	TurnID string `json:"turn_id"`
	Cause  Cause  `json:"cause"`
}

// TurnResumed continues a suspended turn.
type TurnResumed struct {
	TurnID string `json:"turn_id"`
	Count  int    `json:"count"`
}

// TurnEnded ends a turn. Cause types an early end, TaskCancel marks a stop by a task cancel (cause stopped), Error is the masked, capped message of a failure, ErrorClass types it, RecoverHint is when a usage limit lifts, and ResetsAt is that time in Unix seconds when the provider states it. ErrorDetail holds the message at the longer bound of a report to a parent, and only when it differs from Error.
type TurnEnded struct {
	TurnID      string     `json:"turn_id"`
	StopReason  StopReason `json:"stop_reason"`
	Cause       Cause      `json:"cause,omitempty"`
	TaskCancel  bool       `json:"task_cancel,omitempty"`
	Error       string     `json:"error,omitempty"`
	ErrorClass  ErrorClass `json:"error_class,omitempty"`
	RecoverHint string     `json:"recover_hint,omitempty"`
	ResetsAt    int64      `json:"resets_at,omitempty"`
	ErrorDetail string     `json:"error_detail,omitempty"`
}

// ReportError returns the message of a failure as a report to a parent reads it.
func (e TurnEnded) ReportError() string { return cmp.Or(e.ErrorDetail, e.Error) }

// Detail returns Error, or Cause when there is no Error.
func (e TurnEnded) Detail() string { return cmp.Or(e.Error, string(e.Cause)) }

// RequestQuestion is the kind of a request that asks the user to choose.
const RequestQuestion = "question"

// MaxRequestIDLen is the longest request ID.
const MaxRequestIDLen = 64

// RequestIDFor returns the request ID for the tool call callID: the call ID when it is short, and otherwise a fixed-length digest of it.
func RequestIDFor(callID string) string {
	if len(callID) <= MaxRequestIDLen {
		return callID
	}
	sum := sha256.Sum256([]byte(callID))
	return "req_" + hex.EncodeToString(sum[:16])
}

// RequestOpened asks the client for an answer about an item. CallID is the tool call that the request holds open.
type RequestOpened struct {
	RequestID   string          `json:"request_id"`
	CallID      string          `json:"call_id,omitempty"`
	ItemID      string          `json:"item_id"`
	RequestKind string          `json:"kind"`
	Payload     json.RawMessage `json:"payload,omitempty"`
}

// RequestResolved closes an open request; an answer leaves its tool call open.
// Source, SourceID, and SourceLabel name who resolved it, when the resolution named them.
type RequestResolved struct {
	RequestID   string          `json:"request_id"`
	Resolution  ResolutionKind  `json:"resolution"`
	Answer      json.RawMessage `json:"answer,omitempty"`
	Response    string          `json:"response,omitempty"`
	Source      string          `json:"source,omitempty"`
	SourceID    string          `json:"source_id,omitempty"`
	SourceLabel string          `json:"source_label,omitempty"`
}

// GoalSet replaces the goal. Its turn count starts at Turns, which an adjust keeps.
type GoalSet struct {
	Condition string `json:"condition"`
	MaxTurns  int    `json:"max_turns"`
	Turns     int    `json:"turns,omitempty"`
}

// GoalEvaluated records the verdict on the goal after a turn.
type GoalEvaluated struct {
	TurnID   string  `json:"turn_id"`
	Verdict  Verdict `json:"verdict"`
	Guidance string  `json:"guidance,omitempty"`
}

// GoalChanged moves a goal to another state. A paused goal resumes at
// RetryAt. A blocked goal has no RetryAt and resumes at an input. Cause,
// Model, and ResetsAt identify a judge run that hit an exhausted provider:
// Model is the resolved model ref of the evaluator.
type GoalChanged struct {
	State    GoalState `json:"state"`
	Reason   string    `json:"reason,omitempty"`
	RetryAt  time.Time `json:"retry_at,omitzero"`
	Cause    Cause     `json:"cause,omitempty"`
	Model    string    `json:"model,omitempty"`
	ResetsAt int64     `json:"resets_at,omitempty"`
}

// CompactionApplied replaces the records from FromSeq to ToSeq with Summary, the plain text of the summary.
// Index lists the retained tool results. Usage is the usage of the summary call.
type CompactionApplied struct {
	FromSeq   uint64 `json:"from_seq"`
	ToSeq     uint64 `json:"to_seq"`
	Summary   string `json:"summary"`
	Index     string `json:"index,omitempty"`
	ByBackend bool   `json:"by_backend"`
	Usage     Usage  `json:"usage,omitzero"`
}

// ChildSpawned records a child session, or rearms a settled one to report again.
type ChildSpawned struct {
	ChildID string `json:"child_id"`
	Agent   string `json:"agent,omitempty"`
}

// ChildSettled records the outcome of a child session.
type ChildSettled struct {
	ChildID   string  `json:"child_id"`
	Outcome   Outcome `json:"outcome"`
	ResultRef string  `json:"result_ref"`
}

// CommandRecorded records the status of a typed slash command. InputID is
// the client ID of the input that held it. A dispatched command records
// accepted, then one other status; any other command records one status.
type CommandRecorded struct {
	InputID         string          `json:"input_id"`
	Line            string          `json:"line"`
	Name            string          `json:"name"`
	Args            map[string]any  `json:"args,omitempty"`
	Status          string          `json:"status"`
	Text            string          `json:"text,omitempty"`
	Result          json.RawMessage `json:"result,omitempty"`
	ResultTruncated bool            `json:"result_truncated,omitempty"`
}

// ContextMeasured records what one model call measured: the context size,
// the usage of the call, a subscription snapshot, and the cost of the call. A
// record with a Source sets the context reading, zero included. A record with
// no Source leaves the reading as it was.
type ContextMeasured struct {
	Tokens            int64              `json:"tokens"`
	Window            int64              `json:"window"`
	WindowEstimated   bool               `json:"window_estimated,omitempty"`
	Source            string             `json:"source"`
	CacheTTLSeconds   int64              `json:"cache_ttl_seconds,omitempty"` // the prompt-cache lifetime that the call states; 0: none
	Usage             Usage              `json:"usage,omitzero"`
	SubscriptionUsage *SubscriptionUsage `json:"subscription_usage,omitempty"`
	CostUSD           *float64           `json:"cost_usd,omitempty"`
}

// BackendState records the private state of a backend: Head, which each
// record replaces, and a chain of immutable Chunk blobs of its entries. Restart
// starts a new chain. Entries and Sum describe the chain after the record.
// BlobKey alone is the older form: one blob of the head line and the entries.
type BackendState struct {
	Backend string          `json:"backend"`
	BlobKey string          `json:"blob_key,omitempty"`
	Head    json.RawMessage `json:"head,omitempty"`
	Chunk   string          `json:"chunk,omitempty"`
	Restart bool            `json:"restart,omitempty"`
	Entries int             `json:"entries,omitempty"`
	Sum     string          `json:"sum,omitempty"`
}

// ToolResultRetained points at the blob that holds a tool result that the
// history holds only as a preview. Bytes, Lines, and Head describe the blob.
type ToolResultRetained struct {
	Handle  string `json:"handle"`
	Tool    string `json:"tool"`
	BlobKey string `json:"blob_key"`
	Bytes   int    `json:"bytes"`
	Lines   int    `json:"lines"`
	Head    string `json:"head"`
}

// PrefixDeclared names the blob that holds the declared tools and prompt segment of a session.
type PrefixDeclared struct {
	BlobKey       string `json:"blob_key"`
	Bytes         int    `json:"bytes"`
	Model         string `json:"model"`
	SearchAllowed bool   `json:"search_allowed,omitempty"`
	CodeMode      bool   `json:"code_mode,omitempty"`
}

// NestedCallBytes is the most bytes of result text that a NestedCallRecorded holds.
const NestedCallBytes = 4096

// NestedCallRecorded records one call that a script of the code tool made. CallID is the ID of the call to the
// code tool, Arguments the JSON input of the nested call, and Text the first NestedCallBytes bytes of its result
// text. It holds no blob and adds nothing to the history of the session.
type NestedCallRecorded struct {
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
	Text      string          `json:"text,omitempty"`
}

// PinCodeMode is the notice of a pin that states the code mode of the session.
const PinCodeMode = "code-mode"

// PinCodeModeInput is the notice of a pin that records the code-mode text that a backend that owns the loop was sent with an input.
// The newest pin states what the kept conversation of that backend was told last.
const PinCodeModeInput = "code-mode-input"

// PinRecorded records a pin that follows At messages; no Text retires the pins of its Notice.
type PinRecorded struct {
	Notice string `json:"notice"`
	Text   string `json:"text"`
	At     int    `json:"at"`
}

// Kind returns KindSessionCreated.
func (SessionCreated) Kind() string { return KindSessionCreated }

// Kind returns KindOwnerAcquired.
func (OwnerAcquired) Kind() string { return KindOwnerAcquired }

// Kind returns KindSessionTitled.
func (SessionTitled) Kind() string { return KindSessionTitled }

// Kind returns KindSettingsChanged.
func (SettingsChanged) Kind() string { return KindSettingsChanged }

// Kind returns KindInputAdmitted.
func (InputAdmitted) Kind() string { return KindInputAdmitted }

// Kind returns KindInputPromoted.
func (InputPromoted) Kind() string { return KindInputPromoted }

// Kind returns KindInputWithdrawn.
func (InputWithdrawn) Kind() string { return KindInputWithdrawn }

// Kind returns KindTurnStarted.
func (TurnStarted) Kind() string { return KindTurnStarted }

// Kind returns KindStepStarted.
func (StepStarted) Kind() string { return KindStepStarted }

// Kind returns KindStepEnded.
func (StepEnded) Kind() string { return KindStepEnded }

// Kind returns KindItemCompleted.
func (ItemCompleted) Kind() string { return KindItemCompleted }

// Kind returns KindTurnSuspended.
func (TurnSuspended) Kind() string { return KindTurnSuspended }

// Kind returns KindTurnResumed.
func (TurnResumed) Kind() string { return KindTurnResumed }

// Kind returns KindTurnEnded.
func (TurnEnded) Kind() string { return KindTurnEnded }

// Kind returns KindRequestOpened.
func (RequestOpened) Kind() string { return KindRequestOpened }

// Kind returns KindRequestResolved.
func (RequestResolved) Kind() string { return KindRequestResolved }

// Kind returns KindGoalSet.
func (GoalSet) Kind() string { return KindGoalSet }

// Kind returns KindGoalEvaluated.
func (GoalEvaluated) Kind() string { return KindGoalEvaluated }

// Kind returns KindGoalChanged.
func (GoalChanged) Kind() string { return KindGoalChanged }

// Kind returns KindCompactionApplied.
func (CompactionApplied) Kind() string { return KindCompactionApplied }

// Kind returns KindChildSpawned.
func (ChildSpawned) Kind() string { return KindChildSpawned }

// Kind returns KindChildSettled.
func (ChildSettled) Kind() string { return KindChildSettled }

// Kind returns KindCommandRecorded.
func (CommandRecorded) Kind() string { return KindCommandRecorded }

// Kind returns KindContextMeasured.
func (ContextMeasured) Kind() string { return KindContextMeasured }

// Kind returns KindBackendState.
func (BackendState) Kind() string { return KindBackendState }

// Kind returns KindPinRecorded.
func (PinRecorded) Kind() string { return KindPinRecorded }

// Kind returns KindNestedCall.
func (NestedCallRecorded) Kind() string { return KindNestedCall }

// Kind returns KindPrefixDeclared.
func (PrefixDeclared) Kind() string { return KindPrefixDeclared }

// Kind returns KindToolResultRetained.
func (ToolResultRetained) Kind() string { return KindToolResultRetained }

// Add returns the sum of u and v.
func (u Usage) Add(v Usage) Usage {
	return Usage{u.InputTokens + v.InputTokens, u.OutputTokens + v.OutputTokens,
		u.CacheReadTokens + v.CacheReadTokens, u.CacheWriteTokens + v.CacheWriteTokens, u.WebSearchRequests + v.WebSearchRequests}
}
