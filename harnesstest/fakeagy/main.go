// Command fakeagy is a stand-in for the Antigravity CLI. `fakeagy acp` speaks
// the Agent Client Protocol on stdin and stdout and answers each prompt with a
// canned turn that FAKE_AGY_MODE selects; modes.go lists the modes.
//
// Other variables, which an --fake-env=NAME=VALUE argument also sets:
//
//	FAKE_AGY_LOG         append the facts of each frame that the client sends as one JSON line
//	FAKE_AGY_STATE       file that holds the ids of the known sessions
//	FAKE_AGY_CALL        name of the harness tool that the "bridge" modes call
//	FAKE_AGY_CALL_ARGS   JSON arguments of that call
//	FAKE_AGY_LIST_TOOLS  when set, log the tools of the harness MCP server at each session start
//	FAKE_AGY_LOGGED_OUT  when set, refuse each session as a CLI with no login does
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
)

type obj = map[string]any

type request struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		SessionID  string         `json:"sessionId"`
		ConfigID   string         `json:"configId"`
		Value      string         `json:"value"`
		MCPServers []server       `json:"mcpServers"`
		Prompt     []obj          `json:"prompt"`
		Meta       map[string]any `json:"_meta"`
	} `json:"params"`
	Result struct {
		Outcome obj `json:"outcome"`
	} `json:"result"`
}

type server struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

type fake struct {
	out     *bufio.Writer
	in      chan request
	session string
	resumed bool
	servers []server
	options map[string]string
	prompts int
}

func main() {
	for _, arg := range os.Args[1:] {
		if kv, ok := strings.CutPrefix(arg, "--fake-env="); ok {
			name, value, _ := strings.Cut(kv, "=")
			_ = os.Setenv(name, value)
		}
	}
	if len(os.Args) > 1 && os.Args[1] == "--list-modes" {
		fmt.Println(strings.Join(modeNames(), "\n"))
		return
	}
	if len(os.Args) < 2 || os.Args[1] != "acp" {
		fmt.Fprintln(os.Stderr, "fakeagy: want the acp command")
		os.Exit(2)
	}
	f := &fake{out: bufio.NewWriter(os.Stdout), in: make(chan request), options: map[string]string{"model": "gemini-helium", "thought_level": "medium"}}
	go f.read()
	for req := range f.in {
		f.handle(req)
	}
}

func (f *fake) read() {
	defer close(f.in)
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(nil, 64<<20)
	for sc.Scan() {
		var req request
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			continue
		}
		logRequest(req)
		f.in <- req
	}
}

func (f *fake) send(v obj) {
	v["jsonrpc"] = "2.0"
	b, _ := json.Marshal(v)
	_, _ = f.out.Write(append(b, '\n'))
	_ = f.out.Flush()
}

func (f *fake) reply(req request, result obj) { f.send(obj{"id": req.ID, "result": result}) }

func (f *fake) refuse(req request, code int, text string) {
	f.send(obj{"id": req.ID, "error": obj{"code": code, "message": text}})
}

func (f *fake) handle(req request) {
	p := req.Params
	switch req.Method {
	case "initialize":
		f.reply(req, obj{"protocolVersion": 1, "agentCapabilities": obj{"loadSession": true},
			"agentInfo": obj{"name": "Antigravity ACP Server", "version": "1.6.2"}})
	case "session/new", "session/resume":
		f.open(req)
	case "session/set_config_option":
		if p.ConfigID == "model" && !slices.Contains(models, p.Value) {
			f.refuse(req, -32602, "Unknown model ID: "+p.Value)
			return
		}
		f.options[p.ConfigID] = p.Value
		f.reply(req, obj{"configOptions": f.configOptions()})
	case "session/prompt":
		f.prompt(req)
	}
}

func (f *fake) open(req request) {
	if os.Getenv("FAKE_AGY_LOGGED_OUT") != "" {
		f.refuse(req, -32000, "Authentication required")
		return
	}
	known := knownSessions()
	f.resumed = req.Method == "session/resume"
	if f.resumed && !slices.Contains(known, req.Params.SessionID) {
		f.refuse(req, -32603, "Failed to read session "+req.Params.SessionID+"; retry, or load it with session/load")
		return
	}
	f.servers = req.Params.MCPServers
	result := obj{"configOptions": f.configOptions()}
	if f.session = req.Params.SessionID; !f.resumed {
		f.session = fmt.Sprintf("fake-session-%d", len(known)+1)
		appendLine(os.Getenv("FAKE_AGY_STATE"), f.session)
		result["sessionId"] = f.session
	}
	if os.Getenv("FAKE_AGY_LIST_TOOLS") != "" {
		f.logTools()
	}
	f.reply(req, result)
	f.update(obj{"sessionUpdate": "available_commands_update", "availableCommands": []obj{}})
}

var models = []string{"gemini-helium", "gemini-4-hydrogen"}

func (f *fake) configOptions() []obj {
	option := func(id string, values ...string) obj {
		var options []obj
		for _, v := range values {
			options = append(options, obj{"value": v, "name": v})
		}
		return obj{"id": id, "name": id, "type": "select", "currentValue": f.options[id], "options": options}
	}
	return []obj{option("model", models...), option("thought_level", "low", "medium", "high")}
}

func knownSessions() []string {
	b, _ := os.ReadFile(os.Getenv("FAKE_AGY_STATE"))
	return strings.Fields(string(b))
}

func appendLine(path, line string) {
	if path == "" {
		return
	}
	fh, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = fh.WriteString(line + "\n")
	_ = fh.Close()
}

// logRequest logs the facts of a frame that hold no port, token, or path.
func logRequest(req request) {
	facts := obj{"method": req.Method}
	p := req.Params
	switch req.Method {
	case "":
		facts = obj{"outcome": req.Result.Outcome}
	case "session/new", "session/resume":
		if p.SessionID != "" {
			facts["session"] = p.SessionID
		}
		var names []string
		for _, s := range p.MCPServers {
			names = append(names, s.Name)
		}
		facts["servers"] = names
		agy, _ := p.Meta["antigravity"].(map[string]any)
		system, _ := agy["systemPrompt"].(map[string]any)
		text, _ := system["append"].(string)
		facts["system"] = text != ""
		facts["reads_history"] = strings.Contains(text, "get_conversation_history")
	case "session/set_config_option":
		facts["option"], facts["value"] = p.ConfigID, p.Value
	case "session/prompt":
		for _, b := range p.Prompt {
			if _, ok := b["data"]; ok {
				b["data"] = "<data>"
			}
		}
		facts["prompt"] = p.Prompt
	}
	b, _ := json.Marshal(facts)
	appendLine(os.Getenv("FAKE_AGY_LOG"), string(b))
}
