package provider

import (
	"cmp"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// ErrOutputBudgetExhausted is a response that spent its whole output cap on reasoning, with no text and no tool call.
var ErrOutputBudgetExhausted = errors.New("the model used its whole output budget on thinking and gave no answer")

// HTTPError reports a status and a bounded excerpt of an unshaped response body.
func HTTPError(name string, status int, body []byte) error {
	truncated := len(body) > 512
	if truncated {
		body = body[:512]
	}
	text := strings.ToValidUTF8(string(body), "�")
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, text)
	text = strings.Join(strings.Fields(text), " ")
	if truncated {
		if text != "" {
			text += " "
		}
		text += "...[truncated]"
	}
	if text == "" {
		return fmt.Errorf("%s: HTTP %d", name, status)
	}
	return fmt.Errorf("%s: HTTP %d: %s", name, status, text)
}

// ErrorKind classifies an error reported by a provider.
type ErrorKind int

const (
	// ErrKindUnknown is an unclassified error.
	ErrKindUnknown ErrorKind = iota

	// ErrKindContextOverflow marks a request that exceeds the model input limit.
	ErrKindContextOverflow

	// ErrKindRetryable marks a transient provider error.
	ErrKindRetryable

	// ErrKindProviderExhausted marks an account limit that can recover later.
	ErrKindProviderExhausted
)

// Error is a classified provider error.
//
// Adapters classify their own wire errors. Callers must use its typed fields,
// not provider error text.
type Error struct {
	Kind ErrorKind

	// Raw is the provider error text.
	Raw string

	// PromptTokens and TokenLimit are parsed for a context overflow when known.
	PromptTokens int
	TokenLimit   int

	// RecoverHint states when exhausted access may return: the provider text, or the reset time when the provider gives no text.
	RecoverHint string

	// ResetsAt is the Unix second at which exhausted access returns, or 0 when unknown.
	ResetsAt int64
}

// Error returns a normalized context-overflow message when token counts exist.
// It returns Raw for all other errors.
func (e *Error) Error() string {
	if e.Kind == ErrKindContextOverflow && e.PromptTokens > 0 && e.TokenLimit > 0 {
		return fmt.Sprintf("context exhausted: prompt %d tokens > limit %d", e.PromptTokens, e.TokenLimit)
	}
	return e.Raw
}

// Unwrap returns nil because Error is a leaf error.
func (e *Error) Unwrap() error { return nil }

// NoKeyError reports a request with no API key. reason says why the key is empty.
func NoKeyError(name, reason string) *Error {
	return &Error{Raw: fmt.Sprintf("%s: no API key: %s", name, cmp.Or(reason, "APIKey is empty"))}
}

// IsContextOverflow reports whether err wraps an ErrKindContextOverflow.
func IsContextOverflow(err error) bool {
	var pe *Error
	return errors.As(err, &pe) && pe.Kind == ErrKindContextOverflow
}

// AsProviderExhausted returns the exhaustion error wrapped by err, if any.
func AsProviderExhausted(err error) (*Error, bool) {
	var pe *Error
	if errors.As(err, &pe) && pe.Kind == ErrKindProviderExhausted {
		return pe, true
	}
	return nil, false
}

// ResetHint states the Unix second unix as a RecoverHint, or returns "" when unix is not positive.
func ResetHint(unix int64) string {
	if unix <= 0 {
		return ""
	}
	return time.Unix(unix, 0).UTC().Format("2006-01-02 15:04 UTC")
}

// WireError carries the facts of a failed call that the provider sent besides
// its text: the type and code of its error, and the id that the upstream gave
// the request. Each is "" when the provider sent none.
type WireError struct {
	Err                   error
	Type, Code, RequestID string
}

func (e *WireError) Error() string { return e.Err.Error() }

// Unwrap exposes the original error to errors.Is/errors.As.
func (e *WireError) Unwrap() error { return e.Err }

// MarkWire wraps err with the wire facts of its call. A fact that is "" keeps
// the value that err already carries. It returns err when err is nil or every fact is "".
func MarkWire(err error, typ, code, requestID string) error {
	if err == nil || typ == "" && code == "" && requestID == "" {
		return err
	}
	t, c, r := WireOf(err)
	return &WireError{Err: err, Type: cmp.Or(typ, t), Code: cmp.Or(code, c), RequestID: cmp.Or(requestID, r)}
}

// WireOf returns the wire facts that err carries.
func WireOf(err error) (typ, code, requestID string) {
	var we *WireError
	if errors.As(err, &we) {
		return we.Type, we.Code, we.RequestID
	}
	return "", "", ""
}
