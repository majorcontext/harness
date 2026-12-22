package e2e

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.majorcontext.com/harness/harnesstest"
	"go.majorcontext.com/harness/internal/testpoll"
	"go.majorcontext.com/harness/protocol"
	"go.majorcontext.com/harness/store"
)

// awaitStartWork waits until serve has finished what a start owes: the line
// that follows the opens of the stored sessions.
func awaitStartWork(t *testing.T, d *runtimeDriver) {
	t.Helper()
	done := func() bool {
		return strings.Contains(d.Stderr(), "opened stored sessions")
	}
	if !testpoll.UntilNoT(waitBound, done) {
		t.Fatalf("serve did not finish its start work\n%s", d.Stderr())
	}
}

// awaitLog waits until the stderr of serve holds each of wants. Serve writes
// stderr through a pipe that a goroutine of the test copies, so a line has no
// order against the HTTP reply that followed its write.
func awaitLog(t *testing.T, d *runtimeDriver, wants ...string) {
	t.Helper()
	has := func() bool {
		log := d.Stderr()
		for _, want := range wants {
			if !strings.Contains(log, want) {
				return false
			}
		}
		return true
	}
	if !testpoll.UntilNoT(waitBound, has) {
		t.Fatalf("serve did not log %q\n%s", wants, d.Stderr())
	}
}

func TestContractServeStartOpensOnlySessionsWithWork(t *testing.T) {
	skipShort(t)
	t.Parallel()
	fake := harnesstest.NewAnthropic(t, replyText("ok"))
	d := newServeDriverIn(t, writeGoalConfigWith(t, fake.URL(), scenarioConfig(nil)), nil, t.TempDir())
	id := runTurn(t, d, "go")
	before := d.view(t, id).HeadSeq
	d.Restart(t, false)
	awaitStartWork(t, d)
	d.Restart(t, false)
	awaitStartWork(t, d)
	if after := d.view(t, id).HeadSeq; after != before {
		t.Errorf("an idle session holds %d records after two starts, want the %d from before: a start opened it", after, before)
	}
}

func TestContractServeStartSkipsALogThatDoesNotReplay(t *testing.T) {
	skipShort(t)
	t.Parallel()
	fake := harnesstest.NewAnthropic(t, replyText("ok"))
	d := newServeDriverIn(t, writeGoalConfigWith(t, fake.URL(), scenarioConfig(nil)), nil, t.TempDir())
	id := runTurn(t, d, "go")
	d.Restart(t, false)
	bad := filepath.Join(d.store, "ses_unreadable")
	if err := os.MkdirAll(bad, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bad, "log.jsonl"), []byte("not a record\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d.Restart(t, false)
	awaitStartWork(t, d)
	if status, _ := d.do(t, http.MethodGet, "/health", nil); status != http.StatusOK {
		t.Errorf("/health = %d after a start with a log that does not replay, want 200", status)
	}
	if got := d.view(t, id).Status; got != "idle" {
		t.Errorf("the readable session is %q, want idle", got)
	}
	awaitLog(t, d, "ses_unreadable", "does not replay")
}

func TestContractListSkipsALogThatDoesNotReplay(t *testing.T) {
	skipShort(t)
	t.Parallel()
	fake := harnesstest.NewAnthropic(t, replyText("ok"))
	d := newServeDriverIn(t, writeGoalConfigWith(t, fake.URL(), scenarioConfig(nil)), nil, t.TempDir())
	id := runTurn(t, d, "go")
	first, err := os.ReadFile(filepath.Join(d.store, id, "log.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	line, _, _ := strings.Cut(string(first), "\n")
	bad := filepath.Join(d.store, "ses_torn")
	if err := os.MkdirAll(bad, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bad, "log.jsonl"), []byte(line+"\nnot a record\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var page struct {
		Sessions []struct {
			ID string `json:"id"`
		} `json:"sessions"`
	}
	d.expect(t, http.StatusOK, http.MethodGet, "/sessions", nil, &page)
	if len(page.Sessions) != 1 || page.Sessions[0].ID != id {
		t.Errorf("GET /sessions lists %+v, want only %s: a log that does not replay is skipped", page.Sessions, id)
	}
	awaitLog(t, d, "ses_torn")
}

func TestContractServeStartCatchesUpEveryStoredSession(t *testing.T) {
	skipShort(t)
	t.Parallel()
	fake := harnesstest.NewAnthropic(t, replyText("ok"))
	first := newServeDriverIn(t, writeGoalConfigWith(t, fake.URL(), scenarioConfig(nil)), nil, t.TempDir())
	a, b := runTurn(t, first, "one"), runTurn(t, first, "two")
	headA, headB := first.view(t, a).HeadSeq, first.view(t, b).HeadSeq
	first.proc.terminate(t)

	receiver := newSyncReceiver(t, nil)
	cfg := serveSyncConfig(t, fake, receiver.srv.URL)
	second := &runtimeDriver{store: first.store, workDir: first.workDir, serve: true, configPath: cfg, client: first.client,
		lastInput: map[string]string{}, lastTyped: map[string]string{}}
	second.start(t)
	caughtUp := func() bool {
		for id, head := range map[string]uint64{a: headA, b: headB} {
			if got, _ := receiver.store.Head(t.Context(), id); got != head {
				return false
			}
		}
		return true
	}
	if !testpoll.UntilNoT(waitBound, caughtUp) {
		t.Fatalf("the receiver did not get every record of both sessions\n%s", second.Stderr())
	}

	local := store.NewDiskStore(first.store)
	for _, id := range []string{a, b} {
		equalLogs(t, local, receiver.store, id)
	}
	for _, c := range receiver.snapshot() {
		if c.auth != "Bearer "+syncToken || c.batch.Epoch != 7 {
			t.Errorf("a batch came with %q under epoch %d, want the bearer token of the file under epoch 7", c.auth, c.batch.Epoch)
		}
	}
	if got := second.view(t, a).HeadSeq; got != headA {
		t.Errorf("session a holds %d records after the catch-up, want the %d from before: the catch-up opened it", got, headA)
	}
	if got := second.view(t, b).HeadSeq; got != headB {
		t.Errorf("session b holds %d records after the catch-up, want the %d from before", got, headB)
	}
}

func TestContractServeReplicatesASessionThatAnotherRuntimeWritesWhileItRuns(t *testing.T) {
	skipShort(t)
	t.Parallel()
	fake, receiver := harnesstest.NewAnthropic(t), newSyncReceiver(t, nil)
	d := &runtimeDriver{store: t.TempDir(), workDir: t.TempDir(), serve: true, configPath: serveSyncConfig(t, fake, receiver.srv.URL),
		client: wireClient(t, http.DefaultClient), lastInput: map[string]string{}, lastTyped: map[string]string{}}
	disk := store.NewDiskStore(d.store)
	seedSessions(t, disk, "s1")
	d.start(t)
	receiver.awaitCalls(t, 1)
	head := seedSessions(t, disk, "s2")["s2"]
	var page protocol.SessionPage
	synced := func() bool {
		d.expect(t, http.StatusOK, http.MethodGet, "/sessions", nil, &page)
		return len(page.Sessions) == 2 && !slices.ContainsFunc(page.Sessions, func(s protocol.Session) bool { return s.SyncedSeq != s.HeadSeq })
	}
	if !testpoll.UntilNoT(waitBound, synced) {
		t.Fatalf("GET /sessions = %+v, want synced_seq equal to head_seq for both sessions\n%s", page.Sessions, d.Stderr())
	}
	equalLogs(t, disk, receiver.store, "s2")
	if got, err := disk.Head(t.Context(), "s2"); err != nil || got != head {
		t.Errorf("session s2 head = %d, %v; want %d: serve appends nothing", got, err, head)
	}
}

func TestContractServeLogsItsStartAndEachCreate(t *testing.T) {
	skipShort(t)
	t.Parallel()
	fake := harnesstest.NewAnthropic(t, replyText("ok"))
	d := newServeDriverIn(t, writeGoalConfigWith(t, fake.URL(), scenarioConfig(nil)), nil, t.TempDir())
	id := d.Create(t)
	awaitLog(t, d, `"msg":"serve start"`, `"msg":"config: `, `"msg":"session created"`, `"session":"`+id+`"`)
}

// startServePortZero starts serve on `-addr 127.0.0.1:0` and returns it with
// the address that its "serve start" line reports.
func startServePortZero(t *testing.T, env map[string]string) *serveProc {
	t.Helper()
	token := newRunToken(t)
	cmd := exec.Command(harnessBin, "serve", "-addr", "127.0.0.1:0")
	cmd.Dir = t.TempDir()
	cmd.Env = cleanEnv(withToken(env, token))
	stderr := &lockedBuffer{}
	cmd.Stderr = stderr
	p := &serveProc{procGroup: startGroup(t, cmd), t: t, token: token, stderr: stderr}
	reported := func() bool {
		for _, line := range strings.Split(stderr.String(), "\n") {
			var rec struct{ Msg, Addr string }
			if json.Unmarshal([]byte(line), &rec) == nil && rec.Msg == "serve start" {
				p.addr = rec.Addr
				return true
			}
		}
		return false
	}
	if !testpoll.UntilNoT(waitBound, reported) {
		t.Fatalf("serve did not log its start\n%s", stderr.String())
	}
	return p
}

func TestContractServeAddrPortZeroReportsTheBoundPort(t *testing.T) {
	skipShort(t)
	t.Parallel()
	fake := harnesstest.NewAnthropic(t, replyText("ok"))
	cfg := writeGoalConfigWith(t, fake.URL(), scenarioConfig(pluginConfig(t, map[string]any{"serve": true})))
	p := startServePortZero(t, map[string]string{"HARNESS_SESSION_DIR": t.TempDir(), "HARNESS_CONFIG": cfg, "ANTHROPIC_API_KEY": "e2e-dummy-key"})
	host, port, err := net.SplitHostPort(p.addr)
	if err != nil || host != "127.0.0.1" || port == "0" {
		t.Fatalf("serve start reports addr %q for -addr 127.0.0.1:0, want 127.0.0.1 and the bound port\n%s", p.addr, p.stderr.String())
	}
	d := &runtimeDriver{store: t.TempDir(), serve: true, proc: p, wire: reportOf(t), client: wireClient(t, http.DefaultClient),
		lastInput: map[string]string{}, lastTyped: map[string]string{}}
	if status, _ := d.do(t, http.MethodGet, "/health", nil); status != http.StatusOK {
		t.Errorf("/health = %d on the reported address %s, want 200", status, p.addr)
	}
	runTurn(t, d, "go")
	want := "SERVE: http://" + p.addr + " TOKEN: " + p.token
	if reqs := fake.Requests(); len(reqs) == 0 || !harnesstest.TailContains(want)(reqs[0]) {
		t.Errorf("the plugin segment lacks %q: the plugin serve_url is not the bound address", want)
	}
}
