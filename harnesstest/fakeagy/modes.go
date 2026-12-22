package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
)

// modeNames lists the modes, each a value of FAKE_AGY_MODE. The first one is
// the default.
//
//	normal    think, talk, run a native command that asks for permission, and talk
//	bridge    call a harness tool that the CLI loaded eagerly
//	lazy      call a harness tool through call_mcp_tool
//	hang      talk, then wait for the next prompt or a cancel
//	question  call ask_user_question and wait for a cancel; a resumed session answers
//	steps     end the turn at the request limit of the CLI
func modeNames() []string { return []string{"normal", "bridge", "lazy", "hang", "question", "steps"} }

func (f *fake) update(u obj) {
	f.send(obj{"method": "session/update", "params": obj{"sessionId": f.session, "update": u}})
}

func (f *fake) say(kind, step, text string) {
	f.update(obj{"sessionUpdate": kind, "content": obj{"type": "text", "text": text}, "messageId": step})
}

func usage() obj {
	return obj{"inputTokens": 100, "outputTokens": 20, "cachedReadTokens": 50, "cachedWriteTokens": 0, "thoughtTokens": 5, "totalTokens": 170}
}

func (f *fake) end(req request, reason string) {
	f.update(obj{"sessionUpdate": "usage_update", "used": 170, "size": 1048576, "_meta": obj{"antigravity": obj{"turnUsage": usage()}}})
	f.reply(req, obj{"stopReason": reason, "usage": usage()})
}

func promptText(req request) string {
	var texts []string
	for _, b := range req.Params.Prompt {
		if t, ok := b["text"].(string); ok {
			texts = append(texts, t)
		}
	}
	return strings.Join(texts, "\n")
}

func (f *fake) prompt(req request) {
	f.prompts++
	f.update(obj{"sessionUpdate": "usage_update", "used": 0, "size": 1048576})
	mode := os.Getenv("FAKE_AGY_MODE")
	switch {
	case promptText(req) == "/compact":
		f.end(req, "end_turn")
	case mode == "bridge" || mode == "lazy":
		out := f.bridged(os.Getenv("FAKE_AGY_CALL"), os.Getenv("FAKE_AGY_CALL_ARGS"), mode == "lazy")
		f.say("agent_message_chunk", "step-3", "The tool said "+out)
		f.end(req, "end_turn")
	case mode == "hang":
		f.say("agent_message_chunk", "step-1", "Working on it.")
		f.hang(req)
	case mode == "question" && !f.resumed:
		f.question(req)
	case mode == "question":
		f.say("agent_message_chunk", "step-1", "Got it.")
		f.end(req, "end_turn")
	case mode == "steps":
		f.end(req, "max_turn_requests")
	default:
		f.normal(req)
	}
}

func (f *fake) normal(req request) {
	f.say("agent_thought_chunk", "step-1", "Look first.")
	f.say("agent_message_chunk", "step-1", "Let me ")
	f.say("agent_message_chunk", "step-1", "check.")
	call := toolCall{id: "call_1", name: "run_command", kind: "execute", title: "ls", input: obj{"CommandLine": "ls"}}
	if !f.start(call) {
		f.finish(call, "failed", "denied")
		f.end(req, "end_turn")
		return
	}
	f.finish(call, "completed", "a.txt\n")
	f.say("agent_message_chunk", "step-3", "All done.")
	f.end(req, "end_turn")
}

// hang waits for a cancel, or for the prompt that steers the turn: that prompt
// ends the first one at once and carries the turn on.
func (f *fake) hang(req request) {
	for next := range f.in {
		switch next.Method {
		case "session/cancel":
			f.end(req, "cancelled")
			return
		case "session/prompt":
			f.end(req, "end_turn")
			f.say("agent_message_chunk", "step-2", "Now: "+promptText(next))
			f.end(next, "end_turn")
			return
		}
	}
}

type toolCall struct {
	id, name, kind, title string
	input                 obj
}

func (c toolCall) frame(update, status string) obj {
	return obj{"sessionUpdate": update, "toolCallId": c.id, "name": c.name, "status": status, "kind": c.kind, "title": c.title, "rawInput": c.input}
}

// start announces call and asks for permission. It reports the answer.
func (f *fake) start(c toolCall) bool {
	f.update(c.frame("tool_call", "in_progress"))
	f.update(c.frame("tool_call_update", "pending"))
	f.send(obj{"id": "1", "method": "session/request_permission", "params": obj{"sessionId": f.session, "toolCall": c.frame("tool_call", "pending"),
		"options": []obj{{"optionId": "allow", "name": "Allow", "kind": "allow_once"}, {"optionId": "deny", "name": "Deny", "kind": "reject_once"}}}})
	for answer := range f.in {
		if answer.Method == "" && string(answer.ID) == `"1"` {
			if answer.Result.Outcome["optionId"] != "allow" {
				return false
			}
			f.update(c.frame("tool_call_update", "in_progress"))
			return true
		}
	}
	return false
}

func (f *fake) finish(c toolCall, status, text string) {
	u := c.frame("tool_call_update", status)
	u["rawOutput"] = text
	u["content"] = []obj{{"type": "content", "content": obj{"type": "text", "text": text}}}
	f.update(u)
}

func (f *fake) bridgeCall(name, rawArgs string, lazy bool) (toolCall, obj) {
	args := obj{}
	_ = json.Unmarshal([]byte(rawArgs), &args)
	c := toolCall{id: "call_2", kind: "other", title: name}
	if lazy {
		c.name, c.input = "call_mcp_tool", obj{"ServerName": "harness", "ToolName": name, "Arguments": args}
		return c, args
	}
	c.name, c.input = "mcp_harness_4225c991_"+name, obj{"toolSummary": "Use the tool"}
	for k, v := range args {
		c.input[k] = v
	}
	return c, args
}

func (f *fake) bridged(name, rawArgs string, lazy bool) string {
	c, args := f.bridgeCall(name, rawArgs, lazy)
	if !f.start(c) {
		f.finish(c, "failed", "denied")
		return "denied"
	}
	var res struct {
		Result struct {
			Content []struct{ Text string }
			IsError bool
		}
	}
	raw, err := f.post("tools/call", obj{"name": name, "arguments": args, "_meta": obj{"progressToken": "fake:1"}})
	if err != nil || json.Unmarshal(raw, &res) != nil || len(res.Result.Content) == 0 {
		f.finish(c, "failed", fmt.Sprint(err))
		return fmt.Sprint(err)
	}
	text, status := res.Result.Content[0].Text, "completed"
	if res.Result.IsError {
		status = "failed"
	}
	f.finish(c, status, text)
	return text
}

const questionArgs = `{"questions":[{"question":"Which database?","header":"DB","multiSelect":false,"options":[{"label":"Postgres","description":"server"},{"label":"SQLite","description":"file"}]}]}`

func (f *fake) question(req request) {
	f.say("agent_message_chunk", "step-1", "One question.")
	c, args := f.bridgeCall("ask_user_question", questionArgs, false)
	f.start(c)
	go func() { _, _ = f.post("tools/call", obj{"name": "ask_user_question", "arguments": args}) }()
	for next := range f.in {
		if next.Method == "session/cancel" {
			f.finish(c, "failed", "context canceled")
			f.end(req, "cancelled")
			return
		}
	}
}

func (f *fake) post(method string, params obj) ([]byte, error) {
	for _, s := range f.servers {
		if s.Name != "harness" {
			continue
		}
		body, _ := json.Marshal(obj{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		resp, err := http.Post(s.URL, "application/json", bytes.NewReader(body)) //nolint:gosec // the loopback endpoint of the client
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		return io.ReadAll(resp.Body)
	}
	return nil, fmt.Errorf("no harness server")
}

func (f *fake) logTools() {
	var res struct {
		Result struct {
			Tools []struct {
				Name string         `json:"name"`
				Meta map[string]any `json:"_meta"`
			} `json:"tools"`
		} `json:"result"`
	}
	raw, err := f.post("tools/list", obj{})
	if err != nil || json.Unmarshal(raw, &res) != nil {
		return
	}
	names, eager := []string{}, []string{}
	for _, t := range res.Result.Tools {
		names = append(names, t.Name)
		if t.Meta["antigravity/alwaysLoad"] == true {
			eager = append(eager, t.Name)
		}
	}
	b, _ := json.Marshal(obj{"tools": names, "eager": eager})
	appendLine(os.Getenv("FAKE_AGY_LOG"), string(b))
}
