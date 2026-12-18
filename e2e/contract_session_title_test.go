package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"go.majorcontext.com/harness/harnesstest"
	"go.majorcontext.com/harness/internal/testpoll"
)

// sessionTitleRows is the disposition of the rows of TestContractSessionTitle.
var sessionTitleRows = map[string]runtimeRow{
	"session_title_is_the_derived_title_of_the_first_prompt":                         sameAsServe(),
	"session_title_of_a_prompt_with_an_escape_sequence_has_no_control_character":     sameAsServe(),
	"session_rename_beats_the_derived_title_and_survives_a_restart":                  sameAsServe(),
	"session_title_that_is_empty_has_a_line_break_or_is_too_long_is_invalid_request": sameAsServe(),
	"session_title_model_writes_the_title_after_the_first_prompt":                    sameAsServe(),
	"session_title_model_of_ten_words_stays_whole":                                   sameAsServe(),
	"session_title_rename_to_the_derived_title_beats_a_later_model_title":            sameAsServe(),
	"session_title_model_that_answers_empty_keeps_the_derived_title":                 sameAsServe(),
	"session_title_without_a_title_model_sends_no_title_request":                     sameAsServe(),
	"session_title_model_on_a_model_that_runs_its_own_agent_loop_writes_the_title":   sameAsServe(),
	"session_title_model_of_a_long_prompt_sees_its_head_and_its_end":                 sameAsServe(),
	"session_title_model_prompt_names_the_request_and_not_a_link":                    sameAsServe(),
	"session_title_of_a_prompt_that_starts_with_a_link_skips_the_link":               sameAsServe(),
	"session_title_model_asks_again_once_after_an_account_change":                    sameAsServe(),
}

func isTitleRequest(r harnesstest.Request) bool {
	return strings.Contains(r.System, "Name the conversation that begins with the user message")
}

func notTitleRequest(r harnesstest.Request) bool { return !isTitleRequest(r) }

// awaitTitle polls the view of the session until its title is title.
type awaitTitle struct{ as, title string }

func (a awaitTitle) run(t *testing.T, r *run) {
	t.Helper()
	id := r.id(t, a.as)
	testpoll.Until(t, waitBound, "the title is not "+a.title, func() bool {
		body, _ := r.drv.GetSession(t, id).Body.(map[string]any)
		return body["title"] == a.title
	})
}

// titleRequest records the system prompt and the user text of the title request,
// and fails when the two together do not hold has.
type titleRequest struct{ as, has string }

func (a titleRequest) run(t *testing.T, r *run) {
	t.Helper()
	for _, req := range r.fake.Requests() {
		if isTitleRequest(req) {
			if !strings.Contains(req.System+"\n"+req.LastUserText(), a.has) {
				t.Fatalf("the title request does not hold %q:\nsystem: %s\ntext: %s", a.has, req.System, req.LastUserText())
			}
			r.record(t, "title_request", a.as, callResult{Status: http.StatusOK, Body: map[string]any{"system": req.System, "text": req.LastUserText()}})
			return
		}
	}
	t.Fatal("no title request reached the model server")
}

// awaitDerivedRecord polls the journal of the session until it holds the derived title record.
type awaitDerivedRecord struct{ as string }

func (a awaitDerivedRecord) run(t *testing.T, r *run) {
	t.Helper()
	id := r.id(t, a.as)
	testpoll.Until(t, waitBound, "the journal has no derived title record", func() bool {
		data, _ := json.Marshal(r.drv.JournalPage(t, id, 0, 0).Body)
		return strings.Contains(string(data), `"source":"derived"`)
	})
}

// noTitleRequest fails when a model server saw a title request.
type noTitleRequest struct{}

func (noTitleRequest) run(t *testing.T, r *run) {
	t.Helper()
	for _, req := range r.fake.Requests() {
		if isTitleRequest(req) {
			t.Fatalf("a title request reached the model server: %q", req.LastUserText())
		}
	}
}

func TestContractSessionTitle(t *testing.T) {
	rest := agentStep("rest", "ok", true)
	runScenarios(t, []scenario{
		{
			name:  "session_title_without_a_title_model_sends_no_title_request",
			model: []harnesstest.Step{rest},
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "first prompt"},
				waitIdle{as: "a"},
				noTitleRequest{},
			},
		},
		{
			name:  "session_title_is_the_derived_title_of_the_first_prompt",
			model: []harnesstest.Step{rest},
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "\n  fix the flaky   login test, then rerun the whole suite twice\nsecond line"},
				waitIdle{as: "a"},
				getSession{as: "a"},
				journalPage{as: "a"},
				submit{as: "a", text: "second prompt"},
				waitIdle{as: "a"},
				journalPage{as: "a"},
			},
		},
		{
			name:  "session_title_of_a_prompt_with_an_escape_sequence_has_no_control_character",
			model: []harnesstest.Step{rest},
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "\x1b[31merror\x1b[0m in build"},
				waitIdle{as: "a"},
				getSession{as: "a"},
				journalPage{as: "a"},
			},
		},
		{
			name:  "session_title_of_a_prompt_that_starts_with_a_link_skips_the_link",
			model: []harnesstest.Step{rest},
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "https://example.com/pull/12\n\nhttps://example.com/pull/13 review both of these changes"},
				waitIdle{as: "a"},
				getSession{as: "a"},
				create{as: "b"},
				submit{as: "b", text: "https://example.com/pull/12\nhttps://example.com/pull/13"},
				waitIdle{as: "b"},
				getSession{as: "b"},
			},
		},
		{
			name:  "session_rename_beats_the_derived_title_and_survives_a_restart",
			model: []harnesstest.Step{rest},
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "first prompt"},
				waitIdle{as: "a"},
				setTitle{as: "a", title: "  Login fix  "},
				getSession{as: "a"},
				restart{},
				getSession{as: "a"},
			},
		},
		{
			name:  "session_title_that_is_empty_has_a_line_break_or_is_too_long_is_invalid_request",
			model: []harnesstest.Step{rest},
			actions: []action{
				create{as: "a"},
				setTitle{as: "a", title: "   "},
				setTitle{as: "a", title: "two\nlines"},
				setTitle{as: "a", title: "a\ttab"},
				setTitle{as: "a", title: strings.Repeat("x", 201)},
				getSession{as: "a"},
			},
		},
	})
}

// awaitUsage polls the view of the session until its usage input tokens reach input.
type awaitUsage struct {
	as    string
	input int
}

func (a awaitUsage) run(t *testing.T, r *run) {
	t.Helper()
	id := r.id(t, a.as)
	testpoll.Until(t, waitBound, "the usage did not reach the title call", func() bool {
		body, _ := r.drv.GetSession(t, id).Body.(map[string]any)
		u, _ := body["usage"].(map[string]any)
		return u != nil && fmt.Sprint(u["input_tokens"]) == fmt.Sprint(a.input)
	})
}

// claudeTitleCall records what the one-shot spawn of the CLI, the one that keeps no session, was given:
// whether its system prompt holds text, and the output cap and thinking switch of its environment.
type claudeTitleCall struct{ as, contains string }

func (a claudeTitleCall) run(t *testing.T, r *run) {
	t.Helper()
	d := claudeDriverOf(t, r)
	data, err := os.ReadFile(d.argvLog)
	if err != nil {
		t.Fatalf("read argv log: %v", err)
	}
	var shots, others, shotSaw, otherSaw int
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var argv []string
		if err := json.Unmarshal([]byte(line), &argv); err != nil {
			t.Fatalf("decode argv line %q: %v", line, err)
		}
		i := slices.IndexFunc(argv, func(s string) bool { return s == "--system-prompt" || s == "--append-system-prompt" })
		saw := i >= 0 && i+1 < len(argv) && strings.Contains(argv[i+1], a.contains)
		if slices.Contains(argv, "--no-session-persistence") {
			shots++
			if saw {
				shotSaw++
			}
		} else {
			others++
			if saw {
				otherSaw++
			}
		}
	}
	env, err := os.ReadFile(d.envLines)
	if err != nil {
		t.Fatalf("read env lines: %v", err)
	}
	caps, thinking := []string{}, []string{}
	for _, line := range strings.Split(strings.TrimSpace(string(env)), "\n") {
		var vars []string
		if err := json.Unmarshal([]byte(line), &vars); err != nil {
			t.Fatalf("decode env line %q: %v", line, err)
		}
		for _, v := range vars {
			if c, ok := strings.CutPrefix(v, "CLAUDE_CODE_MAX_OUTPUT_TOKENS="); ok {
				caps = append(caps, c)
			}
			if c, ok := strings.CutPrefix(v, "CLAUDE_CODE_DISABLE_THINKING="); ok {
				thinking = append(thinking, c)
			}
		}
	}
	r.record(t, "claude_title_call", a.as, callResult{Status: http.StatusOK, Body: map[string]any{
		"one_shot_runs": shots, "one_shot_runs_with_text": shotSaw, "other_runs": others, "other_runs_with_text": otherSaw,
		"output_caps": caps, "thinking_disabled": thinking}})
}

func TestContractSessionTitleModel(t *testing.T) {
	turn := harnesstest.Step{Name: "turn", Match: notTitleRequest, Reply: harnesstest.Reply{Text: "ok"}, Repeat: true}
	runScenarios(t, []scenario{
		{
			name:   "session_title_model_on_a_model_that_runs_its_own_agent_loop_writes_the_title",
			driver: ownsLoopConfig(map[string]any{"title_model": "claude-code/sonnet", "append_system_prompt": []string{"box guidance marker"}}),
			model:  []harnesstest.Step{turn},
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "please look at why login is flaky"},
				waitIdle{as: "a"},
				awaitTitle{as: "a", title: "Claude answer"},
				awaitUsage{as: "a", input: 12},
				claudeTitleCall{as: "a", contains: "box guidance marker"},
				getSession{as: "a"},
			},
		},
		{
			name:       "session_title_model_writes_the_title_after_the_first_prompt",
			concurrent: true,
			config:     map[string]any{"title_model": "anthropic/title-model"},
			model: []harnesstest.Step{
				turn,
				{Name: "title", Match: isTitleRequest, Reply: harnesstest.Reply{Text: "\n\"Fix the flaky login test.\"\nignored second line", Block: true, Usage: harnesstest.Usage{Input: 11, Output: 7}}},
			},
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "please look at why login is flaky"},
				waitIdle{as: "a"},
				awaitRequests{n: 2},
				release{step: "title"},
				awaitTitle{as: "a", title: "Fix the flaky login test"},
				awaitUsage{as: "a", input: 16},
				getSession{as: "a"},
				journalPage{as: "a"},
			},
		},
		{
			name:       "session_title_rename_to_the_derived_title_beats_a_later_model_title",
			concurrent: true,
			config:     map[string]any{"title_model": "anthropic/title-model"},
			model: []harnesstest.Step{
				turn,
				{Name: "title", Match: isTitleRequest, Reply: harnesstest.Reply{Text: "Model title", Block: true, Usage: harnesstest.Usage{Input: 11, Output: 7}}},
			},
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "please look at why login is flaky"},
				waitIdle{as: "a"},
				awaitRequests{n: 2},
				setTitle{as: "a", title: "please look at why login is flaky"},
				release{step: "title"},
				awaitUsage{as: "a", input: 16},
				getSession{as: "a"},
			},
		},
		{
			name:       "session_title_model_that_answers_empty_keeps_the_derived_title",
			concurrent: true,
			config:     map[string]any{"title_model": "anthropic/title-model"},
			model: []harnesstest.Step{
				turn,
				{Name: "title", Match: isTitleRequest, Reply: harnesstest.Reply{Text: "", Block: true, Usage: harnesstest.Usage{Input: 11, Output: 7}}},
			},
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "please look at why login is flaky"},
				waitIdle{as: "a"},
				awaitRequests{n: 2},
				release{step: "title"},
				awaitUsage{as: "a", input: 16},
				getSession{as: "a"},
				journalPage{as: "a"},
			},
		},
	})
}

func TestContractSessionTitleModelLong(t *testing.T) {
	turn := harnesstest.Step{Name: "turn", Match: notTitleRequest, Reply: harnesstest.Reply{Text: "ok"}, Repeat: true}
	runScenarios(t, []scenario{
		{
			name:       "session_title_model_of_ten_words_stays_whole",
			concurrent: true,
			config:     map[string]any{"title_model": "anthropic/title-model"},
			model: []harnesstest.Step{
				turn,
				{Name: "title", Match: isTitleRequest, Reply: harnesstest.Reply{Text: "Jev classifier for repo and project routing on every box", Block: true, Usage: harnesstest.Usage{Input: 11, Output: 7}}},
			},
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "please look at why login is flaky"},
				waitIdle{as: "a"},
				awaitRequests{n: 2},
				release{step: "title"},
				awaitTitle{as: "a", title: "Jev classifier for repo and project routing on every box"},
				awaitUsage{as: "a", input: 16},
				getSession{as: "a"},
			},
		},
	})
}

func TestContractSessionTitleModelInput(t *testing.T) {
	turn := harnesstest.Step{Name: "turn", Match: notTitleRequest, Reply: harnesstest.Reply{Text: "ok"}, Repeat: true}
	var quoted strings.Builder
	quoted.WriteString("Quoted thread:\n")
	for i := range 40 {
		fmt.Fprintf(&quoted, "- earlier note %02d about the weekly status of the team\n", i)
	}
	quoted.WriteString("Current request:\nrename the flaky login test and rerun it")
	runScenarios(t, []scenario{
		{
			name:       "session_title_model_of_a_long_prompt_sees_its_head_and_its_end",
			concurrent: true,
			config:     map[string]any{"title_model": "anthropic/title-model"},
			model: []harnesstest.Step{
				turn,
				{Name: "title", Match: isTitleRequest, Reply: harnesstest.Reply{Text: "Rename the flaky login test", Block: true}},
			},
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: quoted.String()},
				waitIdle{as: "a"},
				awaitRequests{n: 2},
				titleRequest{as: "a", has: "Quoted thread:\n- earlier note 00"},
				titleRequest{as: "a", has: "Current request:\nrename the flaky login test and rerun it\n</message>"},
				release{step: "title"},
				awaitTitle{as: "a", title: "Rename the flaky login test"},
			},
		},
		{
			name:       "session_title_model_prompt_names_the_request_and_not_a_link",
			concurrent: true,
			config:     map[string]any{"title_model": "anthropic/title-model"},
			model: []harnesstest.Step{
				turn,
				{Name: "title", Match: isTitleRequest, Reply: harnesstest.Reply{Text: "Review of a forwarded change", Block: true}},
			},
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "Subject: Fwd: change\nplease review the forwarded change"},
				waitIdle{as: "a"},
				awaitRequests{n: 2},
				titleRequest{as: "a", has: "Never use a URL, an email address, or a subject line as the title"},
				release{step: "title"},
				awaitTitle{as: "a", title: "Review of a forwarded change"},
			},
		},
	})
}

func TestContractSessionTitleRetry(t *testing.T) {
	turn := harnesstest.Step{Name: "turn", Match: notTitleRequest, Reply: harnesstest.Reply{Text: "ok"}, Repeat: true}
	runScenarios(t, []scenario{
		{
			name:       "session_title_model_asks_again_once_after_an_account_change",
			concurrent: true,
			config:     map[string]any{"title_model": "anthropic/title-model"},
			model: []harnesstest.Step{
				turn,
				{Name: "empty", Match: isTitleRequest, Reply: harnesstest.Reply{Text: "", Block: true}},
				{Name: "title", Match: isTitleRequest, Reply: harnesstest.Reply{Text: "Flaky login test", Block: true, Usage: harnesstest.Usage{Input: 11, Output: 7}}},
			},
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "please look at why login is flaky"},
				waitIdle{as: "a"},
				awaitRequests{n: 2},
				release{step: "empty"},
				awaitDerivedRecord{as: "a"},
				setAccounts{as: "a", accounts: map[string]string{"anthropic": "acct_second"}},
				awaitRequests{n: 3},
				setAccounts{as: "a", accounts: map[string]string{"anthropic": "acct_third"}},
				release{step: "title"},
				awaitTitle{as: "a", title: "Flaky login test"},
				setAccounts{as: "a", accounts: map[string]string{"anthropic": "acct_fourth"}},
				submit{as: "a", text: "second prompt"},
				waitIdle{as: "a"},
				getSession{as: "a"},
				journalPage{as: "a"},
			},
		},
	})
}
