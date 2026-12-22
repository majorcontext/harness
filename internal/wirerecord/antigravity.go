package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// agyConfigEnv names the --gemini-dir of a logged-in Antigravity CLI.
const agyConfigEnv = "HARNESS_AGY_CONFIG_DIR"

const agyBound = 3 * time.Minute

// agyClient is one `agy acp` process. raw holds each line that it wrote.
type agyClient struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	lines   chan []byte
	raw     bytes.Buffer
	id      int
	session string
	// onUpdate sees the kind of each session update.
	onUpdate func(kind string)
}

func startAgy(dir, config string) (*agyClient, error) {
	cmd := exec.Command("agy", "acp", "--gemini-dir", config, "--disable-telemetry")
	cmd.Dir = dir
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &agyClient{cmd: cmd, stdin: stdin, lines: make(chan []byte)}
	go func() {
		defer close(c.lines)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(nil, 64<<20)
		for sc.Scan() {
			c.lines <- bytes.Clone(sc.Bytes())
		}
	}()
	_, err = c.call("initialize", obj{"protocolVersion": 1, "clientCapabilities": obj{}, "clientInfo": obj{"name": "harness", "version": "1"}})
	return c, err
}

func (c *agyClient) stop() {
	_ = c.stdin.Close()
	for range c.lines { //nolint:revive // the reader ends at the exit of the process
	}
	_ = c.cmd.Wait()
}

func (c *agyClient) send(v obj) error {
	v["jsonrpc"] = "2.0"
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = c.stdin.Write(append(b, '\n'))
	return err
}

// errAgyRefused is an error response. Its frame is in raw.
var errAgyRefused = errors.New("agy refused the request")

// call sends a request, allows each permission request, and returns the result.
func (c *agyClient) call(method string, params obj) (obj, error) {
	c.id++
	if err := c.send(obj{"id": c.id, "method": method, "params": params}); err != nil {
		return nil, err
	}
	limit := time.After(agyBound)
	for {
		select {
		case line, ok := <-c.lines:
			if !ok {
				return nil, fmt.Errorf("agy exited during %s", method)
			}
			c.raw.Write(append(line, '\n'))
			var f struct {
				ID     any
				Method string
				Params struct {
					Update struct{ SessionUpdate string }
				}
				Result obj
				Error  obj
			}
			if err := json.Unmarshal(line, &f); err != nil {
				return nil, err
			}
			switch {
			case f.Method == "session/request_permission":
				if err := c.send(obj{"id": f.ID, "result": obj{"outcome": obj{"outcome": "selected", "optionId": "allow"}}}); err != nil {
					return nil, err
				}
			case f.Method == "session/update" && c.onUpdate != nil:
				c.onUpdate(f.Params.Update.SessionUpdate)
			case f.Method == "" && f.ID == float64(c.id) && f.Error != nil:
				return nil, errAgyRefused
			case f.Method == "" && f.ID == float64(c.id):
				return f.Result, nil
			}
		case <-limit:
			return nil, fmt.Errorf("agy did not answer %s", method)
		}
	}
}

func (c *agyClient) open(dir string) error {
	res, err := c.call("session/new", obj{"cwd": dir, "mcpServers": []obj{}})
	if err == nil {
		c.session, _ = res["sessionId"].(string)
	}
	return err
}

func (c *agyClient) prompt(text string) error {
	_, err := c.call("session/prompt", obj{"sessionId": c.session, "prompt": []obj{{"type": "text", "text": text}}})
	return err
}

func (c *agyClient) option(id, value string) error {
	_, err := c.call("session/set_config_option", obj{"sessionId": c.session, "configId": id, "value": value})
	return err
}

// recordAntigravity records a turn with a thought, native tools and an edit, a
// cancelled turn, a resumed session, and each refusal that the backend reads.
func recordAntigravity(r *recorder, work string) error {
	config := os.Getenv(agyConfigEnv)
	if config == "" {
		return fmt.Errorf("set %s to the --gemini-dir of a logged-in agy", agyConfigEnv)
	}
	dir := filepath.Join(work, "agy")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\n"), 0o600); err != nil {
		return err
	}
	c, err := startAgy(dir, config)
	if err != nil {
		return err
	}
	session, err := recordAgyTurns(r, c, dir)
	c.stop()
	if err != nil {
		return err
	}
	if err := recordAgyResume(r, dir, config, session); err != nil {
		return err
	}
	return recordAgyLoggedOut(r, dir, filepath.Join(work, "agy-logged-out"))
}

// saveAgy drops the _meta of each result: it holds the plan of the account and
// a link with the id of the user.
func saveAgy(r *recorder, name string, c *agyClient) error {
	var out bytes.Buffer
	for line := range bytes.Lines(c.raw.Bytes()) {
		var f obj
		if err := json.Unmarshal(line, &f); err != nil {
			return err
		}
		if result, ok := f["result"].(map[string]any); ok {
			delete(result, "_meta")
		}
		b, err := json.Marshal(f)
		if err != nil {
			return err
		}
		out.Write(append(b, '\n'))
	}
	return r.saveJSONL(name, out.Bytes())
}

func recordAgyTurns(r *recorder, c *agyClient, dir string) (string, error) {
	if err := c.open(dir); err != nil {
		return "", err
	}
	if err := c.option("thought_level", "high"); err != nil {
		return "", err
	}
	err := c.prompt("Think about how many prime numbers are below 60. Then run `ls` in a shell, " +
		"replace one with two in a.txt with your edit tool, read missing.txt, and tell me the count.")
	if err != nil {
		return "", err
	}
	if err := saveAgy(r, "antigravity.tool.jsonl", c); err != nil {
		return "", err
	}
	c.raw.Reset()
	c.onUpdate = func(kind string) {
		if kind == "tool_call" {
			_ = c.send(obj{"method": "session/cancel", "params": obj{"sessionId": c.session}})
		}
	}
	if err := c.prompt("Run `sleep 30` in a shell and wait for it."); err != nil {
		return "", err
	}
	return c.session, saveAgy(r, "antigravity.cancel.jsonl", c)
}

func recordAgyResume(r *recorder, dir, config, session string) error {
	c, err := startAgy(dir, config)
	if err != nil {
		return err
	}
	defer c.stop()
	for _, id := range []string{"00000000-0000-4000-8000-000000000000", session} {
		_, err := c.call("session/resume", obj{"sessionId": id, "cwd": dir, "mcpServers": []obj{}})
		if refused := errors.Is(err, errAgyRefused); refused != (id != session) {
			return fmt.Errorf("resume of a session: %w", err)
		}
	}
	c.session = session
	if err := c.option("model", "unknown-model"); !errors.Is(err, errAgyRefused) {
		return fmt.Errorf("unknown model: %w", err)
	}
	return saveAgy(r, "antigravity.resume.jsonl", c)
}

func recordAgyLoggedOut(r *recorder, dir, config string) error {
	c, err := startAgy(dir, config)
	if err != nil {
		return err
	}
	defer c.stop()
	if err := c.open(dir); !errors.Is(err, errAgyRefused) {
		return fmt.Errorf("session with no login: %w", err)
	}
	return saveAgy(r, "antigravity.logged-out.jsonl", c)
}
