package harness

import (
	"cmp"
	"context"
	"testing"

	"go.majorcontext.com/harness/internal/backend"
	"go.majorcontext.com/harness/internal/command"
	"go.majorcontext.com/harness/internal/turn"
)

// NewWithBackend returns a Runtime whose provider fake runs every turn on b.
// An empty Config.Model is fake/model.
func NewWithBackend(opts Options, b turn.Backend) (*Runtime, error) {
	opts.Config.Model = cmp.Or(opts.Config.Model, "fake/model")
	r, err := New(opts)
	if err != nil {
		return nil, err
	}
	r.models.Close()
	r.models = backend.NewRouter(map[string]turn.Backend{"fake": b})
	return r, nil
}

// PanicIn makes the operation of the control command op panic until t ends.
func PanicIn(t testing.TB, o command.Op) {
	prior := ops[o]
	ops[o] = func(context.Context, *Session, map[string]any) (any, error) { panic("test panic") }
	t.Cleanup(func() { ops[o] = prior })
}

// BindTool returns tool bound to a session and turn, as the runtime binds an embedder tool.
func BindTool(tool Tool) turn.Tool { return embedded{tool}.bind("s", "s", "t") }
