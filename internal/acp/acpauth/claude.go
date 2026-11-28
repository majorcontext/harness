//go:build !js

package acpauth

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"

	"github.com/majorcontext/harness/config"
	"github.com/majorcontext/harness/internal/acp"
	"github.com/majorcontext/harness/internal/claudeauth"
	"github.com/majorcontext/harness/internal/process"
)

const (
	statusTTL = 30 * time.Second
	// killGrace is the time that a killed child gets to close its pipes.
	killGrace = 2 * time.Second
)

// claudeCmd returns a command of the CLI whose whole process group ends with ctx.
func (a *Auth) claudeCmd(ctx context.Context, p config.Provider, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, p.CLIBinary(), args...) //nolint:gosec // operator config
	cmd.Env = p.CLIEnv(a.opts.Env)
	process.KillOnCancel(cmd, killGrace)
	return cmd
}

func (a *Auth) claudeLogin(ctx context.Context, cfg *config.Config, _ acp.LoginClient) error {
	p, _ := cfg.ClaudeCLI()
	cmd := a.claudeCmd(ctx, p, "auth", "login")
	cmd.Stdout, cmd.Stderr = a.opts.Out, a.opts.Out
	err := cmd.Run()
	a.forget(p.CLIBinary())
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("claude auth login: %w", err)
	}
	if ok, known := a.loggedIn(ctx, p, "", true); known && !ok {
		return errors.New("claude auth login ended without a login")
	}
	return nil
}

func (a *Auth) forget(bin string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for k := range a.status {
		if k.bin == bin {
			delete(a.status, k)
		}
	}
}

// loggedIn asks the CLI of entry p for its login status from dir, where a relative binary is found, with the environment
// of p. The cache holds one answer for each binary, config directory, and dir. known is false when the CLI gave no answer, so a missing
// binary or a changed output never blocks a turn: the turn then fails with the error of the CLI.
func (a *Auth) loggedIn(ctx context.Context, p config.Provider, dir string, fresh bool) (ok, known bool) {
	key := statusKey{bin: p.CLIBinary(), configDir: p.ConfigDir, dir: dir}
	a.mu.Lock()
	cached, hit := a.status[key]
	a.mu.Unlock()
	if hit && !fresh && time.Since(cached.at) < statusTTL {
		return cached.loggedIn, true
	}
	ok, known = claudeauth.LoggedIn(ctx, p.CLIBinary(), p.CLIEnv(a.opts.Env), dir)
	if !known {
		return false, false
	}
	a.mu.Lock()
	a.status[key] = claudeStatus{at: time.Now(), loggedIn: ok}
	a.mu.Unlock()
	return ok, true
}
