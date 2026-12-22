package antigravity

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"go.majorcontext.com/harness/internal/turn"
	"go.majorcontext.com/harness/protocol"
)

func (r *run) line(line []byte) error {
	if f, ok := decode(line); ok {
		return r.handle(f)
	}
	return nil
}

func (r *run) handle(f frame) error {
	switch f.Method {
	case "":
		return r.settle(f)
	case "session/update":
		if f.Params.SessionID == r.saved.SessionID {
			return r.update(f.Params.Update)
		}
	case "session/request_permission":
		return r.send(message{ID: f.ID, Result: permissionResult{Outcome: r.permit(f.Params.Options)}})
	default:
		if len(f.ID) > 0 {
			return r.send(message{ID: f.ID, Error: rpcError{Code: codeMethodNotFound, Message: "method not found"}})
		}
	}
	return nil
}

// permit allows each call: a harness tool passes the hooks when it runs, and
// the box is the boundary of a tool of the CLI. A run that stops allows none.
func (r *run) permit(options []permissionOption) permissionOutcome {
	if !r.stopping {
		for _, kind := range []string{"allow_once", "allow_always"} {
			if i := slices.IndexFunc(options, func(o permissionOption) bool { return o.Kind == kind }); i >= 0 {
				return permissionOutcome{Outcome: "selected", OptionID: options[i].OptionID}
			}
		}
	}
	return permissionOutcome{Outcome: "cancelled"}
}

// settle records the result of a prompt.
func (r *run) settle(f frame) error {
	id, err := strconv.Atoi(string(f.ID))
	started, ok := r.prompts[id]
	if err != nil || !ok {
		return nil
	}
	delete(r.prompts, id)
	r.failure = promptError(f)
	r.cancelled = r.cancelled || f.Result.StopReason == "cancelled"
	if len(r.prompts) == 0 {
		if err := r.flush(); err != nil {
			return err
		}
	}
	u := f.Result.Usage
	t := turn.Telemetry{Usage: protocol.Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
		CacheReadTokens: u.CachedReadTokens, CacheWriteTokens: u.CachedWriteTokens}, Call: &turn.CallMetrics{StopReason: f.Result.StopReason}}
	if r.first.After(started) {
		t.Call.TTFT, t.Call.Stream = r.first.Sub(started), time.Since(r.first)
	}
	r.first = time.Time{}
	if r.used > 0 {
		t.Context = protocol.ContextMeasured{Tokens: r.used, Window: r.window, Source: stateKey}
	}
	r.out.Telemetry(t)
	return nil
}

func promptError(f frame) error {
	if f.Error != nil {
		return f.Error
	}
	switch reason := f.Result.StopReason; reason {
	case "end_turn":
		return nil
	case "cancelled":
		return errCancelled
	case "max_turn_requests":
		return turn.ErrStepLimit
	default:
		return fmt.Errorf("antigravity: the turn failed: %s", reason)
	}
}

func (r *run) update(u update) error {
	switch u.Kind {
	case "agent_message_chunk":
		return r.chunk(protocol.LogPartText, u)
	case "agent_thought_chunk":
		return r.chunk(protocol.LogPartReasoning, u)
	case "tool_call", "tool_call_update":
		return r.toolCall(u)
	case "usage_update":
		if u.Used > 0 {
			r.used, r.window = u.Used, u.Size
		}
	}
	r.out.Alive()
	return nil
}

// chunk adds a piece of text to the pending item and streams it.
func (r *run) chunk(typ string, u update) error {
	text := chunkText(u.Content)
	if text == "" {
		return nil
	}
	if r.first.IsZero() {
		r.first = time.Now()
	}
	if u.MessageID != "" && u.MessageID != r.step {
		if err := r.flush(); err != nil {
			return err
		}
	}
	r.open(u.MessageID)
	if n := len(r.pending.Parts); n == 0 || r.pending.Parts[n-1].Type != typ {
		r.pending.Parts = append(r.pending.Parts, protocol.LogPart{Type: typ})
	}
	r.pending.Parts[len(r.pending.Parts)-1].Text += text
	r.out.Delta(r.step, turn.Delta{Type: typ, Text: text})
	return nil
}

func (r *run) open(step string) {
	if r.pending == nil {
		r.pending, r.step = &protocol.LogMessage{Role: protocol.RoleAssistant}, step
	}
}

// flush records the pending assistant item.
func (r *run) flush() error {
	if r.pending == nil {
		return nil
	}
	m := *r.pending
	r.pending = nil
	return r.out.Item(m)
}

// call is a tool call that has no result yet.
type call struct {
	name string
	args json.RawMessage
	// claimed reports that an MCP request runs under the ID of the call.
	claimed bool
}

// toolCall records a call at its first update, and its result at its last.
func (r *run) toolCall(u update) error {
	if u.ToolCallID == "" || r.ended[u.ToolCallID] {
		return nil
	}
	c := r.calls[u.ToolCallID]
	if c == nil {
		c = r.harnessCall(u)
		r.open(r.step)
		r.pending.Parts = append(r.pending.Parts, protocol.LogPart{Type: protocol.LogPartToolCall, CallID: u.ToolCallID, Name: c.name, Arguments: c.args})
		if err := r.flush(); err != nil {
			return err
		}
		r.calls[u.ToolCallID] = c
		r.order = append(r.order, u.ToolCallID)
		r.match()
	}
	if u.Status != "completed" && u.Status != "failed" {
		r.out.Alive()
		return nil
	}
	delete(r.calls, u.ToolCallID)
	r.ended[u.ToolCallID] = true
	if u.ToolCallID == r.asked {
		return nil
	}
	parts := []protocol.LogPart{{Type: protocol.LogPartToolResult, CallID: u.ToolCallID, Name: c.name, Text: resultText(u), IsError: u.Status == "failed"}}
	return errors.Join(r.blobs.Attach(r.out, parts), r.out.Item(protocol.LogMessage{Role: protocol.RoleTool, Parts: parts}))
}

// asking reports an open question call. A steer input waits for its result,
// because an opened question ends the run and the CLI would not answer the input.
func (r *run) asking() bool {
	for _, c := range r.calls {
		if c.name == turn.AskTool {
			return true
		}
	}
	return false
}
