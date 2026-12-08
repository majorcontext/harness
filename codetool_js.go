//go:build js

package harness

import "go.majorcontext.com/harness/internal/turn"

// newCodeTool returns nil on js: the module links no interpreter.
func newCodeTool(Options) turn.Tool { return nil }
