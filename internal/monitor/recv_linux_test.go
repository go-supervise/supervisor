//go:build linux

package monitor

import (
	"testing"

	"golang.org/x/sys/unix"
)

// ready returns the events epoll reports for fd, as Run's loop sees them.
func ready(t *testing.T, fd int) uint32 {
	t.Helper()
	ep, err := unix.EpollCreate1(unix.EPOLL_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(ep)
	ev := unix.EpollEvent{Events: unix.EPOLLIN | unix.EPOLLRDHUP, Fd: int32(fd)}
	if err := unix.EpollCtl(ep, unix.EPOLL_CTL_ADD, fd, &ev); err != nil {
		t.Fatal(err)
	}
	var evs [1]unix.EpollEvent
	n, err := unix.EpollWait(ep, evs[:], 5000)
	if err != nil || n != 1 {
		t.Fatalf("epoll: n=%d err=%v", n, err)
	}
	return evs[0].Events
}

// A zero-length datagram with the peer still open is an empty RECORD: M_p reads
// it as one, not as a hang-up, and Decode answers Fault, BadLength.
func TestEmptyRecordIsBadLengthNotHangup(t *testing.T) {
	sp, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(sp[0])
	defer unix.Close(sp[1])
	if _, err := unix.SendmsgN(sp[1], []byte{}, nil, nil, unix.MSG_NOSIGNAL); err != nil {
		t.Fatal(err)
	}
	var buf [RecordSize + 1]byte
	n, truncated, hangup, err := recvRecord(sp[0], &buf, ready(t, sp[0]))
	if err != nil || n != 0 || truncated || hangup {
		t.Fatalf("recvRecord: n=%d truncated=%v hangup=%v err=%v, want an empty record", n, truncated, hangup, err)
	}
	if _, out, why := Decode(&buf, n, truncated, &State{}); out != Fault || why != BadLength {
		t.Fatalf("Decode = %v, %v, want Fault, BadLength", out, why)
	}
}

// With the peer closed, the same zero-length read is the hang-up.
func TestEmptyReadAfterPeerClosedIsHangup(t *testing.T) {
	sp, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(sp[0])
	unix.Close(sp[1])
	var buf [RecordSize + 1]byte
	n, _, hangup, err := recvRecord(sp[0], &buf, ready(t, sp[0]))
	if err != nil || n != 0 || !hangup {
		t.Fatalf("recvRecord: n=%d hangup=%v err=%v, want a hang-up", n, hangup, err)
	}
}
