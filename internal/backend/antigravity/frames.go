package antigravity

import (
	"encoding/json"
	"fmt"
	"strings"
)

const protocolVersion = 1

// The JSON-RPC error codes that the CLI and this client send.
const (
	codeAuthRequired   = -32000
	codeNotFound       = -32002
	codeMethodNotFound = -32601
)

// frame is one line of the CLI: a request, a notification, or a response.
type frame struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params params          `json:"params"`
	Result result          `json:"result"`
	Error  *rpcError       `json:"error"`
}

type params struct {
	SessionID string             `json:"sessionId"`
	Update    update             `json:"update"`
	Options   []permissionOption `json:"options"`
}

// update is a session/update of any kind.
type update struct {
	Kind       string          `json:"sessionUpdate"`
	MessageID  string          `json:"messageId"`
	ToolCallID string          `json:"toolCallId"`
	Name       string          `json:"name"`
	Status     string          `json:"status"`
	RawInput   json.RawMessage `json:"rawInput"`
	RawOutput  json.RawMessage `json:"rawOutput"`
	// Content is one content block of a message chunk, or the list of a tool call.
	Content json.RawMessage `json:"content"`
	Used    int64           `json:"used"`
	Size    int64           `json:"size"`
}

type permissionOption struct {
	OptionID string `json:"optionId"`
	Kind     string `json:"kind"`
}

type result struct {
	SessionID     string         `json:"sessionId"`
	ConfigOptions []configOption `json:"configOptions"`
	StopReason    string         `json:"stopReason"`
	Usage         usage          `json:"usage"`
}

type configOption struct {
	ID           string        `json:"id"`
	CurrentValue string        `json:"currentValue"`
	Options      []optionValue `json:"options"`
}

type optionValue struct {
	Value string `json:"value"`
}

type usage struct {
	InputTokens       int64 `json:"inputTokens"`
	OutputTokens      int64 `json:"outputTokens"`
	CachedReadTokens  int64 `json:"cachedReadTokens"`
	CachedWriteTokens int64 `json:"cachedWriteTokens"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("antigravity: %s (%d)", e.Message, e.Code) }

// textBlock is a content block of a message chunk.
type textBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// toolContent is an entry of the content list of a tool call.
type toolContent struct {
	Type    string    `json:"type"`
	Content textBlock `json:"content"`
	Path    string    `json:"path"`
}

func chunkText(raw json.RawMessage) string {
	var b textBlock
	_ = json.Unmarshal(raw, &b)
	return b.Text
}

// resultText is the text of a finished tool call: its text content, else its
// raw output, else the files that it changed.
func resultText(u update) string {
	var list []toolContent
	_ = json.Unmarshal(u.Content, &list)
	var texts, paths []string
	for _, c := range list {
		switch {
		case c.Type == "content" && c.Content.Type == "text":
			texts = append(texts, c.Content.Text)
		case c.Type == "diff":
			paths = append(paths, c.Path)
		}
	}
	if len(texts) > 0 {
		return strings.Join(texts, "\n")
	}
	var s string
	if json.Unmarshal(u.RawOutput, &s) == nil && s != "" {
		return s
	}
	if len(paths) > 0 {
		return "Changed " + strings.Join(paths, ", ")
	}
	if raw := string(u.RawOutput); raw != "{}" && raw != "null" {
		return raw
	}
	return ""
}

type message struct {
	Version string `json:"jsonrpc"`
	ID      any    `json:"id,omitempty"`
	Method  string `json:"method,omitempty"`
	Params  any    `json:"params,omitempty"`
	Result  any    `json:"result,omitempty"`
	Error   any    `json:"error,omitempty"`
}

type initializeParams struct {
	ProtocolVersion    int        `json:"protocolVersion"`
	ClientCapabilities struct{}   `json:"clientCapabilities"`
	ClientInfo         clientInfo `json:"clientInfo"`
}

type clientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type sessionParams struct {
	SessionID  string      `json:"sessionId,omitempty"`
	Cwd        string      `json:"cwd"`
	MCPServers []mcpServer `json:"mcpServers"`
	Meta       sessionMeta `json:"_meta"`
}

type sessionMeta struct {
	Antigravity struct {
		SystemPrompt struct {
			Append string `json:"append"`
		} `json:"systemPrompt"`
	} `json:"antigravity"`
}

type mcpServer struct {
	Type    string      `json:"type"`
	Name    string      `json:"name"`
	URL     string      `json:"url"`
	Headers []mcpHeader `json:"headers"`
}

type mcpHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type optionParams struct {
	SessionID string `json:"sessionId"`
	ConfigID  string `json:"configId"`
	Value     string `json:"value"`
}

type promptParams struct {
	SessionID string        `json:"sessionId"`
	Prompt    []promptBlock `json:"prompt"`
}

type promptBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Data     []byte `json:"data,omitempty"`
}

type cancelParams struct {
	SessionID string `json:"sessionId"`
}

type permissionResult struct {
	Outcome permissionOutcome `json:"outcome"`
}

type permissionOutcome struct {
	Outcome  string `json:"outcome"`
	OptionID string `json:"optionId,omitempty"`
}
