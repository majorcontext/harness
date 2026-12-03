package testhook

import "sync/atomic"

// HandoffBegun holds a function that the actor calls with the session ID after a release has asked the running turn of that session to hand off.
var HandoffBegun atomic.Pointer[func(sessionID string)]

// Hooks are test-only; production code never calls one. HoldMCPRetries and AwaitSessionMCP take a *harness.Options.
var Hooks struct {
	HoldMCPRetries  func(opts any)
	AwaitSessionMCP func(opts any)
}
