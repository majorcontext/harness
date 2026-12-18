package eventlog

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"go.majorcontext.com/harness/protocol"
)

const (
	derivedTitleWords = 8
	derivedTitleBytes = 100
	modelTitleWords   = 10
	titleLabel        = "title:"
)

// DerivedTitle is the title that an input gives: the first line of its first
// text part that has a word after its leading links, cut to a few words. A slash command and an input with no text give none.
func DerivedTitle(parts []protocol.LogPart) string {
	for _, p := range parts {
		if p.Type != protocol.LogPartText {
			continue
		}
		text := strings.TrimSpace(p.Text)
		if strings.HasPrefix(text, "/") {
			return ""
		}
		return cutTitle(text)
	}
	return ""
}

// cutTitle cuts the first line of text that has a word after its leading links
// to the words and bytes of a derived title. Text of only links gives its first line.
func cutTitle(text string) string {
	first, _, _ := strings.Cut(text, "\n")
	words := titleWords(first)
	for line := range strings.SplitSeq(text, "\n") {
		w := titleWords(line)
		for len(w) > 0 && strings.Contains(w[0], "://") {
			w = w[1:]
		}
		if len(w) > 0 {
			words = w
			break
		}
	}
	return capTitleBytes(strings.Join(words[:min(len(words), derivedTitleWords)], " "))
}

func titleWords(line string) []string {
	return strings.FieldsFunc(line, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
}

// capTitleBytes cuts title to the byte cap on a UTF-8 boundary.
func capTitleBytes(title string) string {
	if len(title) <= derivedTitleBytes {
		return title
	}
	cut := derivedTitleBytes
	for !utf8.RuneStart(title[cut]) {
		cut--
	}
	return title[:cut]
}

// TitleInput returns the first text part of parts when the input gives a derived title, else "".
func TitleInput(parts []protocol.LogPart) string {
	if DerivedTitle(parts) == "" {
		return ""
	}
	for _, p := range parts {
		if p.Type == protocol.LogPartText {
			return p.Text
		}
	}
	return ""
}

// RetitleInput returns the text of the input that gave the derived title while
// no person and no model titled the session, else "".
func (s *State) RetitleInput() string {
	if s.renamed != "" || s.modeled != "" {
		return ""
	}
	var text string
	first := uint64(0)
	for _, in := range s.inputs {
		if t := TitleInput(in.event.Parts); t != "" && (first == 0 || in.seq < first) {
			text, first = t, in.seq
		}
	}
	return text
}

// ModelTitle cleans the answer of a title model: its first non-empty line without
// surrounding quotes, a leading "Title:" label in any case, and a trailing period,
// cut at the last space before the byte cap. It is empty for no title: no line,
// a line with markup (a "<", ">", or a backtick), or a line over ten words.
func ModelTitle(answer string) string {
	for line := range strings.SplitSeq(answer, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			line = strings.TrimSpace(strings.Trim(line, `"'`))
			if len(line) >= len(titleLabel) && strings.EqualFold(line[:len(titleLabel)], titleLabel) {
				line = strings.TrimSpace(strings.Trim(strings.TrimSpace(line[len(titleLabel):]), `"'`))
			}
			line = strings.TrimSpace(strings.TrimSuffix(line, "."))
			if strings.ContainsAny(line, "<>`") {
				return ""
			}
			words := strings.FieldsFunc(line, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
			if len(words) > modelTitleWords {
				return ""
			}
			title := strings.Join(words, " ")
			capped := capTitleBytes(title)
			if len(capped) < len(title) && title[len(capped)] != ' ' {
				if i := strings.LastIndexByte(capped, ' '); i > 0 {
					capped = capped[:i]
				}
			}
			return capped
		}
	}
	return ""
}

func (s *State) applyTitled(e protocol.SessionTitled) error {
	if e.Title == "" || strings.ContainsFunc(e.Title, unicode.IsControl) {
		return illegal("session.titled has an empty title or a title with a control character")
	}
	switch e.Source {
	case protocol.TitleUser:
		s.renamed = e.Title
	case protocol.TitleModel:
		if s.renamed == "" {
			s.modeled = e.Title
		}
	case protocol.TitleDerived:
	default:
		return illegal("session.titled has source %q", e.Source)
	}
	return nil
}
