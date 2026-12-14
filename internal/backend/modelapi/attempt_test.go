package modelapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"go.majorcontext.com/harness/protocol"

	"go.majorcontext.com/harness/internal/provider/openaicompat"
	"go.majorcontext.com/harness/internal/turn"
)

type sseLine struct {
	after time.Duration
	line  string
}

type sseTransport []sseLine

func (f sseTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	pr, pw := io.Pipe()
	context.AfterFunc(r.Context(), func() { _ = pw.CloseWithError(context.Cause(r.Context())) })
	go func() {
		for _, l := range f {
			if l.after > 0 {
				select {
				case <-time.NewTimer(l.after).C:
				case <-r.Context().Done():
					return
				}
			}
			if _, err := io.WriteString(pw, l.line+"\n\n"); err != nil {
				return
			}
		}
		_ = pw.Close()
	}()
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"X-Request-Id": {"req_1"}}, Body: pr, Request: r}, nil
}

const (
	sseText      = `data: {"id":"r1","choices":[{"delta":{"content":"hi"}}]}`
	sseFinish    = `data: {"id":"r1","choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":4,"completion_tokens_details":{"reasoning_tokens":3}}}`
	sseDone      = `data: [DONE]`
	sseKeepalive = `: keepalive`
)

func TestModelAttemptLineMeasuresEachEnding(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines sseTransport
		want  map[string]any
	}{
		{"ok", sseTransport{{time.Second, sseText}, {time.Second, sseFinish}, {0, sseDone}},
			map[string]any{"outcome": "ok", "ttft_ms": 1000.0, "max_gap_ms": 1000.0, "keepalive_only_ms": 0.0, "retryable": false,
				"stop_reason": "end_turn", "reasoning_tokens": 3.0, "output_tokens": 4.0, "upstream_request_id": "req_1"}},
		{"stall ends at the data bound", sseTransport{{9500 * time.Millisecond, sseText},
			{120 * time.Second, `data: {"error":{"type":"server_error","code":"server_error","message":"x"}}`}},
			map[string]any{"outcome": "idle_timeout", "ttft_ms": 9500.0, "max_gap_ms": 90000.0, "keepalive_only_ms": 0.0, "retryable": true}},
		{"server error", sseTransport{{9500 * time.Millisecond, sseText},
			{60 * time.Second, `data: {"error":{"type":"server_error","code":"server_error","message":"x"}}`}},
			map[string]any{"outcome": "error", "ttft_ms": 9500.0, "max_gap_ms": 60000.0, "keepalive_only_ms": 0.0, "retryable": true,
				"error_class": "server_error", "wire_error_type": "server_error", "wire_error_code": "server_error", "upstream_request_id": "req_1"}},
		{"gateway budget error", sseTransport{{time.Second, sseText},
			{time.Second, `data: {"is_bifrost_error":true,"status_code":400,"error":{"type":"invalid_request_error","code":"output_budget_exhausted","message":"x"}}`}},
			map[string]any{"outcome": "budget_exhausted", "max_gap_ms": 1000.0, "keepalive_only_ms": 0.0, "retryable": false,
				"error_class": "other", "wire_error_type": "invalid_request_error", "wire_error_code": "output_budget_exhausted"}},
		{"keepalives then data", sseTransport{{10 * time.Second, sseKeepalive}, {20 * time.Second, sseKeepalive}, {30 * time.Second, sseKeepalive},
			{5 * time.Second, sseText}, {0, sseFinish}, {0, sseDone}},
			map[string]any{"outcome": "ok", "ttft_ms": 65000.0, "max_gap_ms": 0.0, "keepalive_only_ms": 65000.0, "retryable": false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				line := modelAttempt(t, tc.lines)
				for k, v := range tc.want {
					if line[k] != v {
						t.Errorf("%s = %#v, want %#v\n%v", k, line[k], v, line)
					}
				}
			})
		})
	}
}

func modelAttempt(t *testing.T, lines sseTransport) map[string]any {
	var logs bytes.Buffer
	client := &openaicompat.Client{Family: "bifrost", BaseURL: "http://gateway", NoKey: true, HTTPClient: &http.Client{Transport: lines}}
	req := turn.Request{SessionID: "s1", Model: "bifrost/m", History: []protocol.LogMessage{{Role: protocol.RoleUser, Parts: []protocol.LogPart{{Type: protocol.LogPartText, Text: "q"}}}}}
	_, _, _ = turn.Ask(context.Background(), New(client, 0, nil), req, turn.Limits{Log: slog.New(slog.NewJSONHandler(&logs, nil))})
	var found []map[string]any
	for sc := bufio.NewScanner(&logs); sc.Scan(); {
		var m map[string]any
		if json.Unmarshal(sc.Bytes(), &m) == nil && m["msg"] == "model_attempt" {
			found = append(found, m)
		}
	}
	if len(found) != 1 {
		t.Fatalf("model_attempt lines = %d, want 1\n%s", len(found), logs.String())
	}
	return found[0]
}
