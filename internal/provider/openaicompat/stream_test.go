package openaicompat

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/majorcontext/harness/internal/message"
	"github.com/majorcontext/harness/internal/modelref"
	"github.com/majorcontext/harness/internal/provider"
)

// sseData formats one "data: ..." SSE line (this wire has no "event:" line).
func sseData(data string) string {
	return "data: " + data + "\n\n"
}

const sseDone = "data: [DONE]\n\n"

func testClient(t *testing.T, family string, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &Client{Family: family, APIKey: "test-key", BaseURL: srv.URL}
}

func collect(t *testing.T, s provider.Stream) []provider.Event {
	t.Helper()
	var events []provider.Event
	for {
		ev, err := s.Next()
		if err == io.EOF {
			return events
		}
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, ev)
	}
}

var streamFixture = strings.Join([]string{
	sseData(`{"id":"chatcmpl_1","model":"some/model","choices":[{"index":0,"delta":{"role":"assistant"}}]}`),
	sseData(`{"id":"chatcmpl_1","choices":[{"index":0,"delta":{"reasoning_content":"pondering"}}]}`),
	sseData(`{"id":"chatcmpl_1","choices":[{"index":0,"delta":{"content":"Run"}}]}`),
	sseData(`{"id":"chatcmpl_1","choices":[{"index":0,"delta":{"content":"ning","tool_calls":[{"index":0,"id":"old","function":{"name":"old","arguments":""}}]}}]}`),
	sseData(`{"id":"chatcmpl_1","choices":[{"index":0,"delta":{"content":" ls","tool_calls":[{"index":0,"id":"call_77","function":{"name":"bash","arguments":"{\"comm"}}]}}]}`),
	sseData(`{"id":"chatcmpl_1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"and\":\"ls\"}"}}]}}]}`),
	sseData(`{"id":"chatcmpl_1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`),
	sseData(`{"id":"chatcmpl_1","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":42}}`),
	sseDone,
}, "")

func TestStreamAssembly(t *testing.T) {
	var gotBody apiRequest
	var gotAuth, gotReferer, gotTitle string
	c := testClient(t, "openrouter", func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotReferer = r.Header.Get("HTTP-Referer")
		gotTitle = r.Header.Get("X-Title")
		if r.URL.Path != "/chat/completions" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("bad request body: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, streamFixture) //nolint:errcheck
	})
	c.ExtraHeaders = map[string]string{"HTTP-Referer": "https://harness.example", "X-Title": "harness"}

	s, err := c.Stream(context.Background(), &provider.Request{
		Model:     modelref.ModelRef{Provider: "openrouter", Model: "some/model"},
		System:    []string{"sys"},
		Messages:  []message.Message{{Role: message.RoleUser, Parts: message.Parts{&message.Text{Text: "ls please"}}}},
		MaxTokens: 30000,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	events := collect(t, s)
	var ordered []provider.EventType

	if gotAuth != "Bearer test-key" {
		t.Errorf("auth header = %q", gotAuth)
	}
	if gotReferer != "https://harness.example" || gotTitle != "harness" {
		t.Errorf("extra headers = %q %q", gotReferer, gotTitle)
	}
	if !gotBody.Stream || gotBody.Model != "some/model" {
		t.Errorf("request body: stream=%v model=%q", gotBody.Stream, gotBody.Model)
	}
	if gotBody.StreamOptions == nil || !gotBody.StreamOptions.IncludeUsage {
		t.Errorf("stream_options = %+v", gotBody.StreamOptions)
	}

	var text, reasoning string
	var toolCalls []*message.ToolCall
	var done *provider.Event
	for i := range events {
		ev := events[i]
		if ev.Type == provider.EventToolCallStarted && (ev.ToolCall == nil || ev.ToolCall.CallID != "call_77" || ev.ToolCall.Name != "bash") {
			t.Fatalf("started = %+v", ev.ToolCall)
		}
		if ev.Type == provider.EventTextDelta || ev.Type == provider.EventToolCall || ev.Type == provider.EventToolCallStarted {
			ordered = append(ordered, ev.Type)
		}
		switch ev.Type {
		case provider.EventTextDelta:
			text += ev.Text
			if ev.ID != "chatcmpl_1" {
				t.Errorf("text delta ID = %q, want chatcmpl_1", ev.ID)
			}
		case provider.EventReasoningDelta:
			reasoning += ev.Text
			if ev.ID != "chatcmpl_1" {
				t.Errorf("reasoning delta ID = %q, want chatcmpl_1", ev.ID)
			}
		case provider.EventToolCall:
			toolCalls = append(toolCalls, ev.ToolCall)
		case provider.EventDone:
			done = &events[i]
		}
	}

	if !slices.Equal(ordered, []provider.EventType{provider.EventTextDelta, provider.EventTextDelta, provider.EventTextDelta, provider.EventToolCallStarted, provider.EventToolCall}) {
		t.Fatalf("event order = %v", ordered)
	}
	if text != "Running ls" {
		t.Errorf("text = %q", text)
	}
	if reasoning != "pondering" {
		t.Errorf("reasoning = %q", reasoning)
	}
	if len(toolCalls) != 1 || toolCalls[0].CallID != "call_77" || toolCalls[0].Name != "bash" ||
		string(toolCalls[0].Arguments) != `{"command":"ls"}` {
		t.Errorf("tool calls = %+v", toolCalls)
	}
	if done == nil {
		t.Fatal("no done event")
	}
	if done.StopReason != provider.StopToolUse {
		t.Errorf("stop reason = %s", done.StopReason)
	}
	if done.Usage.InputTokens != 100 || done.Usage.OutputTokens != 42 {
		t.Errorf("usage = %+v", done.Usage)
	}
	if md := done.RequestMetadata; md == nil || md.ResponseID != "chatcmpl_1" || md.RequestBytes == 0 || md.InstructionsBytes == 0 || md.HistoryBytes == 0 ||
		md.MaxOutputTokens != 30000 || md.ProviderUsage == nil || *md.ProviderUsage != (provider.RawUsage{Input: 100, Output: 42}) {
		t.Errorf("request metadata = %+v, want response id, sizes, max tokens, and raw usage", md)
	}

	msg := done.Message
	if msg.ID != "chatcmpl_1" || msg.Role != message.RoleAssistant || len(msg.Parts) != 3 {
		t.Fatalf("message = %+v", msg)
	}
	if msg.Model.Provider != "openrouter" || msg.Model.Model != "some/model" {
		t.Errorf("message model = %+v", msg.Model)
	}
	rp, ok := msg.Parts[0].(*message.Reasoning)
	if !ok || rp.Text != "pondering" {
		t.Fatalf("part 0 = %+v", msg.Parts[0])
	}
	if len(rp.ProviderData) != 0 {
		t.Errorf("reasoning provider data = %+v, want none", rp.ProviderData)
	}
	if txt, ok := msg.Parts[1].(*message.Text); !ok || txt.Text != "Running ls" {
		t.Errorf("part 1 = %+v", msg.Parts[1])
	}
	if tc, ok := msg.Parts[2].(*message.ToolCall); !ok || tc.CallID != "call_77" ||
		string(tc.Arguments) != `{"command":"ls"}` {
		t.Errorf("part 2 = %+v", msg.Parts[2])
	}
}

// TestStreamReasoningFieldOpenRouter: some openai-compat gateways (OpenRouter)
// carry reasoning in a top-level `reasoning` delta field, not `reasoning_content`
// (DeepSeek/Bifrost). The adapter must surface both as a Reasoning part, or a
// reasoning model's output is silently lost on that gateway.
func TestStreamReasoningFieldOpenRouter(t *testing.T) {
	fixture := strings.Join([]string{
		sseData(`{"id":"or_1","model":"anthropic/claude-3.7-sonnet","choices":[{"index":0,"delta":{"reasoning":"let me "}}]}`),
		sseData(`{"id":"or_1","choices":[{"index":0,"delta":{"reasoning":"think"}}]}`),
		sseData(`{"id":"or_1","choices":[{"index":0,"delta":{"content":"42"}}]}`),
		sseData(`{"id":"or_1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`),
		sseDone,
	}, "")
	c := testClient(t, "openrouter", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, fixture) //nolint:errcheck
	})
	s, err := c.Stream(context.Background(), &provider.Request{
		Model:     modelref.ModelRef{Provider: "openrouter", Model: "anthropic/claude-3.7-sonnet"},
		Messages:  []message.Message{{Role: message.RoleUser, Parts: message.Parts{&message.Text{Text: "hi"}}}},
		MaxTokens: 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	events := collect(t, s)

	var reasoning string
	var done *provider.Event
	for i := range events {
		if events[i].Type == provider.EventReasoningDelta {
			reasoning += events[i].Text
		}
		if events[i].Type == provider.EventDone {
			done = &events[i]
		}
	}
	if reasoning != "let me think" {
		t.Errorf("reasoning deltas = %q, want %q", reasoning, "let me think")
	}
	if done == nil {
		t.Fatal("no done event")
	}
	rp, ok := done.Message.Parts[0].(*message.Reasoning)
	if !ok || rp.Text != "let me think" {
		t.Fatalf("part 0 = %+v, want Reasoning{let me think}", done.Message.Parts[0])
	}
}

// TestStreamReasoningFieldsMutuallyExclusive: a single chunk carrying BOTH
// reasoning_content and reasoning must not double-count — reasoning_content
// wins and the text appears once, not twice.
func TestStreamReasoningFieldsMutuallyExclusive(t *testing.T) {
	fixture := strings.Join([]string{
		sseData(`{"id":"x1","choices":[{"index":0,"delta":{"reasoning_content":"once","reasoning":"once"}}]}`),
		sseData(`{"id":"x1","choices":[{"index":0,"delta":{"content":"ok"}}]}`),
		sseData(`{"id":"x1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`),
		sseDone,
	}, "")
	c := testClient(t, "openrouter", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, fixture) //nolint:errcheck
	})
	s, err := c.Stream(context.Background(), &provider.Request{
		Model:     modelref.ModelRef{Provider: "openrouter", Model: "m"},
		Messages:  []message.Message{{Role: message.RoleUser, Parts: message.Parts{&message.Text{Text: "hi"}}}},
		MaxTokens: 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var done *provider.Event
	for _, ev := range collect(t, s) {
		if ev.Type == provider.EventDone {
			e := ev
			done = &e
		}
	}
	if done == nil {
		t.Fatal("no done event")
	}
	rp, ok := done.Message.Parts[0].(*message.Reasoning)
	if !ok || rp.Text != "once" {
		t.Fatalf("part 0 = %+v, want Reasoning{once} (no double-count)", done.Message.Parts[0])
	}
}

func TestStreamParallelToolCallsInterleaved(t *testing.T) {
	fixture := strings.Join([]string{
		sseData(`{"id":"chatcmpl_2","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","function":{"name":"bash","arguments":"{\"a"}}]}}]}`),
		sseData(`{"id":"chatcmpl_2","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_b","function":{"name":"read","arguments":"{\"p"}}]}}]}`),
		sseData(`{"id":"chatcmpl_2","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\":1}"}}]}}]}`),
		sseData(`{"id":"chatcmpl_2","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"ath\":2}"}}]}}]}`),
		sseData(`{"id":"chatcmpl_2","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`),
		sseDone,
	}, "")
	c := testClient(t, "openrouter", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, fixture) //nolint:errcheck
	})
	s, err := c.Stream(context.Background(), &provider.Request{
		Model:     modelref.ModelRef{Provider: "openrouter", Model: "m"},
		Messages:  []message.Message{{Role: message.RoleUser, Parts: message.Parts{&message.Text{Text: "go"}}}},
		MaxTokens: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	events := collect(t, s)

	var toolCalls []*message.ToolCall
	for _, ev := range events {
		if ev.Type == provider.EventToolCall {
			toolCalls = append(toolCalls, ev.ToolCall)
		}
	}
	if len(toolCalls) != 2 {
		t.Fatalf("tool calls = %d", len(toolCalls))
	}
	if toolCalls[0].CallID != "call_a" || string(toolCalls[0].Arguments) != `{"a":1}` {
		t.Errorf("tool call 0 = %+v", toolCalls[0])
	}
	if toolCalls[1].CallID != "call_b" || string(toolCalls[1].Arguments) != `{"path":2}` {
		t.Errorf("tool call 1 = %+v", toolCalls[1])
	}
}

func TestStreamFinishReasonMapping(t *testing.T) {
	cases := []struct {
		reason string
		want   provider.StopReason
	}{
		{"stop", provider.StopEndTurn},
		{"tool_calls", provider.StopToolUse},
		{"length", provider.StopMaxTokens},
		{"content_filter", provider.StopRefusal},
		{"mystery", provider.StopOther},
	}
	for _, tc := range cases {
		t.Run(tc.reason, func(t *testing.T) {
			fixture := strings.Join([]string{
				sseData(`{"id":"chatcmpl_3","choices":[{"index":0,"delta":{"content":"hi"}}]}`),
				sseData(`{"id":"chatcmpl_3","choices":[{"index":0,"delta":{},"finish_reason":"` + tc.reason + `"}]}`),
				sseDone,
			}, "")
			c := testClient(t, "openrouter", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, fixture) //nolint:errcheck
			})
			s, err := c.Stream(context.Background(), &provider.Request{
				Model:     modelref.ModelRef{Provider: "openrouter", Model: "m"},
				Messages:  []message.Message{{Role: message.RoleUser, Parts: message.Parts{&message.Text{Text: "hi"}}}},
				MaxTokens: 10,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			events := collect(t, s)
			done := events[len(events)-1]
			if done.Type != provider.EventDone || done.StopReason != tc.want {
				t.Errorf("done = %+v, want stop reason %s", done, tc.want)
			}
		})
	}
}

func TestStreamMissingFinishReasonUsesDone(t *testing.T) {
	// A server that omits finish_reason entirely: tool calls are still
	// emitted, at [DONE].
	fixture := strings.Join([]string{
		sseData(`{"id":"chatcmpl_4","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"bash","arguments":"{}"}}]}}]}`),
		sseDone,
	}, "")
	c := testClient(t, "openrouter", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, fixture) //nolint:errcheck
	})
	s, err := c.Stream(context.Background(), &provider.Request{
		Model:     modelref.ModelRef{Provider: "openrouter", Model: "m"},
		Messages:  []message.Message{{Role: message.RoleUser, Parts: message.Parts{&message.Text{Text: "hi"}}}},
		MaxTokens: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	events := collect(t, s)
	var sawToolCall bool
	for _, ev := range events {
		if ev.Type == provider.EventToolCall {
			sawToolCall = true
		}
	}
	if !sawToolCall {
		t.Error("expected a tool call event by [DONE]")
	}
	done := events[len(events)-1]
	if done.Type != provider.EventDone {
		t.Fatalf("last event = %+v", done)
	}
}

func TestStreamUsageTerminalChunk(t *testing.T) {
	fixture := strings.Join([]string{
		sseData(`{"id":"chatcmpl_5","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`),
		sseData(`{"id":"chatcmpl_5","choices":[],"usage":{"prompt_tokens":11,"completion_tokens":22}}`),
		sseDone,
	}, "")
	c := testClient(t, "openrouter", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, fixture) //nolint:errcheck
	})
	s, err := c.Stream(context.Background(), &provider.Request{
		Model:     modelref.ModelRef{Provider: "openrouter", Model: "m"},
		Messages:  []message.Message{{Role: message.RoleUser, Parts: message.Parts{&message.Text{Text: "hi"}}}},
		MaxTokens: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	events := collect(t, s)
	done := events[len(events)-1]
	if done.Usage.InputTokens != 11 || done.Usage.OutputTokens != 22 {
		t.Errorf("usage = %+v", done.Usage)
	}
}

func TestStreamHTTPError(t *testing.T) {
	c := testClient(t, "openrouter", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":{"message":"Invalid API key","type":"invalid_request_error","code":"invalid_api_key"}}`) //nolint:errcheck
	})
	_, err := c.Stream(context.Background(), &provider.Request{
		Model:     modelref.ModelRef{Provider: "openrouter", Model: "m"},
		Messages:  []message.Message{{Role: message.RoleUser, Parts: message.Parts{&message.Text{Text: "hi"}}}},
		MaxTokens: 10,
	})
	if err == nil || !strings.Contains(err.Error(), "Invalid API key") {
		t.Fatalf("err = %v", err)
	}
}

func TestStreamNoAPIKey(t *testing.T) {
	c := &Client{Family: "openrouter"}
	_, err := c.Stream(context.Background(), &provider.Request{
		Model:     modelref.ModelRef{Provider: "openrouter", Model: "m"},
		Messages:  []message.Message{{Role: message.RoleUser, Parts: message.Parts{&message.Text{Text: "hi"}}}},
		MaxTokens: 10,
	})
	if err == nil || !strings.Contains(err.Error(), "API key") {
		t.Fatalf("err = %v", err)
	}
}

func TestStreamNoFamily(t *testing.T) {
	c := &Client{APIKey: "test-key"}
	_, err := c.Stream(context.Background(), &provider.Request{
		Model:     modelref.ModelRef{Provider: "openrouter", Model: "m"},
		Messages:  []message.Message{{Role: message.RoleUser, Parts: message.Parts{&message.Text{Text: "hi"}}}},
		MaxTokens: 10,
	})
	if err == nil || !strings.Contains(err.Error(), "Family") {
		t.Fatalf("err = %v", err)
	}
}

func TestName(t *testing.T) {
	c := &Client{Family: "ollama"}
	if c.Name() != "ollama" {
		t.Errorf("Name() = %q", c.Name())
	}
}

// TestStreamMidStreamErrorClassifiedRetryable pins the mid-stream error
// path: an OpenAI-compat `{"error":{...}}` chunk (how OpenRouter reports an
// overload that begins after headers were already sent) must surface as an
// error — classified retryable when the code says so — never as a silent
// end-of-turn. Before the fix, stream.handle unmarshalled the chunk, found
// no choices, and returned nil: the turn just ended, indistinguishable
// from success, and the goal loop's backoff never engaged.
func TestStreamMidStreamErrorClassifiedRetryable(t *testing.T) {
	c := testClient(t, "openrouter", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, strings.Join([]string{ //nolint:errcheck
			sseData(`{"id":"chatcmpl_1","choices":[{"index":0,"delta":{"content":"partial"}}]}`),
			sseData(`{"error":{"message":"upstream overloaded, please retry","code":529}}`),
		}, ""))
	})
	s, err := c.Stream(context.Background(), &provider.Request{
		Model:    modelref.ModelRef{Provider: "openrouter", Model: "some/model"},
		Messages: []message.Message{{Role: message.RoleUser, Parts: message.Parts{&message.Text{Text: "hi"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var streamErr error
	for {
		_, err := s.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			streamErr = err
			break
		}
	}
	if streamErr == nil {
		t.Fatal("mid-stream error chunk was silently swallowed: stream ended with no error")
	}
	class, ok := provider.AsRetryable(streamErr)
	if !ok {
		t.Fatalf("mid-stream 529 not classified retryable: %v", streamErr)
	}
	if class != provider.RetryableOverloaded {
		t.Errorf("class = %q, want %q", class, provider.RetryableOverloaded)
	}
	if !strings.Contains(streamErr.Error(), "upstream overloaded") {
		t.Errorf("original message lost: %v", streamErr)
	}
}

// TestStreamMidStreamErrorStringCode pins the OTHER wire shape: OpenAI-family
// providers send string codes ("rate_limit_exceeded") or null where
// OpenRouter sends ints. A string code must not fail the chunk unmarshal
// (which would surface a generic parse error, unclassified — the swallow
// reborn one layer up); it must classify.
func TestStreamMidStreamErrorStringCode(t *testing.T) {
	c := testClient(t, "openai", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, sseData(`{"error":{"message":"slow down","type":"requests","code":"rate_limit_exceeded"}}`)) //nolint:errcheck
	})
	s, err := c.Stream(context.Background(), &provider.Request{
		Model:    modelref.ModelRef{Provider: "openai", Model: "some/model"},
		Messages: []message.Message{{Role: message.RoleUser, Parts: message.Parts{&message.Text{Text: "hi"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var streamErr error
	for {
		_, err := s.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			streamErr = err
			break
		}
	}
	if streamErr == nil {
		t.Fatal("string-code error chunk swallowed")
	}
	if strings.Contains(streamErr.Error(), "bad chunk") {
		t.Fatalf("string code failed the unmarshal instead of classifying: %v", streamErr)
	}
	class, ok := provider.AsRetryable(streamErr)
	if !ok || class != provider.RetryableRateLimited {
		t.Fatalf("class = (%q, %v), want rate_limited", class, ok)
	}
}
