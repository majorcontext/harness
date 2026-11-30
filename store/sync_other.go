//go:build !unix

package store

import "os"

// syncDirWith is a no-op: a directory handle cannot be fsynced here.
func syncDirWith(string, func(*os.File) error) error { return nil }
