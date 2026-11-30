package store

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/majorcontext/harness"
	"github.com/majorcontext/harness/storetest"
)

func TestImportDiskStore(t *testing.T) {
	storetest.Run(t, func(t *testing.T) harness.Store { return NewImportDiskStore(t.TempDir()) })
}

// syncCounter counts the fsync calls of a DiskStore by path.
type syncCounter struct {
	mu sync.Mutex
	n  map[string]int
}

func countSyncs(d *DiskStore) *syncCounter {
	c := &syncCounter{n: map[string]int{}}
	d.fsync = func(f *os.File) error {
		c.mu.Lock()
		c.n[f.Name()]++
		c.mu.Unlock()
		return f.Sync()
	}
	return c
}

func (c *syncCounter) total() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, v := range c.n {
		n += v
	}
	return n
}

// fill puts blobsPer blobs and then one record into session s, batches times.
func fill(t *testing.T, d *DiskStore, batches, blobsPer int, each func()) {
	t.Helper()
	ctx := context.Background()
	for i := range batches {
		for j := range blobsPer {
			key := "b" + strconv.Itoa(i) + "-" + strconv.Itoa(j)
			if err := d.PutBlob(ctx, "s", key, strings.NewReader(key)); err != nil {
				t.Fatal(err)
			}
			each()
		}
		if err := d.Append(ctx, "s", uint64(i), []byte("r"+strconv.Itoa(i))); err != nil {
			t.Fatal(err)
		}
		each()
	}
}

func TestImportDiskStoreSyncsEachPathOnceAtFlush(t *testing.T) {
	const batches, blobsPer = 40, 3
	root := t.TempDir()
	d := NewImportDiskStore(root)
	c := countSyncs(d)
	fill(t, d, batches, blobsPer, func() {})
	if n := c.total(); n != 0 {
		t.Fatalf("import writes made %d fsync calls before Flush, want 0", n)
	}
	if err := d.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	session := filepath.Join(root, "s")
	want := map[string]int{root: 1, session: 1, filepath.Join(session, "blobs"): 1, filepath.Join(session, "log.jsonl"): 1}
	for i := range batches {
		for j := range blobsPer {
			want[filepath.Join(session, "blobs", "b"+strconv.Itoa(i)+"-"+strconv.Itoa(j))] = 1
		}
	}
	if len(c.n) != len(want) {
		t.Fatalf("Flush synced %d paths, want %d: the blobs, the log, and 3 directories", len(c.n), len(want))
	}
	for p, n := range want {
		if c.n[p] != n {
			t.Errorf("Flush synced %s %d times, want %d", p, c.n[p], n)
		}
	}
	if err := d.Flush(context.Background()); err != nil || c.total() != len(want) {
		t.Fatalf("a second Flush = %v with %d fsync calls in all, want nil and no new call", err, c.total())
	}
}

func TestDiskStoreSyncsEachWrite(t *testing.T) {
	d := NewDiskStore(t.TempDir())
	c := countSyncs(d)
	last := 0
	fill(t, d, 5, 2, func() {
		if n := c.total(); n <= last {
			t.Fatalf("a write made no fsync call (%d calls in all)", n)
		}
		last = c.total()
	})
	if err := d.Flush(context.Background()); err != nil || c.total() != last {
		t.Fatalf("Flush of a store of NewDiskStore = %v with %d new fsync calls, want nil and none", err, c.total()-last)
	}
}
