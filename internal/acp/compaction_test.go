package acp

import (
	"encoding/json"
	"io"
	"log/slog"
	"slices"
	"testing"

	"go.majorcontext.com/harness/protocol"
)

type compactionHarness struct {
	h    *held
	st   *pumpState
	sent []map[string]any
}

func newCompactionHarness(enabled bool) *compactionHarness {
	c := &compactionHarness{st: newPumpState(protocol.Session{})}
	c.h = newHeld("ses_1", heldConfig{compaction: enabled, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		send: func(_ string, params any) error {
			body, _ := json.Marshal(params.(map[string]any)["update"])
			var u map[string]any
			_ = json.Unmarshal(body, &u)
			c.sent = append(c.sent, u)
			return nil
		}})
	return c
}

func (c *compactionHarness) event(t *testing.T, seq uint64, kind string, data any) {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	e := protocol.Event{Seq: seq, Kind: kind, Data: raw}
	switch kind {
	case protocol.KindStatus:
		err = c.h.compactionStatus(e, c.st)
	case protocol.KindCompactionApplied:
		err = c.h.compactionApplied(e, c.st)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func (c *compactionHarness) lifecycle() (out []string) {
	for _, u := range c.sent {
		id, _ := u["compactionId"].(string)
		switch u["sessionUpdate"] {
		case "compaction_update":
			status, _ := u["status"].(string)
			out = append(out, id+":"+status)
		case "compaction_summary_chunk":
			out = append(out, id+":chunk")
		}
	}
	return out
}

func TestCompactionOfTheCLIEndsAtTheRecordAndNotAtTheRunningFrame(t *testing.T) {
	c := newCompactionHarness(true)
	c.event(t, 0, protocol.KindStatus, protocol.StatusFrame{Status: protocol.StatusCompacting, TurnID: "turn_1"})
	c.event(t, 0, protocol.KindStatus, protocol.StatusFrame{Status: protocol.StatusRunning, TurnID: "turn_1"})
	c.event(t, 7, protocol.KindCompactionApplied, protocol.CompactionApplied{Summary: "the summary"})
	c.event(t, 0, protocol.KindStatus, protocol.StatusFrame{Status: protocol.StatusCompacting, TurnID: "turn_1"})
	c.event(t, 0, protocol.KindStatus, protocol.StatusFrame{Status: protocol.StatusCompactionFailed, TurnID: "turn_1"})
	want := []string{"turn_1:in_progress", "turn_1:chunk", "turn_1:completed", "turn_1_2:in_progress", "turn_1_2:failed"}
	if got := c.lifecycle(); !slices.Equal(got, want) {
		t.Errorf("lifecycle = %v, want %v", got, want)
	}
}

func TestCompactionRecordWithoutAStartFrameUsesTheSummaryMessageID(t *testing.T) {
	c := newCompactionHarness(true)
	c.event(t, 9, protocol.KindCompactionApplied, protocol.CompactionApplied{Summary: "the summary"})
	if got, want := c.lifecycle(), []string{"cmpsum_9:chunk", "cmpsum_9:completed"}; !slices.Equal(got, want) {
		t.Errorf("lifecycle = %v, want %v", got, want)
	}
}

func TestCompactionSendsNothingWithoutTheCapability(t *testing.T) {
	c := newCompactionHarness(false)
	c.event(t, 0, protocol.KindStatus, protocol.StatusFrame{Status: protocol.StatusCompacting, TurnID: "turn_1"})
	c.event(t, 7, protocol.KindCompactionApplied, protocol.CompactionApplied{Summary: "the summary"})
	if err := c.h.replayCompaction(protocol.Message{ID: "cmpsum_7"}); err != nil {
		t.Fatal(err)
	}
	if len(c.sent) != 0 {
		t.Errorf("sent %v, want nothing", c.sent)
	}
}

func TestCompactionFailedFrameOfAnOlderShapeEndsOnlyAStartedCompaction(t *testing.T) {
	c := newCompactionHarness(true)
	c.event(t, 0, protocol.KindStatus, json.RawMessage(`{"status":"compaction_failed","turn_id":"turn_1"}`))
	c.event(t, 0, protocol.KindStatus, json.RawMessage(`{"status":"compacting","turn_id":"cmp_1"}`))
	c.event(t, 0, protocol.KindStatus, json.RawMessage(`{"status":"compaction_failed","turn_id":"cmp_1"}`))
	if got, want := c.lifecycle(), []string{"cmp_1:in_progress", "cmp_1:failed"}; !slices.Equal(got, want) {
		t.Errorf("lifecycle = %v, want %v", got, want)
	}
	if _, ok := c.sent[1]["error"]; ok {
		t.Errorf("failed update %v has an error, want none for a frame without one", c.sent[1])
	}
}

func TestCompactionFailedFrameWithAnErrorSendsTheErrorAndFailsAnUnstartedCompaction(t *testing.T) {
	c := newCompactionHarness(true)
	c.event(t, 0, protocol.KindStatus, protocol.StatusFrame{Status: protocol.StatusCompactionFailed, TurnID: "turn_1", Error: "the reason"})
	if got, want := c.lifecycle(), []string{"turn_1:failed"}; !slices.Equal(got, want) {
		t.Fatalf("lifecycle = %v, want %v", got, want)
	}
	if c.sent[0]["error"] != "the reason" {
		t.Errorf("failed update = %v, want the error of the frame", c.sent[0])
	}
}

func TestStatusFrameWithoutAnErrorEncodesNoErrorField(t *testing.T) {
	b, err := json.Marshal(protocol.StatusFrame{Status: protocol.StatusCompactionFailed, TurnID: "cmp_1"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(b), `{"status":"compaction_failed","turn_id":"cmp_1"}`; got != want {
		t.Errorf("frame = %s, want %s", got, want)
	}
}
