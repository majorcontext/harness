package openaicompat

import (
	"encoding/base64"
	"encoding/json"
	"testing"

	"go.majorcontext.com/harness/internal/message"
)

func TestTranscodeToolResultSendsImagesAfterToolMessages(t *testing.T) {
	png := &message.Blob{MediaType: "image/png", Data: tinyPNG(t)}
	image := `{"type":"image_url","image_url":{"url":"data:image/png;base64,` + base64.StdEncoding.EncodeToString(png.Data) + `"}}`
	call := func(id string) message.Part {
		return &message.ToolCall{CallID: id, Name: "shot", Arguments: json.RawMessage(`{}`)}
	}
	out := mustTranscode(t, baseRequest(
		message.Message{Role: message.RoleAssistant, Parts: message.Parts{call("call_mix"), call("call_txt")}},
		message.Message{Role: message.RoleAssistant, Parts: message.Parts{call("call_img")}},
		message.Message{Role: message.RoleTool, Parts: message.Parts{
			&message.ToolResult{CallID: "call_mix", IsError: true, Content: message.Parts{&message.Text{Text: "captured"}, png, &message.Blob{MediaType: "audio/wav", Data: []byte("RIFF")}, png}},
			&message.ToolResult{CallID: "call_txt", Content: message.Parts{&message.Text{Text: "plain"}}}}},
		message.Message{Role: message.RoleTool, Parts: message.Parts{&message.ToolResult{CallID: "call_img", Content: message.Parts{png}}}},
		message.Message{Role: message.RoleAssistant, Parts: message.Parts{&message.Text{Text: "seen"}}},
	))
	for i, want := range []string{
		`{"role":"tool","content":"[tool error] captured\n[2 image attachment(s) attached below]\n[1 attachment(s) omitted: \"audio/wav\"]","tool_call_id":"call_mix"}`,
		`{"role":"tool","content":"plain","tool_call_id":"call_txt"}`,
		`{"role":"tool","content":"[1 image attachment(s) attached below]","tool_call_id":"call_img"}`,
		`{"role":"user","content":[{"type":"text","text":"[2 image attachment(s) of tool result call_mix]"},` + image + `,` + image + `,{"type":"text","text":"[1 image attachment(s) of tool result call_img]"},` + image + `]}`,
		`{"role":"assistant","content":"seen"}`,
	} {
		if got := string(marshalRaw(t, &out.Messages[min(2+i, len(out.Messages)-1)])); got != want {
			t.Errorf("message %d = %s\nwant %s", 2+i, got, want)
		}
	}
}
