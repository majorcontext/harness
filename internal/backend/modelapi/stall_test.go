package modelapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.majorcontext.com/harness/internal/backend/modelapi"
	"go.majorcontext.com/harness/internal/provider"
	"go.majorcontext.com/harness/internal/provider/openaicompat"
	"go.majorcontext.com/harness/internal/turn"
	"go.majorcontext.com/harness/protocol"
)

// sseScript writes the reply to one request into w. It returns when the reply ends or ctx ends.
type sseScript func(ctx context.Context, w io.Writer)

// sseGateway is an http.RoundTripper that answers each chat request with the next script, over an in-memory pipe.
// canceled holds the time that the context of a request ended while its body was open.
type sseGateway struct {
	mu       sync.Mutex
	scripts  []sseScript
	status   []int
	starts   []time.Time
	canceled []time.Time
}

func (g *sseGateway) RoundTrip(req *http.Request) (*http.Response, error) {
	g.mu.Lock()
	n := len(g.starts)
	g.starts = append(g.starts, time.Now())
	g.canceled = append(g.canceled, time.Time{})
	script, status := g.scripts[min(n, len(g.scripts)-1)], http.StatusOK
	if n < len(g.status) && g.status[n] != 0 {
		status = g.status[n]
	}
	g.mu.Unlock()
	if status != http.StatusOK {
		body := `{"error":{"message":"Resource exhausted","type":"rate_limit_error","code":"429"}}`
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}
	pr, pw := io.Pipe()
	ctx := req.Context()
	go func() {
		script(ctx, pw)
		if ctx.Err() == nil {
			_ = pw.Close()
		}
	}()
	stop := context.AfterFunc(ctx, func() {
		g.mu.Lock()
		g.canceled[n] = time.Now()
		g.mu.Unlock()
		_ = pw.CloseWithError(context.Cause(ctx))
	})
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: &stopBody{pr, stop}, Request: req}, nil
}

type stopBody struct {
	io.ReadCloser
	stop func() bool
}

func (b *stopBody) Close() error {
	b.stop()
	return b.ReadCloser.Close()
}

func (g *sseGateway) requests() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.starts)
}

func (g *sseGateway) backend() *modelapi.Backend {
	c := &openaicompat.Client{Family: "gateway", NoKey: true, BaseURL: "http://gateway.invalid/v1", HTTPClient: &http.Client{Transport: g}}
	return modelapi.New(c, 0, nil)
}

func data(w io.Writer, payload string) { _, _ = fmt.Fprintf(w, "data: %s\n\n", payload) }

func delta(w io.Writer, d string, finish string) {
	f := "null"
	if finish != "" {
		f = `"` + finish + `"`
	}
	data(w, `{"id":"c1","choices":[{"index":0,"delta":`+d+`,"finish_reason":`+f+`}]}`)
}

func done(w io.Writer) {
	data(w, `{"id":"c1","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":3}}`)
	data(w, "[DONE]")
}

// heartbeats writes an SSE comment every 10 seconds until ctx ends.
func heartbeats(ctx context.Context, w io.Writer) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.NewTimer(10 * time.Second).C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
		}
	}
}

func thinkOnly(_ context.Context, w io.Writer) {
	delta(w, `{"role":"assistant","reasoning_content":"weighing it"}`, "")
	delta(w, `{}`, "length")
	done(w)
}

func answer(_ context.Context, w io.Writer) {
	delta(w, `{"role":"assistant","content":"whole answer"}`, "")
	delta(w, `{}`, "stop")
	done(w)
}

// turnLog is a turn.Turn that keeps the end of its turn.
type turnLog struct{ ended []error }

func (*turnLog) Item(protocol.LogMessage) error                  { return nil }
func (*turnLog) Delta(string, turn.Delta)                        {}
func (*turnLog) ItemAs(string, protocol.LogMessage) error        { return nil }
func (*turnLog) Started() string                                 { return "item" }
func (*turnLog) Attach(string, []byte) (protocol.LogPart, error) { return protocol.LogPart{}, nil }
func (*turnLog) Alive()                                          {}
func (*turnLog) Discard(string)                                  {}
func (*turnLog) Telemetry(turn.Telemetry)                        {}
func (*turnLog) Steer() ([]protocol.LogMessage, error)           { return nil, nil }
func (*turnLog) Settings() (string, protocol.Settings)           { return "", protocol.Settings{} }
func (*turnLog) Pin([]turn.Notice, int) []turn.Pin               { return nil }
func (*turnLog) Ask(string, string, json.RawMessage) error       { return nil }
func (*turnLog) Asked(string) (json.RawMessage, bool)            { return nil, false }
func (*turnLog) Resolution(string) (protocol.RequestResolved, bool) {
	return protocol.RequestResolved{}, false
}
func (*turnLog) State(string) (turn.Snapshot, error)   { return turn.Snapshot{}, nil }
func (*turnLog) SaveState(string, turn.Snapshot) error { return nil }
func (*turnLog) Compacted(string) error                { return nil }
func (*turnLog) Status(protocol.StatusFrame)           {}
func (r *turnLog) Ended(err error)                     { r.ended = append(r.ended, err) }
func (*turnLog) CompactTurn(context.Context) ([]protocol.LogMessage, int, bool, error) {
	return nil, 0, false, nil
}
func (*turnLog) AutoCompact(context.Context) ([]protocol.LogMessage, int, bool, error) {
	return nil, 0, false, nil
}

type toolList []turn.Tool

func (l toolList) Toolset(context.Context, []protocol.LogMessage, []string, string) turn.Toolset {
	return turn.Toolset{Tools: l}
}

func steerInput(text string) protocol.LogMessage {
	return protocol.LogMessage{Role: protocol.RoleUser, Parts: []protocol.LogPart{{Type: protocol.LogPartText, Text: text}}}
}

// runGateway runs one turn on g and returns its recorder and the outcome of each model_attempt line.
func runGateway(t *testing.T, g *sseGateway, tools toolList) (*turnLog, []string) {
	t.Helper()
	r := &turnLog{}
	var logs bytes.Buffer
	ctx := context.Background()
	lim := turn.Limits{Retries: 5, Idle: 300 * time.Second, Log: slog.New(slog.NewJSONHandler(&logs, nil))}
	turn.Run(ctx, ctx, g.backend(), turn.Request{Model: "gateway/model", History: []protocol.LogMessage{steerInput("go")}}, tools, r, lim)
	if len(r.ended) != 1 {
		t.Fatalf("turn ended %d times, want 1", len(r.ended))
	}
	var outcomes []string
	for line := range strings.Lines(logs.String()) {
		var rec struct{ Msg, Outcome string }
		if json.Unmarshal([]byte(line), &rec) == nil && rec.Msg == "model_attempt" {
			outcomes = append(outcomes, rec.Outcome)
		}
	}
	return r, outcomes
}

func TestAnswerWithOnlyReasoningCutAtTheOutputCapFailsWithoutAResend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &sseGateway{scripts: []sseScript{thinkOnly, answer}}
		r, outcomes := runGateway(t, g, nil)
		if g.requests() != 1 || !slices.Equal(outcomes, []string{"budget_exhausted"}) {
			t.Errorf("requests = %d, outcomes = %v, want 1 request that ended budget_exhausted", g.requests(), outcomes)
		}
		if err := r.ended[0]; !errors.Is(err, provider.ErrOutputBudgetExhausted) || errors.Is(err, turn.ErrRetryable) {
			t.Errorf("turn error = %v, want the output budget error, not retryable", err)
		}
	})
}

func TestGatewayOutputBudgetFrameFailsWithoutAResend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		frame := func(_ context.Context, w io.Writer) {
			delta(w, `{"role":"assistant","reasoning_content":"weighing it"}`, "")
			data(w, `{"is_bifrost_error":true,"status_code":400,"error":{"type":"invalid_request_error","code":"output_budget_exhausted","message":"the model spent its output budget"}}`)
		}
		g := &sseGateway{scripts: []sseScript{frame, answer}}
		r, outcomes := runGateway(t, g, nil)
		if g.requests() != 1 || !slices.Equal(outcomes, []string{"budget_exhausted"}) {
			t.Errorf("requests = %d, outcomes = %v, want 1 request that ended budget_exhausted", g.requests(), outcomes)
		}
		if err := r.ended[0]; !errors.Is(err, provider.ErrOutputBudgetExhausted) || !strings.Contains(err.Error(), provider.ErrOutputBudgetExhausted.Error()) {
			t.Errorf("turn error = %v, want the output budget error", err)
		}
	})
}

func TestStreamThatSendsOnlyHeartbeatsAfterItsFirstTokenEndsAfterThreeAttempts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stall := func(ctx context.Context, w io.Writer) {
			delta(w, `{"role":"assistant","content":"par"}`, "")
			heartbeats(ctx, w)
		}
		g := &sseGateway{scripts: []sseScript{stall}}
		r, outcomes := runGateway(t, g, nil)
		if g.requests() != 3 || !slices.Equal(outcomes, []string{"idle_timeout", "idle_timeout", "idle_timeout"}) {
			t.Errorf("requests = %d, outcomes = %v, want 3 requests that ended idle_timeout", g.requests(), outcomes)
		}
		for i := range g.starts {
			if d := g.canceled[i].Sub(g.starts[i]); d != 90*time.Second {
				t.Errorf("attempt %d ended after %s, want 90s", i+1, d)
			}
		}
		err := r.ended[0]
		if !errors.Is(err, turn.ErrStalled) || err.Error() != "the model provider stopped sending data 3 times; try again" {
			t.Errorf("turn error = %v, want the stall error after 3 attempts", err)
		}
	})
}

// counter is a tool that counts its runs.
type counter struct{ runs atomic.Int32 }

func (*counter) Spec() protocol.ToolSpec { return protocol.ToolSpec{Name: "probe"} }

func (c *counter) Run(context.Context, protocol.ToolCall) (protocol.ToolResult, error) {
	c.runs.Add(1)
	return protocol.ToolResult{Text: "ok"}, nil
}

func TestToolThatStartedBeforeAStallRunsOnceWithNoResend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stall := func(ctx context.Context, w io.Writer) {
			delta(w, `{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"probe","arguments":"{}"}}]}`, "")
			delta(w, `{}`, "tool_calls")
			heartbeats(ctx, w)
		}
		g := &sseGateway{scripts: []sseScript{stall, answer}}
		probe := &counter{}
		r, _ := runGateway(t, g, toolList{probe})
		if g.requests() != 1 || probe.runs.Load() != 1 {
			t.Errorf("requests = %d, tool runs = %d, want 1 and 1", g.requests(), probe.runs.Load())
		}
		if err := r.ended[0]; !errors.Is(err, turn.ErrStalled) {
			t.Errorf("turn error = %v, want a stall", err)
		}
	})
}

func TestRateLimitOnARetryFailsTheTurnWithItsError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		serverError := func(_ context.Context, w io.Writer) {
			delta(w, `{"role":"assistant","content":"par"}`, "")
			data(w, `{"error":{"type":"server_error","code":"server_error","message":"upstream idle"}}`)
		}
		g := &sseGateway{scripts: []sseScript{serverError, answer}, status: []int{0, http.StatusTooManyRequests}}
		r, _ := runGateway(t, g, nil)
		if g.requests() != 2 {
			t.Errorf("requests = %d, want 2", g.requests())
		}
		for i, at := range g.canceled {
			if !at.IsZero() {
				t.Errorf("attempt %d was canceled", i+1)
			}
		}
		err := r.ended[0]
		if class, _ := provider.AsRetryable(err); class != provider.RetryableRateLimited || errors.Is(err, context.Canceled) {
			t.Errorf("turn error = %v, want the rate limit of the provider", err)
		}
	})
}

func TestOneShotCallThatStallsEndsAfterThreeAttempts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stall := func(ctx context.Context, w io.Writer) {
			delta(w, `{"role":"assistant","reasoning_content":"weighing"}`, "")
			heartbeats(ctx, w)
		}
		g := &sseGateway{scripts: []sseScript{stall}}
		req := turn.Request{Model: "gateway/model", History: []protocol.LogMessage{steerInput("summarize")}}
		_, _, err := turn.Ask(context.Background(), g.backend(), req, turn.Limits{Retries: 5, Idle: 300 * time.Second})
		if g.requests() != 3 || err == nil || err.Error() != "the model provider stopped sending data 3 times; try again" {
			t.Errorf("requests = %d, error = %v, want 3 requests and the stall error", g.requests(), err)
		}
	})
}
