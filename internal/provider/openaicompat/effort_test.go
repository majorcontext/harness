package openaicompat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/majorcontext/harness/internal/message"
	"github.com/majorcontext/harness/internal/modelref"
)

// TestEffortSetsReasoningEffort: a non-off effort level sets the top-level
// reasoning_effort field to the same string.
func TestEffortSetsReasoningEffort(t *testing.T) {
	for _, e := range []modelref.Effort{modelref.EffortMinimal, modelref.EffortLow, modelref.EffortMedium, modelref.EffortHigh} {
		req := baseRequest(message.Message{Role: message.RoleUser, Parts: message.Parts{&message.Text{Text: "hi"}}})
		req.Effort = e
		out := mustTranscode(t, req)
		if out.ReasoningEffort != string(e) {
			t.Errorf("effort %q: reasoning_effort = %q", e, out.ReasoningEffort)
		}
		raw, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"reasoning_effort":"`+string(e)+`"`) {
			t.Errorf("effort %q: wire missing reasoning_effort: %s", e, raw)
		}
	}
}

// TestEffortUnsetNoReasoningEffort: EffortUnset sends no reasoning_effort,
// leaving the upstream/gateway default in force (omitempty drops the empty
// string).
func TestEffortUnsetNoReasoningEffort(t *testing.T) {
	req := baseRequest(message.Message{Role: message.RoleUser, Parts: message.Parts{&message.Text{Text: "hi"}}})
	req.Effort = modelref.EffortUnset
	out := mustTranscode(t, req)
	if out.ReasoningEffort != "" {
		t.Errorf("effort unset: reasoning_effort must be empty, got %q", out.ReasoningEffort)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "reasoning_effort") {
		t.Errorf("effort unset: wire must omit reasoning_effort: %s", raw)
	}
}

// TestEffortOffSendsLiteralOff: EffortOff sends the literal string "off" so
// a gateway upstream that reasons by default (measured: Fireworks kimi-k3 via
// Bifrost emits a full reasoning block when the field is absent, and zero
// reasoning tokens when "reasoning_effort":"off" is sent) can actually be
// told to disable reasoning. Unset must never gain this field.
func TestEffortOffSendsLiteralOff(t *testing.T) {
	req := baseRequest(message.Message{Role: message.RoleUser, Parts: message.Parts{&message.Text{Text: "hi"}}})
	req.Effort = modelref.EffortOff
	out := mustTranscode(t, req)
	if out.ReasoningEffort != "off" {
		t.Errorf("effort off: reasoning_effort = %q, want %q", out.ReasoningEffort, "off")
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"reasoning_effort":"off"`) {
		t.Errorf("effort off: wire missing literal reasoning_effort off: %s", raw)
	}
}

func TestEffortRaisesMaxTokensToTheFloorUnlessOff(t *testing.T) {
	for _, c := range []struct {
		effort    modelref.Effort
		cap, want int
	}{
		{modelref.EffortUnset, 8192, 25000},
		{modelref.EffortMinimal, 8192, 10000},
		{modelref.EffortLow, 8192, 12000},
		{modelref.EffortMedium, 8192, 18000},
		{modelref.EffortHigh, 8192, 25000},
		{modelref.EffortOff, 8192, 8192},
		{modelref.EffortOff, 32, 32},
		{modelref.EffortLow, 64000, 64000},
	} {
		req := baseRequest(message.Message{Role: message.RoleUser, Parts: message.Parts{&message.Text{Text: "hi"}}})
		req.Effort, req.MaxTokens = c.effort, c.cap
		if got := mustTranscode(t, req).MaxTokens; got != c.want {
			t.Errorf("effort %q cap %d: max_tokens = %d, want %d", c.effort, c.cap, got, c.want)
		}
	}
}
