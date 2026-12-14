package turn

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel/trace"

	"go.majorcontext.com/harness/internal/tracing"
	"go.majorcontext.com/harness/protocol"
)

// summaryInstruction ends the request with a user message: some models
// refuse a conversation that ends with an assistant message.
const summaryInstruction = `Summarize the conversation above so that it can be folded into one message, freeing context for future turns.

Write a concise, information-preserving summary. Preserve:
- the user's intent and goals
- decisions made and their rationale
- concrete facts a later turn depends on: file paths, commands, values, error text

Do not transcribe tool-call arguments or outputs verbatim; describe what happened and why it matters instead. Be dense; omit anything a later turn would not need.

Do not call a tool. Answer only with the summary text.`

// summaryMaxTokens caps the response of a summary call: a concise summary,
// not another turn.
const summaryMaxTokens = 1024

// ErrEmptySummary reports a summary call that returned no text.
var ErrEmptySummary = errors.New("turn: the compaction summary is empty")

// SummaryRequest returns the request that the next model call of the session
// would send, described from src as a turn describes it, with the cap of a
// summary. Summarize adds the question. Backends that cache a prefix of the
// tools, the instructions, and the history read the same prefix in both.
func SummaryRequest(ctx context.Context, b Backend, req Request, src Source) (Request, error) {
	caps := b.Capabilities(req.Model)
	req.MaxTokens = summaryMaxTokens
	call, ts, err := nextCall(ctx, b, caps, req, src)
	if err != nil {
		return Request{}, err
	}
	describe(ctx, &call, ts, nil, caps.OwnsLoop, tracing.Scope{})
	call.Call, call.Ask = nil, nil
	return call, nil
}

// Summarize makes a model call of req, from SummaryRequest, that ends with the
// question for a summary, and returns the plain summary and the usage of the
// calls. A response with no text is asked once more with the same request, as
// a thinking model can spend the cap on reasoning; a second one is
// ErrEmptySummary. lim bounds the silence and the retries of each call, as it
// does for a turn.
func Summarize(ctx context.Context, b Backend, req Request, lim Limits) (string, protocol.Usage, error) {
	req.History = append(slices.Clone(req.History), protocol.LogMessage{Role: protocol.RoleUser,
		Parts: []protocol.LogPart{{Type: protocol.LogPartText, Text: summaryInstruction}}})
	var (
		total     protocol.Usage
		reasoning int
		text      string
		err       error
		calls     int
	)
	for calls < 2 {
		calls++
		var o oneShot
		o, err = ask(ctx, b, req, lim)
		total, reasoning, text = total.Add(o.usage), reasoning+o.reasoning, o.text
		if err == nil && strings.TrimSpace(text) == "" {
			err = ErrEmptySummary
		}
		if !errors.Is(err, ErrEmptySummary) {
			break
		}
	}
	logSummary(ctx, lim, req, summaryOutcome(err, calls), calls, total, reasoning)
	if err != nil {
		return "", total, err
	}
	return text, total, nil
}

// summaryOutcome names how the summary calls of a compaction ended: ok,
// empty_retry_ok (an empty first summary, then a summary), empty_twice, or error.
func summaryOutcome(err error, calls int) string {
	switch {
	case err == nil && calls == 1:
		return "ok"
	case err == nil:
		return "empty_retry_ok"
	case errors.Is(err, ErrEmptySummary):
		return "empty_twice"
	}
	return "error"
}

// logSummary logs the compaction_summary line, which holds no content, and adds
// its event to the span of ctx.
func logSummary(ctx context.Context, lim Limits, req Request, outcome string, calls int, u protocol.Usage, reasoning int) {
	args := []any{"session_id", req.SessionID}
	if req.TurnID != "" {
		args = append(args, "turn_id", req.TurnID)
	}
	args = append(args,
		"model", req.Model,
		"outcome", outcome,
		"calls", calls,
		"output_tokens", u.OutputTokens,
		"reasoning_tokens", reasoning,
	)
	cmp.Or(lim.Log, slog.Default()).Info("compaction_summary", args...)
	span := trace.SpanFromContext(ctx)
	if span.IsRecording() {
		span.AddEvent("compaction_summary", trace.WithAttributes(tracing.Pairs("harness.compaction.", args, summarySkip)...))
	}
}

var summarySkip = map[string]bool{"session_id": true, "turn_id": true, "model": true}

// Ask makes a model call of req with no tools and returns its text and usage.
func Ask(ctx context.Context, b Backend, req Request, lim Limits) (string, protocol.Usage, error) {
	req.Tools, req.Call = nil, nil
	o, err := ask(ctx, b, req, lim)
	return o.text, o.usage, err
}

// oneShot is the outcome of ask: the text, the usage, and the reasoning tokens that the attempts measured.
type oneShot struct {
	text      string
	usage     protocol.Usage
	reasoning int
}

func ask(ctx context.Context, b Backend, req Request, lim Limits) (_ oneShot, err error) {
	req.Input, req.Steered = nil, nil
	req.AcceptCut, req.OneShot = true, true
	ownsLoop := b.Capabilities(req.Model).OwnsLoop
	if ownsLoop {
		lim.Retries = 0
	}
	system, next := req.Instructions, req.Sent
	req.Sent = func(s string) {
		system = s
		if next != nil {
			next(s)
		}
	}
	start := time.Now()
	var a answer
	ctx, a.rec = begin(ctx, lim, b, req, ownsLoop)
	defer func() { a.rec.end(req, a.items, err) }()
	err = watch(ctx, b, req, &a, lim.Idle)
	var st stalls
	st.add(err)
	reasoning := 0
	for n := 1; ; n++ {
		var d time.Duration
		again := n <= lim.Retries && !st.spent() && a.text.Len() == 0 && retryable(err)
		if again {
			d = retryDelay(n, err)
		}
		m := a.take()
		reasoning += m.ReasoningTokens
		a.rec.attempt(n-1, err, m, d)
		if !again {
			break
		}
		if err = sleep(ctx, d); err != nil {
			break
		}
		a.rec.retry(n)
		err = watch(ctx, b, req, &a, lim.Idle)
		st.add(err)
	}
	err = st.end(err)
	logOneShot(cmp.Or(lim.Log, slog.Default()), req, system, a.text.String(), a.usage, err, time.Since(start))
	if err != nil {
		return oneShot{usage: a.usage, reasoning: reasoning}, err
	}
	return oneShot{a.text.String(), a.usage, reasoning}, nil
}

// answer is the Sink of ask. It keeps the text and the usage.
type answer struct {
	text  strings.Builder
	items []protocol.LogMessage
	usage protocol.Usage
	rec   *recorder
	measured
}

func (a *answer) Item(m protocol.LogMessage) error {
	a.items = append(a.items, m)
	for _, p := range m.Parts {
		if p.Type == protocol.LogPartText {
			a.text.WriteString(p.Text)
		}
	}
	return nil
}

func (a *answer) Telemetry(t Telemetry) {
	if t.Call != nil {
		a.rec.record(t)
	}
	a.usage = a.usage.Add(t.Usage)
}

func (*answer) Delta(string, Delta)                   {}
func (*answer) Alive()                                {}
func (*answer) Discard(string)                        {}
func (*answer) Steer() ([]protocol.LogMessage, error) { return nil, nil }
func (*answer) State(string) (Snapshot, error)        { return Snapshot{}, nil }
func (*answer) SaveState(string, Snapshot) error      { return nil }
func (*answer) Compacted(string) error                { return nil }
func (*answer) Status(protocol.StatusFrame)           {}

func (*answer) Ask(string, string, json.RawMessage) error {
	return errors.New("turn: a model call with no tools opens no request")
}

func (*answer) Asked(string) (json.RawMessage, bool) { return nil, false }

func (*answer) Resolution(string) (protocol.RequestResolved, bool) {
	return protocol.RequestResolved{}, false
}
