// Package proc starts a child process, as the leader of its own process group
// or in this program's process group, and signals it, and the group it leads,
// only while their ids cannot name another process.
//
// The kernel hands a process id out again once its process has been reaped,
// and a process group id once the group has no member left. A signal sent by
// id after that can reach an unrelated process. So the child is watched for
// its exit without being reaped, through kqueue: while it is unreaped, alive
// or a zombie, its id, and with it the id of a group it leads, stay its own.
// It is reaped by Reap alone, and every signal request after Reap is refused.
package proc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// ErrWatch reports that the exit of a started process cannot be watched. Start
// and StartChild have then killed the process, Start with its group, and
// reaped it.
var ErrWatch = errors.New("cannot watch the started process for its exit")

// pollInterval is how often AwaitGroup reads the members of the group.
const pollInterval = 20 * time.Millisecond

// newKqueue creates the kqueue that watches a process, and waitKevent waits
// on it; tests replace them to make the watch fail. readGroup reads the
// members of a process group; tests replace it to make the read fail.
var (
	newKqueue  = unix.Kqueue
	waitKevent = func(kq int, events []unix.Kevent_t) (int, error) { return unix.Kevent(kq, nil, events, nil) }
	readGroup  = Members
)

// Child is a started child process that is watched for its exit, signalled
// only until it is reaped and reaped once, by Reap.
type Child struct {
	cmd    *exec.Cmd
	pid    int
	exited <-chan struct{}

	// mu orders every signal before the reap: a signal and the reap never
	// run at the same time, and no signal is sent once reaped is set.
	mu      sync.Mutex
	reaped  bool
	sent    int
	refused int

	// watchErr is set, before exited closes, when the wait for the exit
	// failed after the watch was set up.
	watchErr error
}

// Leader is a started child process that leads its own process group. Besides
// what a Child offers, its group can be killed and waited for.
type Leader struct {
	Child

	// groupMu guards groupErr, the error of the latest read of the group.
	groupMu  sync.Mutex
	groupErr error
}

// Start starts cmd as the leader of a new process group and watches it for
// its exit. It sets cmd.SysProcAttr.Setpgid. When the exit cannot be watched,
// Start kills the process with its group, reaps it and returns an error that
// wraps ErrWatch.
func Start(cmd *exec.Cmd) (*Leader, error) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid, cmd.SysProcAttr.Pgid = true, 0
	l := &Leader{}
	if err := l.start(cmd, true); err != nil {
		return nil, err
	}
	return l, nil
}

// StartChild starts cmd in this program's process group and watches it for
// its exit, so that a terminal treats it as part of this program's job: it
// can read the terminal, and the terminal's Ctrl-C reaches it. It leaves
// cmd.SysProcAttr as it is; with Setpgid set there, the child leads a group
// that the returned Child never signals. When the exit cannot be watched,
// StartChild kills the process, reaps it and returns an error that wraps
// ErrWatch.
func StartChild(cmd *exec.Cmd) (*Child, error) {
	c := &Child{}
	if err := c.start(cmd, false); err != nil {
		return nil, err
	}
	return c, nil
}

// start starts cmd and watches it for its exit. With group, cmd leads its own
// process group, and every kill that start or a failed watch sends goes to
// that group as well.
func (c *Child) start(cmd *exec.Cmd, group bool) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	c.cmd, c.pid = cmd, cmd.Process.Pid
	exited, err := watchExit(c.pid, waitKevent, func(err error) {
		// The exit can no longer be observed, so the child, and the group
		// it leads, are ended while the child is unreaped and its ids are
		// still its own; Reap then waits in cmd.Wait until the killed child
		// is really gone.
		c.watchErr = err
		c.send(unix.SIGKILL, group)
	})
	if err != nil {
		// Nothing tells when the process ends, so it is ended now, while it
		// is unreaped and its ids are still its own.
		c.send(unix.SIGKILL, group)
		_ = cmd.Wait()
		c.mu.Lock()
		c.reaped = true
		c.mu.Unlock()
		return fmt.Errorf("%w: %w", ErrWatch, err)
	}
	c.exited = exited
	return nil
}

// watchExit returns a channel that closes when the child pid has exited. It
// does not reap the child. A child that has already exited, and that only its
// parent can reap, makes the registration fail with ESRCH; the channel is
// then closed at once. wait waits on the kqueue. When it fails after the
// watch was set up, onWaitError gets the error and the channel closes after
// it returned; onWaitError must make sure the child ends.
func watchExit(pid int, wait func(kq int, events []unix.Kevent_t) (int, error), onWaitError func(error)) (<-chan struct{}, error) {
	kq, err := newKqueue()
	if err != nil {
		return nil, os.NewSyscallError("kqueue", err)
	}
	var change unix.Kevent_t
	unix.SetKevent(&change, pid, unix.EVFILT_PROC, unix.EV_ADD|unix.EV_ONESHOT)
	change.Fflags = unix.NOTE_EXIT
	for {
		_, err = unix.Kevent(kq, []unix.Kevent_t{change}, nil, nil)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	exited := make(chan struct{})
	switch {
	case errors.Is(err, unix.ESRCH):
		_ = unix.Close(kq)
		close(exited)
		return exited, nil
	case err != nil:
		_ = unix.Close(kq)
		return nil, os.NewSyscallError("kevent", err)
	}
	go func() {
		defer func() { _ = unix.Close(kq) }()
		events := make([]unix.Kevent_t, 1)
		for {
			n, err := wait(kq, events)
			switch {
			case errors.Is(err, unix.EINTR) || (err == nil && n == 0):
				continue
			case err != nil:
				onWaitError(os.NewSyscallError("kevent", err))
			}
			close(exited)
			return
		}
	}()
	return exited, nil
}

// Pid returns the process id of the child. For a Leader it is also the id of
// its process group.
func (c *Child) Pid() int {
	return c.pid
}

// Exited returns a channel that closes when the child has exited, or when the
// wait for its exit failed and the child, a Leader with its group, was killed;
// Err tells the two apart. The child is not reaped then.
func (c *Child) Exited() <-chan struct{} {
	return c.exited
}

// Err returns the error with which the wait for the child's exit failed once
// Exited has closed, and nil otherwise. After such a failure the child, a
// Leader with its group, has been killed.
func (c *Child) Err() error {
	select {
	case <-c.exited:
		return c.watchErr
	default:
		return nil
	}
}

// Signal sends sig to the child alone and reports whether the kernel accepted
// it. After Reap it sends nothing and counts the request as refused.
func (c *Child) Signal(sig unix.Signal) bool {
	return c.send(sig, false)
}

// KillGroup sends SIGKILL to the leader's process group and to the leader
// itself, and reports whether the kernel accepted both, where EPERM or ESRCH
// from the kill of the group counts as accepted. The leader gets its own kill
// because it may have moved to another process group, which the kill of its
// original group no longer reaches. After Reap it sends nothing and counts the
// request as refused.
func (l *Leader) KillGroup() bool {
	return l.send(unix.SIGKILL, true)
}

// send sends sig to the child, and with group first to the process group the
// child was started to lead, unless the child has been reaped. Both go out in
// the same critical section as the reaped check, so that neither can follow
// the reap. It reports whether the kernel accepted every signal it sent, where
// EPERM or ESRCH from the signal to the group counts as accepted. One call is
// one request in the counts of Signals: refused when it came after the reap,
// and sent otherwise, whatever the kernel answered.
//
// The waits for the child's exit after a kill have no bound: SIGKILL to an
// unreaped child that this process started cannot be refused unless the child
// changed its credentials, which neither Chrome nor gcloud does. A --chrome or
// --gcloud executable that does is not supported.
func (c *Child) send(sig unix.Signal, group bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	// A pid of 0 or 1, or their negations, would name this program's own
	// group or every process; a started child never has them.
	if c.reaped || c.pid <= 1 {
		c.refused++
		return false
	}
	var groupErr error
	if group {
		// A group whose only process is the unreaped leader answers with
		// EPERM, and a group the leader left empty answers with ESRCH; in
		// both cases the leader's own kill below is the one that matters.
		groupErr = unix.Kill(-c.pid, sig)
		if errors.Is(groupErr, unix.EPERM) || errors.Is(groupErr, unix.ESRCH) {
			groupErr = nil
		}
	}
	err := unix.Kill(c.pid, sig)
	c.sent++
	return err == nil && groupErr == nil
}

// Signals returns how many signal requests, one per call of Signal, or of
// KillGroup for a Leader, were sent to the kernel and how many were refused
// because they came after Reap. A sent request counts as sent also when the
// kernel rejected it.
func (c *Child) Signals() (sent, refused int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sent, c.refused
}

// running returns how many processes of the leader's group, other than the
// leader, are running: neither zombies nor in exit when the kernel is read. It
// keeps the error of the read for GroupErr.
func (l *Leader) running() (int, error) {
	members, err := readGroup(l.pid)
	l.groupMu.Lock()
	l.groupErr = err
	l.groupMu.Unlock()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, m := range members {
		if m.PID != l.pid && !m.Zombie && !m.Exiting {
			n++
		}
	}
	return n, nil
}

// Settled reports whether no process of the leader's group other than the
// leader is running. A member that the kernel reports as a zombie or as in
// exit counts as gone, at every sample; SIGKILL can do nothing more to a
// process already in exit. A group that cannot be read counts as not
// settled, and GroupErr then returns the error of the read.
func (l *Leader) Settled() bool {
	n, err := l.running()
	return err == nil && n == 0
}

// GroupErr returns the error of the latest read of the leader's group by
// Settled or AwaitGroup, and nil when that read succeeded or none was made.
func (l *Leader) GroupErr() error {
	l.groupMu.Lock()
	defer l.groupMu.Unlock()
	return l.groupErr
}

// AwaitGroup waits until no process of the leader's group other than the
// leader is running, or until ctx ends, and reports whether none runs.
func (l *Leader) AwaitGroup(ctx context.Context) bool {
	t := time.NewTicker(pollInterval)
	defer t.Stop()
	for !l.Settled() {
		select {
		case <-ctx.Done():
			return l.Settled()
		case <-t.C:
		}
	}
	return true
}

// Reap waits for the child's exit and reaps it, once, and returns its exit
// state. Every signal request after Reap is refused.
func (c *Child) Reap() *os.ProcessState {
	<-c.exited
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.reaped {
		_ = c.cmd.Wait()
		c.reaped = true
	}
	return c.cmd.ProcessState
}

// Stop kills the leader and its group, waits for the leader to exit and up to
// grace for the rest of the group to be gone, and reaps the leader. It reports
// whether no other process of the group was running when it reaped.
func (l *Leader) Stop(grace time.Duration) bool {
	l.KillGroup()
	<-l.exited
	ctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	settled := l.AwaitGroup(ctx)
	l.Reap()
	return settled
}

// Member is one process of a process group as the kernel reports it.
type Member struct {
	PID int
	// Zombie is true for a process that has exited and is not reaped.
	Zombie bool
	// Exiting is true for a process that is in exit and runs no more code
	// of its own.
	Exiting bool
}

// Members returns the processes of the process group pgid, read with sysctl
// kern.proc.pgrp. A pgid of 0 or 1 is refused: no started child leads such a
// group.
func Members(pgid int) ([]Member, error) {
	if pgid <= 1 {
		return nil, fmt.Errorf("refusing to read process group %d: no started child leads it", pgid)
	}
	kps, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return nil, fmt.Errorf("reading process group %d: %w", pgid, err)
	}
	out := make([]Member, 0, len(kps))
	for _, kp := range kps {
		out = append(out, Member{
			PID:     int(kp.Proc.P_pid),
			Zombie:  kp.Proc.P_stat == sZomb,
			Exiting: kp.Proc.P_flag&pWExit != 0,
		})
	}
	return out, nil
}

// Process states and flags from <sys/proc.h>.
const (
	// sZomb is the p_stat of a zombie.
	sZomb = 5
	// pWExit is the p_flag bit of a process in exit.
	pWExit = 0x00002000
)
