package eventlog

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.majorcontext.com/harness/protocol"
)

var t0 = time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)

func created() protocol.Payload { return protocol.SessionCreated{Model: "openai/gpt-5", Origin: "cli"} }

func admit(id string) protocol.Payload {
	return protocol.InputAdmitted{InputID: id, Delivery: protocol.DeliveryQueue, Source: "user", Parts: []protocol.LogPart{{Type: protocol.LogPartText, Text: "hi"}}}
}

func steer(id string) protocol.Payload {
	return protocol.InputAdmitted{InputID: id, Delivery: protocol.DeliverySteer, Source: "user", Parts: []protocol.LogPart{{Type: protocol.LogPartText, Text: "hi"}}}
}

func start(turn string, inputs ...string) protocol.Payload {
	return protocol.TurnStarted{TurnID: turn, InputIDs: inputs}
}
func promote(in, turn string) protocol.Payload {
	return protocol.InputPromoted{InputID: in, TurnID: turn}
}
func withdraw(in string) protocol.Payload { return protocol.InputWithdrawn{InputID: in} }

func call(turn, item string, ids ...string) protocol.Payload {
	m := protocol.LogMessage{Role: protocol.RoleAssistant}
	for _, id := range ids {
		m.Parts = append(m.Parts, protocol.LogPart{Type: protocol.LogPartToolCall, CallID: id, Name: "bash", Arguments: json.RawMessage(`{"cmd":"ls"}`)})
	}
	return protocol.ItemCompleted{ItemID: item, TurnID: turn, Message: m}
}

func result(turn, item, id string) protocol.Payload {
	return protocol.ItemCompleted{ItemID: item, TurnID: turn, Message: protocol.LogMessage{Role: protocol.RoleTool, Parts: []protocol.LogPart{
		{Type: protocol.LogPartToolResult, CallID: id, Text: "ok"}}}}
}

func resultBlob(turn, item, id, key string) protocol.Payload {
	return protocol.ItemCompleted{ItemID: item, TurnID: turn, Message: protocol.LogMessage{Role: protocol.RoleTool, Parts: []protocol.LogPart{
		{Type: protocol.LogPartToolResult, CallID: id, Text: "ok", Blobs: []protocol.LogPart{{Type: protocol.LogPartBlob, MediaType: "image/png", BlobKey: key, Bytes: 4}}}}}}
}

func end(turn string, r protocol.StopReason, cause protocol.Cause) protocol.Payload {
	return protocol.TurnEnded{TurnID: turn, StopReason: r, Cause: cause}
}

func ask(req, item string) protocol.Payload {
	return protocol.RequestOpened{RequestID: req, ItemID: item, RequestKind: "question", Payload: json.RawMessage(`{"q":"which?"}`)}
}

func resolve(req string) protocol.Payload {
	return protocol.RequestResolved{RequestID: req, Resolution: protocol.ResolutionAnswered, Answer: json.RawMessage(`"yes"`)}
}

func dismiss(req string) protocol.Payload {
	return protocol.RequestResolved{RequestID: req, Resolution: protocol.ResolutionDismissed}
}
func cmd(id, status string) protocol.Payload {
	return protocol.CommandRecorded{InputID: id, Line: "/x", Name: "x", Status: status}
}
func suspend(turn string, c protocol.Cause) protocol.Payload {
	return protocol.TurnSuspended{TurnID: turn, Cause: c}
}
func resume(turn string, n int) protocol.Payload { return protocol.TurnResumed{TurnID: turn, Count: n} }
func goal(s protocol.GoalState) protocol.Payload { return protocol.GoalChanged{State: s} }
func verdict(turn string) protocol.Payload {
	return protocol.GoalEvaluated{TurnID: turn, Verdict: protocol.VerdictNotMet}
}

var setGoal protocol.Payload = protocol.GoalSet{Condition: "tests pass", MaxTurns: 3}

func with(base []protocol.Payload, more ...protocol.Payload) []protocol.Payload {
	return append(append([]protocol.Payload(nil), base...), more...)
}

var (
	base      = []protocol.Payload{created()}
	running   = with(base, admit("a"), start("t1", "a"))
	calling   = with(running, call("t1", "i1", "c1"))
	asking    = with(calling, ask("c1", "i1"))
	suspended = with(calling, result("t1", "i2", "c1"), suspend("t1", protocol.CauseHandoff))
	evaluated = with(base, setGoal, admit("a"), start("t1", "a"), end("t1", protocol.StopCompleted, ""), verdict("t1"))
)

type view struct {
	Status   protocol.Status
	Turn     string
	Queue    []string
	Requests []string
	Calls    []string
	Goal     string
}

func viewOf(s *State) view {
	v := view{Status: s.Status()}
	if t, ok := s.Turn(); ok {
		v.Turn = t.ID
		if t.Suspended {
			v.Turn += " suspended"
		}
	}
	for _, in := range s.Queue() {
		v.Queue = append(v.Queue, in.InputID)
	}
	for _, r := range s.Requests() {
		v.Requests = append(v.Requests, r.RequestID)
	}
	for _, c := range s.OpenToolCalls() {
		v.Calls = append(v.Calls, c.CallID)
	}
	if g, ok := s.Goal(); ok {
		v.Goal = fmt.Sprintf("%s %d", g.State, g.Turns)
	}
	return v
}

func record(t *testing.T, seq uint64, e protocol.Payload) Record {
	t.Helper()
	data, err := Envelope{Seq: seq, Time: t0, Event: e}.Encode()
	if err != nil {
		t.Fatalf("encode %s: %v", e.Kind(), err)
	}
	return Record{Seq: seq, Data: data}
}

func replay(t *testing.T, events []protocol.Payload) *State {
	t.Helper()
	var s State
	for _, e := range events {
		if err := s.Apply(record(t, s.Head()+1, e)); err != nil {
			t.Fatalf("apply %s: %v", e.Kind(), err)
		}
	}
	return &s
}

var applyRows = []struct {
	name   string
	events []protocol.Payload
	err    string
	want   view
}{
	{"an admitted input waits in the queue", with(base, admit("a")), "", view{Status: protocol.StatusIdle, Queue: []string{"a"}}},
	{"a record before session.created fails", []protocol.Payload{admit("a")}, "before session.created", view{}},
	{"session.created comes once", with(base, created()), "session already created", view{}},
	{"a turn takes its queued input", running, "", view{Status: protocol.StatusRunning, Turn: "t1"}},
	{"a steer input joins the running turn", with(running, steer("s"), promote("s", "t1")), "", view{Status: protocol.StatusRunning, Turn: "t1"}},
	{"a withdrawn input leaves the queue", with(base, admit("a"), withdraw("a")), "", view{Status: protocol.StatusIdle}},
	{"a promoted input is not withdrawn", with(running, withdraw("a")), "input a is promoted", view{}},
	{"an input drives one turn", with(running, end("t1", protocol.StopCompleted, ""), start("t2", "a")), "input a is promoted", view{}},
	{"a queue input waits for the next turn", with(running, admit("b"), promote("b", "t1")), "input b waits for the next turn", view{}},
	{"a withdrawn input is not promoted", with(base, admit("a"), withdraw("a"), admit("b"), start("t1", "b"), promote("a", "t1")), "input a is withdrawn", view{}},
	{"an input id is admitted once", with(base, admit("a"), admit("a")), "input a is admitted", view{}},
	{"a promotion needs its turn running", with(base, admit("a"), admit("b"), start("t1", "a"), promote("b", "t2")), "turn t2 is not running", view{}},
	{"a turn starts only with no current turn", with(running, admit("b"), start("t2", "b")), "turn t1 is current", view{}},
	{"a turn id is used once", with(running, end("t1", protocol.StopCompleted, ""), admit("b"), start("t1", "b")), "turn t1 was used", view{}},
	{"a turn starts only from queued inputs", with(base, start("t1", "x")), "input x is unknown", view{}},
	{"an item needs its turn running", with(running, call("t2", "i1", "c1")), "turn t2 is not running", view{}},
	{"a tool result closes its call", with(calling, result("t1", "i2", "c1"), end("t1", protocol.StopCompleted, "")), "", view{Status: protocol.StatusIdle}},
	{"a tool result holds blob parts with a key", with(calling, resultBlob("t1", "i2", "c1", "toolblob-1"), end("t1", protocol.StopCompleted, "")), "", view{Status: protocol.StatusIdle}},
	{"a tool result blob needs a key", with(calling, resultBlob("t1", "i2", "c1", "")), "tool result c1 has a blob 0 that is not a blob part with a blob_key", view{}},
	{"a tool call gets one result", with(calling, result("t1", "i2", "c1"), result("t1", "i3", "c1")), "no open tool call c1", view{}},
	{"a tool call id is open once", with(calling, call("t1", "i2", "c1")), "tool call c1 is open", view{}},
	{"a turn does not end with an unanswered tool call", with(calling, end("t1", protocol.StopCompleted, "")), "tool call c1 has no result", view{}},
	{"a request holds a tool call open past the turn", with(asking, end("t1", protocol.StopAwaitingInput, "")), "", view{Status: protocol.StatusWaiting, Requests: []string{"c1"}, Calls: []string{"c1"}}},
	{"a request holds open only the call that it names", with(running, call("t1", "i1", "c1", "c2"), ask("c1", "i1"), end("t1", protocol.StopAwaitingInput, "")), "tool call c2 has no result", view{}},
	{"awaiting_input needs an open request", with(running, end("t1", protocol.StopAwaitingInput, "")), "no open request", view{}},
	{"awaiting_input needs a request from its own turn", with(asking, result("t1", "i2", "c1"), end("t1", protocol.StopCompleted, ""), start("t2"), end("t2", protocol.StopAwaitingInput, "")), "turn t2 awaits input with no open request from this turn", view{}},
	{"a turn does not start while a tool call is open", with(asking, end("t1", protocol.StopAwaitingInput, ""), start("t2")), "turn t2 starts with open tool call c1", view{}},
	{"an input admitted while a request is open waits in the queue", with(asking, end("t1", protocol.StopAwaitingInput, ""), admit("b")), "", view{Status: protocol.StatusWaiting, Queue: []string{"b"}, Requests: []string{"c1"}, Calls: []string{"c1"}}},
	{"a dismissed request lets an input start a turn", with(asking, end("t1", protocol.StopAwaitingInput, ""), dismiss("c1"), admit("b"), start("t2", "b")), "", view{Status: protocol.StatusRunning, Turn: "t2"}},
	{"an answer leaves the tool call open for the turn that it starts", with(asking, end("t1", protocol.StopAwaitingInput, ""), resolve("c1")), "", view{Status: protocol.StatusIdle, Calls: []string{"c1"}}},
	{"a turn starts while the call of an answer is open", with(asking, end("t1", protocol.StopAwaitingInput, ""), resolve("c1"), start("t2")), "", view{Status: protocol.StatusRunning, Turn: "t2", Calls: []string{"c1"}}},
	{"a result closes the call of an answer", with(asking, end("t1", protocol.StopAwaitingInput, ""), resolve("c1"), start("t2"), result("t2", "i2", "c1"), end("t2", protocol.StopCompleted, "")), "", view{Status: protocol.StatusIdle}},
	{"a turn does not end with the call of an answer unresulted", with(asking, end("t1", protocol.StopAwaitingInput, ""), resolve("c1"), start("t2"), end("t2", protocol.StopCompleted, "")), "tool call c1 has no result", view{}},
	{"a dismissal closes the tool call of its request", with(asking, end("t1", protocol.StopAwaitingInput, ""), dismiss("c1")), "", view{Status: protocol.StatusIdle}},
	{"a dismissal closes only the call that it names", with(running, call("t1", "i1", "c1", "c2"), ask("c1", "i1"), dismiss("c1")), "", view{Status: protocol.StatusRunning, Turn: "t1", Calls: []string{"c2"}}},
	{"a request opens on an open tool call named by its id", with(running, call("t1", "i1", "c1"), ask("c9", "i1")), "no open tool call c9", view{}},
	{"a request resolves once", with(asking, resolve("c1"), resolve("c1")), "request c1 is not open", view{}},
	{"a request opens only in a running turn", with(base, ask("c1", "i1")), "no running turn", view{}},
	{"a handoff suspends the turn", suspended, "", view{Status: protocol.StatusIdle, Turn: "t1 suspended"}},
	{"a suspended turn resumes", with(suspended, resume("t1", 1)), "", view{Status: protocol.StatusRunning, Turn: "t1"}},
	{"only a handoff suspends a turn", with(running, suspend("t1", protocol.CauseStopped)), "cause stopped", view{}},
	{"a turn suspends with no open tool call", with(calling, suspend("t1", protocol.CauseHandoff)), "turn t1 suspends with open tool call c1", view{}},
	{"an open request does not let a turn suspend", with(asking, suspend("t1", protocol.CauseHandoff)), "turn t1 suspends with open tool call c1", view{}},
	{"a resume counts each resume", with(suspended, resume("t1", 2)), "count 2, want 1", view{}},
	{"a stopped turn never resumes", with(running, end("t1", protocol.StopInterrupted, protocol.CauseStopped), resume("t1", 1)), "turn t1 is not suspended", view{}},
	{"a suspended turn does not end", with(suspended, end("t1", protocol.StopCompleted, "")), "turn t1 is suspended", view{}},
	{"a failed turn takes no interrupt cause", with(running, end("t1", protocol.StopFailed, protocol.CauseStopped)), "failure cause", view{}},
	{"a completed turn has no cause", with(running, end("t1", protocol.StopCompleted, protocol.CauseStopped)), "completes with cause", view{}},
	{"an interrupted turn names its cause", with(running, end("t1", protocol.StopInterrupted, "")), "interrupt cause", view{}},
	{"a goal counts evaluated turns", evaluated, "", view{Status: protocol.StatusIdle, Goal: "active 1"}},
	{"a turn is evaluated once", with(evaluated, verdict("t1")), "turn t1 was evaluated", view{}},
	{"a new goal resets the count", with(evaluated, setGoal), "", view{Status: protocol.StatusIdle, Goal: "active 0"}},
	{"a paused goal becomes active", with(base, setGoal, goal(protocol.GoalPaused), goal(protocol.GoalActive)), "", view{Status: protocol.StatusIdle, Goal: "active 0"}},
	{"an achieved goal stays achieved", with(base, setGoal, goal(protocol.GoalAchieved), goal(protocol.GoalActive)), "goal achieved cannot become active", view{}},
	{"any goal clears", with(base, setGoal, goal(protocol.GoalExhausted), goal(protocol.GoalCleared)), "", view{Status: protocol.StatusIdle, Goal: "cleared 0"}},
	{"a cleared goal does not clear again", with(base, setGoal, goal(protocol.GoalCleared), goal(protocol.GoalCleared)), "goal cleared cannot become cleared", view{}},
	{"a new goal does not evaluate an ended turn", with(base, admit("a"), start("t1", "a"), end("t1", protocol.StopCompleted, ""), setGoal, verdict("t1")), "turn t1 was evaluated", view{}},
	{"a goal evaluates no more turns than max_turns", with(base, protocol.GoalSet{Condition: "x", MaxTurns: 1}, admit("a"), start("t1", "a"), end("t1", protocol.StopCompleted, ""), verdict("t1"), admit("b"), start("t2", "b"), end("t2", protocol.StopCompleted, ""), verdict("t2")), "max_turns 1 is reached", view{}},
	{"an evaluation names the last ended turn", with(running, setGoal, verdict("t1")), "turn t1 is not the last ended turn", view{}},
	{"an evaluation needs an active goal", with(running, end("t1", protocol.StopCompleted, ""), verdict("t1")), "no active goal", view{}},
	{"a compaction covers only earlier records", with(base, protocol.CompactionApplied{FromSeq: 1, ToSeq: 2}), "to_seq 2", view{}},
	{"a child settles after it spawns", with(base, protocol.ChildSettled{ChildID: "x", Outcome: protocol.OutcomeDone}), "child x is unknown", view{}},
	{"an adjusted goal keeps its turn count", with(evaluated, protocol.GoalSet{Condition: "y", MaxTurns: 3, Turns: 1}), "", view{Status: protocol.StatusIdle, Goal: "active 1"}},
	{"a goal starts below max_turns", with(base, protocol.GoalSet{Condition: "x", MaxTurns: 1, Turns: 1}), "turns", view{}},
	{"a settled child spawns again", with(base, protocol.ChildSpawned{ChildID: "x"}, protocol.ChildSettled{ChildID: "x", Outcome: protocol.OutcomeDone}, protocol.ChildSpawned{ChildID: "x"}), "", view{Status: protocol.StatusIdle}},
	{"an unsettled child does not spawn again", with(base, protocol.ChildSpawned{ChildID: "x"}, protocol.ChildSpawned{ChildID: "x"}), "already spawned", view{}},
	{"a settings change keeps a model", with(base, protocol.SettingsChanged{Model: new("")}), "empty model", view{}},
	{"an accepted command ends once", with(base, cmd("a", "accepted"), cmd("a", "succeeded")), "", view{Status: protocol.StatusIdle}},
	{"an ended command records nothing more", with(base, cmd("a", "accepted"), cmd("a", "failed"), cmd("a", "failed")), "command a is failed", view{}},
	{"a command is accepted once", with(base, cmd("a", "accepted"), cmd("a", "accepted")), "command a is accepted", view{}},
	{"an input ID is not a command", with(base, admit("a"), cmd("a", "failed")), "command a is an input", view{}},
	{"a command ID is not an input", with(base, cmd("a", "failed"), admit("a")), "input a is a command", view{}},
}

func TestApply(t *testing.T) {
	for _, tc := range applyRows {
		t.Run(tc.name, func(t *testing.T) {
			last := len(tc.events) - 1
			s := replay(t, tc.events[:last])
			checkErr := Check(s, tc.events[last:])
			err := s.Apply(record(t, s.Head()+1, tc.events[last]))
			if tc.err == "" {
				if err != nil || checkErr != nil {
					t.Fatalf("Apply = %v, Check = %v; want nil", err, checkErr)
				}
				if got := viewOf(s); !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("view = %+v, want %+v", got, tc.want)
				}
				return
			}
			if !errors.Is(err, ErrIllegal) || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("Apply = %v, want ErrIllegal with %q", err, tc.err)
			}
			if checkErr == nil || checkErr.Error() != err.Error() {
				t.Fatalf("Check = %v, want %v", checkErr, err)
			}
			if !reflect.DeepEqual(s, replay(t, tc.events[:last])) {
				t.Fatal("a failed Apply changed the state")
			}
		})
	}
}

func TestCheckRejectsNilEvent(t *testing.T) {
	if err := Check(&State{}, []protocol.Payload{nil}); !errors.Is(err, ErrUnknownKind) {
		t.Fatalf("Check = %v, want ErrUnknownKind", err)
	}
}

func TestCheckMatchesAppend(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event protocol.Payload
		err   error
	}{
		{"a pointer event passes as its value", &protocol.InputAdmitted{InputID: "b", Delivery: protocol.DeliveryQueue}, nil},
		{"a malformed payload fails as it would at append", protocol.RequestOpened{RequestID: "r", ItemID: "i1", Payload: json.RawMessage(`{bad`)}, errAny},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := Check(replay(t, calling), []protocol.Payload{tc.event})
			if (err != nil) != (tc.err != nil) {
				t.Fatalf("Check = %v, want error %v", err, tc.err)
			}
		})
	}
}

var errAny = errors.New("any error")

func TestAccessorsDoNotAliasState(t *testing.T) {
	events := with(base, admit("a"), start("t1", "a"), admit("b"), call("t1", "i1", "c1"), ask("c1", "i1"))
	s := replay(t, events)
	turn, _ := s.Turn()
	turn.InputIDs[0] = "x"
	q := s.Queue()
	q[0].Parts[0].Text = "x"
	q[0].Parts = append(q[0].Parts, protocol.LogPart{})
	s.Requests()[0].Payload[0] = 'x'
	in, _, _ := s.Input("b")
	in.Parts[0].Text = "x"
	s.History()[1].Parts[0].Arguments[0] = 'x'
	if !reflect.DeepEqual(s, replay(t, events)) {
		t.Fatal("a caller changed the state through an accessor")
	}
	folded := with(base, says("a", protocol.DeliveryQueue, "one"), start("t1", "a"), call("t1", "i1", "c1"), result("t1", "i2", "c1"), end("t1", protocol.StopCompleted, ""))
	folded = with(folded, says("b", protocol.DeliveryQueue, "two"), start("t2", "b"), protocol.CompactionApplied{FromSeq: 1, ToSeq: 6, Summary: "sum"})
	s = replay(t, folded)
	page := s.MessagePage(0, 10)
	if len(page.Messages) < 3 || page.Messages[0].ID != "msg_a" {
		t.Fatalf("page after a compaction = %+v, want the folded messages first", page.Messages)
	}
	for i := range page.Messages {
		page.Messages[i].Parts[0].Text = "x"
		page.Messages[i].OperatorBatch = append(page.Messages[i].OperatorBatch, protocol.OperatorBatchEntry{})
	}
	page.Messages[1].Parts[0].Arguments[0] = 'x'
	if !reflect.DeepEqual(s.MessagePage(0, 10), replay(t, folded).MessagePage(0, 10)) {
		t.Fatal("a caller changed the state through a message page")
	}
}

func TestSearchResultsAndCitationsDoNotAliasState(t *testing.T) {
	item := protocol.ItemCompleted{ItemID: "i1", TurnID: "t1", Message: protocol.LogMessage{Role: protocol.RoleAssistant, Parts: []protocol.LogPart{
		{Type: protocol.LogPartWebSearch, CallID: "ws1", Query: "q", Results: []protocol.SearchResult{{Title: "T", URL: "https://a.example"}}},
		{Type: protocol.LogPartText, Text: "cited", Citations: []protocol.Citation{{URL: "https://a.example"}}},
	}}}
	events := with(base, admit("a"), start("t1", "a"), item, end("t1", protocol.StopCompleted, ""))
	s := replay(t, events)
	page := s.MessagePage(0, 10)
	last := page.Messages[len(page.Messages)-1]
	last.Parts[0].Results[0].URL, last.Parts[1].Citations[0].URL = "x", "x"
	h := s.History()
	h[len(h)-1].Parts[0].Results[0].URL, h[len(h)-1].Parts[1].Citations[0].URL = "y", "y"
	if !reflect.DeepEqual(s, replay(t, events)) || !reflect.DeepEqual(s.MessagePage(0, 10), replay(t, events).MessagePage(0, 10)) {
		t.Fatal("a caller changed the state through the results or citations of a page or of the history")
	}
}

func TestRetainedIsACopy(t *testing.T) {
	s := replay(t, []protocol.Payload{created(), protocol.ToolResultRetained{Handle: "trh_1", Tool: "bash", BlobKey: "k"}})
	s.Retained()[0].Handle = "x"
	if got := s.Retained()[0].Handle; got != "trh_1" {
		t.Errorf("handle after a caller write = %q, want trh_1", got)
	}
}

func TestRecordedUsageFoldsIntoTheState(t *testing.T) {
	first := &protocol.SubscriptionUsage{Provider: "codex", Plan: "plus", CapturedAt: 1, Windows: []protocol.SubscriptionUsageWindow{{Key: "primary", UsedPercent: 12}}}
	second := &protocol.SubscriptionUsage{Provider: "codex", Plan: "plus", CapturedAt: 2, Windows: []protocol.SubscriptionUsageWindow{{Key: "primary", UsedPercent: 15}}}
	s := replay(t, with(base, setGoal, admit("a"), start("t1", "a"),
		protocol.ContextMeasured{Tokens: 100, Window: 1000, Source: "m", Usage: protocol.Usage{InputTokens: 10, OutputTokens: 2}, SubscriptionUsage: first},
		protocol.ContextMeasured{Usage: protocol.Usage{InputTokens: 5, OutputTokens: 1}, SubscriptionUsage: second},
		protocol.ContextMeasured{Usage: protocol.Usage{OutputTokens: 1}},
		protocol.TurnEnded{TurnID: "t1", StopReason: protocol.StopFailed, Error: "boom"},
		protocol.CompactionApplied{FromSeq: 1, ToSeq: 3, Summary: "s", Usage: protocol.Usage{InputTokens: 7, OutputTokens: 3}},
		protocol.GoalEvaluated{TurnID: "t1", Verdict: protocol.VerdictNotMet}))
	if got, want := s.Usage(), (protocol.Usage{InputTokens: 22, OutputTokens: 7}); got != want {
		t.Errorf("protocol.Usage = %+v, want %+v: every measured call and compaction counts, an evaluation does not", got, want)
	}
	if got, want := s.Context(), (protocol.ContextMeasured{Tokens: 100, Window: 1000, Source: "m"}); got != want {
		t.Errorf("Context = %+v, want %+v: a record with no prompt tokens keeps the reading", got, want)
	}
	if got := s.SubscriptionUsage(); !reflect.DeepEqual(got, second) {
		t.Errorf("protocol.SubscriptionUsage = %+v, want the newest snapshot %+v", got, second)
	}
	if got := s.CompactionCount(); got != 1 {
		t.Errorf("CompactionCount = %d, want 1", got)
	}
}

func TestBackendStateFoldsIntoAChain(t *testing.T) {
	head := json.RawMessage(`{"session_id":"S"}`)
	newer := json.RawMessage(`{"session_id":"S","turn":"t1"}`)
	for _, tc := range []struct {
		name   string
		events []protocol.Payload
		want   BackendChain
		err    string
	}{
		{"a chunk starts a chain", []protocol.Payload{protocol.BackendState{Backend: "cc", Head: head, Chunk: "cc-3-0", Restart: true, Entries: 2, Sum: "s2"}},
			BackendChain{Head: head, Chunks: []string{"cc-3-0"}, Entries: 2, Sum: "s2"}, ""},
		{"a chunk continues the chain", []protocol.Payload{
			protocol.BackendState{Backend: "cc", Head: head, Chunk: "cc-3-0", Restart: true, Entries: 2, Sum: "s2"},
			protocol.BackendState{Backend: "cc", Head: head, Chunk: "cc-3-1", Entries: 3, Sum: "s3"}},
			BackendChain{Head: head, Chunks: []string{"cc-3-0", "cc-3-1"}, Entries: 3, Sum: "s3"}, ""},
		{"a record with no chunk replaces the head", []protocol.Payload{
			protocol.BackendState{Backend: "cc", Head: head, Chunk: "cc-3-0", Restart: true, Entries: 2, Sum: "s2"},
			protocol.BackendState{Backend: "cc", Head: newer, Entries: 2, Sum: "s2"}},
			BackendChain{Head: newer, Chunks: []string{"cc-3-0"}, Entries: 2, Sum: "s2"}, ""},
		{"a restart drops the chunks of the chain", []protocol.Payload{
			protocol.BackendState{Backend: "cc", Head: head, Chunk: "cc-3-0", Restart: true, Entries: 2, Sum: "s2"},
			protocol.BackendState{Backend: "cc", Head: newer, Chunk: "cc-5-0", Restart: true, Entries: 1, Sum: "t1"}},
			BackendChain{Head: newer, Chunks: []string{"cc-5-0"}, Entries: 1, Sum: "t1"}, ""},
		{"a restart with no chunk empties the chain", []protocol.Payload{
			protocol.BackendState{Backend: "cc", Head: head, Chunk: "cc-3-0", Restart: true, Entries: 2, Sum: "s2"},
			protocol.BackendState{Backend: "cc", Head: newer, Restart: true}},
			BackendChain{Head: newer}, ""},
		{"a one-blob record is a chain of its blob", []protocol.Payload{protocol.BackendState{Backend: "cc", BlobKey: "cc-3"}}, BackendChain{Legacy: "cc-3"}, ""},
		{"a restart replaces a one-blob record", []protocol.Payload{
			protocol.BackendState{Backend: "cc", BlobKey: "cc-3"},
			protocol.BackendState{Backend: "cc", Head: head, Chunk: "cc-5-0", Restart: true, Entries: 1, Sum: "s1"}},
			BackendChain{Head: head, Chunks: []string{"cc-5-0"}, Entries: 1, Sum: "s1"}, ""},
		{"a chunk cannot continue a one-blob record", []protocol.Payload{
			protocol.BackendState{Backend: "cc", BlobKey: "cc-3"},
			protocol.BackendState{Backend: "cc", Head: head, Chunk: "cc-5-0", Entries: 1, Sum: "s1"}}, BackendChain{}, "continues a one-blob state"},
		{"a one-blob record has no chain fields", []protocol.Payload{protocol.BackendState{Backend: "cc", BlobKey: "cc-3", Head: head}}, BackendChain{}, "one blob"},
		{"a chain record has a head", []protocol.Payload{protocol.BackendState{Backend: "cc", Chunk: "cc-3-0", Restart: true, Entries: 1}}, BackendChain{}, "needs a head"},
		{"a chunk adds entries", []protocol.Payload{
			protocol.BackendState{Backend: "cc", Head: head, Chunk: "cc-3-0", Restart: true, Entries: 2, Sum: "s2"},
			protocol.BackendState{Backend: "cc", Head: head, Chunk: "cc-3-1", Entries: 2, Sum: "s2"}}, BackendChain{}, "entries"},
		{"a record with no chunk keeps the entries", []protocol.Payload{
			protocol.BackendState{Backend: "cc", Head: head, Chunk: "cc-3-0", Restart: true, Entries: 2, Sum: "s2"},
			protocol.BackendState{Backend: "cc", Head: head, Entries: 3, Sum: "s3"}}, BackendChain{}, "entries"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var s State
			for _, e := range with(base, tc.events...) {
				if err := s.Apply(record(t, s.Head()+1, e)); err != nil {
					if tc.err == "" || !strings.Contains(err.Error(), tc.err) {
						t.Fatalf("apply %s = %v, want %q", e.Kind(), err, tc.err)
					}
					return
				}
			}
			if tc.err != "" {
				t.Fatalf("no error, want %q", tc.err)
			}
			if got, _ := s.BackendState("cc"); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("chain = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestSessionTitle(t *testing.T) {
	text := func(s string) protocol.LogPart { return protocol.LogPart{Type: protocol.LogPartText, Text: s} }
	in := func(id string, parts ...protocol.LogPart) protocol.Payload {
		return protocol.InputAdmitted{InputID: id, Delivery: protocol.DeliveryQueue, Source: "user", Parts: parts}
	}
	image := protocol.LogPart{Type: protocol.LogPartBlob, MediaType: "image/png", BlobKey: "k", Bytes: 4}
	rows := []struct {
		name   string
		events []protocol.Payload
		want   string
	}{
		{"no input gives no title", base, ""},
		{"the first line is cut to 8 words", with(base, in("a", text("\n  one  two three four five six seven eight nine\nsecond"))), "one two three four five six seven eight"},
		{"leading links are skipped for the words after them", with(base, in("a", text("https://example.com/pull/12\n\nhttps://example.com/pull/13 review both changes\nnext"))), "review both changes"},
		{"a link inside a line stays", with(base, in("a", text("open https://example.com/pull/12 now"))), "open https://example.com/pull/12 now"},
		{"a prompt of only links keeps its first line", with(base, in("a", text("https://example.com/a\nhttps://example.com/b"))), "https://example.com/a"},
		{"a slash input gives no title and the next input does", with(base, in("a", text(" /compact")), in("b", text("hello there"))), "hello there"},
		{"an image-only input gives no title and the next input does", with(base, in("a", image), in("b", text("hello"))), "hello"},
		{"a title never changes", with(base, in("a", text("first")), in("b", text("second"))), "first"},
		{"a long line is cut on a rune boundary", with(base, in("a", text(strings.Repeat("é", 60)))), strings.Repeat("é", 50)},
		{"a rename beats the derived title", with(base, in("a", text("first")), protocol.SessionTitled{Title: "Named", Source: protocol.TitleUser}), "Named"},
		{"a model title after a person title is ignored", with(base, protocol.SessionTitled{Title: "Named", Source: protocol.TitleUser}, protocol.SessionTitled{Title: "Model", Source: protocol.TitleModel}), "Named"},
		{"a person title after a model title wins", with(base, protocol.SessionTitled{Title: "Model", Source: protocol.TitleModel}, protocol.SessionTitled{Title: "Named", Source: protocol.TitleUser}), "Named"},
		{"a derived record leaves the derived title", with(base, in("a", text("first")), protocol.SessionTitled{Title: "first", Source: protocol.TitleDerived}), "first"},
		{"a model title beats a derived record", with(base, in("a", text("first")), protocol.SessionTitled{Title: "first", Source: protocol.TitleDerived}, protocol.SessionTitled{Title: "Model", Source: protocol.TitleModel}), "Model"},
		{"a model title beats the derived title", with(base, protocol.SessionTitled{Title: "Model", Source: protocol.TitleModel}, in("a", text("first"))), "Model"},
		{"the newest rename wins", with(base, protocol.SessionTitled{Title: "One", Source: protocol.TitleUser}, protocol.SessionTitled{Title: "Two", Source: protocol.TitleUser}, in("a", text("first"))), "Two"},
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			if got := replay(t, tc.events).Title(); got != tc.want {
				t.Fatalf("title = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCacheExpiryFollowsTheLifetimeOfTheReadings(t *testing.T) {
	read := func(ttl int64) protocol.Payload {
		return protocol.ContextMeasured{Tokens: 10, Source: "m", CacheTTLSeconds: ttl}
	}
	other := "other/model"
	rows := []struct {
		name   string
		events []protocol.Payload
		want   time.Duration
	}{
		{"no reading", running, 0},
		{"a reading with no lifetime", with(running, read(0)), 0},
		{"a reading lifetime", with(running, read(300)), 5 * time.Minute},
		{"a later reading with no lifetime keeps the earlier one", with(running, read(300), read(0)), 5 * time.Minute},
		{"a call with no tokens is no reading", with(running, protocol.ContextMeasured{Usage: protocol.Usage{InputTokens: 1}}), 0},
		{"a compaction ends the warm prefix", with(running, read(300), protocol.CompactionApplied{FromSeq: 1, ToSeq: 2, Summary: "s"}), 0},
		{"a model change drops the earlier lifetime", with(running, read(3600), protocol.SettingsChanged{Model: &other}, read(0)), 0},
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			var want time.Time
			if tc.want > 0 {
				want = t0.Add(tc.want)
			}
			if got := replay(t, tc.events).CacheExpiry(); !got.Equal(want) {
				t.Fatalf("CacheExpiry = %v, want %v", got, want)
			}
		})
	}
}

func TestRecordedPinsKeepTheirPlaceUntilACompactionMovesTheNewestOfEachKind(t *testing.T) {
	events := with(base, says("a", protocol.DeliveryQueue, "one"), start("t1", "a"), end("t1", protocol.StopCompleted, ""),
		protocol.PinRecorded{Notice: "mcp", Text: "down", At: 2}, protocol.PinRecorded{Notice: "skills", Text: "list", At: 3}, protocol.PinRecorded{Notice: "mcp", Text: "up", At: 3})
	got := replay(t, events).Pins()
	pin := func(notice, text string, at int) Pin {
		return Pin{PinRecorded: protocol.PinRecorded{Notice: notice, Text: text, At: at}}
	}
	want := []Pin{pin("mcp", "down", 2), pin("skills", "list", 3), pin("mcp", "up", 3)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Pins() = %+v, want %+v", got, want)
	}
	s := replay(t, with(events, says("b", protocol.DeliveryQueue, "two"), start("t2", "b"), end("t2", protocol.StopCompleted, ""),
		protocol.CompactionApplied{FromSeq: 1, ToSeq: 9, Summary: "sum"}))
	n := len(s.ModelHistory())
	want = []Pin{pin("skills", "list", n), pin("mcp", "up", n)}
	if got := s.Pins(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Pins() after a compaction = %+v, want %+v", got, want)
	}
	s = replay(t, with(events, protocol.PinRecorded{Notice: "mcp"}))
	want = []Pin{pin("skills", "list", 3)}
	if got := s.Pins(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Pins() after a record with no text = %+v, want %+v", got, want)
	}
}

func TestADeclarationMarksTheHeldPinsUntilAModelStepCompletesAnAssistantItem(t *testing.T) {
	declared := protocol.PrefixDeclared{BlobKey: "k2", Bytes: 1, Model: "anthropic/m"}
	events := with(base, says("a", protocol.DeliveryQueue, "one"), start("t1", "a"), end("t1", protocol.StopCompleted, ""),
		protocol.PrefixDeclared{BlobKey: "k", Bytes: 1, Model: "anthropic/m"}, protocol.PinRecorded{Notice: "mcp-set", Text: "added", At: 1})
	if replay(t, events).PinOld("mcp-set") {
		t.Fatal("a recorded pin is marked before a declaration")
	}
	s := replay(t, with(events, declared))
	if !s.PinOld("mcp-set") {
		t.Fatal("a declaration with no compaction does not mark the pin")
	}
	if back := loadState(saveState(*s)); !back.PinOld("mcp-set") {
		t.Fatal("a checkpoint loses the mark")
	}
	cut := with(events, says("b", protocol.DeliveryQueue, "two"), start("t2", "b"), protocol.StepStarted{TurnID: "t2", Index: 0}, declared,
		protocol.StepEnded{TurnID: "t2", Index: 0},
		protocol.ItemCompleted{ItemID: "m", TurnID: "t2", Message: protocol.LogMessage{Role: protocol.RoleAssistant, Parts: []protocol.LogPart{{Type: protocol.LogPartText, Text: "restart"}}}},
		end("t2", protocol.StopInterrupted, protocol.CauseCrashed))
	if !replay(t, cut).PinOld("mcp-set") {
		t.Fatal("the close of a cut turn ends the mark before a model call")
	}
	step := with(cut, says("c", protocol.DeliveryQueue, "three"), start("t3", "c"), protocol.StepStarted{TurnID: "t3", Index: 0},
		protocol.ItemCompleted{ItemID: "r", TurnID: "t3", Message: protocol.LogMessage{Role: protocol.RoleAssistant, Parts: []protocol.LogPart{{Type: protocol.LogPartText, Text: "ok"}}}})
	if replay(t, step).PinOld("mcp-set") {
		t.Fatal("the mark outlives a completed model step")
	}
}

func TestDeclarationFollowsTheLog(t *testing.T) {
	declare := func(key string) protocol.Payload {
		return protocol.PrefixDeclared{BlobKey: key, Bytes: 10, Model: "anthropic/m"}
	}
	compact := protocol.CompactionApplied{FromSeq: 1, ToSeq: 2, Summary: "s"}
	rows := []struct {
		name   string
		events []protocol.Payload
		err    string
		due    bool
		key    string
	}{
		{"a log with no declaration is due", base, "", true, ""},
		{"a declaration ends the due state", with(base, declare("prefix-aa")), "", false, "prefix-aa"},
		{"a compaction between turns is due again", with(base, declare("prefix-aa"), compact), "", true, "prefix-aa"},
		{"a declaration after the compaction ends the due state", with(base, declare("prefix-aa"), compact, declare("prefix-aa")), "", false, "prefix-aa"},
		{"a compaction inside a turn is not due", with(running, declare("prefix-aa"), compact), "", false, "prefix-aa"},
		{"a compaction by a backend is not due", with(base, declare("prefix-aa"), protocol.CompactionApplied{FromSeq: 1, ToSeq: 2, ByBackend: true}), "", false, "prefix-aa"},
		{"a declaration needs a blob key", with(base, protocol.PrefixDeclared{Model: "anthropic/m"}), "needs a blob key and a model", false, ""},
		{"a declaration needs a model", with(base, protocol.PrefixDeclared{BlobKey: "prefix-aa"}), "needs a blob key and a model", false, ""},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			var s State
			var err error
			for _, e := range row.events {
				if err = s.Apply(record(t, s.Head()+1, e)); err != nil {
					break
				}
			}
			if row.err != "" {
				if err == nil || !strings.Contains(err.Error(), row.err) {
					t.Fatalf("Apply error = %v, want %q", err, row.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for name, st := range map[string]*State{"state": &s, "clone": s.clone()} {
				d, ok := st.Declared()
				if st.DeclarationDue() != row.due || d.BlobKey != row.key || ok != (row.key != "") {
					t.Errorf("%s: due = %v, declared = %+v %v; want due %v, key %q", name, st.DeclarationDue(), d, ok, row.due, row.key)
				}
			}
		})
	}
}

func TestOnlyAnItemOfTheBackendDeliversACodeModeInputPin(t *testing.T) {
	pin := protocol.PinRecorded{Notice: protocol.PinCodeModeInput, Text: "code", At: 1}
	item := func(id, turn, text string) protocol.Payload {
		return protocol.ItemCompleted{ItemID: id, TurnID: turn, Message: protocol.LogMessage{Role: protocol.RoleAssistant, Parts: []protocol.LogPart{{Type: protocol.LogPartText, Text: text}}}}
	}
	delivered := func(events []protocol.Payload) bool {
		pins := replay(t, events).Pins()
		return len(pins) > 0 && pins[len(pins)-1].Delivered
	}
	cut := with(base, says("a", protocol.DeliveryQueue, "one"), start("t1", "a"), pin,
		item("m", "t1", LostToRestart), end("t1", protocol.StopInterrupted, protocol.CauseCrashed))
	if delivered(cut) {
		t.Fatal("the marker of a crashed turn delivers the pin")
	}
	failed := with(base, says("a", protocol.DeliveryQueue, "one"), start("t1", "a"), pin, end("t1", protocol.StopFailed, ""))
	if delivered(failed) {
		t.Fatal("a turn that failed with no item delivers the pin")
	}
	again := with(cut, says("b", protocol.DeliveryQueue, "two"), start("t2", "b"), protocol.PinRecorded{Notice: protocol.PinCodeModeInput, Text: "code", At: 1})
	if !delivered(with(again, item("r", "t2", "ok"))) {
		t.Fatal("an item of the backend does not deliver the pin of its turn")
	}
}

func TestModelTitle(t *testing.T) {
	rows := []struct{ name, answer, want string }{
		{"the first non-empty line without quotes and a period", "\n\"Fix the flaky login test.\"\nignored", "Fix the flaky login test"},
		{"a leading Title label is removed", "Title: PostHog key failure", "PostHog key failure"},
		{"the label is removed in any case", "tItLe:  \"Average credit cards\"", "Average credit cards"},
		{"a label alone is no title", "Title:", ""},
		{"markup is no title", "<invoke:bash>", ""},
		{"a closing angle bracket is no title", "Fix a > b bug", ""},
		{"a backtick is no title", "Fix the `bash` tool", ""},
		{"ten words stay", "one two three four five six seven eight nine ten", "one two three four five six seven eight nine ten"},
		{"eleven words are no title", "one two three four five six seven eight nine ten eleven", ""},
		{"an answer with a long first line is no title", "Only a title is needed here, so I'll reply with just the title.\n\nMeeseeks Marketing Lead Onboarding", ""},
		{"a title over the byte cap is cut at a space", strings.Repeat("abcdefghi ", 9) + "abcdefghijk", strings.TrimSpace(strings.Repeat("abcdefghi ", 9))},
		{"no answer is no title", " \n ", ""},
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			if got := ModelTitle(tc.answer); got != tc.want {
				t.Fatalf("ModelTitle(%q) = %q, want %q", tc.answer, got, tc.want)
			}
		})
	}
}
