package engine

import (
	"math"
	"slices"
	"time"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

// DefaultMaxBatchMessages is the default cap on queued messages drained by one engine pass.
const DefaultMaxBatchMessages = 256

// DefaultQueueSoftLimit is the default queue depth high-water mark that triggers
// observable backpressure notifications without dropping live work.
const DefaultQueueSoftLimit = 1024

const (
	// queueStatCapacity is the fixed ring size for latency percentiles (power of two).
	queueStatCapacity = 128
	// maxRetainedQueueCap bounds the backing slice kept across idle periods.
	maxRetainedQueueCap = 4096
	// maxRetainedIndexSize bounds the coalescing map kept across idle periods.
	maxRetainedIndexSize = 4096
)

// MessageClass classifies engine queue messages by delivery and coalescing contract.
type MessageClass uint8

const (
	// MessageCallback is a non-droppable application callback (Scope.Post, Language, transitionsEnding).
	MessageCallback MessageClass = iota
	// MessageStateUpdate is a replaceable state update (resize, environment, tokens, fonts, frame, frameWindow).
	MessageStateUpdate
	// MessageCoalescableInput is a continuous input event that coalesces within a barrier-free segment (mergeable pointer/scroll/gesture events and wheel delta accumulation).
	MessageCoalescableInput
	// MessageDiscreteInput is a non-mergeable input event (key down, press, hit-tested press, gesture boundaries, etc.).
	MessageDiscreteInput
	// MessageLifecycle is a lifecycle or synchronization control message (attach, detach, remount, hide, sync).
	MessageLifecycle
)

// String returns the human-readable name of c.
func (c MessageClass) String() string {
	switch c {
	case MessageCallback:
		return "callback"
	case MessageStateUpdate:
		return "state_update"
	case MessageCoalescableInput:
		return "coalescable_input"
	case MessageDiscreteInput:
		return "discrete_input"
	case MessageLifecycle:
		return "lifecycle"
	default:
		return "unknown"
	}
}

// MessageClassCounts counts accepted queue messages by MessageClass.
type MessageClassCounts struct {
	Callbacks        uint64
	StateUpdates     uint64
	CoalescableInput uint64
	DiscreteInput    uint64
	Lifecycle        uint64
}

// QueueOptions configures the engine queue's per-pass work budget and backpressure observability.
type QueueOptions struct {
	// MaxBatchMessages caps how many queued messages a single engine pass drains
	// before committing and checking for shutdown. Zero uses DefaultMaxBatchMessages;
	// a negative value drains the entire queue each pass.
	MaxBatchMessages int
	// MaxBatchDuration optionally caps how long a single pass spends executing
	// messages before committing what ran and carrying the rest to the next pass.
	// Zero disables the wall-clock cutoff (relying on MaxBatchMessages).
	MaxBatchDuration time.Duration
	// SoftLimit is the queue depth high-water mark that signals backpressure
	// (QueueStats.BackpressureActive, BackpressureEvents and OnBackpressure).
	// Zero uses DefaultQueueSoftLimit; a negative value disables the watermark.
	SoftLimit int
	// OnBackpressure, when set, runs once on each transition into backpressure
	// (after the queue lock is released). It must not block.
	OnBackpressure func(QueueStats)
}

// QueueLatencyStat summarizes recent duration samples alongside all-time count, total and max.
type QueueLatencyStat struct {
	Count uint64
	Total time.Duration
	Mean  time.Duration
	P50   time.Duration
	P95   time.Duration
	P99   time.Duration
	Max   time.Duration
}

// QueueStats is a point-in-time snapshot of an Engine's message queue,
// coalescing activity, backpressure state, lock contention and commit latency.
type QueueStats struct {
	// Depth is the number of messages currently queued (including deferred carry-over work).
	Depth int
	// PeakDepth is the highest Depth observed since the engine started.
	PeakDepth int
	// SoftLimit is the active backpressure watermark (0 when disabled).
	SoftLimit int
	// BackpressureActive reports whether Depth is currently at or above SoftLimit.
	BackpressureActive bool
	// BackpressureEvents counts transitions into BackpressureActive.
	BackpressureEvents uint64

	// Enqueued counts messages accepted by enqueue (including coalesced ones).
	Enqueued uint64
	// Coalesced counts accepted messages merged into an existing queued slot or deduplicated.
	Coalesced uint64
	// Processed counts messages executed by the engine loop.
	Processed uint64
	// Dropped counts messages discarded because the engine had already stopped.
	// Live callbacks, lifecycle messages and events are never silently dropped while running.
	Dropped uint64
	// ByClass breaks down Enqueued by MessageClass.
	ByClass MessageClassCounts

	// Batches counts passes executed by the engine loop.
	Batches uint64
	// BudgetSplits counts passes split by MaxBatchMessages or MaxBatchDuration with work remaining.
	BudgetSplits uint64
	// PeakBatchSize is the largest batch drained in a single pass.
	PeakBatchSize int
	// Commits counts passes that mounted at least one commit batch.
	Commits uint64

	// LockContentions counts queue lock acquisitions that waited on another goroutine.
	LockContentions uint64
	// LockWait summarizes wait times for contended queue lock acquisitions.
	LockWait QueueLatencyStat
	// WaitTime summarizes per-batch oldest-message queue wait times before execution.
	WaitTime QueueLatencyStat
	// CommitLatency summarizes engine commit durations for passes that committed.
	CommitLatency QueueLatencyStat
	// KeyDownWait summarizes synchronous and asynchronous DispatchKeyDown wait durations.
	KeyDownWait QueueLatencyStat
	// KeyDownCancelled counts DispatchKeyDownContext/DispatchKeyDownTimeout calls whose context ended before receiving an answer.
	KeyDownCancelled uint64
}

type durationRing struct {
	buf   [queueStatCapacity]time.Duration
	next  int
	count int
	total time.Duration
	max   time.Duration
	n     uint64
}

func (r *durationRing) record(d time.Duration) {
	if d < 0 {
		d = 0
	}
	r.buf[r.next] = d
	r.next = (r.next + 1) & (queueStatCapacity - 1)
	if r.count < queueStatCapacity {
		r.count++
	}
	r.total += d
	r.max = max(r.max, d)
	r.n++
}

func (r *durationRing) stat() QueueLatencyStat {
	if r.n == 0 {
		return QueueLatencyStat{}
	}
	var sorted [queueStatCapacity]time.Duration
	s := sorted[:r.count]
	copy(s, r.buf[:r.count])
	slices.Sort(s)
	at := func(q float64) time.Duration {
		i := max(int(math.Ceil(float64(len(s))*q))-1, 0)
		if i >= len(s) {
			i = len(s) - 1
		}
		return s[i]
	}
	return QueueLatencyStat{
		Count: r.n,
		Total: r.total,
		Mean:  r.total / time.Duration(r.n),
		P50:   at(0.50),
		P95:   at(0.95),
		P99:   at(0.99),
		Max:   r.max,
	}
}

type coalesceKind uint8

const (
	coalesceNone coalesceKind = iota
	// coalesceResizeEnv merges resize and environment updates for one surface into a single batch.
	coalesceResizeEnv
	// coalesceFrame replaces a pending display frame for one surface.
	coalesceFrame
	// coalesceTokens replaces a pending app-wide token update.
	coalesceTokens
	// coalesceFonts replaces a pending app-wide fonts-changed notification.
	coalesceFonts
	// coalesceWheel accumulates GestureChanged wheel deltas with matching surface, view, precision and modifiers.
	coalesceWheel
	// coalesceEvent replaces a pending mergeable driver.Event for the same surface, kind and view.
	coalesceEvent
)

// coalesceKey uniquely identifies a coalescable slot within a barrier-free segment.
type coalesceKey struct {
	surface   uint32
	nodeID    driver.NodeID
	kind      coalesceKind
	eventKind driver.EventKind
	precise   bool
	modifiers driver.Modifiers
}

// coalesceEntry locates a coalescable message in messageQueue.queue by monotonic sequence number
// and the causal segment epoch in which it was enqueued.
type coalesceEntry struct {
	seq   uint64
	epoch uint64
}

type queueStatsState struct {
	peakDepth          int
	backpressureEvents uint64
	enqueued           uint64
	coalesced          uint64
	processed          uint64
	dropped            uint64
	byClass            MessageClassCounts
	batches            uint64
	budgetSplits       uint64
	peakBatchSize      int
	commits            uint64
	lockContentions    uint64
	lockWait           durationRing
	waitTime           durationRing
	commitLatency      durationRing
	keyDownWait        durationRing
	keyDownCancelled   uint64
}

func (s *queueStatsState) recordClass(class MessageClass) {
	switch class {
	case MessageCallback:
		s.byClass.Callbacks++
	case MessageStateUpdate:
		s.byClass.StateUpdates++
	case MessageCoalescableInput:
		s.byClass.CoalescableInput++
	case MessageDiscreteInput:
		s.byClass.DiscreteInput++
	case MessageLifecycle:
		s.byClass.Lifecycle++
	}
}

// messageQueue holds an engine's pending messages, its O(1) coalescing index,
// causal barrier epoch and observability counters. Protected by runner.mu.
type messageQueue struct {
	queue         []message
	head          int
	headSeq       uint64
	segmentEpoch  uint64
	fenceCount    int
	coalesceIndex map[coalesceKey]coalesceEntry

	maxBatchMessages int
	maxBatchDuration time.Duration
	softLimit        int
	onBackpressure   func(QueueStats)

	backpressureActive bool
	carryDepth         int
	stats              queueStatsState
}

func (q *messageQueue) effectiveMaxBatch() int {
	if q.maxBatchMessages < 0 {
		return 0
	}
	if q.maxBatchMessages == 0 {
		return DefaultMaxBatchMessages
	}
	return q.maxBatchMessages
}

func (q *messageQueue) effectiveSoftLimit() int {
	if q.softLimit < 0 {
		return 0
	}
	if q.softLimit == 0 {
		return DefaultQueueSoftLimit
	}
	return q.softLimit
}

func (q *messageQueue) depthLocked() int {
	return (len(q.queue) - q.head) + q.carryDepth
}

func (q *messageQueue) resetIndexLocked() {
	if len(q.coalesceIndex) > maxRetainedIndexSize {
		q.coalesceIndex = nil
		return
	}
	clear(q.coalesceIndex)
}

func (q *messageQueue) snapshotLocked() QueueStats {
	return QueueStats{
		Depth:              q.depthLocked(),
		PeakDepth:          q.stats.peakDepth,
		SoftLimit:          q.effectiveSoftLimit(),
		BackpressureActive: q.backpressureActive,
		BackpressureEvents: q.stats.backpressureEvents,
		Enqueued:           q.stats.enqueued,
		Coalesced:          q.stats.coalesced,
		Processed:          q.stats.processed,
		Dropped:            q.stats.dropped,
		ByClass:            q.stats.byClass,
		Batches:            q.stats.batches,
		BudgetSplits:       q.stats.budgetSplits,
		PeakBatchSize:      q.stats.peakBatchSize,
		Commits:            q.stats.commits,
		LockContentions:    q.stats.lockContentions,
		LockWait:           q.stats.lockWait.stat(),
		WaitTime:           q.stats.waitTime.stat(),
		CommitLatency:      q.stats.commitLatency.stat(),
		KeyDownWait:        q.stats.keyDownWait.stat(),
		KeyDownCancelled:   q.stats.keyDownCancelled,
	}
}

// classifyMessage assigns m a MessageClass, an optional coalescing key and whether m
// acts as a causal barrier that prevents later coalesced messages from merging ahead of it.
//
// Causal barriers include callbacks (fn/Post), sync fences, lifecycle operations
// (attach, detach, remount, hidden), window visibility/focus state changes (frameWindow),
// synchronous key downs, hit-tested presses, and all non-mergeable discrete platform events.
func classifyMessage(m message) (MessageClass, coalesceKey, bool) {
	switch {
	case m.synced != nil:
		return MessageLifecycle, coalesceKey{}, true
	case m.stepFrame != nil:
		return MessageLifecycle, coalesceKey{}, true
	case m.hidden != nil:
		return MessageLifecycle, coalesceKey{}, true
	case m.attach != nil:
		return MessageLifecycle, coalesceKey{}, true
	case m.detach:
		return MessageLifecycle, coalesceKey{}, true
	case m.remount != nil:
		return MessageLifecycle, coalesceKey{}, true
	case m.surfaceErr != nil:
		return MessageLifecycle, coalesceKey{}, true
	case m.fn != nil:
		return MessageCallback, coalesceKey{}, true
	case m.frameWindow != frameWindowUnknown:
		return MessageStateUpdate, coalesceKey{}, true
	case m.keyDown != nil:
		return MessageDiscreteInput, coalesceKey{}, true
	case m.at != nil:
		return MessageDiscreteInput, coalesceKey{}, true
	case m.frame:
		return MessageStateUpdate, coalesceKey{surface: m.surface, kind: coalesceFrame}, false
	case m.resize != nil || m.env != nil:
		return MessageStateUpdate, coalesceKey{surface: m.surface, kind: coalesceResizeEnv}, false
	case m.tokens != nil:
		return MessageStateUpdate, coalesceKey{kind: coalesceTokens}, false
	case m.fonts:
		return MessageStateUpdate, coalesceKey{kind: coalesceFonts}, false
	case m.event.Kind == driver.EventWheel && m.event.Phase == driver.GestureChanged:
		return MessageCoalescableInput, coalesceKey{
			surface:   m.surface,
			nodeID:    m.event.ID,
			kind:      coalesceWheel,
			eventKind: driver.EventWheel,
			precise:   m.event.Precise,
			modifiers: m.event.Modifiers,
		}, false
	case m.event.Mergeable():
		return MessageCoalescableInput, coalesceKey{
			surface:   m.surface,
			nodeID:    m.event.ID,
			kind:      coalesceEvent,
			eventKind: m.event.Kind,
		}, false
	default:
		return MessageDiscreteInput, coalesceKey{}, true
	}
}

// mergeMessage folds m into an existing queued slot q of the same coalesceKind
// while preserving q's original arrival timestamp and any resize wait channels.
func mergeMessage(q *message, m message, kind coalesceKind) {
	enqueuedAt := q.enqueuedAt
	switch kind {
	case coalesceResizeEnv:
		if m.resize != nil {
			if q.resize != nil {
				// The commit at the newest size answers the waits for both.
				m.resized = append(q.resized, m.resized...)
			}
			if m.env == nil {
				m.env = q.env
			}
			*q = m
		} else if q.resize != nil {
			// An environment arriving after a queued resize travels in the same batch.
			q.env = m.env
		} else {
			*q = m
		}
	case coalesceWheel:
		// Wheel turns add up, where other continuous moves replace each other.
		m.event.Delta.X += q.event.Delta.X
		m.event.Delta.Y += q.event.Delta.Y
		*q = m
	default:
		*q = m
	}
	q.enqueuedAt = enqueuedAt
}

// lockQueue acquires r.mu and reports whether the acquisition contended with another goroutine.
func (r *runner) lockQueue() (bool, time.Duration) {
	if r.mu.TryLock() {
		return false, 0
	}
	start := time.Now()
	r.mu.Lock()
	return true, time.Since(start)
}

func (r *runner) setCarryDepth(depth int) {
	r.mu.Lock()
	r.carryDepth = depth
	r.mu.Unlock()
}

func (r *runner) recordCommit(dur time.Duration) {
	r.mu.Lock()
	r.stats.commits++
	r.stats.commitLatency.record(dur)
	r.mu.Unlock()
}

func (r *runner) recordKeyDownWait(dur time.Duration) {
	r.mu.Lock()
	r.stats.keyDownWait.record(dur)
	r.mu.Unlock()
}

func (r *runner) recordKeyDownCancelled(dur time.Duration, recordWait bool) {
	r.mu.Lock()
	r.stats.keyDownCancelled++
	if recordWait {
		r.stats.keyDownWait.record(dur)
	}
	r.mu.Unlock()
}

func (r *runner) isStopped() bool {
	r.mu.Lock()
	stopped := r.stopped
	r.mu.Unlock()
	return stopped
}

func (r *runner) recordPass(executed int, committed bool, commitDur time.Duration, carryDepth int, timeSplit bool) {
	r.mu.Lock()
	r.carryDepth = carryDepth
	r.stats.batches++
	r.stats.processed += uint64(executed)
	if committed {
		r.stats.commits++
		r.stats.commitLatency.record(commitDur)
	}
	if timeSplit {
		r.stats.budgetSplits++
	}
	if limit := r.effectiveSoftLimit(); limit > 0 && r.depthLocked() < limit {
		r.backpressureActive = false
	}
	r.mu.Unlock()
}

// QueueStats returns a point-in-time snapshot of the engine queue's depth, coalescing,
// backpressure, lock contention and commit latency metrics.
func (e *Engine) QueueStats() QueueStats {
	if e == nil || e.runner == nil {
		return QueueStats{}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.snapshotLocked()
}
