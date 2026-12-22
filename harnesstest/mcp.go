package harnesstest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.majorcontext.com/harness/internal/mcp"
)

// MCPSpecEnv is the environment variable that carries a JSON MCPSpec to a
// stdio stub (see StdioEnv).
const MCPSpecEnv = "HARNESSTEST_MCP_SPEC"

const mcpSessionID = "harnesstest-session"

// MCPSpec scripts a fake MCP server: what it says at initialize and which
// tools and resources it serves.
type MCPSpec struct {
	Name          string
	Instructions  string
	Tools         []MCPTool
	Resources     []MCPResource
	PageSize      int  // when positive, tools/list, resources/list, and skills/list answer in pages of this size
	NoListChanged bool `json:",omitempty"` // when true, the fake server omits tools.listChanged
	// Skills are served through the Skills extension; DirectoryRead declares resources/directory/read.
	Skills             []MCPSkill `json:",omitempty"`
	DirectoryRead      bool       `json:",omitempty"`
	SkillsListFailPage int        `json:",omitempty"`
}

// MCPTool is one scripted tool. A tools/call answers with the first of
// RPCError, Echo, Cwd, Roots, and Result that applies.
type MCPTool struct {
	Name        string
	Description string
	InputSchema json.RawMessage // defaults to {"type":"object"}
	Result      MCPResult
	Echo        bool      // answer with the call arguments as one text item
	Cwd         bool      // answer with the base name of the server's working directory
	Roots       bool      `json:",omitempty"` // answer with the result of a roots/list request to the client; a stdio stub only
	RPCError    *MCPError // answer with a JSON-RPC error
	// Gated holds each call until Release names its "id" string argument. A
	// call whose request ends first counts for AwaitAbandoned.
	Gated bool
	// ReadOnly lists the tool with the annotation readOnlyHint true.
	ReadOnly bool `json:",omitempty"`
}

// MCPError is a scripted JSON-RPC error.
type MCPError struct {
	Code    int
	Message string
}

// MCPResult is a scripted tools/call result.
type MCPResult struct {
	Content []MCPContent
	IsError bool
}

// The MCPContent.Type values.
const (
	MCPContentText         = "text"
	MCPContentImage        = "image"
	MCPContentResourceLink = "resource_link"
	MCPContentResource     = "resource"
)

// MCPContent is one item of a scripted tool result. Which fields apply
// depends on Type.
type MCPContent struct {
	Type     string
	Text     string
	Data     string // base64, for MCPContentImage
	MimeType string
	URI      string
	Name     string
	Resource *MCPEmbedded // for MCPContentResource
}

// MCPEmbedded is the payload of an MCPContentResource item.
type MCPEmbedded struct {
	URI      string
	MimeType string
	Text     string
}

// MCPResource is one scripted resource. A non-empty Blob (base64) is served
// instead of Text.
type MCPResource struct {
	URI      string
	Name     string
	MimeType string
	Text     string
	Blob     string
}

func (e *MCPError) rpc() *mcp.RPCError {
	if e == nil {
		return nil
	}
	return &mcp.RPCError{Code: e.Code, Message: e.Message}
}

func (r MCPResult) wire() mcp.CallToolResult {
	out := mcp.CallToolResult{IsError: r.IsError}
	for _, c := range r.Content {
		w := mcp.Content{Type: c.Type, Text: c.Text, Data: c.Data, MimeType: c.MimeType, URI: c.URI, Name: c.Name}
		if c.Resource != nil {
			w.Resource = &mcp.EmbeddedResource{URI: c.Resource.URI, MimeType: c.Resource.MimeType, Text: c.Resource.Text}
		}
		out.Content = append(out.Content, w)
	}
	return out
}

// MCPCall is a tools/call or resources/read the server received. Name is
// the tool name or the resource URI.
type MCPCall struct {
	Method          string
	Name            string
	Args            any
	Authorization   string
	SessionIDHeader string
	// Meta is the _meta object of a tools/call, or nil when the request has none.
	Meta map[string]any
}

// StdioEnv is the environment for a stdio stub that serves s.
func (s MCPSpec) StdioEnv() []string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(fmt.Sprintf("harnesstest: marshal MCPSpec: %v", err))
	}
	return []string{MCPSpecEnv + "=" + string(b)}
}

type mcpHandler struct {
	spec  MCPSpec
	mu    sync.Mutex
	calls []MCPCall
	inits int
	// roots asks the client for its roots and returns the raw reply; nil on a transport with no duplex channel.
	roots func() (string, error)
}

// tools returns the tools the server serves now.
func (h *mcpHandler) tools() []MCPTool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.spec.Tools)
}

type mcpRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type mcpResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *mcp.RPCError   `json:"error,omitempty"`
}

// handle answers one JSON-RPC message. It returns nil for a notification.
func (h *mcpHandler) handle(raw []byte, auth, sessionIDHeader string) []byte {
	var req mcpRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return encodeMCP(mcpResponse{ID: json.RawMessage("null"), Error: &mcp.RPCError{Code: -32700, Message: "parse error"}})
	}
	if len(req.ID) == 0 {
		return nil
	}
	result, rpcErr := h.dispatch(req, auth, sessionIDHeader)
	return encodeMCP(mcpResponse{ID: req.ID, Result: result, Error: rpcErr})
}

// preEncoded is a result that is already JSON.
type preEncoded []byte

// readResult returns the resources/read result of c. The body of a large blob is spliced into the JSON, because
// the encoder would scan each byte of it, and base64 needs no escape.
func readResult(c mcp.ResourceContents) any {
	const large = 1 << 16
	if c.Blob == nil || len(*c.Blob) < large {
		return mcp.ReadResourceResult{Contents: []mcp.ResourceContents{c}}
	}
	body := *c.Blob
	c.Blob = new(string)
	head, err := json.Marshal(mcp.ReadResourceResult{Contents: []mcp.ResourceContents{c}})
	if err != nil {
		panic(fmt.Sprintf("harnesstest: marshal MCP result: %v", err))
	}
	const hole = `"blob":""`
	at := bytes.Index(head, []byte(hole)) + len(hole) - 1
	out := make([]byte, 0, len(head)+len(body))
	return preEncoded(append(append(append(out, head[:at]...), body...), head[at:]...))
}

func encodeMCP(r mcpResponse) []byte {
	r.JSONRPC = "2.0"
	if pre, ok := r.Result.(preEncoded); ok {
		id, _ := json.Marshal(r.ID)
		out := make([]byte, 0, len(pre)+len(id)+48)
		out = append(out, `{"jsonrpc":"2.0","id":`...)
		out = append(append(out, id...), `,"result":`...)
		return append(append(out, pre...), '}')
	}
	b, err := json.Marshal(r)
	if err != nil {
		panic(fmt.Sprintf("harnesstest: marshal MCP response: %v", err))
	}
	return b
}

func (h *mcpHandler) dispatch(req mcpRequest, auth, sessionIDHeader string) (any, *mcp.RPCError) {
	switch req.Method {
	case "initialize":
		h.mu.Lock()
		h.inits++
		h.mu.Unlock()
		return h.initialize(), nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return h.listTools(req.Params), nil
	case "tools/call":
		return h.callTool(req.Params, auth, sessionIDHeader)
	case "resources/list":
		return h.listResources(req.Params), nil
	case "resources/read":
		return h.readResource(req.Params, auth, sessionIDHeader)
	case "skills/list", "skills/get", "resources/directory/read":
		return h.skillMethod(req.Method, req.Params)
	}
	return nil, &mcp.RPCError{Code: -32601, Message: "method not found: " + req.Method}
}

func (h *mcpHandler) initialize() any {
	caps := map[string]any{"tools": map[string]any{"listChanged": true}}
	if h.spec.NoListChanged {
		caps["tools"] = map[string]any{}
	}
	if len(h.spec.Resources) > 0 || len(h.spec.Skills) > 0 {
		caps["resources"] = map[string]any{}
	}
	if len(h.spec.Skills) > 0 {
		caps["extensions"] = map[string]any{mcp.SkillsExtension: map[string]any{"directoryRead": h.spec.DirectoryRead}}
	}
	return map[string]any{
		"protocolVersion": mcp.LatestProtocolVersion,
		"capabilities":    caps,
		"serverInfo":      map[string]any{"name": h.spec.Name, "version": "1"},
		"instructions":    h.spec.Instructions,
	}
}

// page returns the items of the page that params' cursor names, and the
// cursor of the next page ("" on the last). The cursor is the start index.
func (h *mcpHandler) page(params json.RawMessage, n int) (start, end int, next string) {
	var p struct {
		Cursor string `json:"cursor"`
	}
	_ = json.Unmarshal(params, &p)
	start, _ = strconv.Atoi(p.Cursor)
	start = max(0, min(start, n))
	end = n
	if h.spec.PageSize > 0 && start+h.spec.PageSize < n {
		end = start + h.spec.PageSize
		next = strconv.Itoa(end)
	}
	return start, end, next
}

func (h *mcpHandler) listTools(params json.RawMessage) any {
	all := h.tools()
	start, end, next := h.page(params, len(all))
	tools := make([]mcp.Tool, 0, end-start)
	for _, t := range all[start:end] {
		def := mcp.Tool{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema}
		if len(def.InputSchema) == 0 {
			def.InputSchema = json.RawMessage(`{"type":"object"}`)
		}
		if t.ReadOnly {
			def.Annotations = json.RawMessage(`{"readOnlyHint":true}`)
		}
		tools = append(tools, def)
	}
	return mcp.ListToolsResult{Tools: tools, NextCursor: next}
}

func (h *mcpHandler) record(c MCPCall) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, c)
}

func (h *mcpHandler) callTool(params json.RawMessage, auth, sessionIDHeader string) (any, *mcp.RPCError) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Meta      map[string]any  `json:"_meta"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &mcp.RPCError{Code: -32602, Message: "invalid params"}
	}
	var args any
	if len(p.Arguments) > 0 {
		_ = json.Unmarshal(p.Arguments, &args)
	}
	h.record(MCPCall{Method: "tools/call", Name: p.Name, Args: args, Authorization: auth, SessionIDHeader: sessionIDHeader, Meta: p.Meta})
	for _, t := range h.tools() {
		if t.Name != p.Name {
			continue
		}
		switch {
		case t.RPCError != nil:
			return nil, t.RPCError.rpc()
		case t.Echo:
			text, _ := json.Marshal(args)
			return mcp.CallToolResult{Content: []mcp.Content{{Type: mcp.ContentTypeText, Text: string(text)}}}, nil
		case t.Roots:
			if h.roots == nil {
				return nil, &mcp.RPCError{Code: -32603, Message: "no roots channel"}
			}
			text, err := h.roots()
			if err != nil {
				return nil, &mcp.RPCError{Code: -32603, Message: err.Error()}
			}
			return mcp.CallToolResult{Content: []mcp.Content{{Type: mcp.ContentTypeText, Text: text}}}, nil
		case t.Cwd:
			wd, _ := os.Getwd()
			return mcp.CallToolResult{Content: []mcp.Content{{Type: mcp.ContentTypeText, Text: filepath.Base(wd)}}}, nil
		}
		return t.Result.wire(), nil
	}
	return nil, &mcp.RPCError{Code: -32602, Message: "unknown tool: " + p.Name}
}

func (h *mcpHandler) listResources(params json.RawMessage) any {
	start, end, next := h.page(params, len(h.spec.Resources))
	list := make([]mcp.Resource, 0, end-start)
	for _, r := range h.spec.Resources[start:end] {
		list = append(list, mcp.Resource{URI: r.URI, Name: r.Name, MimeType: r.MimeType})
	}
	if next == "" {
		list = append(list, h.skillResources()...)
	}
	return mcp.ListResourcesResult{Resources: list, NextCursor: next}
}

func (h *mcpHandler) readResource(params json.RawMessage, auth, sessionIDHeader string) (any, *mcp.RPCError) {
	var p struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &mcp.RPCError{Code: -32602, Message: "invalid params"}
	}
	h.record(MCPCall{Method: "resources/read", Name: p.URI, Authorization: auth, SessionIDHeader: sessionIDHeader})
	for _, r := range h.spec.Resources {
		if r.URI != p.URI {
			continue
		}
		c := mcp.ResourceContents{URI: r.URI, MimeType: r.MimeType, Text: r.Text}
		if r.Blob != "" {
			c.Text, c.Blob = "", &r.Blob
		}
		return readResult(c), nil
	}
	if c, ok := h.skillFile(p.URI); ok {
		return readResult(c), nil
	}
	return nil, &mcp.RPCError{Code: -32002, Message: "resource not found: " + p.URI}
}

// ServeMCPStdio serves spec over newline-delimited JSON-RPC until r ends.
func ServeMCPStdio(r io.Reader, w io.Writer, spec MCPSpec) error {
	h := &mcpHandler{spec: spec}
	br := bufio.NewReader(r)
	h.roots = func() (string, error) {
		if _, err := w.Write([]byte(`{"jsonrpc":"2.0","id":"roots-1","method":"roots/list"}` + "\n")); err != nil {
			return "", err
		}
		for {
			line, err := br.ReadBytes('\n')
			var m struct {
				ID     string          `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  *mcp.RPCError   `json:"error"`
			}
			if json.Unmarshal(line, &m) == nil && m.ID == "roots-1" {
				if m.Error != nil {
					return m.Error.Message, nil
				}
				return rootURIs(m.Result), nil
			}
			if err != nil {
				return "", err
			}
		}
	}
	for {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			if resp := h.handle(line, "", ""); resp != nil {
				if _, werr := w.Write(append(resp, '\n')); werr != nil {
					return werr
				}
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// MCPServer is a fake MCP server over Streamable HTTP. Like a real server
// it requires an Accept header that names both response media types, and,
// after initialize, the Mcp-Session-Id it issued, the Mcp-Protocol-Version
// it negotiated, and a prior notifications/initialized.
type MCPServer struct {
	srv *httptest.Server
	h   *mcpHandler

	mu       sync.Mutex
	down     bool
	failInit int
	holdInit bool
	sse      bool
	wantAuth string
	ready    bool
	notify   bool

	stream     http.ResponseWriter // the event stream of the tools/call that runs, for askRoots
	streamCtx  context.Context
	rootsReply chan json.RawMessage

	gates     map[string]chan struct{}
	inflight  atomic.Int64
	peak      atomic.Int64
	held      chan struct{}
	abandoned chan struct{}
}

// NewMCPServer starts a server that serves spec until t ends.
// On Linux, a closed fixture's address stays reserved until the test ends.
// Each response closes its connection by default so clients cannot reuse a pooled connection after Close.
func NewMCPServer(t testing.TB, spec MCPSpec) *MCPServer {
	t.Helper()
	s := &MCPServer{h: &mcpHandler{spec: spec}, gates: map[string]chan struct{}{}, rootsReply: make(chan json.RawMessage, 1),
		held: make(chan struct{}, 64), abandoned: make(chan struct{}, 64)}
	s.h.roots = s.askRoots
	s.srv = httptest.NewUnstartedServer(http.HandlerFunc(s.serve))
	ln, release, err := listenMCP()
	if err != nil {
		t.Fatalf("harnesstest: listen for MCP fixture: %v", err)
	}
	_ = s.srv.Listener.Close()
	s.srv.Listener = ln
	s.srv.Config.SetKeepAlivesEnabled(false)
	s.srv.Start()
	t.Cleanup(func() {
		s.srv.Close()
		release()
	})
	return s
}

// UseKeepAlive lets a client reuse connections until the server closes.
func (s *MCPServer) UseKeepAlive() { s.srv.Config.SetKeepAlivesEnabled(true) }

// URL is the MCP endpoint.
func (s *MCPServer) URL() string { return s.srv.URL }

// Close stops the listener, so a later request is refused at the socket.
func (s *MCPServer) Close() { s.srv.Close() }

// SetAvailable makes every request fail with HTTP 503 while up is false.
func (s *MCPServer) SetAvailable(up bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = !up
}

// HoldInitialize makes each initialize request that FailInitialize does not
// fail block until its client gives up, so a retry after the failed first
// connect never ends while the server runs.
func (s *MCPServer) HoldInitialize() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.holdInit = true
}

// FailInitialize makes the next n initialize requests fail with HTTP 503.
func (s *MCPServer) FailInitialize(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failInit = n
}

// UseSSE answers each request as a text/event-stream instead of JSON.
func (s *MCPServer) UseSSE() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sse = true
}

// RequireAuthorization rejects a request whose Authorization header is not v.
func (s *MCPServer) RequireAuthorization(v string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wantAuth = v
}

// Release lets the gated call with this id, now or later, answer.
func (s *MCPServer) Release(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.gateLocked(id)
	select {
	case <-g:
	default:
		close(g)
	}
}

// MaxHeld is the most gated calls that waited at the server at the same time.
func (s *MCPServer) MaxHeld() int { return int(s.peak.Load()) }

// AwaitHeld waits until n gated calls wait at the server at the same time.
func (s *MCPServer) AwaitHeld(n int, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	for s.inflight.Load() < int64(n) {
		select {
		case <-s.held:
		case <-t.C:
			return false
		}
	}
	return true
}

// AwaitAbandoned waits until n more gated calls ended their request before a release.
func (s *MCPServer) AwaitAbandoned(n int, d time.Duration) bool {
	return awaitSignals(s.abandoned, n, d)
}

func awaitSignals(c <-chan struct{}, n int, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	for ; n > 0; n-- {
		select {
		case <-c:
		case <-t.C:
			return false
		}
	}
	return true
}

func (s *MCPServer) gateLocked(id string) chan struct{} {
	g, ok := s.gates[id]
	if !ok {
		g = make(chan struct{})
		s.gates[id] = g
	}
	return g
}

// hold blocks a gated tools/call until its release. It returns false when the
// request ends first.
func (s *MCPServer) hold(ctx context.Context, params json.RawMessage) bool {
	var p struct {
		Name      string `json:"name"`
		Arguments struct {
			ID string `json:"id"`
		} `json:"arguments"`
	}
	if json.Unmarshal(params, &p) != nil || !slices.ContainsFunc(s.h.tools(), func(t MCPTool) bool { return t.Name == p.Name && t.Gated }) {
		return true
	}
	s.mu.Lock()
	g := s.gateLocked(p.Arguments.ID)
	s.mu.Unlock()
	n := s.inflight.Add(1)
	for p := s.peak.Load(); n > p && !s.peak.CompareAndSwap(p, n); p = s.peak.Load() {
	}
	defer s.inflight.Add(-1)
	s.held <- struct{}{}
	select {
	case <-g:
		return true
	case <-ctx.Done():
		s.abandoned <- struct{}{}
		return false
	}
}

// SetTools replaces the tools that the server serves. It tells no client; NotifyToolsChanged does.
func (s *MCPServer) SetTools(tools []MCPTool) {
	s.h.mu.Lock()
	defer s.h.mu.Unlock()
	s.h.spec.Tools = slices.Clone(tools)
}

// NotifyToolsChanged makes the answer to the next tools/call carry a notifications/tools/list_changed
// message, in the event stream of that answer. It has an effect after UseSSE only.
func (s *MCPServer) NotifyToolsChanged() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notify = true
}

// Initializes returns the number of initialize requests that the server answered.
func (s *MCPServer) Initializes() int {
	s.h.mu.Lock()
	defer s.h.mu.Unlock()
	return s.h.inits
}

// Calls returns every tools/call and resources/read served, in order. A gated
// call counts when its release lets it run, so release order is the order here.
func (s *MCPServer) Calls() []MCPCall {
	s.h.mu.Lock()
	defer s.h.mu.Unlock()
	return append([]MCPCall(nil), s.h.calls...)
}

func (s *MCPServer) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req mcpRequest
	_ = json.Unmarshal(body, &req)
	if status, msg := s.reject(r, req.Method); status != 0 {
		http.Error(w, msg, status)
		return
	}
	if req.Method == "initialize" && s.holdsInitialize() {
		<-r.Context().Done()
		return
	}
	if req.Method == "tools/call" && !s.hold(r.Context(), req.Params) {
		return
	}
	if req.Method == "" && strings.Contains(string(req.ID), "roots-1") {
		var reply struct {
			Result json.RawMessage `json:"result"`
		}
		_ = json.Unmarshal(body, &reply)
		s.rootsReply <- reply.Result
		w.WriteHeader(http.StatusAccepted)
		return
	}
	s.mu.Lock()
	if s.sse && req.Method == "tools/call" {
		w.Header().Set("Content-Type", "text/event-stream")
		s.stream, s.streamCtx = w, r.Context()
	}
	s.mu.Unlock()
	resp := s.h.handle(body, r.Header.Get("Authorization"), r.Header.Get(mcp.HarnessSessionIDHeader))
	if req.Method == "initialize" {
		w.Header().Set("Mcp-Session-Id", mcpSessionID)
	}
	if resp == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	s.mu.Lock()
	sse, notify := s.sse, s.notify && req.Method == "tools/call"
	if notify {
		s.notify = false
	}
	s.mu.Unlock()
	if sse {
		w.Header().Set("Content-Type", "text/event-stream")
		if notify {
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", `{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`)
		}
		_, _ = io.WriteString(w, "event: message\ndata: ")
		_, _ = w.Write(resp)
		_, _ = io.WriteString(w, "\n\n")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(resp)
}

func (s *MCPServer) holdsInitialize() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.holdInit
}

// reject returns the HTTP status and message that refuse a request, or a
// zero status when the request is served.
func (s *MCPServer) reject(r *http.Request, method string) (int, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return http.StatusServiceUnavailable, "harnesstest: server unavailable"
	}
	if s.wantAuth != "" && r.Header.Get("Authorization") != s.wantAuth {
		return http.StatusUnauthorized, "harnesstest: bad authorization"
	}
	if !acceptsMCPResponses(r.Header.Get("Accept")) {
		return http.StatusNotAcceptable, "harnesstest: Accept must name application/json and text/event-stream"
	}
	if method == "initialize" {
		if s.failInit > 0 {
			s.failInit--
			return http.StatusServiceUnavailable, "harnesstest: initialize unavailable"
		}
		s.ready = false
		return 0, ""
	}
	if r.Header.Get("Mcp-Session-Id") != mcpSessionID {
		return http.StatusBadRequest, "harnesstest: missing Mcp-Session-Id"
	}
	if r.Header.Get("Mcp-Protocol-Version") != mcp.LatestProtocolVersion {
		return http.StatusBadRequest, "harnesstest: missing Mcp-Protocol-Version"
	}
	if method == "notifications/initialized" {
		s.ready = true
	} else if !s.ready {
		return http.StatusBadRequest, "harnesstest: request before notifications/initialized"
	}
	return 0, ""
}

func acceptsMCPResponses(accept string) bool {
	return strings.Contains(accept, "application/json") && strings.Contains(accept, "text/event-stream")
}

// rootURIs lists the uri of each root in a roots/list result, one for each line.
func rootURIs(result json.RawMessage) string {
	var res struct {
		Roots []struct {
			URI string `json:"uri"`
		} `json:"roots"`
	}
	_ = json.Unmarshal(result, &res)
	uris := make([]string, 0, len(res.Roots))
	for _, r := range res.Roots {
		uris = append(uris, r.URI)
	}
	return strings.Join(uris, "\n")
}

// askRoots sends roots/list in the event stream of the tools/call that runs and waits for the POSTed answer.
func (s *MCPServer) askRoots() (string, error) {
	s.mu.Lock()
	w, ctx := s.stream, s.streamCtx
	s.mu.Unlock()
	if w == nil {
		return "", fmt.Errorf("no event stream")
	}
	_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", `{"jsonrpc":"2.0","id":"roots-1","method":"roots/list"}`)
	w.(http.Flusher).Flush()
	select {
	case res := <-s.rootsReply:
		return rootURIs(res), nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}
