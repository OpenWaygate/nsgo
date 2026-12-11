package windows

import (
	"runtime"
	"slices"
	"sync"
	"testing"
)

type fakeModalOwner struct {
	id    int
	alive bool
}

func TestModalDialogQueueSerializesFIFOAcrossWindows(t *testing.T) {
	w1 := &fakeModalOwner{id: 1, alive: true}
	w2 := &fakeModalOwner{id: 2, alive: true}
	alive := func(o *fakeModalOwner) bool { return o != nil && o.alive }

	var q modalDialogQueue[*fakeModalOwner]
	var wakes []*fakeModalOwner
	wake := func(o *fakeModalOwner) { wakes = append(wakes, o) }

	var order []string
	active := 0
	maxActive := 0
	enter := func(label string, body func()) {
		active++
		maxActive = max(maxActive, active)
		order = append(order, label)
		if body != nil {
			body()
		}
		active--
	}

	if target, ok := q.enqueue(w1, alive, func() {
		enter("w1:1", func() {
			// While w1's modal loop is active, w2 queues a dialog and a
			// re-entrant wmDialog arrives on the same UI thread.
			if wakeTarget, shouldWake := q.enqueue(w2, alive, func() {
				enter("w2:2", nil)
			}, nil); shouldWake || wakeTarget != nil {
				t.Errorf("enqueue during active modal requested wake (%v, %v), want (nil, false)", wakeTarget, shouldWake)
			}
			if q.runNext(alive, wake) {
				t.Error("re-entrant runNext nested while a modal dialog was active")
			}
			// w1 also queues a second dialog behind w2.
			if wakeTarget, shouldWake := q.enqueue(w1, alive, func() {
				enter("w1:3", nil)
			}, nil); shouldWake || wakeTarget != nil {
				t.Errorf("second enqueue during active modal requested wake (%v, %v), want (nil, false)", wakeTarget, shouldWake)
			}
		})
	}, nil); !ok || target != w1 {
		t.Fatalf("initial enqueue = (%v, %v), want (w1, true)", target, ok)
	} else {
		wake(target)
	}

	// Drain posted wakes sequentially, as the UI thread message loop does.
	for i := 0; i < len(wakes); i++ {
		if !q.runNext(alive, wake) {
			t.Fatalf("wake %d (%v) did not run a dialog", i, wakes[i].id)
		}
	}

	if maxActive != 1 {
		t.Fatalf("max concurrent active dialogs = %d, want 1", maxActive)
	}
	wantOrder := []string{"w1:1", "w2:2", "w1:3"}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("dialog order = %v, want %v", order, wantOrder)
	}
	wantWakes := []*fakeModalOwner{w1, w2, w1}
	if !slices.Equal(wakes, wantWakes) {
		t.Fatalf("wake targets = %v, want %v", wakes, wantWakes)
	}
	if !q.empty() {
		t.Fatalf("queue not empty after draining all dialogs (running=%v pending=%d)", q.isRunning(), q.pendingLen())
	}
}

func TestModalDialogQueueActiveOwnerDestroyedMidModal(t *testing.T) {
	w1 := &fakeModalOwner{id: 1, alive: true}
	w2 := &fakeModalOwner{id: 2, alive: true}
	alive := func(o *fakeModalOwner) bool { return o != nil && o.alive }

	var q modalDialogQueue[*fakeModalOwner]
	var wakes []*fakeModalOwner
	wake := func(o *fakeModalOwner) { wakes = append(wakes, o) }

	var ran []string
	var cancelled []string

	target, ok := q.enqueue(w1, alive, func() {
		ran = append(ran, "w1:active")

		// Queue another dialog for w1 and one for live w2 while w1 is modal.
		q.enqueue(w1, alive, func() { ran = append(ran, "w1:queued") }, func() { cancelled = append(cancelled, "w1:queued") })
		q.enqueue(w2, alive, func() { ran = append(ran, "w2:queued") }, func() { cancelled = append(cancelled, "w2:queued") })

		// Destroy w1 while its modal dialog is open.
		w1.alive = false
		if wakeTarget, shouldWake := q.cancelOwner(w1, alive); shouldWake || wakeTarget != nil {
			t.Errorf("cancelOwner while active modal still running woke (%v, %v), want (nil, false)", wakeTarget, shouldWake)
		}
	}, func() { cancelled = append(cancelled, "w1:active") })
	if !ok || target != w1 {
		t.Fatalf("initial enqueue = (%v, %v), want (w1, true)", target, ok)
	}
	wake(target)

	// Run active w1 dialog; on unwind it must wake live w2 (never dead w1).
	if !q.runNext(alive, wake) {
		t.Fatal("expected w1 active dialog to run")
	}
	if !slices.Equal(cancelled, []string{"w1:queued"}) {
		t.Fatalf("cancelled = %v, want [w1:queued]", cancelled)
	}
	if !slices.Equal(wakes, []*fakeModalOwner{w1, w2}) {
		t.Fatalf("wakes after w1 unwind = %v, want [w1, w2]", wakes)
	}

	// Now w2's wake runs w2's dialog.
	if !q.runNext(alive, wake) {
		t.Fatal("expected w2 dialog to run")
	}
	if !slices.Equal(ran, []string{"w1:active", "w2:queued"}) {
		t.Fatalf("ran = %v, want [w1:active, w2:queued]", ran)
	}
	if len(wakes) != 2 {
		t.Fatalf("unexpected extra wakes: %v", wakes)
	}
	if !q.empty() {
		t.Fatal("expected queue to be empty")
	}
}

func TestModalDialogQueueActiveOwnerDestroyedNoLiveRemaining(t *testing.T) {
	w1 := &fakeModalOwner{id: 1, alive: true}
	w2 := &fakeModalOwner{id: 2, alive: true}
	alive := func(o *fakeModalOwner) bool { return o != nil && o.alive }

	var q modalDialogQueue[*fakeModalOwner]
	var wakes []*fakeModalOwner
	wake := func(o *fakeModalOwner) { wakes = append(wakes, o) }

	var cancelled []string
	_, ok := q.enqueue(w1, alive, func() {
		q.enqueue(w1, alive, func() { t.Error("dead w1 queued dialog must not run") }, func() { cancelled = append(cancelled, "w1") })
		q.enqueue(w2, alive, func() { t.Error("dead w2 queued dialog must not run") }, func() { cancelled = append(cancelled, "w2") })
		// Both windows die before unwind (w2 without explicit cancelOwner to also test lazy drop).
		w1.alive = false
		w2.alive = false
		q.cancelOwner(w1, alive)
	}, nil)
	if !ok {
		t.Fatal("expected initial enqueue to schedule")
	}

	if !q.runNext(alive, wake) {
		t.Fatal("expected active dialog to run")
	}
	if len(wakes) != 0 {
		t.Fatalf("expected zero wakes when no live owners remain, got %v", wakes)
	}
	if !slices.Equal(cancelled, []string{"w1", "w2"}) {
		t.Fatalf("cancelled = %v, want [w1, w2]", cancelled)
	}
	if !q.empty() {
		t.Fatal("expected queue to be empty")
	}
}

func TestModalDialogQueueScheduledOwnerDestroyedBeforeRun(t *testing.T) {
	w1 := &fakeModalOwner{id: 1, alive: true}
	w2 := &fakeModalOwner{id: 2, alive: true}
	alive := func(o *fakeModalOwner) bool { return o != nil && o.alive }

	var q modalDialogQueue[*fakeModalOwner]
	var wakes []*fakeModalOwner
	wake := func(o *fakeModalOwner) { wakes = append(wakes, o) }

	var cancelled []string
	var ran []string

	target, ok := q.enqueue(w1, alive, func() { ran = append(ran, "w1") }, func() { cancelled = append(cancelled, "w1") })
	if !ok || target != w1 {
		t.Fatalf("enqueue w1 = (%v, %v), want (w1, true)", target, ok)
	}
	wake(target)

	if target2, ok2 := q.enqueue(w2, alive, func() { ran = append(ran, "w2") }, func() { cancelled = append(cancelled, "w2") }); ok2 || target2 != nil {
		t.Fatalf("enqueue w2 while w1 scheduled = (%v, %v), want (nil, false)", target2, ok2)
	}

	// w1 dies before its posted wake message is dispatched.
	w1.alive = false
	promoted, shouldWake := q.cancelOwner(w1, alive)
	if !shouldWake || promoted != w2 {
		t.Fatalf("cancelOwner(w1) = (%v, %v), want (w2, true)", promoted, shouldWake)
	}
	wake(promoted)

	if !slices.Equal(cancelled, []string{"w1"}) {
		t.Fatalf("cancelled = %v, want [w1]", cancelled)
	}
	if !q.runNext(alive, wake) {
		t.Fatal("expected promoted w2 dialog to run")
	}
	if !slices.Equal(ran, []string{"w2"}) {
		t.Fatalf("ran = %v, want [w2]", ran)
	}
	if !q.empty() {
		t.Fatal("expected queue to be empty")
	}
}

func TestModalDialogQueueEnqueueDeadOwnerCancelsImmediately(t *testing.T) {
	dead := &fakeModalOwner{id: 1, alive: false}
	alive := func(o *fakeModalOwner) bool { return o != nil && o.alive }

	var q modalDialogQueue[*fakeModalOwner]
	cancelled := false
	ran := false

	target, ok := q.enqueue(dead, alive, func() { ran = true }, func() { cancelled = true })
	if ok || target != nil {
		t.Fatalf("enqueue dead owner = (%v, %v), want (nil, false)", target, ok)
	}
	if ran {
		t.Fatal("dead owner dialog ran")
	}
	if !cancelled {
		t.Fatal("dead owner onCancel was not called")
	}
	if !q.empty() {
		t.Fatal("queue should remain empty")
	}
}

func TestModalDialogQueuePanicAndGoexitRecovery(t *testing.T) {
	w1 := &fakeModalOwner{id: 1, alive: true}
	w2 := &fakeModalOwner{id: 2, alive: true}
	w3 := &fakeModalOwner{id: 3, alive: true}
	alive := func(o *fakeModalOwner) bool { return o != nil && o.alive }

	var q modalDialogQueue[*fakeModalOwner]
	var wakes []*fakeModalOwner
	wake := func(o *fakeModalOwner) { wakes = append(wakes, o) }

	ran3 := false
	q.enqueue(w1, alive, func() { panic("boom") }, nil)
	q.enqueue(w2, alive, func() { runtime.Goexit() }, nil)
	q.enqueue(w3, alive, func() { ran3 = true }, nil)

	// Dialog 1 panics; defer must reset running and schedule w2.
	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
			}
		}()
		q.runNext(alive, wake)
	}()
	if !panicked {
		t.Fatal("expected panic to propagate")
	}
	if q.isRunning() {
		t.Fatal("queue remained marked running after panic")
	}
	if !slices.Equal(wakes, []*fakeModalOwner{w2}) {
		t.Fatalf("wakes after panic = %v, want [w2]", wakes)
	}

	// Dialog 2 calls runtime.Goexit; defer must reset running and schedule w3.
	done := make(chan struct{})
	go func() {
		defer close(done)
		q.runNext(alive, wake)
	}()
	<-done
	if q.isRunning() {
		t.Fatal("queue remained marked running after Goexit")
	}
	if !slices.Equal(wakes, []*fakeModalOwner{w2, w3}) {
		t.Fatalf("wakes after Goexit = %v, want [w2, w3]", wakes)
	}

	// Dialog 3 runs cleanly.
	if !q.runNext(alive, wake) || !ran3 {
		t.Fatal("expected dialog 3 to run after earlier panic/Goexit")
	}
	if !q.empty() {
		t.Fatal("expected queue to be empty")
	}
}

func TestModalDialogQueueShutdownCancelsPending(t *testing.T) {
	w1 := &fakeModalOwner{id: 1, alive: true}
	w2 := &fakeModalOwner{id: 2, alive: true}
	alive := func(o *fakeModalOwner) bool { return o != nil && o.alive }

	var q modalDialogQueue[*fakeModalOwner]
	var cancelled []int

	q.enqueue(w1, alive, func() { t.Error("should not run after shutdown") }, func() { cancelled = append(cancelled, 1) })
	q.enqueue(w2, alive, func() { t.Error("should not run after shutdown") }, func() { cancelled = append(cancelled, 2) })
	q.shutdown()

	if !slices.Equal(cancelled, []int{1, 2}) {
		t.Fatalf("cancelled = %v, want [1, 2]", cancelled)
	}
	if !q.empty() {
		t.Fatal("expected queue to be empty after shutdown")
	}
}

func TestThreadModalQueuesConcurrentThreads(t *testing.T) {
	var reg threadModalQueues[*fakeModalOwner]
	const threads = 8
	const dialogsPerThread = 20

	var wg sync.WaitGroup
	wg.Add(threads)
	for tid := uint32(1); tid <= threads; tid++ {
		go func(tid uint32) {
			defer wg.Done()
			alive := func(o *fakeModalOwner) bool { return o != nil && o.alive }
			w1 := &fakeModalOwner{id: int(tid)*10 + 1, alive: true}
			w2 := &fakeModalOwner{id: int(tid)*10 + 2, alive: true}

			q := reg.getOrCreate(tid)
			active := 0
			maxActive := 0
			ran := 0
			cancelled := 0
			var wakes []*fakeModalOwner
			wake := func(o *fakeModalOwner) { wakes = append(wakes, o) }

			for i := range dialogsPerThread {
				owner := w1
				if i%2 == 1 {
					owner = w2
				}
				if target, ok := q.enqueue(owner, alive, func() {
					active++
					maxActive = max(maxActive, active)
					ran++
					// Attempt re-entrant runNext; must never nest.
					if q.runNext(alive, wake) {
						t.Errorf("thread %d nested dialog", tid)
					}
					active--
				}, func() {
					cancelled++
				}); ok {
					wake(target)
				}
			}

			// Kill w2 halfway through draining.
			ranBeforeKill := 0
			for i := 0; i < len(wakes); i++ {
				q.runNext(alive, wake)
				ranBeforeKill++
				if ranBeforeKill == 4 {
					w2.alive = false
					if target, ok := q.cancelOwner(w2, alive); ok {
						wake(target)
					}
				}
			}
			reg.pruneIfEmpty(tid, q)

			if maxActive != 1 {
				t.Errorf("thread %d maxActive = %d, want 1", tid, maxActive)
			}
			if ran+cancelled != dialogsPerThread {
				t.Errorf("thread %d ran(%d)+cancelled(%d) = %d, want %d", tid, ran, cancelled, ran+cancelled, dialogsPerThread)
			}
			if reg.get(tid) != nil {
				t.Errorf("thread %d queue was not pruned after draining", tid)
			}
		}(tid)
	}
	wg.Wait()
}
