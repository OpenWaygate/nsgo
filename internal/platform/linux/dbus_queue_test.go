package linux

import (
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

func TestDBusQueueNonBlockingBurstPreservesOrder(t *testing.T) {
	q := newDBusQueue()

	stalled := make(chan struct{})
	release := make(chan struct{})
	if !q.enqueue(func() {
		close(stalled)
		<-release
	}) {
		t.Fatal("initial enqueue failed")
	}
	<-stalled

	const burst = 128
	var (
		mu   sync.Mutex
		got  []int
		want = make([]int, burst)
	)
	start := time.Now()
	for i := range burst {
		want[i] = i
		v := i
		if !q.enqueue(func() {
			mu.Lock()
			got = append(got, v)
			mu.Unlock()
		}) {
			t.Fatalf("enqueue(%d) returned false", i)
		}
	}
	elapsed := time.Since(start)
	if elapsed > 200*time.Millisecond {
		t.Fatalf("enqueuing %d tasks behind a stalled worker took %v; expected non-blocking", burst, elapsed)
	}
	if p := q.pending(); p != burst {
		t.Fatalf("pending = %d, want %d", p, burst)
	}

	close(release)
	q.close()

	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(got, want) {
		t.Fatalf("executed order mismatch: got %d items, first=%v, want 0..%d", len(got), got[:min(len(got), 8)], burst-1)
	}
	if q.enqueue(func() {}) {
		t.Fatal("enqueue after close returned true")
	}
	// Closing twice must be idempotent.
	q.close()
}

func TestNotifyDispatcherCoalescesProgressAndBadgePreservesOrdered(t *testing.T) {
	d := newNotifyDispatcher()

	stalled := make(chan struct{})
	release := make(chan struct{})
	d.enqueue(func() {
		close(stalled)
		<-release
	})
	<-stalled

	var (
		mu       sync.Mutex
		ordered  []int
		progress []driver.TaskProgress
		badges   []struct {
			app   string
			count uint32
		}
	)

	const orderedCount = 25
	const updateBurst = 50

	start := time.Now()
	for i := range updateBurst {
		call := uint64(i + 1)
		d.enqueueProgress("dev.nsgo.app", driver.TaskProgress{
			Call:  call,
			State: driver.TaskProgressNormal,
			Value: float64(call) / float64(updateBurst),
		}, func(_ string, p driver.TaskProgress) {
			mu.Lock()
			progress = append(progress, p)
			mu.Unlock()
		})
		d.enqueueBadge("dev.nsgo.app", uint32(i+1), func(app string, c uint32) {
			mu.Lock()
			badges = append(badges, struct {
				app   string
				count uint32
			}{app, c})
			mu.Unlock()
		})
		if i < orderedCount {
			v := i
			d.enqueue(func() {
				mu.Lock()
				ordered = append(ordered, v)
				mu.Unlock()
			})
		}
		if i < 20 {
			d.enqueueBadge("dev.nsgo.other", uint32(i+1), func(app string, c uint32) {
				mu.Lock()
				badges = append(badges, struct {
					app   string
					count uint32
				}{app, c})
				mu.Unlock()
			})
		}
	}
	// A stale out-of-order progress call must never overwrite a newer queued Call.
	if d.enqueueProgress("dev.nsgo.app", driver.TaskProgress{
		Call:  10,
		State: driver.TaskProgressNormal,
		Value: 0.2,
	}, func(_ string, p driver.TaskProgress) {
		mu.Lock()
		progress = append(progress, p)
		mu.Unlock()
	}) {
		t.Fatal("stale progress Call=10 should have been rejected")
	}

	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("burst enqueue behind stalled notification worker took %v", elapsed)
	}
	// Expected pending: 25 ordered + 1 coalesced progress + 2 coalesced per-app badges.
	if p := d.queue.pending(); p != orderedCount+3 {
		t.Fatalf("pending = %d, want %d", p, orderedCount+3)
	}

	close(release)
	d.close()

	mu.Lock()
	defer mu.Unlock()
	wantOrdered := make([]int, orderedCount)
	for i := range orderedCount {
		wantOrdered[i] = i
	}
	if !slices.Equal(ordered, wantOrdered) {
		t.Fatalf("ordered notifications = %v, want %v", ordered, wantOrdered)
	}
	if len(progress) != 1 || progress[0].Call != updateBurst {
		t.Fatalf("progress updates = %+v, want single Call=%d", progress, updateBurst)
	}
	if len(badges) != 2 {
		t.Fatalf("badge updates = %+v, want 2 (one per app)", badges)
	}
	gotBadges := map[string]uint32{}
	for _, b := range badges {
		gotBadges[b.app] = b.count
	}
	if gotBadges["dev.nsgo.app"] != updateBurst || gotBadges["dev.nsgo.other"] != 20 {
		t.Fatalf("badge counts = %v, want dev.nsgo.app=%d dev.nsgo.other=20", gotBadges, updateBurst)
	}
}

func TestDBusQueueCoalescedUpdateDuringInFlightRunsAgain(t *testing.T) {
	q := newDBusQueue()

	inFlight := make(chan struct{})
	release := make(chan struct{})
	var runs atomic.Int32
	var last atomic.Int32

	q.enqueueCoalesced("state", func() {
		runs.Add(1)
		last.Store(1)
		close(inFlight)
		<-release
	})
	<-inFlight

	// Updates arriving while the previous coalesced task is running must queue
	// a follow-up execution and coalesce among themselves.
	q.enqueueCoalesced("state", func() {
		runs.Add(1)
		last.Store(2)
	})
	q.enqueueCoalesced("state", func() {
		runs.Add(1)
		last.Store(3)
	})

	if p := q.pending(); p != 1 {
		t.Fatalf("pending = %d, want 1", p)
	}
	close(release)
	q.close()

	if got := runs.Load(); got != 2 {
		t.Fatalf("runs = %d, want 2 (initial + coalesced follow-up)", got)
	}
	if got := last.Load(); got != 3 {
		t.Fatalf("last = %d, want 3", got)
	}
}

func TestInputSourceWorkerCoalescesBehindStalledIME(t *testing.T) {
	var (
		mu      sync.Mutex
		current = "us"
		chosen  []string
	)
	stalled := make(chan struct{})
	release := make(chan struct{})
	var stallOnce sync.Once

	im := &inputMethod{
		current: func() string {
			mu.Lock()
			defer mu.Unlock()
			return current
		},
		choose: func(id string) bool {
			stallOnce.Do(func() {
				close(stalled)
				<-release
			})
			mu.Lock()
			current = id
			chosen = append(chosen, id)
			mu.Unlock()
			return true
		},
	}

	w := newInputSourceWorker(func() *inputMethod { return im })

	// First request enters choose() and stalls.
	w.request("pinyin")
	<-stalled

	// 100 rapid focus changes behind the stalled IME call must never block and
	// must coalesce to the latest requested input source.
	start := time.Now()
	for i := range 99 {
		if i%2 == 0 {
			w.request("ja")
		} else {
			w.request("")
		}
	}
	w.request("de")
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("100 input source requests behind stalled IME took %v", elapsed)
	}
	if p := w.queue.pending(); p != 1 {
		t.Fatalf("pending input source requests = %d, want 1", p)
	}

	close(release)
	// Wait until "de" has been applied before testing restore on "".
	done := make(chan struct{})
	w.queue.enqueue(func() { close(done) })
	<-done

	// Clearing input source restores the previous source ("pinyin" was active when "de" was chosen).
	w.request("")
	w.close()

	mu.Lock()
	defer mu.Unlock()
	want := []string{"pinyin", "de", "pinyin"}
	if !slices.Equal(chosen, want) {
		t.Fatalf("chosen input sources = %v, want %v", chosen, want)
	}
}

func TestDBusQueueConcurrentEnqueueAndClose(t *testing.T) {
	q := newDBusQueue()
	var (
		enqueued atomic.Int64
		ran      atomic.Int64
		wg       sync.WaitGroup
	)
	for range 4 {
		wg.Go(func() {
			for i := range 100 {
				if q.enqueue(func() { ran.Add(1) }) {
					enqueued.Add(1)
				}
				if i%5 == 0 {
					q.enqueueCoalesced("shared", func() {})
				}
			}
		})
	}
	wg.Wait()
	q.close()

	if got, want := ran.Load(), enqueued.Load(); got != want {
		t.Fatalf("drained %d ordered tasks, want %d", got, want)
	}
}
