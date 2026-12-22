package e2e

import (
	"net/http"
	"reflect"
	"strings"
	"testing"

	"go.majorcontext.com/harness/harnesstest"
	"go.majorcontext.com/harness/protocol"
)

var mcpCallIDRows = map[string]runtimeRow{
	"mcp_tool_call_sends_its_call_id_beside_the_trace_context": sameAsServe(),
	"mcp_forwarded_and_nested_calls_send_their_call_ids":       sameAsServe(),
	"claudecode_mcp_calls_send_the_call_ids_of_the_log":        sameAsServe(),
}

func callIDMeta(id string) map[string]any { return map[string]any{"harness/callId": id} }

// expectCallIDs checks the harness/callId of each call that the server got, and that the log of the session holds a
// tool call with that ID. A nested ID is the logged ID of its code call and a slot.
type expectCallIDs struct {
	as, server string
	want       []string
}

func (a expectCallIDs) run(t *testing.T, r *run) {
	t.Helper()
	var got []string
	for _, c := range mcpFixture(t, r, a.server).Calls() {
		id, _ := c.Meta["harness/callId"].(string)
		got = append(got, id)
	}
	if !reflect.DeepEqual(got, a.want) {
		t.Fatalf("harness/callId of the calls = %q, want %q", got, a.want)
	}
	d, ok := r.drv.(*runtimeDriver)
	if !ok {
		d = claudeDriverOf(t, r).laneHost.(*runtimeDriver)
	}
	logged := map[string]bool{}
	for _, ev := range d.events(t, r.id(t, a.as)) {
		if ev.Kind != protocol.KindItemCompleted {
			continue
		}
		for _, p := range decodeEvent[protocol.ItemCompleted](t, ev).Message.Parts {
			if p.Type == protocol.LogPartToolCall {
				logged[p.CallID] = true
			}
		}
	}
	for _, id := range got {
		if parent, _, _ := strings.Cut(id, "."); !logged[parent] {
			t.Errorf("the log holds no tool call %q: %v", parent, logged)
		}
	}
}

type submitTraced struct{ as, text string }

func (a submitTraced) run(t *testing.T, r *run) {
	t.Helper()
	r.drv.(*runtimeDriver).expect(t, http.StatusCreated, http.MethodPost, "/sessions/"+r.id(t, a.as)+"/inputs",
		traceInput("in1", a.text, map[string]any{"traceparent": rowTraceparent, "tracestate": "vendor=1"}), nil)
}

func TestContractMCPCallID(t *testing.T) {
	weather := mcpServerDef{name: "weather", spec: mcpWeather(""), noListChanged: true}
	forward := map[string]any{"action": "call", "tool": "mcp__weather__forecast", "arguments": map[string]any{"city": "Oslo"}}
	script := map[string]any{"script": `mcp__weather__forecast(city="Oslo")`}
	runScenarios(t, []scenario{
		{
			name:  "mcp_tool_call_sends_its_call_id_beside_the_trace_context",
			setup: mcpSetup(nil, weather),
			model: toolChain(mcpTool("weather", "forecast", "city", "Oslo")),
			actions: []action{create{as: "a"}, submitTraced{as: "a", text: "go"}, waitIdle{as: "a"},
				expectCallIDs{as: "a", server: "weather", want: []string{"toolu_1"}},
				expectMCPCalls{server: "weather", want: []harnesstest.MCPCall{{Method: "tools/call", Name: "forecast",
					Args: map[string]any{"city": "Oslo"}, Authorization: mcpToken,
					Meta: map[string]any{"traceparent": rowTraceparent, "tracestate": "vendor=1", "harness/callId": "toolu_1"}}}}},
		},
		{
			name:    "mcp_forwarded_and_nested_calls_send_their_call_ids",
			setup:   mcpSetup(codeOn, weather),
			model:   toolChain(ftTool("mcp", forward), ftTool("code", script)),
			actions: withActions(oneTurn, expectCallIDs{as: "a", server: "weather", want: []string{"toolu_1", "toolu_2.1"}}),
		},
		{
			name: "claudecode_mcp_calls_send_the_call_ids_of_the_log",
			driver: func(t *testing.T, h host, modelURL string) driver {
				fx := map[string]any{}
				d := claudeLane{mode: "turn_calls", extra: mcpSetup(codeOn, weather)(t, fx), turnCalls: [][]turnCall{
					{{"mcp__weather__forecast", map[string]any{"city": "Oslo"}}}, {{"mcp", forward}}, {{"code", script}},
				}}.newDriver(t, h, modelURL).(*claudeDriver)
				d.fx = fx
				return d
			},
			actions: withActions(claudeOneTurn, expectCallIDs{as: "a", server: "weather", want: []string{"toolu_t0_0", "toolu_t1_0", "toolu_t2_0.1"}}),
		},
	})
}
