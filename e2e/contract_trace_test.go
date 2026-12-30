package e2e

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"

	"go.majorcontext.com/harness/harnesstest"
	"go.majorcontext.com/harness/internal/testpoll"
	"go.majorcontext.com/harness/internal/tracing"
	"go.majorcontext.com/harness/protocol"
)

// traceWiring is the tracing that the runtime host takes: an in-memory provider and the log of the runtime.
type traceWiring struct {
	provider *trace.TracerProvider
	recorder *tracetest.SpanRecorder
	content  bool
	logs     *lockedBuffer
}

// tracedRuntimes maps the config path of a runtime host to its tracing.
var tracedRuntimes sync.Map

// startTraced opens h over a scripted model with tracing on. The serve host exports to a fake OTLP receiver; the
// runtime host records in memory. spans returns the spans once n have ended.
func startTraced(t *testing.T, h host, content bool, steps ...harnesstest.Step) (d *runtimeDriver, fake *harnesstest.Server, spans func(n int) []harnesstest.Span) {
	t.Helper()
	fake = harnesstest.NewAnthropic(t, steps...)
	path := writeGoalConfigWith(t, fake.URL(), scenarioConfig(nil))
	if h.runtime {
		w := &traceWiring{recorder: tracetest.NewSpanRecorder(), content: content, logs: &lockedBuffer{}}
		w.provider = trace.NewTracerProvider(trace.WithSpanProcessor(w.recorder))
		tracedRuntimes.Store(path, w)
		d = h.openIn(t, path, runtimeWorkdir(t, nil), nil).(*runtimeDriver)
		return d, fake, func(n int) []harnesstest.Span {
			testpoll.Until(t, waitBound, "the spans did not end", func() bool { return len(w.recorder.Ended()) >= n })
			var out []harnesstest.Span
			for _, s := range w.recorder.Ended() {
				out = append(out, spanOfSDK(s))
			}
			return out
		}
	}
	otlp := harnesstest.NewOTLP(t)
	env := map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": otlp.URL(), "OTEL_BSP_SCHEDULE_DELAY": "10"}
	if content {
		env["OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT"] = "true"
	}
	d = h.openIn(t, path, runtimeWorkdir(t, nil), env).(*runtimeDriver)
	return d, fake, func(n int) []harnesstest.Span {
		testpoll.Until(t, waitBound, "the spans did not arrive", func() bool { return len(otlp.Spans()) >= n })
		return otlp.Spans()
	}
}

func spanOfSDK(s trace.ReadOnlySpan) harnesstest.Span {
	out := harnesstest.Span{Name: s.Name(), Kind: "SPAN_KIND_" + strings.ToUpper(s.SpanKind().String()), TraceID: s.SpanContext().TraceID().String(), SpanID: s.SpanContext().SpanID().String(),
		Attrs: map[string]any{}, Failed: s.Status().Code == 1}
	if p := s.Parent(); p.IsValid() {
		out.ParentSpanID = p.SpanID().String()
	}
	for _, kv := range s.Attributes() {
		out.Attrs[string(kv.Key)] = kv.Value.AsInterface()
	}
	for _, l := range s.Links() {
		out.Links = append(out.Links, l.SpanContext.TraceID().String()+"-"+l.SpanContext.SpanID().String())
	}
	for _, e := range s.Events() {
		ev := harnesstest.SpanEvent{Name: e.Name, Attrs: map[string]any{}}
		for _, kv := range e.Attributes {
			ev.Attrs[string(kv.Key)] = kv.Value.AsInterface()
		}
		out.Events = append(out.Events, ev)
	}
	return out
}

// spansNamed returns the spans whose name starts with prefix, in call order.
func spansNamed(spans []harnesstest.Span, prefix string) []harnesstest.Span {
	var out []harnesstest.Span
	for _, s := range spans {
		if strings.HasPrefix(s.Name, prefix) {
			out = append(out, s)
		}
	}
	slices.SortStableFunc(out, func(a, b harnesstest.Span) int {
		x, _ := a.Attrs["harness.call_seq"].(int64)
		y, _ := b.Attrs["harness.call_seq"].(int64)
		return int(x - y)
	})
	return out
}

func wantAttrs(t *testing.T, what string, s harnesstest.Span, want map[string]any) {
	t.Helper()
	for k, v := range want {
		if got := s.Attrs[k]; got != v {
			t.Errorf("%s: %s = %#v, want %#v\n%v", what, k, got, v, s.Attrs)
		}
	}
}

const rowTraceparent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"

func traceInput(id, text string, extra map[string]any) map[string]any {
	in := map[string]any{"id": id, "parts": []protocol.Part{{Type: protocol.PartText, Text: text}}}
	for k, v := range extra {
		in[k] = v
	}
	return in
}

var toolThenAnswer = []harnesstest.Step{
	{Name: "call", Match: harnesstest.LastUserText("go"), Reply: harnesstest.Reply{
		ToolCalls: []harnesstest.ToolCall{{ID: "toolu_1", Name: "bash", Input: map[string]any{"command": "echo hi"}}}, Usage: harnesstest.Usage{Input: 11, Output: 7}}},
	{Name: "after", Match: harnesstest.LastToolResult("bash"), Reply: harnesstest.Reply{Text: "done", Usage: harnesstest.Usage{Input: 13, Output: 5}}},
}

func TestContractTraceRows(t *testing.T) {
	skipShort(t)
	rows := []struct {
		name string
		run  func(t *testing.T, h host)
	}{
		{"a_turn_with_a_tool_call_records_agent_model_and_tool_spans_that_the_request_and_the_log_name", traceRowSpans},
		{"an_input_with_a_traceparent_makes_its_turn_a_child_of_that_span_and_a_malformed_one_is_refused", traceRowLink},
		{"a_steer_input_with_a_traceparent_adds_a_link_to_the_turn_that_continues_another_trace", traceRowSteerLink},
		{"a_parent_turn_that_a_child_report_starts_is_a_child_of_the_turn_of_the_child", traceRowChildReport},
		{"a_goal_continuation_turn_is_a_child_of_the_turn_that_the_judge_evaluated", traceRowGoalContinuation},
		{"request_headers_supply_the_trace_context_of_an_input_unless_the_body_has_one_and_an_invalid_header_is_ignored", traceRowInputHeaders},
		{"request_headers_link_the_summary_call_of_a_compaction", traceRowCompactHeaders},
		{"message_content_is_off_by_default_and_recorded_as_the_details_event_when_on", traceRowContent},
		{"a_malformed_otlp_header_setting_is_reported_without_its_value", traceRowMalformedHeader},
	}
	onHosts(t, func(t *testing.T, h host) {
		for _, row := range rows {
			t.Run(row.name, func(t *testing.T) {
				t.Parallel()
				row.run(t, h)
			})
		}
	})
}

func traceRowSpans(t *testing.T, h host) {
	d, fake, spans := startTraced(t, h, false, toolThenAnswer...)
	id := runTurn(t, d, "go")
	all := spans(4)
	turn, chats, tools := spansNamed(all, "invoke_agent"), spansNamed(all, "chat "), spansNamed(all, "execute_tool ")
	if len(turn) != 1 || len(chats) != 2 || len(tools) != 1 {
		t.Fatalf("spans = %d turn, %d chat, %d tool, want 1, 2, 1: %+v", len(turn), len(chats), len(tools), all)
	}
	if turn[0].Name != "invoke_agent harness" || turn[0].Kind != "SPAN_KIND_INTERNAL" {
		t.Errorf("turn span = %q %q", turn[0].Name, turn[0].Kind)
	}
	wantAttrs(t, "turn", turn[0], map[string]any{"gen_ai.operation.name": "invoke_agent", "gen_ai.agent.name": "harness", "gen_ai.conversation.id": id})
	turnID, _ := turn[0].Attrs["harness.turn_id"].(string)
	if turnID == "" || turn[0].ParentSpanID != "" {
		t.Errorf("turn span: harness.turn_id %q, parent %q, want an id and a root", turnID, turn[0].ParentSpanID)
	}
	lines := awaitLogLines(t, d, "turn_metrics", 2)
	reqs := fake.Requests()
	for i, c := range chats {
		if !strings.HasPrefix(c.Name, "chat ") || c.ParentSpanID != turn[0].SpanID || c.TraceID != turn[0].TraceID {
			t.Errorf("chat %d = %q, parent %q, want a child of the turn", i, c.Name, c.ParentSpanID)
		}
		wantAttrs(t, "chat", c, map[string]any{"gen_ai.operation.name": "chat", "gen_ai.provider.name": "anthropic", "gen_ai.conversation.id": id,
			"harness.purpose": "turn", "harness.turn_id": turnID, "harness.call_seq": int64(i + 1)})
		if got, want := reqs[i].Header.Get("traceparent"), "00-"+c.TraceID+"-"+c.SpanID+"-01"; got != want {
			t.Errorf("request %d traceparent = %q, want %q", i, got, want)
		}
		wantFields(t, "turn_metrics", lines[i], map[string]any{"turn_id": turnID, "call_seq": float64(i + 1), "call_id": c.Attrs["harness.call_id"]})
		if n := slices.IndexFunc(c.Events, func(e harnesstest.SpanEvent) bool { return e.Name == "attempt" }); n < 0 ||
			c.Events[n].Attrs["attempt"] != int64(1) || c.Events[n].Attrs["harness.outcome"] != "ok" {
			t.Errorf("chat %d events = %+v, want an attempt event with attempt 1 and harness.outcome ok", i, c.Events)
		}
	}
	wantAttrs(t, "first chat", chats[0], map[string]any{"gen_ai.usage.input_tokens": int64(11), "gen_ai.usage.output_tokens": int64(7)})
	if tools[0].Name != "execute_tool bash" || tools[0].ParentSpanID != turn[0].SpanID {
		t.Errorf("tool span = %q, parent %q, want execute_tool bash under the turn", tools[0].Name, tools[0].ParentSpanID)
	}
	wantAttrs(t, "tool", tools[0], map[string]any{"gen_ai.operation.name": "execute_tool", "gen_ai.tool.name": "bash", "gen_ai.tool.call.id": "toolu_1", "gen_ai.tool.type": "function"})
}

func traceRowLink(t *testing.T, h host) {
	d, _, spans := startTraced(t, h, false, replyText("ok"))
	id := d.Create(t)
	path := "/sessions/" + id + "/inputs"
	for name, in := range map[string]map[string]any{
		"malformed":          {"traceparent": "00-nothex-00f067aa0ba902b7-01"},
		"all_zero_trace":     {"traceparent": "00-00000000000000000000000000000000-00f067aa0ba902b7-01"},
		"state_without_head": {"tracestate": "vendor=1"},
	} {
		res := d.call(t, http.MethodPost, path, traceInput("bad_"+name, "hi", in))
		if res.Status != http.StatusBadRequest || errorCode(t, res) != "invalid_request" {
			t.Errorf("%s: response = %d %v, want 400 invalid_request", name, res.Status, res.Body)
		}
	}
	if msgs := provPage(t, d, id); len(msgs) != 0 {
		t.Errorf("a refused input left messages: %+v", msgs)
	}
	d.expect(t, http.StatusCreated, http.MethodPost, path, traceInput("in1", "hi", map[string]any{"traceparent": rowTraceparent, "tracestate": "vendor=1"}), nil)
	d.expect(t, http.StatusOK, http.MethodPost, path, traceInput("in1", "hi", map[string]any{"traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b8-01", "tracestate": "vendor=1"}), nil)
	d.WaitIdle(t, id)
	turn := spansNamed(spans(2), "invoke_agent")
	if len(turn) != 1 || spanParent(turn[0]) != bodyLink || len(turn[0].Links) != 0 {
		t.Errorf("turn spans = %+v, want one child of the span of the traceparent of the input, with no link", turn)
	}
}

// spanParent is the "traceID-spanID" of the parent of s, or "" for a root.
func spanParent(s harnesstest.Span) string {
	if s.ParentSpanID == "" {
		return ""
	}
	return s.TraceID + "-" + s.ParentSpanID
}

func traceRowSteerLink(t *testing.T, h host) {
	d, fake, spans := startTraced(t, h, false,
		harnesstest.Step{Name: "call", Match: harnesstest.LastUserText("start"), Reply: harnesstest.Reply{Block: true, ToolCalls: []harnesstest.ToolCall{
			{ID: "toolu_1", Name: "bash", Input: map[string]any{"command": "echo hi"}}}}},
		replyText("done"))
	id := d.Create(t)
	path := "/sessions/" + id + "/inputs"
	d.expect(t, http.StatusCreated, http.MethodPost, path, traceInput("in1", "start", map[string]any{"traceparent": rowTraceparent}), nil)
	if !fake.AwaitRequests(1, waitBound) {
		t.Fatal("the turn sent no model request")
	}
	d.expect(t, http.StatusCreated, http.MethodPost, path, traceInput("in2", "more", map[string]any{"traceparent": headerTraceparent}), nil)
	fake.Release("call")
	d.WaitIdle(t, id)
	turn := spansNamed(spans(4), "invoke_agent")
	if len(turn) != 1 || spanParent(turn[0]) != bodyLink || !slices.Equal(turn[0].Links, []string{headerLink}) {
		t.Errorf("turn spans = %+v, want one child of the first input that links to the steer input", turn)
	}
}

func traceRowMalformedHeader(t *testing.T, h host) {
	if h.runtime {
		t.Skip("the Go API takes a TracerProvider and reads no OTEL_EXPORTER_OTLP_* variable")
	}
	fake := harnesstest.NewAnthropic(t)
	d := h.openIn(t, writeGoalConfigWith(t, fake.URL(), scenarioConfig(nil)), runtimeWorkdir(t, nil), map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": harnesstest.NewOTLP(t).URL(),
		"OTEL_EXPORTER_OTLP_HEADERS":  "Bearer sentinel-secret",
	}).(*runtimeDriver)
	testpoll.Until(t, waitBound, "serve did not report the malformed header setting", func() bool {
		return strings.Contains(d.Stderr(), "parse headers")
	})
	if log := d.Stderr(); strings.Contains(log, "sentinel") {
		t.Errorf("the log holds the header value:\n%s", log)
	}
}

func traceRowContent(t *testing.T, h host) {
	for _, content := range []bool{false, true} {
		d, _, spans := startTraced(t, h, content, toolThenAnswer...)
		runTurn(t, d, "go")
		all := spans(4)
		chat, tool := spansNamed(all, "chat ")[0], spansNamed(all, "execute_tool ")[0]
		i := slices.IndexFunc(chat.Events, func(e harnesstest.SpanEvent) bool { return e.Name == tracing.DetailsEvent })
		if !content {
			for _, s := range all {
				for k := range s.Attrs {
					if strings.HasPrefix(k, "gen_ai.input") || strings.HasPrefix(k, "gen_ai.output") || strings.HasPrefix(k, "gen_ai.tool.call.") && k != "gen_ai.tool.call.id" {
						t.Errorf("content off: span %q has %s", s.Name, k)
					}
				}
			}
			if i >= 0 {
				t.Errorf("content off: the chat span has the details event")
			}
			continue
		}
		if i < 0 {
			t.Fatalf("chat span events = %+v, want the details event", chat.Events)
		}
		in, _ := chat.Events[i].Attrs["gen_ai.input.messages"].(string)
		if !strings.Contains(in, `"role":"user"`) || !strings.Contains(in, `"content":"go"`) {
			t.Errorf("gen_ai.input.messages = %s, want the user message", in)
		}
		if _, ok := chat.Events[i].Attrs["gen_ai.tool.definitions"].(string); !ok {
			t.Errorf("details event attrs = %v, want the tool definitions", chat.Events[i].Attrs)
		}
		if args, _ := tool.Attrs["gen_ai.tool.call.arguments"].(string); !strings.Contains(args, "echo hi") {
			t.Errorf("gen_ai.tool.call.arguments = %q, want the command", args)
		}
	}
}

func traceRowChildReport(t *testing.T, h host) {
	d, fake, spans := startTraced(t, h, false,
		harnesstest.Step{Name: "delegate", Match: harnesstest.LastUserText("delegate"), Reply: harnesstest.Reply{ToolCalls: []harnesstest.ToolCall{
			{ID: "toolu_1", Name: "task", Input: map[string]any{"agent": "general-purpose", "prompt": "child work"}}}}},
		harnesstest.Step{Name: "child", Match: harnesstest.LastUserText("child work"), Reply: harnesstest.Reply{Text: "child done", Block: true}},
		harnesstest.Step{Name: "ack", Match: harnesstest.LastToolResult("task"), Reply: harnesstest.Reply{Text: "waiting"}},
		harnesstest.Step{Name: "after", Reply: harnesstest.Reply{Text: "parent done"}, Repeat: true})
	parent := d.Create(t)
	d.Submit(t, parent, "delegate")
	d.WaitIdle(t, parent)
	fake.Release("child")
	if !fake.AwaitRequests(4, waitBound) {
		t.Fatalf("the report did not start a parent turn: %d requests", len(fake.Requests()))
	}
	d.WaitIdle(t, parent)
	var child, parents []harnesstest.Span
	for _, s := range spansNamed(spans(8), "invoke_agent") {
		if s.Attrs["gen_ai.conversation.id"] == parent {
			parents = append(parents, s)
		} else {
			child = append(child, s)
		}
	}
	if len(child) != 1 || len(parents) != 2 {
		t.Fatalf("turn spans = %d child, %d parent, want 1, 2", len(child), len(parents))
	}
	want := child[0].TraceID + "-" + child[0].SpanID
	var reported []harnesstest.Span
	for _, p := range parents {
		if spanParent(p) == want {
			reported = append(reported, p)
		}
		if len(p.Links) != 0 {
			t.Errorf("parent turn links = %v, want none", p.Links)
		}
	}
	if len(reported) != 1 {
		t.Errorf("parent turns = %+v, want one that is a child of the turn of the child %s", parents, want)
	}
	if tool := spansNamed(spans(8), "execute_tool task"); len(tool) != 1 || spanParent(child[0]) != tool[0].TraceID+"-"+tool[0].SpanID {
		t.Errorf("child turn parent = %q, want the task call span %+v", spanParent(child[0]), tool)
	}
}

func traceRowGoalContinuation(t *testing.T, h host) {
	d, _, spans := startTraced(t, h, false, agentStep("try", "try", false), evaluatorStep("judge1", "NOT MET: say done", false),
		agentStep("finish", "done", false), evaluatorStep("judge2", "MET: said done", false))
	id := d.Create(t)
	d.SetGoal(t, id, "say done", 3, false)
	d.WaitIdle(t, id)
	turns := spansNamed(spans(6), "invoke_agent")
	if len(turns) != 2 {
		t.Fatalf("turn spans = %d, want 2", len(turns))
	}
	first, second := turns[0], turns[1]
	if spanParent(first) != "" {
		first, second = second, first
	}
	if want := first.TraceID + "-" + first.SpanID; spanParent(first) != "" || spanParent(second) != want || len(first.Links)+len(second.Links) != 0 {
		t.Errorf("parents = %q, %q, links = %v, %v, want the first turn a root and the second a child of %s, with no link", spanParent(first), spanParent(second), first.Links, second.Links, want)
	}
}

const (
	headerTraceparent = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	headerLink        = "0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331"
	bodyLink          = "4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7"
)

// postWith sends a POST with the request headers h and returns its status.
func postWith(t *testing.T, d *runtimeDriver, path string, body any, h http.Header) int {
	t.Helper()
	resp := d.send(t, t.Context(), http.MethodPost, path, body, h)
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode
}

func traceRowInputHeaders(t *testing.T, h host) {
	for _, c := range []struct {
		name   string
		body   map[string]any
		header http.Header
		parent string
	}{
		{"header_only", nil, http.Header{"Traceparent": {headerTraceparent}, "Tracestate": {"vendor=1"}}, headerLink},
		{"body_wins", map[string]any{"traceparent": rowTraceparent}, http.Header{"Traceparent": {headerTraceparent}}, bodyLink},
		{"long_tracestate", nil, http.Header{"Traceparent": {headerTraceparent}, "Tracestate": {"v=" + strings.Repeat("a", 511)}}, headerLink},
		{"invalid_header", nil, http.Header{"Traceparent": {"00-nothex-b7ad6b7169203331-01"}}, ""},
		{"state_without_head", nil, http.Header{"Tracestate": {"vendor=1"}}, ""},
	} {
		d, _, spans := startTraced(t, h, false, replyText("ok"))
		id := d.Create(t)
		if got := postWith(t, d, "/sessions/"+id+"/inputs", traceInput("in1", "hi", c.body), c.header); got != http.StatusCreated {
			t.Fatalf("%s: status = %d, want 201", c.name, got)
		}
		d.WaitIdle(t, id)
		turn := spansNamed(spans(2), "invoke_agent")
		if len(turn) != 1 || spanParent(turn[0]) != c.parent || len(turn[0].Links) != 0 {
			t.Errorf("%s: turn spans = %+v, want parent %q and no link", c.name, turn, c.parent)
		}
	}
}

func traceRowCompactHeaders(t *testing.T, h host) {
	d, _, spans := startTraced(t, h, false, replyText("ok"))
	id := runTurn(t, d, "one")
	d.Submit(t, id, "two")
	d.WaitIdle(t, id)
	header := http.Header{"Traceparent": {headerTraceparent}}
	if got := postWith(t, d, "/sessions/"+id+"/compact", map[string]any{"keep_turns": 1}, header); got != http.StatusOK {
		t.Fatalf("compact status = %d, want 200", got)
	}
	var linked []harnesstest.Span
	for _, s := range spansNamed(spans(5), "chat ") {
		if len(s.Links) > 0 {
			linked = append(linked, s)
		}
	}
	if len(linked) != 1 || linked[0].ParentSpanID != "" || !slices.Equal(linked[0].Links, []string{headerLink}) {
		t.Errorf("linked chat spans = %+v, want the root summary call linked to the header", linked)
	}
}

func TestContractTraceClaudeCodeCompactLinks(t *testing.T) {
	skipShort(t)
	rows, _ := ccCompactionRows()
	var stream []map[string]any
	for _, r := range rows {
		if r.name == "claude_code_compaction_sends_compacting_then_running_at_the_boundary" {
			stream = r.frames
		}
	}
	l := newCCLane(t, "", ccStream(t, stream...))
	l.recorder = tracetest.NewSpanRecorder()
	r := l.runtime()
	s := l.create(r)
	sc, err := tracing.Parse(headerTraceparent, "")
	if err != nil {
		t.Fatal(err)
	}
	head := s.Snapshot().HeadSeq
	if _, err := s.Compact(oteltrace.ContextWithRemoteSpanContext(t.Context(), sc), protocol.Compact{}); err != nil {
		t.Fatal(err)
	}
	for e, err := range s.Events(t.Context(), head-1) {
		if err != nil {
			t.Fatal(err)
		}
		if e.Kind == "turn.ended" && !e.Ephemeral {
			break
		}
	}
	l.close(r)
	var turn []harnesstest.Span
	for _, sp := range l.recorder.Ended() {
		turn = append(turn, spanOfSDK(sp))
	}
	turn = spansNamed(turn, "invoke_agent")
	if len(turn) != 1 || spanParent(turn[0]) != headerLink || len(turn[0].Links) != 0 {
		t.Errorf("turn spans = %+v, want one that is a child of the span context of the compaction", turn)
	}
}

func TestContractTraceClaudeCodeResponseIDs(t *testing.T) {
	skipShort(t)
	text := func(id, body string) map[string]any {
		return map[string]any{"type": "assistant", "message": map[string]any{"id": id, "role": "assistant", "content": []any{map[string]any{"type": "text", "text": body}}}}
	}
	frames := []map[string]any{
		{"type": "system", "subtype": "init", "session_id": "S", "model": "claude-haiku-4-5-20251001", "tools": []string{}},
		{"type": "stream_event", "event": map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_dropped"}}},
		text("msg_one", "a"), text("msg_one", "b"), text("msg_two", "c"),
		{"type": "result", "subtype": "success", "is_error": false, "num_turns": 2, "result": "c", "session_id": "S", "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}},
	}
	l := newCCLane(t, "", ccStream(t, frames...))
	l.recorder = tracetest.NewSpanRecorder()
	r := l.runtime()
	s := l.create(r)
	l.send(s, "i1")
	l.awaitText(s, "c")
	l.close(r)
	var spans []harnesstest.Span
	for _, sp := range l.recorder.Ended() {
		spans = append(spans, spanOfSDK(sp))
	}
	chats := spansNamed(spans, "chat ")
	if len(chats) != 1 {
		t.Fatalf("chat spans = %+v, want one", chats)
	}
	var got []any
	for _, e := range chats[0].Events {
		if e.Name == "gen_ai.response" {
			got = append(got, e.Attrs["gen_ai.response.id"])
		}
	}
	if !slices.Equal(got, []any{"msg_dropped", "msg_one", "msg_two"}) {
		t.Errorf("gen_ai.response ids = %v, want [msg_dropped msg_one msg_two]", got)
	}
}
