// Package diag writes the program's own output lines and describes errors
// without their message text.
//
// Errors from net/url, net/http, the websocket and the DevTools protocol can
// quote the URL they were working on, and an OAuth authorization URL or the
// loopback redirect that carries the authorization code must never reach the
// terminal through the program. So such an error is reported as a fixed text
// chosen where it happened, plus the Go type of its innermost cause and, for a
// DevTools protocol error, the numeric code.
package diag

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"

	"github.com/chromedp/cdproto"
)

// Prefix starts every line the program prints.
const Prefix = "gcloud-login: "

// Printer writes the program's own lines, one line per call, each starting
// with Prefix. It is safe for concurrent use.
type Printer struct {
	mu sync.Mutex
	w  io.Writer
}

// NewPrinter returns a Printer that writes to w.
func NewPrinter(w io.Writer) *Printer {
	return &Printer{w: w}
}

// The patterns below are a safety net. Every URL the program prints has been
// reduced to host and path before, and to the host alone for a loopback
// address, so a match means a mistake; the line then carries a marker instead.
var (
	// absURL matches anything that starts like a URL with a scheme, with one
	// slash or more after the colon: "http:/x" reaches the same place as
	// "http://x" in a browser.
	absURL = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*:/\S*`)
	// loopbackURL matches a loopback host:port followed by a path or a query
	// without a scheme, the form of gcloud's redirect that carries the
	// authorization code. A bare loopback host:port, which is how the program
	// names gcloud's listener, does not match.
	loopbackURL = regexp.MustCompile(`(?i)(?:\blocalhost|\b127(?:\.[0-9]{1,3}){3}|\[::1\]):[0-9]+[/?]\S*`)
	// secretParam matches the value of a code, state or code_challenge
	// parameter wherever it appears.
	secretParam = regexp.MustCompile(`(?i)(code_challenge|code|state)=[^&\s]*`)
)

// Say formats one line and writes it. Line breaks become spaces, so that one
// call is one line; anything shaped like a URL with a scheme, or like a
// loopback address with a path or a query, is replaced by "<url>", and the
// value of a code, state or code_challenge parameter by "<redacted>".
func (p *Printer) Say(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	line = strings.NewReplacer("\r", " ", "\n", " ").Replace(line)
	line = absURL.ReplaceAllString(line, "<url>")
	line = loopbackURL.ReplaceAllString(line, "<url>")
	line = secretParam.ReplaceAllString(line, "$1=<redacted>")
	p.mu.Lock()
	defer p.mu.Unlock()
	_, _ = io.WriteString(p.w, Prefix+line+"\n")
}

// Error is an error whose text is fixed by the code that creates it. The
// message of the cause never becomes part of the text; only its Go type and,
// for a DevTools protocol error, its numeric code do.
type Error struct {
	// Text says what failed, in words chosen at the call site.
	Text string
	// Err is the cause. It is kept for errors.Is and errors.As.
	Err error
}

// Error returns Text followed by Describe of the cause.
func (e *Error) Error() string {
	return e.Text + Describe(e.Err)
}

// Unwrap returns the cause.
func (e *Error) Unwrap() error {
	return e.Err
}

// Wrap returns an *Error with text and the cause err. A nil err still gives
// an error, so that a failure without a Go error can use the same type.
func Wrap(text string, err error) error {
	return &Error{Text: text, Err: err}
}

// Describe returns " (T)" where T is the Go type of the innermost error in the
// chain of err, or " (T, cdp code N)" when the chain holds a DevTools protocol
// error. It returns "" for a nil err. It never includes a message text.
func Describe(err error) string {
	if err == nil {
		return ""
	}
	inner := err
	for next := errors.Unwrap(inner); next != nil; next = errors.Unwrap(inner) {
		inner = next
	}
	if pe, ok := errors.AsType[*cdproto.Error](err); ok {
		return fmt.Sprintf(" (%T, cdp code %d)", inner, pe.Code)
	}
	return fmt.Sprintf(" (%T)", inner)
}
