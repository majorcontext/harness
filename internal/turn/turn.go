// Package turn runs one agent turn against a Backend.
package turn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	"github.com/majorcontext/harness/internal/backoff"
	"github.com/majorcontext/harness/internal/tracing"
	"github.com/majorcontext/harness/protocol"
)

// ErrRetryable marks a backend error that a new attempt of the turn can fix.
var ErrRetryable = errors.New("turn: retryable backend error")

// ErrContextOverflow marks a model call whose request passes the context window.
var ErrContextOverflow = errors.New("turn: context overflow")

// ErrExhausted marks a usage limit of the provider, such as a spent quota.
var ErrExhausted = errors.New("turn: provider usage limit reached")

// ErrStepLimit marks a turn that reached Request.MaxSteps.
var ErrStepLimit = errors.New("turn: model request limit reached")

// errStalled ends a model call that reports nothing for Limits.Idle.
var errStalled = fmt.Errorf("%w: turn: the model stream stalled", ErrRetryable)

// ErrHandoff is the cause of a turn context that a handoff ended. The next
// owner resumes the turn.
var ErrHandoff = errors.New("harness: turn handed off")

// Backend runs turns against one kind of model or agent harness.
type Backend interface {
	Capabilities(model string) Capabilities
	Run(ctx context.Context, req Request, out Sink) error
}

// Capabilities says what a backend does for a model.
type Capabilities struct {
	OwnsLoop    bool
	OwnsContext bool
	// Steering is a backend that owns the loop and calls Sink.Steer.
	Steering      bool
	ContextWindow int
	// Provider is the gen_ai.provider.name of the model. Empty: none.
	Provider string
	// WindowEstimated marks ContextWindow as the default for an unknown model.
	WindowEstimated bool
	// Efforts are the levels the model lists; none: unknown.
	Efforts []string
	// Tools names the built-in tools of a backend that owns the loop. A
	// session of that backend may allow only these and the embedder tools.
	Tools     []string
	WebSearch bool // the backend offers the native web search of the provider
	// ToolChange says that the backend changes the visible tools inside the conversation: it defers the tools that the
	// base mode hides, and renders a mode change as the removal and addition of tools.
	ToolChange bool
}

// WebSearchTool is the name of the native web search in AllowedTools.
const WebSearchTool = "web_search"

// Tool is an embedder tool. The loop runs it, or Request.Call for a backend
// that owns the loop.
type Tool interface {
	Spec() protocol.ToolSpec
	Run(ctx context.Context, call protocol.ToolCall) (protocol.ToolResult, error)
}

// Request is one turn to run.
type Request struct {
	SessionID   string
	TurnID      string
	ResumeItems []protocol.LogMessage
	Model       string
	Purpose     Purpose // Purpose names the operation that made this request.
	Settings    protocol.Settings
	// Instructions is the system prompt of the call.
	Instructions string
	// SystemBlocks preserves the system segments when set, in place of Instructions.
	SystemBlocks []string
	// SystemCacheBreakpoint selects one system block for a provider that supports it.
	SystemCacheBreakpoint *int
	// SystemOverride identifies a caller-owned session prompt for a backend that builds its own prompt.
	SystemOverride bool
	// MCPInstructions are the usage guidance of the MCP servers alone, for a backend that serves the tools to an external harness.
	MCPInstructions MCPInstructions
	// Skills is the skill segment of the session prompt, for a backend that builds its own prompt.
	Skills string
	// Sent receives the system prompt that a backend sent, when it builds its own prompt. nil: none.
	Sent func(system string)
	// Input holds the inputs that started the turn, as user messages.
	Input []protocol.LogMessage
	// History is the conversation that the model sees, Input included.
	History []protocol.LogMessage
	// Tools describes the tools that the model may call.
	Tools []protocol.ToolSpec
	// Call runs a call to one of Tools. A backend that owns the loop calls it.
	Call func(ctx context.Context, c protocol.ToolCall) protocol.ToolResult
	// MaxTokens caps the response of a call. Zero: the backend default.
	MaxTokens int
	OneShot   bool // the call belongs to no session, so a backend that owns the loop keeps none
	// AcceptCut makes a response that MaxTokens cut off the answer. Otherwise
	// the backend records no item for it and fails with a retryable error.
	AcceptCut bool
	// RetryAllowed reports whether this call may send a failed request again. Nil keeps the backend retry policy.
	RetryAllowed func() bool
	// AllowedTools restricts the tools of the turn. nil keeps every tool;
	// an empty, non-nil list keeps none.
	AllowedTools []string
	// MaxSteps caps the model requests of the turn: the loop of a backend that does not own it ends with ErrStepLimit before one more, and a backend that owns it passes the cap on. Zero: no cap.
	MaxSteps int
	// StepIndex is the next model step index of this turn.
	StepIndex int
	// Steered receives a value when a steer input waits for Sink.Steer. nil: no steer input.
	Steered <-chan struct{}
	// Ask opens the request of a call to ask_user_question; false: the result is its error.
	Ask           func(ctx context.Context, c protocol.ToolCall) (protocol.ToolResult, bool)
	SearchAllowed bool // the config and AllowedTools allow the web search; each call sets WebSearch from it
	WebSearch     bool // offers the native web search of the provider
	// Foreign reports History messages that another provider recorded.
	Foreign bool
	// Compacted says that History is the view that a compaction left.
	Compacted bool
	// Kept is the number of leading History messages that the newest compaction left. A wire that binds
	// reasoning to the content before it sends no reasoning for them. Zero: no compaction ran.
	Kept int
	// Banner is the engine status of the session. It comes from the log, so
	// every process sends the same text. Empty: none.
	Banner string
	// BannerAt is the number of messages of the history that the banner follows.
	BannerAt int
	// BaseCodeMode is the base mode of the declaration that Tools come from.
	BaseCodeMode bool
	// Pins is a copy of the engine context that the model reads inside the conversation.
	Pins []Pin
	// ModeText is the code-mode text that a backend that owns its context sends with the input that starts the turn,
	// as engine context. Empty: the backend has read the mode, or the session has none.
	ModeText string
	// TurnContext is the turn context that a backend that owns the loop sends with the input that starts the turn, as
	// engine context, in input order.
	TurnContext []string
	// WorkDir is the directory that holds the attachments that no provider takes. Empty: the session has none.
	WorkDir string
	// Blob reads the bytes of a blob part.
	Blob func(ctx context.Context, key string) ([]byte, error)
	// Params changes the model, the output cap, and the sampling of each
	// model call of a backend that does not own the loop. nil: none.
	Params func(ctx context.Context, p CallParams) CallParams
	// Temperature and TopP are the sampling values of a call. nil: the provider default.
	Temperature, TopP *float64
}

// CallParams are the parameters of one model call that a Params hook changes.
// An empty Model keeps the model of the call.
type CallParams struct {
	Model       string
	MaxTokens   int
	Temperature *float64
	TopP        *float64
}

// Delta is a piece of an item that is not complete yet.
type Delta struct {
	// Type is protocol.LogPartText or protocol.LogPartReasoning.
	Type string
	Text string
}

// Telemetry is what a backend measured during one model call.
type Telemetry struct {
	Usage protocol.Usage
	// Context is a context reading; an empty Source is none.
	Context protocol.ContextMeasured
	// SubscriptionUsage is the subscription limit snapshot of the call, or nil.
	SubscriptionUsage *protocol.SubscriptionUsage
	CostUSD           *float64
	// Call is the transport timing and shape of the call; nil: none measured.
	Call *CallMetrics
}

// Snapshot is the private state of a backend between turns: a small Head that
// each save replaces, and Entries that grow by appending.
type Snapshot struct {
	Head    json.RawMessage
	Entries []json.RawMessage
	// Kept is the number of leading Entries that are the entries of the
	// previous SaveState of the same Sink, unchanged. A save then hashes
	// only the entries after them.
	Kept int
}

// Sink receives the items of a running turn.
type Sink interface {
	// Item records one completed message. An error stops the turn.
	Item(m protocol.LogMessage) error
	// Delta streams a piece of the item that the backend calls itemID.
	Delta(itemID string, d Delta)
	// Discard tells subscribers to remove the live item. A sink keeps one
	// live item and does not use itemID.
	Discard(itemID string)
	// Alive reports model output that is not a delta yet, such as tool
	// arguments that still stream.
	Alive()
	// Telemetry adds a measurement to the turn.
	Telemetry(t Telemetry)
	// Steer takes the queued steer inputs into the turn. A backend with
	// Steering calls it at each item boundary and must use each message.
	Steer() ([]protocol.LogMessage, error)
	// State returns the saved state of backend, or a zero Snapshot.
	State(backend string) (Snapshot, error)
	// SaveState records s, and stores only the entries that it adds.
	SaveState(backend string, s Snapshot) error
	// Compacted records that the backend compacted its own context.
	Compacted(summary string) error
	// Status sends an ephemeral status frame of the running turn.
	Status(f protocol.StatusFrame)
	// Ask opens a request on the open tool call callID; Resolution reads the record that closed it.
	Ask(callID, kind string, payload json.RawMessage) error
	Resolution(id string) (protocol.RequestResolved, bool)
	// Asked returns the payload of request id as it opened.
	Asked(id string) (json.RawMessage, bool)
}

// Attacher is a Sink that stores the blob of a tool result and returns the
// blob part that names it, so a backend that owns the loop records the image
// that a bridge tool returned.
type Attacher interface {
	Attach(mediaType string, data []byte) (protocol.LogPart, error)
}

// StopToolCall is a tool call and its result.
type StopToolCall struct {
	Call   protocol.ToolCall
	Result protocol.ToolResult
}

// StopContext is the completed output of a turn through the current result.
// TurnText joins recorded assistant text parts in order without a separator.
// ToolCalls holds completed calls in result-recording order, including failed questions and the current result.
type StopContext struct {
	SessionID string
	TurnID    string
	TurnText  string
	ToolCalls []StopToolCall
}

// Limits bounds how a turn recovers from a failed model call.
type Limits struct {
	// Retries bounds the new attempts of a model call after an ErrRetryable error.
	Retries int
	// DisableRetryAfterOutput stops recovery calls after a text or reasoning delta or tool block start of each model call.
	DisableRetryAfterOutput bool
	// Idle stops a model call that reports nothing to its Sink for this
	// long. Zero or less: no limit.
	Idle time.Duration
	// Log receives the turn_metrics line of each model call. nil: slog.Default().
	Log *slog.Logger
	// Trace starts the spans of model calls and tool calls. The zero value records nothing.
	Trace tracing.Tracer
	// StopAfterTools names calls whose successful result completes the turn.
	StopAfterTools []string
	// StopAfter inspects successful results before Join hooks.
	StopAfter        func(protocol.ToolCall, protocol.ToolResult) bool
	StopAfterErrors  bool
	StopAfterContext func(protocol.ToolCall, protocol.ToolResult, StopContext) bool
}

// Turn is what a running turn reports through, bound to its turn. Started
// announces an item and returns the ID that its Delta calls name and ItemAs
// records. CompactTurn and AutoCompact return ok false when nothing folds, and
// AutoCompact also when the context is below the threshold. Only they take a ctx.
type Turn interface {
	Sink
	Started() string
	// ItemAs records m under the ID that Started returned, or under a new ID
	// when id is "".
	ItemAs(id string, m protocol.LogMessage) error
	// Attach stores a blob of a tool result and returns the blob part that names it.
	Attach(mediaType string, data []byte) (protocol.LogPart, error)
	// Settings returns the model and settings of the session now, or "".
	Settings() (string, protocol.Settings)
	// Pin pins the changed notices after at messages and returns every pin.
	Pin(ns []Notice, at int) []Pin
	CompactTurn(ctx context.Context) (history []protocol.LogMessage, kept int, ok bool, err error)
	AutoCompact(ctx context.Context) (history []protocol.LogMessage, kept int, ok bool, err error)
	Ended(err error)
}

type stepRecorder interface {
	StepStarted(index int) error
	StepEnded(index int, reason string) error
}

// Run runs req on b and reports its items and its end to to. Only the tools
// that src gives each model call reach the model. When b
// does not own the loop, Run runs the tool calls of each model call in
// order, takes the steer inputs, and calls b again until a call asks for no
// tool. Model calls run under step and tools under ctx: when only step ends,
// a running tool finishes and no new tool starts.
func Run(ctx, step context.Context, b Backend, req Request, src Source, to Turn, lim Limits) {
	to.Ended(run(ctx, step, b, req, src, to, lim))
}

// run compacts and calls the model again after a context overflow, when b
// does not own its context.
func run(ctx, step context.Context, b Backend, req Request, src Source, to Turn, lim Limits) error {
	ctx, step = withCallSequence(ctx, step, req.TurnID)
	caps := b.Capabilities(req.Model)
	if caps.OwnsLoop {
		lim.Idle, lim.Retries = 0, 0
	}
	record := recordResult(to, &req)
	stopContext := replayStopContext(req)
	stepsOut, boundaries := to.(stepRecorder)
	boundaries = boundaries && !caps.OwnsLoop && req.Purpose == PurposeTurn
	openStep, index := false, req.StepIndex
	for first, steps := true, 0; ; first = false {
		if step.Err() != nil {
			return context.Cause(step)
		}
		if !first && !caps.OwnsContext {
			if err := autoCompact(step, to, &req); err != nil {
				return err
			}
		}
		if err := adopt(b, caps, to, &req); err != nil {
			return err
		}
		s := newSink(to, lim, &stopContext)
		call, ts, err := nextCall(step, b, caps, req, src)
		if err != nil {
			return err
		}
		if first {
			if err := answerFirst(ctx, ts, to, &req, &call, record); err != nil {
				return err
			}
		}
		if boundaries && !openStep {
			if err := stepsOut.StepStarted(index); err != nil {
				return err
			}
			openStep = true
		}
		t := describe(ctx, &call, ts, to, caps.OwnsLoop, lim.Trace.Scope(ctx))
		bt := s.startEarly(ctx, step, t, caps.OwnsLoop)
		err = callModel(step, b, call, s, lim, caps.OwnsLoop)
		if errors.Is(err, ErrContextOverflow) && !caps.OwnsContext && s.fresh() && compactOverflow(step, to, &req) {
			continue
		}
		if err != nil {
			return err
		}
		steps++
		calls := toolCalls(s.items)
		if caps.OwnsLoop {
			return nil
		}
		var stop bool
		if len(calls) > 0 {
			req.History = append(req.History, s.items...)
			stop, err = runStepTools(ctx, bt, t, to, calls, lim, &stopContext, record)
			if err != nil {
				return err
			}
		}
		if boundaries {
			if err := stepsOut.StepEnded(index, s.finishReason); err != nil {
				return err
			}
			openStep = false
			index++
		}
		if stop || len(calls) == 0 {
			return nil
		}
		if req.MaxSteps > 0 && steps >= req.MaxSteps {
			return ErrStepLimit
		}
		in, err := to.Steer()
		if err != nil {
			return err
		}
		req.History = append(req.History, in...)
	}
}

type mcpCallsKey struct{}

// NextMCPCall counts one MCP tool call of the turn whose tool call runs under ctx and returns its number, from 1.
// It returns 0 outside a turn.
func NextMCPCall(ctx context.Context) int {
	if n, ok := ctx.Value(mcpCallsKey{}).(*atomic.Int64); ok {
		return int(n.Add(1))
	}
	return 0
}

func withCallSequence(ctx, step context.Context, turnID string) (context.Context, context.Context) {
	calls, mcpCalls := new(atomic.Int64), new(atomic.Int64)
	for _, c := range []*context.Context{&ctx, &step} {
		*c = context.WithValue(context.WithValue(WithID(*c, turnID), seqKey{}, calls), mcpCallsKey{}, mcpCalls)
	}
	return ctx, step
}

func recordResult(to Turn, req *Request) func(protocol.ToolCall, protocol.ToolResult) error {
	return func(c protocol.ToolCall, r protocol.ToolResult) error {
		m, err := result(to, c, r)
		if err != nil {
			return err
		}
		if err := to.Item(m); err != nil {
			return err
		}
		req.History = append(req.History, m)
		return nil
	}
}

func autoCompact(ctx context.Context, to Turn, req *Request) error {
	h, kept, ok, err := to.AutoCompact(ctx)
	if err != nil {
		return err
	}
	if ok {
		req.History, req.Kept = h, kept
	}
	return nil
}

func compactOverflow(ctx context.Context, to Turn, req *Request) bool {
	h, kept, ok, err := to.CompactTurn(ctx)
	if err != nil || !ok {
		return false
	}
	req.History, req.Kept = h, kept
	return true
}

func answerFirst(ctx context.Context, ts Toolset, to Turn, req, call *Request, record func(protocol.ToolCall, protocol.ToolResult) error) error {
	if err := answerAsks(ctx, runner{hooks: ts.Hooks, session: req.SessionID}, to, req, record); err != nil {
		return err
	}
	call.History = req.History
	return nil
}

func runStepTools(ctx context.Context, bt *batch, t runner, to Sink, calls []protocol.ToolCall, lim Limits, sc *StopContext, record func(protocol.ToolCall, protocol.ToolResult) error) (bool, error) {
	asks, calls := splitAsks(t, calls)
	stop := false
	store := func(c protocol.ToolCall, r protocol.ToolResult) error {
		if err := record(c, r); err != nil {
			return err
		}
		stop = stop || (!r.IsError && slices.Contains(lim.StopAfterTools, c.Name))
		return nil
	}
	if err := bt.run(ctx, calls, func(i int, r protocol.ToolResult) error {
		c := calls[i]
		if lim.StopAfterContext != nil {
			sc.ToolCalls = append(sc.ToolCalls, cloneStopToolCall(StopToolCall{Call: c, Result: r}))
		}
		if !r.IsError || lim.StopAfterErrors {
			if lim.StopAfter != nil && lim.StopAfter(c, r) {
				stop = true
			}
			if lim.StopAfterContext != nil {
				snapshot := *sc
				snapshot.ToolCalls = make([]StopToolCall, len(sc.ToolCalls))
				for i, call := range sc.ToolCalls {
					snapshot.ToolCalls[i] = cloneStopToolCall(call)
				}
				if lim.StopAfterContext(c, r, snapshot) {
					stop = true
				}
			}
		}
		joined := t.join(ctx, c, r)
		if err := store(c, joined); err != nil {
			return err
		}
		if lim.StopAfterContext != nil {
			joined.Blobs = nil
			sc.ToolCalls[len(sc.ToolCalls)-1].Result = joined
		}
		return nil
	}); err != nil {
		return false, err
	}
	storeAsk := func(c protocol.ToolCall, r protocol.ToolResult) error {
		if err := store(c, r); err != nil {
			return err
		}
		if lim.StopAfterContext != nil {
			r.Blobs = nil
			sc.ToolCalls = append(sc.ToolCalls, cloneStopToolCall(StopToolCall{Call: c, Result: r}))
		}
		return nil
	}
	if opened, err := openAsk(ctx, bt.step, t, to, asks, storeAsk); opened || err != nil {
		return opened, err
	}
	return stop, nil
}

func cloneStopToolCall(c StopToolCall) StopToolCall {
	c.Call.Arguments = slices.Clone(c.Call.Arguments)
	c.Result.Blobs = slices.Clone(c.Result.Blobs)
	for i := range c.Result.Blobs {
		c.Result.Blobs[i].Data = slices.Clone(c.Result.Blobs[i].Data)
	}
	return c
}

// callModel runs one model call. It calls b again, at most lim.Retries
// times, after an ErrRetryable error that came before any item. The wait is
// the advice of the provider, else backoff.Delay.
func callModel(ctx context.Context, b Backend, req Request, s *sink, lim Limits, ownsLoop bool) (err error) {
	if lim.DisableRetryAfterOutput {
		s.output = new(bool)
		req.RetryAllowed = func() bool { return !*s.output }
	}
	ctx, s.rec = begin(ctx, lim, b, req, ownsLoop)
	defer func() {
		s.rec.end(req, s.items, err)
		s.early.abort(err)
	}()
	err = watch(ctx, b, req, s, lim.Idle)
	s.rec.attempt(1, err)
	for n := 0; n < lim.Retries && s.fresh() && retryable(err); n++ {
		s.Discard("")
		if err = s.wait(ctx, n, err); err == nil {
			s.rec.retry(n + 1)
			err = watch(ctx, b, req, s, lim.Idle)
			s.rec.attempt(n+2, err)
		}
	}
	return err
}

func (s *sink) wait(ctx context.Context, attempt int, cause error) error {
	d := retryDelay(attempt+1, cause)
	s.Status(protocol.StatusFrame{Status: protocol.StatusRetrying, Attempt: attempt + 1, NextAt: time.Now().Add(d)})
	if err := sleep(ctx, d); err != nil {
		return err
	}
	s.Status(protocol.StatusFrame{Status: protocol.StatusRunning})
	return nil
}

// advice is what a provider error says about its retry.
type advice interface {
	RetryAfter() (time.Duration, bool)
	AdviceOnly() bool
}

// retryable reports whether a model call runs again after err. An error that
// the provider retries only on advice is not retryable without it.
func retryable(err error) bool {
	if !errors.Is(err, ErrRetryable) {
		return false
	}
	var a advice
	if errors.As(err, &a) {
		_, advised := a.RetryAfter()
		return advised || !a.AdviceOnly()
	}
	return true
}

// retryDelay is the wait before retry number n: the advice of the provider, else backoff.Delay.
func retryDelay(n int, cause error) time.Duration {
	var a advice
	if errors.As(cause, &a) {
		if after, ok := a.RetryAfter(); ok {
			return after
		}
	}
	return backoff.Delay(n)
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// sink collects the items of one model call and reports the rest to its Turn.
type sink struct {
	Turn
	items        []protocol.LogMessage
	finishReason string
	stopContext  *StopContext
	// output tracks text and reasoning deltas when this call disables recovery after output.
	output *bool
	// item is the item that the deltas since the last Item build, or "".
	item       string
	toolBlocks map[string]bool
	// rec reports the model call in flight.
	rec *recorder
	// early starts each tool call when the stream delivers it. nil: none starts early.
	early        *batch
	normalizeCtx context.Context
	normalized   map[string]normalizedCall
}

func newSink(to Turn, lim Limits, sc *StopContext) *sink {
	s := &sink{Turn: to}
	if lim.StopAfterContext != nil {
		s.stopContext = sc
	}
	return s
}

// CallSink is a Sink that takes each complete tool call of the model stream
// when it arrives, before the model call ends. A backend that streams
// complete tool calls reports them to a Sink that implements it, in addition
// to the assistant item that carries them at the end.
type CallSink interface {
	Call(c protocol.ToolCall)
}

// Call starts c at once, unless its turn must wait. The item that carries c still comes at the end of the model call.
func (s *sink) Call(c protocol.ToolCall) {
	if s.normalizeCtx != nil && s.normalizeCtx.Err() != nil {
		return
	}
	if s.early != nil {
		if c.ID != "" {
			c = s.normalize(c).call
		}
		if s.normalizeCtx != nil && s.normalizeCtx.Err() != nil {
			return
		}
		s.early.Call(c)
	}
}

// startEarly returns the batch of the model call, where tool calls start as the stream delivers them. A backend that owns the loop has none.
func (s *sink) startEarly(ctx, step context.Context, t runner, ownsLoop bool) *batch {
	if !ownsLoop {
		s.early = newBatch(ctx, step, t)
	}
	return s.early
}

// fresh reports whether the model call may recover without a recorded item, a started tool, or output that forbids recovery.
func (s *sink) fresh() bool {
	return (s.output == nil || !*s.output) && len(s.items) == 0 && (s.early == nil || !s.early.started())
}

// Delta streams d into the next item. The backend item ID is not used: one
// harness item can join several backend items, such as reasoning and text.
func (s *sink) Delta(_ string, d Delta) {
	if s.output != nil && d.Text != "" {
		*s.output = true
	}
	if s.item == "" {
		s.item = s.Started()
	}
	s.Turn.Delta(s.item, d)
}

// Discard removes the live item and starts no new one. Nothing happens while
// no item is live.
func (s *sink) Discard(string) {
	s.toolBlocks = nil
	s.normalized = nil
	if s.early != nil {
		s.early.failures = make(map[string]error)
		s.early.emptyFailures = nil
	}
	if s.item != "" {
		s.Turn.Discard(s.item)
		s.item = ""
	}
}

// Item records m. An assistant message completes the live item and takes its
// ID; any other message takes a new ID and leaves the live item.
func (s *sink) Item(m protocol.LogMessage) error {
	if s.normalizeCtx != nil && s.normalizeCtx.Err() != nil {
		return s.normalizeCtx.Err()
	}
	id := ""
	if m.Role == protocol.RoleAssistant {
		if s.early != nil {
			for i := range m.Parts {
				p := &m.Parts[i]
				if p.Type != protocol.LogPartToolCall {
					continue
				}
				args := p.Arguments
				if p.ArgumentsText != "" {
					args = []byte(p.ArgumentsText)
				}
				n := s.normalize(protocol.ToolCall{ID: p.CallID, Name: p.Name, Arguments: args})
				if s.normalizeCtx != nil && s.normalizeCtx.Err() != nil {
					return s.normalizeCtx.Err()
				}
				if n.changed {
					p.Arguments = n.call.Arguments
					p.ArgumentsText = string(n.call.Arguments)
				}
			}
		}
		id, s.item = s.item, ""
		s.toolBlocks = nil
	}
	if err := s.ItemAs(id, m); err != nil {
		return err
	}
	s.items = append(s.items, m)
	if s.stopContext != nil && m.Role == protocol.RoleAssistant {
		for _, part := range m.Parts {
			if part.Type == protocol.LogPartText {
				s.stopContext.TurnText += part.Text
			}
		}
	}
	return nil
}

func (s *sink) Steer() ([]protocol.LogMessage, error) {
	in, err := s.Turn.Steer()
	s.items = append(s.items, in...)
	return in, err
}

// nextCall returns the next model call of req and its tools, before describe.
// A turn, a summary, and a warm-up build their call here, so they cannot differ.
func nextCall(ctx context.Context, b Backend, caps Capabilities, req Request, src Source) (Request, Toolset, error) {
	call := req
	if err := applyParams(ctx, b, caps, req, &call); err != nil {
		return Request{}, Toolset{}, err
	}
	ts := toolsetOf(ctx, &call, src)
	call.SearchAllowed = call.SearchAllowed && (ts.SearchAllowed == nil || *ts.SearchAllowed)
	call.WebSearch = call.SearchAllowed && b.Capabilities(call.Model).WebSearch
	return call, ts, nil
}

// applyParams runs the Params hook of req and sets its result on call.
func applyParams(ctx context.Context, b Backend, caps Capabilities, req Request, call *Request) error {
	if req.Params == nil || caps.OwnsLoop {
		return nil
	}
	p := req.Params(ctx, CallParams{Model: req.Model, MaxTokens: req.MaxTokens})
	if p.Model != "" && p.Model != req.Model {
		if b.Capabilities(p.Model).OwnsLoop {
			return fmt.Errorf("turn: a chat.params hook set the model to %s, which another kind of backend runs, so this turn cannot call it", p.Model)
		}
		call.Model = p.Model
	}
	call.MaxTokens, call.Temperature, call.TopP = p.MaxTokens, p.Temperature, p.TopP
	return nil
}

// adopt sets the model and settings that the session has now on req. It fails
// when the model needs another kind of backend than caps.
func adopt(b Backend, caps Capabilities, to Turn, req *Request) error {
	if m, set := to.Settings(); m != "" {
		if b.Capabilities(m).OwnsLoop != caps.OwnsLoop {
			return fmt.Errorf("turn: the model changed to %s, which another kind of backend runs, so this turn cannot call it", m)
		}
		req.Model, req.Settings = m, set
	}
	return nil
}

type turnIDKey struct{}

// WithID returns a context that carries the turn whose call runs under it.
func WithID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, turnIDKey{}, id)
}

// ID returns the ID of the turn whose model call or tool call runs under ctx, or "".
func ID(ctx context.Context) string {
	id, _ := ctx.Value(turnIDKey{}).(string)
	return id
}
