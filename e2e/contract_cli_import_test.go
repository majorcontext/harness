package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/majorcontext/harness/protocol"
)

// importLines returns n SyncBatch lines of session s, each with one record and two blobs.
func importLines(t *testing.T, n int) []string {
	t.Helper()
	var lines []string
	for i := range n {
		b := protocol.SyncBatch{Epoch: 1, Session: "s", FromSeq: uint64(i + 1),
			Records: [][]byte{fmt.Appendf(nil, `{"r":%d}`, i)},
			Blobs:   map[string][]byte{fmt.Sprintf("a%d", i): []byte("a"), fmt.Sprintf("b%d", i): []byte("b")}}
		data, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(data))
	}
	return lines
}

// runImport runs `harness sessions import -dir dir` with stdin and returns its stdout, stderr, and exit code.
func runImport(t *testing.T, dir, stdin string) (stdout, stderr string, code int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), waitBound)
	defer cancel()
	cmd := exec.CommandContext(ctx, harnessBin, "sessions", "import", "-dir", dir)
	cmd.Dir = t.TempDir()
	cmd.Env = cleanEnv(nil)
	var out, errOut bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(stdin), &out, &errOut
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		code = exit.ExitCode()
	case err != nil:
		t.Fatalf("sessions import: %v", err)
	}
	return out.String(), errOut.String(), code
}

func TestContractCLISessionsImportThatStopsMidwayIsRefusedUntilTheDirectoryIsEmpty(t *testing.T) {
	skipShort(t)
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "sessions")
	lines := importLines(t, 3)
	stream := strings.Join(lines, "\n") + "\n"
	if out, _, code := runImport(t, dir, lines[0]+"\n"+lines[1]+"\nnot a batch\n"); code == 0 || out != "" {
		t.Fatalf("an import that stops after 2 batches = exit %d, stdout %q; want a failure and no summary", code, out)
	}
	if _, errOut, code := runImport(t, dir, stream); code == 0 || !strings.Contains(errOut, "is not empty") {
		t.Fatalf("an import into the directory of a stopped import = exit %d, stderr %q; want a refusal", code, errOut)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	out, errOut, code := runImport(t, dir, stream)
	if code != 0 || !strings.Contains(out, "imported 1 sessions, 3 records, 6 blobs") {
		t.Fatalf("an import into the emptied directory = exit %d, stdout %q, stderr %q; want every batch", code, out, errOut)
	}
	if log, err := os.ReadFile(filepath.Join(dir, "s", "log.jsonl")); err != nil || strings.Count(string(log), "\n") != 3 {
		t.Fatalf("log = %q, %v; want 3 records", log, err)
	}
}
