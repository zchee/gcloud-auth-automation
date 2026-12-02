package chrometest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	gocmp "github.com/google/go-cmp/cmp"
)

// recorder is a testing.TB that records the errors reported to it instead of
// failing the test, so that a test can check what a helper reports.
type recorder struct {
	testing.TB
	errs []string
}

func (r *recorder) Helper() {}

func (r *recorder) Errorf(format string, args ...any) {
	r.errs = append(r.errs, fmt.Sprintf(format, args...))
}

// TestRemoveSocketDir runs RemoveSocketDir on directories the test creates
// under a temporary directory that stands in for $TMPDIR.
func TestRemoveSocketDir(t *testing.T) {
	type outcome struct {
		// Reported is true when the helper reported an error.
		Reported bool
		// Left lists the entries left in the directory that holds Chrome's
		// two singleton names.
		Left []string
		// NameLeft is true when the path passed to the helper still exists.
		NameLeft bool
	}
	tests := map[string]struct {
		// link makes the path passed to the helper a symbolic link with a
		// socket directory's name that points at the directory with the
		// singleton entries.
		link bool
		want outcome
	}{
		"success: a socket directory with Chrome's two entries is removed": {
			want: outcome{Reported: false, Left: nil, NameLeft: false},
		},
		"error: a symbolic link named like a socket directory is not followed": {
			link: true,
			want: outcome{Reported: true, Left: []string{"SingletonCookie", "SingletonSocket"}, NameLeft: true},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			// Created before $TMPDIR is replaced, so that it lies under the
			// real one and is removed with the test.
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			socketName := filepath.Join(tmp, "com.google.Chrome.AbC123")
			holder := socketName
			if tt.link {
				holder = filepath.Join(tmp, "elsewhere")
			}
			if err := os.Mkdir(holder, 0o700); err != nil {
				t.Fatalf("Mkdir: %v", err)
			}
			for _, n := range []string{"SingletonSocket", "SingletonCookie"} {
				if err := os.WriteFile(filepath.Join(holder, n), nil, 0o600); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
			}
			if tt.link {
				if err := os.Symlink(holder, socketName); err != nil {
					t.Fatalf("Symlink: %v", err)
				}
			}

			rec := &recorder{TB: t}
			RemoveSocketDir(rec, socketName)
			t.Logf("reported: %q", rec.errs)

			// Only a missing path counts as removed; any other error leaves
			// the outcome unknown.
			got := outcome{Reported: len(rec.errs) > 0}
			entries, err := os.ReadDir(holder)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("reading %s: %v", holder, err)
			}
			for _, e := range entries {
				got.Left = append(got.Left, e.Name())
			}
			_, err = os.Lstat(socketName)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("checking %s: %v", socketName, err)
			}
			got.NameLeft = err == nil
			if diff := gocmp.Diff(tt.want, got); diff != "" {
				t.Errorf("after RemoveSocketDir (-want +got):\n%s", diff)
			}
		})
	}
}
