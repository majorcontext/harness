package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"go.majorcontext.com/harness/internal/backend/external"
	"go.majorcontext.com/harness/internal/mcp"
	"go.majorcontext.com/harness/internal/turn"
	"go.majorcontext.com/harness/protocol"
)

// bridge ties the MCP requests of the CLI to its tool calls. An MCP request
// names no call ID, so the run finds the call: requests send on matches, and
// the run answers each with the ID. blobs has its own lock.
type bridge struct {
	tools   *external.Tools
	served  []protocol.ToolSpec
	blobs   external.Blobs
	matches chan match
	askedCh chan string
	// waiting holds the requests whose tool call the CLI has not announced, and
	// order the IDs of the calls as the CLI announced them.
	waiting []match
	order   []string
}

// match asks for the ID of the tool call behind one MCP request.
type match struct {
	name string
	args json.RawMessage
	id   chan string
}

// serveTools serves the harness tools of req that the CLI does not have.
func (r *run) serveTools(ctx context.Context, req turn.Request, eager bool) error {
	r.served = slices.DeleteFunc(slices.Clone(req.Tools), func(t protocol.ToolSpec) bool { return slices.Contains(native, t.Name) })
	meta := func(name string) json.RawMessage {
		if eager || name == turn.AskTool {
			return alwaysLoad
		}
		return nil
	}
	var err error
	r.tools, err = external.ServeTurn(ctx, req, r.served, meta, r.identify, func(ctx context.Context, c protocol.ToolCall) protocol.ToolResult {
		if c.Name == turn.AskTool {
			return r.ask(ctx, req, c)
		}
		res := req.Call(ctx, c)
		r.blobs.Keep(c.ID, res.Blobs)
		return res
	})
	return err
}

func (r *run) identify(ctx context.Context, name string, args json.RawMessage) (string, error) {
	m := match{name: name, args: args, id: make(chan string, 1)}
	select {
	case r.matches <- m:
	case <-ctx.Done():
		return "", context.Cause(ctx)
	}
	select {
	case id := <-m.id:
		return id, nil
	case <-ctx.Done():
		return "", context.Cause(ctx)
	}
}

// ask opens the request of a question call. It never replies to an opened
// call: the run cancels the turn, and the turn that the answer starts sends it.
func (r *run) ask(ctx context.Context, req turn.Request, c protocol.ToolCall) protocol.ToolResult {
	res, opened := req.Ask(ctx, c)
	if !opened {
		return res
	}
	r.askedCh <- c.ID
	<-ctx.Done()
	return protocol.ToolResult{Text: context.Cause(ctx).Error(), IsError: true}
}

// match answers each waiting request whose tool call the CLI announced.
func (r *run) match() {
	r.waiting = slices.DeleteFunc(r.waiting, func(m match) bool {
		id := r.callOf(m)
		if id == "" {
			return false
		}
		r.calls[id].claimed = true
		m.id <- id
		return true
	})
}

// callOf returns the oldest unclaimed call of m: the one with the same
// arguments, else the only one of the tool, because the CLI may write an
// argument in another form.
func (r *run) callOf(m match) string {
	r.order = slices.DeleteFunc(r.order, func(id string) bool { return r.calls[id] == nil || r.calls[id].claimed })
	var named []string
	for _, id := range r.order {
		if c := r.calls[id]; c.name == m.name {
			if sameJSON(c.args, m.args) {
				return id
			}
			named = append(named, id)
		}
	}
	if len(named) == 1 {
		return named[0]
	}
	return ""
}

func sameJSON(a, b json.RawMessage) bool {
	value := func(raw json.RawMessage) any {
		dec := json.NewDecoder(bytes.NewReader(objectOf(raw)))
		dec.UseNumber()
		var v any
		_ = dec.Decode(&v)
		return v
	}
	return reflect.DeepEqual(value(a), value(b))
}

func objectOf(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || string(raw) == "null" {
		return json.RawMessage("{}")
	}
	return raw
}

// servers lists the endpoint of each MCP server of the turn.
func (r *run) servers(req turn.Request) []mcpServer {
	out := []mcpServer{}
	for _, name := range slices.Sorted(maps.Keys(r.tools.URLs)) {
		s := mcpServer{Type: "http", Name: name, URL: r.tools.URLs[name], Headers: []mcpHeader{}}
		if req.MCPInstructions.SessionIDHeaderServers[name] && req.SessionID != "" {
			s.Headers = append(s.Headers, mcpHeader{Name: mcp.HarnessSessionIDHeader, Value: req.SessionID})
		}
		out = append(out, s)
	}
	return out
}

// summaryArg is the argument that the CLI adds to a tool call for its own
// display. The MCP request does not carry it.
const summaryArg = "toolSummary"

// harnessCall returns the call of u under the name and arguments of the
// harness tool that it runs. A tool of the CLI keeps its own name.
func (r *run) harnessCall(u update) *call {
	args := objectOf(u.RawInput)
	if u.Name == "call_mcp_tool" {
		var in struct {
			ServerName, ToolName string
			Arguments            json.RawMessage
		}
		if json.Unmarshal(args, &in) == nil {
			if name, ok := r.toolNamed(eagerPrefix + in.ServerName + "_" + in.ToolName); ok {
				return &call{name: name, args: objectOf(in.Arguments)}
			}
		}
	}
	name, ok := r.toolNamed(u.Name)
	if !ok {
		return &call{name: u.Name, args: args}
	}
	var in map[string]json.RawMessage
	if json.Unmarshal(args, &in) == nil {
		delete(in, summaryArg)
		args, _ = json.Marshal(in)
	}
	return &call{name: name, args: args}
}

// eagerPrefix starts the CLI name of an MCP tool whose schema the CLI loaded:
// mcp_<server>_<tool>, with eight hex digits after the server when the CLI
// has seen another server of the same name.
const eagerPrefix = "mcp_"

var serverHash = regexp.MustCompile(`^_[0-9a-f]{8}_`)

// toolNamed returns the harness name of the served tool that the CLI calls cliName.
func (r *run) toolNamed(cliName string) (string, bool) {
	for _, t := range r.served {
		server, ok := external.MCPServer(t.Name)
		tool := strings.TrimPrefix(t.Name, external.MCPPrefix+server+"__")
		if !ok {
			server = external.ToolServer
		}
		rest, ok := strings.CutPrefix(cliName, eagerPrefix+server)
		if ok && (rest == "_"+tool || serverHash.MatchString(rest) && rest[len("_00000000_"):] == tool) {
			return t.Name, true
		}
	}
	return "", false
}
