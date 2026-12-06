//go:build linux

package surface

import (
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func seqpacket(t *testing.T) (int, int) {
	t.Helper()
	sp, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	return sp[0], sp[1]
}

// An empty record must reach the peer as its own zero-length datagram: the
// record after it must not be merged into, or replace, it.
func TestSendRecordEmptyIsADatagram(t *testing.T) {
	a, b := seqpacket(t)
	defer unix.Close(a)
	defer unix.Close(b)
	if err := sendRecord(a, []byte{}); err != nil {
		t.Fatal(err)
	}
	if err := sendRecord(a, []byte("x")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	n, _, _, _, err := unix.Recvmsg(b, buf, nil, unix.MSG_DONTWAIT)
	if err != nil || n != 0 {
		t.Fatalf("first datagram: n=%d err=%v, want an empty datagram", n, err)
	}
	n, _, _, _, err = unix.Recvmsg(b, buf, nil, unix.MSG_DONTWAIT)
	if err != nil || n != 1 || buf[0] != 'x' {
		t.Fatalf("second datagram: n=%d err=%v, want \"x\"", n, err)
	}
}

// A peer that is gone is errMonitorGone, not a signal and not a feed error.
func TestSendRecordGone(t *testing.T) {
	a, b := seqpacket(t)
	defer unix.Close(a)
	unix.Close(b)
	if err := sendRecord(a, []byte("x")); err != errMonitorGone {
		t.Fatalf("send to a closed peer: %v, want errMonitorGone", err)
	}
}

// A recording that ends before the S line must wake the status read at once,
// while a write end of the pipe is still open (M_p left stopped).
func TestAwaitChildExitRecordingEndedBeforeSLine(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	recDone := make(chan struct{})
	go func() {
		time.Sleep(50 * time.Millisecond)
		close(recDone)
	}()
	start := time.Now()
	_, err = awaitChildExit(r, time.Minute, &reapSet{}, recDone)
	if err != errMonitorGone {
		t.Fatalf("err = %v, want errMonitorGone", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v: it waited out the timeout", d)
	}
}

// A tid reaped before the recorder saw the stub created under the same number
// must not open the gate: the creation restarts the entry, and only a reap after
// it does.
func TestAwaitChildExitStaleReapBeforeCreationDoesNotOpenGate(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	reaps := &reapSet{}
	reaps.reaped(4243) // an earlier task of that number
	reaps.created(4243)
	if _, err := w.WriteString("S 1 4243\n"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := awaitChildExit(r, time.Minute, reaps, make(chan struct{}))
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("the gate opened on a stale reap (err %v)", err)
	case <-time.After(300 * time.Millisecond):
	}
	reaps.reaped(4243)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the gate did not open on the reap after the creation")
	}
}

// The task's first stop comes before the parent's fork event, and the task is
// reaped before that event is handled: the creation is recorded at the first
// stop, so the late event must not reopen the entry, and the gate opens on the
// reap. (The ordering is ptrace(2)'s; the recorder's calls are replayed here.)
func TestLateForkEventDoesNotReopenReapedTask(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	reaps := &reapSet{}
	book := &creationBook{}
	const p = 4244
	book.firstSeen(p) // first stop of P
	reaps.created(p)
	reaps.reaped(p) // P exits and is reaped
	if !book.announced(p) {
		t.Fatal("the late fork event was not recognised as a second sighting")
	}
	// (announced is true: the recorder does not call created again)
	if _, err := w.WriteString("S 1 4244\n"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := awaitChildExit(r, time.Minute, reaps, make(chan struct{}))
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the gate did not open on the reap")
	}
	// the usual order: the event first, the first stop second
	if book.announced(p + 1) {
		t.Fatal("an event with no earlier first stop was taken for a second sighting")
	}
}

// A reap recorded before the S line is parsed opens the gate; the entry is then
// forgotten, so a later tid of the same number does not find it closed.
func TestAwaitChildExitReapBeforeSLineThenForgotten(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	reaps := &reapSet{}
	reaps.reaped(4242)
	if _, err := w.WriteString("S 1 4242\n"); err != nil {
		t.Fatal(err)
	}
	got, err := awaitChildExit(r, time.Minute, reaps, make(chan struct{}))
	if err != nil || got != "S 1 4242\n" {
		t.Fatalf("got %q, %v", got, err)
	}
	select {
	case <-reaps.get(4242):
		t.Fatal("the entry survived the gate")
	default:
	}
}
