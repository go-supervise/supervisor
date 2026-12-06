package surface

import "testing"

func recorded(n *[]int) func(int) { return func(tid int) { *n = append(*n, tid) } }

// The task's first stop comes before the parent's fork event and the task is
// reaped before that event is handled: the creation is recorded once, at the
// first stop, and the late event neither records it again (which would reopen
// the entry the reap closed) nor gives the reaped task an entry.
func TestLateEventDoesNotRecordTheCreationAgain(t *testing.T) {
	var got []int
	tasks := &taskTable{tr: map[int]*tracee{}, created: recorded(&got)}
	tasks.sight(70)
	tasks.gone(70)
	tasks.event(70, &tracee{group: 1}, false)
	if len(got) != 1 || got[0] != 70 {
		t.Fatalf("created calls = %v, want [70]", got)
	}
	if tasks.tr[70] != nil {
		t.Fatal("the late event gave a reaped task an entry")
	}
}

// The usual order, the event first: created fires once, at the event, the first
// stop does not record it again, and the event names the group.
func TestEventFirstRecordsCreationOnce(t *testing.T) {
	var got []int
	tasks := &taskTable{tr: map[int]*tracee{}, created: recorded(&got)}
	tasks.event(50, &tracee{group: 7}, false)
	tasks.sight(50)
	if len(got) != 1 || got[0] != 50 {
		t.Fatalf("created calls = %v, want [50]", got)
	}
	if g := tasks.tr[50].group; g != 50 {
		t.Fatalf("group = %d, want 50", g)
	}
	tasks.event(51, &tracee{group: 7}, true)
	if g := tasks.tr[51].group; g != 7 {
		t.Fatalf("clone group = %d, want the parent's 7", g)
	}
}

// A first stop whose event never came leaves a pending entry; when the number
// is reused after the reap, the reuse's own first stop records its creation.
func TestReusedTidIsCreatedAgainAfterAnEventlessStop(t *testing.T) {
	var got []int
	tasks := &taskTable{tr: map[int]*tracee{}, created: recorded(&got)}
	tasks.sight(60)
	tasks.gone(60)
	tasks.sight(60)
	if len(got) != 2 {
		t.Fatalf("created calls = %v, want two", got)
	}
}
