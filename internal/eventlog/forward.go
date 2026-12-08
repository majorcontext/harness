package eventlog

import (
	"fmt"
	"slices"

	"github.com/majorcontext/harness/protocol"
)

// ForwardPlan is a run of messages of the conversation of Transcript and the source records that render it.
type ForwardPlan struct {
	entries []indexed
	// More is true when a message follows the run.
	More bool
}

// Placed is a rendered message with the seq of the record that holds its text and its Ord among the messages that share that seq and ID.
type Placed struct {
	Message protocol.Message
	TextSeq uint64
	Ord     int
}

type indexed struct {
	lightEntry
	ord int
}

type anchorKey struct {
	seq uint64
	ord int
	id  string
}

// ForwardIndex is the ordered conversation of one immutable state, with the place of each message by anchor.
type ForwardIndex struct {
	all []indexed
	at  map[anchorKey]int
}

func (x lightEntry) textSeq() uint64 {
	switch {
	case x.Summary != 0:
		return x.Summary
	case len(x.Entry.sources) > 0:
		return x.Entry.sources[0]
	}
	return x.Entry.seq
}

func (x lightEntry) messageID() string {
	if x.Summary != 0 {
		return summaryID(x.Summary)
	}
	return x.Entry.id
}

// ForwardIndex indexes the conversation of the state. The state must not change afterwards.
func (l *LightState) ForwardIndex() *ForwardIndex {
	entries := l.transcript()
	x := &ForwardIndex{all: make([]indexed, len(entries)), at: make(map[anchorKey]int, len(entries))}
	seen := map[anchorKey]int{}
	for i, e := range entries {
		k := anchorKey{seq: e.textSeq(), id: e.messageID()}
		k.ord = seen[k]
		seen[k]++
		x.all[i] = indexed{e, k.ord}
		x.at[k] = i
	}
	return x
}

// Page selects up to limit messages that follow the message with text seq afterSeq, occurrence afterOrd of its ID, and ID afterID, oldest first. A zero afterSeq and an empty afterID start at the first message. It returns false when no message has that anchor.
func (x *ForwardIndex) Page(afterSeq uint64, afterOrd int, afterID string, limit int) (ForwardPlan, []uint64, bool) {
	lo := 0
	if afterSeq != 0 || afterID != "" {
		i, ok := x.at[anchorKey{afterSeq, afterOrd, afterID}]
		if !ok {
			return ForwardPlan{}, nil, false
		}
		lo = i + 1
	}
	if limit <= 0 {
		limit = protocol.DefaultMessageLimit
	}
	hi := min(lo+limit, len(x.all))
	p := ForwardPlan{entries: slices.Clone(x.all[lo:hi]), More: hi < len(x.all)}
	var seqs []uint64
	for _, e := range p.entries {
		if e.Summary != 0 {
			seqs = append(seqs, e.Summary)
		} else {
			seqs = append(seqs, e.Entry.sources...)
		}
	}
	slices.Sort(seqs)
	return p, slices.Compact(seqs), true
}

// Render renders the run from exactly the source records that Forward selected.
func (p ForwardPlan) Render(records []Record) ([]Placed, error) {
	events := make(map[uint64]Envelope, len(records))
	for _, r := range records {
		e, err := Decode(r.Data)
		if err != nil {
			return nil, err
		}
		if e.Seq != r.Seq {
			return nil, fmt.Errorf("%w: record %d holds envelope seq %d", ErrSeq, r.Seq, e.Seq)
		}
		events[r.Seq] = e
	}
	out := make([]Placed, 0, len(p.entries))
	for _, x := range p.entries {
		m, err := renderLightEntry(x.lightEntry, events)
		if err != nil {
			return nil, err
		}
		out = append(out, Placed{Message: m, TextSeq: x.textSeq(), Ord: x.ord})
	}
	return out, nil
}

// SourceText returns the text parts that the record r holds as message text: the text of an input, of an item, of the answer of a request, or the summary of a compaction. It reports false for a record that holds no text part. A message that joined a running turn reads as a steer block in a rendered message, so it differs from the text of its input record.
func SourceText(r Record) ([]protocol.MessagePart, bool, error) {
	env, err := Decode(r.Data)
	if err != nil {
		return nil, false, err
	}
	if env.Seq != r.Seq {
		return nil, false, fmt.Errorf("%w: record %d holds envelope seq %d", ErrSeq, r.Seq, env.Seq)
	}
	var parts []protocol.MessagePart
	switch e := env.Event.(type) {
	case protocol.InputAdmitted:
		parts = messageParts(withoutTaskReports(e.Parts))
	case protocol.ItemCompleted:
		parts = messageParts(e.Message.Parts)
	case protocol.RequestResolved:
		if e.Resolution != protocol.ResolutionAnswered || e.Response == "" {
			return nil, false, nil
		}
		parts = messageParts(responseMessage(e.Response).Parts)
	case protocol.CompactionApplied:
		parts = messageParts([]protocol.LogPart{{Type: protocol.LogPartText, Text: e.Summary}})
	default:
		return nil, false, nil
	}
	parts = slices.DeleteFunc(parts, func(p protocol.MessagePart) bool { return p.Type != protocol.MessagePartText })
	return parts, len(parts) > 0, nil
}
