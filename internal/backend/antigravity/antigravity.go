// Package antigravity delegates each turn to the Antigravity CLI, which runs
// unmodified as an Agent Client Protocol agent. The CLI keeps its own tools
// and gets the other harness tools through MCP.
package antigravity

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.majorcontext.com/harness/config"
	"go.majorcontext.com/harness/internal/backend/external"
	"go.majorcontext.com/harness/internal/modelref"
	"go.majorcontext.com/harness/internal/turn"
	"go.majorcontext.com/harness/protocol"
)

// stateKey names the backend state of the external session.
const stateKey = "antigravity"

// grace bounds the wait for the CLI after a cancel, and for its exit.
const grace = 5 * time.Second

// ErrUnsupported marks a turn that needs what the Antigravity CLI does not do.
var ErrUnsupported = errors.New("antigravity: not supported by the Antigravity CLI")

// native names the harness tools that the CLI has under a tool of its own.
// The endpoint leaves them out, so the model sees one tool for each action.
var native = []string{"bash", "read_file", "write_file", "edit_file", "glob", "grep", "ls"}

// Backend is a turn.Backend over one antigravity-cli provider entry.
type Backend struct {
	p       config.Provider
	system  string
	workDir string
	// eager loads the schema of every harness tool at the session start.
	eager bool
}

// New returns the Backend of provider entry p, which adds the entries of
// system to the system prompt of the CLI. The CLI runs in workDir, or in the
// process directory when workDir is empty. toolLoading is mcp_tool_loading.
func New(p config.Provider, system []string, workDir, toolLoading string) *Backend {
	return &Backend{p: p, system: strings.Join(system, "\n\n"), workDir: workDir, eager: toolLoading == "eager"}
}

// Capabilities reports that the CLI runs the loop with tools of its own, owns
// its context, and takes steer input. The CLI reports the window in the turn.
func (b *Backend) Capabilities(string) turn.Capabilities {
	return turn.Capabilities{OwnsLoop: true, OwnsContext: true, Steering: true, OwnTools: true,
		Efforts: []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}}
}

// Run runs one turn of the CLI on the external session in the saved state.
func (b *Backend) Run(ctx context.Context, req turn.Request, out turn.Sink) error {
	if err := supported(req); err != nil {
		return err
	}
	snap, err := out.State(stateKey)
	if err != nil {
		return err
	}
	saved, err := external.MirrorOf(snap.Head, nil)
	if err != nil {
		return err
	}
	cmd := b.command()
	r := &run{out: out, turnID: req.TurnID, saved: saved, prompts: map[int]time.Time{}, calls: map[string]*call{}, ended: map[string]bool{},
		matches: make(chan match), askedCh: make(chan string, 1)}
	r.read = func(key string) ([]byte, error) { return req.Blob(ctx, key) }
	defer r.cleanup()
	if err := r.serveTools(ctx, req, b.eager); err != nil {
		return err
	}
	if r.proc, err = external.Start(cmd, grace); err != nil {
		return fmt.Errorf("antigravity: start %s: %w", cmd.Path, err)
	}
	return b.loginError(r.finish(ctx, b.drive(ctx, req, r)))
}

// supported refuses a turn that the CLI would run without a limit that the
// session states.
func supported(req turn.Request) error {
	switch {
	case req.OneShot:
		return fmt.Errorf("%w: a model call outside a session; name a model of another provider for it", ErrUnsupported)
	case req.AllowedTools != nil:
		return fmt.Errorf("%w: a list of allowed tools, because the CLI keeps its own tools", ErrUnsupported)
	case req.MaxSteps > 0:
		return fmt.Errorf("%w: max_steps, because the CLI takes no cap of model requests", ErrUnsupported)
	}
	return nil
}

func (b *Backend) binary() string { return cmp.Or(b.p.BinaryPath, "agy") }

func (b *Backend) command() *exec.Cmd {
	args := []string{"acp"}
	if b.p.ConfigDir != "" {
		args = append(args, "--gemini-dir", b.p.ConfigDir)
	}
	cmd := exec.Command(b.binary(), append(args, b.p.ExtraArgs...)...) //nolint:gosec // operator config
	cmd.Dir = b.workDir
	return cmd
}

// drive opens the external session and runs the prompt of the turn.
func (b *Backend) drive(ctx context.Context, req turn.Request, r *run) error {
	ref, err := modelref.ParseModelRef(req.Model)
	if err != nil {
		return err
	}
	effort, err := modelref.ParseEffort(req.Settings.Effort)
	if err != nil {
		return err
	}
	if r.workDir, err = filepath.Abs(cmp.Or(b.workDir, ".")); err != nil {
		return err
	}
	if _, err := r.request(ctx, "initialize", initializeParams{ProtocolVersion: protocolVersion, ClientInfo: clientInfo{Name: "harness", Version: "1"}}); err != nil {
		return err
	}
	options, err := b.open(ctx, req, r)
	if err != nil {
		return err
	}
	if err := r.configure(ctx, options, ref.Model, effort); err != nil {
		return err
	}
	return r.drive(ctx, req)
}

// open resumes the saved session, or starts a new one. When the CLI holds no
// data of the saved session, the new one reads the history of the session
// through the history tool, as after a switch from another model.
func (b *Backend) open(ctx context.Context, req turn.Request, r *run) ([]configOption, error) {
	params := func() sessionParams {
		p := sessionParams{SessionID: r.saved.SessionID, Cwd: r.workDir, MCPServers: r.servers(req)}
		system := b.systemPrompt(req)
		p.Meta.Antigravity.SystemPrompt.Append = system
		if req.Sent != nil {
			req.Sent(system)
		}
		return p
	}
	if id := r.saved.SessionID; id != "" {
		res, err := r.request(ctx, "session/resume", params())
		if !lost(err, id) {
			r.continues = r.saved.Turn == req.TurnID
			return res.ConfigOptions, err
		}
		r.saved, req.Foreign = external.Mirror{}, true
	}
	res, err := r.request(ctx, "session/new", params())
	if err != nil {
		return nil, err
	}
	r.saved.SessionID = res.SessionID
	return res.ConfigOptions, r.save()
}

// lost reports that err says that the CLI holds no session id.
func lost(err error, id string) bool {
	e, ok := errors.AsType[*rpcError](err)
	return ok && (e.Code == codeNotFound || strings.HasPrefix(e.Message, "Failed to read session "+id))
}

// systemPrompt returns the text that the run adds to the system prompt of the
// CLI: the harness tools, the entries of append_system_prompt, the skill segment
// of the session, and the history directive of a session that another model began.
func (b *Backend) systemPrompt(req turn.Request) string {
	system, skills := b.system, req.Skills
	if req.SystemOverride {
		system, skills = strings.Join(req.SystemBlocks, "\n\n"), ""
	}
	segs := []string{toolNotes(req.Tools), system, skills}
	if req.Foreign {
		segs = append(segs, external.HistoryDirective)
	}
	return strings.Join(slices.DeleteFunc(segs, func(s string) bool { return s == "" }), "\n\n")
}

// toolNotes tells the CLI which harness tool replaces a way of its own that
// this session does not serve.
func toolNotes(tools []protocol.ToolSpec) string {
	offers := func(name string) bool {
		return slices.ContainsFunc(tools, func(t protocol.ToolSpec) bool { return t.Name == name })
	}
	notes := []string{"The MCP server " + external.ToolServer + " adds tools to your own tools."}
	if offers(turn.AskTool) {
		notes = append(notes, "To ask the user a question, call its tool "+turn.AskTool+" and never your tool ask_question: the user can answer only the first.")
	}
	if offers("process") {
		notes = append(notes, "Start a server, a watch build, or any command that must outlive your reply with its tool process, because you exit after each reply.")
	}
	return strings.Join(notes, " ")
}

// LoginRequiredError says that the Antigravity CLI is not logged in. A retry cannot resolve it.
type LoginRequiredError struct{ Command string }

func (e *LoginRequiredError) Error() string {
	return "not logged in to Antigravity; run `" + e.Command + "`"
}

// Permanent marks the error: the turn is not sent again.
func (*LoginRequiredError) Permanent() bool { return true }

// LoginRequired marks the error for the turn: only a new login resolves it.
func (*LoginRequiredError) LoginRequired() bool { return true }

// loginError turns the refusal of a CLI with no login into LoginRequiredError.
func (b *Backend) loginError(err error) error {
	if e, ok := errors.AsType[*rpcError](err); !ok || e.Code != codeAuthRequired {
		return err
	}
	command := b.binary() + " acp --login"
	if b.p.ConfigDir != "" {
		command += " --gemini-dir " + b.p.ConfigDir
	}
	return &LoginRequiredError{Command: command}
}

// alwaysLoad is the _meta of a tools/list entry that makes the CLI load the
// schema of the tool at the session start.
var alwaysLoad = json.RawMessage(`{"antigravity/alwaysLoad":true}`)
