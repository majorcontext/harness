package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.majorcontext.com/harness/internal/admit"
	"go.majorcontext.com/harness/internal/backend/external"
	"go.majorcontext.com/harness/internal/modelref"
	"go.majorcontext.com/harness/internal/turn"
	"go.majorcontext.com/harness/protocol"
)

// run is one process of the CLI: it maps the updates of the external session
// to items of the turn. One goroutine owns it, except what tools.go names.
type run struct {
	out     turn.Sink
	turnID  string
	workDir string
	read    func(key string) ([]byte, error)
	proc    *external.Process
	bridge
	// saved is the external session, and Turn the turn that it holds the input of.
	saved external.Mirror
	// continues reports a run of a turn whose input the CLI already took.
	continues bool

	nextID int
	// prompts holds the start time of each prompt with no result yet. A steer
	// input is a prompt of its own: the CLI ends the running prompt at once and
	// carries the turn on under the new one, so the turn ends with the last result.
	prompts map[int]time.Time
	taken   bool
	first   time.Time
	// failure is the error of the newest prompt result, and cancelled reports a prompt that ended by a cancel.
	failure   error
	cancelled bool
	// stopping refuses each permission request after a cancel.
	stopping     bool
	used, window int64

	// pending is the assistant item that later chunks of the same step join.
	pending *protocol.LogMessage
	step    string
	calls   map[string]*call
	ended   map[string]bool
	// asked is the question call that waits for the user when the run ends.
	asked string
	steer bool
}

var (
	errExited    = errors.New("antigravity: the CLI exited before its result")
	errAsked     = errors.New("antigravity: the turn waits for the answer to a question")
	errCancelled = errors.New("antigravity: the CLI cancelled the turn")
)

func (r *run) cleanup() {
	if r.tools != nil {
		r.tools.Close()
	}
}

func (r *run) save() error {
	head, err := r.saved.Head()
	if err != nil {
		return err
	}
	return r.out.SaveState(stateKey, turn.Snapshot{Head: head})
}

func (r *run) send(m message) error {
	m.Version = "2.0"
	return r.proc.Send(m)
}

// request sends a request and handles frames until its response.
func (r *run) request(ctx context.Context, method string, params any) (result, error) {
	r.nextID++
	id := strconv.Itoa(r.nextID)
	if err := r.send(message{ID: r.nextID, Method: method, Params: params}); err != nil {
		return result{}, fmt.Errorf("%w: %w", errExited, err)
	}
	for {
		select {
		case line, ok := <-r.proc.Lines():
			if !ok {
				return result{}, errExited
			}
			f, ok := decode(line)
			switch {
			case !ok:
			case f.Method == "" && string(f.ID) == id && f.Error != nil:
				return result{}, f.Error
			case f.Method == "" && string(f.ID) == id:
				return f.Result, nil
			default:
				if err := r.handle(f); err != nil {
					return result{}, err
				}
			}
		case <-ctx.Done():
			return result{}, context.Cause(ctx)
		}
	}
}

func decode(line []byte) (frame, bool) {
	var f frame
	return f, json.Unmarshal(line, &f) == nil
}

// configure sets the model and the effort of the session when they differ.
func (r *run) configure(ctx context.Context, options []configOption, model string, effort modelref.Effort) error {
	set := func(id, value string) error {
		res, err := r.request(ctx, "session/set_config_option", optionParams{SessionID: r.saved.SessionID, ConfigID: id, Value: value})
		if err == nil && len(res.ConfigOptions) > 0 {
			options = res.ConfigOptions
		}
		return err
	}
	if o := optionOf(options, "model"); model != "" && o.CurrentValue != model {
		if err := set("model", model); err != nil {
			return err
		}
	}
	o := optionOf(options, "thought_level")
	if level := thoughtLevel(o, effort); level != "" && level != o.CurrentValue {
		return set(o.ID, level)
	}
	return nil
}

func optionOf(options []configOption, id string) configOption {
	i := slices.IndexFunc(options, func(o configOption) bool { return o.ID == id })
	if i < 0 {
		return configOption{}
	}
	return options[i]
}

// noThought is the thought_level of a model that can turn its thinking off.
const noThought = "none"

// thoughtLevel returns the value of o for effort, or "" to keep the value.
func thoughtLevel(o configOption, effort modelref.Effort) string {
	var levels []string
	off := false
	for _, v := range o.Options {
		off = off || v.Value == noThought
		levels = append(levels, v.Value)
	}
	switch {
	case effort == modelref.EffortUnset || len(levels) == 0:
		return ""
	case effort == modelref.EffortOff && off:
		return noThought
	case effort == modelref.EffortOff:
		effort = modelref.EffortMinimal
	}
	if level := string(effort.ClampTo(levels)); slices.Contains(levels, level) {
		return level
	}
	return ""
}

// drive sends the prompt of the turn and handles frames until each prompt has
// its result.
func (r *run) drive(ctx context.Context, req turn.Request) error {
	if req.Purpose == turn.PurposeCompaction {
		r.out.Status(protocol.StatusFrame{Status: protocol.StatusCompacting})
		defer func() {
			status := protocol.StatusRunning
			if len(r.prompts) > 0 || r.failure != nil {
				status = protocol.StatusCompactionFailed
			}
			r.out.Status(protocol.StatusFrame{Status: status})
		}()
	}
	if err := r.prompt(external.PromptParts(req, r.continues)); err != nil {
		return err
	}
	for len(r.prompts) > 0 {
		select {
		case line, ok := <-r.proc.Lines():
			if !ok {
				return errExited
			}
			if err := r.line(line); err != nil {
				return err
			}
		case m := <-r.matches:
			r.waiting = append(r.waiting, m)
			r.match()
		case r.asked = <-r.askedCh:
			return errAsked
		case <-req.Steered:
			r.steer = true
		case <-ctx.Done():
			return context.Cause(ctx)
		}
		if r.steer && len(r.prompts) > 0 && !r.asking() {
			if err := r.steered(); err != nil {
				return err
			}
		}
	}
	return r.failure
}

// steered sends each queued steer input as a prompt of its own.
func (r *run) steered() error {
	r.steer = false
	if err := r.flush(); err != nil {
		return err
	}
	msgs, err := r.out.Steer()
	if err != nil {
		return err
	}
	for _, m := range msgs {
		if err := r.prompt(m.Parts); err != nil {
			return err
		}
	}
	return nil
}

func (r *run) prompt(parts []protocol.LogPart) error {
	blocks, err := promptBlocks(parts, r.workDir, r.read)
	if err != nil {
		return err
	}
	r.nextID++
	if err := r.send(message{ID: r.nextID, Method: "session/prompt", Params: promptParams{SessionID: r.saved.SessionID, Prompt: blocks}}); err != nil {
		return fmt.Errorf("%w: %w", errExited, err)
	}
	r.prompts[r.nextID], r.taken = time.Now(), true
	return nil
}

// promptBlocks returns the content blocks of parts: one text block, then the
// images. The CLI reads any other attachment from the work directory.
func promptBlocks(parts []protocol.LogPart, workDir string, read func(string) ([]byte, error)) ([]promptBlock, error) {
	var texts []string
	var images []promptBlock
	for _, p := range parts {
		switch {
		case p.Type == protocol.LogPartText, p.Type == protocol.LogPartEngineContext:
			texts = append(texts, p.Text)
		case p.Type != protocol.LogPartBlob:
		case admit.IsNative(p.MediaType) && strings.HasPrefix(p.MediaType, "image/"):
			data, err := read(p.BlobKey)
			if err != nil {
				return nil, fmt.Errorf("antigravity: attachment %s: %w", p.BlobKey, err)
			}
			images = append(images, promptBlock{Type: "image", MimeType: p.MediaType, Data: data})
		default:
			note, err := turn.AttachmentNote(workDir, p, read)
			if err != nil {
				return nil, fmt.Errorf("antigravity: %w", err)
			}
			texts = append(texts, note)
		}
	}
	if text := strings.Join(texts, "\n\n"); text != "" {
		return append([]promptBlock{{Type: "text", Text: text}}, images...), nil
	}
	return images, nil
}

// finish cancels what still runs, ends the process, and returns the turn
// error. A stopped turn keeps every item that the CLI finished, and completes
// only when the CLI finished the turn.
func (r *run) finish(ctx context.Context, err error) error {
	stopped := ctx.Err() != nil
	if len(r.prompts) > 0 && (stopped || r.asked != "") {
		if derr := r.cancel(); derr != nil && !errors.Is(derr, errExited) {
			err = errors.Join(err, derr)
		}
	}
	r.proc.CloseInput()
	if len(r.prompts) > 0 {
		r.proc.Interrupt()
	}
	exit := r.proc.Finish(grace, nil)
	if ferr := r.flush(); ferr != nil {
		return ferr
	}
	switch {
	case r.asked != "" && !stopped:
		return nil
	case stopped && (!r.taken || r.cancelled || r.failure != nil || len(r.prompts) > 0):
		return r.handoff(context.Cause(ctx))
	case stopped:
		return nil
	case errors.Is(err, errExited):
		return fmt.Errorf("%w: %w", turn.ErrRetryable, errors.Join(err, exit))
	}
	return err
}

// handoff records that the external session holds the input of a turn that
// the next owner of the session resumes.
func (r *run) handoff(cause error) error {
	if r.taken && errors.Is(cause, turn.ErrHandoff) {
		r.saved.Turn = r.turnID
		if err := r.save(); err != nil {
			return errors.Join(cause, err)
		}
	}
	return cause
}

// cancel ends the running prompts and records what the CLI still reports.
func (r *run) cancel() error {
	r.stopping = true
	if err := r.send(message{Method: "session/cancel", Params: cancelParams{SessionID: r.saved.SessionID}}); err != nil {
		return errExited
	}
	t := time.NewTimer(grace)
	defer t.Stop()
	for len(r.prompts) > 0 {
		select {
		case line, ok := <-r.proc.Lines():
			if !ok {
				return errExited
			}
			if err := r.line(line); err != nil {
				return err
			}
		case <-t.C:
			return nil
		}
	}
	return nil
}
