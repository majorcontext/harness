package message

import (
	"fmt"
	"strings"
)

// Split returns the content of tr for a wire that sends the text and the images of a result apart: the text lines
// that are not empty, the images that every transcoder can build, and the quoted media type of each other attachment.
func (tr *ToolResult) Split() (lines []string, images []*Blob, omitted []string) {
	for _, p := range tr.SafeContent() {
		var text string
		switch p := p.(type) {
		case *Text:
			text = p.Text
		case *EngineContext:
			text = p.Text
		case *Blob:
			if buildSafeBlob(p) {
				images = append(images, p)
			} else {
				omitted = append(omitted, fmt.Sprintf("%q", p.MediaType))
			}
		}
		if text != "" {
			lines = append(lines, text)
		}
	}
	return lines, images, omitted
}

// OmittedNote is the line that tells the model which attachments of a result a wire did not send, or "" for none.
func OmittedNote(types []string) string {
	if len(types) == 0 {
		return ""
	}
	return fmt.Sprintf("[%d attachment(s) omitted: %s]", len(types), strings.Join(types, ", "))
}
