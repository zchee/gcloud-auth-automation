package chrome

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	gocmp "github.com/google/go-cmp/cmp"
)

// With helperStandInEnv set, the test binary stands in for lsof or ps: in
// "sigint" mode it ends itself with SIGINT, sent to its own process id only,
// as a Ctrl-C that reached it before it left the terminal's group does; in
// "fail" mode it exits with status 1, as lsof does when nothing listens on the
// port; in "ok" mode it prints helperStandInOut. Its arguments are ignored.
const (
	helperStandInEnv = "GCLOUD_LOGIN_TEST_HELPER"
	helperStandInOut = "4242"
)

func helperStandIn(mode string) int {
	switch mode {
	case "sigint":
		if signal.Ignored(syscall.SIGINT) {
			fmt.Fprintln(os.Stderr, "SIGINT is ignored in this process, so it cannot end itself with it")
			return 4
		}
		_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
		// SIGINT's default action ends the process before this returns.
		time.Sleep(5 * time.Second)
		return 5
	case "fail":
		return 1
	case "ok":
		fmt.Println(helperStandInOut)
		return 0
	}
	return 2
}

// TestHelperOutputRunsAgainAfterSIGINT runs the lsof and ps checks through the
// production helper constructor with the test binary in place of the tool.
// A run that SIGINT ended must be repeated, up to helperAttempts runs, and the
// result of the last run counts; a run that failed any other way, or one that
// SIGINT ended after the context ended, must not be repeated.
func TestHelperOutputRunsAgainAfterSIGINT(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	lsof := func(ctx context.Context) (string, error) {
		pid, err := listenerPID(ctx, 1)
		return strconv.Itoa(pid), err
	}
	ps := func(ctx context.Context) (string, error) {
		return commandLine(ctx, 1)
	}
	type outcome struct {
		// Out is the check's result when it succeeded.
		Out string
		Err bool
		// End is how the last run ended, as its exit error says, when it
		// failed after it started.
		End string
		// Runs names the tool of every run, in order.
		Runs []string
	}
	tests := map[string]struct {
		check func(context.Context) (string, error)
		// modes are the stand-in's modes for the first runs; the last one
		// repeats. "missing" is a stand-in that cannot be started.
		modes []string
		// cancel ends the context while the first run is built. That run is
		// not tied to the context, so that it ends by its own SIGINT and not
		// by the kill that an ended context sends.
		cancel bool
		want   outcome
	}{
		"success: an lsof run that SIGINT ended is run again and the second result counts": {
			check: lsof,
			modes: []string{"sigint", "ok"},
			want:  outcome{Out: helperStandInOut, Runs: []string{lsofPath, lsofPath}},
		},
		"success: a ps run that SIGINT ended is run again and the second result counts": {
			check: ps,
			modes: []string{"sigint", "ok"},
			want:  outcome{Out: helperStandInOut, Runs: []string{psPath, psPath}},
		},
		"error: a check that SIGINT ends every time fails after helperAttempts runs": {
			check: lsof,
			modes: []string{"sigint"},
			want:  outcome{Err: true, End: "signal: interrupt", Runs: slices.Repeat([]string{lsofPath}, helperAttempts)},
		},
		"error: an ended context stops the runs after a SIGINT": {
			check:  lsof,
			modes:  []string{"sigint", "ok"},
			cancel: true,
			want:   outcome{Err: true, End: "signal: interrupt", Runs: []string{lsofPath}},
		},
		"error: exit status 1 is not run again": {
			check: lsof,
			modes: []string{"fail", "ok"},
			want:  outcome{Err: true, End: "exit status 1", Runs: []string{lsofPath}},
		},
		"error: a check that cannot start is not run again": {
			check: ps,
			modes: []string{"missing", "ok"},
			want:  outcome{Err: true, Runs: []string{psPath}},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			saved := helper
			t.Cleanup(func() { helper = saved })
			var runs []string
			helper = func(ctx context.Context, name string, _ ...string) *exec.Cmd {
				runs = append(runs, name)
				mode := tt.modes[min(len(runs), len(tt.modes))-1]
				if tt.cancel && len(runs) == 1 {
					cancel()
					ctx = context.WithoutCancel(ctx)
				}
				path := self
				if mode == "missing" {
					path = "/nonexistent/helper"
				}
				// The production constructor, so that the stand-in runs in a
				// process group of its own, as lsof and ps do.
				cmd := saved(ctx, path)
				cmd.Env = append(os.Environ(), helperStandInEnv+"="+mode)
				return cmd
			}
			out, err := tt.check(ctx)
			t.Logf("check error: %v", err)
			got := outcome{Err: err != nil, Runs: runs}
			if err == nil {
				got.Out = out
			}
			if ee, ok := errors.AsType[*exec.ExitError](err); ok {
				got.End = ee.String()
			}
			if diff := gocmp.Diff(tt.want, got); diff != "" {
				t.Errorf("check through the stand-in (-want +got):\n%s", diff)
			}
		})
	}
}
