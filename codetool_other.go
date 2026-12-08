//go:build !js

package harness

import (
	"go.majorcontext.com/harness/internal/tool/codetool"
	"go.majorcontext.com/harness/internal/turn"
)

// newCodeTool returns the code tool, or nil while code_mode is not true.
func newCodeTool(opts Options) turn.Tool {
	if !opts.Config.CodeModeEnabled() {
		return nil
	}
	return codetool.New()
}
