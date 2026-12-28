package openaicompat

import (
	"encoding/json"
	"fmt"
	"strings"

	"go.majorcontext.com/harness/internal/message"
	"go.majorcontext.com/harness/internal/prompt"
)

// appendMessages adds the wire messages of msgs to out. A "tool" message of this wire takes no image, and the tool
// messages of a call must follow its assistant message, so the images of tool results go in one user message after
// the run of tool messages that holds them.
func appendMessages(out []apiMessage, msgs []message.Message, family string) ([]apiMessage, error) {
	var images []apiContentPart
	flush := func() error {
		if len(images) == 0 {
			return nil
		}
		raw, err := json.Marshal(images)
		out, images = append(out, apiMessage{Role: "user", Content: raw}), nil
		return err
	}
	for i := range msgs {
		m := &msgs[i]
		wire, parts, err := transcodeMessage(m, family)
		if err == nil && m.Role != message.RoleTool {
			err = flush()
		}
		for _, wm := range wire {
			if err == nil {
				out, err = appendWire(out, wm)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("openaicompat: message %s: %w", m.ID, err)
		}
		images = append(images, parts...)
	}
	return out, flush()
}

func transcodeToolMessages(m *message.Message) ([]apiMessage, []apiContentPart, error) {
	var msgs []apiMessage
	var images []apiContentPart
	for _, p := range m.Parts {
		tr, ok := p.(*message.ToolResult)
		if !ok {
			return nil, nil, fmt.Errorf("unsupported part type %T in tool message", p)
		}
		msg, parts, err := toolResultMessage(tr)
		if err != nil {
			return nil, nil, err
		}
		msgs, images = append(msgs, msg), append(images, parts...)
	}
	return msgs, images, nil
}

// toolResultMessage returns the "tool" message of v, and a label and an image_url part for each image of v. The
// message has no error field, so a marker prefix carries IsError. Tool text can never forge the engine-context
// sentinel.
func toolResultMessage(v *message.ToolResult) (apiMessage, []apiContentPart, error) {
	lines, images, omitted := v.Split()
	id := wireCallID(v.CallID)
	var parts []apiContentPart
	if len(images) > 0 {
		lines = append(lines, fmt.Sprintf("[%d image attachment(s) attached below]", len(images)))
		label := fmt.Sprintf("[%d image attachment(s) of tool result %s]", len(images), id)
		parts = append(parts, apiContentPart{Type: "text", Text: prompt.NeutralizeEngineContextSentinel(label)})
	}
	for _, b := range images {
		url, err := blobURL(b)
		if err != nil {
			return apiMessage{}, nil, err
		}
		parts = append(parts, apiContentPart{Type: "image_url", ImageURL: &apiImageURL{URL: url}})
	}
	if note := message.OmittedNote(omitted); note != "" {
		lines = append(lines, note)
	}
	text := prompt.NeutralizeEngineContextSentinel(strings.Join(lines, "\n"))
	if v.IsError {
		text = "[tool error] " + text
	}
	raw, err := json.Marshal(text)
	return apiMessage{Role: "tool", ToolCallID: id, Content: raw}, parts, err
}
