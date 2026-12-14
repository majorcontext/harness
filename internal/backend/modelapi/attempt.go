package modelapi

import (
	"cmp"
	"time"

	"go.majorcontext.com/harness/internal/provider"
	"go.majorcontext.com/harness/internal/turn"
)

// attempt measures the cadence of the events of one model call attempt.
type attempt struct {
	sent, first, last time.Time
	// idle is set when a keep-alive came after the last data point.
	idle             bool
	maxGap, keepOnly time.Duration
	done             *provider.Event
}

func newAttempt() *attempt {
	now := time.Now()
	return &attempt{sent: now, last: now}
}

func (a *attempt) event(ev provider.Event) {
	if ev.Keepalive {
		a.idle = true
		return
	}
	now := time.Now()
	a.mark(now)
	if a.first.IsZero() && ev.Type != provider.EventActivity {
		a.first = now
	}
	if ev.Type == provider.EventDone {
		a.done = &ev
	}
}

func (a *attempt) mark(at time.Time) {
	gap := at.Sub(a.last)
	if a.idle {
		a.keepOnly, a.idle = max(a.keepOnly, gap), false
	}
	if !a.first.IsZero() {
		a.maxGap = max(a.maxGap, gap)
	}
	a.last = at
}

func (a *attempt) metrics(err error) turn.AttemptMetrics {
	end := time.Now()
	a.mark(end)
	m := turn.AttemptMetrics{TTFT: -1, MaxGap: a.maxGap, KeepaliveOnly: a.keepOnly}
	if !a.first.IsZero() {
		m.TTFT, m.Stream = a.first.Sub(a.sent), end.Sub(a.first)
	}
	if err != nil {
		class, _ := provider.AsRetryable(err)
		m.ErrorClass = string(cmp.Or(class, "other"))
	}
	m.WireType, m.WireCode, m.RequestID = provider.WireOf(err)
	if ev := a.done; ev != nil {
		m.StopReason = string(ev.StopReason)
		m.InputTokens, m.OutputTokens = ev.Usage.InputTokens, ev.Usage.OutputTokens
		if md := ev.RequestMetadata; md != nil {
			m.RequestID = cmp.Or(m.RequestID, md.RequestID)
			if u := md.ProviderUsage; u != nil {
				m.ReasoningTokens = u.Reasoning
			}
		}
	}
	return m
}
