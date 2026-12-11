//go:build unix

package store

import "os"

func syncDirWith(dir string, fsync func(*os.File, string) error) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = fsync(f, dir)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

const renameOpenFile = true
