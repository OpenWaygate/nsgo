// Package scheduler holds core's reactive flush queue and display-frame
// cadence primitives. It belongs to core's scheduler subsystem and imports
// only the Go standard library with no package initializers.
package scheduler

const (
	// QueueShrinkMinCap is the backing capacity above which a flush queue
	// becomes eligible to shrink after sustained low utilization.
	QueueShrinkMinCap = 1024
	// QueueShrinkFloor is the minimum retained capacity after shrinking so
	// steady-state flushes do not reallocate.
	QueueShrinkFloor = 256
	// QueueShrinkStreak is the number of consecutive low-utilization flushes
	// required before shrinking an oversized flush queue.
	QueueShrinkStreak = 64
)

// Queue is a FIFO flush queue that avoids shifting on Pop, clears popped slots
// so references can be collected, tracks peak capacity, and shrinks oversized
// backing arrays after sustained low utilization.
type Queue[T any] struct {
	items     []T
	head      int
	lowStreak int
	lowMax    int
	peakCap   int
	shrinks   uint64
}

// Push appends item to the tail of the queue.
func (q *Queue[T]) Push(item T) {
	q.items = append(q.items, item)
}

// HasPending reports whether at least one unpopped item remains.
func (q *Queue[T]) HasPending() bool {
	return q.head < len(q.items)
}

// Pop removes and returns the next item, zeroing its backing slot to avoid
// retaining references.
func (q *Queue[T]) Pop() (T, bool) {
	if q.head >= len(q.items) {
		var zero T
		return zero, false
	}
	item := q.items[q.head]
	var zero T
	q.items[q.head] = zero
	q.head++
	return item, true
}

// Remaining returns a slice of items that have not yet been popped.
func (q *Queue[T]) Remaining() []T {
	return q.items[q.head:]
}

// Cap returns the current backing-slice capacity.
func (q *Queue[T]) Cap() int {
	return cap(q.items)
}

// PeakCap returns the maximum backing capacity observed at flush boundaries.
func (q *Queue[T]) PeakCap() int {
	return q.peakCap
}

// Shrinks returns how many times the backing slice has been shrunk.
func (q *Queue[T]) Shrinks() uint64 {
	return q.shrinks
}

// RecordPeak updates PeakCap from the current backing capacity.
func (q *Queue[T]) RecordPeak() {
	if c := cap(q.items); c > q.peakCap {
		q.peakCap = c
	}
}

// FinishFlush resets the drained queue for the next flush and shrinks its
// backing array when capacity stayed oversized for QueueShrinkStreak
// consecutive low-utilization flushes. It reports whether the queue shrunk.
func (q *Queue[T]) FinishFlush() bool {
	q.RecordPeak()
	used := len(q.items)
	c := cap(q.items)
	q.items = q.items[:0]
	q.head = 0
	if c > QueueShrinkMinCap && used*4 < c {
		q.lowMax = max(q.lowMax, used)
		q.lowStreak++
		if q.lowStreak >= QueueShrinkStreak {
			shrunk := false
			target := max(QueueShrinkFloor, q.lowMax*2)
			if target < c {
				q.items = make([]T, 0, target)
				q.shrinks++
				shrunk = true
			}
			q.lowStreak = 0
			q.lowMax = 0
			return shrunk
		}
		return false
	}
	q.lowStreak = 0
	q.lowMax = 0
	return false
}

// AbortReset records the peak capacity, releases the backing array, and clears
// low-utilization streak state after an aborted flush.
func (q *Queue[T]) AbortReset() {
	q.RecordPeak()
	q.items = nil
	q.head = 0
	q.lowStreak = 0
	q.lowMax = 0
}
