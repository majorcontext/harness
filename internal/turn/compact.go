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

// Summarize makes one model call of req, from SummaryRequest, that ends with the
// question for a summary, and returns the plain summary and the usage of the
// calls. A response with no text is ErrEmptySummary. lim bounds the silence and
// the retries of a call, as it does for a turn.
func Summarize(ctx context.Context, b Backend, req Request, lim Limits) (string, protocol.Usage, error) {
	req.History = append(slices.Clone(req.History), protocol.LogMessage{Role: protocol.RoleUser,
		Parts: []protocol.LogPart{{Type: protocol.LogPartText, Text: summaryInstruction}}})
	text, usage, err := ask(ctx, b, req, lim)
	if err != nil {
		return "", usage, err
	}
	if strings.TrimSpace(text) == "" {
		return "", usage, ErrEmptySummary
	}
	return text, usage, nil
}

// Ask makes a model call of req with no tools and returns its text and usage.
func Ask(ctx context.Context, b Backend, req Request, lim Limits) (string, protocol.Usage, error) {
	req.Tools, req.Call = nil, nil
	return ask(ctx, b, req, lim)
}

func ask(ctx context.Context, b Backend, req Request, lim Limits) (_ string, _ protocol.Usage, err error) {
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
	for n := 1; ; n++ {
		var d time.Duration
		again := n <= lim.Retries && !st.spent() && a.text.Len() == 0 && retryable(err)
		if again {
			d = retryDelay(n, err)
		}
		a.rec.attempt(n-1, err, a.take(), d)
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
		return "", a.usage, err
	}
	return a.text.String(), a.usage, nil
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
