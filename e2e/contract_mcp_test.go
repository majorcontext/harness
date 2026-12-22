package e2e

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"go.majorcontext.com/harness/harnesstest"
)

const mcpToken = "Bearer e2e-mcp"

// mcpPNG is a 1x1 PNG.
const mcpPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="

// mcpServerDef is one mcp_servers entry. An HTTP server is a fake that
// requires mcpToken; a stdio server is the mcpstdio stub.
type mcpServerDef struct {
	name                   string
	spec                   harnesstest.MCPSpec
	stdio, sse             bool
	keepAlive              bool
	failInit               int
	down                   bool
	holdRetry              bool // the first initialize fails and every later one blocks, so no background retry ends
	dir                    bool // a stdio server starts in a directory named "stubdir"
	toolLoading            string
	toolTimeout            int // tool_timeout_s of the entry; zero leaves it out
	noListChanged          bool
	includeSessionIDHeader bool
	unlisted               bool // the fixture exists, and the config leaves it out
}

func mcpSetup(global map[string]any, defs ...mcpServerDef) func(*testing.T, map[string]any) map[string]any {
	return func(t *testing.T, fx map[string]any) map[string]any {
		servers := map[string]any{}
		for _, d := range defs {
			entry := map[string]any{}
			if d.stdio {
				entry["command"] = []string{mcpStubBin(t)}
				entry["env"] = d.spec.StdioEnv()
				if d.dir {
					entry["dir"] = filepath.Join(t.TempDir(), "stubdir")
					if err := os.MkdirAll(entry["dir"].(string), 0o755); err != nil {
						t.Fatal(err)
					}
				}
			} else {
				d.spec.NoListChanged = d.noListChanged
				srv := harnesstest.NewMCPServer(t, d.spec)
				if d.keepAlive {
					srv.UseKeepAlive()
				}
				srv.RequireAuthorization(mcpToken)
				srv.FailInitialize(d.failInit)
				srv.SetAvailable(!d.down)
				if d.holdRetry {
					srv.FailInitialize(1)
					srv.HoldInitialize()
					// The held retry ends only when its connect timeout does, so
					// the timeout must outlast any scenario wait.
					entry["connect_timeout_s"] = 3600
				}
				if d.sse {
					srv.UseSSE()
				}
				entry["url"], entry["headers"] = srv.URL(), map[string]string{"Authorization": mcpToken}
				fx[d.name] = srv
			}
			if d.toolLoading != "" {
				entry["tool_loading"] = d.toolLoading
			}
			if d.toolTimeout != 0 {
				entry["tool_timeout_s"] = d.toolTimeout
			}
			if d.includeSessionIDHeader {
				entry["include_session_id_header"] = true
			}
			if !d.unlisted {
				servers[d.name] = entry
			}
		}
		cfg := map[string]any{"mcp_servers": servers}
		maps.Copy(cfg, global)
		return cfg
	}
}

var mcpStub struct {
	once sync.Once
	path string
	err  error
}

func mcpStubBin(t *testing.T) string {
	t.Helper()
	mcpStub.once.Do(func() {
		wd, err := os.Getwd()
		if err != nil {
			mcpStub.err = err
			return
		}
		mcpStub.path = filepath.Join(filepath.Dir(harnessBin), "mcpstdio")
		cmd := exec.Command("go", "build", "-o", mcpStub.path, "./harnesstest/mcpstdio")
		cmd.Dir = filepath.Dir(wd)
		if out, err := cmd.CombinedOutput(); err != nil {
			mcpStub.err = fmt.Errorf("build mcpstdio: %v\n%s", err, out)
		}
	})
	if mcpStub.err != nil {
		t.Fatal(mcpStub.err)
	}
	return mcpStub.path
}

func mcpText(s string) harnesstest.MCPResult {
	return harnesstest.MCPResult{Content: []harnesstest.MCPContent{{Type: harnesstest.MCPContentText, Text: s}}}
}

func mcpWeather(instructions string) harnesstest.MCPSpec {
	schema := json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`)
	isErr := mcpText("upstream timeout")
	isErr.IsError = true
	return harnesstest.MCPSpec{
		Name:         "weather",
		Instructions: instructions,
		Tools: []harnesstest.MCPTool{
			{Name: "forecast", Description: "Get the weather forecast for a city", InputSchema: schema, Result: mcpText("Oslo: 3C, snow")},
			{Name: "alerts", Description: "List active weather alerts", InputSchema: schema, Result: mcpText("no active alerts")},
			{Name: "echo", Description: "Return the call arguments", InputSchema: schema, Echo: true},
			{Name: "flaky", Description: "Always reports a tool error", InputSchema: schema, Result: isErr},
			{Name: "strict", Description: "Always fails with a JSON-RPC error", InputSchema: schema, RPCError: &harnesstest.MCPError{Code: -32602, Message: "city is required"}},
		},
	}
}

func mcpDocs() harnesstest.MCPSpec {
	return harnesstest.MCPSpec{
		Name:         "docs",
		Instructions: "Read doc://guide before searching.",
		Tools:        []harnesstest.MCPTool{{Name: "search", Description: "Search the docs", Result: mcpText("no hits")}},
		Resources: []harnesstest.MCPResource{
			{URI: "doc://guide", Name: "guide", MimeType: "text/markdown", Text: "# Guide\nbe brief"},
			{URI: "doc://logo", Name: "logo", MimeType: "image/png", Blob: "aGVsbG8="},
		},
	}
}

type expectSystem struct {
	req        int // 1-based index of the model request
	has, lacks []string
	sameAs     int // when set, the 1-based index of the request whose system prompt this one equals
}

func (a expectSystem) run(t *testing.T, r *run) {
	t.Helper()
	reqs := r.fake.Requests()
	if a.req < 1 || a.req > len(reqs) {
		t.Fatalf("expectSystem: request %d of %d", a.req, len(reqs))
	}
	sys := reqs[a.req-1].System
	for _, s := range a.has {
		if !strings.Contains(sys, s) {
			t.Errorf("request %d system prompt lacks %q:\n%s", a.req, s, sys)
		}
	}
	for _, s := range a.lacks {
		if strings.Contains(sys, s) {
			t.Errorf("request %d system prompt holds %q:\n%s", a.req, s, sys)
		}
	}
	if a.sameAs > 0 && a.sameAs <= len(reqs) && reqs[a.sameAs-1].System != sys {
		t.Errorf("request %d system prompt differs from request %d:\n%s\n---\n%s", a.req, a.sameAs, sys, reqs[a.sameAs-1].System)
	}
}

type expectPrefixAfterCompaction struct{ anthropic bool }

func (e expectPrefixAfterCompaction) run(t *testing.T, r *run) {
	t.Helper()
	reqs := r.fake.Requests()
	from := -1
	for i, req := range reqs {
		if summaryRequest(req) {
			from = i + 1
		}
	}
	if from < 0 || from+3 > len(reqs) {
		t.Fatalf("expectPrefixAfterCompaction: first request after the summary is %d of %d", from+1, len(reqs))
	}
	for i := from; i < len(reqs); i++ {
		req := reqs[i]
		var want []harnesstest.CacheBreakpoint
		if e.anthropic {
			last := len(req.Messages) - 1
			want = []harnesstest.CacheBreakpoint{{Message: -1}, {Message: last, Block: len(req.Messages[last].Parts) - 1}}
		}
		if !reflect.DeepEqual(req.CacheBreakpoints, want) {
			t.Errorf("request %d cache breakpoints = %+v, want %+v", i+1, req.CacheBreakpoints, want)
		}
		if i == from {
			continue
		}
		prev := reqs[i-1]
		if req.System != prev.System {
			t.Errorf("request %d system prompt differs from request %d:\n%s\n---\n%s", i+1, i, req.System, prev.System)
		}
		if req.PromptCacheKey != prev.PromptCacheKey {
			t.Errorf("request %d prompt cache key %q differs from request %d (%q)", i+1, req.PromptCacheKey, i, prev.PromptCacheKey)
		}
		if !extendsMessages(req.Messages, prev.Messages) {
			t.Errorf("request %d does not keep request %d as a prefix of its messages:\n%+v\n---\n%+v", i+1, i, req.Messages, prev.Messages)
		}
	}
}

func extendsMessages(next, prev []harnesstest.Message) bool {
	if len(next) < len(prev) || !reflect.DeepEqual(next[:len(prev)-1], prev[:len(prev)-1]) {
		return false
	}
	tail, got := prev[len(prev)-1], next[len(prev)-1]
	return tail.Role == got.Role && len(got.Parts) >= len(tail.Parts) && reflect.DeepEqual(got.Parts[:len(tail.Parts)], tail.Parts)
}

// mcpEchoTools is a spec of n tools named t01, t02, ...
func mcpEchoTools(n int) harnesstest.MCPSpec {
	spec := harnesstest.MCPSpec{Name: "weather"}
	for i := 1; i <= n; i++ {
		spec.Tools = append(spec.Tools, harnesstest.MCPTool{
			Name: fmt.Sprintf("t%02d", i), Description: "numbered tool",
			Echo: true,
		})
	}
	return spec
}

// callThenDone scripts a request that calls c after turns assistant
// messages and a request that replies "done" after the call.
func callThenDone(turns int, c harnesstest.ToolCall) []harnesstest.Step {
	c.ID = fmt.Sprintf("toolu_%d", turns+1)
	return []harnesstest.Step{
		{Name: fmt.Sprintf("call%d", turns+1), Match: assistantTurns(turns), Reply: harnesstest.Reply{ToolCalls: []harnesstest.ToolCall{c}}},
		{Name: fmt.Sprintf("done%d", turns+1), Match: assistantTurns(turns + 1), Reply: harnesstest.Reply{Text: "done"}},
	}
}

func mcpTool(server, tool string, kv ...any) harnesstest.ToolCall {
	return ftTool("mcp__"+server+"__"+tool, ftArgs(kv...))
}

func mcpAction(kv ...any) harnesstest.ToolCall { return ftTool("mcp", ftArgs(kv...)) }

func textReply(s string) []harnesstest.Step {
	return []harnesstest.Step{{Name: "reply", Reply: harnesstest.Reply{Text: s}}}
}

func TestContractMCPEager(t *testing.T) {
	weather := mcpServerDef{name: "weather", spec: mcpWeather("")}
	runScenarios(t, []scenario{
		{
			name:    "mcp_eager_lists_namespaced_tools",
			setup:   mcpSetup(nil, weather),
			model:   textReply("hi"),
			actions: append(append([]action{}, oneTurn...), expectSystem{req: 1, lacks: []string{"Deferred MCP tools", "<mcp_instructions>"}}),
		},
		{
			name:  "mcp_tool_call_result",
			setup: mcpSetup(nil, weather),
			model: toolChain(mcpTool("weather", "forecast", "city", "Oslo")),
			actions: append(append([]action{}, oneTurn...), expectMCPCalls{server: "weather", want: []harnesstest.MCPCall{
				{Method: "tools/call", Name: "forecast", Args: map[string]any{"city": "Oslo"}, Authorization: mcpToken, Meta: callIDMeta("toolu_1")},
			}}),
		},
		{
			name:  "mcp_tool_error_and_rpc_error_reach_model",
			setup: mcpSetup(nil, weather),
			model: toolChain(
				mcpTool("weather", "flaky"),
				mcpTool("weather", "strict"),
				mcpTool("weather", "missing"),
			),
			actions: oneTurn,
		},
		{
			name:    "mcp_http_sse_reply",
			setup:   mcpSetup(nil, mcpServerDef{name: "weather", spec: mcpWeather(""), sse: true}),
			model:   toolChain(mcpTool("weather", "echo", "city", "Rome")),
			actions: oneTurn,
		},
		{
			name:    "mcp_stdio_server_call",
			setup:   mcpSetup(nil, mcpServerDef{name: "weather", spec: mcpWeather(""), stdio: true}),
			model:   toolChain(mcpTool("weather", "echo", "city", "Lima")),
			actions: oneTurn,
		},
		{
			name: "mcp_paged_tool_list_is_merged",
			setup: mcpSetup(nil, mcpServerDef{name: "weather", spec: func() harnesstest.MCPSpec {
				spec := mcpWeather("")
				spec.PageSize = 2
				return spec
			}()}),
			model:   textReply("hi"),
			actions: oneTurn,
		},
		{
			name: "mcp_non_text_results_become_text_and_blobs",
			setup: mcpSetup(nil, mcpServerDef{name: "weather", spec: harnesstest.MCPSpec{Name: "weather", Tools: []harnesstest.MCPTool{{
				Name: "mixed", Description: "Returns every content kind",
				Result: harnesstest.MCPResult{Content: []harnesstest.MCPContent{
					{Type: harnesstest.MCPContentText, Text: "plain"},
					{Type: harnesstest.MCPContentImage, MimeType: "image/png", Data: mcpPNG},
					{Type: harnesstest.MCPContentResourceLink, URI: "doc://x", Name: "x"},
					{Type: harnesstest.MCPContentResource, Resource: &harnesstest.MCPEmbedded{URI: "doc://y", Text: "embedded"}},
				}},
			}}}}),
			model:   toolChain(mcpTool("weather", "mixed")),
			actions: oneTurn,
		},
		{
			name:  "mcp_two_servers_share_a_tool_name",
			setup: mcpSetup(nil, weather, mcpServerDef{name: "stdio-weather", spec: mcpWeather(""), stdio: true}),
			model: toolChain(
				mcpTool("weather", "echo", "from", "weather"),
				mcpTool("stdio-weather", "echo", "from", "stdio"),
			),
			actions: append(append([]action{}, oneTurn...), expectMCPCalls{server: "weather", want: []harnesstest.MCPCall{
				{Method: "tools/call", Name: "echo", Args: map[string]any{"from": "weather"}, Authorization: mcpToken, Meta: callIDMeta("toolu_1")},
			}}),
		},
	})
}

func TestContractMCPSessionIDHeader(t *testing.T) {
	runScenarios(t, []scenario{{
		name:  "mcp_opted_in_http_tool_call_sends_session_id_header",
		setup: mcpSetup(nil, mcpServerDef{name: "weather", spec: mcpWeather(""), includeSessionIDHeader: true}),
		model: toolChain(mcpTool("weather", "forecast", "city", "Oslo")),
		actions: append(append([]action{}, oneTurn...), expectMCPCalls{server: "weather", session: "a", want: []harnesstest.MCPCall{
			{Method: "tools/call", Name: "forecast", Args: map[string]any{"city": "Oslo"}, Authorization: mcpToken, Meta: callIDMeta("toolu_1")},
		}}),
	}})
}

func TestContractMCPInstructionsAndResources(t *testing.T) {
	withTurn := func(a ...action) []action { return append(append([]action{}, oneTurn...), a...) }
	runScenarios(t, []scenario{
		{
			name:  "mcp_instructions_in_system_prompt",
			setup: mcpSetup(nil, mcpServerDef{name: "weather", spec: mcpWeather("Call forecast before alerts.")}),
			model: textReply("hi"),
			actions: withTurn(expectSystem{req: 1,
				has: []string{
					"<mcp_instructions>",
					`<server name="weather" tools="mcp__weather__alerts, mcp__weather__echo, mcp__weather__flaky, mcp__weather__forecast, mcp__weather__strict">`,
					"Call forecast before alerts.",
				},
				lacks: []string{"list_mcp_resources"},
			}),
		},
		{
			name:  "mcp_instructions_are_cut_at_4000_runes",
			setup: mcpSetup(nil, mcpServerDef{name: "weather", spec: mcpWeather("  " + strings.Repeat("\u00e9", 4000) + "TAIL  ")}),
			model: textReply("hi"),
			actions: withTurn(expectSystem{req: 1,
				has:   []string{strings.Repeat("\u00e9", 4000) + "\u2026 [truncated]\n</server>"},
				lacks: []string{"TAIL"},
			}),
		},
		{
			name: "mcp_instruction_tool_names_stop_at_2048_bytes",
			setup: mcpSetup(nil, mcpServerDef{name: "weather", spec: func() harnesstest.MCPSpec {
				spec := mcpEchoTools(150)
				spec.Instructions = "Use the numbered tools."
				return spec
			}()}),
			model: textReply("hi"),
			actions: withTurn(expectSystem{req: 1,
				has:   []string{`mcp__weather__t54 names truncated at byte budget">`},
				lacks: []string{"mcp__weather__t55"},
			}),
		},
		{
			name:  "mcp_resources_list_and_read",
			setup: mcpSetup(nil, mcpServerDef{name: "docs", spec: mcpDocs()}),
			model: toolChain(
				ftTool("list_mcp_resources", ftArgs()),
				ftTool("read_mcp_resource", ftArgs("server", "docs", "uri", "doc://guide")),
				ftTool("read_mcp_resource", ftArgs("server", "docs", "uri", "doc://logo")),
				ftTool("read_mcp_resource", ftArgs("server", "docs", "uri", "doc://missing")),
				ftTool("list_mcp_resources", ftArgs("server", "nope")),
			),
			actions: withTurn(expectSystem{req: 1, has: []string{
				"This session can also list and read MCP resources",
				"Read doc://guide before searching.",
			}}),
		},
		{
			name: "mcp_resources_paged_list_is_merged",
			setup: mcpSetup(nil, mcpServerDef{name: "docs", spec: func() harnesstest.MCPSpec {
				spec := mcpDocs()
				spec.PageSize = 1
				return spec
			}()}),
			model:   toolChain(ftTool("list_mcp_resources", ftArgs("server", "docs"))),
			actions: oneTurn,
		},
	})
}

func TestContractMCPLazyLoading(t *testing.T) {
	lazy := map[string]any{"mcp_tool_loading": "lazy"}
	weather := mcpServerDef{name: "weather", spec: mcpWeather("")}
	forecastLine := "mcp__weather__forecast \u2014 Get the weather forecast for a city"
	runScenarios(t, []scenario{
		{
			name:  "mcp_lazy_search_select_then_call",
			setup: mcpSetup(lazy, weather),
			model: toolChain(
				mcpAction("action", "search", "query", "forecast"),
				mcpAction("action", "select", "tools", []string{"mcp__weather__forecast"}),
				mcpAction("action", "call", "tool", "mcp__weather__forecast", "arguments", map[string]any{"city": "Oslo"}),
				mcpAction("action", "call", "tool", "bash", "arguments", map[string]any{"command": "echo hi"}),
			),
			actions: append(append([]action{}, oneTurn...),
				expectSystem{req: 1, has: []string{"Deferred MCP tools", forecastLine}},
				expectSystem{req: 3, has: []string{"Deferred MCP tools", forecastLine}, sameAs: 1},
				expectToolsStable{},
			),
		},
		{
			name:    "mcp_lazy_native_call_of_a_deferred_tool_runs_it",
			setup:   mcpSetup(lazy, weather),
			model:   toolChain(mcpTool("weather", "forecast", "city", "Oslo")),
			actions: oneTurn,
		},
		{
			name:  "mcp_lazy_select_reports_each_name",
			setup: mcpSetup(lazy, weather),
			model: toolChain(
				mcpAction("action", "select", "tools", []string{"mcp__weather__alerts", "mcp__weather__nope", "bogus"}),
				mcpAction("action", "select", "tools", []string{"mcp__weather__alerts"}),
				mcpAction("action", "select", "tools", []string{}),
				mcpAction("action", "search", "query", "  "),
			),
			actions: oneTurn,
		},
		{
			name: "mcp_per_server_tool_loading_overrides_global",
			setup: mcpSetup(nil, mcpServerDef{name: "weather", spec: mcpWeather(""), toolLoading: "lazy"},
				mcpServerDef{name: "docs", spec: mcpDocs()}),
			model:   textReply("hi"),
			actions: append(append([]action{}, oneTurn...), expectSystem{req: 1, has: []string{"mcp__weather__alerts"}, lacks: []string{"mcp__docs__search \u2014"}}),
		},
		{
			name:  "mcp_catalog_lists_200_deferred_tools_then_counts_the_rest",
			setup: mcpSetup(lazy, mcpServerDef{name: "weather", spec: mcpEchoTools(205)}),
			model: textReply("hi"),
			actions: append(append([]action{}, oneTurn...), expectSystem{req: 1,
				has: []string{
					"mcp__weather__t94 \u2014 numbered tool",
					"\n... and 5 more tools; use mcp(action=\"search\", query=\"...\") to find them",
				},
				lacks: []string{"mcp__weather__t95 ", "mcp__weather__t99 "},
			}),
		},
	})
}

func TestContractMCPAutoLoading(t *testing.T) {
	big := mcpServerDef{name: "weather", spec: mcpSizedTools(10, 8000)}
	toolNames := func(from, to int) []string {
		var out []string
		for i := from; i <= to; i++ {
			out = append(out, fmt.Sprintf("mcp__weather__t%02d", i))
		}
		return out
	}
	runScenarios(t, []scenario{
		{
			name:    "mcp_unset_loading_defers_every_tool_over_the_schema_budget",
			setup:   mcpSetup(nil, big),
			model:   textReply("hi"),
			actions: append(append([]action{}, oneTurn...), expectSystem{req: 1, has: []string{"Deferred MCP tools", "mcp__weather__t01 \u2014", "mcp__weather__t10 \u2014"}}, expectTools{req: 1, has: []string{"mcp"}, lacks: toolNames(1, 10)}),
		},
		{
			name:    "mcp_unset_loading_keeps_the_tools_under_the_schema_budget",
			setup:   mcpSetup(nil, mcpServerDef{name: "weather", spec: mcpWeather("")}),
			model:   textReply("hi"),
			actions: append(append([]action{}, oneTurn...), expectSystem{req: 1, lacks: []string{"Deferred MCP tools"}}, expectTools{req: 1, has: []string{"mcp__weather__forecast", "mcp__weather__strict"}}),
		},
		{
			name:  "mcp_eager_defers_the_tools_past_the_schema_budget",
			setup: mcpSetup(map[string]any{"mcp_tool_loading": "eager", "mcp_schema_bytes": 100}, mcpServerDef{name: "weather", spec: mcpEchoTools(5)}),
			model: toolChain(
				mcpAction("action", "select", "tools", []string{"mcp__weather__t05"}),
				mcpAction("action", "call", "tool", "mcp__weather__t05", "arguments", map[string]any{"city": "Oslo"}),
			),
			actions: append(append([]action{}, oneTurn...),
				expectTools{req: 1, has: append([]string{"mcp"}, toolNames(1, 2)...), lacks: toolNames(3, 5)},
				expectSystem{req: 1, has: []string{"Deferred MCP tools", "mcp__weather__t03 \u2014", "mcp_schema_bytes"}, lacks: []string{"mcp__weather__t02 \u2014"}},
			),
		},
		{
			name:  "mcp_select_stops_at_the_byte_cap_and_names_the_tools_left_out",
			setup: mcpSetup(map[string]any{"mcp_tool_loading": "lazy"}, big),
			model: toolChain(
				mcpAction("action", "select", "tools", toolNames(1, 10)),
			),
			actions: oneTurn,
		},
	})
}

// mcpSizedTools is a spec of n tools named t01, t02, ... whose descriptions hold descBytes bytes.
func mcpSizedTools(n, descBytes int) harnesstest.MCPSpec {
	spec := harnesstest.MCPSpec{Name: "weather"}
	for i := 1; i <= n; i++ {
		spec.Tools = append(spec.Tools, harnesstest.MCPTool{Name: fmt.Sprintf("t%02d", i), Description: strings.Repeat("d", descBytes), Echo: true})
	}
	return spec
}

func answeredTool(tool string) harnesstest.Matcher {
	return func(r harnesstest.Request) bool {
		for i := len(r.Messages) - 1; i >= 0 && r.Messages[i].Role != "assistant"; i-- {
			if harnesstest.LastToolResult(tool)(harnesstest.Request{Messages: r.Messages[i : i+1]}) {
				return true
			}
		}
		return false
	}
}

func unansweredPrompt(text string) harnesstest.Matcher {
	return func(r harnesstest.Request) bool {
		return harnesstest.LastUserText(text)(r) && !answeredTool("mcp")(r) && !answeredTool("mcp__weather__forecast")(r)
	}
}

func callWithID(id string, c harnesstest.ToolCall) []harnesstest.ToolCall {
	c.ID = id
	return []harnesstest.ToolCall{c}
}

func pinPrefixRows() []scenario {
	bashCall := func(id string) []harnesstest.ToolCall {
		return callWithID("toolu_"+id, harnesstest.ToolCall{Name: "bash", Input: map[string]any{"command": "echo " + id}})
	}
	unanswered := func(text string) harnesstest.Matcher {
		return func(r harnesstest.Request) bool { return harnesstest.LastUserText(text)(r) && !answeredTool("bash")(r) }
	}
	cacheModel := []harnesstest.Step{
		{Name: "alpha call", Match: unanswered("alpha"), Reply: harnesstest.Reply{ToolCalls: bashCall("alpha")}},
		{Name: "alpha done", Match: answeredTool("bash"), Reply: harnesstest.Reply{Text: "re alpha"}},
		{Name: "bravo", Match: harnesstest.LastUserText("bravo"), Reply: harnesstest.Reply{Text: "re bravo"}},
		{Name: "summary", Match: summaryRequest, Reply: harnesstest.Reply{Text: "gist"}},
	}
	for _, in := range []string{"charlie", "delta", "echo"} {
		cacheModel = append(cacheModel,
			harnesstest.Step{Name: in + " call", Match: unanswered(in), Reply: harnesstest.Reply{ToolCalls: bashCall(in)}},
			harnesstest.Step{Name: in + " done", Match: answeredTool("bash"), Reply: harnesstest.Reply{Text: "re " + in}})
	}
	cacheActions := func(anthropic bool) []action {
		return []action{
			create{as: "a"},
			submit{as: "a", text: "alpha"}, waitIdle{as: "a"},
			submit{as: "a", text: "bravo"}, waitIdle{as: "a"},
			compact{as: "a"},
			submit{as: "a", text: "charlie"}, waitIdle{as: "a"},
			submit{as: "a", text: "delta"}, waitIdle{as: "a"},
			submit{as: "a", text: "echo"}, waitIdle{as: "a"},
			expectPrefixAfterCompaction{anthropic: anthropic},
		}
	}
	cacheSetup := mcpSetup(map[string]any{"compaction_keep_turns": 1}, mcpServerDef{name: "weather", spec: mcpWeather("")})
	return []scenario{
		{name: "pins_after_a_compaction_keep_each_request_a_prefix_of_the_next", prefixBreaks: compactionBreak(), setup: cacheSetup, model: cacheModel, actions: cacheActions(true)},
		{name: "bifrost_pins_after_a_compaction_keep_each_request_a_prefix_of_the_next", prefixBreaks: compactionBreak(), chat: true, setup: cacheSetup, model: cacheModel, actions: cacheActions(false)},
	}
}

func TestContractMCPAvailability(t *testing.T) {
	forecast := mcpTool("weather", "forecast", "city", "Oslo")
	pinModel := []harnesstest.Step{
		{Name: "connect", Match: unansweredPrompt("go"), Reply: harnesstest.Reply{ToolCalls: callWithID("toolu_connect", mcpAction("action", "connect", "server", "weather"))}},
		{Name: "connected", Match: answeredTool("mcp"), Reply: harnesstest.Reply{Text: "connected"}},
		{Name: "first forecast", Match: unansweredPrompt("bravo"), Reply: harnesstest.Reply{ToolCalls: callWithID("toolu_first", forecast)}},
		{Name: "first answer", Match: answeredTool("mcp__weather__forecast"), Reply: harnesstest.Reply{Text: "snow"}},
		{Name: "summary", Match: summaryRequest, Reply: harnesstest.Reply{Text: "gist"}},
		{Name: "second forecast", Match: unansweredPrompt("charlie"), Reply: harnesstest.Reply{ToolCalls: callWithID("toolu_second", forecast)}},
		{Name: "second answer", Match: answeredTool("mcp__weather__forecast"), Reply: harnesstest.Reply{Text: "still snow"}},
	}
	pinActions := []action{
		create{as: "a"},
		submit{as: "a", text: "go"}, waitIdle{as: "a"},
		submit{as: "a", text: "bravo"}, waitIdle{as: "a"},
		compact{as: "a"},
		submit{as: "a", text: "charlie"}, waitIdle{as: "a"},
	}
	pinSetup := mcpSetup(map[string]any{"compaction_keep_turns": 1}, mcpServerDef{name: "weather", spec: mcpWeather(""), failInit: 1})
	runScenarios(t, append(pinPrefixRows(), []scenario{
		{
			name:  "mcp_unavailable_at_start_then_connect",
			setup: mcpSetup(nil, mcpServerDef{name: "weather", spec: mcpWeather("Call forecast before alerts."), failInit: 1}),
			model: toolChain(
				mcpAction("action", "connect", "server", "weather"),
				mcpTool("weather", "forecast", "city", "Oslo"),
			),
			// Instructions render once, on the first request: a server that
			// connects later never joins them. The notice and the recovery
			// line are in the conversation, so the system prompt never moves.
			actions: append(append([]action{}, oneTurn...),
				expectSystem{req: 1, lacks: []string{"[mcp:", "<mcp_instructions>"}},
				expectSystem{req: 3, lacks: []string{"[mcp:", "<mcp_instructions>", "Call forecast before alerts."}, sameAs: 1},
			),
		},
		{
			name: "mcp_connect_adds_tools_but_not_instructions",
			setup: mcpSetup(nil,
				mcpServerDef{name: "weather", spec: mcpWeather("Call forecast before alerts."), failInit: 1},
				mcpServerDef{name: "docs", spec: mcpDocs()}),
			model: toolChain(
				mcpAction("action", "connect", "server", "weather"),
				mcpTool("weather", "forecast", "city", "Oslo"),
			),
			actions: append(append([]action{}, oneTurn...),
				expectSystem{req: 1, has: []string{"Read doc://guide before searching."}, lacks: []string{"Call forecast before alerts.", "[mcp:"}},
				expectSystem{req: 2, has: []string{"Read doc://guide before searching."}, lacks: []string{"Call forecast before alerts.", "[mcp:"}, sameAs: 1},
				expectSystem{req: 3, has: []string{"Read doc://guide before searching."}, lacks: []string{"Call forecast before alerts.", "[mcp:"}, sameAs: 1},
			),
		},
		{
			name:  "mcp_unavailable_connect_fails_with_classified_reason",
			setup: mcpSetup(nil, mcpServerDef{name: "weather", spec: mcpWeather(""), down: true}),
			model: toolChain(
				mcpAction("action", "connect", "server", "weather"),
				mcpAction("action", "connect", "server", "nope"),
				mcpTool("weather", "forecast", "city", "Oslo"),
			),
			actions: append(append([]action{}, oneTurn...), expectSystem{req: 1, lacks: []string{"[mcp:"}}, expectSystem{req: 4, sameAs: 1}),
		},
		{
			name:  "mcp_banner_and_history_prefix_stay_the_same_after_a_restart",
			setup: mcpSetup(nil, mcpServerDef{name: "weather", spec: mcpWeather("")}),
			model: []harnesstest.Step{
				{Name: "one", Match: harnesstest.LastUserText("one"), Reply: harnesstest.Reply{Text: "1"}},
				{Name: "two", Match: harnesstest.LastUserText("two"), Reply: harnesstest.Reply{Text: "2"}},
				{Name: "three", Match: harnesstest.LastUserText("three"), Reply: harnesstest.Reply{Text: "3"}},
			},
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "one"}, waitIdle{as: "a"},
				submit{as: "a", text: "two"}, waitIdle{as: "a"},
				restart{},
				submit{as: "a", text: "three"}, waitIdle{as: "a"},
				expectBannerStable{n: 2, at: 0},
			},
		},
		{name: "mcp_notice_then_compaction_keeps_a_call_paired", prefixBreaks: compactionBreak(), setup: pinSetup, model: pinModel, actions: pinActions},
		{name: "bifrost_mcp_notice_then_compaction_keeps_a_call_paired", prefixBreaks: prefixBreak("a compaction replaces the folded history, and the declaration takes the tools of the server that connected late", breakHistory, breakTools), chat: true, setup: pinSetup, model: pinModel, actions: pinActions},
	}...))
}

func TestContractMCPRuntime(t *testing.T) {
	forecast := mcpTool("weather", "forecast", "city", "Oslo")
	runScenarios(t, []scenario{
		{
			name: "mcp_stdio_server_starts_in_configured_dir",
			setup: mcpSetup(nil, mcpServerDef{name: "where", stdio: true, dir: true, spec: harnesstest.MCPSpec{
				Name:  "where",
				Tools: []harnesstest.MCPTool{{Name: "cwd", Description: "Report the working directory", Cwd: true}},
			}}),
			model:   toolChain(mcpTool("where", "cwd")),
			actions: oneTurn,
		},
		{
			name:  "mcp_server_lost_mid_session_hides_the_endpoint",
			setup: mcpSetup(nil, mcpServerDef{name: "weather", spec: mcpWeather("")}),
			model: append(callThenDone(0, forecast), callThenDone(2, forecast)...),
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "go"},
				waitIdle{as: "a"},
				stopMCPServer{server: "weather"},
				submit{as: "a", text: "again"},
				waitIdle{as: "a"},
			},
		},
		{
			name:    "mcp_tool_call_past_tool_timeout_s_is_an_error_result_and_the_turn_continues",
			setup:   mcpSetup(nil, mcpServerDef{name: gateServer.name, spec: gateServer.spec, toolTimeout: 1}),
			model:   toolChain(holdCall("slow")),
			actions: append(append([]action{}, oneTurn...), awaitAbandoned{server: "gate", n: 1}),
		},
		{
			name: "mcp_status_reports_connected_and_unavailable_servers",
			setup: mcpSetup(nil,
				mcpServerDef{name: "weather", spec: mcpWeather("")},
				mcpServerDef{name: "docs", spec: mcpDocs(), holdRetry: true}),
			model: toolChain(mcpAction("action", "status")),
			actions: append(append([]action{}, oneTurn...), expectSystem{req: 1, lacks: []string{"[mcp:"}},
				expectSystem{req: 2, sameAs: 1}),
		},
	})
}

func TestContractMCPRoots(t *testing.T) {
	runScenarios(t, []scenario{
		{
			name: "mcp_http_sse_server_gets_the_work_dir_as_a_root",
			setup: mcpSetup(nil, mcpServerDef{name: "where", sse: true, spec: harnesstest.MCPSpec{
				Name:  "where",
				Tools: []harnesstest.MCPTool{{Name: "roots", Description: "Report the roots of the client", Roots: true}},
			}}),
			model:   toolChain(mcpTool("where", "roots")),
			actions: oneTurn,
		},
		{
			name: "mcp_stdio_server_gets_the_work_dir_as_a_root",
			setup: mcpSetup(nil, mcpServerDef{name: "where", stdio: true, spec: harnesstest.MCPSpec{
				Name:  "where",
				Tools: []harnesstest.MCPTool{{Name: "roots", Description: "Report the roots of the client", Roots: true}},
			}}),
			model:   toolChain(mcpTool("where", "roots")),
			actions: oneTurn,
		},
	})
}

func TestContractMCPRefusals(t *testing.T) {
	weather := mcpServerDef{name: "weather", spec: mcpWeather("")}
	forecast := mcpTool("weather", "forecast", "city", "Oslo")
	lazy := map[string]any{"mcp_tool_loading": "lazy"}
	runScenarios(t, []scenario{
		{
			name:  "mcp_tool_action_refusals",
			setup: mcpSetup(nil, weather, mcpServerDef{name: "docs", spec: mcpDocs()}),
			model: toolChain(
				mcpAction("action", "search", "query", "forecast"),
				mcpAction("action", "connect", "server", "weather"),
				mcpAction("action", "connect", "server", "docs"),
			),
			actions: append([]action{stopMCPServer{server: "docs"}}, oneTurn...),
		},
		{
			name:  "mcp_refused_call_hides_the_response_body",
			setup: mcpSetup(nil, weather),
			model: append(callThenDone(0, forecast), callThenDone(2, forecast)...),
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "go"},
				waitIdle{as: "a"},
				refuseMCPServer{server: "weather"},
				submit{as: "a", text: "again"},
				waitIdle{as: "a"},
			},
		},
		{
			name: "mcp_call_of_a_deferred_tool_goes_through_the_plugin_guard",
			setup: func(t *testing.T, fx map[string]any) map[string]any {
				guard := map[string]any{"plugins": []any{pluginEntry(t, "guard", map[string]any{"deny_tool": "mcp__weather__forecast"})}, "mcp_tool_loading": "lazy"}
				return mcpSetup(guard, weather)(t, fx)
			},
			model:   toolChain(mcpAction("action", "call", "tool", "mcp__weather__forecast", "arguments", map[string]any{"city": "Oslo"})),
			actions: append(append([]action{}, oneTurn...), expectNoMCPToolCall{server: "weather"}),
		},
		{
			name:    "mcp_select_of_a_down_server_is_pending",
			setup:   mcpSetup(lazy, weather),
			model:   toolChain(mcpAction("action", "select", "tools", []string{"mcp__weather__forecast"})),
			actions: append([]action{refuseMCPServer{server: "weather"}}, oneTurn...),
		},
		{
			name:  "mcp_search_ranks_the_tools",
			setup: mcpSetup(lazy, weather),
			model: toolChain(
				mcpTool("weather", "alerts"),
				mcpAction("action", "search", "query", "weather alerts", "limit", 2),
			),
			actions: oneTurn,
		},
	})
}
