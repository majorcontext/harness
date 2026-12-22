package gates

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.majorcontext.com/harness/internal/mcp"

	"net/http/httptest"
)

// fakeAgyShape is what fakeagy writes in each mode, for the requests that the
// backend sends: a new session, a known and an unknown one, an unknown model,
// and prompts that a cancel or a second prompt ends.
func fakeAgyShape(t *testing.T) Shape {
	t.Helper()
	bin := buildFake(t, "fakeagy")
	modes, err := exec.Command(bin, "--list-modes").Output()
	if err != nil {
		t.Fatal(err)
	}
	reg := mcp.NewRegistry("harness", "1")
	for _, name := range []string{"echo", "ask_user_question"} {
		reg.RegisterTool(mcp.Tool{Name: name, InputSchema: json.RawMessage(`{"type":"object"}`)},
			func(context.Context, json.RawMessage) (mcp.CallToolResult, error) {
				return mcp.CallToolResult{Content: []mcp.Content{{Type: mcp.ContentTypeText, Text: "ok"}}}, nil
			})
	}
	srv := httptest.NewServer(reg)
	t.Cleanup(srv.Close)
	const (
		initialize = `{"id":1,"method":"initialize"}`
		allow      = `{"id":"1","result":{"outcome":{"outcome":"selected","optionId":"allow"}}}`
		cancel     = `{"method":"session/cancel"}`
	)
	servers := `"mcpServers":[{"name":"harness","url":"` + srv.URL + `"}]`
	open := `{"id":2,"method":"session/new","params":{` + servers + `}}`
	prompt := func(text string) string {
		return `{"id":3,"method":"session/prompt","params":{"prompt":[{"type":"text","text":"` + text + `"}]}}`
	}
	refused := []string{initialize, open, `{"id":4,"method":"session/resume","params":{"sessionId":"unknown"}}`,
		`{"id":5,"method":"session/set_config_option","params":{"configId":"model","value":"unknown"}}`,
		`{"id":6,"method":"session/set_config_option","params":{"configId":"thought_level","value":"low"}}`, prompt("/compact")}
	s := Shape{}
	observeAgy(t, s, bin, []string{"FAKE_AGY_LOGGED_OUT=1"}, []string{initialize, open})
	observeAgy(t, s, bin, nil, refused)
	for _, mode := range strings.Fields(string(modes)) {
		answers := [][]string{{allow}}
		switch mode {
		case "hang":
			answers = [][]string{{cancel}, {prompt("steer")}}
		case "question":
			answers = [][]string{{allow, cancel}}
		case "normal":
			answers = append(answers, []string{`{"id":"1","result":{"outcome":{"outcome":"cancelled"}}}`})
		}
		for _, answer := range answers {
			observeAgy(t, s, bin, []string{"FAKE_AGY_MODE=" + mode, "FAKE_AGY_CALL=echo"}, slices.Concat([]string{initialize, open, prompt("hi")}, answer))
		}
	}
	return s
}

func observeAgy(t *testing.T, s Shape, bin string, env, lines []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), claudeRunBound)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "acp")
	cmd.Env = append(os.Environ(), append(env, "FAKE_AGY_STATE="+filepath.Join(t.TempDir(), "sessions"))...)
	cmd.Stdin = strings.NewReader(strings.Join(lines, "\n") + "\n")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("fakeagy %v: %v", env, err)
	}
	events, err := DecodeJSONL(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) < 2 {
		t.Fatalf("fakeagy %v wrote %d frames", env, len(events))
	}
	for _, ev := range events {
		AntigravityWire.Observe(s, ev)
	}
}
