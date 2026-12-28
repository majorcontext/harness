package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func claudeHost(t *testing.T, mode, auth string) *cliHost {
	t.Helper()
	h := newCLIHost(t, nil)
	writeJSON(t, h.config, map[string]any{"model": "claude-code/sonnet", "providers": map[string]any{"claude-code": map[string]any{"type": "claude-code-cli", "binary_path": fakeClaudePath()}}})
	state := filepath.Join(h.dir, "state")
	h.env = map[string]string{"FAKE_CLAUDE_AUTH": state, "FAKE_CLAUDE_MODE": mode}
	if err := os.WriteFile(state, []byte(auth), 0o644); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestContractCLIRunNamesTheLoginWhenClaudeCodeIsLoggedOut(t *testing.T) {
	skipShort(t)
	t.Parallel()
	h := claudeHost(t, "logged_out", "out")
	out, errOut, code := h.run("run", "-json", "-p", "hi")
	if code == 0 || !strings.Contains(out+errOut, "harness login claude-code") || !strings.Contains(out, "login_required") {
		t.Errorf("run = %d\n%s%s\nwant a failure with login_required that names harness login claude-code", code, out, errOut)
	}
}

func TestContractCLITurnsOffTelemetryInEveryClaudeProcess(t *testing.T) {
	skipShort(t)
	t.Parallel()
	h := claudeHost(t, "logged_out", "out")
	lines := filepath.Join(h.dir, "env.jsonl")
	h.env["FAKE_CLAUDE_ENV_LINES"], h.env["DISABLE_TELEMETRY"] = lines, ""
	h.run("run", "-json", "-p", "hi")
	h.run("login", "claude-code", "--status")
	raw, err := os.ReadFile(lines)
	if err != nil {
		t.Fatal(err)
	}
	processes, off := strings.Count(string(raw), "\n"), strings.Count(string(raw), `"DISABLE_TELEMETRY=1"`)
	if processes != 3 || off != 3 {
		t.Errorf("%d of %d claude processes have DISABLE_TELEMETRY=1, want the turn, the login check, and the status", off, processes)
	}
}

func TestContractCLIRunKeepsTheClaudeErrorWhenTheCLIIsLoggedIn(t *testing.T) {
	skipShort(t)
	t.Parallel()
	h := claudeHost(t, "credential_error", "in")
	out, errOut, code := h.run("run", "-json", "-p", "hi")
	if code == 0 || strings.Contains(out+errOut, "login_required") {
		t.Errorf("run = %d\n%s%s\nwant a failure that is not login_required", code, out, errOut)
	}
}

func TestContractCLILoginClaudeCodeActsOnTheConfigDirOfTheEntry(t *testing.T) {
	skipShort(t)
	t.Parallel()
	h := claudeHost(t, "", "out")
	cfgDir := t.TempDir()
	writeJSON(t, h.config, map[string]any{"providers": map[string]any{"claude-code": map[string]any{"type": "claude-code-cli", "binary_path": fakeClaudePath(), "config_dir": cfgDir}}})
	if out, errOut, code := h.run("login", "claude-code", "--status"); code != 0 || !strings.Contains(out, "Logged in") {
		t.Errorf("status = %d %q %q, want the login of config_dir", code, out, errOut)
	}
	if _, _, code := h.run("logout", "claude-code"); code != 0 {
		t.Errorf("logout = %d, want 0", code)
	}
	if b, _ := os.ReadFile(filepath.Join(cfgDir, "fake-auth")); string(b) != "out" {
		t.Errorf("config_dir login state after logout = %q, want out", b)
	}
}
