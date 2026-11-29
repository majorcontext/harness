package session

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"

	"github.com/majorcontext/harness/protocol"

	"github.com/majorcontext/harness/internal/eventlog"
	"github.com/majorcontext/harness/internal/turn"
)

// stateChunkBytes bounds one chunk of backend state. A chunk with its record
// then fits a SyncBatch far below its body cap. An entry over the bound is a
// chunk of its own.
const stateChunkBytes = 4 << 20

type stateBlob struct {
	key  string
	data []byte
}

// statePlan is what one save writes: the chunk blobs, then the records that
// name them.
type statePlan struct {
	blobs  []stateBlob
	events []protocol.Payload
}

// chainSum is the running sum of a chain after a save of the run: the
// entries that it holds, their sum, and the hash state that gave the sum.
type chainSum struct {
	entries int
	sum     string
	h       hash.Hash
}

// planSave plans the save of s over the chain that the log holds, or over
// no chain when exists is false. Chunk keys are backend, fenced, and an
// index that starts at next. The save adds the entries of s that follow the
// chain, and starts a new chain when the chain is not a prefix of them.
// prior is the sum after the previous save of the run; when it is the sum of
// the chain and s keeps the entries of that save, the plan hashes only the
// entries that it adds, so a run that saves often does not hash its whole
// transcript at each save.
func planSave(backend string, fenced uint64, next int, chain eventlog.BackendChain, exists bool, s turn.Snapshot, prior chainSum) (statePlan, chainSum, error) {
	var head bytes.Buffer
	if err := json.Compact(&head, s.Head); err != nil || head.Len() == 0 {
		return statePlan{}, chainSum{}, errors.New("session: backend state needs a JSON head")
	}
	count, n := len(s.Entries), chain.Entries
	keep := exists && chain.Legacy == "" && n <= count
	from, h := 0, sha256.New()
	if keep && prior.h != nil && prior.entries == n && prior.sum == chain.Sum && s.Kept >= n {
		c, err := prior.h.(hash.Cloner).Clone()
		if err != nil {
			return statePlan{}, chainSum{}, err
		}
		from, h = n, c
	}
	all, offs, err := encodeEntries(s.Entries[from:])
	if err != nil {
		return statePlan{}, chainSum{}, err
	}
	at := func(i int) int { return offs[i-from] }
	if keep && from == 0 {
		h.Write(all[:at(n)])
		keep = n == 0 || hex.EncodeToString(h.Sum(nil)) == chain.Sum
	}
	restart := !keep
	if restart {
		h.Reset()
		n = 0
	}
	var plan statePlan
	sum := chainSum{entries: n, sum: chain.Sum, h: h}
	if restart {
		sum.sum = ""
	}
	for i := n; i < count; {
		j := i + 1
		for j < count && at(j+1)-at(i) <= stateChunkBytes {
			j++
		}
		h.Write(all[at(i):at(j)])
		key := fmt.Sprintf("%s-%d-%d", backend, fenced, next+len(plan.blobs))
		sum.entries, sum.sum = j, hex.EncodeToString(h.Sum(nil))
		plan.blobs = append(plan.blobs, stateBlob{key, all[at(i):at(j)]})
		plan.events = append(plan.events, protocol.BackendState{Backend: backend, Head: head.Bytes(), Chunk: key, Restart: restart && i == n,
			Entries: j, Sum: sum.sum})
		i = j
	}
	if len(plan.events) > 0 {
		return plan, sum, nil
	}
	if keep && bytes.Equal(chain.Head, head.Bytes()) {
		return statePlan{}, sum, nil
	}
	rec := protocol.BackendState{Backend: backend, Head: head.Bytes(), Restart: restart}
	if keep {
		rec.Entries, rec.Sum = chain.Entries, chain.Sum
	}
	plan.events = []protocol.Payload{rec}
	return plan, sum, nil
}

// encodeEntries joins the entries, each compact and followed by a newline.
// offs holds the start of each entry in the result and then its length.
func encodeEntries(entries []json.RawMessage) ([]byte, []int, error) {
	var buf bytes.Buffer
	offs := make([]int, 1, len(entries)+1)
	for i, e := range entries {
		if err := json.Compact(&buf, e); err != nil {
			return nil, nil, fmt.Errorf("session: backend state entry %d: %w", i, err)
		}
		buf.WriteByte('\n')
		offs = append(offs, buf.Len())
	}
	return buf.Bytes(), offs, nil
}

// splitEntries returns the entries of a blob that holds one entry on each line.
func splitEntries(blob []byte) []json.RawMessage {
	var out []json.RawMessage
	for len(blob) > 0 {
		line, rest, _ := bytes.Cut(blob, []byte{'\n'})
		if len(line) > 0 {
			out = append(out, json.RawMessage(line))
		}
		blob = rest
	}
	return out
}

// snapshotOf joins the blobs of a chain: the head, then each chunk in order.
// A chain of the older form is one blob that starts with the head line.
func snapshotOf(c eventlog.BackendChain, read func(key string) ([]byte, error)) (turn.Snapshot, error) {
	if c.Legacy != "" {
		blob, err := read(c.Legacy)
		if err != nil {
			return turn.Snapshot{}, err
		}
		head, rest, _ := bytes.Cut(blob, []byte{'\n'})
		return turn.Snapshot{Head: json.RawMessage(head), Entries: splitEntries(rest)}, nil
	}
	snap := turn.Snapshot{Head: c.Head}
	for _, key := range c.Chunks {
		blob, err := read(key)
		if err != nil {
			return turn.Snapshot{}, err
		}
		snap.Entries = append(snap.Entries, splitEntries(blob)...)
	}
	if len(snap.Entries) != c.Entries {
		return turn.Snapshot{}, fmt.Errorf("session: backend state chunks hold %d entries, the log says %d", len(snap.Entries), c.Entries)
	}
	return snap, nil
}
