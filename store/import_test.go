package store

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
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

type syncCounter struct {
	mu sync.Mutex
	n  map[string]int
}

func countSyncs(d *DiskStore) *syncCounter {
	c := &syncCounter{n: map[string]int{}}
	d.fsync = func(f *os.File, path string) error {
		c.mu.Lock()
		c.n[path]++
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

func TestImportDiskStoreSyncsEachPathOnce(t *testing.T) {
	const batches, blobsPer = 40, 3
	root := t.TempDir()
	d := NewImportDiskStore(root)
	c := countSyncs(d)
	fill(t, d, batches, blobsPer, func() {})
	d.syncing.Wait()
	session := filepath.Join(root, "s")
	c.mu.Lock()
	for p := range c.n {
		if filepath.Dir(p) != filepath.Join(session, "blobs") {
			t.Errorf("an import write synced %s before Flush; only a blob file may sync early", p)
		}
	}
	c.mu.Unlock()
	if err := d.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := map[string]int{root: 1, session: 1, filepath.Join(session, "blobs"): 1, filepath.Join(session, "log.jsonl"): 1}
	for i := range batches {
		for j := range blobsPer {
			want[filepath.Join(session, "blobs", "b"+strconv.Itoa(i)+"-"+strconv.Itoa(j))] = 1
		}
	}
	if len(c.n) != len(want) {
		t.Fatalf("the import synced %d paths, want %d: the blobs, the log, and 3 directories", len(c.n), len(want))
	}
	for p, n := range want {
		if c.n[p] != n {
			t.Errorf("the import synced %s %d times, want %d", p, c.n[p], n)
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

func writeInterleaved(t *testing.T, d *DiskStore) {
	t.Helper()
	ctx := context.Background()
	heads := map[string]uint64{}
	put := func(session, key, body string) {
		if err := d.PutBlob(ctx, session, key, strings.NewReader(body)); err != nil {
			t.Fatal(err)
		}
	}
	add := func(session string, n int) {
		var recs [][]byte
		for i := range n {
			recs = append(recs, []byte(session+strconv.Itoa(int(heads[session])+i)))
		}
		if err := d.Append(ctx, session, heads[session], recs...); err != nil {
			t.Fatal(err)
		}
		heads[session] += uint64(n)
	}
	put("a", "k", "first")
	put("a", "j", strings.Repeat("x", 70000))
	add("a", 3)
	add("b", 1)
	put("a", "k", "second")
	add("a", 2)
	put("c", "k", "")
	add("c", 4)
	add("a", 1)
	put("c", "m", "m")
	add("c", 1)
}

func treeOf(t *testing.T, root string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	err := filepath.WalkDir(root, func(p string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		info, err := e.Info()
		if err != nil {
			return err
		}
		if e.IsDir() {
			tree[rel] = info.Mode().String()
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		tree[rel] = info.Mode().String() + " " + strconv.Itoa(len(b)) + " " + fmt.Sprintf("%x", sha256.Sum256(b))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

func TestImportDiskStoreWritesTheTreeOfDiskStore(t *testing.T) {
	plainRoot := t.TempDir()
	writeInterleaved(t, NewDiskStore(plainRoot))
	want := treeOf(t, plainRoot)
	for _, c := range [][3]int{{-1, flushWorkers, 0}, {-1, 0, 0}, {0, 0, 0}, {1, 0, 0}, {3, 0, 0}, {1000, 0, 0}, {3, 2, 0}, {-1, flushWorkers, 1}, {3, 0, 1}} {
		limit, pool := c[0], c[1]
		root := t.TempDir()
		d := NewImportDiskStore(root)
		d.closeBeforeRename = c[2] == 1
		d.sem = make(chan struct{}, pool)
		if limit >= 0 {
			d.maxHeld = limit
		}
		writeInterleaved(t, d)
		if err := d.Flush(context.Background()); err != nil {
			t.Fatal(err)
		}
		got := treeOf(t, root)
		if !maps.Equal(got, want) {
			t.Errorf("held limit %d, pool %d: tree differs from a DiskStore:\ngot  %v\nwant %v", limit, pool, got, want)
		}
	}
}
