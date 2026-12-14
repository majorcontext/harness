// Package modelapi runs turns on a model API through one provider client
// per wire. It makes one model call per Run; the turn loop runs tools.
package modelapi

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"go.majorcontext.com/harness/protocol"

	"go.majorcontext.com/harness/internal/message"
	"go.majorcontext.com/harness/internal/modelmeta"
	"go.majorcontext.com/harness/internal/modelref"
	"go.majorcontext.com/harness/internal/provider"
	"go.majorcontext.com/harness/internal/turn"
)

// maxTokens caps a response that sets no cap. The Anthropic API rejects a request without a cap.
const maxTokens = 8192

// errIncomplete is a response that the output cap cut off. The turn treats it as a stream that ended before its terminal event.
var errIncomplete = errors.New("incomplete response returned, reason: max_tokens")

// errPaused ends a call that still paused after its last resume. It is not retryable: a new call runs the searches again, and bills them.
var errPaused = fmt.Errorf("incomplete response returned, reason: %s", "pause_turn")

// errFiltered is a response that the provider refused or filtered. The turn retries it, as the Codex CLI retries a content filter.
var errFiltered = errors.New("response refused or filtered by the provider")

// dataIdle bounds the wait for the next data event once a call has streamed its first one. A keep-alive does not reset it.
const dataIdle = 90 * time.Second

// errDataIdle ends a call whose stream sent no data event for dataIdle.
var errDataIdle = fmt.Errorf("%w: %w: no data for %s", turn.ErrRetryable, turn.ErrStalled, dataIdle)

// defaultContextWindow is the window, in tokens, of a model that has no
// configured window and no entry in the modelmeta table.
const defaultContextWindow = 128000

// warned holds the models that ran on the default window and have logged it, once per process.
var warned sync.Map

// Backend is a turn.Backend over one provider client.
type Backend struct {
	client provider.Provider
	// window overrides the modelmeta context window when positive.
	window int
	log    *slog.Logger
}

// New returns the Backend of client p. A positive window replaces the
// modelmeta context window of every model. A nil log is slog.Default().
func New(p provider.Provider, window int, log *slog.Logger) *Backend {
	return &Backend{client: p, window: window, log: cmp.Or(log, slog.Default())}
}

// Capabilities reports the context window of model: the configured window,
// else the modelmeta window, else defaultContextWindow marked as estimated.
// It is the only place that resolves a window.
func (b *Backend) Capabilities(model string) turn.Capabilities {
	ref, err := modelref.ParseModelRef(model)
	if err != nil {
		return turn.Capabilities{}
	}
	control, _ := b.effortControl(ref)
	caps := turn.Capabilities{Efforts: control.Levels, WebSearch: b.nativeSearch(ref.Model), ToolChange: b.toolChange(ref.Model)}
	if b.window > 0 {
		caps.ContextWindow = b.window
		return caps
	}
	window, ok := modelmeta.ContextWindow(ref)
	if ok {
		caps.ContextWindow = window
		return caps
	}
	if _, seen := warned.LoadOrStore(model, true); !seen {
		b.log.Warn("harness: the model has no known context window, so it runs on the default", "model", model, "window", defaultContextWindow)
	}
	caps.ContextWindow, caps.WindowEstimated = defaultContextWindow, true
	return caps
}

// cacheTTLSource is a provider client that states how long its API keeps an idle prompt prefix.
type cacheTTLSource interface {
	CacheLifetime() time.Duration
}

// nativeSearch reports whether the client offers the web search of its API for model.
func (b *Backend) nativeSearch(model string) bool {
	w, ok := b.client.(provider.WebSearcher)
	return ok && w.NativeWebSearch(model)
}

// toolChangeSource is a provider client that changes the visible tools inside a conversation.
type toolChangeSource interface {
	ToolChange(model string) bool
}

// toolChange reports whether the client changes the visible tools inside a conversation for model.
func (b *Backend) toolChange(model string) bool {
	s, ok := b.client.(toolChangeSource)
	return ok && s.ToolChange(model)
}

// effortSource is a provider client that knows the effort control of its models.
type effortSource interface {
	EffortControl(model string) (modelmeta.EffortControl, bool)
}

// effortControl returns the effort control of ref from the client, or false
// when the client does not know the model.
func (b *Backend) effortControl(ref modelref.ModelRef) (modelmeta.EffortControl, bool) {
	if s, ok := b.client.(effortSource); ok {
		return s.EffortControl(ref.Model)
	}
	return modelmeta.EffortControl{}, false
}

// Run makes one model call on the history of req and reports its assistant item.
// A response that the output cap cut off records no item and fails: as a retryable error when it has text or a tool call,
// else as a permanent one. A stream that sends no data for dataIdle after its first data event fails as a stall.
// A Sink that implements turn.AttemptSink gets the measure of the call when it ends.
func (b *Backend) Run(ctx context.Context, req turn.Request, out turn.Sink) (err error) {
	if req.RetryAllowed != nil {
		ctx = provider.WithRetryPermission(ctx, req.RetryAllowed)
	}
	preq, err := b.request(ctx, req)
	if err != nil {
		return err
	}
	a := newAttempt()
	if as, ok := out.(turn.AttemptSink); ok {
		defer func() { as.Attempt(a.metrics(err)) }()
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	bound := &dataBound{cancel: cancel}
	defer bound.stop()
	st, err := b.client.Stream(ctx, preq)
	if err != nil {
		return classify(err)
	}
	defer func() { _ = st.Close() }()
	for {
		// A truncated stream wraps io.EOF, so only the bare sentinel is a clean end.
		ev, err := st.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return failed(ctx, err)
		}
		a.event(ev)
		bound.event(ev)
		switch ev.Type {
		case provider.EventTextDelta:
			out.Delta(ev.ID, turn.Delta{Type: protocol.LogPartText, Text: ev.Text})
		case provider.EventReasoningDelta:
			out.Delta(ev.ID, turn.Delta{Type: protocol.LogPartReasoning, Text: ev.Text})
		case provider.EventToolCallStarted:
			out.Alive()
			if bs, ok := out.(turn.ToolBlockSink); ok && ev.ToolCall != nil {
				bs.ToolBlockStarted(toolCall(ev.ToolCall))
			}
		case provider.EventToolCall:
			out.Alive()
			if bs, ok := out.(turn.ToolBlockSink); ok && ev.ToolCall != nil {
				bs.ToolBlockAvailable(toolCall(ev.ToolCall))
			}
			if cs, ok := out.(turn.CallSink); ok && ev.ToolCall != nil {
				cs.Call(toolCall(ev.ToolCall))
			}
		case provider.EventDone:
			cut := incomplete(ev, req.AcceptCut)
			tel := b.telemetry(req.Model, ev.Usage, ev.Prompt, ev.SubscriptionUsage)
			tel.Call = callMetrics(a.sent, a.first, time.Now(), ev, cut)
			out.Telemetry(tel)
			if cut != nil {
				err := classify(cut)
				if ev.StopReason == provider.StopMaxTokens || ev.StopReason == provider.StopRefusal {
					return &turn.FinishError{Reason: string(ev.StopReason), Err: err}
				}
				return err
			}
			m := fromMessage(ev.Message)
			if len(m.Parts) > 0 {
				if err := out.Item(m); err != nil {
					return err
				}
			}
			if ev.StopReason == provider.StopPaused {
				return errPaused
			}
		default:
			out.Alive()
		}
	}
}

// CanWarm reports whether the client has a warm-up for its transport. It has
// no side effect.
func (b *Backend) CanWarm(string) bool {
	w, ok := b.client.(provider.StartupPrewarmer)
	return ok && w.StartupPrewarmEnabled()
}

// Warm prepares the transport of the client for the first model call of req.
// It does nothing when CanWarm is false.
func (b *Backend) Warm(ctx context.Context, req turn.Request) error {
	if !b.CanWarm(req.Model) {
		return nil
	}
	preq, err := b.request(ctx, req)
	if err != nil {
		return err
	}
	return b.client.(provider.StartupPrewarmer).Warm(ctx, preq)
}

// callMetrics measures a call that was sent at sentAt, streamed its first
// content at firstAt, and ended at doneAt. A call whose first event was its
// end has no stream time. cut is the error that the response ends the call with, or nil.
func callMetrics(sentAt, firstAt, doneAt time.Time, ev provider.Event, cut error) *turn.CallMetrics {
	m := &turn.CallMetrics{TTFT: firstAt.Sub(sentAt), Stream: doneAt.Sub(firstAt), StopReason: string(ev.StopReason)}
	if cut != nil {
		class, _ := provider.AsRetryable(cut)
		m.ErrorClass = string(cmp.Or(class, "other"))
	}
	if md := ev.RequestMetadata; md != nil {
		m.RequestMode = string(md.Mode)
		m.CompleteInputItems, m.SentInputItems = md.CompleteInputItems, md.SentInputItems
		m.PreviousResponseUsed, m.ChainRecovered, m.PreviousResponseID = md.PreviousResponseUsed, md.ChainRecovered, md.PreviousResponseID
		m.ChainRefusal, m.ChainRefusalDetail, m.ChainRefusalItem = string(md.ChainRefusal), md.ChainRefusalDetail, md.ChainRefusalItem
		m.ChainRefusalOffset = md.ChainRefusalOffset
		m.ChainRefusalPreviousLen, m.ChainRefusalCurrentLen = md.ChainRefusalPreviousLen, md.ChainRefusalCurrentLen
		m.ChainRefusalTool, m.ChainRefusalToolPart = md.ChainRefusalTool, md.ChainRefusalToolPart
		m.ResponseID, m.IncompleteReason = md.ResponseID, md.IncompleteReason
		if u := md.ProviderUsage; u != nil {
			m.ProviderTokens = &turn.ProviderTokens{Input: u.Input, Output: u.Output, Cached: u.Cached}
		}
		m.RequestBytes, m.InstructionsBytes, m.ToolsBytes, m.HistoryBytes = md.RequestBytes, md.InstructionsBytes, md.ToolsBytes, md.HistoryBytes
		m.MaxOutputTokens = md.MaxOutputTokens
	}
	return m
}

// telemetry reports u, and the prompt of the call as the context reading.
// A call with no prompt tokens reports no reading, so the earlier reading stays.
func (b *Backend) telemetry(model string, u provider.Usage, prompt int, sub *message.SubscriptionUsage) turn.Telemetry {
	usage := protocol.Usage{InputTokens: int64(u.InputTokens), OutputTokens: int64(u.OutputTokens),
		CacheReadTokens: int64(u.CacheReadTokens), CacheWriteTokens: int64(u.CacheWriteTokens), WebSearchRequests: int64(u.WebSearchRequests)}
	t := turn.Telemetry{Usage: usage, SubscriptionUsage: subscription(sub)}
	tokens := cmp.Or(int64(prompt), usage.InputTokens+usage.CacheReadTokens+usage.CacheWriteTokens)
	if tokens > 0 {
		caps := b.Capabilities(model)
		t.Context = protocol.ContextMeasured{Source: b.client.Name(), Tokens: tokens, Window: int64(caps.ContextWindow), WindowEstimated: caps.WindowEstimated}
		if c, ok := b.client.(cacheTTLSource); ok {
			t.Context.CacheTTLSeconds = int64(c.CacheLifetime() / time.Second)
		}
	}
	return t
}

// subscription maps the snapshot of a provider. The actor stamps the capture time.
func subscription(s *message.SubscriptionUsage) *protocol.SubscriptionUsage {
	if s == nil {
		return nil
	}
	u := &protocol.SubscriptionUsage{Provider: s.Provider, Plan: s.Plan, Windows: make([]protocol.SubscriptionUsageWindow, len(s.Windows))}
	for i, w := range s.Windows {
		u.Windows[i] = protocol.SubscriptionUsageWindow(w)
	}
	if o := s.Overage; o != nil {
		u.Overage = &protocol.SubscriptionOverage{InUse: o.InUse, Status: o.Status, ResetsAt: o.ResetsAt}
	}
	return u
}

// Close closes the pooled connections of a client that pools them. Call it
// when no Run is active. A later Run dials again.
func (b *Backend) Close() {
	if c, ok := b.client.(interface{ Close() }); ok {
		c.Close()
	}
}

// CloseStale closes the idle pooled connections that were dialed under an older revision of the credentials.
func (b *Backend) CloseStale() {
	if c, ok := b.client.(interface{ CloseStale() }); ok {
		c.CloseStale()
	}
}

func (b *Backend) request(ctx context.Context, req turn.Request) (*provider.Request, error) {
	ref, err := modelref.ParseModelRef(req.Model)
	if err != nil {
		return nil, err
	}
	effort, err := modelref.ParseEffort(req.Settings.Effort)
	if err != nil {
		return nil, err
	}
	control, _ := b.effortControl(ref)
	effort = effort.Fit(control.Levels)
	msgs := make([]message.Message, len(req.History))
	for i, m := range req.History {
		msgs[i], err = b.toMessage(ctx, req, m)
		if err != nil {
			return nil, err
		}
	}
	kept := req.Kept
	changes := b.toolChange(ref.Model)
	mode := req.BaseCodeMode
	inserted := 0
	for _, p := range req.Pins {
		pins := []message.Part{&message.EngineContext{Text: p.Text}}
		if code, ok := turn.PinnedMode(p); ok && changes {
			change := modeChange(req.Tools, mode, code)
			mode = code
			pins = pins[:0]
			if change != nil {
				pins = append(pins, change)
			}
			if turn.NoCodePin(p) {
				pins = append(pins, &message.EngineContext{Text: p.Text})
			}
		}
		for _, part := range pins {
			msgs = slices.Insert(msgs, min(p.At, len(req.History))+inserted, message.Message{Role: message.RoleUser, Parts: message.Parts{part}})
			inserted++
			if p.At < req.Kept {
				kept++
			}
		}
	}
	tools := make([]provider.ToolDef, len(req.Tools))
	toolChange := changes && slices.ContainsFunc(req.Tools, func(t protocol.ToolSpec) bool { return t.Name == turn.CodeTool })
	for i, t := range req.Tools {
		tools[i] = provider.ToolDef{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema, Deferred: changes && req.BaseCodeMode && turn.HiddenInCodeMode(t.Name)}
	}
	preq := &provider.Request{Model: ref, Messages: msgs, Tools: tools, MaxTokens: cmp.Or(req.MaxTokens, maxTokens), Effort: effort, EffortField: control.Field, BudgetTokens: control.Budget, ThinksByDefault: control.ThinksByDefault, OffThinking: control.OffThinking, ServiceTier: req.Settings.ServiceTier,
		SessionKey: req.SessionID, WebSearch: req.WebSearch && b.nativeSearch(ref.Model),
		Temperature: req.Temperature, TopP: req.TopP, OneShot: req.Purpose != turn.PurposeTurn, Kept: kept, ToolChange: toolChange}
	preq.System, preq.SystemCacheBreakpoint = slices.Clone(req.SystemBlocks), req.SystemCacheBreakpoint
	if req.SystemBlocks == nil && req.Instructions != "" {
		preq.System = []string{req.Instructions}
	}
	return preq, nil
}

// failed classifies the error that ended a stream. A stream that the data bound ended fails as a stall, and a response
// that spent its output cap on reasoning keeps the stop reason max_tokens.
func failed(ctx context.Context, err error) error {
	if errors.Is(context.Cause(ctx), errDataIdle) {
		return errDataIdle
	}
	if errors.Is(err, provider.ErrOutputBudgetExhausted) {
		return &turn.FinishError{Reason: string(provider.StopMaxTokens), Err: budgetExhausted{err}}
	}
	return classify(err)
}

// dataBound cancels a call with errDataIdle when no data event follows its last one for dataIdle. It starts at the
// first data event, and a keep-alive does not reset it.
type dataBound struct {
	t      *time.Timer
	cancel context.CancelCauseFunc
}

func (d *dataBound) event(ev provider.Event) {
	switch {
	case ev.Keepalive:
	case d.t == nil:
		d.t = time.AfterFunc(dataIdle, func() { d.cancel(errDataIdle) })
	default:
		d.t.Reset(dataIdle)
	}
}

func (d *dataBound) stop() {
	if d.t != nil {
		d.t.Stop()
	}
}

// budgetExhausted is a response that spent the output cap on reasoning. It keeps the message of its error.
type budgetExhausted struct{ error }

func (budgetExhausted) Is(target error) bool { return target == turn.ErrBudgetExhausted }

func (e budgetExhausted) Unwrap() error { return e.error }

// incomplete returns the error of a response that did not finish, or nil. A cut response with no text and no tool call
// is not retryable: the same request spends the cap on reasoning again.
func incomplete(ev provider.Event, acceptCut bool) error {
	switch ev.StopReason {
	case provider.StopMaxTokens:
		if !acceptCut {
			err := noUsage(ev.RequestMetadata, errIncomplete)
			if err == errIncomplete && !answered(ev.Message) {
				return budgetExhausted{provider.MarkPermanent(provider.ErrOutputBudgetExhausted)}
			}
			return provider.MarkStreamTruncated(err)
		}
	case provider.StopRefusal:
		return provider.MarkRetryable(errFiltered, provider.RetryableContentFilter)
	case provider.StopIncomplete:
		return provider.MarkStreamTruncated(noUsage(ev.RequestMetadata, fmt.Errorf("incomplete response returned, reason: %s", ev.IncompleteReason)))
	}
	return nil
}

// answered reports whether m has visible text or a tool call.
func answered(m *message.Message) bool {
	if m == nil {
		return false
	}
	for _, p := range m.Parts {
		switch p := p.(type) {
		case *message.Text:
			if strings.TrimSpace(p.Text) != "" {
				return true
			}
		case *message.ToolCall:
			return true
		}
	}
	return false
}

// noUsage returns err, or a message that names the likely cause when the provider answered an incomplete response with no usage.
func noUsage(md *provider.RequestMetadata, err error) error {
	if md == nil || md.IncompleteReason == "" || md.ProviderUsage != nil && (md.ProviderUsage.Input > 0 || md.ProviderUsage.Output > 0) {
		return err
	}
	return fmt.Errorf("the backend returned no output and no usage; the request is likely too large for the backend (request_bytes=%d)", md.RequestBytes)
}

func classify(err error) error {
	_, retryable := provider.AsRetryable(err)
	_, exhausted := provider.AsProviderExhausted(err)
	switch {
	case exhausted:
		return fmt.Errorf("%w: %w", turn.ErrExhausted, err)
	case provider.IsContextOverflow(err):
		return fmt.Errorf("%w: %w", turn.ErrContextOverflow, err)
	case retryable:
		return fmt.Errorf("%w: %w", turn.ErrRetryable, err)
	}
	return err
}

// modeChange returns the tool change from the mode from to the mode to over tools, or nil when no tool changes. Code
// mode hides the tools that turn.HiddenInCodeMode names.
func modeChange(tools []protocol.ToolSpec, from, to bool) *message.ToolChange {
	if from == to {
		return nil
	}
	c := &message.ToolChange{}
	for _, t := range tools {
		if !turn.HiddenInCodeMode(t.Name) {
			continue
		}
		if to {
			c.Removed = append(c.Removed, t.Name)
		} else {
			c.Added = append(c.Added, t.Name)
		}
	}
	if c.Removed == nil && c.Added == nil {
		return nil
	}
	return c
}
