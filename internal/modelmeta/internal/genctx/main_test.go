package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the golden file")

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestGenerateGolden pins the whole output for a fixed catalog: sorted keys,
// zero-context exclusion, bedrock key normalization with the smallest window
// winning a collision, last-segment fireworks keys, Gemini-only vertex keys,
// and an override replacing a models.dev value.
func TestGenerateGolden(t *testing.T) {
	code, notes, err := generate(readFile(t, "testdata/catalog.json"), readFile(t, "testdata/overrides.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	const golden = "testdata/context_windows_gen.golden"
	if *update {
		if err := os.WriteFile(golden, code, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if want := readFile(t, golden); !bytes.Equal(code, want) {
		t.Errorf("generated output differs from %s; rerun with -update and review the diff\ngot:\n%s", golden, code)
	}
	wantNotes := []string{
		`bifrostFireworksContextWindows["open-b"] override repeats models.dev value 512000`,
		`openaiContextWindows["gpt-x"] override 300000 shadows models.dev value 400000`,
	}
	if strings.Join(notes, "\n") != strings.Join(wantNotes, "\n") {
		t.Errorf("notes = %q; want %q", notes, wantNotes)
	}
}

func TestGenerateRejectsUnknownOverrideTable(t *testing.T) {
	_, _, err := generate(readFile(t, "testdata/catalog.json"), []byte(`{"nopeContextWindows":{"m":{"context":1}}}`), nil)
	if err == nil {
		t.Fatal("generate accepted an override for an unknown table")
	}
}

func TestGenerateRejectsMissingProvider(t *testing.T) {
	_, _, err := generate([]byte(`{}`), []byte(`{}`), nil)
	if err == nil {
		t.Fatal("generate accepted a catalog with no providers")
	}
}

// TestGenerateInfoGolden pins the model facts for a fixed catalog: the removal of the latest suffix,
// the listed flag for a deprecated model and a model without tool calls, the mapping of none, toggle,
// and budget_tokens to the levels of harness, the levels of a model with reasoning and no usable
// option, an empty list for a model without reasoning, and the provider display names.
func TestGenerateInfoGolden(t *testing.T) {
	code, _, err := generateInfo(readFile(t, "testdata/catalog.json"), readFile(t, "testdata/overrides.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	const golden = "testdata/model_info_gen.golden"
	if *update {
		if err := os.WriteFile(golden, code, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if want := readFile(t, golden); !bytes.Equal(code, want) {
		t.Errorf("generated output differs from %s; rerun with -update and review the diff\ngot:\n%s", golden, code)
	}
}

func TestGenerateRejectsUnknownOffType(t *testing.T) {
	ovr := `{"anthropicThinkingCanBeDisabled":{"claude-a-4":{"offType":"enabled"}}}`
	if _, _, err := generateInfo(readFile(t, "testdata/catalog.json"), []byte(ovr), nil); err == nil {
		t.Fatal("generateInfo accepted an unknown offType")
	}
}

func TestGenerateRejectsOffTypeOutsideThinkingDisableTable(t *testing.T) {
	ovr := `{"thinkingOffByDefault":{"claude-off":{"offType":"between_tools"}}}`
	if _, _, err := generate(readFile(t, "testdata/catalog.json"), []byte(ovr), nil); err == nil {
		t.Fatal("generate accepted offType in a table that is not a thinking-disable table")
	}
}

func TestGenerateEmitsEmptyOffTypeMapWhenNoEntryNamesOne(t *testing.T) {
	ovr := `{"anthropicThinkingCanBeDisabled":{"claude-a-4":{"offType":"disabled"}}}`
	code, _, err := generateInfo(readFile(t, "testdata/catalog.json"), []byte(ovr), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(code), "var anthropicThinkingOffType = map[string]string{}") {
		t.Errorf("generated source has no empty anthropicThinkingOffType map:\n%s", code)
	}
}

func TestGenerateRejectsOffTypeInTheTableOfAnotherProvider(t *testing.T) {
	ovr := `{"openaiThinkingCanBeDisabled":{"gpt-x-new":{"offType":"between_tools"}}}`
	if _, _, err := generateInfo(readFile(t, "testdata/catalog.json"), []byte(ovr), nil); err == nil {
		t.Fatal("generateInfo accepted offType in a table that no code reads")
	}
}

// TestGenerateKeepsModelsThatLeftTheCatalog pins the carry-forward: a model
// that the previous output holds and the catalog lacks keeps its
// window and its facts, such as an image-input rule, and its info row becomes
// unlisted. A model that the catalog still lists takes the catalog value.
func TestGenerateKeepsModelsThatLeftTheCatalog(t *testing.T) {
	cat, ovr := readFile(t, "testdata/catalog.json"), readFile(t, "testdata/overrides.json")
	prevCode, _, err := generate(cat, ovr, nil)
	if err != nil {
		t.Fatal(err)
	}
	prevInfo, _, err := generateInfo(cat, ovr, nil)
	if err != nil {
		t.Fatal(err)
	}
	var full map[string]map[string]any
	if err := json.Unmarshal(cat, &full); err != nil {
		t.Fatal(err)
	}
	delete(full["openai"]["models"].(map[string]any), "gpt-x-new")
	delete(full["anthropic"]["models"].(map[string]any), "claude-a-4")
	trimmed, err := json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	code, _, err := generate(trimmed, ovr, prevCode)
	if err != nil {
		t.Fatal(err)
	}
	info, _, err := generateInfo(trimmed, ovr, prevInfo)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(code, prevCode) {
		t.Errorf("windows changed after a model left the catalog\ngot:\n%s", code)
	}
	for _, id := range []string{"gpt-x-new", "claude-a-4"} {
		var row string
		for _, l := range strings.Split(string(info), "\n") {
			if strings.HasPrefix(strings.TrimSpace(l), `"`+id+`":`) {
				row = l
			}
		}
		if row == "" || !strings.Contains(row, "listed: false") || strings.Contains(row, "listed: true") {
			t.Errorf("%s row = %q; want it kept with listed false", id, row)
		}
	}
}
