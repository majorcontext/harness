package harnesstest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/klauspost/compress/zstd"
)

const frameTextDelta = "response.output_text.delta"

// optionalParams are the request params a provider entry can omit from the wire.
var optionalParams = []string{"max_output_tokens", "temperature", "top_p", "metadata"}

// openAIBody is a decoded Responses request body, from an HTTP POST or a
// websocket response.create frame.
type openAIBody struct {
	Type               string            `json:"type"`
	Model              string            `json:"model"`
	Instructions       string            `json:"instructions"`
	Input              []json.RawMessage `json:"input"`
	ServiceTier        string            `json:"service_tier"`
	MaxOutputTokens    int               `json:"max_output_tokens"`
	PreviousResponseID string            `json:"previous_response_id"`
	PromptCacheKey     string            `json:"prompt_cache_key"`
	Generate           *bool             `json:"generate"`
	Include            []string          `json:"include"`
	Reasoning          struct {
		Effort  string `json:"effort"`
		Summary string `json:"summary"`
	} `json:"reasoning"`
	Tools []struct {
		Type       string          `json:"type"`
		Name       string          `json:"name"`
		Parameters json.RawMessage `json:"parameters"`
	} `json:"tools"`

	params         []string // optional params present on the wire
	schemaKeywords []string // keywords the Codex tool-schema validator rejects
	openObjects    []string // paths of object schemas that declare no fields and allow any
	reasoningItems int      // reasoning items replayed in Input
	hostedTools    []string // types of the tools that are not functions
}

func decodeOpenAIBody(raw []byte) (openAIBody, error) {
	var b openAIBody
	if err := json.Unmarshal(raw, &b); err != nil {
		return b, err
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		return b, err
	}
	for _, raw := range b.Input {
		var it struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(raw, &it) == nil && it.Type == "reasoning" {
			b.reasoningItems++
		}
	}
	b.schemaKeywords = rejectedSchemaKeywords(b)
	b.openObjects = openObjectPaths(b)
	for _, t := range b.Tools {
		if t.Type != "function" {
			b.hostedTools = append(b.hostedTools, t.Type)
		}
	}
	for _, p := range optionalParams {
		if _, ok := keys[p]; ok {
			b.params = append(b.params, p)
		}
	}
	return b, nil
}

// codexRejectedKeywords are the JSON Schema keywords the ChatGPT Codex backend
// refuses in a tool schema.
var codexRejectedKeywords = map[string]bool{
	"pattern": true, "format": true, "minLength": true, "maxLength": true,
	"default": true, "examples": true, "title": true,
}

// schemaSlots are the keywords whose values are subschemas or maps of them.
var schemaSlots = []string{"properties", "$defs", "definitions", "items", "additionalProperties", "anyOf", "oneOf", "allOf"}

func rejectedSchemaKeywords(b openAIBody) []string {
	found := map[string]bool{}
	for _, t := range b.Tools {
		var schema any
		if json.Unmarshal(t.Parameters, &schema) == nil {
			collectRejected(schema, found)
		}
	}
	var out []string
	for k := range found {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func openObjectPaths(b openAIBody) []string {
	var out []string
	for _, t := range b.Tools {
		var schema any
		if json.Unmarshal(t.Parameters, &schema) == nil {
			collectOpenObjects(schema, t.Name, &out)
		}
	}
	sort.Strings(out)
	return out
}

func collectOpenObjects(node any, path string, out *[]string) {
	switch v := node.(type) {
	case []any:
		for i, e := range v {
			collectOpenObjects(e, fmt.Sprintf("%s[%d]", path, i), out)
		}
	case map[string]any:
		props, _ := v["properties"].(map[string]any)
		if v["type"] == "object" && len(props) == 0 && v["additionalProperties"] == true {
			*out = append(*out, path)
		}
		for k, e := range v {
			collectOpenObjects(e, path+"."+k, out)
		}
	}
}

func collectRejected(node any, found map[string]bool) {
	switch v := node.(type) {
	case []any:
		for _, e := range v {
			collectRejected(e, found)
		}
	case map[string]any:
		for k := range v {
			if codexRejectedKeywords[k] {
				found[k] = true
			}
		}
		for _, slot := range schemaSlots {
			switch sub := v[slot].(type) {
			case map[string]any:
				if slot == "properties" || slot == "$defs" || slot == "definitions" {
					for _, e := range sub {
						collectRejected(e, found)
					}
				} else {
					collectRejected(sub, found)
				}
			case []any:
				collectRejected(sub, found)
			}
		}
	}
}

// decodeBodyEncoding undoes the request Content-Encoding. The Codex HTTP path
// sends zstd.
func decodeBodyEncoding(raw []byte, encoding string) ([]byte, error) {
	switch encoding {
	case "":
		return raw, nil
	case "zstd":
		dec, err := zstd.NewReader(nil)
		if err != nil {
			return nil, err
		}
		defer dec.Close()
		return dec.DecodeAll(raw, nil)
	default:
		return nil, fmt.Errorf("unsupported Content-Encoding %q", encoding)
	}
}

type wireItem struct {
	Type   string `json:"type"`
	ID     string `json:"id"`
	Action struct {
		Query string `json:"query"`
	} `json:"action"`
	Role      string          `json:"role"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Output    json.RawMessage `json:"output"`
	Content   []struct {
		Text string `json:"text"`
	} `json:"content"`
}

// request adapts a Responses body to a Request. Consecutive items of one role
// become one Message, as Anthropic's alternating turns do.
func (o *OpenAI) request(b openAIBody) Request {
	req := Request{System: b.Instructions, Model: b.Model, MaxTokens: b.MaxOutputTokens, ServiceTier: b.ServiceTier}
	for _, t := range b.Tools {
		req.Tools = append(req.Tools, cmpOr(t.Name, t.Type))
	}
	sort.Strings(req.Tools)
	add := func(role string, p ...Part) {
		if n := len(req.Messages); n > 0 && req.Messages[n-1].Role == role {
			req.Messages[n-1].Parts = append(req.Messages[n-1].Parts, p...)
			return
		}
		req.Messages = append(req.Messages, Message{Role: role, Parts: p})
	}
	o.wmu.Lock()
	defer o.wmu.Unlock()
	inRequest := map[string]string{}
	for _, raw := range b.Input {
		var it wireItem
		if json.Unmarshal(raw, &it) != nil {
			continue
		}
		switch it.Type {
		case "message":
			var parts []Part
			for _, c := range it.Content {
				parts = append(parts, Part{Kind: "text", Text: c.Text})
			}
			add(it.Role, parts...)
		case "web_search_call":
			add("assistant", Part{Kind: "web_search", Text: it.Action.Query, ToolUseID: it.ID})
		case "function_call":
			var input map[string]any
			_ = json.Unmarshal([]byte(it.Arguments), &input)
			inRequest[it.CallID] = it.Name
			add("assistant", Part{Kind: "tool_use", ToolName: it.Name, ToolInput: input, ToolUseID: it.CallID})
		case "function_call_output":
			name, ok := inRequest[it.CallID]
			if !ok {
				name = o.callNames[it.CallID]
			}
			text, images := toolOutput(it.Output)
			add("user", Part{Kind: "tool_result", Text: text, ToolName: name, ToolUseID: it.CallID, Images: images})
		}
	}
	return req
}

// toolOutput reads the output of a function_call_output item: a string, or input_text and input_image parts.
func toolOutput(raw json.RawMessage) (text string, images []string) {
	if json.Unmarshal(raw, &text) == nil {
		return text, nil
	}
	var parts []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL string `json:"image_url"`
	}
	_ = json.Unmarshal(raw, &parts)
	var texts []string
	for _, p := range parts {
		if p.Type == "input_image" {
			images = append(images, p.ImageURL)
		} else {
			texts = append(texts, p.Text)
		}
	}
	return strings.Join(texts, "\n"), images
}

// frame is one Responses stream event. data carries the event type in "type".
type frame struct {
	name string
	data obj
}

func newFrame(name string, data obj) frame {
	data["type"] = name
	return frame{name: name, data: data}
}

// nextResponseID numbers responses by kind, so a prewarm does not shift the
// id of the first scripted response.
func (o *OpenAI) nextResponseID(prefix string) string {
	o.wmu.Lock()
	defer o.wmu.Unlock()
	o.responses[prefix]++
	return prefix + strconv.Itoa(o.responses[prefix])
}

func completedFrame(id string, u Usage) frame {
	return newFrame("response.completed", obj{"response": responseBody(id, u)})
}

func incompleteFrame(id string, u Usage, reason string) frame {
	body := responseBody(id, u)
	body["incomplete_details"] = obj{"reason": reason}
	return newFrame("response.incomplete", obj{"response": body})
}

func responseBody(id string, u Usage) obj {
	return obj{"id": id, "usage": obj{"input_tokens": u.Input, "output_tokens": u.Output, "input_tokens_details": obj{"cached_tokens": 0}}}
}

func (o *OpenAI) prewarmFrames() (string, []frame) {
	id := o.nextResponseID("resp_warm_")
	return id, []frame{newFrame("response.created", obj{"response": obj{"id": id}}), completedFrame(id, Usage{})}
}

func previousResponseNotFound(id string, uncoded bool) frame {
	if uncoded {
		return newFrame("error", obj{"status": http.StatusBadRequest, "error": obj{
			"type": "invalid_request_error", "message": "Invalid `previous_response_id`.",
		}})
	}
	return newFrame("error", obj{"status": http.StatusBadRequest, "error": obj{
		"type": "invalid_request_error", "code": "previous_response_not_found",
		"message": fmt.Sprintf("Previous response with id '%s' not found.", id),
	}})
}

// replyFrames builds the events for step's Reply and returns the response id.
// A websocket response carries its rate limits as a frame, an SSE response as
// headers, so ws selects the frame.
func (o *OpenAI) replyFrames(step Step, ws bool) (string, []frame) {
	rep := step.Reply
	usage := rep.Usage
	if usage == (Usage{}) {
		usage = Usage{Input: 5, Output: 3}
	}
	id := o.nextResponseID("resp_")
	frames := []frame{newFrame("response.created", obj{"response": obj{"id": id}})}
	if rl := o.opts.Replies[step.Name].RateLimits; ws && rl != nil {
		frames = append(frames, rl.frame())
	}
	idx := 0
	if parts := o.opts.Replies[step.Name].Reasoning; len(parts) > 0 {
		frames = append(frames, reasoningFrames(idx, id, parts)...)
		o.issue("rs_" + id)
		idx++
	}
	if ws := rep.WebSearch; ws != nil {
		frames = append(frames, searchFrames(idx, ws)...)
		idx++
	}
	if rep.Text != "" || len(rep.ToolCalls) == 0 {
		content := obj{"type": "output_text", "text": rep.Text}
		if rep.WebSearch != nil {
			content["annotations"] = annotations(rep.WebSearch)
		}
		msgID := fmt.Sprintf("msg_%s_%d", id, idx)
		o.issue(msgID)
		msg := obj{"type": "message", "id": msgID, "status": "completed", "role": "assistant", "content": []obj{content}}
		frames = append(frames,
			newFrame("response.output_item.added", obj{"output_index": idx, "item": obj{"type": "message", "id": msgID, "status": "in_progress", "role": "assistant", "content": []obj{}}}),
			newFrame(frameTextDelta, obj{"output_index": idx, "delta": rep.Text}),
			newFrame("response.output_item.done", obj{"output_index": idx, "item": msg}),
		)
		idx++
	}
	for _, tc := range rep.ToolCalls {
		args := modelArguments(orEmpty(tc.Input))
		o.wmu.Lock()
		o.callNames[tc.ID] = tc.Name
		o.wmu.Unlock()
		fcID := fmt.Sprintf("fc_%s_%d", id, idx)
		o.issue(fcID)
		item := obj{"type": "function_call", "id": fcID, "status": "completed", "call_id": tc.ID, "name": tc.Name, "arguments": string(args)}
		frames = append(frames,
			newFrame("response.output_item.added", obj{"output_index": idx, "item": obj{"type": "function_call", "id": fcID, "status": "in_progress", "call_id": tc.ID, "name": tc.Name, "arguments": ""}}),
			newFrame("response.output_item.done", obj{"output_index": idx, "item": item}),
		)
		idx++
	}
	if reason := o.opts.Replies[step.Name].Incomplete; reason != "" {
		return id, append(frames, incompleteFrame(id, usage, reason))
	}
	return id, append(frames, completedFrame(id, usage))
}

// reasoningFrames builds a reasoning output item with one summary part per
// element of parts and the encrypted content a replay carries.
func reasoningFrames(idx int, respID string, parts []string) []frame {
	summary := make([]obj, len(parts))
	for i, p := range parts {
		summary[i] = obj{"type": "summary_text", "text": p}
	}
	item := obj{"type": "reasoning", "id": "rs_" + respID, "summary": summary, "encrypted_content": "enc_" + respID}
	frames := []frame{newFrame("response.output_item.added", obj{"output_index": idx, "item": obj{"type": "reasoning", "id": "rs_" + respID, "summary": []obj{}}})}
	for i, p := range parts {
		frames = append(frames, newFrame("response.reasoning_summary_text.delta", obj{"output_index": idx, "summary_index": i, "delta": p}))
	}
	return append(frames, newFrame("response.output_item.done", obj{"output_index": idx, "item": item}))
}

// modelArguments encodes input as the Responses API writes function_call arguments (see
// testdata/wire/responses.tool.sse): a space after each colon and comma, and no HTML escapes.
func modelArguments(input map[string]any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(input)
	compact := bytes.TrimSpace(buf.Bytes())
	out := make([]byte, 0, len(compact)+len(compact)/4)
	inString, escaped := false, false
	for _, c := range compact {
		out = append(out, c)
		switch {
		case escaped:
			escaped = false
		case inString && c == '\\':
			escaped = true
		case c == '"':
			inString = !inString
		case !inString && (c == ':' || c == ','):
			out = append(out, ' ')
		}
	}
	return out
}

func orEmpty(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

// frame builds the codex.rate_limits websocket event.
func (rl *RateLimits) frame() frame {
	window := func(w *RateWindow) any {
		if w == nil {
			return nil
		}
		return obj{"used_percent": w.UsedPercent, "window_minutes": w.WindowMinutes, "reset_at": w.ResetAt}
	}
	return newFrame("codex.rate_limits", obj{
		"plan_type":   rl.Plan,
		"rate_limits": obj{"primary": window(rl.Primary), "secondary": window(rl.Secondary)},
	})
}

// setHeaders writes the x-codex-* headers of an HTTP response.
func (rl *RateLimits) setHeaders(h http.Header) {
	if rl.Plan != "" {
		h.Set("x-codex-plan-type", rl.Plan)
	}
	windows := []struct {
		prefix string
		window *RateWindow
	}{{"primary", rl.Primary}, {"secondary", rl.Secondary}}
	for _, name := range slices.Sorted(maps.Keys(rl.Extra)) {
		if n := strings.ToLower(name); n == "primary" || n == "secondary" {
			continue
		}
		windows = append(windows, struct {
			prefix string
			window *RateWindow
		}{name, rl.Extra[name]})
	}
	for _, w := range windows {
		if w.window == nil {
			continue
		}
		h.Set("x-codex-"+w.prefix+"-used-percent", strconv.FormatFloat(w.window.UsedPercent, 'f', -1, 64))
		h.Set("x-codex-"+w.prefix+"-window-minutes", strconv.FormatInt(w.window.WindowMinutes, 10))
		h.Set("x-codex-"+w.prefix+"-reset-at", strconv.FormatInt(w.window.ResetAt, 10))
	}
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// searchFrames builds the web_search_call output item of a search, with the progress events that precede its end.
func searchFrames(idx int, ws *WebSearch) []frame {
	id := cmpOr(ws.ID, "ws_1")
	done := obj{"id": id, "type": "web_search_call", "status": "completed", "action": obj{"type": "search", "queries": []string{ws.Query}, "query": ws.Query}}
	return []frame{
		newFrame("response.output_item.added", obj{"output_index": idx, "item": obj{"id": id, "type": "web_search_call", "status": "in_progress"}}),
		newFrame("response.web_search_call.in_progress", obj{"item_id": id, "output_index": idx}),
		newFrame("response.web_search_call.searching", obj{"item_id": id, "output_index": idx}),
		newFrame("response.web_search_call.completed", obj{"item_id": id, "output_index": idx}),
		newFrame("response.output_item.done", obj{"output_index": idx, "item": done}),
	}
}

// annotations cites each source of a search.
func annotations(ws *WebSearch) []obj {
	out := make([]obj, len(ws.Sources))
	for i, s := range ws.Sources {
		out[i] = obj{"type": "url_citation", "title": s.Title, "url": s.URL, "start_index": 0, "end_index": 0}
	}
	return out
}
