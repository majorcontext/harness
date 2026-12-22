package gates

import (
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"go.majorcontext.com/harness/internal/wirescrub"
)

var recordings = map[string]struct {
	wire  Wire
	files []string
}{
	"anthropic":   {AnthropicWire, []string{"anthropic.text.sse", "anthropic.tool.sse", "anthropic.tool-result.sse", "anthropic.thinking.sse", "anthropic.websearch.sse", "anthropic.websearch-error.sse", "anthropic.websearch-pause.sse", "anthropic.error.json", "anthropic.prefix-baseline.sse", "anthropic.prefix-compacted.error.json", "anthropic.prefix-dropped.sse", "anthropic.prefix-changed.error.json", "anthropic.toolchange-deferred.sse", "anthropic.toolchange-switch.sse", "anthropic.toolchange-back.sse"}},
	"chat":        {ChatWire, []string{"chat.text.sse", "chat.tool.sse", "chat.tool-result.sse", "chat.error.json"}},
	"responses":   {ResponsesWire, []string{"responses.text.sse", "responses.tool.sse", "responses.tool-result.sse", "responses.incomplete.sse", "responses.websearch.sse", "responses.error.json"}},
	"codexmodels": {CodexModelsWire, []string{"codexmodels.catalog.json"}},
	"claudecode":  {ClaudeCodeWire, []string{"claudecode.tool.jsonl", "claudecode.interrupt.jsonl", "claudecode.error.jsonl", "claudecode.question.jsonl", "claudecode.question-resume.jsonl", "claudecode.partial.jsonl", "claudecode.websearch.jsonl", "claudecode.toolsearch.jsonl", "claudecode.unknown-refused.jsonl"}},
	"antigravity": {AntigravityWire, []string{"antigravity.tool.jsonl", "antigravity.cancel.jsonl", "antigravity.resume.jsonl", "antigravity.logged-out.jsonl"}},
}

func loadAllowed(t *testing.T) *Allowed {
	t.Helper()
	data, err := os.ReadFile("../../testdata/wire/allowed.txt")
	if err != nil {
		t.Fatal(err)
	}
	a, err := ParseAllowed(data)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func realShape(t *testing.T, name string) Shape {
	t.Helper()
	rec := recordings[name]
	s, err := RecordedShape(os.DirFS("../../testdata/wire"), rec.wire, rec.files)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRecordingsHoldNoSecretOrIdentifier(t *testing.T) {
	for name, rec := range recordings {
		for _, f := range rec.files {
			data, err := os.ReadFile("../../testdata/wire/" + f)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if leaks := wirescrub.Leaks(data); len(leaks) > 0 {
				t.Errorf("%s holds %s", f, strings.Join(leaks, "; "))
			}
		}
	}
}

func TestScrubberMasksAnAccountIdentifier(t *testing.T) {
	raw := []byte(`{"safety_identifier":"user-Zq7Kd2Lm9XvB4nR8sT1wYc3H","note":"user-Zq7Kd2Lm9XvB4nR8sT1wYc3H"}`)
	if len(wirescrub.Leaks(raw)) == 0 {
		t.Error("Leaks finds no account identifier in the raw stream")
	}
	if leaks := wirescrub.Leaks(wirescrub.New().Bytes(raw)); len(leaks) > 0 {
		t.Errorf("a scrubbed stream still holds %v", leaks)
	}
}

func TestWireDoublesMatchTheRealWire(t *testing.T) {
	allowed := loadAllowed(t)
	t.Run("parsers read only fields the real wire sends", func(t *testing.T) {
		reads, err := ParserReads(os.DirFS("../.."))
		if err != nil {
			t.Fatal(err)
		}
		for name := range recordings {
			for _, d := range ParserDifferences(name, realShape(t, name), reads, allowed) {
				t.Error(d)
			}
		}
	})
	t.Run("fakes emit only what the real wire sends", func(t *testing.T) {
		fakes := map[string]Shape{
			"anthropic":   fakeAnthropicShape(t),
			"chat":        fakeChatShape(t),
			"responses":   fakeResponsesShape(t),
			"claudecode":  fakeClaudeShape(t),
			"codexmodels": fakeCodexModelsShape(t),
			"antigravity": fakeAgyShape(t),
		}
		for name, fake := range fakes {
			for _, d := range FakeDifferences(name, realShape(t, name), fake, allowed) {
				t.Error(d)
			}
		}
	})
	if t.Failed() {
		return
	}
	for _, line := range allowed.Unused() {
		t.Errorf("testdata/wire/allowed.txt: no check needs %q", line)
	}
}

func TestCaseReadsRefusesUnreadableDecodes(t *testing.T) {
	const head = "package p\n\nimport \"encoding/json\"\n\ntype named struct{ A string `json:\"a\"` }\n\n"
	for name, body := range map[string]string{
		"named type":     "func f(k string, d []byte) {\n\tswitch k {\n\tcase \"x\":\n\t\tvar ev named\n\t\t_ = json.Unmarshal(d, &ev)\n\t}\n}\n",
		"pointer target": "func f(k string, d []byte) {\n\tswitch k {\n\tcase \"x\":\n\t\tev := &named{}\n\t\t_ = json.Unmarshal(d, ev)\n\t}\n}\n",
		"no struct":      "func f(k string, d []byte, ev any) {\n\tswitch k {\n\tcase \"x\":\n\t\t_ = json.Unmarshal(d, &ev)\n\t}\n}\n",
	} {
		t.Run(name, func(t *testing.T) {
			fsys := fstest.MapFS{"p/p.go": {Data: []byte(head + body)}}
			if _, err := CaseReads(fsys, "p", "p.go", "f"); err == nil {
				t.Fatal("want an error")
			}
		})
	}
	ok := head + "func f(k string, d []byte) {\n\tswitch k {\n\tcase \"x\":\n\t\tvar ev struct{ A string `json:\"a\"` }\n\t\t_ = json.Unmarshal(d, &ev)\n\t}\n}\n"
	got, err := CaseReads(fstest.MapFS{"p/p.go": {Data: []byte(ok)}}, "p", "p.go", "f")
	if err != nil || len(got["x"]) != 1 {
		t.Fatalf("got %v, %v", got, err)
	}
}
