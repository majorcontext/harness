package e2e

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/majorcontext/harness/harnesstest"
)

func TestContractChildren(t *testing.T) {
	delegate := harnesstest.Step{Name: "delegate", Match: harnesstest.LastUserText("delegate"), Reply: harnesstest.Reply{ToolCalls: []harnesstest.ToolCall{{
		ID: "toolu_1", Name: "task", Input: map[string]any{"agent": "general-purpose", "prompt": "child work"},
	}}}}
	runScenarios(t, []scenario{
		{
			name:       "task_child_result_reaches_parent",
			concurrent: true,
			model: []harnesstest.Step{
				{Name: "delegate", Match: harnesstest.LastUserText("delegate"), Reply: harnesstest.Reply{ToolCalls: []harnesstest.ToolCall{{
					ID: "toolu_1", Name: "task", Input: map[string]any{"agent": "general-purpose", "prompt": "child work"},
				}}}},
				{Name: "child", Match: harnesstest.LastUserText("child work"), Reply: harnesstest.Reply{Text: "child done", Block: true}},
				{Name: "ack", Match: harnesstest.LastToolResult("task"), Reply: harnesstest.Reply{Text: "waiting"}},
				{Name: "parent", Match: harnesstest.LastUserText("child done"), Reply: harnesstest.Reply{Text: "parent done"}},
			},
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "delegate"},
				// The child holds its reply until the parent's ack request exists, so the
				// result cannot ride on that request.
				awaitRequests{n: 3},
				release{step: "child"},
				awaitRequests{n: 4},
				waitIdle{as: "a"},
				create{as: "other"},
				listSessions{parent: "a"},
			},
		},
		{
			name:       "child_error_delivered",
			concurrent: true,
			model: []harnesstest.Step{
				delegate,
				// The child holds its tool call until the parent's ack request exists, so
				// the failure cannot ride on that request.
				{Name: "child", Match: harnesstest.LastUserText("child work"), Reply: harnesstest.Reply{Text: "looking", Block: true, ToolCalls: []harnesstest.ToolCall{{
					ID: "toolu_2", Name: "ls", Input: map[string]any{"path": "."},
				}}}},
				{Name: "child_error", Match: harnesstest.LastToolResult("ls"), Reply: harnesstest.Reply{HTTPStatus: 400, ErrorMessage: "child request rejected"}},
				{Name: "ack", Match: harnesstest.LastToolResult("task"), Reply: harnesstest.Reply{Text: "waiting"}},
				{Name: "parent", Match: harnesstest.LastUserText("A background task"), Reply: harnesstest.Reply{Text: "parent done"}},
			},
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "delegate"},
				awaitRequests{n: 3},
				release{step: "child"},
				awaitRequests{n: 5},
				waitIdle{as: "a"},
				bindChild{as: "kid", parent: "a", record: true},
				getSession{as: "kid"},
				getSession{as: "a"},
			},
		},
	})
}

func TestContractChildrenBusyParent(t *testing.T) {
	delegate := harnesstest.Step{Name: "delegate", Match: harnesstest.LastUserText("delegate"), Reply: harnesstest.Reply{ToolCalls: []harnesstest.ToolCall{{
		ID: "toolu_1", Name: "task", Input: map[string]any{"agent": "general-purpose", "prompt": "child work"},
	}}}}
	runScenarios(t, []scenario{
		{
			name:       "child_report_reaches_a_busy_parent_at_the_tool_boundary",
			concurrent: true,
			model: []harnesstest.Step{
				delegate,
				// The child holds its tool call until the parent's ack request exists, so
				// the child ends while the parent runs a tool.
				{Name: "child", Match: harnesstest.LastUserText("child work"), Reply: harnesstest.Reply{Text: "looking", Block: true, ToolCalls: []harnesstest.ToolCall{
					{ID: "toolu_2", Name: "ls", Input: map[string]any{"path": "."}},
				}}},
				{Name: "child_done", Match: harnesstest.LastToolResult("ls"), Reply: harnesstest.Reply{Text: "child done"}},
				{Name: "ack", Match: harnesstest.LastToolResult("task"), Reply: harnesstest.Reply{Block: true, ToolCalls: []harnesstest.ToolCall{
					{ID: "toolu_bash", Name: "bash", Input: map[string]any{"command": "sleep 0.3"}},
				}}},
				{Name: "after", Reply: harnesstest.Reply{Text: "parent done"}, Repeat: true},
			},
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "delegate"},
				awaitRequests{n: 3},
				release{step: "child"},
				awaitRequests{n: 4},
				bindChild{as: "kid", parent: "a"},
				awaitSettled{as: "kid", parent: "a"},
				release{step: "ack"},
				waitIdle{as: "a"},
			},
		},
		{
			name:       "child_error_reaches_a_busy_parent_at_the_tool_boundary",
			concurrent: true,
			model: []harnesstest.Step{
				delegate,
				{Name: "child", Match: harnesstest.LastUserText("child work"), Reply: harnesstest.Reply{Text: "looking", Block: true, ToolCalls: []harnesstest.ToolCall{
					{ID: "toolu_2", Name: "ls", Input: map[string]any{"path": "."}},
				}}},
				{Name: "child_error", Match: harnesstest.LastToolResult("ls"), Reply: harnesstest.Reply{HTTPStatus: 400, ErrorMessage: "child request rejected"}},
				{Name: "ack", Match: harnesstest.LastToolResult("task"), Reply: harnesstest.Reply{Block: true, ToolCalls: []harnesstest.ToolCall{
					{ID: "toolu_bash", Name: "bash", Input: map[string]any{"command": "sleep 0.3"}},
				}}},
				{Name: "after", Reply: harnesstest.Reply{Text: "parent done"}, Repeat: true},
			},
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "delegate"},
				awaitRequests{n: 3},
				release{step: "child"},
				awaitRequests{n: 4},
				bindChild{as: "kid", parent: "a"},
				awaitSettled{as: "kid", parent: "a"},
				release{step: "ack"},
				waitIdle{as: "a"},
			},
		},
	})
}

func TestContractChildReportText(t *testing.T) {
	longError := "request rejected api_key=abcd1234efgh5678 " + strings.Repeat("detail ", 100)
	longHint := "You have reached your specified API usage limits. You will regain access on api_key=abcd1234efgh5678 " + strings.Repeat("later ", 60)
	readHandle := harnesstest.Step{Name: "read", Match: harnesstest.LastToolResult("bash"), Reply: harnesstest.Reply{ToolCalls: []harnesstest.ToolCall{
		{ID: "toolu_read", Name: "read_tool_result", Input: map[string]any{"handle": "trh_1"}},
	}}}
	runScenarios(t, []scenario{
		busyChildReport("child_usage_limit_reaches_a_busy_parent", nil, harnesstest.Reply{HTTPStatus: 429, ErrorMessage: usageLimitMessage}),
		busyChildReport("child_rate_limit_reaches_a_busy_parent", map[string]any{"stream_max_retries": 0}, harnesstest.Reply{HTTPStatus: 429, ErrorMessage: "slow down"}),
		busyChildReport("child_long_result_reaches_a_busy_parent", nil, harnesstest.Reply{Text: strings.Repeat("long result ", 400)}),
		busyChildReport("child_result_within_the_byte_limit_reaches_a_busy_parent", nil, harnesstest.Reply{Text: strings.Repeat("wide result ", 337)}),
		busyChildReport("child_long_error_reaches_a_busy_parent", nil, harnesstest.Reply{HTTPStatus: 400, ErrorMessage: longError}),
		busyChildReport("child_usage_limit_with_a_long_hint_reaches_a_busy_parent", nil, harnesstest.Reply{HTTPStatus: 429, ErrorMessage: longHint}),
		busyChildReport("child_long_result_handle_reads_back", nil, harnesstest.Reply{Text: strings.Repeat("long result ", 400)}, readHandle),
	})
}

// busyChildReport is a child that ends with finish while its parent runs a tool.
func busyChildReport(name string, config map[string]any, finish harnesstest.Reply, parentSteps ...harnesstest.Step) scenario {
	model := []harnesstest.Step{
		{Name: "delegate", Match: harnesstest.LastUserText("delegate"), Reply: harnesstest.Reply{ToolCalls: []harnesstest.ToolCall{{
			ID: "toolu_1", Name: "task", Input: map[string]any{"agent": "general-purpose", "prompt": "child work"},
		}}}},
		{Name: "child", Match: harnesstest.LastUserText("child work"), Reply: harnesstest.Reply{Text: "looking", Block: true, ToolCalls: []harnesstest.ToolCall{
			{ID: "toolu_2", Name: "ls", Input: map[string]any{"path": "."}},
		}}},
		{Name: "child_end", Match: harnesstest.LastToolResult("ls"), Reply: finish},
		{Name: "ack", Match: harnesstest.LastToolResult("task"), Reply: harnesstest.Reply{Block: true, ToolCalls: []harnesstest.ToolCall{
			{ID: "toolu_bash", Name: "bash", Input: map[string]any{"command": "sleep 0.3"}},
		}}},
	}
	model = append(append(model, parentSteps...), harnesstest.Step{Name: "after", Reply: harnesstest.Reply{Text: "parent done"}, Repeat: true})
	return scenario{
		name:       name,
		concurrent: true,
		config:     config,
		model:      model,
		actions: []action{
			create{as: "a"},
			submit{as: "a", text: "delegate"},
			awaitRequests{n: 3},
			release{step: "child"},
			awaitRequests{n: 4},
			bindChild{as: "kid", parent: "a"},
			awaitSettled{as: "kid", parent: "a"},
			release{step: "ack"},
			waitIdle{as: "a"},
		},
	}
}

func TestContractChildCrashReport(t *testing.T) {
	delegate := harnesstest.Step{Name: "delegate", Match: harnesstest.LastUserText("delegate"), Reply: harnesstest.Reply{ToolCalls: []harnesstest.ToolCall{{
		ID: "toolu_1", Name: "task", Input: map[string]any{"agent": "general-purpose", "prompt": "child work"},
	}}}}
	runScenarios(t, []scenario{
		{
			// A parent that a restart reopens runs its queued input, and the reopened child ends crashed into that busy turn.
			name:       "child_crash_reaches_a_busy_parent",
			concurrent: true,
			model: []harnesstest.Step{
				delegate,
				{Name: "child", Match: harnesstest.LastUserText("child work"), Reply: harnesstest.Reply{Text: "partial", Block: true}},
				{Name: "ack", Match: harnesstest.LastToolResult("task"), Reply: harnesstest.Reply{Text: "waiting", Block: true}},
				{Name: "after", Match: harnesstest.LastToolResult("bash"), Reply: harnesstest.Reply{Text: "rest"}, Repeat: true},
				{Name: "next", Match: harnesstest.LastUserText("next"), Reply: harnesstest.Reply{Block: true, ToolCalls: []harnesstest.ToolCall{
					{ID: "toolu_bash", Name: "bash", Input: map[string]any{"command": "sleep 0.3"}},
				}}, Repeat: true},
			},
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "delegate"},
				awaitRequests{n: 3},
				enqueueNext{as: "a", text: "next"},
				bindChild{as: "kid", parent: "a", record: true},
				restart{kill: true},
				// serve listens before it opens the sessions, so the read waits for the recovery of the crashed child.
				awaitSettled{as: "kid", parent: "a"},
				awaitChildReport{parent: "a"},
				getSession{as: "a"},
				getSession{as: "kid"},
				release{step: "next"},
				waitIdle{as: "kid"},
				waitIdle{as: "a"},
				getSession{as: "kid"},
				getSession{as: "a"},
			},
		},
	})
}

func TestContractChildrenControl(t *testing.T) {
	delegate := harnesstest.Step{Name: "delegate", Match: harnesstest.LastUserText("delegate"), Reply: harnesstest.Reply{ToolCalls: []harnesstest.ToolCall{{
		ID: "toolu_1", Name: "task", Input: map[string]any{"agent": "general-purpose", "prompt": "child work"},
	}}}}
	runScenarios(t, []scenario{
		{
			// Known defect, pinned: after SIGKILL the running child reloads idle and the parent loses its children.
			name:       "child_crash_recovered",
			concurrent: true,
			model: []harnesstest.Step{
				delegate,
				{Name: "child", Match: harnesstest.LastUserText("child work"), Reply: harnesstest.Reply{Text: "partial", Block: true}},
				{Name: "ack", Match: harnesstest.LastToolResult("task"), Reply: harnesstest.Reply{Text: "waiting"}},
				{Name: "rest", Reply: harnesstest.Reply{Text: "rest"}, Repeat: true},
			},
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "delegate"},
				awaitRequests{n: 3},
				waitIdle{as: "a"},
				bindChild{as: "kid", parent: "a", record: true},
				getSession{as: "kid"},
				restart{kill: true},
				getSession{as: "kid"},
				waitIdle{as: "kid"},
				getSession{as: "a"},
			},
		},
		{
			// Known defect, pinned: cancel_tree marks an idle root canceled and drops the child's queued send.
			name:       "send_to_child_and_cancel_tree",
			concurrent: true,
			model: []harnesstest.Step{
				delegate,
				{Name: "child", Match: harnesstest.LastUserText("child work"), Reply: harnesstest.Reply{Text: "partial", Block: true}},
				{Name: "ack", Match: harnesstest.LastToolResult("task"), Reply: harnesstest.Reply{Text: "waiting"}},
				{Name: "rest", Reply: harnesstest.Reply{Text: "rest"}, Repeat: true},
			},
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "delegate"},
				awaitRequests{n: 3},
				waitIdle{as: "a"},
				bindChild{as: "kid", parent: "a", record: true},
				sendToSession{as: "kid", text: "more"},
				cancelTree{as: "a"},
				waitIdle{as: "kid"},
				getSession{as: "kid"},
				getSession{as: "a"},
				sendToSession{as: "kid", text: "again"},
				waitIdle{as: "kid"},
				getSession{as: "kid"},
			},
		},
	})
}

func TestContractChildUsageLimit(t *testing.T) {
	delegate := harnesstest.Step{Name: "delegate", Match: harnesstest.LastUserText("delegate"), Reply: harnesstest.Reply{ToolCalls: []harnesstest.ToolCall{{
		ID: "toolu_1", Name: "task", Input: map[string]any{"agent": "general-purpose", "prompt": "child work"},
	}}}}
	runScenarios(t, []scenario{
		{
			name:       "child_usage_limit_delivered",
			concurrent: true,
			model: []harnesstest.Step{
				delegate,
				{Name: "child", Match: harnesstest.LastUserText("child work"), Reply: harnesstest.Reply{Text: "looking", Block: true, ToolCalls: []harnesstest.ToolCall{{
					ID: "toolu_2", Name: "ls", Input: map[string]any{"path": "."},
				}}}},
				{Name: "child_wall", Match: harnesstest.LastToolResult("ls"), Reply: harnesstest.Reply{HTTPStatus: 429, ErrorMessage: usageLimitMessage}},
				{Name: "ack", Match: harnesstest.LastToolResult("task"), Reply: harnesstest.Reply{Text: "waiting"}},
				{Name: "parent", Match: harnesstest.LastUserText("A background task"), Reply: harnesstest.Reply{Text: "parent done"}},
			},
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "delegate"},
				awaitRequests{n: 3},
				release{step: "child"},
				awaitRequests{n: 5},
				waitIdle{as: "a"},
				bindChild{as: "kid", parent: "a", record: true},
				getSession{as: "kid"},
				getSession{as: "a"},
			},
		},
	})
}

func TestContractChildrenEnd(t *testing.T) {
	model := []harnesstest.Step{
		{Name: "delegate", Match: harnesstest.LastUserText("delegate"), Reply: harnesstest.Reply{ToolCalls: []harnesstest.ToolCall{{
			ID: "toolu_1", Name: "task", Input: map[string]any{"agent": "general-purpose", "prompt": "child work"},
		}}}},
		{Name: "child", Match: harnesstest.LastUserText("child work"), Reply: harnesstest.Reply{Text: "partial", Block: true}},
		{Name: "ack", Match: harnesstest.LastToolResult("task"), Reply: harnesstest.Reply{Text: "waiting"}},
		{Name: "rest", Reply: harnesstest.Reply{Text: "rest"}, Repeat: true},
	}
	reopenModel := []harnesstest.Step{
		{Name: "ack", Match: harnesstest.LastToolResult("task"), Reply: harnesstest.Reply{Text: "waiting"}, Repeat: true},
	}
	for n := 1; n <= 3; n++ {
		reopenModel = append(reopenModel,
			harnesstest.Step{Name: fmt.Sprintf("delegate %d", n), Match: harnesstest.LastUserText(fmt.Sprintf("delegate %d", n)), Reply: harnesstest.Reply{ToolCalls: []harnesstest.ToolCall{{
				ID: fmt.Sprintf("toolu_%d", n), Name: "task", Input: map[string]any{"agent": "general-purpose", "prompt": fmt.Sprintf("child work %d", n)},
			}}}},
			harnesstest.Step{Name: fmt.Sprintf("child %d", n), Match: harnesstest.LastUserText(fmt.Sprintf("child work %d", n)), Reply: harnesstest.Reply{Text: "partial", Block: true}})
	}
	reopenModel = append(reopenModel, harnesstest.Step{Name: "rest", Reply: harnesstest.Reply{Text: "rest"}, Repeat: true})
	endIdleParent := []action{
		create{as: "a"},
		submit{as: "a", text: "delegate"},
		awaitRequests{n: 3},
		waitIdle{as: "a"},
		bindChild{as: "kid", parent: "a", record: true, staysActive: true},
		endSession{as: "a"},
	}
	runScenarios(t, []scenario{
		{
			name:       "end_idle_parent_cancels_running_child",
			concurrent: true,
			model:      model,
			actions:    append(slices.Clone(endIdleParent), getSession{as: "kid"}, getSession{as: "a"}),
		},
		{
			name:       "end_then_send_runs_no_report_of_the_stopped_child",
			concurrent: true,
			model:      model,
			actions:    append(slices.Clone(endIdleParent), awaitTurnEnd{as: "kid"}, submit{as: "a", text: "again"}, waitIdle{as: "a"}, getSession{as: "a"}),
		},
		{
			name:       "end_then_open_before_the_child_turn_ends_runs_no_report",
			concurrent: true,
			model:      reopenModel,
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "delegate 1"}, awaitRequests{n: 3}, waitIdle{as: "a"},
				submit{as: "a", text: "delegate 2"}, awaitRequests{n: 6}, waitIdle{as: "a"},
				submit{as: "a", text: "delegate 3"}, awaitRequests{n: 9}, waitIdle{as: "a"},
				bindChild{as: "kid", parent: "a", nth: 2, record: true, staysActive: true},
				endWhileOpened{as: "a"},
				awaitTurnEnd{as: "kid"},
				waitIdle{as: "a"},
			},
		},
	})
}

// The serve binary refuses input to a session that its DELETE canceled, so no serve
// golden holds these rows: they run on the runtime host only. A stop that
// the end walk made sends no report; any other stop still reports canceled.
func TestContractRuntimeChildReportsAfterEnd(t *testing.T) {
	skipShort(t)
	t.Parallel()
	if os.Getenv(runtimeEnv) == "" {
		return
	}
	call := func(id, prompt string) harnesstest.ToolCall {
		return harnesstest.ToolCall{ID: id, Name: "task", Input: map[string]any{"agent": "general-purpose", "prompt": prompt}}
	}
	blocked := func(name, text string) harnesstest.Step {
		return harnesstest.Step{Name: name, Match: harnesstest.LastUserText(text), Reply: harnesstest.Reply{Text: "partial", Block: true}}
	}
	ack := harnesstest.Step{Name: "ack", Match: harnesstest.LastToolResult("task"), Reply: harnesstest.Reply{Text: "waiting"}, Repeat: true}
	rest := harnesstest.Step{Name: "rest", Reply: harnesstest.Reply{Text: "rest"}, Repeat: true}
	delegate := harnesstest.Step{Name: "delegate", Match: harnesstest.LastUserText("delegate"), Reply: harnesstest.Reply{ToolCalls: []harnesstest.ToolCall{call("toolu_1", "child work")}}}
	endA := []action{
		create{as: "a"},
		submit{as: "a", text: "delegate"},
		awaitRequests{n: 3},
		waitIdle{as: "a"},
		bindChild{as: "kid", parent: "a", record: true, staysActive: true},
		endSession{as: "a"},
	}
	for _, tc := range []struct {
		name    string
		model   []harnesstest.Step
		actions []action
		reports bool
	}{
		{
			name:  "a direct interrupt after the end reports canceled to the closed parent",
			model: []harnesstest.Step{delegate, blocked("child", "child work"), ack, blocked("more", "more"), rest},
			actions: append(slices.Clone(endA),
				submit{as: "kid", text: "more"}, awaitRequests{n: 4}, interrupt{as: "kid"}, awaitRequests{n: 5}),
			reports: true,
		},
		{
			name: "a tree interrupt after the end settles the closed parent with no report input",
			model: []harnesstest.Step{delegate,
				{Name: "child", Match: harnesstest.LastUserText("child work"), Reply: harnesstest.Reply{ToolCalls: []harnesstest.ToolCall{call("toolu_2", "grand work")}}},
				blocked("grand", "grand work"), ack, blocked("more", "more"), rest},
			actions: []action{
				create{as: "a"},
				submit{as: "a", text: "delegate"},
				awaitRequests{n: 6},
				waitIdle{as: "a"},
				bindChild{as: "kid", parent: "a", record: true},
				bindChild{as: "grand", parent: "kid", record: true, staysActive: true},
				endSession{as: "kid"},
				submit{as: "grand", text: "more"},
				awaitRequests{n: 7},
				cancelTree{as: "a"},
				submit{as: "kid", text: "hello"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obs := runScenario(t, scenario{concurrent: true, model: tc.model, actions: tc.actions}, runtimeHost)
			var reported bool
			for _, r := range obs.Requests {
				for _, m := range r.Messages {
					for _, p := range m.Parts {
						reported = reported || m.Role == "user" && strings.Contains(p.Text, "failed: canceled")
					}
				}
			}
			if reported != tc.reports {
				t.Errorf("a model request holds a canceled report = %v, want %v: %+v", reported, tc.reports, obs.Requests)
			}
		})
	}
}

func TestContractListChildrenOfSeveralParents(t *testing.T) {
	var model []harnesstest.Step
	var actions []action
	for i, as := range []string{"a", "b", "c"} {
		text, work := "delegate "+as, "work of "+as
		model = append(model,
			harnesstest.Step{Name: "delegate_" + as, Match: harnesstest.LastUserText(text), Reply: harnesstest.Reply{ToolCalls: []harnesstest.ToolCall{{
				ID: "toolu_" + as, Name: "task", Input: map[string]any{"agent": "general-purpose", "prompt": work},
			}}}},
			harnesstest.Step{Name: "child_" + as, Match: harnesstest.LastUserText(work), Reply: harnesstest.Reply{Text: "done " + as, Block: true}},
			harnesstest.Step{Name: "ack_" + as, Match: harnesstest.LastToolResult("task"), Reply: harnesstest.Reply{Text: "waiting"}},
			harnesstest.Step{Name: "parent_" + as, Match: harnesstest.LastUserText("done " + as), Reply: harnesstest.Reply{Text: "parent done"}},
		)
		actions = append(actions,
			create{as: as},
			submit{as: as, text: text},
			awaitRequests{n: 3 + 4*i},
			release{step: "child_" + as},
			awaitRequests{n: 4 + 4*i},
			waitIdle{as: as},
			bindChild{as: "k" + as, parent: as},
		)
	}
	actions = append(actions,
		listSessions{parents: []string{"a", "c"}},
		listSessions{parents: []string{"a", "b", "c"}, newest: true, limit: 2},
		listSessions{parents: []string{"a", "b", "c"}, newest: true, limit: 2, after: "kb"},
	)
	runScenarios(t, []scenario{{name: "list_sessions_of_several_parents", concurrent: true, model: model, actions: actions}})
}

var listChildrenRows = map[string]runtimeRow{
	"list_sessions_of_several_parents": reGolden(specView, specListOrder, "parent, given once or more, lists only the children of those sessions, and the page echoes them as parents"),
}
