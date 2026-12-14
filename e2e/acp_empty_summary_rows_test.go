package e2e

import (
	"slices"
	"strings"
	"testing"

	"go.majorcontext.com/harness/harnesstest"
)

const emptySummaryReason = "compaction failed: the model returned an empty summary"

var (
	acpEmptySummary  = harnesstest.Step{Name: "empty summary", Match: summaryRequest, Reply: harnesstest.Reply{Text: " "}, Repeat: true}
	acpOverThreshold = map[string]any{"context_window_tokens": 1000, "compaction_keep_turns": 1}
)

// acpEcho is a bash call to echo word, as the reply to a request with n assistant messages.
func acpEcho(n int, id, word string, in int) harnesstest.Step {
	return harnesstest.Step{Name: id, Match: func(r harnesstest.Request) bool { return !summaryRequest(r) && assistantTurns(n)(r) },
		Reply: harnesstest.Reply{ToolCalls: []harnesstest.ToolCall{{ID: id, Name: "bash", Input: map[string]any{"command": "echo " + word}}},
			Usage: harnesstest.Usage{Input: in, Output: 1}}}
}

// acpCompactionOrder lists the compaction updates and summary chunks that the agent sent, in order.
func acpCompactionOrder(c *acpConn) []string {
	var order []string
	for _, f := range c.wire {
		switch updateKind(f) {
		case "compaction_update":
			status, _ := acpUpdateBody(f)["status"].(string)
			order = append(order, "update:"+status)
		case "compaction_summary_chunk":
			order = append(order, "chunk")
		}
	}
	return order
}

func acpThreeTurns(check acpCheck) []acpStep {
	return []acpStep{
		acpInit{version: 1, want: 1, compaction: true},
		acpNew{as: "a"},
		acpPrompt{as: "a", text: "one", stop: "end_turn"},
		acpPrompt{as: "a", text: "two", stop: "end_turn"},
		acpPrompt{as: "a", text: "three", stop: "end_turn"},
		check,
	}
}

func acpOneToolTurn(check acpCheck) []acpStep {
	return []acpStep{
		acpInit{version: 1, want: 1, compaction: true},
		acpNew{as: "a"},
		acpPrompt{as: "a", text: "go", stop: "end_turn"},
		check,
	}
}

// acpWantFailedEmptySummary fails t unless the last compaction update is failed with the empty-summary reason.
func acpWantFailedEmptySummary(t *testing.T, c *acpConn) {
	t.Helper()
	updates := acpUpdatesOf(c, "compaction_update")
	if len(updates) == 0 {
		t.Fatal("no compaction_update")
	}
	last := updates[len(updates)-1]
	if last["status"] != "failed" || last["error"] != emptySummaryReason {
		t.Errorf("last compaction update = %v, want failed with %q", last, emptySummaryReason)
	}
}

var acpEmptySummaryScenarios = []acpScenario{
	{
		name:   "an_empty_summary_is_asked_again_and_the_second_summary_compacts",
		cite:   "A `compaction.applied` record sends the summary as one `compaction_summary_chunk` with a `text` block, then a `compaction_update` with the status `completed`.",
		config: acpOverThreshold,
		model: []harnesstest.Step{
			usedText("one", 5), usedText("two", 900),
			{Name: "empty summary", Match: summaryRequest, Reply: harnesstest.Reply{Text: " "}},
			{Name: "summary", Match: summaryRequest, Reply: harnesstest.Reply{Text: "gist"}},
			usedText("three", 5),
		},
		steps: acpThreeTurns(func(t *testing.T, c *acpConn) {
			if got, want := acpCompactionOrder(c), []string{"update:in_progress", "chunk", "update:completed"}; !slices.Equal(got, want) {
				t.Fatalf("compaction frames = %v, want %v", got, want)
			}
		}),
	},
	{
		name:   "a_summary_empty_twice_fails_the_compaction_with_its_reason",
		cite:   "A `status` frame with `compaction_failed` sends a `compaction_update` with the status `failed`, and with the `error` of the frame when it has one.",
		config: acpOverThreshold,
		model:  []harnesstest.Step{usedText("one", 5), usedText("two", 900), acpEmptySummary, usedText("three", 5)},
		steps: acpThreeTurns(func(t *testing.T, c *acpConn) {
			if got, want := acpCompactionOrder(c), []string{"update:in_progress", "update:failed"}; !slices.Equal(got, want) {
				t.Fatalf("compaction frames = %v, want %v", got, want)
			}
			acpWantFailedEmptySummary(t, c)
		}),
	},
	{
		name:      "a_summary_empty_twice_inside_a_turn_sends_a_failed_compaction_and_the_turn_goes_on",
		cite:      "A `compaction_failed` frame with an `error` and no earlier `compacting` frame, a compaction inside a turn, sends one such update with the turn ID as the compaction ID.",
		config:    acpOverThreshold,
		needsExec: true,
		model: []harnesstest.Step{acpEcho(0, "toolu_1", "one", 10), acpEcho(1, "toolu_2", "two", 900), acpEmptySummary,
			acpEcho(2, "toolu_3", "three", 900),
			{Name: "done", Match: func(r harnesstest.Request) bool { return !summaryRequest(r) && assistantTurns(3)(r) }, Reply: harnesstest.Reply{Text: "done"}}},
		steps: acpOneToolTurn(func(t *testing.T, c *acpConn) {
			if got, want := acpCompactionOrder(c), []string{"update:failed"}; !slices.Equal(got, want) {
				t.Fatalf("compaction frames = %v, want %v", got, want)
			}
			acpWantFailedEmptySummary(t, c)
		}),
	},
	{
		name:      "a_compaction_inside_a_turn_that_succeeds_sends_one_completed_entity",
		cite:      "A `compaction.applied` record with no earlier `compacting` frame, such as a compaction inside a turn of the harness loop, sends the chunk and the `completed` update only.",
		config:    acpOverThreshold,
		needsExec: true,
		model: []harnesstest.Step{acpEcho(0, "toolu_1", "one", 10), acpEcho(1, "toolu_2", "two", 900),
			{Name: "summary", Match: summaryRequest, Reply: harnesstest.Reply{Text: "gist"}, Repeat: true},
			{Name: "done", Match: func(r harnesstest.Request) bool { return !summaryRequest(r) }, Reply: harnesstest.Reply{Text: "done"}}},
		steps: acpOneToolTurn(func(t *testing.T, c *acpConn) {
			if got, want := acpCompactionOrder(c), []string{"chunk", "update:completed"}; !slices.Equal(got, want) {
				t.Fatalf("compaction frames = %v, want %v", got, want)
			}
			u := acpUpdatesOf(c, "compaction_update")[0]
			if id, _ := u["compactionId"].(string); !strings.HasPrefix(id, "cmpsum_") {
				t.Errorf("compaction ID = %q, want the ID of the summary message", id)
			}
			if _, ok := u["error"]; ok {
				t.Errorf("compaction update %v has an error", u)
			}
		}),
	},
}
