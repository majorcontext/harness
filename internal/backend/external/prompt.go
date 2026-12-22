package external

import (
	"slices"

	"go.majorcontext.com/harness/internal/eventlog"
	"go.majorcontext.com/harness/internal/prompt"
	"go.majorcontext.com/harness/internal/turn"
	"go.majorcontext.com/harness/protocol"
)

// continuation is the prompt of a run that continues a turn whose input the
// external session already took: a resume after a handoff.
const continuation = "The previous turn was interrupted. " +
	"Continue the unfinished work from the saved conversation. " +
	"Check the current state before repeating actions that may already have completed."

// HistoryDirective tells an external session that lacks part of the
// conversation to read it through the history tool before it answers.
const HistoryDirective = "You are continuing a conversation that happened on another model. " +
	"Before responding, call the " + turn.HistoryTool + " tool to read what happened so far."

// PromptParts returns the parts of the prompt that starts a run. A run that
// answers a question sends the answer, and a run that continues its turn sends
// the continuation, because the external session already holds the input. Each
// of them carries the mode text that the session owes the external harness.
func PromptParts(req turn.Request, continues bool) []protocol.LogPart {
	text, answers := answered(req)
	if !answers && !continues {
		parts := StartParts(req.Input, req.ModeText)
		for _, text := range req.TurnContext {
			parts = append(parts, protocol.LogPart{Type: protocol.LogPartEngineContext, Text: prompt.RenderEngineContext(text)})
		}
		return parts
	}
	if !answers {
		text = continuation
	}
	parts := []protocol.LogPart{{Type: protocol.LogPartText, Text: text}}
	if req.ModeText != "" {
		parts = append(parts, protocol.LogPart{Type: protocol.LogPartEngineContext, Text: req.ModeText})
	}
	return parts
}

// StartParts returns the parts of the line that starts a turn. The task lines
// of the reports of children follow in one segment, after the text of the
// other inputs;
// the text of a report is left out, because its task line holds the result.
// When only reports start the turn, the segment follows the trigger sentence
// of the runtime. A non-empty mode follows them as engine context.
func StartParts(inputs []protocol.LogMessage, mode string) []protocol.LogPart {
	report := func(m protocol.LogMessage) bool {
		return slices.ContainsFunc(m.Parts, func(p protocol.LogPart) bool { return p.Type == protocol.LogPartTaskReport })
	}
	var parts []protocol.LogPart
	var tasks []string
	for _, in := range inputs {
		for _, p := range in.Parts {
			switch {
			case p.Type == protocol.LogPartTaskReport:
				tasks = append(tasks, p.Text)
			case !report(in):
				parts = append(parts, p)
			}
		}
	}
	if len(parts) == 0 && len(tasks) > 0 {
		parts = append(parts, protocol.LogPart{Type: protocol.LogPartText, Text: eventlog.ReportTrigger})
	}
	if len(tasks) > 0 {
		parts = append(parts, protocol.LogPart{Type: protocol.LogPartEngineContext, Text: eventlog.TaskSegment(tasks)})
	}
	if mode != "" {
		parts = append(parts, protocol.LogPart{Type: protocol.LogPartEngineContext, Text: mode})
	}
	return parts
}

// answered returns the text of the answer that this turn delivers: a turn with
// no input whose history ends with the result of a question call.
func answered(req turn.Request) (string, bool) {
	if len(req.Input) > 0 || len(req.History) == 0 {
		return "", false
	}
	last := req.History[len(req.History)-1]
	if last.Role != protocol.RoleTool {
		return "", false
	}
	for _, p := range last.Parts {
		if p.Type == protocol.LogPartToolResult && p.Name == turn.AskTool && !p.IsError {
			return p.Text, true
		}
	}
	return "", false
}
