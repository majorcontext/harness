// Package session runs each live session as one actor goroutine. The actor
// owns the session State, its Ownership, and every append to its log.
package session

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.majorcontext.com/harness/internal/eventlog"
	"go.majorcontext.com/harness/internal/prompt"
	"go.majorcontext.com/harness/internal/turn"
	"go.majorcontext.com/harness/protocol"

	"go.opentelemetry.io/otel/trace"
)

var (
	// ErrConflict reports an append whose expected seq is not the log head,
	// or a SyncBatch whose records differ from the records of the receiver.
	ErrConflict = &protocol.Error{Code: protocol.CodeSyncConflict, Message: "harness: append conflict"}
	// ErrNotFound reports a session with an empty log.
	ErrNotFound = &protocol.Error{Code: protocol.CodeSessionNotFound, Message: "harness: session not found"}
	// ErrUnreplayable reports a log that does not replay: a record that does not decode or break a rule of the log.
	ErrUnreplayable = &protocol.Error{Code: protocol.CodeSessionUnreplayable, Message: "harness: log does not replay"}
	// ErrExists reports a create of a session that has a log.
	ErrExists = &protocol.Error{Code: protocol.CodeSessionExists, Message: "harness: session exists"}
	// ErrNotOwned reports a session whose actor stopped: it was fenced, lost, or released.
	ErrNotOwned = &protocol.Error{Code: protocol.CodeSessionNotOwned, Message: "harness: session not owned"}
	// ErrReleased is the stop cause of a session that Release or a Close handed off.
	ErrReleased = notOwned("released")
	// ErrEnded is the stop cause of a session that End stopped.
	ErrEnded = notOwned("ended")
	// ErrOwnershipLost is the stop cause of a session whose grant ended without Release, or whose append or Sync found another owner.
	ErrOwnershipLost = notOwned("ownership lost")
	// ErrHeld reports a session that another owner holds.
	ErrHeld = notOwned("held by another owner")
	// ErrInputConflict reports an input ID admitted with another body.
	ErrInputConflict = &protocol.Error{Code: protocol.CodeInputConflict, Message: "harness: input conflict"}
	// ErrTurnMismatch reports a turn ID that is not the running turn.
	ErrTurnMismatch = &protocol.Error{Code: protocol.CodeTurnMismatch, Message: "harness: turn mismatch"}
)

// notOwned returns a session_not_owned Error that only an Error of the same cause matches, besides ErrNotOwned.
func notOwned(cause string) *protocol.Error {
	return &protocol.Error{Code: protocol.CodeSessionNotOwned, Message: "harness: session not owned: " + cause,
		Details: map[string]any{protocol.CauseKey: cause}}
}

type takeover struct {
	id       string
	conflict error
}

func (t *takeover) Error() string {
	return "harness: session not owned: another process took over session " + t.id
}
func (t *takeover) Unwrap() []error { return []error{ErrOwnershipLost, t.conflict} }

// takenOver returns the stop cause of a session whose append conflicted with a later owner. It matches ErrOwnershipLost and ErrConflict.
func takenOver(id string, conflict error) error { return &takeover{id: id, conflict: conflict} }

// Log is the record log of one session. Append fails with an error that
// matches ErrConflict when expectedSeq is not the head.
type Log interface {
	Head(ctx context.Context) (uint64, error)
	Append(ctx context.Context, expectedSeq uint64, records ...[]byte) error
	Read(ctx context.Context, afterSeq uint64, limit int) ([]eventlog.Record, error)
}

// Blobs holds the blobs of one session.
type Blobs interface {
	PutBlob(ctx context.Context, key string, r io.Reader) error
	GetBlob(ctx context.Context, key string) (io.ReadCloser, error)
}

// Storage is the log and the blobs of one session.
type Storage interface {
	Log
	Blobs
}

// Ownership is the grant to run one session.
type Ownership interface {
	Epoch() uint64
	Lost() <-chan struct{}
	Release(ctx context.Context) error
}

// releaseBound bounds the Release call of an Ownership that no caller waits for.
const releaseBound = 10 * time.Second

// Discard releases own on a path with no caller to return the error to. It
// bounds the call and logs a failure.
func Discard(own Ownership, id string, log *slog.Logger) {
	if err := ReleaseBounded(own); err != nil {
		cmp.Or(log, slog.Default()).Warn("harness: release ownership", "session", id, "err", err)
	}
}

// ReleaseBounded releases own with a bound of releaseBound and returns the
// error, for a path with a caller to report it to.
func ReleaseBounded(own Ownership) error {
	ctx, cancel := context.WithTimeout(context.Background(), releaseBound)
	defer cancel()
	return own.Release(ctx)
}

// Config is what an actor needs. The actor releases Ownership when it stops,
// and also when Create or Open fails.
type Config struct {
	ID        string
	Store     Storage
	Ownership Ownership
	// Owner names this process in owner.acquired.
	Owner   string
	Backend turn.Backend
	// Check reports why a session at model from that allows tools cannot
	// move to model to. nil accepts every model.
	Check func(from, to string, tools []string) error
	// AskUserQuestion lets a session ask the user a question; the embedder
	// answers with Resolve.
	AskUserQuestion bool
	// WebSearch offers the native web search of the provider to a turn whose model has one and whose session allows web_search.
	WebSearch bool
	// Version is the build version that the engine banner names. Each model
	// call of a turn sends the banner as engine context. Empty: none.
	Version string
	// Evaluator is the model that judges goal turns.
	Evaluator string
	// TitleModel is the model that writes the title of a root session from its first prompt. Empty: none.
	TitleModel string
	// Source gives the tools of each model call, and the hooks around each
	// tool call. nil: no tool.
	Source turn.Source
	// Record wraps the whole Source of a turn, the tools of the actor included, to observe what each model call sends. nil: none.
	Record func(turn.Source) turn.Source
	// Retain gives a harness-loop turn read_tool_result and keeps each large
	// result out of the history, after the hooks of Source.
	Retain bool
	// Prompt reads the system prompt of a new session: the segments, the files that they come from, and the
	// embedded skills. A declaration calls it when it is built. A turn of a backend that owns the loop, and a call
	// that has no declaration, use the first result of the process. nil: an empty prompt.
	Prompt func(ctx context.Context) prompt.Info
	// Used receives the system prompt that a model call sends. nil: none.
	Used func(prompt.Info)
	// SkillsNotice returns the notice of the embedded skills of the session after the history of at messages,
	// compared with the declared list. It returns false when the session has no embedded skills. nil: none.
	SkillsNotice func(declared []prompt.Embedded, at int) (turn.Notice, bool)
	// SystemCacheBreakpoint selects the system block to cache; nil uses the provider default.
	SystemCacheBreakpoint *int
	// SystemOverride says that the caller supplied the session prompt.
	SystemOverride bool
	// Sent records the system prompt that a backend that builds its own sent.
	Sent func(system string)
	// Appended receives the events of each append, the state after it, and
	// the span context of the last ended turn (zero when this process did not
	// run it), on the actor goroutine. It must not block, wait for the actor,
	// or keep the state. nil: none.
	Appended func([]protocol.Payload, *eventlog.State, trace.SpanContext)
	// Sync receives every durable record. nil: no replication.
	Sync Sync
	// Log receives the log lines of the actor and of its turns. nil: slog.Default().
	Log *slog.Logger
	// Limits bounds how each turn recovers from a failed model call.
	Limits turn.Limits
	// MaxTokens caps the response of each model call of a turn. Zero: the backend default.
	MaxTokens int
	// Params runs the chat.params hooks before each model call of a turn. nil: none.
	Params func(ctx context.Context, p turn.CallParams) turn.CallParams
	// Threshold is the share of the context window at which the next turn compacts first.
	Threshold float64
	// KeepTurns is the number of newest turns that a compaction keeps.
	KeepTurns int
	// Base bounds the actor. When it ends, the actor stops without an append.
	Base context.Context
	// Go runs a goroutine that the runtime waits for at shutdown.
	Go func(func())
	// Done runs once after the actor stops, with the function that closes
	// the Done channel of the actor. The runtime forgets the session and calls
	// closeDone in one step, so Open returns the actor until its Done closes.
	Done func(closeDone func())
}

// View is an immutable snapshot that the actor publishes after each append.
type View struct {
	Session protocol.Session
	// Unsettled are the spawned children that have not settled, sorted.
	Unsettled []string
	Stopped   bool
	changed   chan struct{}
}

// Actor is the one goroutine that runs a session.
type Actor struct {
	cfg  Config
	mail chan func()
	quit chan struct{}
	done chan struct{}
	view atomic.Pointer[View]
	live live
	// lastTurn is the span of the newest turn that this actor started.
	lastTurn turnSpan

	// rejected closes when Sync rejects a batch for good.
	rejected chan struct{}
	flushed  chan struct{}
	synced   atomic.Uint64
	syncErr  error

	// launched is set by Run. Until then, spawn holds each run in pending.
	launched bool
	pending  []func()
	// runs counts the turn, compaction, and judge goroutines.
	runs sync.WaitGroup
	// warming is the warm-up that Run started. nil: none.
	warming *warmup

	state *eventlog.State
	// fenced is the seq of the owner.acquired record of this actor.
	fenced uint64
	// chunks counts the state chunks that this ownership wrote for each backend.
	chunks       map[string]int
	run          *running
	pendingModel string
	latched      bool
	// summaryFailedTurn is the turn whose automatic summary failed. That turn does not retry.
	summaryFailedTurn string
	// compactInput is the ID of the queued compactCommand input that the next turn runs.
	compactInput string
	releasing    []func(struct{}, error)
	stopped      bool
	// endCause is the cause that a requested stop gives, and cause is the
	// first cause of the stop. Only the actor goroutine writes them, before
	// done closes.
	endCause error
	cause    error
	// releaseErr is the error of Ownership.Release, set before done closes.
	releaseErr error
	retryStop  context.CancelFunc
	// titleCancel stops the title call, if one runs.
	titleCancel context.CancelFunc
	// titling is true while a title call runs.
	titling bool
	retryAt time.Time
	// pins holds the engine context that the model reads inside the history.
	pins turn.Pins
	// declMu orders the calls of declare. decl is the decoded blob of the newest declaration, read once for each process.
	declMu      sync.Mutex
	decl        decodedDeclaration
	declChecked bool
	oversized   bool
	startMu     sync.Mutex
	started     *prompt.Info
	// turnCtx holds the turn context of each queued input by input ID. It is
	// in no log and does not outlive the process.
	turnCtx map[string]string
}

func newActor(cfg Config, s *eventlog.State) *Actor {
	a := &Actor{cfg: cfg, mail: make(chan func()), quit: make(chan struct{}), done: make(chan struct{}),
		rejected: make(chan struct{}), flushed: make(chan struct{}), state: s, pins: restoredPins(s), turnCtx: map[string]string{}}
	a.view.Store(&View{changed: make(chan struct{})})
	a.publish(false)
	return a
}

// Create appends session.created and owner.acquired to an empty log. A
// first input starts the first turn in the same append. Run runs the session.
func Create(ctx context.Context, cfg Config, c protocol.SessionCreated, first *protocol.InputAdmitted) (*Actor, error) {
	a := newActor(cfg, &eventlog.State{})
	events := []protocol.Payload{c, protocol.OwnerAcquired{Epoch: cfg.Ownership.Epoch(), Owner: cfg.Owner}}
	a.fenced = uint64(len(events))
	turnID := newID("turn")
	if first != nil {
		events = append(events, *first, protocol.TurnStarted{TurnID: turnID, InputIDs: []string{first.InputID}})
	}
	if err := a.appendCtx(ctx, events...); err != nil {
		Discard(cfg.Ownership, cfg.ID, cfg.Log)
		if errors.Is(err, ErrConflict) {
			return nil, fmt.Errorf("%w: %s", ErrExists, cfg.ID)
		}
		return nil, err
	}
	if first != nil {
		a.start(turnID, []string{first.InputID})
	}
	return a, nil
}

// Open fences earlier owners, replays the log, and resumes it.
func Open(ctx context.Context, cfg Config) (*Actor, error) {
	return OpenWithSettings(ctx, cfg, protocol.SettingsChanged{})
}

// OpenWithSettings applies settings after replay and before the session resumes.
func OpenWithSettings(ctx context.Context, cfg Config, changes protocol.SettingsChanged) (*Actor, error) {
	a, err := open(ctx, cfg, changes)
	if err != nil {
		Discard(cfg.Ownership, cfg.ID, cfg.Log)
		return nil, err
	}
	return a, nil
}

// Run starts the actor goroutine, the Sync sender, and the run that Create
// or Open started. Call it once, after the actor is published: a tool of
// that run can look up its own session.
func (a *Actor) Run() {
	a.warm()
	a.launched = true
	for _, f := range a.pending {
		a.cfg.Go(f)
	}
	a.pending = nil
	a.cfg.Go(a.loop)
	if a.cfg.Sync == nil {
		close(a.flushed)
		return
	}
	a.cfg.Go(func() {
		a.syncErr = a.replicate()
		close(a.flushed)
	})
}

func open(ctx context.Context, cfg Config, changes protocol.SettingsChanged) (*Actor, error) {
	head, err := fence(ctx, cfg)
	if err != nil {
		return nil, err
	}
	s := &eventlog.State{}
	if cfg.Limits.StopAfterContext != nil {
		s.TrackTurnItems()
	}
	if err := replay(ctx, cfg.Store, s, head); err != nil {
		return nil, err
	}
	a := newActor(cfg, s)
	a.fenced = head
	if err := a.applySettings(ctx, changes, nil); err != nil {
		return nil, err
	}
	if err := a.endCommands(ctx, "harness restarted"); err != nil {
		return nil, err
	}
	t, ok := s.Turn()
	switch {
	case ok && t.Suspended:
		events := []protocol.Payload{protocol.TurnResumed{TurnID: t.ID, Count: t.Resumes + 1}}
		if t.StepOpen {
			events = append(events, protocol.StepEnded{TurnID: t.ID, Index: t.NextStep})
		}
		err = a.appendCtx(ctx, events...)
		if err == nil {
			a.start(t.ID, t.InputIDs)
		}
	case ok:
		err = a.endTurn(ctx, protocol.TurnEnded{TurnID: t.ID, StopReason: protocol.StopInterrupted, Cause: protocol.CauseCrashed}, cutOff, "")
		if err == nil {
			err = a.settle(true)
		}
	case !a.waitsForInput():
		err = a.settle(true)
	}
	if err == nil {
		err = a.blockUndriven()
	}
	return a, err
}

// waitsForInput reports whether the last turn failed at a usage limit of
// the provider. Its queued inputs then wait for the next input, live and
// after a restart.
func (a *Actor) waitsForInput() bool {
	last := a.state.LastEnded()
	return last.Cause == protocol.CauseProviderExhausted
}

// fence appends owner.acquired at the head. An append of an earlier owner
// that lands first is ordered before the fence.
func fence(ctx context.Context, cfg Config) (uint64, error) {
	for {
		head, err := cfg.Store.Head(ctx)
		if err != nil {
			return 0, err
		}
		if head == 0 {
			return 0, fmt.Errorf("%w: %s", ErrNotFound, cfg.ID)
		}
		ev := protocol.OwnerAcquired{Epoch: cfg.Ownership.Epoch(), Owner: cfg.Owner}
		data, err := eventlog.Envelope{Seq: head + 1, Time: time.Now(), Event: ev}.Encode()
		if err != nil {
			return 0, err
		}
		err = cfg.Store.Append(ctx, head, data)
		if !errors.Is(err, ErrConflict) {
			return head + 1, err
		}
	}
}

const page = 512

type replayState interface {
	Head() uint64
	Apply(eventlog.Record) error
}

func replay(ctx context.Context, log Log, s replayState, through uint64) error {
	for s.Head() < through {
		recs, err := log.Read(ctx, s.Head(), int(min(through-s.Head(), page)))
		if err != nil {
			return err
		}
		if len(recs) == 0 {
			return fmt.Errorf("%w: log ends at %d before seq %d", ErrUnreplayable, s.Head(), through)
		}
		for _, r := range recs {
			if err := s.Apply(r); err != nil {
				return fmt.Errorf("%w: %w", ErrUnreplayable, err)
			}
		}
	}
	return nil
}

// ReplayLight replays a log through head into a light state without owning it.
func ReplayLight(ctx context.Context, log Log, s *eventlog.LightState, head uint64) error {
	return replay(ctx, log, s, head)
}

// LoadThrough replays a log through head without owning it.
func LoadThrough(ctx context.Context, log Log, head uint64) (*eventlog.State, error) {
	s := &eventlog.State{}
	return s, replay(ctx, log, s, head)
}

// Load replays a whole log without owning it.
func Load(ctx context.Context, id string, log Log) (*eventlog.State, error) {
	head, err := log.Head(ctx)
	if err != nil {
		return nil, err
	}
	if head == 0 {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	s := &eventlog.State{}
	return s, replay(ctx, log, s, head)
}

func (a *Actor) loop() {
	defer a.finish()
	a.retryLater()
	for !a.stopped {
		select {
		case f := <-a.mail:
			if !a.lost() {
				f()
			}
		case <-a.cfg.Ownership.Lost():
			a.stopWith(ErrOwnershipLost)
		case <-a.cfg.Base.Done():
			a.stopWith(ErrReleased)
		case <-a.rejected:
			a.stopWith(nil)
		}
	}
}

// stopWith marks the actor stopped. A requested or settled cause stays.
// With neither, nil leaves the cause to finish, which reads the Sync rejection.
func (a *Actor) stopWith(cause error) {
	a.stopped = true
	if a.cause == nil {
		a.cause = cmp.Or(a.endCause, cause)
	}
}

// spawn runs f as a run of the actor on a goroutine that the runtime waits
// for. Before Run, it holds f.
func (a *Actor) spawn(f func()) {
	a.runs.Add(1)
	g := func() {
		defer a.runs.Done()
		f()
	}
	if !a.launched {
		a.pending = append(a.pending, g)
		return
	}
	a.cfg.Go(g)
}

// lost reports whether the ownership ended. A select picks among ready
// cases at random, so the actor checks this before each command and append.
func (a *Actor) lost() bool {
	revoked, cause := a.revocation()
	if revoked {
		a.stopWith(cause)
	}
	return revoked
}

// revoked reports whether Lost closed, Base ended, or Sync rejected a batch.
func (a *Actor) revoked() bool {
	revoked, _ := a.revocation()
	return revoked
}

// revocation reports whether the ownership ended and why. A Sync rejection
// has no cause yet.
func (a *Actor) revocation() (revoked bool, cause error) {
	select {
	case <-a.cfg.Ownership.Lost():
		return true, ErrOwnershipLost
	case <-a.cfg.Base.Done():
		return true, ErrReleased
	case <-a.rejected:
		return true, nil
	default:
		return false, nil
	}
}

// finish waits for every run to exit before it releases the ownership, so
// the next owner never runs beside a run of this actor. quit is closed, so
// each call of a run returns ErrNotOwned.
func (a *Actor) finish() {
	if a.run != nil {
		a.run.cancel(ErrNotOwned)
	}
	if a.titleCancel != nil {
		a.titleCancel()
	}
	a.publish(true)
	close(a.quit)
	a.runs.Wait()
	<-a.flushed
	ctx, cancel := context.WithTimeout(context.WithoutCancel(a.cfg.Base), releaseBound)
	a.releaseErr = a.cfg.Ownership.Release(ctx)
	cancel()
	if a.releaseErr != nil {
		a.log().Warn("harness: release ownership", "session", a.cfg.ID, "err", a.releaseErr)
	}
	a.settleCause()
	a.cfg.Done(func() { close(a.done) })
}

// settleCause gives a stop that no request or revocation explained its cause:
// the Sync rejection, else a release.
func (a *Actor) settleCause() {
	switch {
	case a.cause != nil:
	case a.Rejected() && errors.Is(a.syncErr, ErrNotOwned):
		a.cause = a.syncErr
	case a.Rejected():
		a.cause = fmt.Errorf("%w: %w", ErrNotOwned, a.syncErr)
	default:
		a.cause = ErrReleased
	}
}

// Done closes after the actor stops, each of its runs exits, Sync
// acknowledges its last record or the ownership ends, and the actor
// releases its Ownership.
func (a *Actor) Done() <-chan struct{} { return a.done }

// Err returns nil before Done closes, and then the cause of the stop. The
// cause matches ErrNotOwned and one of ErrReleased, ErrEnded, and
// ErrOwnershipLost, or wraps the Sync rejection or the append error that
// stopped the actor.
func (a *Actor) Err() error {
	select {
	case <-a.done:
		return a.cause
	default:
		return nil
	}
}

// View returns the newest published view.
func (a *Actor) View() *View { return a.view.Load() }

// Read runs f on the actor goroutine with the state of the session, which f
// must not keep. It fails with ErrNotOwned once the actor stops. When Read
// returns, f is not running and never runs, so a caller may read what f wrote
// whatever the error.
func (a *Actor) Read(ctx context.Context, f func(*eventlog.State)) error {
	var claimed atomic.Bool
	ended := make(chan struct{})
	_, err := call(ctx, a, func(reply func(struct{}, error)) {
		if claimed.CompareAndSwap(false, true) {
			f(a.state)
		}
		close(ended)
		reply(struct{}{}, nil)
	})
	if err != nil && !claimed.CompareAndSwap(false, true) {
		<-ended
	}
	return err
}

func (a *Actor) publish(stopped bool, appended ...protocol.Payload) {
	caps := a.cfg.Backend.Capabilities(a.state.Model())
	next := &View{Session: Describe(a.cfg.ID, a.state, caps, a.cfg.Threshold), Unsettled: a.state.Unsettled(),
		Stopped: stopped, changed: make(chan struct{})}
	a.live.mu.Lock()
	defer a.live.mu.Unlock()
	a.live.settle(appended)
	if stopped {
		a.live.stop()
	}
	close(a.view.Swap(next).changed)
}

type reply[T any] struct {
	v   T
	err error
}

// call refuses new commands once a requested stop starts. An admitted command calls
// its reply func exactly once, at once or later from another command.
func call[T any](ctx context.Context, a *Actor, f func(func(T, error))) (T, error) {
	return callRun(ctx, a, func(reply func(T, error)) {
		if a.endCause != nil {
			var zero T
			reply(zero, ErrNotOwned)
			return
		}
		f(reply)
	})
}

func callRun[T any](ctx context.Context, a *Actor, f func(func(T, error))) (T, error) {
	ch := make(chan reply[T], 1)
	cmd := func() { f(func(v T, err error) { ch <- reply[T]{v, err} }) }
	var zero T
	select {
	case a.mail <- cmd:
	case <-a.quit:
		return zero, ErrNotOwned
	case <-ctx.Done():
		return zero, ctx.Err()
	}
	select {
	case r := <-ch:
		return r.v, r.err
	case <-a.quit:
		select {
		case r := <-ch:
			return r.v, r.err
		default:
			return zero, ErrNotOwned
		}
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

func (a *Actor) append(events ...protocol.Payload) error {
	return a.appendCtx(a.cfg.Base, events...)
}

// appendCtx checks, appends, and applies events. Any store error stops the
// actor: the next Open fences and replays from the store. Only a conflict
// means that another owner holds the session.
func (a *Actor) appendCtx(ctx context.Context, events ...protocol.Payload) error {
	untitled := a.state.Title() == ""
	if untitled && a.cfg.TitleModel == "" && a.state.Summary().ParentID == "" {
		events = withDerivedTitle(events)
	}
	if err := eventlog.Check(a.state, events); err != nil {
		return err
	}
	head, now := a.state.Head(), time.Now()
	recs := make([][]byte, len(events))
	for i, e := range events {
		data, err := eventlog.Envelope{Seq: head + uint64(i) + 1, Time: now, Event: e}.Encode()
		if err != nil {
			return err
		}
		recs[i] = data
	}
	if a.lost() {
		return ErrNotOwned
	}
	if err := a.cfg.Store.Append(ctx, head, recs...); err != nil {
		if errors.Is(err, ErrConflict) {
			lost := takenOver(a.cfg.ID, err)
			a.stopWith(lost)
			return lost
		}
		if baseErr := a.cfg.Base.Err(); baseErr != nil && errors.Is(err, baseErr) {
			a.stopWith(ErrReleased)
			return err
		}
		a.stopWith(fmt.Errorf("%w: %w", ErrNotOwned, err))
		return err
	}
	for i, data := range recs {
		if err := a.state.Apply(eventlog.Record{Seq: head + uint64(i) + 1, Data: data}); err != nil {
			a.stopWith(fmt.Errorf("%w: %w", ErrNotOwned, err))
			return err
		}
	}
	if untitled && a.state.Title() != "" {
		a.startTitle(events)
	}
	if i := slices.IndexFunc(events, func(e protocol.Payload) bool { _, ok := e.(protocol.CompactionApplied); return ok }); i >= 0 {
		a.pins.Move(len(a.state.ModelHistory()), events[i].(protocol.CompactionApplied).ByBackend)
		if a.run != nil {
			a.run.moveContext(len(a.state.ModelHistory()))
		}
	}
	for _, e := range events {
		if w, ok := e.(protocol.InputWithdrawn); ok {
			delete(a.turnCtx, w.InputID)
		}
	}
	if g, _ := a.state.Goal(); g.State != protocol.GoalPaused || !g.RetryAt.Equal(a.retryAt) {
		a.stopRetry()
	}
	if a.cfg.Appended != nil {
		a.cfg.Appended(events, a.state, a.endedSpan())
	}
	a.publish(false, events...)
	return nil
}

func newID(prefix string) string { return prefix + "_" + strings.ToLower(rand.Text()) }

func (a *Actor) log() *slog.Logger { return cmp.Or(a.cfg.Log, slog.Default()) }
