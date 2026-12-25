package e2e

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"go.majorcontext.com/harness"
	"go.majorcontext.com/harness/config"
	"go.majorcontext.com/harness/harnesstest"
	"go.majorcontext.com/harness/internal/testhook"
	"go.majorcontext.com/harness/protocol"
	"go.majorcontext.com/harness/store"
)

const skillUpdateMarker = "The embedded skills changed after the system prompt was written."

// editableSkills is a SkillSource that a test changes between turns.
type editableSkills struct {
	mu    sync.Mutex
	infos []harness.SkillInfo
	err   error
	// failNext is the number of the next List calls that fail.
	failNext int
}

func (e *editableSkills) set(err error, infos ...harness.SkillInfo) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.infos, e.err = infos, err
}

func (e *editableSkills) List(context.Context, string) ([]harness.SkillInfo, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.failNext > 0 {
		e.failNext--
		return nil, errors.New("database down")
	}
	return append([]harness.SkillInfo(nil), e.infos...), e.err
}

func (e *editableSkills) Read(_ context.Context, _, name, _ string) ([]byte, error) {
	return []byte("# " + name + "\nbody of " + name + "\n"), nil
}

var (
	skillRefunds = harness.SkillInfo{Name: "refunds", Description: "Process refund requests"}
	skillInvoice = harness.SkillInfo{Name: "invoices", Description: "Explain an invoice"}
)

func skillsAnthropicRuntime(t *testing.T, log *slog.Logger, src harness.SkillSource, steps ...harnesstest.Step) (*harness.Runtime, *harnesstest.Server) {
	t.Helper()
	fake := harnesstest.NewAnthropic(t, steps...)
	return skillsRuntimeOn(t, store.NewMemStore(), fake, log, src), fake
}

// skillsRuntimeOn returns a runtime over st that sends its requests to fake.
func skillsRuntimeOn(t *testing.T, st harness.Store, fake *harnesstest.Server, log *slog.Logger, src harness.SkillSource) *harness.Runtime {
	t.Helper()
	opts := harness.Options{Store: st, Logger: log, Skills: src, Getenv: func(string) string { return "k" }, Config: config.Config{
		ContextWindowTokens: 100000,
		Providers:           map[string]config.Provider{"anthropic": {BaseURL: fake.URL(), APIKeyEnv: "SKILLS_KEY"}}}}
	testhook.Hooks.AwaitSessionMCP(&opts)
	r, err := harness.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(context.Background()) })
	return r
}

func anthropicSkillSession(t *testing.T, r *harness.Runtime) *harness.Session {
	t.Helper()
	s, err := r.Create(t.Context(), protocol.CreateSession{ID: "s1", Model: "anthropic/claude-sonnet-5-5"})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func okReplies(n int) []harnesstest.Step {
	var out []harnesstest.Step
	for range n {
		out = append(out, harnesstest.Step{Name: "ok", Reply: harnesstest.Reply{Text: "ok"}})
	}
	return out
}

// updates counts the skill update segments in the messages of r.
func updates(r harnesstest.Request) int {
	n := 0
	for _, m := range r.Messages {
		for _, p := range m.Parts {
			n += strings.Count(p.Text, skillUpdateMarker)
		}
	}
	return n
}

// stableCache fails when request i does not keep the cached prefix of request i-1: the system prompt, the tool
// specs, every message of the request before, and the cache markers of the system prompt and the newest message.
func stableCache(t *testing.T, reqs []harnesstest.Request) {
	t.Helper()
	for i, req := range reqs {
		last := len(req.Messages) - 1
		want := []harnesstest.CacheBreakpoint{{Message: -1}, {Message: last, Block: len(req.Messages[last].Parts) - 1}}
		if !reflect.DeepEqual(req.CacheBreakpoints, want) {
			t.Errorf("request %d cache breakpoints = %+v, want %+v", i+1, req.CacheBreakpoints, want)
		}
		if i == 0 {
			continue
		}
		prev := reqs[i-1]
		if req.System != reqs[0].System || !reflect.DeepEqual(req.Tools, reqs[0].Tools) || !reflect.DeepEqual(req.ToolSpecs, reqs[0].ToolSpecs) {
			t.Errorf("request %d changed the system prompt or the tools of request 1", i+1)
		}
		if len(req.Messages) < len(prev.Messages) || !reflect.DeepEqual(req.Messages[:len(prev.Messages)], prev.Messages) {
			t.Errorf("request %d does not begin with the messages of request %d:\n%+v\n---\n%+v", i+1, i, req.Messages, prev.Messages)
		}
	}
}

func TestContractRuntimeSkillsRefresh(t *testing.T) {
	skipShort(t)
	t.Run("a_skill_added_mid_session_is_announced_once_after_the_history_and_loads", rowASkillAddedMidSessionIsAnnouncedOnceAfterTheHistoryAndLoads)
	t.Run("an_unchanged_skill_list_adds_no_segment", rowAnUnchangedSkillListAddsNoSegment)
	t.Run("a_removed_skill_is_named_once_and_load_skill_fails_for_it", rowARemovedSkillIsNamedOnceAndLoadSkillFailsForIt)
	t.Run("a_failed_list_keeps_the_last_skills_and_adds_no_segment", rowAFailedListKeepsTheLastSkillsAndAddsNoSegment)
	t.Run("a_skill_added_after_a_reopen_is_pinned_after_the_history", rowASkillAddedAfterAReopenIsPinnedAfterTheHistory)
	t.Run("a_pin_stays_in_place_when_a_new_runtime_opens_the_session", rowAPinStaysInPlaceWhenANewRuntimeOpensTheSession)
	t.Run("a_skill_added_after_a_reopen_follows_the_new_input_and_the_mcp_notice_stays_where_it_was", rowASkillAddedAfterAReopenKeepsAnMCPNoticeInPlace)
	t.Run("a_reopened_session_keeps_the_skills_of_its_declared_prompt_and_its_update", rowAReopenedSessionKeepsTheSkillsOfItsDeclaredPromptAndItsUpdate)
	t.Run("a_failed_list_at_the_first_refresh_of_a_reopened_session_keeps_the_declared_skills", rowAFailedListAtTheFirstRefreshOfAReopenedSessionKeepsTheDeclaredSkills)
	t.Run("a_failed_list_at_the_first_refresh_of_a_session_keeps_the_declared_skills", rowAFailedListAtTheFirstRefreshOfASessionKeepsTheDeclaredSkills)
	t.Run("a_compaction_between_turns_lists_the_changed_skills_and_drops_the_update_that_it_states", rowACompactionBetweenTurnsListsTheChangedSkillsAndDropsTheUpdateThatItStates)
	t.Run("a_compaction_between_turns_drops_the_cleared_skills_text_that_the_new_list_states", rowACompactionBetweenTurnsDropsTheClearedSkillsText)
	t.Run("a_restart_with_the_skills_unchanged_sends_the_same_bytes_and_records_no_update", rowARestartWithTheSkillsUnchangedRecordsNoUpdate)
}

func rowASkillAddedMidSessionIsAnnouncedOnceAfterTheHistoryAndLoads(t *testing.T) {
	t.Parallel()
	src := &editableSkills{}
	src.set(nil, skillRefunds)
	steps := append(okReplies(3), harnesstest.Step{Name: "load", Reply: harnesstest.Reply{ToolCalls: []harnesstest.ToolCall{{ID: "c1", Name: "load_skill", Input: map[string]any{"name": "invoices"}}}}},
		harnesstest.Step{Name: "done", Reply: harnesstest.Reply{Text: "done"}})
	r, fake := skillsAnthropicRuntime(t, nil, src, steps...)
	s := anthropicSkillSession(t, r)
	sessionMCPTurn(t, s, "a", "one")
	src.set(nil, skillRefunds, skillInvoice)
	sessionMCPTurn(t, s, "b", "two")
	sessionMCPTurn(t, s, "c", "three")
	sessionMCPTurn(t, s, "d", "load it")
	reqs := fake.Requests()
	if len(reqs) != 5 {
		t.Fatalf("model requests = %d, want 5", len(reqs))
	}
	stableCache(t, reqs)
	for i, want := range []int{0, 1, 1, 1, 1} {
		if got := updates(reqs[i]); got != want {
			t.Errorf("request %d holds %d skill updates, want %d", i+1, got, want)
		}
	}
	if strings.Contains(reqs[0].System, "invoices") {
		t.Errorf("the first system prompt lists the new skill: %s", reqs[0].System)
	}
	if got := requestText(reqs[1]); !strings.Contains(got, "invoices — Explain an invoice (load with load_skill)") {
		t.Errorf("request 2 does not list the new skill: %s", got)
	}
	if got := requestText(reqs[4]); !strings.Contains(got, "body of invoices") {
		t.Errorf("request 5 does not hold the loaded skill: %s", got)
	}
}

func rowAnUnchangedSkillListAddsNoSegment(t *testing.T) {
	t.Parallel()
	src := &editableSkills{}
	src.set(nil, skillRefunds)
	r, fake := skillsAnthropicRuntime(t, nil, src, okReplies(3)...)
	s := anthropicSkillSession(t, r)
	for _, id := range []string{"a", "b", "c"} {
		sessionMCPTurn(t, s, id, "go")
	}
	reqs := fake.Requests()
	stableCache(t, reqs)
	for i, req := range reqs {
		if updates(req) != 0 || len(req.Messages) != 2*i+1 {
			t.Errorf("request %d: %d skill updates and %d messages, want none and %d", i+1, updates(req), len(req.Messages), 2*i+1)
		}
		for _, m := range req.Messages {
			if len(m.Parts) != 1 {
				t.Errorf("request %d: a message has %d parts, want 1", i+1, len(m.Parts))
			}
		}
	}
}

func rowARemovedSkillIsNamedOnceAndLoadSkillFailsForIt(t *testing.T) {
	t.Parallel()
	src := &editableSkills{}
	src.set(nil, skillRefunds, skillInvoice)
	steps := append(okReplies(1), harnesstest.Step{Name: "load", Reply: harnesstest.Reply{ToolCalls: []harnesstest.ToolCall{{ID: "c1", Name: "load_skill", Input: map[string]any{"name": "invoices"}}}}},
		harnesstest.Step{Name: "done", Reply: harnesstest.Reply{Text: "done"}})
	r, fake := skillsAnthropicRuntime(t, nil, src, steps...)
	s := anthropicSkillSession(t, r)
	sessionMCPTurn(t, s, "a", "one")
	src.set(nil, skillRefunds)
	sessionMCPTurn(t, s, "b", "load it")
	reqs := fake.Requests()
	stableCache(t, reqs)
	if updates(reqs[1]) != 1 || updates(reqs[2]) != 1 {
		t.Errorf("skill updates = %d and %d, want 1 and 1", updates(reqs[1]), updates(reqs[2]))
	}
	if got := requestText(reqs[1]); !strings.Contains(got, "Removed, so load_skill fails for them: invoices.") {
		t.Errorf("request 2 does not name the removed skill: %s", got)
	}
	if got := requestText(reqs[2]); !strings.Contains(got, "unknown skill invoices") {
		t.Errorf("request 3 does not hold the load error: %s", got)
	}
}

func rowAFailedListKeepsTheLastSkillsAndAddsNoSegment(t *testing.T) {
	t.Parallel()
	src := &editableSkills{}
	src.set(nil, skillRefunds)
	steps := append(okReplies(1), harnesstest.Step{Name: "load", Reply: harnesstest.Reply{ToolCalls: []harnesstest.ToolCall{{ID: "c1", Name: "load_skill", Input: map[string]any{"name": "refunds"}}}}},
		harnesstest.Step{Name: "done", Reply: harnesstest.Reply{Text: "done"}})
	r, fake := skillsAnthropicRuntime(t, nil, src, steps...)
	s := anthropicSkillSession(t, r)
	sessionMCPTurn(t, s, "a", "one")
	src.set(errors.New("database down"))
	sessionMCPTurn(t, s, "b", "load it")
	reqs := fake.Requests()
	stableCache(t, reqs)
	for i, req := range reqs {
		if updates(req) != 0 {
			t.Errorf("request %d holds a skill update", i+1)
		}
	}
	if got := requestText(reqs[2]); !strings.Contains(got, "body of refunds") {
		t.Errorf("request 3 does not hold the loaded skill: %s", got)
	}
}

func rowAReopenedSessionKeepsTheSkillsOfItsDeclaredPromptAndItsUpdate(t *testing.T) {
	t.Parallel()
	src := &editableSkills{}
	src.set(nil, skillRefunds)
	r, fake := skillsAnthropicRuntime(t, nil, src, okReplies(3)...)
	s := anthropicSkillSession(t, r)
	sessionMCPTurn(t, s, "a", "one")
	src.set(nil, skillRefunds, skillInvoice)
	sessionMCPTurn(t, s, "b", "two")
	if err := s.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
	s, err := r.Open(t.Context(), "s1")
	if err != nil {
		t.Fatal(err)
	}
	sessionMCPTurn(t, s, "c", "three")
	reqs := fake.Requests()
	if updates(reqs[1]) != 1 || updates(reqs[2]) != 1 {
		t.Errorf("skill updates = %d, then %d after the reopen, want 1, then 1 (the recorded pin, no new one)", updates(reqs[1]), updates(reqs[2]))
	}
	if reqs[2].System != reqs[0].System || strings.Contains(reqs[2].System, "invoices") {
		t.Errorf("the system prompt after the reopen differs from the declared prompt, or lists the new skill:\n%s", reqs[2].System)
	}
}

func rowACompactionBetweenTurnsListsTheChangedSkillsAndDropsTheUpdateThatItStates(t *testing.T) {
	keep := 1
	t.Parallel()
	src := &editableSkills{}
	src.set(nil, skillRefunds)
	steps := append(okReplies(2), harnesstest.Step{Name: "summary", Match: summaryRequest, Reply: harnesstest.Reply{Text: "gist"}})
	r, fake := skillsAnthropicRuntime(t, nil, src, append(steps, okReplies(2)...)...)
	s := anthropicSkillSession(t, r)
	sessionMCPTurn(t, s, "a", "one")
	src.set(nil, skillRefunds, skillInvoice)
	sessionMCPTurn(t, s, "b", "two")
	if _, err := s.Compact(t.Context(), protocol.Compact{KeepTurns: &keep}); err != nil {
		t.Fatal(err)
	}
	sessionMCPTurn(t, s, "c", "three")
	sessionMCPTurn(t, s, "d", "four")
	reqs := fake.Requests()
	if len(reqs) != 5 {
		t.Fatalf("model requests = %d, want 5", len(reqs))
	}
	if reqs[1].System != reqs[0].System || strings.Contains(reqs[1].System, "invoices") {
		t.Errorf("a call between declarations changed the system prompt:\n%s", reqs[1].System)
	}
	if !strings.Contains(reqs[3].System, "invoices — Explain an invoice (load with load_skill)") {
		t.Errorf("the system prompt after the compaction lacks the new skill:\n%s", reqs[3].System)
	}
	if updates(reqs[1]) != 1 || updates(reqs[3]) != 0 || updates(reqs[4]) != 0 {
		t.Errorf("skill updates = %d, then %d after the compaction, then %d: the new system prompt lists the same skills, so the update leaves the history", updates(reqs[1]), updates(reqs[3]), updates(reqs[4]))
	}
}

func rowACompactionBetweenTurnsDropsTheClearedSkillsText(t *testing.T) {
	keep := 1
	t.Parallel()
	src := &editableSkills{}
	src.set(nil, skillRefunds)
	steps := append(okReplies(3), harnesstest.Step{Name: "summary", Match: summaryRequest, Reply: harnesstest.Reply{Text: "gist"}})
	r, fake := skillsAnthropicRuntime(t, nil, src, append(steps, okReplies(1)...)...)
	s := anthropicSkillSession(t, r)
	sessionMCPTurn(t, s, "a", "one")
	src.set(nil, skillRefunds, skillInvoice)
	sessionMCPTurn(t, s, "b", "two")
	src.set(nil, skillRefunds)
	sessionMCPTurn(t, s, "c", "three")
	if _, err := s.Compact(t.Context(), protocol.Compact{KeepTurns: &keep}); err != nil {
		t.Fatal(err)
	}
	sessionMCPTurn(t, s, "d", "four")
	reqs := fake.Requests()
	if len(reqs) != 5 {
		t.Fatalf("model requests = %d, want 5", len(reqs))
	}
	if updates(reqs[1]) != 1 || updates(reqs[2]) != 2 || updates(reqs[4]) != 0 {
		t.Errorf("skill updates = %d, %d, then %d after the compaction, want 1, 2 (the list and the cleared list), then 0", updates(reqs[1]), updates(reqs[2]), updates(reqs[4]))
	}
}

func rowARestartWithTheSkillsUnchangedRecordsNoUpdate(t *testing.T) {
	t.Parallel()
	src := &editableSkills{}
	src.set(nil, skillRefunds)
	st := store.NewMemStore()
	fake := harnesstest.NewAnthropic(t, okReplies(3)...)
	r := skillsRuntimeOn(t, st, fake, nil, src)
	s := anthropicSkillSession(t, r)
	sessionMCPTurn(t, s, "a", "one")
	src.set(nil, skillRefunds, skillInvoice)
	sessionMCPTurn(t, s, "b", "two")
	if err := r.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	r = skillsRuntimeOn(t, st, fake, nil, src)
	s, err := r.Open(t.Context(), "s1")
	if err != nil {
		t.Fatal(err)
	}
	sessionMCPTurn(t, s, "c", "three")
	reqs := fake.Requests()
	stableCache(t, reqs)
	if updates(reqs[1]) != 1 || updates(reqs[2]) != 1 {
		t.Errorf("skill updates = %d, then %d after the restart, want 1, then 1", updates(reqs[1]), updates(reqs[2]))
	}
	pins := 0
	for e, err := range harness.ReadEvents(t.Context(), st, "s1", 0) {
		if err != nil {
			t.Fatal(err)
		}
		if e.Kind == protocol.KindPinRecorded {
			pins++
		}
	}
	if pins != 1 {
		t.Errorf("the log holds %d pin records, want 1", pins)
	}
}

func rowASkillAddedAfterAReopenIsPinnedAfterTheHistory(t *testing.T) {
	t.Parallel()
	src := &editableSkills{}
	src.set(nil, skillRefunds)
	r, fake := skillsAnthropicRuntime(t, nil, src, okReplies(3)...)
	s := anthropicSkillSession(t, r)
	sessionMCPTurn(t, s, "a", "one")
	sessionMCPTurn(t, s, "b", "two")
	if err := s.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
	s, err := r.Open(t.Context(), "s1")
	if err != nil {
		t.Fatal(err)
	}
	src.set(nil, skillRefunds, skillInvoice)
	sessionMCPTurn(t, s, "c", "three")
	reqs := fake.Requests()
	stableCache(t, reqs)
	if updates(reqs[2]) != 1 {
		t.Errorf("request 3 holds %d skill updates, want 1", updates(reqs[2]))
	}
}

func rowAPinStaysInPlaceWhenANewRuntimeOpensTheSession(t *testing.T) {
	t.Parallel()
	st := store.NewMemStore()
	fake := harnesstest.NewAnthropic(t, okReplies(3)...)
	src := &editableSkills{}
	src.set(nil, skillRefunds)
	r := skillsRuntimeOn(t, st, fake, nil, src)
	s := anthropicSkillSession(t, r)
	sessionMCPTurn(t, s, "a", "one")
	src.set(nil, skillRefunds, skillInvoice)
	sessionMCPTurn(t, s, "b", "two")
	if err := r.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	src.set(nil, skillRefunds)
	r = skillsRuntimeOn(t, st, fake, nil, src)
	s, err := r.Open(t.Context(), "s1")
	if err != nil {
		t.Fatal(err)
	}
	sessionMCPTurn(t, s, "c", "three")
	reqs := fake.Requests()
	if updates(reqs[1]) != 1 {
		t.Fatalf("request 2 holds %d skill updates, want 1", updates(reqs[1]))
	}
	stableCache(t, reqs[1:])
}

func rowASkillAddedAfterAReopenKeepsAnMCPNoticeInPlace(t *testing.T) {
	t.Parallel()
	log := newSyncLog()
	src := &editableSkills{}
	src.set(nil, skillRefunds)
	r, fake := skillsAnthropicRuntime(t, slog.New(log), src, okReplies(3)...)
	missing := []string{filepath.Join(t.TempDir(), "no-such-server")}
	down := harness.WithSessionMCP(map[string]config.MCPServerSpec{"weather": {Command: missing}})
	otherDown := harness.WithSessionMCP(map[string]config.MCPServerSpec{"docs": {Command: missing}})
	s, err := r.Create(t.Context(), protocol.CreateSession{ID: "s1", Model: "anthropic/claude-sonnet-5-5"}, down)
	if err != nil {
		t.Fatal(err)
	}
	sessionMCPTurn(t, s, "a", "one")
	<-log.down
	sessionMCPTurn(t, s, "b", "two")
	if err := s.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s, err = r.Open(t.Context(), "s1", otherDown); err != nil {
		t.Fatal(err)
	}
	src.set(nil, skillRefunds, skillInvoice)
	sessionMCPTurn(t, s, "c", "three")
	reqs := fake.Requests()
	msgs := reqs[2].Messages
	first, last := msgs[0], msgs[len(msgs)-1]
	if !strings.Contains(requestTextOf(first), "[mcp: unavailable") || strings.Contains(requestTextOf(first), skillUpdateMarker) || updates(reqs[2]) != 1 ||
		!strings.Contains(requestTextOf(last), skillUpdateMarker) || !strings.Contains(requestTextOf(last), "[mcp: unavailable") {
		t.Errorf("want the recorded MCP notice in the first message, and the one skill update and the new MCP notice in the last, got %+v", msgs)
	}
}

func requestTextOf(m harnesstest.Message) string {
	var b strings.Builder
	for _, p := range m.Parts {
		b.WriteString(p.Text)
	}
	return b.String()
}

// loadRefunds scripts a turn that loads the refunds skill after one plain reply.
func loadRefunds() []harnesstest.Step {
	return append(okReplies(1), harnesstest.Step{Name: "load", Reply: harnesstest.Reply{ToolCalls: []harnesstest.ToolCall{{ID: "c1", Name: "load_skill", Input: map[string]any{"name": "refunds"}}}}},
		harnesstest.Step{Name: "done", Reply: harnesstest.Reply{Text: "done"}})
}

func checkDeclaredSkillsKept(t *testing.T, reqs []harnesstest.Request) {
	t.Helper()
	for i, req := range reqs {
		if updates(req) != 0 {
			t.Errorf("request %d holds a skill update", i+1)
		}
	}
	if got := requestText(reqs[len(reqs)-1]); !strings.Contains(got, "body of refunds") {
		t.Errorf("the last request does not hold the loaded skill: %s", got)
	}
}

func rowAFailedListAtTheFirstRefreshOfAReopenedSessionKeepsTheDeclaredSkills(t *testing.T) {
	t.Parallel()
	src := &editableSkills{}
	src.set(nil, skillRefunds)
	r, fake := skillsAnthropicRuntime(t, nil, src, loadRefunds()...)
	s := anthropicSkillSession(t, r)
	sessionMCPTurn(t, s, "a", "one")
	if err := s.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
	src.set(errors.New("database down"))
	s, err := r.Open(t.Context(), "s1")
	if err != nil {
		t.Fatal(err)
	}
	sessionMCPTurn(t, s, "b", "load it")
	checkDeclaredSkillsKept(t, fake.Requests())
}

func rowAFailedListAtTheFirstRefreshOfASessionKeepsTheDeclaredSkills(t *testing.T) {
	t.Parallel()
	src := &editableSkills{failNext: 1}
	src.set(nil, skillRefunds)
	r, fake := skillsAnthropicRuntime(t, nil, src, loadRefunds()[1:]...)
	s := anthropicSkillSession(t, r)
	sessionMCPTurn(t, s, "a", "load it")
	checkDeclaredSkillsKept(t, fake.Requests())
}
