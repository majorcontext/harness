package plugin

import (
	"go.majorcontext.com/harness/internal/plugin/wire"
	pub "go.majorcontext.com/harness/plugin"
)

func hookMethod(h pub.Hook) string { return wire.HookPrefix + string(h) }
