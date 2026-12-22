package e2e

import (
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.majorcontext.com/harness/harnesstest"
)

var agyRows = map[string]runtimeRow{
	"antigravity_turn_streams_thought_text_and_a_native_tool":                 sameAsServe(),
	"antigravity_session_resumes_after_a_restart":                             sameAsServe(),
	"antigravity_calls_a_harness_tool_through_the_endpoint":                   sameAsServe(),
	"antigravity_lazy_call_records_the_harness_tool_name":                     sameAsServe(),
	"antigravity_endpoint_leaves_out_the_tools_that_the_cli_has":              sameAsServe(),
	"antigravity_eager_tool_loading_marks_every_tool":                         sameAsServe(),
	"antigravity_lost_session_runs_the_turn_on_a_new_one":                     sameAsServe(),
	"antigravity_steer_joins_the_running_turn":                                sameAsServe(),
	"antigravity_interrupt_cancels_the_prompt":                                sameAsServe(),
	"antigravity_question_parks_then_answer_resumes":                          sameAsServe(),
	"antigravity_compact_logs_no_summary":                                     sameAsServe(),
	"antigravity_model_and_effort_reach_the_session":                          sameAsServe(),
	"antigravity_unknown_model_fails_the_turn":                                sameAsServe(),
	"antigravity_logged_out_ends_the_turn_login_required":                     sameAsServe(),
	"antigravity_allowed_tools_and_max_steps_are_refused":                     sameAsServe(),
	"antigravity_request_limit_ends_the_turn_step_limit":                      sameAsServe(),
	"antigravity_session_of_another_model_reads_the_history":                  sameAsServe(),
	"antigravity_attachments_reach_the_cli_as_an_image_and_a_file_on_disk":    sameAsServe(),
	"antigravity_plugin_hook_denies_a_harness_tool_call_and_the_turn_goes_on": sameAsServe(),
}

func fakeAgyPath() string { return filepath.Join(filepath.Dir(harnessBin), "fakeagy") }

// agyLane describes one host whose default model runs in fakeagy.
type agyLane struct {
	env   map[string]string // FAKE_AGY_* variables of the CLI
	model string            // empty: agy/gemini-helium
	ask   bool              // pass --ask-user-question to serve
	extra map[string]any    // top-level keys of the config
}

type agyDriver struct {
	laneHost
	log, state string
}

func (l agyLane) newDriver(t *testing.T, h host, modelURL string) driver {
	t.Helper()
	dir := t.TempDir()
	d := &agyDriver{log: filepath.Join(dir, "log.jsonl"), state: filepath.Join(dir, "sessions")}
	env := map[string]string{"FAKE_AGY_LOG": d.log, "FAKE_AGY_STATE": d.state}
	maps.Copy(env, l.env)
	cfg := map[string]any{
		"model": "agy/gemini-helium",
		"providers": map[string]any{
			"anthropic": map[string]any{"api_key_env": "ANTHROPIC_API_KEY", "base_url": modelURL},
			"agy":       map[string]any{"type": "antigravity-cli", "binary_path": fakeAgyPath(), "extra_args": fakeEnvArgs(env)},
		},
	}
	if l.model != "" {
		cfg["model"] = l.model
	}
	maps.Copy(cfg, l.extra)
	var args []string
	if l.ask {
		args = append(args, "--ask-user-question")
	}
	d.laneHost = h.open(t, writeGoalConfigWith(t, modelURL, cfg), nil, args...)
	return d
}

func agyDriverOf(t *testing.T, r *run) *agyDriver {
	t.Helper()
	d, ok := r.drv.(*agyDriver)
	if !ok {
		t.Fatalf("scenario action needs an agy lane driver, got %T", r.drv)
	}
	return d
}

// agyFrames records the facts of each frame that harness sent to fakeagy.
type agyFrames struct{ as string }

func (a agyFrames) run(t *testing.T, r *run) {
	out := []any{}
	for _, line := range fileLines(t, agyDriverOf(t, r).log) {
		out = append(out, decodeBody(t, "agy frame", []byte(line)))
	}
	r.record(t, "agy_frames", a.as, callResult{Status: http.StatusOK, Body: out})
}

// agyForget moves the CLI to a machine that holds none of its sessions.
type agyForget struct{}

func (agyForget) run(t *testing.T, r *run) {
	if err := os.WriteFile(agyDriverOf(t, r).state, []byte("other-session\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

type agyAwaitText struct{ as, text string }

func (a agyAwaitText) run(t *testing.T, r *run) {
	agyDriverOf(t, r).awaitAssistantText(t, r.id(t, a.as), a.text)
}

// agyTurnEnds records the turn.ended payload of each turn, with the path of fakeagy masked.
type agyTurnEnds struct{ as string }

func (a agyTurnEnds) run(t *testing.T, r *run) {
	ends := agyDriverOf(t, r).turnEnds(t, r.id(t, a.as))
	for _, end := range ends {
		if m, ok := end.(map[string]any); ok {
			if msg, ok := m["error"].(string); ok {
				m["error"] = strings.ReplaceAll(msg, fakeAgyPath(), "<fakeagy>")
			}
		}
	}
	r.record(t, "turn_ends", a.as, callResult{Status: http.StatusOK, Body: ends})
}

type agyCompactions struct{ as string }

func (a agyCompactions) run(t *testing.T, r *run) {
	r.record(t, "compactions", a.as, callResult{Status: http.StatusOK, Body: agyDriverOf(t, r).journalEvents(t, r.id(t, a.as), "compaction.")})
}

type agyAnswer struct{ as, answer string }

func (a agyAnswer) run(t *testing.T, r *run) {
	r.record(t, "answer_question", a.as, agyDriverOf(t, r).resolveQuestion(t, r.id(t, a.as), "call_2", resolution{answer: a.answer}))
}

// agyCreateAllowed records the refusal of a session with a tool allowlist.
type agyCreateAllowed struct{ tools []string }

func (a agyCreateAllowed) run(t *testing.T, r *run) {
	r.record(t, "create_allowed", "", r.drv.CreateAllowed(t, a.tools))
}

func agyMode(m string) func(*testing.T, host, string) driver {
	return agyLane{env: map[string]string{"FAKE_AGY_MODE": m}}.newDriver
}

func agyCall(m string) map[string]string {
	return map[string]string{"FAKE_AGY_MODE": m, "FAKE_AGY_CALL": "get_conversation_history", "FAKE_AGY_CALL_ARGS": `{"limit":1}`}
}

func TestContractAntigravity(t *testing.T) {
	turn := []action{create{as: "a"}, submit{as: "a", text: "run it"}, waitIdle{as: "a"}}
	again := []action{submit{as: "a", text: "again"}, waitIdle{as: "a"}}
	ends := []action{agyTurnEnds{as: "a"}, agyFrames{as: "a"}}
	list := map[string]string{"FAKE_AGY_LIST_TOOLS": "1"}
	runScenarios(t, []scenario{
		{
			name: "antigravity_turn_streams_thought_text_and_a_native_tool", driver: agyMode("normal"),
			actions: withActions(turn, getSession{as: "a"}, agyTurnEnds{as: "a"}, agyFrames{as: "a"}),
		},
		{
			name: "antigravity_session_resumes_after_a_restart", driver: agyMode("normal"),
			actions: withActions(turn, append(append([]action{restart{}}, again...), ends...)...),
		},
		{name: "antigravity_calls_a_harness_tool_through_the_endpoint", driver: agyLane{env: agyCall("bridge")}.newDriver, actions: withActions(turn, ends...)},
		{name: "antigravity_lazy_call_records_the_harness_tool_name", driver: agyLane{env: agyCall("lazy")}.newDriver, actions: withActions(turn, ends...)},
		{
			name: "antigravity_endpoint_leaves_out_the_tools_that_the_cli_has", driver: agyLane{env: list, ask: true}.newDriver,
			actions: withActions(turn, agyFrames{as: "a"}),
		},
		{
			name: "antigravity_eager_tool_loading_marks_every_tool", driver: agyLane{env: list, extra: map[string]any{"mcp_tool_loading": "eager"}}.newDriver,
			actions: withActions(turn, agyFrames{as: "a"}),
		},
		{
			name: "antigravity_lost_session_runs_the_turn_on_a_new_one", driver: agyMode("normal"),
			actions: withActions(turn, append(append([]action{agyForget{}}, again...), ends...)...),
		},
		{
			name: "antigravity_steer_joins_the_running_turn", driver: agyMode("hang"),
			actions: withActions([]action{create{as: "a"}, submit{as: "a", text: "run it"}, agyAwaitText{as: "a", text: "Working on it."},
				submit{as: "a", text: "stop there"}, waitIdle{as: "a"}, getSession{as: "a"}}, ends...),
		},
		{
			name: "antigravity_interrupt_cancels_the_prompt", driver: agyMode("hang"),
			actions: withActions([]action{create{as: "a"}, submit{as: "a", text: "run it"}, agyAwaitText{as: "a", text: "Working on it."},
				interrupt{as: "a"}, waitIdle{as: "a"}, getSession{as: "a"}}, ends...),
		},
		{
			name: "antigravity_question_parks_then_answer_resumes", driver: agyLane{env: map[string]string{"FAKE_AGY_MODE": "question"}, ask: true}.newDriver,
			actions: withActions(turn, append([]action{getSession{as: "a"}, agyAnswer{as: "a", answer: `{"Which database?":"SQLite"}`}, waitIdle{as: "a"}}, ends...)...),
		},
		{
			name: "antigravity_compact_logs_no_summary", driver: agyMode("normal"),
			actions: withActions(turn, append([]action{compact{as: "a"}, waitIdle{as: "a"}, agyCompactions{as: "a"}}, ends...)...),
		},
		{
			name: "antigravity_model_and_effort_reach_the_session", driver: agyLane{model: "agy/gemini-4-hydrogen"}.newDriver,
			actions: withActions([]action{create{as: "a"}, setThinking{as: "a", level: "max"}, submit{as: "a", text: "run it"}, waitIdle{as: "a"}}, agyFrames{as: "a"}),
		},
		{name: "antigravity_unknown_model_fails_the_turn", driver: agyLane{model: "agy/nope"}.newDriver, actions: withActions(turn, ends...)},
		{
			name: "antigravity_logged_out_ends_the_turn_login_required", driver: agyLane{env: map[string]string{"FAKE_AGY_LOGGED_OUT": "1"}}.newDriver,
			actions: withActions(turn, ends...),
		},
		{
			name: "antigravity_allowed_tools_and_max_steps_are_refused", driver: agyMode("normal"),
			actions: withActions([]action{agyCreateAllowed{tools: []string{"get_conversation_history"}}, agyCreateAllowed{tools: []string{}},
				create{as: "a", maxSteps: 3}, submit{as: "a", text: "run it"}, waitIdle{as: "a"}}, agyTurnEnds{as: "a"}),
		},
		{name: "antigravity_request_limit_ends_the_turn_step_limit", driver: agyMode("steps"), actions: withActions(turn, agyTurnEnds{as: "a"})},
		{
			name: "antigravity_session_of_another_model_reads_the_history", driver: agyLane{model: "anthropic/claude-sonnet-4-5"}.newDriver,
			model:   []harnesstest.Step{{Name: "first", Reply: harnesstest.Reply{Text: "hello"}}},
			actions: withActions(turn, append(append([]action{setModel{as: "a", model: "agy/gemini-helium"}}, again...), agyFrames{as: "a"})...),
		},
		{
			name: "antigravity_attachments_reach_the_cli_as_an_image_and_a_file_on_disk", driver: agyMode("normal"),
			actions: []action{create{as: "a"}, submitAttachments{as: "a", text: "look"}, waitIdle{as: "a"}, agyFrames{as: "a"}},
		},
		{
			name:    "antigravity_plugin_hook_denies_a_harness_tool_call_and_the_turn_goes_on",
			driver:  agyLane{env: agyCall("bridge"), extra: pluginConfig(t, map[string]any{"deny_tool": "get_conversation_history"})}.newDriver,
			actions: withActions(turn, agyTurnEnds{as: "a"}),
		},
	})
}
