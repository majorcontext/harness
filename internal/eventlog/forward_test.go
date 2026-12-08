package eventlog

import (
	"reflect"
	"testing"

	"github.com/majorcontext/harness/protocol"
)

func said(turn, item, text string) protocol.Payload {
	return protocol.ItemCompleted{ItemID: item, TurnID: turn, Message: protocol.LogMessage{Role: protocol.RoleAssistant, Parts: []protocol.LogPart{{Type: protocol.LogPartText, Text: text}}}}
}

func lightOf(t *testing.T, events []protocol.Payload) (*LightState, []Record) {
	t.Helper()
	l := NewLightState()
	var recs []Record
	for i, e := range events {
		r := record(t, uint64(i+1), e)
		if err := l.Apply(r); err != nil {
			t.Fatalf("apply %s: %v", e.Kind(), err)
		}
		recs = append(recs, r)
	}
	return l, recs
}

func pick(recs []Record, seqs []uint64) []Record {
	var out []Record
	for _, s := range seqs {
		out = append(out, recs[s-1])
	}
	return out
}

func forwardAll(t *testing.T, l *LightState, recs []Record, limit int) []Placed {
	t.Helper()
	index := l.ForwardIndex()
	var out []Placed
	var seq uint64
	var ord int
	var id string
	for {
		plan, seqs, ok := index.Page(seq, ord, id, limit)
		if !ok {
			t.Fatalf("anchor %d.%d.%q is lost", seq, ord, id)
		}
		page, err := plan.Render(pick(recs, seqs))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, page...)
		if !plan.More {
			return out
		}
		last := page[len(page)-1]
		seq, ord, id = last.TextSeq, last.Ord, last.Message.ID
	}
}

func TestForwardAnchorNamesOneOccurrenceOfARepeatedID(t *testing.T) {
	twice := with(base, says("a", protocol.DeliveryQueue, "one"), start("t1", "a"), said("t1", "same", "first"), said("t1", "same", "second"), end("t1", protocol.StopCompleted, ""))
	l, recs := lightOf(t, twice)
	all := forwardAll(t, l, recs, 1)
	if len(all) != 3 || all[1].Message.ID != all[2].Message.ID || all[1].TextSeq == all[2].TextSeq {
		t.Fatalf("duplicate item IDs: %+v", all)
	}
	if !reflect.DeepEqual(forwardAll(t, l, recs, 1000), all) {
		t.Fatal("page size changes the messages")
	}
	index := l.ForwardIndex()
	plan, seqs, ok := index.Page(all[1].TextSeq, all[1].Ord, all[1].Message.ID, 10)
	if !ok {
		t.Fatal("anchor of the first occurrence is lost")
	}
	page, err := plan.Render(pick(recs, seqs))
	if err != nil || len(page) != 1 || page[0].TextSeq != all[2].TextSeq || plan.More {
		t.Fatalf("after first occurrence: %+v %v", page, err)
	}
	plan, _, ok = index.Page(all[2].TextSeq, all[2].Ord, all[2].Message.ID, 10)
	if !ok || len(plan.entries) != 0 || plan.More {
		t.Fatalf("after last occurrence: %+v %v", plan, ok)
	}
}

func TestForwardAnchorSeparatesMessagesOfOneRecordWithOneID(t *testing.T) {
	l, recs := lightOf(t, with(base, says("a", protocol.DeliveryQueue, "one"), start("t1", "a", "a"), end("t1", protocol.StopCompleted, "")))
	all := forwardAll(t, l, recs, 1)
	if len(all) != 2 || all[0].TextSeq != all[1].TextSeq || all[0].Message.ID != all[1].Message.ID || all[0].Ord == all[1].Ord {
		t.Fatalf("one record, one ID: %+v", all)
	}
}

func TestForwardAnchorThatNamesNoMessageIsNotFound(t *testing.T) {
	l, recs := lightOf(t, with(base, says("a", protocol.DeliveryQueue, "one"), start("t1", "a"), said("t1", "same", "first"), end("t1", protocol.StopCompleted, "")))
	all := forwardAll(t, l, recs, 10)
	for _, a := range []struct {
		seq uint64
		ord int
		id  string
	}{{all[1].TextSeq, 0, "msg_other"}, {99, 0, all[1].Message.ID}, {all[1].TextSeq, 1, all[1].Message.ID}, {0, 0, "msg_a"}} {
		if _, _, ok := l.ForwardIndex().Page(a.seq, a.ord, a.id, 10); ok {
			t.Fatalf("anchor %+v resolved", a)
		}
	}
}

func TestSourceTextIsTheTextOfItsMessage(t *testing.T) {
	l, recs := lightOf(t, with(base, says("a", protocol.DeliveryQueue, "one"), start("t1", "a"), said("t1", "i1", "first"), end("t1", protocol.StopCompleted, "")))
	for _, p := range forwardAll(t, l, recs, 10) {
		parts, ok, err := SourceText(recs[p.TextSeq-1])
		var want []protocol.MessagePart
		for _, mp := range p.Message.Parts {
			if mp.Type == protocol.MessagePartText {
				want = append(want, mp)
			}
		}
		if err != nil || !ok || !reflect.DeepEqual(parts, want) {
			t.Fatalf("seq %d: %+v %v %v, want %+v", p.TextSeq, parts, ok, err, want)
		}
	}
}

func TestSourceTextOfARecordWithNoTextPartIsNotFound(t *testing.T) {
	thought := protocol.ItemCompleted{ItemID: "i1", TurnID: "t1", Message: protocol.LogMessage{Role: protocol.RoleAssistant, Parts: []protocol.LogPart{{Type: protocol.LogPartReasoning, Text: "hmm"}}}}
	_, recs := lightOf(t, with(base, says("a", protocol.DeliveryQueue, "one"), start("t1", "a"), thought, end("t1", protocol.StopCompleted, "")))
	for _, r := range []Record{recs[0], recs[3]} {
		if _, ok, err := SourceText(r); ok || err != nil {
			t.Fatalf("record %d: %v %v", r.Seq, ok, err)
		}
	}
}

func TestSourceTextOfARecordThatDoesNotDecodeIsAnError(t *testing.T) {
	if _, _, err := SourceText(Record{Seq: 1, Data: []byte("{")}); err == nil {
		t.Fatal("garbage decoded")
	}
}

func TestForwardMarksCompactionSummariesAndSteerMessages(t *testing.T) {
	events := with(base, says("a", protocol.DeliveryQueue, "one"), start("t1", "a"), says("s", protocol.DeliverySteer, "two"), said("t1", "i1", "x"), promote("s", "t1"), said("t1", "i2", "y"), end("t1", protocol.StopCompleted, ""),
		protocol.CompactionApplied{FromSeq: 1, ToSeq: 7, Summary: "sum"})
	l, recs := lightOf(t, events)
	var summaries, steers int
	for _, p := range forwardAll(t, l, recs, 2) {
		if p.Message.IsCompactionSummary() {
			summaries++
			if p.TextSeq != 9 {
				t.Fatalf("summary text seq %d", p.TextSeq)
			}
		}
		if len(p.Message.OperatorBatch) > 0 {
			steers++
			if p.TextSeq != 4 {
				t.Fatalf("steer text seq %d", p.TextSeq)
			}
		}
	}
	if summaries != 1 || steers != 1 {
		t.Fatalf("summaries %d steers %d", summaries, steers)
	}
}
