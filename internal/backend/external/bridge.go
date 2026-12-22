package external

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"go.majorcontext.com/harness/internal/mcp"
	"go.majorcontext.com/harness/internal/turn"
	"go.majorcontext.com/harness/protocol"
)

// MCPPrefix starts the harness name of each MCP tool.
const MCPPrefix = "mcp__"

// MCPServer splits the harness name of an MCP tool, mcp__<server>__<tool>, into
// its server. Server names hold no "__".
func MCPServer(name string) (server string, ok bool) {
	rest, ok := strings.CutPrefix(name, MCPPrefix)
	server, tool, found := strings.Cut(rest, "__")
	return server, ok && found && server != "" && tool != ""
}

// Identify returns the ID that the external harness gave the tool call behind
// one MCP request for the tool name. It ends with ctx.
type Identify func(ctx context.Context, name string, args json.RawMessage) (string, error)

// MetaID is the Identify of an external harness that sends its call ID in the
// field of the request _meta.
func MetaID(field string) Identify {
	return func(ctx context.Context, _ string, _ json.RawMessage) (string, error) {
		id := metaString(mcp.CallMeta(ctx), field)
		if id == "" {
			return "", fmt.Errorf("the call has no %q in _meta", field)
		}
		return id, nil
	}
}

// ServeTurn serves tools for the turn of req: one MCP server for each harness
// MCP server, and ToolServer for the other tools. meta returns the _meta of a
// listed tool by its harness name, or nil. A call to a tool of a server that
// takes the session ID header runs only when the request carries that header.
func ServeTurn(ctx context.Context, req turn.Request, tools []protocol.ToolSpec, meta func(name string) json.RawMessage,
	identify Identify, call func(context.Context, protocol.ToolCall) protocol.ToolResult) (*Tools, error) {
	guarded := func(ctx context.Context, c protocol.ToolCall) protocol.ToolResult {
		if server, ok := MCPServer(c.Name); ok && req.MCPInstructions.SessionIDHeaderServers[server] &&
			mcp.RequestHeader(ctx, mcp.HarnessSessionIDHeader) != req.SessionID {
			return protocol.ToolResult{Text: "MCP session ID header does not match this session", IsError: true}
		}
		return call(ctx, c)
	}
	return ServeTools(ctx, groupsOf(tools, req.MCPInstructions, meta), identify, guarded)
}

// groupsOf splits tools by the MCP server of each tool. The harness group
// holds the other tools and the common guidance. Each server group carries the
// instructions of its own server, because an external harness may cut the
// instructions of each server by itself, and shows them under the name of that server.
func groupsOf(tools []protocol.ToolSpec, instructions turn.MCPInstructions, meta func(string) json.RawMessage) []Group {
	harness := Group{Server: ToolServer, Meta: map[string]json.RawMessage{}, Instructions: instructions.Common}
	byServer := map[string]*Group{}
	group := func(server string) *Group {
		g := byServer[server]
		if g == nil {
			g = &Group{Server: server, Prefix: MCPPrefix + server + "__", Meta: map[string]json.RawMessage{}, Instructions: instructions.Servers[server]}
			byServer[server] = g
		}
		return g
	}
	for _, t := range tools {
		g := &harness
		if server, ok := MCPServer(t.Name); ok {
			g = group(server)
		}
		g.Specs = append(g.Specs, t)
		if m := meta(t.Name); m != nil {
			g.Meta[t.Name] = m
		}
	}
	for server := range instructions.Servers {
		group(server)
	}
	groups := []Group{harness}
	for _, server := range slices.Sorted(maps.Keys(byServer)) {
		groups = append(groups, *byServer[server])
	}
	return groups
}

// Blobs holds the blobs of the bridge results by call ID until the external
// harness reports the result of the call.
type Blobs struct {
	mu     sync.Mutex
	byCall map[string][]protocol.Blob
}

// Keep remembers the blobs of the result of call id.
func (b *Blobs) Keep(id string, blobs []protocol.Blob) {
	if len(blobs) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.byCall == nil {
		b.byCall = map[string][]protocol.Blob{}
	}
	b.byCall[id] = blobs
}

// Attach stores the blobs of each result part and adds their parts to it, so
// the log holds the image that the external harness saw.
func (b *Blobs) Attach(out turn.Sink, parts []protocol.LogPart) error {
	a, ok := out.(turn.Attacher)
	if !ok {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, p := range parts {
		for _, blob := range b.byCall[p.CallID] {
			if len(blob.Data) == 0 {
				continue
			}
			bp, err := a.Attach(blob.MediaType, blob.Data)
			if err != nil {
				return err
			}
			parts[i].Blobs = append(parts[i].Blobs, bp)
		}
		delete(b.byCall, p.CallID)
	}
	return nil
}
