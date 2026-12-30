package modelapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"testing"

	"go.majorcontext.com/harness/protocol"

	"go.majorcontext.com/harness/internal/message"
	"go.majorcontext.com/harness/internal/turn"
)

func TestRequestMapsABlobPartToItsBytes(t *testing.T) {
	blobs := map[string][]byte{"k": []byte("png")}
	read := func(_ context.Context, key string) ([]byte, error) {
		if b, ok := blobs[key]; ok {
			return b, nil
		}
		return nil, errors.New("no blob " + key)
	}
	history := []protocol.LogMessage{{Role: protocol.RoleUser, Parts: []protocol.LogPart{
		{Type: protocol.LogPartText, Text: "look"}, {Type: protocol.LogPartBlob, MediaType: "image/png", BlobKey: "k", Bytes: 3}}}}
	got, err := (&Backend{log: slog.Default()}).request(context.Background(), turn.Request{Model: "codex/gpt-5", History: history, Blob: read})
	if err != nil {
		t.Fatal(err)
	}
	want := message.Parts{&message.Text{Text: "look"}, &message.Blob{MediaType: "image/png", Data: []byte("png")}}
	if !reflect.DeepEqual(got.Messages[0].Parts, want) {
		t.Errorf("parts = %+v, want %+v", got.Messages[0].Parts, want)
	}
	history[0].Parts[1].BlobKey = "gone"
	if _, err := (&Backend{log: slog.Default()}).request(context.Background(), turn.Request{Model: "codex/gpt-5", History: history, Blob: read}); err == nil {
		t.Error("request with a missing blob = nil, want the read error")
	}
}

func TestRequestSendsAToolResultImageOnlyToAModelThatSeesImages(t *testing.T) {
	read := func(context.Context, string) ([]byte, error) { return []byte("png"), nil }
	history := []protocol.LogMessage{{Role: protocol.RoleTool, Parts: []protocol.LogPart{{Type: protocol.LogPartToolResult, CallID: "c1", Text: "shot",
		Blobs: []protocol.LogPart{{MediaType: "image/png", BlobKey: "k", Bytes: 3}}}}}}
	image := &message.Blob{MediaType: "image/png", Data: []byte("png")}
	note := &message.Text{Text: "[1 image attachment(s) omitted: this model cannot see images]"}
	for model, want := range map[string]message.Part{"openai/gpt-5": image, "bifrost/unknown-model": image, "openai/o3-mini": note} {
		got, err := (&Backend{log: slog.Default()}).request(context.Background(), turn.Request{Model: model, History: history, Blob: read})
		if err != nil {
			t.Fatal(err)
		}
		content := got.Messages[0].Parts[0].(*message.ToolResult).Content
		if !reflect.DeepEqual(content, message.Parts{&message.Text{Text: "shot"}, want}) {
			t.Errorf("%s: content = %+v, want the text and %+v", model, content, want)
		}
	}
}

func TestToolArgumentsRoundTrip(t *testing.T) {
	for _, raw := range []string{`{"a":1}`, `{ "a": "<&>" }`} {
		m := fromMessage(&message.Message{Parts: message.Parts{&message.ToolCall{CallID: "c1", Name: "x", Arguments: json.RawMessage(raw)}}})
		data, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		var persisted protocol.LogMessage
		if err := json.Unmarshal(data, &persisted); err != nil {
			t.Fatal(err)
		}
		if got := persisted.Parts[0].ArgumentsText; (got != "") != (raw != `{"a":1}`) {
			t.Errorf("arguments_text = %q for %q", got, raw)
		}
		got, err := (&Backend{}).toMessage(context.Background(), turn.Request{}, persisted)
		if err != nil {
			t.Fatal(err)
		}
		if args := string(got.Parts[0].(*message.ToolCall).Arguments); args != raw {
			t.Errorf("arguments = %q, want %q", args, raw)
		}
	}
}

func TestFromMessageDropsToolArgumentsThatAreNotJSON(t *testing.T) {
	m := fromMessage(&message.Message{Role: message.RoleAssistant, Parts: message.Parts{
		&message.ToolCall{CallID: "c1", Name: "x", Arguments: []byte(`{"a":"b`)}}})
	if got := m.Parts[0].Arguments; got != nil {
		t.Errorf("arguments = %s, want none", got)
	}
}
