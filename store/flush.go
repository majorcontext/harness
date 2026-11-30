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
const flushWorkers = 32

// syncFile fsyncs f, or in an import store keeps path for Flush.
func (d *DiskStore) syncFile(f *os.File, path string) error {
	if d.keep(path, false) {
		return nil
	}
	return d.fsync(f)
}

// syncDir fsyncs dir, or in an import store keeps it for Flush.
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
	d.pending[path] = dir
	return true
}

// Flush fsyncs each file and directory that the writes of an import store
// left unsynced, so every write before it is durable when it returns nil.
// After an error the state of those writes is unknown. A store of
// NewDiskStore syncs each write, so its Flush does nothing.
func (d *DiskStore) Flush(ctx context.Context) error {
	d.mu.Lock()
	pending := d.pending
	if pending != nil {
		d.pending = map[string]bool{}
	}
	d.mu.Unlock()
	paths := make(chan string)
	errs := make(chan error, flushWorkers)
	var wg sync.WaitGroup
	for range flushWorkers {
		wg.Go(func() {
			var first error
			for p := range paths {
				if err := d.syncPath(p, pending[p]); err != nil && first == nil {
					first = err
				}
			}
			errs <- first
		})
	}
	err := ctx.Err()
	for p := range pending {
		if err != nil {
			break
		}
		paths <- p
		err = ctx.Err()
	}
	close(paths)
	wg.Wait()
	close(errs)
	for e := range errs {
		if err == nil {
			err = e
		}
	}
	return err
}

func (d *DiskStore) syncPath(path string, dir bool) error {
	if dir {
		return syncDirWith(path, d.fsync)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	err = d.fsync(f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
