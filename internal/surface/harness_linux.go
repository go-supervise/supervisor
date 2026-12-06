//go:build linux

package surface

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// RunOptions of the dynamic half.
type RunOptions struct {
	Arch     string        // the GOARCH of the binaries (the host's)
	Launcher string        // cmd/syscallsurface: its hidden `launch` installs the filter
	Monitor  string        // svd-monitor, as built (canary tags included)
	Stub     string        // the stub helper, also the stage descriptor
	Dir      string        // scratch directory
	Timeout  time.Duration // per scenario; 0 means a minute
}

// RunResult of one scenario.
type RunResult struct {
	Rec      *Recording
	Status   string
	Failures []string
}

var pidLine = regexp.MustCompile(`(?m)^S (\d+) \d+$`)

func open(path string, flags int) (*os.File, error) {
	fd, err := unix.Open(path, flags|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

// RunScenario runs one fresh svd-monitor under the filter and the recorder
// with the descriptor layout of monitor.StdFds, and judges it.
func RunScenario(o RunOptions, sc Scenario) (*RunResult, error) {
	if o.Timeout == 0 {
		o.Timeout = time.Minute
	}
	dir, err := os.MkdirTemp(o.Dir, "run")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	trees := fmt.Sprintf("/sys/fs/cgroup/svdsurface-%d-%d", os.Getpid(), time.Now().UnixNano())
	if err := os.Mkdir(trees, 0o755); err != nil {
		return nil, fmt.Errorf("surface: cgroup v2 trees directory: %v", err)
	}
	defer removeCgroup(trees)
	notify := filepath.Join(dir, "notify")
	if err := os.Mkdir(notify, 0o711); err != nil {
		return nil, err
	}
	if err := os.Chmod(notify, 0o711); err != nil {
		return nil, err
	}
	cfg := filepath.Join(dir, "config")
	if err := os.WriteFile(cfg, sc.Config.Marshal(), 0o600); err != nil {
		return nil, err
	}

	sp, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	peer, recFile := sp[1], os.NewFile(uintptr(sp[0]), "record")
	defer func() {
		if peer >= 0 {
			unix.Close(peer)
		}
	}()
	statusR, statusW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer statusR.Close()
	errR, errW, err := os.Pipe() // what the launcher or the monitor says on standard error
	if err != nil {
		return nil, err
	}
	defer errR.Close()
	defer errW.Close()

	var extra []*os.File
	own := []*os.File{recFile, statusW, errW}
	add := func(p string, flags int) error {
		f, err := open(p, flags)
		if err != nil {
			return err
		}
		extra = append(extra, f)
		own = append(own, f)
		return nil
	}
	// The order of monitor.StdFds: Record 3, Trees 4, Notify 5, DevNull 6,
	// Helper 7, Stage 8, Config 9, Status 10.
	extra = append(extra, recFile)
	for _, a := range []struct {
		p string
		f int
	}{{trees, unix.O_DIRECTORY | unix.O_RDONLY}, {notify, unix.O_DIRECTORY | unix.O_RDONLY}, {"/dev/null", unix.O_RDWR}} {
		if err := add(a.p, a.f); err != nil {
			return nil, err
		}
	}
	if sc.NoHelper {
		extra = append(extra, nil)
	} else if err := add(o.Stub, unix.O_PATH); err != nil {
		return nil, err
	}
	for _, a := range []struct {
		p string
		f int
	}{{o.Stub, unix.O_PATH}, {cfg, unix.O_RDONLY}} {
		if err := add(a.p, a.f); err != nil {
			return nil, err
		}
	}
	extra = append(extra, statusW)
	closeOwn := func() {
		for _, f := range own {
			f.Close()
		}
	}
	defer closeOwn()

	// The feeder writes the records while M_p runs, so that a record after the
	// gate (Scenario.AwaitExit) is written only once the child has exited: an
	// acknowledgement that overtakes the child is answered "child running" by
	// design, and what a scenario judges is the acknowledgement of an exit.
	type fed struct {
		status string // what the feeder read of the status pipe before the gate
		err    error
	}
	done := make(chan fed, 1)
	reaps := &reapSet{}
	recDone := make(chan struct{}) // closed when the recording has ended
	go func() {
		var out fed
		for i, r := range sc.Records {
			if sc.AwaitExit > 0 && i == sc.AwaitExit {
				if out.status, out.err = awaitChildExit(statusR, o.Timeout, reaps, recDone); out.err != nil {
					if out.err == errMonitorGone {
						out.err = nil
					}
					break
				}
			}
			if out.err = sendRecord(peer, r); out.err != nil {
				if out.err == errMonitorGone { // the recording says how it ended and Judge names it
					out.err = nil
				}
				break
			}
		}
		if !sc.KeepOpen {
			unix.Close(peer) // a hang-up ends M_p; on an error too, so it cannot wait for the rest
		}
		done <- out
	}()

	cmd := exec.Command(o.Launcher, "launch", o.Monitor)
	cmd.Env = []string{}
	cmd.Stderr = errW
	cmd.ExtraFiles = extra
	rec, err := RecordWatching(cmd, o.Arch, 1, o.Timeout, closeOwn, reaps.reaped, reaps.created)
	close(recDone)
	if err != nil {
		closeOwn() // a start that failed never ran `started`: let the feeder see EOF, not wait out the timeout
	}
	f := <-done // bounded: the gate's wait is bounded by o.Timeout
	if !sc.KeepOpen {
		peer = -1
	}
	if err != nil {
		return nil, err
	}
	if f.err != nil {
		return nil, fmt.Errorf("surface: feeding scenario %q: %v", sc.Name, f.err)
	}
	res := &RunResult{Rec: rec, Status: f.status + readStatus(statusR)}
	res.Failures = Judge(o.Arch, rec, sc.WantExit)
	if msg := readStatus(errR); len(res.Failures) > 0 && msg != "" {
		res.Failures = append(res.Failures, "dynamic: stderr "+strconv.Quote(msg))
	}
	if rec.Signal == 0 {
		got := pidLine.ReplaceAllString(res.Status, "S $1 PID")
		if got != sc.WantStatus {
			res.Failures = append(res.Failures, "dynamic: status "+strconv.Quote(got)+", want "+strconv.Quote(sc.WantStatus))
		}
	}
	return res, nil
}

// readStatus reads what is left of the status pipe once M_p and its
// descendants are gone (every write end is closed, so EOF ends it).
func readStatus(f *os.File) string {
	var out []byte
	buf := make([]byte, 4096)
	_ = f.SetReadDeadline(time.Now().Add(2 * time.Second))
	for {
		n, err := f.Read(buf)
		out = append(out, buf[:n]...)
		if err != nil {
			return string(out)
		}
	}
}

// removeCgroup removes the trees directory and the epoch cgroups M_p left;
// a cgroup empties asynchronously, so it retries.
func removeCgroup(path string) {
	for i := 0; i < 100; i++ {
		if ents, err := os.ReadDir(path); err == nil {
			for _, e := range ents {
				if e.IsDir() {
					_ = unix.Rmdir(filepath.Join(path, e.Name()))
				}
			}
		}
		if unix.Rmdir(path) == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// spawnLine is the status line M_p writes for a started child, newline included
// (a partial read must not be taken for it).
var spawnLine = regexp.MustCompile(`(?m)^S \d+ (\d+)\n`)

// errMonitorGone: M_p ended before it announced a child, so there is nobody to
// feed; the recording judges how it ended.
var errMonitorGone = errors.New("monitor gone")

// sendRecord sends one record as one datagram; an empty r goes out as a
// zero-length datagram (an empty record, which M_p decodes as BadLength). With
// MSG_NOSIGNAL a monitor that is gone gives EPIPE or ECONNRESET, not SIGPIPE,
// and that is errMonitorGone.
func sendRecord(fd int, r []byte) error {
	_, err := unix.SendmsgN(fd, r, nil, nil, unix.MSG_NOSIGNAL)
	if err == unix.EPIPE || err == unix.ECONNRESET {
		return errMonitorGone
	}
	return err
}

// failLine is the status line M_p writes when it could not start a child
// ("F <service>", the service number: run_linux.go); no child will exist, so
// there is nothing to wait for.
var failLine = regexp.MustCompile(`(?m)^F \d+\n`)

// reapSet maps a pid to a channel closed once the recorder has reaped that pid.
// The channel is created by whichever side comes first: the status line naming
// the pid can be parsed after the recorder already reaped it.
type reapSet struct {
	mu sync.Mutex
	ch map[int]chan struct{}
}

func (r *reapSet) get(pid int) chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ch == nil {
		r.ch = map[int]chan struct{}{}
	}
	c := r.ch[pid]
	if c == nil {
		c = make(chan struct{})
		r.ch[pid] = c
	}
	return c
}

// forget drops the entry of pid once the gate has used it.
func (r *reapSet) forget(pid int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.ch, pid)
}

// created is the RecordWatching callback for a task the recorder sees created:
// a reap recorded earlier for that number belonged to a previous task, so the
// entry restarts open. It never blocks.
func (r *reapSet) created(tid int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ch == nil {
		r.ch = map[int]chan struct{}{}
	}
	r.ch[tid] = make(chan struct{})
}

// reaped is the RecordWatching callback; it never blocks.
func (r *reapSet) reaped(tid int) {
	c := r.get(tid)
	select {
	case <-c:
	default:
		close(c)
	}
}

// awaitChildExit reads the status pipe until M_p announces its child, then
// blocks until the recorder has REAPED that child. The gate is the recorder's
// reap, not a pidfd turning readable: the child is ptraced, so its exit reaches
// its real parent (M_p) only after the tracer's wait (ptrace(2), "Real parent");
// a readable pidfd is the zombie, earlier, when M_p's waitid still finds
// nothing. It returns what it read, for the scenario's status. errMonitorGone:
// M_p ended or never started a child, or the recording ended. The wait is
// bounded by timeout.
func awaitChildExit(status *os.File, timeout time.Duration, reaps *reapSet, recDone <-chan struct{}) (string, error) {
	deadline := time.Now().Add(timeout)
	_ = status.SetReadDeadline(deadline)
	var got []byte
	buf := make([]byte, 256)
	var m [][]byte
	// A recording that ended before the S line (Record returned early without
	// M_p's write end closing) must not leave this read waiting out the timeout:
	// an expired deadline wakes it, and recDone says why. What is still in the
	// pipe stays there for readStatus.
	// The goroutine is waited for before returning: left running, its deadline
	// could land after readStatus (below) set its own and cut that read short.
	stop := make(chan struct{})
	woke := make(chan struct{})
	defer func() {
		close(stop)
		<-woke
	}()
	go func() {
		defer close(woke)
		select {
		case <-recDone:
			_ = status.SetReadDeadline(time.Now())
		case <-stop:
		}
	}()
	ended := func() bool {
		select {
		case <-recDone:
			return true
		default:
			return false
		}
	}
	for m = spawnLine.FindSubmatch(got); m == nil; m = spawnLine.FindSubmatch(got) {
		if failLine.Match(got) {
			return string(got), errMonitorGone
		}
		n, err := status.Read(buf)
		got = append(got, buf[:n]...)
		if err == io.EOF { // every write end is closed: M_p is gone (a canary killed it)
			return string(got), errMonitorGone
		}
		if err != nil && ended() {
			return string(got), errMonitorGone
		}
		if err != nil {
			return string(got), fmt.Errorf("surface: no child announced before the gate: %v (status %q)", err, got)
		}
	}
	_ = status.SetReadDeadline(time.Time{})
	pid, err := strconv.Atoi(string(m[1]))
	if err != nil {
		return string(got), err
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	defer reaps.forget(pid) // the entry has served; a later tid of the same number must not find it closed
	select {
	case <-reaps.get(pid):
		return string(got), nil
	case <-recDone:
		return string(got), errMonitorGone
	case <-timer.C:
		return string(got), fmt.Errorf("surface: child %d still running after %v", pid, timeout)
	}
}
