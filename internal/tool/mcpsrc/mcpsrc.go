// Package mcpsrc gives the tools of the configured MCP servers to each
// model call.
package mcpsrc

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.majorcontext.com/harness/config"
	"go.majorcontext.com/harness/internal/mcp"
	"go.majorcontext.com/harness/internal/toolresult"
	"go.majorcontext.com/harness/internal/turn"
	"go.majorcontext.com/harness/protocol"
)

// ToolName names the mcp tool.
const ToolName = "mcp"

const (
	prefix         = "mcp__"
	controlName    = ToolName
	listName       = "list_mcp_resources"
	readName       = "read_mcp_resource"
	loadName       = "load_mcp_skill"
	connectTimeout = 15 * time.Second
	// requestMargin keeps the request bound of the client after the tool
	// limit, so the limit ends a tool call first.
	requestMargin = time.Second
	requestBound  = 30 * time.Second
)

// budgetLine is the prompt line for the eager tools that the schema budget deferred.
const budgetLine = "Some of these tools are deferred because the schemas of the MCP tools passed mcp_schema_bytes (%d)."

// schemaBytes is the size of a tool in a request: its name, description, and input schema.
func schemaBytes(s protocol.ToolSpec) int {
	return len(s.Name) + len(s.Description) + len(s.InputSchema)
}

func positive(n, def int) int {
	if n > 0 {
		return n
	}
	return def
}

// budget hands out schema bytes to the eager tools in order. After the first tool that does not fit, none fits.
type budget struct {
	left int
	over bool
}

func (b *budget) fits(s protocol.ToolSpec) bool {
	n := schemaBytes(s)
	if b.over || n > b.left {
		b.over = true
		return false
	}
	b.left -= n
	return true
}

// Reserved reports whether name belongs to the tools of a Source.
func Reserved(name string) bool {
	return name == controlName || name == listName || name == readName || name == loadName || strings.HasPrefix(name, prefix)
}

// Source connects every configured server on first use and gives the tools
// of the connected servers to each model call. A server that fails retries
// in the background, and a notice in the conversation names it while it is
// down. A server that still answers 401 or 403 after maxRetries failed retries
// stays down until the model asks the mcp tool to connect it.
//
// The servers of a Source are a live set: Set adds, replaces, and removes
// them. One actor goroutine owns every server entry (see actor.go). Every
// other goroutine sends it a message or reads the snapshot that it publishes
// after each change. It gives the tools that its servers list now: the request
// prefix of a session comes from the declaration of the session (see
// internal/session), and a tool that the declaration lacks is deferred.
type Source struct {
	workDir string
	log     *slog.Logger
	parent  *Source
	mode    string
	budget  int
	// responseBytes, resultBytes, and turnCalls are the bounds of config: the bytes of one HTTP response, the bytes of
	// one result for the model, and the MCP tool calls of one turn (zero is no bound).
	responseBytes, resultBytes, turnCalls int
	// holdRetries stops the background retries; a session Source takes its parent's value.
	holdRetries bool
	// session is true for the Source of one session. Its servers never hold a model call.
	session bool
	// awaitFirst makes a turn of a session wait for its first connect.
	awaitFirst bool
	// authFailed is the callback of a session Source; nil is none. authCalls counts its running calls, and
	// authClosed stops new ones once Close starts; authMu guards both.
	authFailed func(server string, status int)
	authMu     sync.Mutex
	authClosed bool
	authCalls  sync.WaitGroup
	// detach runs the close of the clients when a Source closes; nil closes them before Close returns.
	detach func(func())
	// httpClient is the client of the HTTP servers; nil is the default client. A test sets it.
	httpClient *http.Client

	ctx       context.Context
	cancel    context.CancelFunc
	inbox     chan msg
	quit      chan struct{}
	done      chan struct{}
	ready     chan struct{}
	snap      atomic.Pointer[snapshot]
	held      held
	workers   sync.WaitGroup
	startOnce sync.Once
	closeOnce sync.Once
}

// memory is what the runtime keeps of a server name, also after the server goes. It is replaced, never changed in
// place.
type memory struct {
	loading         string
	sessionIDHeader bool
	// up is true once the server connected, so that a server that goes is named as removed.
	up bool
	// gen counts the adds of the name, so that a server that is added again is a new one.
	gen uint64
}

type server struct {
	client *mcp.Client
	tools  []mcp.Tool
	index  map[string]bool
	limit  time.Duration
	// skills are the valid entries of skills/list; skillsErr names the entries that it left out.
	skills    []mcp.Skill
	skillsErr error
}

func newServer(c *mcp.Client, tools []mcp.Tool, limit time.Duration) *server {
	sv := &server{client: c, tools: tools, index: make(map[string]bool, len(tools)), limit: limit}
	for _, t := range tools {
		sv.index[t.Name] = true
	}
	return sv
}

func (s *server) up() bool { return s != nil && s.client != nil }

// toolList returns the tools that s lists, in name order. A server that is not connected has none.
func (s *server) toolList() []mcp.Tool {
	if !s.up() {
		return nil
	}
	return s.tools
}

// clientOf returns the client of s, or nil.
func (s *server) clientOf() *mcp.Client {
	if s == nil {
		return nil
	}
	return s.client
}

func (s *server) resources() bool { return s.up() && s.client.ServerCapabilities().Resources != nil }

func (s *server) has(tool string) bool { return s.up() && s.index[tool] }

func (s *server) servesSkills() bool {
	return s.resources() && servesSkills(s.client)
}

func servesSkills(c *mcp.Client) bool {
	ok, _ := c.ServerCapabilities().SkillsSupport()
	return ok
}

// New returns the Source of cfg.MCPServers. It dials nothing. A nil log is slog.Default(). Every client offers
// workDir as its root; an empty workDir offers none. Close ends its goroutine.
func New(cfg config.Config, workDir string, log *slog.Logger, opts ...Option) *Source {
	return build(cfg, nil, cfg.MCPServers, workDir, log, opts)
}

// NewSession returns the Source of one session: the servers in specs beside the servers of parent, which
// may be nil. It connects only the servers in specs, and Close stops only them. It dials nothing. A name
// in specs must not be a name of parent. authFailed, when set, runs on its own goroutine for each 401 or 403 of
// a server in specs; Close waits for the calls in flight, so authFailed must not call Close.
func NewSession(cfg config.Config, parent *Source, specs map[string]config.MCPServerSpec, workDir string, log *slog.Logger, authFailed func(server string, status int), opts ...Option) *Source {
	s := build(cfg, parent, specs, workDir, log, opts)
	s.authFailed, s.session = authFailed, true
	return s
}

func build(cfg config.Config, parent *Source, specs map[string]config.MCPServerSpec, workDir string, log *slog.Logger, opts []Option) *Source {
	s := &Source{workDir: workDir, log: cmp.Or(log, slog.Default()), parent: parent, mode: cfg.MCPToolLoading,
		budget: positive(cfg.MCPSchemaBytes, config.Defaults().MCPSchemaBytes), turnCalls: cfg.MCPTurnCalls,
		responseBytes: positive(cfg.MCPResponseBytes, config.Defaults().MCPResponseBytes),
		resultBytes:   positive(cfg.MCPResultBytes, config.Defaults().MCPResultBytes),
		inbox:         make(chan msg), quit: make(chan struct{}), done: make(chan struct{}), ready: make(chan struct{})}
	if parent != nil {
		s.holdRetries, s.awaitFirst = parent.holdRetries, parent.awaitFirst
	}
	for _, o := range opts {
		o(s)
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	a := newActor(s)
	for name, spec := range specs {
		a.add(name, spec)
	}
	a.publish()
	go a.run()
	return s
}

// dial connects to the server of spec and reads its tools. changed receives the client when the server says that
// its tool list changed.
func dial(ctx context.Context, spec config.MCPServerSpec, root string, hc *http.Client, responseBytes int, changed func(*mcp.Client), discard func(*mcp.Client)) (*server, error) {
	if err := ctx.Err(); err != nil {
		return nil, context.Cause(ctx)
	}
	var tr mcp.Transport = &mcp.HTTPTransport{Endpoint: spec.URL, Headers: spec.Headers, Client: cmp.Or(spec.HTTPClient, hc), MaxResponseBytes: int64(responseBytes)}
	if len(spec.Command) > 0 {
		tr = &mcp.StdioTransport{Command: spec.Command, Env: spec.Env, Dir: spec.Dir}
	}
	var client atomic.Pointer[mcp.Client]
	c, err := mcp.NewClient(tr, mcp.Options{Root: root, RequestTimeout: max(requestBound, spec.ToolTimeout()+requestMargin), OnNotification: func(method string, _ json.RawMessage) {
		if cl := client.Load(); method == mcp.NotificationToolsListChanged && cl != nil {
			if t := cl.ServerCapabilities().Tools; t != nil && t.ListChanged {
				changed(cl)
			}
		}
	}})
	if err != nil {
		return nil, err
	}
	client.Store(c)
	bound := cmp.Or(time.Duration(spec.ConnectTimeoutS)*time.Second, connectTimeout)
	connectCtx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	init, err := c.Initialize(connectCtx)
	var tools []mcp.Tool
	if err == nil && init.Capabilities.Tools != nil {
		tools, err = c.ListAllTools(connectCtx)
	}
	if err != nil {
		discard(c)
		return nil, err
	}
	slices.SortFunc(tools, func(a, b mcp.Tool) int { return strings.Compare(a.Name, b.Name) })
	sv := newServer(c, tools, spec.ToolTimeout())
	if sv.servesSkills() {
		listCtx, stop := context.WithTimeout(ctx, bound)
		defer stop()
		sv.skills, sv.skillsErr = listSkills(listCtx, c)
	}
	return sv, nil
}

// Toolset returns the mcp tool, the resource tools when a connected server
// serves resources, and the tools that the connected servers list now. A tool
// that defers is in Deferred, and the prompt lists it. A deferred tool never
// joins the tools of a model call.
func (s *Source) Toolset(ctx context.Context, history []protocol.LogMessage, allowed []string, model string) turn.Toolset {
	return s.toolset(ctx, allowed, nil)
}

// Late is a plugin tool of the live set that the declaration of a session lacks.
type Late struct {
	Plugin string
	Tool   turn.Tool
}

// Plugins gives the plugin tools that the mcp tool runs for a session.
type Plugins interface {
	// Present reports whether the live set has a config plugin.
	Present() bool
	// Late returns the live tools that allowed keeps and has refuses, in name order. has nil: none.
	Late(allowed []string, has func(string) bool) []Late
}

// With returns s as a turn.Source that also defers the late tools of pl and runs them with the mcp tool.
func (s *Source) With(pl Plugins) turn.Source { return withPlugins{s, pl} }

type withPlugins struct {
	s  *Source
	pl Plugins
}

func (w withPlugins) Toolset(ctx context.Context, history []protocol.LogMessage, allowed []string, _ string) turn.Toolset {
	return w.s.toolset(ctx, allowed, w.pl)
}

func (s *Source) toolset(ctx context.Context, allowed []string, pl Plugins) turn.Toolset {
	if !s.turnReady(ctx) {
		return turn.Toolset{}
	}
	v := s.view()
	ok := func(name string) bool { return protocol.ToolAllowed(allowed, name) }
	if len(v.names) == 0 && (pl == nil || !pl.Present()) {
		if !ok(controlName) {
			return turn.Toolset{}
		}
		return turn.Toolset{Deferred: []turn.Tool{control{s: s, loaded: map[string]bool{}, v: v, ok: ok}}}
	}
	autoDefer := v.bytes(ok) > s.budget
	fill := budget{left: s.budget}
	ctl := control{s: s, loaded: map[string]bool{}, v: v, ok: ok}
	if pl != nil {
		ctl.late = func(has func(string) bool) []Late { return pl.Late(allowed, has) }
	}
	var ts turn.Toolset
	var listed []remote
	cutAny := false
	for _, name := range slices.Sorted(maps.Keys(v.mem)) {
		m := v.mem[name]
		for _, r := range v.remotes(name, ok) {
			cut := m.loading == "eager" && !fill.fits(r.spec)
			cutAny = cutAny || cut
			ctl.all = append(ctl.all, r)
			if m.loading == "lazy" || m.loading == "auto" && autoDefer || cut {
				ts.Deferred = append(ts.Deferred, r)
				listed = append(listed, r)
				continue
			}
			ctl.loaded[r.spec.Name] = true
			ts.Tools = append(ts.Tools, r)
		}
	}
	var head []turn.Tool
	if ok(controlName) {
		head = append(head, ctl)
	}
	if v.resources() {
		head = append(head, slices.DeleteFunc([]turn.Tool{lister{s}, reader{s}}, func(t turn.Tool) bool { return !ok(t.Spec().Name) })...)
	}
	if v.skills() && ok(loadName) {
		head = append(head, loader{s})
	}
	ts.Tools = append(head, ts.Tools...)
	ts.MCPInstructions = v.perServer()
	ts.Resolver = toolResolver{s: s, ok: ok}
	cat := catalog(listed)
	if cutAny {
		cat += "\n\n" + fmt.Sprintf(budgetLine, s.budget)
	}
	ts.Prompt = strings.Join(slices.DeleteFunc([]string{v.instructions(ok), cat}, func(p string) bool { return p == "" }), "\n\n")
	ts.Notices = []turn.Notice{{Kind: noticeKind, Text: v.unavailable(), Cleared: v.cleared()}, {Kind: loadingKind, Text: v.loading(), Transient: true}, {Kind: addedKind, Text: v.added(ok, nil, nil, nil, nil), Declared: true}}
	ts.Gone = v.gone()
	return ts
}

type toolResolver struct {
	s  *Source
	ok func(string) bool
}

func (r toolResolver) ResolveTool(ctx context.Context, name string) turn.Tool {
	server, _, valid := remoteName(name)
	if !valid || !r.ok(name) {
		return nil
	}
	owner := r.s.owner(server)
	if owner == nil {
		return nil
	}
	if owner.loading(server) {
		return loadingTool{r: r, server: server, name: name}
	}
	// The tools of a model call can be older than the live list: a backend that owns the loop keeps one
	// Toolset for its whole run, and a select in the same model call can read a new list.
	if t := r.live(name); t != nil {
		return *t
	}
	if !r.s.refresh(ctx, server) {
		return nil
	}
	if t := r.live(name); t != nil {
		return *t
	}
	return nil
}

// live returns the tool that its server lists now, or nil.
func (r toolResolver) live(name string) *remote {
	for _, tool := range r.s.view().liveAll(r.ok) {
		if tool.spec.Name == name {
			return &tool
		}
	}
	return nil
}

// remoteName splits a namespaced MCP tool name.
func remoteName(name string) (string, string, bool) {
	if !strings.HasPrefix(name, prefix) {
		return "", "", false
	}
	server, tool, ok := strings.Cut(strings.TrimPrefix(name, prefix), "__")
	return server, tool, ok && server != "" && tool != ""
}

// liveAll returns the tools that their servers list now and ok allows.
func (v view) liveAll(ok func(string) bool) []remote {
	var out []remote
	for _, name := range slices.Sorted(maps.Keys(v.mem)) {
		out = append(out, v.remotes(name, ok)...)
	}
	return out
}

// bytes sums the schema bytes of the live tools that ok allows, for the servers that are not lazy.
func (v view) bytes(ok func(string) bool) int {
	n := 0
	for name, m := range v.mem {
		if m.loading == "lazy" {
			continue
		}
		for _, r := range v.remotes(name, ok) {
			n += schemaBytes(r.spec)
		}
	}
	return n
}

// remotes returns the tools that the server name lists now and ok allows, sorted.
func (v view) remotes(name string, ok func(string) bool) []remote {
	var out []remote
	for _, t := range v.live[name].toolList() {
		spec := protocol.ToolSpec{Name: prefix + name + "__" + t.Name, Description: t.Description, InputSchema: t.InputSchema, ReadOnly: readOnlyHint(t.Annotations)}
		if ok(spec.Name) {
			out = append(out, remote{src: v.src, server: name, name: t.Name, spec: spec})
		}
	}
	return out
}

// remote is one tool of a server. A call reads the current snapshot of its server first, and answers no such tool
// available when the server is gone or does not list the tool now, also when the tool was listed when the model
// call began.
type remote struct {
	src          *Source
	server, name string
	spec         protocol.ToolSpec
}

func (r remote) Spec() protocol.ToolSpec { return r.spec }

func (r remote) Run(ctx context.Context, call protocol.ToolCall) (protocol.ToolResult, error) {
	sv, life := r.src.serverNow(r.server)
	if !sv.has(r.name) && sv.up() && r.src.refresh(ctx, r.server) {
		sv, life = r.src.serverNow(r.server)
	}
	if !sv.has(r.name) {
		return protocol.ToolResult{Text: "no such tool available: " + call.Name, IsError: true}, nil
	}
	if r.src.overTurnLimit(ctx) {
		return protocol.ToolResult{Text: fmt.Sprintf("mcp: this turn reached the limit of %d MCP tool calls", r.src.turnCalls), IsError: true}, nil
	}
	var in any
	if len(call.Arguments) > 0 {
		if err := json.Unmarshal(call.Arguments, &in); err != nil {
			return protocol.ToolResult{}, fmt.Errorf("mcp: invalid arguments for %s: %w", call.Name, err)
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(life, cancel)()
	return toolresult.Limit(ctx, call.Name, sv.limit, func(ctx context.Context) (protocol.ToolResult, error) {
		ctx = mcp.WithCallID(r.src.sessionHeader(ctx, r.server), call.ID)
		res, err := sv.client.CallTool(ctx, r.name, in)
		if err != nil {
			if life.Err() != nil {
				return protocol.ToolResult{}, fmt.Errorf("mcp: server %q: call failed: server removed", r.server)
			}
			return protocol.ToolResult{}, r.src.hide(r.server, err)
		}
		text, blobs := r.src.bound(render(res.Content))
		return protocol.ToolResult{Text: text, IsError: res.IsError, Blobs: blobs}, nil
	})
}

// callError is a failed call that tells the model the server, and the HTTP status or the JSON-RPC code when there is
// one. It never holds the text of the cause: a remote error message or an endpoint URL can carry a secret. Unwrap
// gives the cause to errors.As.
type callError struct {
	server string
	why    string
	cause  error
}

func (e *callError) Error() string {
	return fmt.Sprintf("mcp: server %q: call failed: %s", e.server, e.why)
}
func (e *callError) Unwrap() error { return e.cause }

// hide replaces every error of a call with a callError. It reports a 401 or 403 of a session server.
func (s *Source) hide(server string, err error) error {
	s.reportAuth(server, err)
	why := reason(err)
	var he *mcp.HTTPStatusError
	var rpc *mcp.RPCError
	switch {
	case errors.As(err, &he):
		why = fmt.Sprintf("http status %d", he.Status)
	case errors.As(err, &rpc):
		why = fmt.Sprintf("rpc error %d", rpc.Code)
	}
	return &callError{server: server, why: why, cause: err}
}

// reportAuth calls the auth callback for a 401 or 403 of a session server. It runs off the caller, which may
// be the actor.
func (s *Source) reportAuth(server string, err error) {
	status := refusedStatus(err)
	if s.authFailed == nil || status == 0 || s.parent.owner(server) != nil {
		return
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if s.authClosed {
		return
	}
	s.authCalls.Go(func() { s.authFailed(server, status) })
}

// refusedStatus returns the 401 or 403 that err carries, or 0.
func refusedStatus(err error) int {
	var he *mcp.HTTPStatusError
	if errors.As(err, &he) && (he.Status == http.StatusUnauthorized || he.Status == http.StatusForbidden) {
		return he.Status
	}
	return 0
}

// reason classifies a connect or transport error without its text.
func reason(err error) string {
	var oe *net.OpError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	case errors.Is(err, mcp.ErrRedirectRefused):
		return "redirect refused"
	case errors.Is(err, mcp.ErrResponseTooLarge):
		return "response too large"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.As(err, &oe):
		return "connection failed"
	}
	return "request failed"
}

// connectReason classifies a failed connect without its text.
func connectReason(err error) string {
	var oe *net.OpError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "initialize timed out"
	case errors.Is(err, context.Canceled):
		return "initialize cancelled"
	case errors.Is(err, mcp.ErrRedirectRefused):
		return "redirect refused"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.As(err, &oe):
		return "connection failed"
	}
	return "initialize failed"
}

// logAttrs returns the log fields of a failed call: the reason, and the HTTP status or the JSON-RPC code when err
// has one. It never holds the text of err.
func logAttrs(why string, err error) []any {
	attrs := []any{"reason", why}
	var he *mcp.HTTPStatusError
	var rpc *mcp.RPCError
	switch {
	case errors.As(err, &he):
		attrs = append(attrs, "status", he.Status)
	case errors.As(err, &rpc):
		attrs = append(attrs, "rpc_code", rpc.Code)
	}
	return attrs
}

// render splits content into text and blobs. Image and audio content and a
// resource blob become blobs for the model. A payload that is not base64, or
// has no bytes, becomes one line that names its type.
func render(content []mcp.Content) (string, []protocol.Blob) {
	var lines []string
	var blobs []protocol.Blob
	add := func(what, data, mime string) {
		if b, err := base64.StdEncoding.DecodeString(data); err == nil && len(b) > 0 {
			blobs = append(blobs, protocol.Blob{MediaType: mime, Data: b})
			return
		}
		lines = append(lines, binary(what, data, mime))
	}
	for _, c := range content {
		switch {
		case c.Type == mcp.ContentTypeImage, c.Type == mcp.ContentTypeAudio:
			add(c.Type+" content", c.Data, c.MimeType)
		case c.Type == mcp.ContentTypeResourceLink:
			lines = append(lines, fmt.Sprintf("resource: %s (%s)", c.URI, c.Name))
		case c.Type == mcp.ContentTypeResource && c.Resource != nil && c.Resource.Text != "":
			lines = append(lines, c.Resource.Text)
		case c.Type == mcp.ContentTypeResource && c.Resource != nil && c.Resource.Blob != "":
			add("binary resource: "+c.Resource.URI, c.Resource.Blob, c.Resource.MimeType)
		case c.Type == mcp.ContentTypeResource:
		case c.Text != "":
			lines = append(lines, c.Text)
		}
	}
	return strings.Join(lines, "\n"), blobs
}

func binary(what, data, mime string) string {
	b, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return fmt.Sprintf("[%s, malformed base64, %s]", what, cmp.Or(mime, "application/octet-stream"))
	}
	return binaryOf(what, len(b), mime)
}

func binaryOf(what string, n int, mime string) string {
	return fmt.Sprintf("[%s, %d bytes, %s]", what, n, cmp.Or(mime, "application/octet-stream"))
}

// readOnlyHint reports whether the annotations of an MCP tool set readOnlyHint.
func readOnlyHint(annotations json.RawMessage) bool {
	var a struct {
		ReadOnlyHint bool `json:"readOnlyHint"`
	}
	return json.Unmarshal(annotations, &a) == nil && a.ReadOnlyHint
}
