package store

import (
	"context"
	"os"
	"sync"
)

// flushWorkers is the count of fsync calls that Flush runs at once. The cost
// of an fsync is mostly a wait for the device or the sandbox file server, not
// work of this process, so calls that overlap end much sooner than calls in
// a row.
const flushWorkers = 64

// maxHeldFiles is the most descriptors that an import store uses for files
// that it keeps open until Flush and for its background fsync calls.
const maxHeldFiles = 4096

// budget sets the descriptors of an import store for a process with the
// descriptor limit limit: at most a quarter of it, which the background fsync
// calls share with the files kept open until Flush. The open calls of Flush
// run after the background calls ended, so they reuse the share of the calls.
func (d *DiskStore) budget(limit uint64) {
	total := int(min(limit/4, uint64(maxHeldFiles)))
	d.workers = min(flushWorkers, max(1, total/2))
	d.maxHeld = max(0, total-d.workers)
	d.sem = make(chan struct{}, d.workers)
}

// pendingEntry is a path that a write left unsynced: a directory, or a file
// that may be open in f.
type pendingEntry struct {
	dir bool
	f   *os.File
}

func (d *DiskStore) syncFile(f *os.File, path string) error {
	if d.keep(path, false) {
		return nil
	}
	return d.fsync(f, path)
}

func (d *DiskStore) syncDir(dir string) error {
	if d.keep(dir, true) {
		return nil
	}
	return syncDirWith(dir, d.fsync)
}

func (d *DiskStore) keep(path string, dir bool) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pending == nil {
		return false
	}
	if _, ok := d.pending[path]; !ok {
		d.pending[path] = pendingEntry{dir: dir}
	}
	return true
}

// hold makes the entry of path own f until Flush. It reports false when the
// store holds the most files already, and the caller then closes f.
func (d *DiskStore) hold(path string, f *os.File) bool {
	d.mu.Lock()
	if d.pending == nil {
		d.mu.Unlock()
		return false
	}
	old := d.pending[path].f
	if old == f {
		d.mu.Unlock()
		return true
	}
	if old == nil && d.held >= d.maxHeld {
		d.mu.Unlock()
		return false
	}
	if old == nil {
		d.held++
	}
	d.pending[path] = pendingEntry{f: f}
	d.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	return true
}

func (d *DiskStore) heldFile(path string) *os.File {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pending[path].f
}

// syncLater starts an fsync of f in the background and then closes f, and
// reports whether it did. The caller promises that no write changes f again.
// It starts none when flushWorkers fsync calls run already, so an import never
// waits for the device, and the caller then keeps f for Flush.
func (d *DiskStore) syncLater(path string, f *os.File) bool {
	select {
	case d.sem <- struct{}{}:
	default:
		return false
	}
	d.syncing.Go(func() {
		var err error
		if !d.discard.Load() {
			err = d.fsync(f, path)
		}
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		d.mu.Lock()
		if err != nil && d.syncErr == nil {
			d.syncErr = err
		}
		d.mu.Unlock()
		<-d.sem
	})
	return true
}

// forget drops the unsynced entry of path, which a newer file replaces, and
// closes the file that the entry held.
func (d *DiskStore) forget(path string) {
	d.mu.Lock()
	e, ok := d.pending[path]
	delete(d.pending, path)
	if e.f != nil {
		d.held--
	}
	d.mu.Unlock()
	if ok && e.f != nil {
		_ = e.f.Close()
	}
}

// Discard ends an import that failed: it stops the background fsync calls,
// waits for them, and closes every file that the store kept open, without
// more fsync calls.
func (d *DiskStore) Discard() {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = d.Flush(ctx)
}

type flushItem struct {
	path string
	pendingEntry
}

// Flush waits for the background fsync calls of an import store and fsyncs
// each file and directory that its writes left unsynced, so every write
// before it is durable when it returns nil. It returns the first error. It
// closes the files that the store kept open, also when it fails or ctx ends.
// After an error the state of those writes is unknown. A store of
// NewDiskStore syncs each write, so its Flush does nothing.
func (d *DiskStore) Flush(ctx context.Context) error {
	if ctx.Err() != nil {
		d.discard.Store(true)
	}
	d.syncing.Wait()
	d.mu.Lock()
	syncErr := d.syncErr
	d.syncErr = nil
	var items []flushItem
	for p, e := range d.pending {
		items = append(items, flushItem{p, e})
	}
	if d.pending != nil {
		d.pending = map[string]pendingEntry{}
		d.held = 0
	}
	d.mu.Unlock()
	paths := make(chan flushItem)
	workers := min(max(d.workers, 1), len(items))
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			var first error
			for it := range paths {
				if err := d.syncPath(ctx, it); err != nil && first == nil {
					first = err
				}
			}
			errs <- first
		})
	}
	err := ctx.Err()
	if err == nil {
		err = syncErr
	}
	i := 0
	for i < len(items) && err == nil {
		select {
		case paths <- items[i]:
			i++
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	close(paths)
	for _, it := range items[i:] {
		if it.f != nil {
			_ = it.f.Close()
		}
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		if err == nil {
			err = e
		}
	}
	return err
}

func (d *DiskStore) syncPath(ctx context.Context, it flushItem) error {
	if err := ctx.Err(); err != nil {
		if it.f != nil {
			_ = it.f.Close()
		}
		return err
	}
	if it.dir {
		return syncDirWith(it.path, d.fsync)
	}
	f := it.f
	if f == nil {
		var err error
		if f, err = os.OpenFile(it.path, os.O_RDWR, 0); err != nil {
			return err
		}
	}
	err := d.fsync(f, it.path)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
