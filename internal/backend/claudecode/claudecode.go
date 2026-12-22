// Package claudecode delegates each turn to the Claude Code CLI. One turn
// is one --resume run of the CLI over stream-json. The CLI runs the harness
// tools through MCP and compacts its own context.
package claudecode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.majorcontext.com/harness/protocol"

	"go.majorcontext.com/harness/config"
	"go.majorcontext.com/harness/internal/backend/external"
	"go.majorcontext.com/harness/internal/mcp"
	"go.majorcontext.com/harness/internal/modelmeta"
	"go.majorcontext.com/harness/internal/modelref"
	"go.majorcontext.com/harness/internal/turn"
)

// oneShotSettings keeps the CLI settings of the user that route the call, such as env
// and apiKeyHelper, and turns off the hooks and every CLAUDE.md file.
const oneShotSettings = `{"disableAllHooks":true,"claudeMdExcludes":["**/*.md"]}`

// stateKey names the backend state of the external session.
const stateKey = "claude-code"

// toolNames tells the CLI that its tools are the Harness tools. The CLI reads
// instructions written for its own tools.
const toolNames = "Your tools are the Harness tools. Where instructions name Read, Write, Edit, " +
	"MultiEdit, Bash, Glob, Grep, LS, or Task, use read_file, write_file, edit_file, bash, glob, grep, " +
	"ls, or task. Where they name BashOutput, KillShell, or Bash with run_in_background, use process. "

const readSkillDoc = " To use a skill, read its SKILL.md file with read_file."

const readSkillDocLoad = " To use a skill, read its SKILL.md file with read_file, or with load_skill when its line says so."

// toolNamesOf returns the tool-name segment for the tools that the turn offers:
// WebFetch maps to web_fetch only when the turn offers that tool, and WebSearch
// is among the absent tools unless the turn offers the search. The skill
// sentence names load_skill only when the turn offers that tool.
func toolNamesOf(tools []protocol.ToolSpec, search bool) string {
	fetch := slices.ContainsFunc(tools, func(t protocol.ToolSpec) bool { return t.Name == turn.WebFetchTool })
	absent := []string{"TodoWrite"}
	seg := toolNames
	if fetch {
		seg += "Where they name WebFetch, use web_fetch. "
	} else {
		absent = append(absent, "WebFetch")
	}
	if !search {
		absent = append(absent, "WebSearch")
	}
	absent = append(absent, "Skill")
	doc := readSkillDoc
	if slices.ContainsFunc(tools, func(t protocol.ToolSpec) bool { return t.Name == "load_skill" }) {
		doc = readSkillDocLoad
	}
	return seg + "There is no " + orList(absent) + " tool." + doc
}

// orList joins names as "a, b, or c", or "a or b" for two.
func orList(names []string) string {
	if len(names) == 2 {
		return names[0] + " or " + names[1]
	}
	return strings.Join(names[:len(names)-1], ", ") + ", or " + names[len(names)-1]
}

// grace bounds the wait for the CLI to exit after its result or a signal.
const grace = 5 * time.Second

// ErrToolsNotRestricted reports a CLI whose init frame shows a tool outside the restriction.
var ErrToolsNotRestricted = errors.New("claudecode: the CLI did not apply the tool restriction")

// builtins are the only built-in CLI tools that a run offers. Every tool that
// acts on the machine or the network reaches the CLI as a harness tool, so
// the hooks of the plugins see each call.
var builtins = []string{toolSearchTool}

// toolSearchTool is the CLI tool that loads the schema of a deferred MCP tool.
const toolSearchTool = "ToolSearch"

// cliName returns the name under which the CLI sees the harness tool name: an
// MCP tool keeps its name, and any other tool is a tool of the harness server.
func cliName(name string) string {
	if _, ok := external.MCPServer(name); ok {
		return name
	}
	return external.MCPPrefix + external.ToolServer + "__" + name
}

// alwaysLoad is the _meta of a tools/list entry that makes the CLI load the
// tool upfront when ToolSearch defers the other MCP tools.
var alwaysLoad = json.RawMessage(`{"anthropic/alwaysLoad":true}`)

// upfront are the harness tools that the CLI loads upfront: a model asks in
// its text when ask_user_question is deferred, and a deferred file or shell
// tool costs nearly every turn a ToolSearch request.
var upfront = []string{turn.AskTool, "bash", "read_file", "edit_file", "write_file", "grep", "glob", "ls"}

func toolMeta(name string) json.RawMessage {
	if slices.Contains(upfront, name) {
		return alwaysLoad
	}
	return nil
}

// toolUseMeta is the _meta field of an MCP tool call that holds the CLI tool use ID.
const toolUseMeta = "claudecode/toolUseId"

// disallowed are CLI tools that a box cannot serve: subagents bypass the
// harness child tree, and the loop and cron tools need a process that a
// hibernating box does not keep.
const disallowed = "Agent,Workflow,ScheduleWakeup,CronCreate,CronDelete,CronList"

// Backend is a turn.Backend over one claude-code-cli provider entry.
type Backend struct {
	p       config.Provider
	system  string
	workDir string
	// toolLoading is the mcp_tool_loading mode of the config.
	toolLoading string
	routing     *config.AccountRouting
	getenv      func(string) string
}

// New returns the Backend of provider entry p. The CLI keeps only the last
// --append-system-prompt, so the entries of system join into one value. The
// CLI runs in workDir, or in the process directory when workDir is empty.
// toolLoading is mcp_tool_loading, which sets ENABLE_TOOL_SEARCH of the CLI.
func New(p config.Provider, system []string, workDir string, toolLoading string) *Backend {
	return &Backend{p: p, system: strings.Join(system, "\n\n"), workDir: workDir, toolLoading: toolLoading}
}

// Capabilities reports that the CLI runs the loop with the harness tools,
// owns its context, takes steer input, and reports the model window from metadata.
func (b *Backend) Capabilities(model string) turn.Capabilities {
	var window int
	if ref, err := modelref.ParseModelRef(model); err == nil {
		window, _ = modelmeta.ClaudeCodeContextWindow(ref.Model)
	}
	return turn.Capabilities{OwnsLoop: true, OwnsContext: true, Steering: true, Tools: slices.Clone(builtins),
		ContextWindow: window, Efforts: modelmeta.ClaudeCodeEfforts(), WebSearch: true}
}

// Run runs one turn of the CLI on the external session in the saved state.
// When the CLI holds no transcript of that session, Run runs the same turn
// once more on a new session, which reads the history of the session through
// the history tool, as after a switch from another model.
func (b *Backend) Run(ctx context.Context, req turn.Request, out turn.Sink) error {
	mirror, err := loadMirror(out)
	if err != nil {
		return err
	}
	steer, err := b.run(ctx, req, out, mirror, false)
	if !errors.Is(err, errNoConversation) {
		return err
	}
	req.Foreign = true
	_, err = b.run(ctx, req, out, external.Mirror{}, steer)
	return err
}

// errNoConversation reports a run whose CLI holds no transcript of the session
// that the run resumed. The run recorded nothing.
var errNoConversation = errors.New("claudecode: the CLI has no conversation of the resumed session")

// run runs one CLI process for the turn on the external session of mirror.
// steer reports a steer input that an earlier run of the turn took no action
// on; steered reports one that this run took no action on.
func (b *Backend) run(ctx context.Context, req turn.Request, out turn.Sink, mirror external.Mirror, steer bool) (steered bool, err error) {
	r := &run{out: out, turnID: req.TurnID, mirror: mirror, allowed: restriction(req), steer: steer,
		names: map[string]string{}, unlisted: map[string]string{}, calls: map[string]bool{}, continues: b.resumes(mirror) && mirror.Turn == req.TurnID,
		askedCh: make(chan string, 1), askMsg: map[string]string{}}
	if b.p.Vendor != "" {
		r.account = req.Settings.Accounts[b.p.Vendor]
	}
	defer r.cleanup()
	cmd, err := b.command(ctx, req, r)
	if err != nil {
		return false, err
	}
	if r.proc, err = external.Start(cmd, grace); err != nil {
		return false, fmt.Errorf("claudecode: start %s: %w", cmd.Path, err)
	}
	defer context.AfterFunc(ctx, r.proc.Interrupt)()
	err = r.finish(ctx, r.drive(ctx, req))
	if errors.Is(err, errNoConversation) {
		return r.steer, err
	}
	return r.steer, b.checkLogin(ctx, cmd.Env, err)
}

func loadMirror(out turn.Sink) (external.Mirror, error) {
	snap, err := out.State(stateKey)
	if err != nil {
		return external.Mirror{}, err
	}
	return external.MirrorOf(snap.Head, snap.Entries)
}

// restriction is the set of tools that the CLI may show: ToolSearch, which
// only loads the schema of an MCP tool and touches nothing on the machine,
// WebSearch on a run that offers the search, and each harness tool of req.
// The init frame check keeps a CLI that does not apply it from running.
// req.Tools holds only the allowed harness tools.
func restriction(req turn.Request) map[string]bool {
	allowed := map[string]bool{toolSearchTool: true}
	if req.WebSearch {
		allowed[searchTool] = true
	}
	for _, t := range req.Tools {
		allowed[cliName(t.Name)] = true
	}
	return allowed
}

func (b *Backend) command(ctx context.Context, req turn.Request, r *run) (*exec.Cmd, error) {
	ref, err := modelref.ParseModelRef(req.Model)
	if err != nil {
		return nil, err
	}
	effort, err := modelref.ParseEffort(req.Settings.Effort)
	if err != nil {
		return nil, err
	}
	args := []string{"--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--include-partial-messages", "--thinking-display", "summarized", "--disallowedTools", disallowed}
	tools := slices.DeleteFunc(slices.Sorted(maps.Keys(r.allowed)), func(n string) bool { return strings.HasPrefix(n, external.MCPPrefix) })
	args = append(args, "--tools", strings.Join(tools, ","), "--strict-mcp-config")
	mcpArgs, err := r.mcpArgs(ctx, req)
	if err != nil {
		return nil, err
	}
	args = append(args, allowSearch(mcpArgs, r.allowed[searchTool])...)
	if ref.Model != "" {
		args = append(args, "--model", ref.Model)
	}
	if b.resumes(r.mirror) {
		r.resumed = r.mirror.SessionID
		args = append(args, "--resume", r.resumed)
	}
	if req.OneShot {
		args = append(args, "--no-session-persistence")
	}
	if b.p.PermissionMode != "" {
		args = append(args, "--permission-mode", b.p.PermissionMode)
	}
	if e, ok := effortArg(effort); ok {
		args = append(args, "--effort", e)
	}
	if req.MaxSteps > 0 {
		args = append(args, "--max-turns", strconv.Itoa(req.MaxSteps))
	}
	system := b.systemPrompt(req)
	file, err := r.writeTemp("harness-claude-system-*.txt", []byte(system))
	if err != nil {
		return nil, err
	}
	if req.OneShot {
		args = append(args, "--system-prompt-file", file, "--settings", oneShotSettings)
	} else {
		args = append(args, "--append-system-prompt-file", file)
	}
	if req.Sent != nil {
		req.Sent(system)
	}
	env := append(cliEnviron(), "ENABLE_TOOL_SEARCH="+toolSearchEnv(b.toolLoading), "ENABLE_PROMPT_CACHING_1H=1")
	if account := req.Settings.Accounts[b.p.Vendor]; b.p.Vendor != "" && account != "" {
		if env, err = b.accountEnv(env, account); err != nil {
			return nil, err
		}
	}
	if req.MaxTokens > 0 {
		env = append(env, "CLAUDE_CODE_MAX_OUTPUT_TOKENS="+strconv.Itoa(req.MaxTokens))
	}
	if effort == modelref.EffortOff {
		env = append(env, "CLAUDE_CODE_DISABLE_THINKING=1")
	}
	env = b.p.CLIEnv(env)
	if b.p.SessionMirror && !req.OneShot {
		if err := r.restore(b.p.ConfigDir); err != nil {
			return nil, err
		}
		args = append(args, "--session-mirror")
	}
	cmd := exec.Command(b.p.CLIBinary(), append(args, b.p.ExtraArgs...)...) //nolint:gosec // operator config
	cmd.Env = env
	cmd.Dir = b.workDir
	return cmd, nil
}

// cliEnviron is the environment of the process without the Anthropic credential
// variables, so the CLI always bills its own login.
func cliEnviron() []string {
	return slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "ANTHROPIC_API_KEY=") || strings.HasPrefix(kv, "ANTHROPIC_AUTH_TOKEN=")
	})
}

// systemPrompt returns the --append-system-prompt value of a run: the tool
// names, the entries of append_system_prompt, the skill segment of the
// session, and the history directive of a session that another model began.
// A one-shot call has the instructions of the call alone, and replaces the
// system prompt of the CLI, as it does on the model API.
func (b *Backend) systemPrompt(req turn.Request) string {
	if req.OneShot {
		return req.Instructions
	}
	system, skills := b.system, req.Skills
	if req.SystemOverride {
		system, skills = strings.Join(req.SystemBlocks, "\n\n"), ""
	}
	segs := []string{toolNamesOf(req.Tools, req.WebSearch), system, skills}
	if req.Foreign {
		segs = append(segs, external.HistoryDirective)
	}
	return strings.Join(slices.DeleteFunc(segs, func(s string) bool { return s == "" }), "\n\n")
}

// resumes reports whether a run resumes the external session of m. A
// mirrored session resumes only a saved transcript.
func (b *Backend) resumes(m external.Mirror) bool {
	return m.SessionID != "" && (m.Path != "" || !b.p.SessionMirror)
}

// restore writes the saved transcript into the config directory dir of the
// CLI. The run removes the transcript when it ends, so the session state is
// its one durable copy and the next run reads that copy.
func (r *run) restore(dir string) error {
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	r.dir, r.restored = dir, r.mirror.Path
	return r.mirror.Restore(dir)
}

// toolSearchEnv maps mcp_tool_loading to ENABLE_TOOL_SEARCH: the CLI defers
// the schemas of MCP tools through ToolSearch when the value is "true", or
// when it is "auto" and the schemas exceed a share of the context window.
func toolSearchEnv(mode string) string {
	switch mode {
	case "eager":
		return "false"
	case "lazy":
		return "true"
	}
	return "auto"
}

// mcpArgs returns the MCP flags of the run. The CLI gets the harness tools
// of req through the harness-hosted endpoint: one server for each MCP server,
// under its own name, and the harness server for the other tools.
func (r *run) mcpArgs(ctx context.Context, req turn.Request) ([]string, error) {
	if len(req.Tools) == 0 {
		return nil, nil
	}
	urls, err := r.serveTools(ctx, req)
	if err != nil {
		return nil, err
	}
	servers := map[string]mcpServer{}
	for _, name := range slices.Sorted(maps.Keys(urls)) {
		server := mcpServer{Type: "http", URL: urls[name]}
		if req.MCPInstructions.SessionIDHeaderServers[name] && req.SessionID != "" {
			server.Headers = map[string]string{mcp.HarnessSessionIDHeader: req.SessionID}
		}
		servers[name] = server
	}
	path, err := r.writeMCPConfig(servers)
	if err != nil {
		return nil, err
	}
	allowed := slices.Sorted(maps.Keys(servers))
	for i, name := range allowed {
		allowed[i] = external.MCPPrefix + name
	}
	return []string{"--mcp-config", path, "--allowedTools", strings.Join(allowed, ",")}, nil
}

// serveTools serves the harness tools of req for this run and returns the
// URL of each server. Items record a served tool by its harness name, as
// on the other backends.
func (r *run) serveTools(ctx context.Context, req turn.Request) (map[string]string, error) {
	var err error
	call := func(ctx context.Context, c protocol.ToolCall) protocol.ToolResult {
		if c.Name == turn.AskTool {
			return r.ask(ctx, req, c)
		}
		res := req.Call(ctx, c)
		r.blobs.Keep(c.ID, res.Blobs)
		return res
	}
	if r.tools, err = external.ServeTurn(ctx, req, req.Tools, toolMeta, external.MetaID(toolUseMeta), call); err != nil {
		return nil, err
	}
	r.bridged = map[string]string{}
	for _, t := range req.Tools {
		r.bridged[cliName(t.Name)] = t.Name
	}
	return r.tools.URLs, nil
}

// mcpServer is one server of an --mcp-config file.
type mcpServer struct {
	Type    string            `json:"type"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
}

// writeMCPConfig writes servers to an --mcp-config file and returns its
// path. A file keeps the headers, the env, and the endpoint URL out of the
// argv of the CLI.
func (r *run) writeMCPConfig(servers map[string]mcpServer) (string, error) {
	data, err := json.Marshal(map[string]any{"mcpServers": servers})
	if err != nil {
		return "", err
	}
	return r.writeTemp("harness-claude-mcp-*.json", data)
}

// writeTemp writes data to a new private file, which cleanup removes, and
// returns its path. A file keeps a long value out of the argv, where Linux
// caps one argument at 128 KiB.
func (r *run) writeTemp(pattern string, data []byte) (string, error) {
	f, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", err
	}
	r.temps = append(r.temps, f.Name())
	_, err = f.Write(data)
	return f.Name(), errors.Join(err, f.Close())
}

func effortArg(e modelref.Effort) (string, bool) {
	switch e {
	case modelref.EffortOff, modelref.EffortMinimal, modelref.EffortLow:
		return "low", true
	case modelref.EffortMedium:
		return "medium", true
	case modelref.EffortHigh:
		return "high", true
	case modelref.EffortXHigh:
		return "xhigh", true
	case modelref.EffortMax:
		return "max", true
	}
	return "", false
}

// prompt is the stdin line that starts the run.
func (r *run) prompt(req turn.Request) (input, error) {
	parts := external.PromptParts(req, r.continues)
	if req.OneShot {
		parts = external.StartParts(req.History, "")
	}
	return userLine(protocol.LogMessage{Parts: parts}, r.workDir, r.read)
}
