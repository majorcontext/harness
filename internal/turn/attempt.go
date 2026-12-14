package turn

import (
	"context"
	"errors"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"go.majorcontext.com/harness/internal/tracing"
)

// AttemptMetrics is what a backend measured of one attempt of a model call, whatever its end. It holds no content.
type AttemptMetrics struct {
	// TTFT is the time from the request to its first content, negative when none came. Stream is the time from that content to the end.
	TTFT, Stream time.Duration
	// MaxGap is the longest time between two data events after the first content, or between the last one and the end.
	// KeepaliveOnly is the longest time between two data points (the request, a data event, the end) in which only keep-alives came.
	MaxGap, KeepaliveOnly time.Duration
	// StopReason is the stop reason as the backend maps it. ErrorClass is the retryable class of a failed attempt, or "other".
	StopReason, ErrorClass string
	// WireType and WireCode are the type and code of the error that the provider sent. RequestID is the id that the upstream gave the request.
	WireType, WireCode, RequestID              string
	InputTokens, OutputTokens, ReasoningTokens int
}

// AttemptSink is a Sink that takes the measure of each attempt of a model call when the attempt ends.
type AttemptSink interface {
	Attempt(m AttemptMetrics)
}

type measured struct{ m *AttemptMetrics }

// Attempt keeps m for the model_attempt line of the attempt that ends.
func (s *measured) Attempt(m AttemptMetrics) { s.m = &m }

// take returns the measure of the attempt that ended, or an empty one when the backend reported none.
func (s *measured) take() AttemptMetrics {
	m := s.m
	s.m = nil
	if m == nil {
		return AttemptMetrics{TTFT: -1}
	}
	return *m
}

func (w watched) Attempt(m AttemptMetrics) {
	if as, ok := w.Sink.(AttemptSink); ok {
		as.Attempt(m)
	}
}

// attempt logs the model_attempt line of attempt n, counted from 0, and adds
// its event to the span. wait is the time before the next attempt, 0 when none follows.
func (r *recorder) attempt(n int, err error, m AttemptMetrics, wait time.Duration) {
	if r.span == nil {
		return
	}
	args := attemptArgs(r.call, n, err, m, wait)
	r.log.Info("model_attempt", args...)
	attrs := append([]attribute.KeyValue{attribute.Int("attempt", n+1)}, tracing.Pairs("harness.", args, attemptSkip)...)
	if err != nil {
		attrs = append(attrs, attribute.String("error.type", errorType(err)))
	}
	r.span.AddEvent("attempt", trace.WithAttributes(attrs...))
}

var attemptSkip = map[string]bool{"session_id": true, "turn_id": true, "call_id": true, "call_seq": true, "attempt": true, "provider": true, "model": true}

func attemptArgs(c callInfo, n int, err error, m AttemptMetrics, wait time.Duration) []any {
	provider, _, _ := strings.Cut(c.model, "/")
	ttft := m.TTFT.Milliseconds()
	if m.TTFT < 0 {
		ttft = -1
	}
	args := []any{"session_id", c.sessionID, "call_id", c.callID}
	if c.turnID != "" {
		args = append(args, "turn_id", c.turnID, "call_seq", c.seq)
	}
	args = append(args,
		"attempt", n,
		"provider", provider,
		"model", c.model,
		"outcome", attemptOutcome(err, m.StopReason),
		"retryable", retryable(err),
		"retry_wait_ms", wait.Milliseconds(),
		"ttft_ms", ttft,
		"stream_ms", m.Stream.Milliseconds(),
		"max_gap_ms", m.MaxGap.Milliseconds(),
		"keepalive_only_ms", m.KeepaliveOnly.Milliseconds(),
		"input_tokens", m.InputTokens,
		"output_tokens", m.OutputTokens,
		"reasoning_tokens", m.ReasoningTokens,
	)
	for _, kv := range []struct{ k, v string }{
		{"stop_reason", m.StopReason}, {"error_class", m.ErrorClass}, {"wire_error_type", m.WireType},
		{"wire_error_code", m.WireCode}, {"upstream_request_id", m.RequestID},
	} {
		if kv.v != "" {
			args = append(args, kv.k, kv.v)
		}
	}
	return args
}

// attemptOutcome names how an attempt ended: ok, budget_exhausted (the output cap with no answer), truncated (the
// output cap or an incomplete response), idle_timeout (a stall), cancelled, or error.
func attemptOutcome(err error, stop string) string {
	switch {
	case errors.Is(err, ErrBudgetExhausted):
		return "budget_exhausted"
	case stop == "max_tokens" || stop == "incomplete":
		return "truncated"
	case err == nil:
		return "ok"
	case errors.Is(err, ErrStalled):
		return "idle_timeout"
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return "cancelled"
	}
	return "error"
}
