// SPDX-License-Identifier: AGPL-3.0-or-later

package client

import (
	"errors"
	"regexp"
	"strings"

	"connectrpc.com/connect/v2"
)

// redirected matches the message Connect gives to a 3xx answer.
var redirected = regexp.MustCompile(`\b30[1-8]\b`)

// maxMessage caps a server message echoed to the terminal.
const maxMessage = 300

// Error is a failed call described for a person: one line, with a hint when
// the code points to a likely cause. It wraps the original error.
type Error struct {
	msg string
	err error
}

// Error implements error.
func (e *Error) Error() string { return e.msg }

// Unwrap returns the original error, a *connect.Error for server answers.
func (e *Error) Unwrap() error { return e.err }

// Describe turns an error of a call into a friendly one-line *Error. Errors
// that are not Connect errors are returned unchanged, nil stays nil.
func (c *Client) Describe(err error) error {
	var ce *connect.Error
	if err == nil || !errors.As(err, &ce) {
		return err
	}
	msg := oneLine(ce.Message())
	// with prefixes the message with what the code means, once: the server
	// sends the text of its error, which often starts with it already
	// ("not found: repository …"), sometimes in other words (alias, "failed
	// precondition: …" for "precondition failed").
	with := func(prefix string, aliases ...string) string {
		rest := msg
		for _, p := range append([]string{prefix}, aliases...) {
			if rest == p {
				return prefix
			}
			if r, ok := strings.CutPrefix(rest, p+": "); ok {
				rest = r
				break
			}
		}
		if rest == "" {
			return prefix
		}
		return prefix + ": " + rest
	}
	var text string
	switch ce.Code() {
	case connect.CodeUnauthenticated:
		if c.cfg.Token == "" {
			text = "authentication required: set " + EnvToken + " to a valid token (create one with `ermite token create`)"
		} else {
			text = "not authenticated: " + EnvToken + " is invalid, expired or revoked (create a new one with `ermite token create`)"
		}
	case connect.CodePermissionDenied:
		text = with("permission denied", "forbidden") + " (the token lacks a required scope, see `ermite token list`)"
	case connect.CodeNotFound:
		text = with("not found")
	case connect.CodeAlreadyExists:
		text = with("already exists")
	case connect.CodeInvalidArgument:
		if !ce.IsRemote() {
			// Raised by the client library: the answer was cut or garbled.
			text = "the connection to " + c.cfg.URL + " broke or the answer was malformed"
			if msg != "" {
				text += ": " + msg
			}
			break
		}
		text = with("invalid request", "invalid argument")
	case connect.CodeFailedPrecondition:
		text = with("precondition failed", "failed precondition")
	case connect.CodeAborted:
		text = with("conflict with a concurrent change; try again", "conflict")
	case connect.CodeUnavailable:
		text = "cannot reach the server at " + c.cfg.URL
		if msg != "" {
			text += ": " + msg
		}
	case connect.CodeDeadlineExceeded:
		text = "the request to " + c.cfg.URL + " timed out"
	case connect.CodeCanceled:
		text = "canceled"
	case connect.CodeUnimplemented:
		text = "the server does not implement this call: check that " + EnvURL + " points to an ermite server, and its version with `ermite version`"
	case connect.CodeResourceExhausted:
		text = with("too many requests", "resource exhausted")
	case connect.CodeInternal:
		text = with("server error")
	default:
		text = with("unexpected server response")
		if redirected.MatchString(msg) {
			text += " (the server redirected the request: set " + EnvURL + " to the final address, probably https://)"
		}
	}
	return &Error{msg: text, err: err}
}

// Clean makes a server-provided string safe for a terminal: line breaks and
// tabs become spaces; other control characters (escape sequences) and bidi
// override or isolate characters are replaced by "?".
func Clean(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\t' || r == '\n' || r == '\r':
			return ' '
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0),
			r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
			return '?'
		}
		return r
	}, s)
}

// oneLine collapses whitespace and bounds the length of a server message.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(Clean(s)), " ")
	if len(s) > maxMessage {
		s = strings.ToValidUTF8(s[:maxMessage], "") + "…"
	}
	return s
}
