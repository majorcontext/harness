package e2e

import (
	"testing"

	"github.com/majorcontext/harness/harnesstest"
)

var effortChatRows = map[string]runtimeRow{"bifrost_raises_max_tokens_unless_reasoning_is_off": sameAsServe()}

// capIf records the response cap n of a request only when ok, so a golden omits a cap that it does not pin.
func capIf(ok bool, n int) int {
	if !ok {
		return 0
	}
	return n
}

func effortTurns(model string, levels ...string) []action {
	actions := []action{create{as: "a", model: model}}
	for _, l := range levels {
		actions = append(actions, setThinking{as: "a", level: l}, submit{as: "a", text: l}, waitIdle{as: "a"})
	}
	return actions
}

func effortSteps(levels ...string) []harnesstest.Step {
	var steps []harnesstest.Step
	for _, l := range levels {
		steps = append(steps, harnesstest.Step{Name: l, Match: harnesstest.LastUserText(l), Reply: harnesstest.Reply{Text: "ok " + l}})
	}
	return steps
}

func TestContractEffortLevels(t *testing.T) {
	runScenarios(t, []scenario{
		{
			name:    "anthropic_effort_field_carries_xhigh_and_max",
			model:   effortSteps("xhigh", "max"),
			actions: effortTurns("anthropic/claude-opus-5-5", "xhigh", "max"),
		},
		{
			name:    "anthropic_effort_field_clamps_xhigh_for_a_model_without_it",
			model:   effortSteps("xhigh", "max"),
			actions: effortTurns("anthropic/claude-sonnet-4-6", "xhigh", "max"),
		},
		{
			name:    "anthropic_budget_only_model_clamps_xhigh_and_max_to_the_high_budget",
			model:   effortSteps("xhigh", "max"),
			actions: effortTurns("anthropic/claude-haiku-4-5", "xhigh", "max"),
		},
		{
			name:    "unknown_model_clamps_xhigh_and_max_to_high",
			model:   effortSteps("xhigh", "max"),
			actions: effortTurns("anthropic/claude-unlisted-9", "xhigh", "max"),
		},
		{
			name:    "anthropic_adaptive_thinking_raises_max_tokens_for_the_level",
			model:   effortSteps("high", "max"),
			actions: effortTurns("anthropic/claude-opus-5-5", "high", "max"),
		},
		{
			name:    "bedrock_mantle_claude_id_sends_the_effort_field",
			model:   effortSteps("max"),
			actions: effortTurns("anthropic/bedrock_mantle/anthropic.claude-opus-5-5-v1:0", "max"),
		},
		{
			name:    "thinking_off_on_a_model_that_lists_off_sends_thinking_disabled",
			model:   effortSteps("off"),
			actions: effortTurns("anthropic/claude-sonnet-5", "off"),
		},
		{
			name:    "thinking_off_on_a_model_whose_thinking_can_be_disabled_sends_thinking_disabled",
			model:   effortSteps("off"),
			actions: effortTurns("anthropic/claude-opus-5", "off"),
		},
		{
			name:  "thinking_off_on_a_model_that_takes_between_tools_sends_between_tools",
			model: effortSteps("off"),
			actions: []action{
				create{as: "a", model: "anthropic/claude-sonnet-5-5"},
				command{as: "a", text: "/thinking off"}, awaitCommands{as: "a"},
				submit{as: "a", text: "off"}, waitIdle{as: "a"},
				commandRecords{as: "a"},
			},
		},
		{
			name: "thinking_off_is_not_offered_by_a_model_that_always_thinks",
			actions: []action{
				create{as: "a", model: "anthropic/claude-opus-5-5"},
				command{as: "a", text: "/thinking off"}, awaitCommands{as: "a"},
				commandRecords{as: "a"},
			},
		},
		{
			name: "thinking_command_accepts_max_and_names_the_clamp",
			actions: []action{
				create{as: "a", model: "anthropic/claude-haiku-4-5"},
				command{as: "a", text: "/thinking max"}, awaitCommands{as: "a"},
				command{as: "a", text: "/model anthropic/claude-opus-5-5"}, awaitCommands{as: "a"},
				command{as: "a", text: "/thinking max"}, awaitCommands{as: "a"},
				commandRecords{as: "a"},
			},
		},
	})
}

func TestContractEffortStoredThinking(t *testing.T) {
	steps := []harnesstest.Step{
		{Name: "first", Match: harnesstest.LastUserText("first"), Reply: harnesstest.Reply{Reasoning: "weigh it", Text: "one"}},
		{Name: "second", Match: harnesstest.LastUserText("second"), Reply: harnesstest.Reply{Text: "two"}},
	}
	toolSteps := []harnesstest.Step{
		{Name: "call", Match: harnesstest.LastUserText("go"), Reply: harnesstest.Reply{Reasoning: "plan the read", ToolCalls: []harnesstest.ToolCall{{ID: "call_1", Name: "read_file", Input: map[string]any{"path": "/nonexistent-contract-dir/missing.txt"}}}}},
		{Name: "after", Match: harnesstest.LastToolResult("read_file"), Reply: harnesstest.Reply{Text: "missing"}},
	}
	turns := func(model, level string) []action {
		actions := []action{create{as: "a", model: model}}
		if level != "" {
			actions = append(actions, setThinking{as: "a", level: level})
		}
		return append(actions, submit{as: "a", text: "first"}, waitIdle{as: "a"}, submit{as: "a", text: "second"}, waitIdle{as: "a"})
	}
	runScenarios(t, []scenario{
		{
			name:    "stored_thinking_stays_in_the_history_of_a_model_that_thinks_by_default",
			model:   steps,
			actions: turns("anthropic/claude-opus-5-5", ""),
		},
		{
			name:    "stored_thinking_stays_in_a_tool_round_of_a_model_that_thinks_by_default",
			model:   toolSteps,
			actions: []action{create{as: "a", model: "anthropic/claude-haiku-5-5"}, submit{as: "a", text: "go"}, waitIdle{as: "a"}},
		},
		{
			name:    "stored_thinking_stays_in_a_tool_round_when_off_sends_between_tools",
			model:   toolSteps,
			actions: []action{create{as: "a", model: "anthropic/claude-sonnet-5-5"}, setThinking{as: "a", level: "off"}, submit{as: "a", text: "go"}, waitIdle{as: "a"}},
		},
		{
			name:    "stored_thinking_leaves_the_history_of_a_model_with_thinking_off_by_default",
			model:   steps,
			actions: turns("anthropic/claude-opus-4-7", ""),
		},
		{
			name:    "stored_thinking_leaves_the_history_when_thinking_is_disabled_on_a_model_that_thinks_by_default",
			model:   steps,
			actions: turns("anthropic/claude-sonnet-5", "off"),
		},
		{
			name:    "stored_thinking_leaves_the_history_when_a_budget_model_has_thinking_off",
			model:   steps,
			actions: turns("anthropic/claude-haiku-4-5", "off"),
		},
	})
}

func TestContractEffortLevelsChat(t *testing.T) {
	runScenarios(t, []scenario{
		{
			name:    "bifrost_clamps_xhigh_and_max_to_high",
			chat:    true,
			model:   effortSteps("xhigh", "max"),
			actions: effortTurns("", "xhigh", "max"),
		},
		{
			name:    "bifrost_raises_max_tokens_unless_reasoning_is_off",
			chat:    true,
			model:   effortSteps("unset", "low", "high", "off"),
			actions: append([]action{create{as: "a"}, submit{as: "a", text: "unset"}, waitIdle{as: "a"}}, effortTurns("", "low", "high", "off")[1:]...),
		},
	})
}

func TestContractEffortMinimalClampsUp(t *testing.T) {
	t.Parallel()
	runCodexScenarios(t, []codexScenario{{
		scenario: scenario{
			name:  "codex_minimal_on_a_model_without_it_clamps_up_to_low",
			model: effortSteps("minimal"),
			actions: codexSession([]action{
				setModel{as: "a", model: "codex/gpt-5.5"},
				command{as: "a", text: "/thinking minimal"}, awaitCommands{as: "a"},
				commandRecords{as: "a"},
				submit{as: "a", text: "minimal"}, waitIdle{as: "a"}, recordWire{},
			}),
		},
	}})
}

func TestContractEffortLevelsCodex(t *testing.T) {
	t.Parallel()
	turn := func(model string, levels ...string) []action {
		actions := []action{setModel{as: "a", model: model}}
		for _, l := range levels {
			actions = append(actions, setThinking{as: "a", level: l}, submit{as: "a", text: l}, waitIdle{as: "a"})
		}
		return append(actions, recordWire{})
	}
	runCodexScenarios(t, []codexScenario{
		{
			scenario: scenario{
				name:    "codex_reasoning_effort_carries_xhigh_and_max",
				model:   effortSteps("xhigh", "max"),
				actions: codexSession(turn("codex/gpt-6-astra", "xhigh", "max")),
			},
		},
		{
			scenario: scenario{
				name:    "codex_clamps_a_level_that_the_model_does_not_list",
				model:   effortSteps("max", "minimal"),
				actions: codexSession(turn("codex/gpt-5.5", "max"), turn("codex/gpt-6-astra", "minimal")),
			},
		},
	})
}

func TestContractEffortLevelsClaudeCode(t *testing.T) {
	runScenarios(t, []scenario{{
		name:   "claudecode_effort_flag_carries_xhigh_and_max",
		driver: claudeLaneDriver("normal"),
		actions: []action{
			create{as: "a"},
			setThinking{as: "a", level: "xhigh"}, submit{as: "a", text: "one"}, waitIdle{as: "a"},
			setThinking{as: "a", level: "max"}, submit{as: "a", text: "two"}, waitIdle{as: "a"},
			claudeInvocations{as: "a"},
		},
	}})
}
