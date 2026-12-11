//go:build !unix

package store

func descriptorLimit() uint64 { return 1024 }
