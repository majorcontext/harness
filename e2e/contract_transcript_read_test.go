package e2e

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/majorcontext/harness"
	"github.com/majorcontext/harness/harnesstest"
	"github.com/majorcontext/harness/protocol"
	"github.com/majorcontext/harness/store"
)

type seqOnlyStore struct{ *checkpointStore }

func (seqOnlyStore) Read(context.Context, string, uint64, int) ([]harness.Record, error) {
	return nil, errors.New("full read")
}

type garbageSeqStore struct{ *checkpointStore }

type shortSeqStore struct{ *checkpointStore }

func (s shortSeqStore) ReadSeqs(ctx context.Context, session string, seqs []uint64) ([]harness.Record, error) {
	records, err := s.checkpointStore.ReadSeqs(ctx, session, seqs)
	return records[:max(0, len(records)-1)], err
}

func (s garbageSeqStore) ReadSeqs(ctx context.Context, session string, seqs []uint64) ([]harness.Record, error) {
	records, err := s.checkpointStore.ReadSeqs(ctx, session, seqs)
	for i := range records {
		records[i].Data = []byte("{")
	}
	return records, err
}

type countingReadStore struct {
	harness.Store
	records int
}

func (s *countingReadStore) Read(ctx context.Context, id string, after uint64, limit int) ([]harness.Record, error) {
	records, err := s.Store.Read(ctx, id, after, limit)
	s.records += len(records)
	return records, err
}

type racingStore struct {
	*checkpointStore
	replays atomic.Int32
	arm     atomic.Bool
	held    chan struct{}
	release chan struct{}
}

func (s *racingStore) ReadSeqs(ctx context.Context, session string, seqs []uint64) ([]harness.Record, error) {
	records, err := s.checkpointStore.ReadSeqs(ctx, session, seqs)
	for i := range records {
		records[i].Data = []byte("{")
	}
	return records, err
}

func (s *racingStore) Read(ctx context.Context, session string, after uint64, limit int) ([]harness.Record, error) {
	if after == 0 {
		s.replays.Add(1)
	} else if s.arm.CompareAndSwap(true, false) {
		close(s.held)
		<-s.release
	}
	return s.checkpointStore.Read(ctx, session, after, limit)
}

type transcriptRead struct{ as string }

func walkMessages(t *testing.T, v *harness.View, limit int) []harness.PlacedMessage {
	t.Helper()
	var out []harness.PlacedMessage
	var after harness.Anchor
	for {
		page, more, err := v.MessagesAfter(t.Context(), after, limit)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, page...)
		if !more {
			return out
		}
		after = page[len(page)-1].Anchor
	}
}

func textParts(m protocol.Message) []protocol.MessagePart {
	var out []protocol.MessagePart
	for _, p := range m.Parts {
		if p.Type == protocol.MessagePartText {
			out = append(out, p)
		}
	}
	return out
}

func (a transcriptRead) run(t *testing.T, r *run) {
	t.Helper()
	ctx := t.Context()
	base := plainStore{store.NewDiskStore(r.drv.storeDir())}
	id := r.id(t, a.as)
	head, err := base.Head(ctx, id)
	if err != nil || head < 4 {
		t.Fatalf("head %d: %v", head, err)
	}
	target := head - 1
	full, err := harness.OpenViewAt(ctx, base, id, target)
	if err != nil || full.Snapshot().HeadSeq != target {
		t.Fatalf("view at %d: %+v %v", target, full, err)
	}
	for _, bad := range []uint64{0, head + 1} {
		if _, err := harness.OpenViewAt(ctx, base, id, bad); !errors.Is(err, harness.ErrInvalidRequest) {
			t.Fatalf("head %d = %v", bad, err)
		}
	}
	if _, err := harness.OpenViewAt(ctx, base, "nosuch", 1); !errors.Is(err, harness.ErrSessionNotFound) {
		t.Fatalf("missing session = %v", err)
	}
	if _, err := harness.OpenViewAt(ctx, base, "nosuch", 0); !errors.Is(err, harness.ErrSessionNotFound) {
		t.Fatalf("missing session, head 0 = %v", err)
	}
	want := walkMessages(t, full, 1)
	if len(want) < 2 || !reflect.DeepEqual(walkMessages(t, full, 1000), want) {
		t.Fatalf("messages: %+v", want)
	}
	oracle, err := harness.OpenView(ctx, prefixStore{Store: base, head: target}, id)
	if err != nil {
		t.Fatal(err)
	}
	page, err := oracle.Messages(ctx, 0, protocol.MaxMessageLimit)
	if err != nil {
		t.Fatal(err)
	}
	var flat []protocol.Message
	for _, m := range want {
		flat = append(flat, m.Message)
	}
	if !reflect.DeepEqual(flat, page.Messages) {
		t.Fatalf("MessagesAfter differs from Messages of a replay:\n%+v\n%+v", flat, page.Messages)
	}
	seeded := &checkpointStore{Store: prefixStore{Store: base, head: head / 2}}
	if _, err := harness.OpenView(ctx, seeded, id); err != nil {
		t.Fatal(err)
	}
	seq, data, err := seeded.LoadCheckpoint(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	tracking := &replayTrackingStore{Store: base}
	restored, err := harness.OpenViewAt(ctx, &checkpointStore{Store: tracking, seq: seq, data: data}, id, target)
	if err != nil {
		t.Fatal(err)
	}
	if testCleanVCS() && (seq != head/2 || tracking.fromStart) {
		t.Fatalf("checkpoint %d not used: replay from start=%v", seq, tracking.fromStart)
	}
	if got := walkMessages(t, restored, 1); !reflect.DeepEqual(got, want) || !reflect.DeepEqual(restored.Snapshot(), oracle.Snapshot()) || !reflect.DeepEqual(full.Snapshot(), oracle.Snapshot()) {
		t.Fatalf("checkpoint view differs from replay:\n%+v\n%+v", got, want)
	}
	a.checkBrokenSeqReads(t, base, id, target, want)
	if testCleanVCS() {
		a.checkRebuildRace(t, base, id, target, want, seq, data)
	}
	for _, bad := range []harness.Anchor{"999.msg_none", want[1].Anchor + "x", "garbage", ".msg_a"} {
		if _, _, err := full.MessagesAfter(ctx, bad, 1); !errors.Is(err, harness.ErrAnchorNotFound) || protocol.CodeOf(err) != protocol.CodeAnchorNotFound {
			t.Fatalf("anchor %q = %v", bad, err)
		}
	}
	a.checkSeqText(t, base, id, want, head)
}

func (a transcriptRead) checkBrokenSeqReads(t *testing.T, base harness.Store, id string, target uint64, want []harness.PlacedMessage) {
	t.Helper()
	ctx := t.Context()
	for name, wrap := range map[string]func(*checkpointStore) harness.Store{
		"garbage": func(s *checkpointStore) harness.Store { return garbageSeqStore{s} },
		"short":   func(s *checkpointStore) harness.Store { return shortSeqStore{s} },
	} {
		tracking := &replayTrackingStore{Store: base}
		cp := &checkpointStore{Store: tracking}
		v, err := harness.OpenViewAt(ctx, wrap(cp), id, target)
		if err != nil {
			t.Fatal(err)
		}
		tracking.fromStart = false
		if got := walkMessages(t, v, 1); !reflect.DeepEqual(got, want) || tracking.fromStart || cp.seqReads != 1 {
			t.Fatalf("%s source reads: replay=%v, seq reads=%d, %+v", name, tracking.fromStart, cp.seqReads, got)
		}
	}
}

func (a transcriptRead) checkRebuildRace(t *testing.T, base harness.Store, id string, target uint64, want []harness.PlacedMessage, seq uint64, data []byte) {
	t.Helper()
	ctx := t.Context()
	st := &racingStore{checkpointStore: &checkpointStore{Store: base, seq: seq, data: data}, held: make(chan struct{}), release: make(chan struct{})}
	v, err := harness.OpenViewAt(ctx, st, id, target)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		page []harness.PlacedMessage
		err  error
	}
	done := make(chan result)
	st.arm.Store(true)
	go func() {
		page, _, err := v.MessagesAfter(ctx, "", 1)
		done <- result{page, err}
	}()
	<-st.held
	unknown := harness.Anchor("999.0.msg_none")
	if _, _, err := v.MessagesAfter(ctx, unknown, 1); !errors.Is(err, harness.ErrAnchorNotFound) || st.replays.Load() != 1 {
		t.Fatalf("unknown anchor of a restored view: %v, replays=%d", err, st.replays.Load())
	}
	close(st.release)
	if r := <-done; r.err != nil || !reflect.DeepEqual(r.page, want[:1]) {
		t.Fatalf("delayed retry: %+v %v", r.page, r.err)
	}
	seqReads := st.seqReads
	if _, _, err := v.MessagesAfter(ctx, unknown, 1); !errors.Is(err, harness.ErrAnchorNotFound) || st.replays.Load() != 1 {
		t.Fatalf("unknown anchor of a rebuilt view: %v, replays=%d", err, st.replays.Load())
	}
	if got := walkMessages(t, v, 1); !reflect.DeepEqual(got, want) || st.seqReads != seqReads {
		t.Fatalf("rebuilt view: %+v, seq reads %d to %d", got, seqReads, st.seqReads)
	}
}

func (a transcriptRead) checkSeqText(t *testing.T, base harness.Store, id string, want []harness.PlacedMessage, head uint64) {
	t.Helper()
	ctx := t.Context()
	seqs := []uint64{head + 5, 0}
	for _, m := range want {
		seqs = append(seqs, m.TextSeq)
	}
	seqs = append(seqs, want[0].TextSeq)
	got, err := harness.MessagesAtSeq(ctx, seqOnlyStore{&checkpointStore{Store: base}}, id, seqs)
	if err != nil || len(got) != len(seqs) {
		t.Fatalf("seq text: %+v %v", got, err)
	}
	for i, g := range got {
		if g.Seq != seqs[i] {
			t.Fatalf("row %d is seq %d, want %d", i, g.Seq, seqs[i])
		}
		if i < 2 {
			if g.Found {
				t.Fatalf("seq %d found", g.Seq)
			}
			continue
		}
		m := want[min(i-2, len(want)-1)]
		if i == len(got)-1 {
			m = want[0]
		}
		if batch := m.Message.OperatorBatch; len(batch) > 0 {
			if !g.Found || len(g.Parts) != 1 || g.Parts[0].Text != batch[0].Text {
				t.Fatalf("steer seq %d: %+v, want the text of its first input %q", g.Seq, g, batch[0].Text)
			}
			continue
		}
		if len(textParts(m.Message)) == 0 {
			if g.Found {
				t.Fatalf("seq %d has no text part and is found: %+v", g.Seq, g)
			}
			continue
		}
		if !g.Found || !reflect.DeepEqual(g.Parts, textParts(m.Message)) {
			t.Fatalf("seq %d: %+v, want %+v", g.Seq, g, textParts(m.Message))
		}
	}
	counting := &countingReadStore{Store: base}
	last := want[len(want)-1].TextSeq
	if _, err := harness.MessagesAtSeq(ctx, counting, id, []uint64{want[0].TextSeq, last}); err != nil || counting.records != 2 {
		t.Fatalf("point reads of two seqs read %d records: %v", counting.records, err)
	}
	if _, err := harness.MessagesAtSeq(ctx, garbageSeqStore{&checkpointStore{Store: base}}, id, seqs); !errors.Is(err, harness.ErrUnreplayable) {
		t.Fatalf("undecodable record = %v", err)
	}
}

func TestContractTranscriptRead(t *testing.T) {
	turn := func(text string) harnesstest.Step {
		return harnesstest.Step{Name: text, Match: harnesstest.LastUserText(text), Reply: harnesstest.Reply{Text: "reply " + text}}
	}
	runScenarios(t, []scenario{{
		name:  "transcript_read_view_at_head_anchors_and_seq_text",
		model: []harnesstest.Step{turn("one"), turn("two")},
		actions: []action{create{as: "a"}, submit{as: "a", text: "one"}, waitIdle{as: "a"},
			submit{as: "a", text: "two"}, waitIdle{as: "a"}, restart{}, transcriptRead{as: "a"}},
	}, {
		name: "transcript_read_promoted_inputs_match_replay",
		model: []harnesstest.Step{
			{Name: "call", Match: harnesstest.LastUserText("run"), Reply: harnesstest.Reply{Block: true, ToolCalls: []harnesstest.ToolCall{{ID: "toolu_queued", Name: "bash", Input: map[string]any{"command": "echo tool"}}}}},
			{Name: "after", Reply: harnesstest.Reply{Text: "done"}, Repeat: true},
		},
		actions: []action{create{as: "a"}, submit{as: "a", text: "run"}, awaitRequests{n: 1},
			enqueue{as: "a", text: "queued one"}, enqueue{as: "a", text: "queued two"}, release{step: "call"},
			waitIdle{as: "a"}, restart{}, transcriptRead{as: "a"}},
	}})
}
