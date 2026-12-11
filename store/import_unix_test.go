//go:build linux

package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
)

func openFDs(t *testing.T, root string) int {
	t.Helper()
	e, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skip("no /proc/self/fd")
	}
	n := 0
	for _, f := range e {
		if p, err := os.Readlink("/proc/self/fd/" + f.Name()); err == nil && strings.HasPrefix(p, root) {
			n++
		}
	}
	return n
}

func TestImportDiskStoreFlushClosesItsFilesWhenItFails(t *testing.T) {
	failing := errors.New("fsync failed")
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, tc := range map[string]struct {
		ctx   context.Context
		fsync func(*os.File, string) error
		want  error
	}{
		"fsync error":    {context.Background(), func(*os.File, string) error { return failing }, failing},
		"cancelled":      {cancelled, nil, context.Canceled},
		"fsync succeeds": {context.Background(), nil, nil},
	} {
		for _, pool := range []int{0, 4} {
			t.Run(name+"/pool "+strconv.Itoa(pool), func(t *testing.T) {
				root := t.TempDir()
				d := NewImportDiskStore(root)
				d.sem = make(chan struct{}, pool)
				if tc.fsync != nil {
					d.fsync = tc.fsync
				}
				before := openFDs(t, root)
				fill(t, d, 20, 3, func() {})
				if open := openFDs(t, root); pool == 0 && open <= before {
					t.Fatalf("an import store holds no file before Flush (%d open, %d before)", open, before)
				}
				if err := d.Flush(tc.ctx); !errors.Is(err, tc.want) {
					t.Fatalf("Flush = %v, want %v", err, tc.want)
				}
				if open := openFDs(t, root); open != before {
					t.Errorf("Flush left %d files open, want %d", open, before)
				}
			})
		}
	}
}

func TestImportDiskStoreEndsOnlyAfterTheBackgroundSyncsEnd(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, end := range map[string]func(*DiskStore){
		"Discard":         func(d *DiskStore) { d.Discard() },
		"cancelled Flush": func(d *DiskStore) { _ = d.Flush(cancelled) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root := t.TempDir()
				d := NewImportDiskStore(root)
				release := make(chan struct{})
				started := make(chan struct{}, 1)
				d.fsync = func(*os.File, string) error {
					started <- struct{}{}
					<-release
					return nil
				}
				before := openFDs(t, root)
				if err := d.PutBlob(context.Background(), "s", "k", strings.NewReader("x")); err != nil {
					t.Fatal(err)
				}
				<-started
				ended := make(chan struct{})
				go func() {
					end(d)
					close(ended)
				}()
				synctest.Wait()
				select {
				case <-ended:
					t.Fatal("the import ended while a background fsync ran")
				default:
				}
				close(release)
				synctest.Wait()
				<-ended
				if open := openFDs(t, root); open != before {
					t.Errorf("the import left %d files open, want %d", open, before)
				}
			})
		})
	}
}

func TestImportDiskStoreFlushReturnsTheErrorOfABackgroundFsync(t *testing.T) {
	failing := errors.New("blob fsync failed")
	root := t.TempDir()
	d := NewImportDiskStore(root)
	d.sem = make(chan struct{}, 4)
	d.fsync = func(f *os.File, path string) error {
		if filepath.Base(filepath.Dir(path)) == "blobs" {
			return failing
		}
		return f.Sync()
	}
	fill(t, d, 10, 3, func() {})
	if err := d.Flush(context.Background()); !errors.Is(err, failing) {
		t.Fatalf("Flush = %v, want the error of the fsync of a blob", err)
	}
}

func TestImportDiskStoreUsesFewerDescriptorsThanAQuarterOfTheLimit(t *testing.T) {
	for _, c := range []struct {
		limit  uint64
		noPool bool
	}{{64, false}, {256, false}, {1024, false}, {1 << 20, false}, {256, true}} {
		limit := c.limit
		t.Run(strconv.FormatUint(limit, 10)+strconv.FormatBool(c.noPool), func(t *testing.T) {
			root := t.TempDir()
			d := NewImportDiskStore(root)
			d.budget(limit)
			most := min(limit/4, maxHeldFiles)
			if c.noPool {
				d.sem = make(chan struct{})
				most = uint64(d.maxHeld)
			}
			release := make(chan struct{})
			d.fsync = func(f *os.File, _ string) error {
				<-release
				return f.Sync()
			}
			before := openFDs(t, root)
			fill(t, d, 150, 3, func() {})
			if open := openFDs(t, root) - before; uint64(open) > most {
				t.Errorf("the store uses %d descriptors, want at most %d", open, most)
			}
			close(release)
			if err := d.Flush(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestImportDiskStoreFlushStartsNoFsyncAfterItsContextEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		d := NewImportDiskStore(root)
		d.sem = make(chan struct{})
		d.workers = 1
		fill(t, d, 5, 3, func() {})
		release := make(chan struct{})
		var calls int
		d.fsync = func(*os.File, string) error {
			calls++
			<-release
			return nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- d.Flush(ctx) }()
		synctest.Wait()
		cancel()
		close(release)
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("Flush = %v, want context.Canceled", err)
		}
		if calls != 1 {
			t.Errorf("Flush made %d fsync calls, want the 1 that ran when its context ended", calls)
		}
		if open := openFDs(t, root); open != 0 {
			t.Errorf("Flush left %d files open", open)
		}
	})
}

func TestImportDiskStoreUnlocksTheLogAfterEachWrite(t *testing.T) {
	root := t.TempDir()
	d := NewImportDiskStore(root)
	if err := d.Append(context.Background(), "s", 0, []byte("a")); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(d.logPath("s"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Errorf("another opener of the log cannot lock it after Append: %v", err)
	}
	if err := d.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
}
