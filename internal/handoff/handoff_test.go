package handoff

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	gocmp "github.com/google/go-cmp/cmp"
)

// shortBase returns a directory under $TMPDIR whose path leaves room for the
// socket name; t.TempDir adds the test name and can be too long on macOS.
func shortBase(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "hoff")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// recorder records the payloads accept saw and the payloads whose action
// ran.
type recorder struct {
	mu   sync.Mutex
	seen []string
	used []string
}

func (r *recorder) seenList() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.seen)
}

func (r *recorder) usedList() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.used)
}

// serve starts a server under a short base. accept decides whether a payload
// is taken; the recorder notes what accept saw and which actions ran.
func serve(t *testing.T, accept func(string) bool) (*Server, *recorder) {
	t.Helper()
	s, err := Listen(shortBase(t))
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	rec := &recorder{}
	done := make(chan error, 1)
	go func() {
		done <- s.Serve(func(p string) func() {
			rec.mu.Lock()
			rec.seen = append(rec.seen, p)
			rec.mu.Unlock()
			if !accept(p) {
				return nil
			}
			return func() {
				rec.mu.Lock()
				rec.used = append(rec.used, p)
				rec.mu.Unlock()
			}
		})
	}()
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
		if err := <-done; err != nil {
			t.Errorf("Serve returned %v after Close, want nil", err)
		}
	})
	return s, rec
}

func TestRoundTrip(t *testing.T) {
	const payload = "https://accounts.google.com/o/oauth2/auth?state=x"
	tests := map[string]struct {
		accept   bool
		wantErr  error
		wantSeen []string
		wantUsed []string
	}{
		"success: accepted payload is acknowledged and used": {
			accept:   true,
			wantSeen: []string{payload},
			wantUsed: []string{payload},
		},
		"error: refused payload gets no acknowledgement and is not used": {
			accept:   false,
			wantErr:  ErrNoAck,
			wantSeen: []string{payload},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s, rec := serve(t, func(string) bool { return tt.accept })
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			err := Send(ctx, s.Path(), payload)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Send() error = %v, want %v", err, tt.wantErr)
			}
			if diff := gocmp.Diff(tt.wantSeen, rec.seenList()); diff != "" {
				t.Errorf("payloads seen by accept (-want +got):\n%s", diff)
			}
			if diff := gocmp.Diff(tt.wantUsed, rec.usedList()); diff != "" {
				t.Errorf("payloads used (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSecondSender(t *testing.T) {
	tests := map[string]struct {
		second  string
		wantErr error
	}{
		"success: the same payload again is acknowledged and ignored": {
			second: "first",
		},
		"error: another payload is refused": {
			second:  "second",
			wantErr: ErrNoAck,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s, rec := serve(t, func(string) bool { return true })
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := Send(ctx, s.Path(), "first"); err != nil {
				t.Fatalf("first Send() error = %v, want nil", err)
			}
			if err := Send(ctx, s.Path(), tt.second); !errors.Is(err, tt.wantErr) {
				t.Fatalf("second Send() error = %v, want %v", err, tt.wantErr)
			}
			if diff := gocmp.Diff([]string{"first"}, rec.seenList()); diff != "" {
				t.Errorf("accept must see only the first payload (-want +got):\n%s", diff)
			}
			if diff := gocmp.Diff([]string{"first"}, rec.usedList()); diff != "" {
				t.Errorf("the first payload must be used once and nothing else (-want +got):\n%s", diff)
			}
		})
	}
}

func TestRefusedThenAccepted(t *testing.T) {
	s, rec := serve(t, func(p string) bool { return p == "good" })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := Send(ctx, s.Path(), "bad"); !errors.Is(err, ErrNoAck) {
		t.Fatalf("Send(bad) error = %v, want ErrNoAck", err)
	}
	if err := Send(ctx, s.Path(), "good"); err != nil {
		t.Fatalf("Send(good) error = %v, want nil", err)
	}
	if diff := gocmp.Diff([]string{"bad", "good"}, rec.seenList()); diff != "" {
		t.Errorf("payloads seen by accept (-want +got):\n%s", diff)
	}
	if diff := gocmp.Diff([]string{"good"}, rec.usedList()); diff != "" {
		t.Errorf("payloads used (-want +got):\n%s", diff)
	}
}

// TestUnwrittenAckDropsThePayload covers a sender that gave up before the
// acknowledgement: gcloud then opens its own browser, so the payload must not
// be used here as well, and a later sender can still hand one over.
func TestUnwrittenAckDropsThePayload(t *testing.T) {
	senderGone := make(chan struct{})
	s, rec := serve(t, func(p string) bool {
		if p == "gave-up" {
			// The guard runs while the sender closes its end.
			<-senderGone
		}
		return true
	})
	c, err := net.Dial("unix", s.Path())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if _, err := c.Write([]byte("gave-up\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	close(senderGone)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := Send(ctx, s.Path(), "later"); err != nil {
		t.Fatalf("Send(later) error = %v, want nil: the dropped payload must not count as taken", err)
	}
	if diff := gocmp.Diff([]string{"gave-up", "later"}, rec.seenList()); diff != "" {
		t.Errorf("payloads seen by accept (-want +got):\n%s", diff)
	}
	if diff := gocmp.Diff([]string{"later"}, rec.usedList()); diff != "" {
		t.Errorf("payloads used (-want +got):\n%s", diff)
	}
}

func TestModes(t *testing.T) {
	s, _ := serve(t, func(string) bool { return true })
	tests := map[string]struct {
		path     string
		wantType os.FileMode
		wantPerm os.FileMode
	}{
		"success: the directory is a private directory": {
			path:     filepath.Dir(s.Path()),
			wantType: os.ModeDir,
			wantPerm: 0o700,
		},
		"success: the socket is a private socket": {
			path:     s.Path(),
			wantType: os.ModeSocket,
			wantPerm: 0o600,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			fi, err := os.Lstat(tt.path)
			if err != nil {
				t.Fatalf("Lstat: %v", err)
			}
			if got := fi.Mode().Type(); got != tt.wantType {
				t.Errorf("type = %v, want %v", got, tt.wantType)
			}
			if got := fi.Mode().Perm(); got != tt.wantPerm {
				t.Errorf("mode = %o, want %o", got, tt.wantPerm)
			}
		})
	}
}

func TestListenInRefusesUnsafeDirectory(t *testing.T) {
	tests := map[string]struct {
		prepare func(t *testing.T, dir string) string
		wantErr error
	}{
		"error: the directory is a symbolic link": {
			prepare: func(t *testing.T, dir string) string {
				link := filepath.Join(dir, "link")
				if err := os.Symlink(dir, link); err != nil {
					t.Fatalf("Symlink: %v", err)
				}
				return link
			},
			wantErr: ErrUnsafeDir,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			dir := tt.prepare(t, shortBase(t))
			_, err := listenIn(dir, filepath.Join(dir, socketName))
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("listenIn() error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestSendTimeout(t *testing.T) {
	// A listener that accepts and never answers, like a receiver that hangs.
	path := filepath.Join(shortBase(t), "s")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer func() { _ = ln.Close() }()
	held := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			held <- c
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = Send(ctx, path, "payload")
	elapsed := time.Since(start)
	if !errors.Is(err, ErrNoAck) {
		t.Fatalf("Send() error = %v, want ErrNoAck", err)
	}
	if elapsed > 2*time.Second {
		t.Errorf("Send() took %s, want it to end near the 300ms deadline", elapsed)
	}
	select {
	case c := <-held:
		_ = c.Close()
	default:
	}
}

func TestSendWithoutReceiver(t *testing.T) {
	path := filepath.Join(shortBase(t), "absent")
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	err := Send(ctx, path, "payload")
	if err == nil {
		t.Fatal("Send() to a missing socket returned nil")
	}
	if strings.Contains(err.Error(), "payload") || strings.Contains(err.Error(), path) {
		t.Errorf("Send() error %q quotes the payload or the path", err.Error())
	}
}

func TestPathLimits(t *testing.T) {
	fallback := shortBase(t)
	tests := map[string]struct {
		bases   []string
		wantErr error
	}{
		"success: falls back to the second base when the first is too long": {
			bases: []string{filepath.Join(fallback, strings.Repeat("x", 120)), fallback},
		},
		"error: every base is too long": {
			bases:   []string{filepath.Join(fallback, strings.Repeat("y", 120))},
			wantErr: ErrPathTooLong,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s, err := Listen(tt.bases...)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Listen() error = %v, want %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			dir := filepath.Dir(s.Path())
			defer func() {
				if err := s.Close(); err != nil {
					t.Errorf("Close: %v", err)
				}
				if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("Close left the directory behind: stat error %v", err)
				}
			}()
			if len(s.Path()) > MaxSocketPath {
				t.Errorf("socket path is %d bytes, over %d", len(s.Path()), MaxSocketPath)
			}
			if !strings.HasPrefix(s.Path(), filepath.Join(fallback, "gcloud-login-")) {
				t.Errorf("socket path %q is not under the fallback base", s.Path())
			}
			fi, err := os.Stat(dir)
			if err != nil {
				t.Fatalf("Stat(%q): %v", dir, err)
			}
			if got := fi.Mode().Perm(); got != 0o700 {
				t.Errorf("directory mode = %o, want 700", got)
			}
		})
	}
}

func TestSendRejectsBadInput(t *testing.T) {
	tests := map[string]struct {
		path    string
		payload string
		wantErr error
	}{
		"error: path longer than macOS allows": {
			path:    "/tmp/" + strings.Repeat("z", MaxSocketPath),
			payload: "p",
			wantErr: ErrPathTooLong,
		},
		"error: empty payload": {
			path:    "/tmp/s",
			payload: "",
			wantErr: ErrBadPayload,
		},
		"error: payload with a newline": {
			path:    "/tmp/s",
			payload: "a\nb",
			wantErr: ErrBadPayload,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if err := Send(t.Context(), tt.path, tt.payload); !errors.Is(err, tt.wantErr) {
				t.Errorf("Send() error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestOversizedPayloadIsRefused(t *testing.T) {
	s, rec := serve(t, func(string) bool { return true })
	c, err := net.Dial("unix", s.Path())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	big := strings.Repeat("a", maxPayload+10) + "\n"
	// The write can fail once the receiver gives up; that is fine.
	_, _ = c.Write([]byte(big))
	buf := make([]byte, 8)
	n, _ := c.Read(buf)
	if n != 0 {
		t.Errorf("receiver answered %q to an oversized payload, want no answer", buf[:n])
	}
	if got := rec.seenList(); len(got) != 0 {
		t.Errorf("accept saw %d payload(s), want none", len(got))
	}
}
