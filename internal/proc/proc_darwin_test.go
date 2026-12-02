package proc

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	gocmp "github.com/google/go-cmp/cmp"
	"golang.org/x/sys/unix"
)

// joinGroupEnv makes the test binary a stand-in that moves itself into the
// process group the variable names, prints "moved" and waits up to a minute.
const joinGroupEnv = "GCLOUD_LOGIN_TEST_JOIN_GROUP"

func TestMain(m *testing.M) {
	if v := os.Getenv(joinGroupEnv); v != "" {
		os.Exit(joinGroup(v))
	}
	os.Exit(m.Run())
}

// joinGroup moves this process into the process group v.
func joinGroup(v string) int {
	pgid, err := strconv.Atoi(v)
	if err != nil || pgid <= 1 {
		return 2
	}
	if err := unix.Setpgid(0, pgid); err != nil {
		return 3
	}
	fmt.Println("moved")
	time.Sleep(time.Minute)
	return 0
}

// state returns how the kernel lists pid: "running", "zombie", "exiting" or
// "gone".
func state(t *testing.T, pid int) string {
	t.Helper()
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	switch {
	case err != nil || kp.Proc.P_pid == 0:
		return "gone"
	case kp.Proc.P_stat == sZomb:
		return "zombie"
	case kp.Proc.P_flag&pWExit != 0:
		return "exiting"
	}
	return "running"
}

// waitFor polls cond every millisecond for up to 5s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !cond(); {
		if time.Now().After(end) {
			t.Fatalf("%s did not happen within 5s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// awaitZombie waits up to 5s until pid is no longer in exit. The kernel posts
// the exit event before it marks the process a zombie, so a process whose
// exit was just observed can still be listed as in exit for a moment.
func awaitZombie(t *testing.T, pid int) {
	t.Helper()
	waitFor(t, "the child finishing its exit", func() bool {
		s := state(t, pid)
		return s != "running" && s != "exiting"
	})
}

// member is /bin/sleep 30 in another process's group, a child of the test.
// Its exit is watched without reaping it; it is reaped only by end or by the
// cleanup, in the goroutine that may also kill it, so that it is never
// signalled after the reap.
type member struct {
	cmd    *exec.Cmd
	exited <-chan struct{}
	reaped bool
}

// startMember starts a member in the process group pgid.
func startMember(t *testing.T, pgid int) *member {
	t.Helper()
	cmd := exec.Command("/bin/sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pgid}
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting a member of group %d: %v", pgid, err)
	}
	// A failed wait ends the member, a child of the test that is not reaped
	// yet, so its id is still its own.
	exited, err := watchExit(cmd.Process.Pid, waitKevent, func(error) { _ = cmd.Process.Kill() })
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("watching the member: %v", err)
	}
	m := &member{cmd: cmd, exited: exited}
	t.Cleanup(func() {
		if m.reaped {
			return
		}
		select {
		case <-m.exited:
		default:
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	})
	return m
}

// end waits up to d for the member to exit and returns how it ended, or
// "running".
func (m *member) end(d time.Duration) string {
	select {
	case <-m.exited:
		_ = m.cmd.Wait()
		m.reaped = true
		return m.cmd.ProcessState.String()
	case <-time.After(d):
		return "running"
	}
}

// startLeader starts /bin/cat with Start; it exits when its input closes.
func startLeader(t *testing.T) (*Leader, io.WriteCloser) {
	t.Helper()
	cmd := exec.Command("/bin/cat")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	l, err := Start(cmd)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	// Only a leader the test has not reaped is stopped: after the reap its id
	// may name another process, and the cleanup must not depend on the
	// refusal that the tests check.
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			l.Stop(time.Second)
		}
	})
	return l, in
}

func TestWatchExit(t *testing.T) {
	tests := map[string]struct {
		// exitBeforeWatch lets the child exit before the watch is set up, so
		// that the registration meets a zombie.
		exitBeforeWatch bool
	}{
		"success: a child that exits after the watch is set up": {},
		"success: a child that is already a zombie when the watch is set up": {
			exitBeforeWatch: true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cmd := exec.Command("/bin/cat")
			in, err := cmd.StdinPipe()
			if err != nil {
				t.Fatalf("StdinPipe: %v", err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatalf("Start: %v", err)
			}
			pid := cmd.Process.Pid
			t.Cleanup(func() {
				_ = in.Close()
				_ = cmd.Wait()
			})
			if tt.exitBeforeWatch {
				_ = in.Close()
				waitFor(t, "the child becoming a zombie", func() bool { return state(t, pid) == "zombie" })
			}
			exited, err := watchExit(pid, waitKevent, func(error) { _ = cmd.Process.Kill() })
			if err != nil {
				t.Fatalf("watchExit(%d): %v", pid, err)
			}
			if !tt.exitBeforeWatch {
				select {
				case <-exited:
					t.Fatalf("exited closed while the child %d still runs (%s)", pid, state(t, pid))
				case <-time.After(50 * time.Millisecond):
				}
				_ = in.Close()
			}
			select {
			case <-exited:
			case <-time.After(5 * time.Second):
				t.Fatalf("exited did not close within 5s after the child %d ended", pid)
			}
			// Watching must not reap: the child is still the zombie only its
			// parent can reap, and the parent then gets its status.
			awaitZombie(t, pid)
			if got := state(t, pid); got != "zombie" {
				t.Errorf("after exited closed the child is %q, want %q", got, "zombie")
			}
			if err := cmd.Wait(); err != nil || !cmd.ProcessState.Success() {
				t.Errorf("Wait() = %v, %v; want the child's own exit status 0", err, cmd.ProcessState)
			}
		})
	}
}

// TestSignalsBeforeAndAfterReap checks that the leader is signalled while it is
// unreaped, alive or a zombie, and that no signal is sent after Reap.
func TestSignalsBeforeAndAfterReap(t *testing.T) {
	l, in := startLeader(t)
	if !l.Signal(0) {
		t.Errorf("Signal(0) to the running leader was not sent")
	}
	_ = in.Close()
	<-l.Exited()
	awaitZombie(t, l.Pid())
	if got := state(t, l.Pid()); got != "zombie" {
		t.Fatalf("after Exited the leader is %q, want %q: Exited must not reap", got, "zombie")
	}
	if !l.Signal(unix.SIGTERM) {
		t.Errorf("SIGTERM to the zombie leader was not sent")
	}
	if !l.KillGroup() {
		t.Errorf("the group kill with a zombie leader was not sent")
	}
	ps := l.Reap()
	if ps == nil || !ps.Success() {
		t.Errorf("Reap() = %v; want the leader's own exit status 0, unchanged by the signals sent to the zombie", ps)
	}
	// Signal 0 does nothing to a process that has the id by now, should the
	// refusal fail; send(0, true) takes the path of KillGroup with it.
	if l.Signal(0) || l.send(0, true) {
		t.Errorf("a signal was sent after Reap")
	}
	if again := l.Reap(); again != ps {
		t.Errorf("a second Reap() = %v, want the first state %v", again, ps)
	}
	type signals struct{ Sent, Refused int }
	sent, refused := l.Signals()
	if diff := gocmp.Diff(signals{Sent: 3, Refused: 2}, signals{sent, refused}); diff != "" {
		t.Errorf("Signals() (-want +got):\n%s", diff)
	}
}

// TestSignalRacingReap sends signal 0 from several goroutines while the
// leader exits and is reaped. Every request is either sent before the reap or
// refused after it; none is sent once Reap has returned.
func TestSignalRacingReap(t *testing.T) {
	for range 200 {
		l, in := startLeader(t)
		var (
			reapDone atomic.Bool
			late     atomic.Int32
			wg       sync.WaitGroup
		)
		for range 4 {
			wg.Go(func() {
				for !reapDone.Load() {
					after := reapDone.Load()
					if l.Signal(0) && after {
						late.Add(1)
					}
				}
				// Requests after the reap are refused.
				if l.Signal(0) {
					late.Add(1)
				}
			})
		}
		_ = in.Close()
		l.Reap()
		reapDone.Store(true)
		wg.Wait()
		if n := late.Load(); n != 0 {
			t.Fatalf("%d signals were sent after Reap returned", n)
		}
		if _, refused := l.Signals(); refused < 4 {
			t.Fatalf("Signals() refused %d requests after Reap, want at least 4", refused)
		}
	}
}

func TestGroup(t *testing.T) {
	type got struct {
		Running     int
		Settled     bool
		MemberState string
	}
	tests := map[string]struct {
		member    bool
		kill      bool
		awaitFor  time.Duration
		want      got
		wantAwait bool
	}{
		"success: a leader alone has no running member": {
			awaitFor:  time.Second,
			want:      got{Running: 0, Settled: true, MemberState: "none"},
			wantAwait: true,
		},
		"error: a running member keeps the group unsettled": {
			member:   true,
			awaitFor: 100 * time.Millisecond,
			want:     got{Running: 1, Settled: false, MemberState: "running"},
		},
		"success: the group kill with a zombie leader ends the member": {
			member:    true,
			kill:      true,
			awaitFor:  5 * time.Second,
			want:      got{Running: 0, Settled: true, MemberState: "signal: killed"},
			wantAwait: true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			l, in := startLeader(t)
			var m *member
			if tt.member {
				m = startMember(t, l.Pid())
			}
			// The leader exits first, so that the group outlives it, as a
			// browser's helpers outlive its main process.
			_ = in.Close()
			<-l.Exited()
			if tt.kill {
				l.KillGroup()
			}
			ctx, cancel := context.WithTimeout(t.Context(), tt.awaitFor)
			defer cancel()
			if got := l.AwaitGroup(ctx); got != tt.wantAwait {
				t.Errorf("AwaitGroup() = %t, want %t", got, tt.wantAwait)
			}
			n, err := l.running()
			if err != nil {
				t.Fatalf("running(): %v", err)
			}
			g := got{Running: n, Settled: l.Settled(), MemberState: "none"}
			if m != nil {
				g.MemberState = m.end(time.Second)
			}
			if diff := gocmp.Diff(tt.want, g); diff != "" {
				t.Errorf("group state (-want +got):\n%s", diff)
			}
		})
	}
}

// TestStop checks that Stop ends a running leader and its group and reaps the
// leader, and that it is safe to call again.
func TestStop(t *testing.T) {
	l, _ := startLeader(t)
	m := startMember(t, l.Pid())
	if !l.Stop(5 * time.Second) {
		t.Errorf("Stop() reported a running member after the group kill")
	}
	if ps := l.Reap(); ps == nil {
		t.Fatalf("the leader was not reaped by Stop")
	}
	// The second Stop runs while the killed member is not reaped yet. The
	// member keeps the group, whose id is the leader's id, in existence, and
	// the kernel hands out no process id that names an existing group; so
	// should the refusal fail, the kill reaches only the test's own member.
	sentBefore, _ := l.Signals()
	l.Stop(time.Second)
	sent, refused := l.Signals()
	if sent != sentBefore || refused != 1 {
		t.Errorf("a second Stop() sent %d and refused %d signals, want 0 sent and 1 refused", sent-sentBefore, refused)
	}
	if got := m.end(5 * time.Second); got != "signal: killed" {
		t.Errorf("the member ended as %q after Stop, want %q", got, "signal: killed")
	}
}

// TestStopReachesALeaderThatLeftItsGroup starts a leader that moves itself
// into another process group of the same session and keeps running, where
// the kill of its original group does not reach it. Stop must still kill it,
// return within a bound and reap it.
func TestStopReachesALeaderThatLeftItsGroup(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	// The group the leader joins is one the test creates for it: a child of
	// the test that leads its own group, never the test's own group.
	host := exec.Command("/bin/sleep", "30")
	host.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := host.Start(); err != nil {
		t.Fatalf("starting the group host: %v", err)
	}
	t.Cleanup(func() {
		// The host is an unreaped child of the test, so its id is its own.
		_ = host.Process.Kill()
		_ = host.Wait()
	})
	hostGroup := host.Process.Pid
	ownGroup := unix.Getpgrp()
	if pg, err := unix.Getpgid(hostGroup); hostGroup <= 1 || hostGroup == ownGroup || err != nil || pg != hostGroup {
		t.Fatalf("the host %d does not lead a group of its own (group %d, %v; the test's group is %d)", hostGroup, pg, err, ownGroup)
	}

	cmd := exec.Command(self)
	cmd.Env = append(os.Environ(), joinGroupEnv+"="+strconv.Itoa(hostGroup))
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	l, err := Start(cmd)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	// Both cleanups act only on a leader the test has not reaped, whose id is
	// still its own.
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			l.Stop(time.Second)
		}
	})
	// Runs before the Stop above: a kill by the leader's own id, so that a
	// Stop that cannot reach the leader does not hang the cleanup.
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			l.Signal(unix.SIGKILL)
		}
	})
	if pid := l.Pid(); pid <= 1 || pid == ownGroup || pid != cmd.Process.Pid {
		t.Fatalf("the leader's group %d is not the group of the child the test started (pid %d, test group %d)", pid, cmd.Process.Pid, ownGroup)
	}

	moved := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(out).ReadString('\n')
		moved <- line
	}()
	select {
	case line := <-moved:
		if line != "moved\n" {
			t.Fatalf("the leader reported %q, want %q", line, "moved\n")
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the leader did not move to the group %d within 10s", hostGroup)
	}
	if pg, err := unix.Getpgid(l.Pid()); err != nil || pg != hostGroup {
		t.Fatalf("the leader is in group %d (%v), want the host's group %d", pg, err, hostGroup)
	}

	done := make(chan struct{})
	go func() {
		l.Stop(time.Second)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		// The leader is ended by its own id so that the Stop in flight
		// returns before the test does.
		l.Signal(unix.SIGKILL)
		<-done
		t.Fatalf("Stop did not return within 10s for a leader that left its group")
	}
	type outcome struct {
		LeaderEnd string
		State     string
	}
	got := outcome{State: state(t, l.Pid())}
	if ps := l.Reap(); ps != nil {
		got.LeaderEnd = ps.String()
	}
	if diff := gocmp.Diff(outcome{LeaderEnd: "signal: killed", State: "gone"}, got); diff != "" {
		t.Errorf("after Stop (-want +got):\n%s", diff)
	}
}

func TestMembers(t *testing.T) {
	l, _ := startLeader(t)
	tests := map[string]struct {
		pgid       int
		wantErr    bool
		wantLeader bool
	}{
		"success: the group of a started leader lists the leader": {
			pgid:       l.Pid(),
			wantLeader: true,
		},
		"error: group 1 is refused": {
			pgid:    1,
			wantErr: true,
		},
		"error: group 0 is refused": {
			pgid:    0,
			wantErr: true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			members, err := Members(tt.pgid)
			if gotErr := err != nil; gotErr != tt.wantErr {
				t.Fatalf("Members(%d) error = %v, want an error: %t", tt.pgid, err, tt.wantErr)
			}
			leader := false
			for _, m := range members {
				leader = leader || m.PID == l.Pid()
			}
			if leader != tt.wantLeader {
				t.Errorf("Members(%d) = %+v; lists the leader %d: %t, want %t", tt.pgid, members, l.Pid(), leader, tt.wantLeader)
			}
		})
	}
}

// TestGroupReadFailure makes every read of the leader's group fail. The group
// must count as not settled, Stop must still kill the leader, wait no longer
// than its grace and reap the leader, and GroupErr must keep the error of the
// latest read until a read succeeds.
func TestGroupReadFailure(t *testing.T) {
	const grace = 200 * time.Millisecond
	l, _ := startLeader(t)
	readErr := fmt.Errorf("reading process group %d: %w", l.Pid(), unix.EIO)
	saved := readGroup
	// Registered after startLeader, so the real read is back before its
	// cleanup's Stop runs.
	t.Cleanup(func() { readGroup = saved })
	readGroup = func(int) ([]Member, error) { return nil, readErr }

	type outcome struct {
		ErrBeforeRead bool
		Settled       bool
		ReadErr       bool
		LeaderEnd     string
		InGrace       bool
		SettledAfter  bool
		ErrAfter      bool
	}
	got := outcome{ErrBeforeRead: l.GroupErr() != nil}
	start := time.Now()
	got.Settled = l.Stop(grace)
	took := time.Since(start)
	t.Logf("Stop() took %s with a failing group read", took)
	got.InGrace = took >= grace && took < grace+time.Second
	got.ReadErr = errors.Is(l.GroupErr(), unix.EIO)
	if ps := l.Reap(); ps != nil {
		got.LeaderEnd = ps.String()
	}
	readGroup = saved
	got.SettledAfter = l.Settled()
	got.ErrAfter = l.GroupErr() != nil
	want := outcome{Settled: false, ReadErr: true, LeaderEnd: "signal: killed", InGrace: true, SettledAfter: true}
	if diff := gocmp.Diff(want, got); diff != "" {
		t.Errorf("Stop with a failing group read (-want +got):\n%s", diff)
	}
}

// TestStartFailure starts processes that Start cannot hand back: a missing
// executable, which never runs, and a process whose exit cannot be watched,
// which Start must kill and reap before it reports ErrWatch.
func TestStartFailure(t *testing.T) {
	type outcome struct {
		Leader   bool
		Err      bool
		ErrWatch bool
		// End is how the process ended, "not started" when none was started
		// and "not reaped" when Start left it unreaped.
		End string
	}
	tests := map[string]struct {
		path string
		// setup prepares the case before Start runs.
		setup func(t *testing.T)
		want  outcome
	}{
		"error: a missing executable is not started": {
			path: "/nonexistent/binary",
			want: outcome{Err: true, End: "not started"},
		},
		"error: a failed exit watch kills and reaps the started process": {
			path: "/bin/sleep",
			setup: func(t *testing.T) {
				saved := newKqueue
				t.Cleanup(func() { newKqueue = saved })
				newKqueue = func() (int, error) { return -1, unix.EMFILE }
			},
			want: outcome{Err: true, ErrWatch: true, End: "signal: killed"},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if tt.setup != nil {
				tt.setup(t)
			}
			cmd := exec.Command(tt.path, "30")
			l, err := Start(cmd)
			if l != nil {
				// Only a leader nobody has reaped yet is stopped.
				t.Cleanup(func() {
					if cmd.ProcessState == nil {
						l.Stop(time.Second)
					}
				})
			}
			t.Logf("Start() error: %v", err)
			got := outcome{Leader: l != nil, Err: err != nil, ErrWatch: errors.Is(err, ErrWatch), End: "not started"}
			switch {
			case cmd.ProcessState != nil:
				got.End = cmd.ProcessState.String()
			case cmd.Process != nil && l == nil:
				got.End = "not reaped"
				// An unreaped child of the test, so its id is still its own.
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
			if diff := gocmp.Diff(tt.want, got); diff != "" {
				t.Errorf("Start(%q) (-want +got):\n%s", tt.path, diff)
			}
		})
	}
}

// TestWaitFailure makes the wait for the leader's exit fail after the watch
// was set up. The leader's group must be killed while the leader is unreaped,
// Exited must close, Err must report the failure, Reap must return the killed
// leader's state, and nothing may be signalled after the reap.
func TestWaitFailure(t *testing.T) {
	saved := waitKevent
	failNow := make(chan struct{})
	fail := sync.OnceFunc(func() { close(failNow) })
	waitKevent = func(int, []unix.Kevent_t) (int, error) {
		<-failNow
		return 0, unix.EBADF
	}
	cmd := exec.Command("/bin/sleep", "30")
	l, err := Start(cmd)
	// Start passes the wait to its watcher, so the real one is back in place
	// for the member's watch.
	waitKevent = saved
	if err != nil {
		fail()
		t.Fatalf("Start: %v", err)
	}
	// Only a leader the test has not reaped is stopped: after the reap its id
	// may name another process.
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			l.Stop(time.Second)
		}
	})
	// Runs before the Stop above, which waits for the exit that only the
	// failed wait reports.
	t.Cleanup(fail)
	m := startMember(t, l.Pid())
	// The member is in the leader's group once startMember returned, so the
	// wait fails now.
	fail()
	select {
	case <-l.Exited():
	case <-time.After(5 * time.Second):
		t.Fatalf("Exited did not close within 5s after the wait failed")
	}
	type outcome struct {
		WatchErr   bool
		MemberEnd  string
		LeaderEnd  string
		LateSignal bool
		Sent       int
		Refused    int
	}
	got := outcome{WatchErr: errors.Is(l.Err(), unix.EBADF), MemberEnd: m.end(5 * time.Second)}
	if ps := l.Reap(); ps != nil {
		got.LeaderEnd = ps.String()
	}
	got.LateSignal = l.Signal(0)
	got.Sent, got.Refused = l.Signals()
	want := outcome{WatchErr: true, MemberEnd: "signal: killed", LeaderEnd: "signal: killed", LateSignal: false, Sent: 1, Refused: 1}
	if diff := gocmp.Diff(want, got); diff != "" {
		t.Errorf("after a failed wait (-want +got):\n%s", diff)
	}
}

// startChild starts /bin/cat with StartChild; it exits when its input closes.
func startChild(t *testing.T) (*Child, io.WriteCloser) {
	t.Helper()
	cmd := exec.Command("/bin/cat")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	c, err := StartChild(cmd)
	if err != nil {
		t.Fatalf("StartChild: %v", err)
	}
	// Only a child the test has not reaped is killed: after the reap its id
	// may name another process, and the cleanup must not depend on the
	// refusal that the tests check.
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			c.Signal(unix.SIGKILL)
			c.Reap()
		}
	})
	return c, in
}

// TestStartChild checks that a child started with StartChild stays in the
// test's process group, as gcloud must stay in the terminal's foreground
// group, and that it is signalled while it is unreaped, alive or a zombie,
// and never after Reap.
func TestStartChild(t *testing.T) {
	type outcome struct {
		SysProcAttr bool
		SameGroup   bool
		Alive       bool
		Zombie      string
		ToZombie    bool
		Exit        string
		AfterReap   bool
		Sent        int
		Refused     int
	}
	tests := map[string]struct {
		want outcome
	}{
		"success: the child stays in this program's group and gets no signal after the reap": {
			want: outcome{SameGroup: true, Alive: true, Zombie: "zombie", ToZombie: true, Exit: "exit status 0", Sent: 2, Refused: 1},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			c, in := startChild(t)
			pgid, err := unix.Getpgid(c.Pid())
			if err != nil {
				t.Fatalf("Getpgid(%d): %v", c.Pid(), err)
			}
			got := outcome{SysProcAttr: c.cmd.SysProcAttr != nil, SameGroup: pgid == unix.Getpgrp(), Alive: c.Signal(0)}
			_ = in.Close()
			<-c.Exited()
			awaitZombie(t, c.Pid())
			got.Zombie = state(t, c.Pid())
			got.ToZombie = c.Signal(unix.SIGTERM)
			if ps := c.Reap(); ps != nil {
				got.Exit = ps.String()
			}
			// Signal 0, so that a refusal that failed would do nothing to a
			// process that has the id by now.
			got.AfterReap = c.Signal(0)
			got.Sent, got.Refused = c.Signals()
			if diff := gocmp.Diff(tt.want, got); diff != "" {
				t.Errorf("a child started with StartChild (-want +got):\n%s", diff)
			}
		})
	}
}

// TestChildSignalRacingReap sends signal 0 from several goroutines while a
// child started with StartChild exits and is reaped. Every request is either
// sent before the reap or refused after it; none is sent once Reap has
// returned.
func TestChildSignalRacingReap(t *testing.T) {
	for range 200 {
		c, in := startChild(t)
		var (
			reapDone atomic.Bool
			late     atomic.Int32
			wg       sync.WaitGroup
		)
		for range 4 {
			wg.Go(func() {
				for !reapDone.Load() {
					after := reapDone.Load()
					if c.Signal(0) && after {
						late.Add(1)
					}
				}
				// Requests after the reap are refused.
				if c.Signal(0) {
					late.Add(1)
				}
			})
		}
		_ = in.Close()
		c.Reap()
		reapDone.Store(true)
		wg.Wait()
		if n := late.Load(); n != 0 {
			t.Fatalf("%d signals were sent after Reap returned", n)
		}
		if _, refused := c.Signals(); refused < 4 {
			t.Fatalf("Signals() refused %d requests after Reap, want at least 4", refused)
		}
	}
}

// TestStartChildFailure starts processes that StartChild cannot hand back: a
// missing executable, which never runs, and a process whose exit cannot be
// watched, which StartChild must kill and reap before it reports ErrWatch.
func TestStartChildFailure(t *testing.T) {
	type outcome struct {
		Child    bool
		Err      bool
		ErrWatch bool
		// End is how the process ended, "not started" when none was started
		// and "not reaped" when StartChild left it unreaped.
		End string
	}
	tests := map[string]struct {
		path  string
		setup func(t *testing.T)
		want  outcome
	}{
		"error: a missing executable is not started": {
			path: "/nonexistent/binary",
			want: outcome{Err: true, End: "not started"},
		},
		"error: a failed exit watch kills and reaps the started process": {
			path: "/bin/sleep",
			setup: func(t *testing.T) {
				saved := newKqueue
				t.Cleanup(func() { newKqueue = saved })
				newKqueue = func() (int, error) { return -1, unix.EMFILE }
			},
			want: outcome{Err: true, ErrWatch: true, End: "signal: killed"},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if tt.setup != nil {
				tt.setup(t)
			}
			cmd := exec.Command(tt.path, "30")
			c, err := StartChild(cmd)
			if c != nil {
				// Only a child nobody has reaped yet is killed.
				t.Cleanup(func() {
					if cmd.ProcessState == nil {
						c.Signal(unix.SIGKILL)
						c.Reap()
					}
				})
			}
			t.Logf("StartChild() error: %v", err)
			got := outcome{Child: c != nil, Err: err != nil, ErrWatch: errors.Is(err, ErrWatch), End: "not started"}
			switch {
			case cmd.ProcessState != nil:
				got.End = cmd.ProcessState.String()
			case cmd.Process != nil && c == nil:
				got.End = "not reaped"
				// An unreaped child of the test, so its id is still its own.
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
			if diff := gocmp.Diff(tt.want, got); diff != "" {
				t.Errorf("StartChild(%q) (-want +got):\n%s", tt.path, diff)
			}
		})
	}
}

// TestChildWaitFailure makes the wait for a child's exit fail after the watch
// was set up. The child alone must be killed while it is unreaped, Exited
// must close, Err must report the failure, Reap must return the killed
// child's state, and nothing may be signalled after the reap.
func TestChildWaitFailure(t *testing.T) {
	saved := waitKevent
	failNow := make(chan struct{})
	fail := sync.OnceFunc(func() { close(failNow) })
	waitKevent = func(int, []unix.Kevent_t) (int, error) {
		<-failNow
		return 0, unix.EBADF
	}
	cmd := exec.Command("/bin/sleep", "30")
	c, err := StartChild(cmd)
	// StartChild passes the wait to its watcher, so the real one is back in
	// place for the other tests.
	waitKevent = saved
	if err != nil {
		fail()
		t.Fatalf("StartChild: %v", err)
	}
	// Only a child the test has not reaped is killed: after the reap its id
	// may name another process.
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			c.Signal(unix.SIGKILL)
			c.Reap()
		}
	})
	// Runs before the cleanup above, which waits for the exit that only the
	// failed wait reports.
	t.Cleanup(fail)
	fail()
	select {
	case <-c.Exited():
	case <-time.After(5 * time.Second):
		t.Fatalf("Exited did not close within 5s after the wait failed")
	}
	type outcome struct {
		WatchErr   bool
		ChildEnd   string
		LateSignal bool
		Sent       int
		Refused    int
	}
	got := outcome{WatchErr: errors.Is(c.Err(), unix.EBADF)}
	if ps := c.Reap(); ps != nil {
		got.ChildEnd = ps.String()
	}
	got.LateSignal = c.Signal(0)
	got.Sent, got.Refused = c.Signals()
	want := outcome{WatchErr: true, ChildEnd: "signal: killed", LateSignal: false, Sent: 1, Refused: 1}
	if diff := gocmp.Diff(want, got); diff != "" {
		t.Errorf("after a failed wait (-want +got):\n%s", diff)
	}
}
