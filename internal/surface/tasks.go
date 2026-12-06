package surface

import "sync"

// tracee is one traced thread; last is the last call it entered. A refused
// call still gets its exit stop (with an error) before the fatal SIGSYS, so
// "the call in progress" cannot name it: the last entered call does.
type tracee struct {
	last  *Call
	group int // the thread group (process) the tracee belongs to; 0 until known
}

// taskTable is the recorder's table of live tasks. A new task has two
// sightings: its own first stop and the parent's fork/vfork/clone event.
// ptrace(2) lets either come first, and the recorder resumes the task at once,
// so it may even exit and be reaped before the event is handled. The creation
// is recorded (created) by whichever comes first; the second must not record
// it again, or it would reopen an entry the task's reap had closed.
//
// An entry in early (first stop seen, event pending) survives the task's reap
// ON PURPOSE: that is exactly the late event's case, and at reap time it cannot
// be told from an event that will never come.
//
// Residual hole: an event that never comes (PtraceGetEventMsg failing, or the
// parent SIGKILLed before its event stop) leaves a stale entry. If the number
// is reused and the new task's EVENT comes first, the stale entry makes it look
// like a late event: created is not called at the event but delayed to the
// reuse's first stop (so if the S line arrives first the gate can open early:
// a spurious red, never a false green), the group stays 0 (printed "group
// unknown"), and the stale entry carries over. The reverse order (first stop
// first) is safe: sight always calls created, overwriting the stale entry.
// TestEventFirstReuseAfterEventlessStopKeepsTheStaleEntry pins this; a change
// to it must update this comment.
type taskTable struct {
	mu      sync.Mutex
	tr      map[int]*tracee
	early   map[int]bool
	created func(tid int)
}

// sight is called for every tid a wait reports: it returns the task's entry,
// recording the creation the first time the tid is seen.
func (k *taskTable) sight(tid int) *tracee {
	k.mu.Lock()
	defer k.mu.Unlock()
	t := k.tr[tid]
	if t == nil {
		t = &tracee{}
		k.tr[tid] = t
		if k.early == nil {
			k.early = map[int]bool{}
		}
		k.early[tid] = true
		if k.created != nil {
			k.created(tid)
		}
	}
	return t
}

// event is called when parent reports (by a fork, vfork or clone event) that it
// created msg; clone says a thread of the parent's process rather than a new one.
func (k *taskTable) event(msg int, parent *tracee, clone bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if late := k.early[msg]; late {
		delete(k.early, msg) // its first stop recorded the creation already
	} else {
		k.tr[msg] = &tracee{}
		if k.created != nil {
			k.created(msg)
		}
	}
	// A task seen and already reaped has no entry left to name.
	if nt := k.tr[msg]; nt != nil {
		if clone {
			nt.group = parent.group
		} else {
			nt.group = msg
		}
	}
}

// gone drops tid's entry when the task has been reaped.
func (k *taskTable) gone(tid int) {
	k.mu.Lock()
	delete(k.tr, tid)
	k.mu.Unlock()
}

// tids lists the live tasks.
func (k *taskTable) tids() []int {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := make([]int, 0, len(k.tr))
	for tid := range k.tr {
		out = append(out, tid)
	}
	return out
}
