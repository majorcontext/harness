package openai

import (
	"encoding/json"
	"strings"

	"go.majorcontext.com/harness/internal/message"
	"go.majorcontext.com/harness/internal/prompt"
)

// toolResultOutput returns the output of a function_call_output item: a string, or content parts when the result
// holds an image. The item has no error field, so a marker prefix carries IsError. Tool text can never forge the
// engine-context sentinel.
func toolResultOutput(v *message.ToolResult) (json.RawMessage, error) {
	lines, images, omitted := v.Split()
	text := prompt.NeutralizeEngineContextSentinel(strings.Join(lines, "\n"))
	if note := message.OmittedNote(omitted); note != "" {
		text = strings.TrimPrefix(text+"\n"+note, "\n")
	}
	if v.IsError {
		text = "[tool error] " + text
	}
	if len(images) == 0 {
		return json.Marshal(text)
	}
	parts := make([]apiContentPart, 0, len(images)+1)
	if text != "" {
		parts = append(parts, apiContentPart{Type: "input_text", Text: text})
	}
	for _, b := range images {
		part, err := transcodeBlob(b)
		if err != nil {
			return nil, err
		}
		parts = append(parts, part)
	}
	return json.Marshal(parts)
}
