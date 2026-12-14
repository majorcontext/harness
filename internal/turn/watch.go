package turn

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.majorcontext.com/harness/protocol"
)

// ErrStalled marks a model call whose stream stopped sending data. A call
// retries it at most maxStallRetries times.
var ErrStalled = errors.New("turn: the model stream stalled")

// ErrBudgetExhausted marks a model call whose answer spent the whole output cap on reasoning and has no text and no
// tool call. It is not retryable.
var ErrBudgetExhausted = errors.New("turn: output budget exhausted")

// maxStallRetries bounds the retries of a model call after ErrStalled, inside Limits.Retries.
const maxStallRetries = 2

// stallsError ends a model call that stalled n times.
type stallsError struct {
	n   int
	err error
}

func (e *stallsError) Error() string {
	if e.n == 1 {
		return "the model provider stopped sending data; try again"
	}
	return fmt.Sprintf("the model provider stopped sending data %d times; try again", e.n)
}

func (e *stallsError) Unwrap() error { return e.err }

// stalls counts the stalls of one model call.
type stalls int

func (s *stalls) add(err error) {
	if errors.Is(err, ErrStalled) {
		*s++
	}
}

// spent reports whether the call may retry no further stall.
func (s stalls) spent() bool { return s > maxStallRetries }

// end returns the error that ends the call: err, or the stalls of the call when err is a stall.
func (s stalls) end(err error) error {
	if s > 0 && errors.Is(err, ErrStalled) {
		return &stallsError{n: int(s), err: err}
	}
	return err
}

// watch calls b once. With a positive idle, a call that reports nothing to
// s for idle ends with errStalled.
func watch(ctx context.Context, b Backend, req Request, s Sink, idle time.Duration) error {
	var timer *time.Timer
	if idle > 0 {
		var cancel context.CancelCauseFunc
		ctx, cancel = context.WithCancelCause(ctx)
		defer cancel(nil)
		timer = time.AfterFunc(idle, func() { cancel(errStalled) })
		defer timer.Stop()
	}
	if target, ok := s.(*sink); ok && target.early != nil {
		target.normalizeCtx = ctx
		defer func() { target.normalizeCtx = nil }()
	}
	if timer != nil {
		s = watched{s, func() { timer.Reset(idle) }}
	}
	err := b.Run(ctx, req, s)
	if errors.Is(context.Cause(ctx), errStalled) {
		return errStalled
	}
	return err
}

// watched is a Sink that calls alive on each delta, item, and Alive.
type watched struct {
	Sink
	alive func()
}

func (w watched) Item(m protocol.LogMessage) error {
	w.alive()
	return w.Sink.Item(m)
}

func (w watched) Delta(itemID string, d Delta) {
	w.alive()
	w.Sink.Delta(itemID, d)
}

func (w watched) Alive() { w.alive() }

func (w watched) Call(c protocol.ToolCall) {
	w.alive()
	if cs, ok := w.Sink.(CallSink); ok {
		cs.Call(c)
	}
}
