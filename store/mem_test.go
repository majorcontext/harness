package store_test

import (
	"testing"

	"go.majorcontext.com/harness"
	"go.majorcontext.com/harness/store"
	"go.majorcontext.com/harness/storetest"
)

func TestMemStore(t *testing.T) {
	storetest.Run(t, func(*testing.T) harness.Store { return store.NewMemStore() })
	storetest.RunInstances(t, func(*testing.T) func() harness.Store {
		st := store.NewMemStore()
		return func() harness.Store { return st }
	})
}
