//go:build linux

package monitor

import (
	"errors"
	"strconv"

	"golang.org/x/sys/unix"

	"github.com/go-supervise/supervisor/internal/spawn"
)

// Exit codes of M_p.
const (
	ExitOK     = 0
	ExitSetup  = 2 // start-up failed: configuration, prctl, epoll, a receive error
	ExitFault  = 3 // the decoder answered Fault (SUPERVISOR.md 3.3 T8): M_p stops
	maxCfgRead = MaxPlan + 1<<16
)

// Fds are the descriptor numbers the core hands M_p at its start (M1).
type Fds struct{ Record, Status, Config, Trees, Notify, DevNull, Helper, Stage int }

// StdFds is the layout the core uses.
var StdFds = Fds{Record: 3, Trees: 4, Notify: 5, DevNull: 6, Helper: 7, Stage: 8, Config: 9, Status: 10}

// Live is one running spawn M_p holds the parent's ends of.
type Live struct {
	Child  *spawn.Child
	Epoch  string
	Notify string
	// Gone is set when the sweep of the subreaper's children collected this
	// child's exit before its reap acknowledgement came.
	Gone bool
}

// Host is what M_p asks of the system for a spawn and for its reaping; the
// production host is NewHost, tests substitute their own.
type Host interface {
	Start(c *spawn.Config) (*spawn.Child, error)
	// Reap collects a child the core has acknowledged. It waits a bounded time
	// for a child that is still running and then returns ErrChildRunning,
	// releasing nothing: M_p is never stalled by a live child.
	Reap(l *Live) error
	// Sweep collects every exited child of the subreaper that is not live (the
	// orphans of a service's tree, reparented to M_p), and marks a live child it
	// collected as Gone.
	Sweep(live map[uint32]*Live)
}

// ErrChildRunning is Reap's answer for a child that has not exited.
var ErrChildRunning = errors.New("monitor: child still running")

// reapWaitMs bounds how long Reap waits for a child that is still running.
const reapWaitMs = 1000

type realHost struct {
	f  Fds
	ep int // an epoll instance for the bounded wait, or -1
}

// NewHost is the production Host: spawn.Start, and a waitid on the pidfd. It
// runs before M_p's first receive, where creating an epoll instance is allowed.
func NewHost(f Fds) Host {
	ep, err := unix.EpollCreate1(unix.EPOLL_CLOEXEC)
	if err != nil {
		ep = -1
	}
	return realHost{f, ep}
}

func (realHost) Start(c *spawn.Config) (*spawn.Child, error) { return spawn.Start(c) }

// exited reports whether the pidfd's child has exited, collecting it if so.
func exited(fd int) (bool, error) {
	var info unix.Siginfo
	var err error = unix.EINTR
	for err == unix.EINTR {
		err = unix.Waitid(unix.P_PIDFD, fd, &info, unix.WEXITED|unix.WNOHANG, nil)
	}
	if err != nil {
		return true, err // ECHILD: nothing left to wait for
	}
	// WNOHANG with the child still running leaves the structure zeroed
	return info.Signo != 0, nil
}

// await waits up to reapWaitMs for the pidfd to become readable (its child
// exited).
func (h realHost) await(fd int) {
	ev := unix.EpollEvent{Events: unix.EPOLLIN}
	// an epoll instance that could not be created (-1) fails here, as a pidfd
	// epoll cannot watch does: no wait
	if unix.EpollCtl(h.ep, unix.EPOLL_CTL_ADD, fd, &ev) != nil {
		return
	}
	var out [1]unix.EpollEvent
	for {
		if _, err := unix.EpollWait(h.ep, out[:], reapWaitMs); err != unix.EINTR {
			break
		}
	}
	_ = unix.EpollCtl(h.ep, unix.EPOLL_CTL_DEL, fd, nil)
}

func (h realHost) Reap(l *Live) error {
	var err error
	if !l.Gone {
		var done bool
		if done, err = exited(l.Child.PidFD); err == nil && !done {
			h.await(l.Child.PidFD)
			done, err = exited(l.Child.PidFD)
		}
		if err == nil && !done {
			return ErrChildRunning
		}
	}
	l.Child.Close()
	_ = unix.Unlinkat(h.f.Trees, l.Epoch, unix.AT_REMOVEDIR)
	_ = unix.Unlinkat(h.f.Notify, l.Notify, 0)
	return err
}

func (realHost) Sweep(live map[uint32]*Live) {
	sweep(live, func() (int, error) {
		var ws unix.WaitStatus
		return unix.Wait4(-1, &ws, unix.WNOHANG, nil)
	})
}

// sweep collects with wait (a non-blocking wait4 of any child) until it finds
// nothing, at most maxSweep children.
func sweep(live map[uint32]*Live, wait func() (int, error)) {
	for i := 0; i < maxSweep; i++ {
		pid, err := wait()
		if err == unix.EINTR {
			continue
		}
		if err != nil || pid <= 0 {
			return
		}
		for _, l := range live {
			if l.Child.PID == pid {
				l.Gone = true
			}
		}
	}
}

// maxSweep bounds the children one sweep collects, so a flood of orphans cannot
// hold the loop.
const maxSweep = 256

// sweepWaitMs is how long the loop idles before it sweeps again.
const sweepWaitMs = 1000

// recvRecord reads one record datagram. events are what epoll reported for fd:
// a zero-length read is a hang-up only when the peer has hung up; with the peer
// still open it is an EMPTY RECORD, which Decode answers with Fault, BadLength.
func recvRecord(fd int, buf *[RecordSize + 1]byte, events uint32) (n int, truncated, hangup bool, err error) {
	var flags int
	n, _, flags, _, err = unix.Recvmsg(fd, buf[:], nil, unix.MSG_TRUNC)
	if err != nil {
		return n, false, false, err
	}
	return n, flags&unix.MSG_TRUNC != 0, n == 0 && events&(unix.EPOLLHUP|unix.EPOLLRDHUP) != 0, nil
}

func say(fd int, s string) { _, _ = unix.Write(fd, []byte(s)) }

func readAll(fd int) ([]byte, error) {
	var out []byte
	buf := make([]byte, 4096)
	for len(out) <= maxCfgRead {
		n, err := unix.Read(fd, buf)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return out, nil
		}
		out = append(out, buf[:n]...)
	}
	return nil, ErrConfig
}

// readConfig reads and parses the configuration from fd.
func readConfig(fd int) (*Config, error) {
	b, err := readAll(fd)
	if err != nil {
		return nil, err
	}
	return ParseConfig(b)
}

// The system calls of the setup and the wait loop, replaceable by a test that
// has to make one of them fail.
var (
	prctl       = unix.Prctl
	epollCreate = unix.EpollCreate1
	epollCtl    = unix.EpollCtl
	epollWait   = unix.EpollWait
)

// Run is M_p: it reads its configuration, becomes a subreaper, and serves the
// records of L_p on f.Record until the peer hangs up (0) or the decoder says
// Fault (ExitFault). Spawns and reaps go through h; M_p never signals.
func Run(f Fds, h Host) int {
	cfg, err := readConfig(f.Config)
	if err != nil {
		say(f.Status, "E config\n")
		return ExitSetup
	}
	if err := prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		say(f.Status, "E subreaper\n")
		return ExitSetup
	}
	ep, err := epollCreate(unix.EPOLL_CLOEXEC)
	if err != nil {
		say(f.Status, "E epoll\n")
		return ExitSetup
	}
	ev := unix.EpollEvent{Events: unix.EPOLLIN | unix.EPOLLRDHUP, Fd: int32(f.Record)}
	if err := epollCtl(ep, unix.EPOLL_CTL_ADD, f.Record, &ev); err != nil {
		say(f.Status, "E epoll\n")
		return ExitSetup
	}
	limits := map[string]string{}
	for _, l := range cfg.Limits {
		limits[l[0]] = l[1]
	}
	st := &State{Generation: cfg.Generation, Services: cfg.Services}
	live := map[uint32]*Live{}
	var buf [RecordSize + 1]byte
	var evs [1]unix.EpollEvent
	first := true
	for {
		if !first { // wait4 is a steady-state call: not before the first record
			h.Sweep(live)
		}
		// the timeout wakes the loop to sweep orphans that exit while it is idle
		n, err := epollWait(ep, evs[:], sweepWaitMs)
		if err != nil {
			if err == unix.EINTR {
				continue
			}
			return ExitSetup
		}
		if n == 0 {
			continue
		}
		n, truncated, hangup, err := recvRecord(f.Record, &buf, evs[0].Events)
		if err == unix.EINTR || err == unix.EAGAIN {
			continue
		}
		if err != nil {
			say(f.Status, "E recv\n")
			return ExitSetup
		}
		if hangup {
			return ExitOK
		}
		if first {
			first = false
			canary()
		}
		rec, out, why := Decode(&buf, n, truncated, st)
		if out == Fault {
			say(f.Status, "X "+strconv.Itoa(int(why))+"\n")
			return ExitFault
		}
		st.LastSeq = rec.Seq // Act and Refuse both consume the sequence number
		if out == Refuse {
			say(f.Status, "R "+strconv.Itoa(int(why))+"\n")
			continue
		}
		serve(f, h, cfg, limits, st, live, &rec)
	}
}

func serve(f Fds, h Host, cfg *Config, limits map[string]string, st *State, live map[uint32]*Live, r *Record) {
	svc := strconv.FormatUint(uint64(r.Service), 10)
	switch r.Kind {
	case KindSpawn:
		if live[r.Service] != nil {
			// the previous child is still held (its descriptors, its cgroup):
			// starting another would overwrite it and leak both
			say(f.Status, "R "+strconv.Itoa(int(ServiceLive))+"\n")
			return
		}
		st.Services[r.Service].LastEpoch = r.Epoch
		epoch := "s" + svc + "e" + strconv.FormatUint(r.Epoch, 10)
		notify := cfg.NotifyName + epoch
		c, err := h.Start(&spawn.Config{
			TreesFD: f.Trees, Epoch: epoch, Limits: limits,
			NotifyDirFD: f.Notify, NotifyName: notify,
			DevNullFD: f.DevNull, HelperFD: f.Helper, StageFD: f.Stage, Plan: cfg.Plan,
		})
		if err != nil {
			say(f.Status, "F "+svc+"\n")
			return
		}
		live[r.Service] = &Live{Child: c, Epoch: epoch, Notify: notify}
		say(f.Status, "S "+svc+" "+strconv.Itoa(c.PID)+"\n")
	case KindReapAck:
		// An answer "R 15" (child running) still consumed this record's sequence
		// number (LastSeq above): a core that wants the acknowledgement honoured
		// must resend it with a NEW sequence number, not the same one.
		l := live[r.Service]
		if l == nil {
			say(f.Status, "N "+svc+"\n")
			return
		}
		if err := h.Reap(l); errors.Is(err, ErrChildRunning) {
			// still held: the acknowledgement was early, and M_p does not wait on it
			say(f.Status, "R "+strconv.Itoa(int(ChildRunning))+"\n")
			return
		}
		delete(live, r.Service)
		say(f.Status, "K "+svc+"\n")
	default: // signals and tree kills belong to the signaller, never to M_p (T11)
		say(f.Status, "D "+strconv.Itoa(int(r.Kind))+" "+svc+"\n")
	}
}
