package diag

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/chromedp/cdproto"
	gocmp "github.com/google/go-cmp/cmp"
)

const canary = "CANARYd1a9"

func TestPrinterSay(t *testing.T) {
	tests := map[string]struct {
		format string
		args   []any
		want   string
	}{
		"success: one prefixed line": {
			format: "page: %s (%s)",
			args:   []any{"consent", "accounts.google.com/signin/oauth/v3/consent"},
			want:   Prefix + "page: consent (accounts.google.com/signin/oauth/v3/consent)\n",
		},
		"success: line breaks become spaces": {
			format: "a\nb\r\nc",
			want:   Prefix + "a b  c\n",
		},
		"success: a full URL that slipped through is masked": {
			format: "at %s",
			args:   []any{"http://localhost:8085/?code=" + canary},
			want:   Prefix + "at <url>\n",
		},
		"success: single-slash form is masked": {
			format: "at %s",
			args:   []any{"http:/localhost:8085/?code=" + canary},
			want:   Prefix + "at <url>\n",
		},
		"success: loopback host and path without a scheme is masked": {
			format: "at %s now",
			args:   []any{"localhost:8085/?state=" + canary + "&code=" + canary},
			want:   Prefix + "at <url> now\n",
		},
		"success: loopback IPv4 with a query and no path is masked": {
			format: "at %s",
			args:   []any{"127.0.0.1:8085?code=" + canary},
			want:   Prefix + "at <url>\n",
		},
		"success: loopback IPv6 with a path is masked": {
			format: "at %s",
			args:   []any{"[::1]:8085/cb/" + canary},
			want:   Prefix + "at <url>\n",
		},
		"success: code value anywhere is masked": {
			format: "got code=%s and more",
			args:   []any{canary},
			want:   Prefix + "got code=<redacted> and more\n",
		},
		"success: state value inside a query fragment is masked and the rest kept": {
			format: "x state=%s&authuser=0 y",
			args:   []any{canary},
			want:   Prefix + "x state=<redacted>&authuser=0 y\n",
		},
		"success: code_challenge value is masked": {
			format: "code_challenge=%s",
			args:   []any{canary},
			want:   Prefix + "code_challenge=<redacted>\n",
		},
		"success: bare loopback host and port stays": {
			format: "page: %s (%s)",
			args:   []any{"done", "localhost:8085"},
			want:   Prefix + "page: done (localhost:8085)\n",
		},
		"success: a file path in an error stays": {
			format: "Chrome not used: cannot start Chrome: fork/exec /nonexistent/chrome: no such file or directory; gcloud will use its configured browser",
			want:   Prefix + "Chrome not used: cannot start Chrome: fork/exec /nonexistent/chrome: no such file or directory; gcloud will use its configured browser\n",
		},
		"success: host and path of a Google page stays": {
			format: "page: %s (%s)",
			args:   []any{"consent", "accounts.google.com/signin/oauth/v3/consent"},
			want:   Prefix + "page: consent (accounts.google.com/signin/oauth/v3/consent)\n",
		},
		"success: percent verbs in an argument stay literal": {
			format: "chromedp: %s",
			args:   []any{"executor for %q already exists"},
			want:   Prefix + "chromedp: executor for %q already exists\n",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var b bytes.Buffer
			NewPrinter(&b).Say(tt.format, tt.args...)
			if diff := gocmp.Diff(tt.want, b.String()); diff != "" {
				t.Errorf("Say(%q) mismatch (-want +got):\n%s", tt.format, diff)
			}
			if strings.Contains(b.String(), canary) {
				t.Errorf("Say(%q) output %q leaks the canary", tt.format, b.String())
			}
		})
	}
}

func TestErrorHidesCauseText(t *testing.T) {
	// The shape net/url gives for an unparsable URL: the message quotes it.
	perr := &url.Error{Op: "parse", URL: "http://[::1" + canary, Err: errors.New("missing ']' in host")}
	cdpErr := &cdproto.Error{Code: -32000, Message: "No target with given id " + canary}
	tests := map[string]struct {
		err  error
		want string
	}{
		"success: URL parser error shows the type of its innermost cause only": {
			err:  Wrap("the tab URL does not parse", perr),
			want: "the tab URL does not parse (*errors.errorString)",
		},
		"success: protocol error shows its type and code": {
			err:  Wrap("cannot read the tab state", fmt.Errorf("call: %w", cdpErr)),
			want: "cannot read the tab state (*cdproto.Error, cdp code -32000)",
		},
		"success: no cause gives the text alone": {
			err:  Wrap("the tab is no longer the one this run created", nil),
			want: "the tab is no longer the one this run created",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got := tt.err.Error()
			if diff := gocmp.Diff(tt.want, got); diff != "" {
				t.Errorf("Error() mismatch (-want +got):\n%s", diff)
			}
			if strings.Contains(got, canary) {
				t.Errorf("Error() = %q quotes the cause's message", got)
			}
		})
	}
	if !errors.Is(Wrap("x", cdpErr), cdpErr) {
		t.Error("errors.Is does not reach the cause through Wrap")
	}
	if got := Describe(nil); got != "" {
		t.Errorf("Describe(nil) = %q, want empty", got)
	}
}
