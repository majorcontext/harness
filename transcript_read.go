package harness

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/majorcontext/harness/internal/eventlog"
	"github.com/majorcontext/harness/internal/session"
	"github.com/majorcontext/harness/internal/storecheck"
	"github.com/majorcontext/harness/protocol"
)

// ErrAnchorNotFound reports an Anchor that names no message of the view.
var ErrAnchorNotFound = errors.New("harness: anchor not found")

// Anchor names one message of the conversation of a View: the seq of the record that holds its text, its ID, and its place among the messages that share both. It is opaque; the zero Anchor is the start. Two messages with one ID have two Anchors.
type Anchor string

// PlacedMessage is a message of the conversation with its Anchor and TextSeq, the seq of the record that holds its text: the input.admitted record of a user input, the item.completed record of an item, the request.resolved record of an answer, or the compaction.applied record of a summary. A message of inputs that joined a running turn names the first of them.
type PlacedMessage struct {
	Message protocol.Message
	Anchor  Anchor
	TextSeq uint64
}

// SeqText is the text of one requested seq. Found is false when the log holds no record at Seq, or the record holds no message text. Parts are the text parts of the message that the record holds, as in a PlacedMessage.
type SeqText struct {
	Seq   uint64
	Found bool
	Parts []protocol.MessagePart
}

func newAnchor(seq uint64, ord int, id string) Anchor {
	return Anchor(strconv.FormatUint(seq, 10) + "." + strconv.Itoa(ord) + "." + id)
}

func (a Anchor) parts() (seq uint64, ord int, id string, ok bool) {
	n, rest, ok := strings.Cut(string(a), ".")
	if !ok {
		return 0, 0, "", false
	}
	o, id, ok := strings.Cut(rest, ".")
	if !ok {
		return 0, 0, "", false
	}
	seq, err := strconv.ParseUint(n, 10, 64)
	ord, err2 := strconv.Atoi(o)
	return seq, ord, id, err == nil && err2 == nil && seq > 0 && ord >= 0
}

// OpenViewAt reads a session through the record at head, as OpenView does through the newest. It uses a checkpoint at or below head when the Store keeps one and replays the rest; the result equals a replay from the first record. It saves no checkpoint. A head of 0 or beyond the log fails with ErrInvalidRequest, except that a session with no log fails with ErrSessionNotFound.
func OpenViewAt(ctx context.Context, st Store, id string, head uint64) (*View, error) {
	if err := storecheck.Name(id); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	stored, err := st.Head(ctx, id)
	if err != nil {
		return nil, err
	}
	if stored == 0 {
		return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, id)
	}
	if head == 0 || head > stored {
		return nil, fmt.Errorf("%w: head %d is outside the log of %d records", ErrInvalidRequest, head, stored)
	}
	checkpoints, _ := st.(checkpointStore)
	return openLightView(ctx, st, checkpoints, id, head, false, nil, defaultThreshold())
}

type forwardCache struct {
	mu sync.Mutex
	forwardState
}

type forwardState struct {
	index *eventlog.ForwardIndex
	// canonical is true when index comes from a replay of the whole log, never from a checkpoint.
	canonical bool
	// ranged is true once a read proved the ReadSeqs of the Store invalid; the view then reads page sources by range for good.
	ranged bool
}

func (v *View) replayLight(ctx context.Context) (*eventlog.LightState, error) {
	s := eventlog.NewLightState()
	if err := session.ReplayLight(ctx, storeLog{v.st, v.id}, s, v.state.HeadSeq); err != nil {
		return nil, err
	}
	return s, nil
}

func (v *View) loadForward(ctx context.Context) (forwardState, error) {
	if c := v.forwardSnapshot(); c.index != nil {
		return c, nil
	}
	s, canonical := v.light, !v.restored
	if s == nil {
		var err error
		if s, err = v.replayLight(ctx); err != nil {
			return forwardState{}, err
		}
		canonical = true
	}
	index := s.ForwardIndex()
	v.forwards.mu.Lock()
	if v.forwards.index == nil {
		v.forwards.forwardState = forwardState{index: index, canonical: canonical}
	}
	v.forwards.mu.Unlock()
	return v.forwardSnapshot(), nil
}

func (v *View) forwardSnapshot() forwardState {
	v.forwards.mu.Lock()
	defer v.forwards.mu.Unlock()
	return v.forwards.forwardState
}

func (v *View) publishRebuilt(index *eventlog.ForwardIndex) forwardState {
	v.forwards.mu.Lock()
	defer v.forwards.mu.Unlock()
	v.forwards.index, v.forwards.canonical = index, true
	return v.forwards.forwardState
}

func (v *View) useRanges() {
	v.forwards.mu.Lock()
	defer v.forwards.mu.Unlock()
	v.forwards.ranged = true
}

type rangeStore struct{ Store }

// MessagesAfter returns up to limit messages of the conversation that follow after, oldest first, in the order of Messages, and whether more follow. A limit of 0 is protocol.DefaultMessageLimit. An after that names no message of the view fails with ErrAnchorNotFound. It filters nothing: a caller skips compaction summaries (Message.IsCompactionSummary) and steer messages (Message.OperatorBatch).
func (v *View) MessagesAfter(ctx context.Context, after Anchor, limit int) ([]PlacedMessage, bool, error) {
	if err := checkMessageLimit(limit); err != nil {
		return nil, false, err
	}
	var seq uint64
	var ord int
	var id string
	if after != "" {
		var ok bool
		if seq, ord, id, ok = after.parts(); !ok {
			return nil, false, fmt.Errorf("%w: %q", ErrAnchorNotFound, string(after))
		}
	}
	c, err := v.loadForward(ctx)
	if err != nil {
		return nil, false, err
	}
	out, more, err := v.readPage(ctx, c, seq, ord, id, limit)
	if err == nil || c.canonical || ctx.Err() != nil || (!invalidSource(err) && !errors.Is(err, ErrAnchorNotFound)) {
		return out, more, err
	}
	s, err := v.replayLight(ctx)
	if err != nil {
		return nil, false, err
	}
	return v.readPage(ctx, v.publishRebuilt(s.ForwardIndex()), seq, ord, id, limit)
}

func (v *View) readPage(ctx context.Context, c forwardState, seq uint64, ord int, id string, limit int) ([]PlacedMessage, bool, error) {
	if c.ranged {
		return v.forward(ctx, rangeStore{v.st}, c.index, seq, ord, id, limit)
	}
	out, more, err := v.forward(ctx, v.st, c.index, seq, ord, id, limit)
	if err == nil || ctx.Err() != nil || !invalidSource(err) {
		return out, more, err
	}
	if out, more, err = v.forward(ctx, rangeStore{v.st}, c.index, seq, ord, id, limit); err == nil {
		v.useRanges()
	}
	return out, more, err
}

func invalidSource(err error) bool {
	return errors.Is(err, errRender) || errors.Is(err, ErrUnreplayable)
}

var errRender = errors.New("harness: page source does not render")

func (v *View) forward(ctx context.Context, st Store, index *eventlog.ForwardIndex, seq uint64, ord int, id string, limit int) ([]PlacedMessage, bool, error) {
	plan, seqs, ok := index.Page(seq, ord, id, limit)
	if !ok {
		return nil, false, fmt.Errorf("%w: %d.%d.%s", ErrAnchorNotFound, seq, ord, id)
	}
	records, err := readPageSources(ctx, st, v.id, seqs)
	if err != nil {
		return nil, false, err
	}
	placed, err := plan.Render(records)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %w", errRender, err)
	}
	out := make([]PlacedMessage, len(placed))
	for i, p := range placed {
		out[i] = PlacedMessage{Message: p.Message, Anchor: newAnchor(p.TextSeq, p.Ord, p.Message.ID), TextSeq: p.TextSeq}
	}
	return out, plan.More, nil
}

// MessagesAtSeq returns, for each of seqs in request order, the message text of the record at that seq. It reads only those records and replays nothing. A record that does not decode fails the call with ErrUnreplayable; a seq with no record, or a record with no text part, is not Found.
func MessagesAtSeq(ctx context.Context, st Store, id string, seqs []uint64) ([]SeqText, error) {
	if err := storecheck.Name(id); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	want := slices.DeleteFunc(slices.Clone(seqs), func(q uint64) bool { return q == 0 })
	slices.Sort(want)
	want = slices.Compact(want)
	var records []Record
	if len(want) > 0 {
		var err error
		if records, err = readSourceRecords(ctx, st, id, want, 1); err != nil {
			return nil, err
		}
	}
	texts := make(map[uint64][]protocol.MessagePart, len(records))
	for _, r := range records {
		parts, ok, err := eventlog.SourceText(eventlog.Record{Seq: r.Seq, Data: r.Data})
		if err != nil {
			return nil, fmt.Errorf("%w: record %d: %w", ErrUnreplayable, r.Seq, err)
		}
		if ok {
			texts[r.Seq] = parts
		}
	}
	out := make([]SeqText, len(seqs))
	for i, q := range seqs {
		parts, ok := texts[q]
		out[i] = SeqText{Seq: q, Found: ok, Parts: slices.Clone(parts)}
	}
	return out, nil
}
