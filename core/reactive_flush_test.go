package core

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nsgo-dev/nsgo/internal/devtools"
	"github.com/nsgo-dev/nsgo/internal/driver"
)

// TestFlushAbortResetsQueuedAndDirtyState verifies #3801: when a flush aborts
// due to a reactive cycle or flush budget overflow while unrelated effects
// (direct and memo-backed) are queued, Catch handles the error and surviving
// unrelated computations remain schedulable on subsequent signal updates.
func TestFlushAbortResetsQueuedAndDirtyState(t *testing.T) {
	t.Run("render cycle while unrelated user effects are queued", func(t *testing.T) {
		var trigger *Signal[bool]
		var other *Signal[int]
		var otherMemo *Memo[int]
		var caught error
		var directSeen []int
		var memoSeen []int

		h := newHost(t, Size{Width: 100, Height: 100}, func(cx *Scope) Node {
			trigger = NewSignal(cx, false)
			other = NewSignal(cx, 0)
			otherMemo = NewMemo(cx, func() int { return other.Get() * 10 })
			cx.Effect(func() {
				directSeen = append(directSeen, other.Get())
			})
			cx.Effect(func() {
				memoSeen = append(memoSeen, otherMemo.Get())
			})
			return View{Children: []Node{
				Catch{
					Try: func(cx *Scope) Node {
						cycle := NewSignal(cx, 0)
						return Text{
							TestID: "cycling",
							ContentFunc: func() string {
								v := cycle.Get()
								if trigger.Get() {
									cycle.Set(v + 1)
								}
								return fmt.Sprintf("v=%d", v)
							},
						}
					},
					Fallback: func(cx *Scope, err error, _ func()) Node {
						caught = err
						return Text{Content: "caught", TestID: "fallback"}
					},
				},
			}}
		})
		h.commit()
		if !slices.Equal(directSeen, []int{0}) || !slices.Equal(memoSeen, []int{0}) {
			t.Fatalf("initial seen = direct:%v memo:%v, want [0] [0]", directSeen, memoSeen)
		}

		// Queue both the renderEffect cycle (in rt.render) and the unrelated
		// direct & memo-backed effects (in rt.user) in the same batch. Because
		// rt.render drains before rt.user, the cycle aborts while both
		// unrelated effects are still waiting in rt.user.
		h.root.Batch(func() {
			other.Set(1)
			trigger.Set(true)
		})
		h.commit()

		if caught == nil {
			t.Fatal("Catch did not receive cycle error")
		}
		var cycleErr *CycleError
		if !errors.As(caught, &cycleErr) {
			t.Fatalf("caught %T (%v), want *CycleError", caught, caught)
		}
		if cycleErr.BudgetExceeded {
			t.Fatalf("expected per-computation cycle detection, got budget overflow: %v", cycleErr)
		}
		if len(h.errs) != 0 {
			t.Fatalf("unhandled errors: %v", h.errs)
		}
		h.find("fallback")

		// Even before another write, reading the memo directly must recompute
		// the updated signal value (1*10 == 10) rather than returning stale 0,
		// and its recovered subscriber runs with the new memo value.
		if got := otherMemo.GetUntracked(); got != 10 {
			t.Fatalf("otherMemo after aborted flush = %d, want 10", got)
		}
		if !slices.Equal(memoSeen, []int{0, 10}) {
			t.Fatalf("memo-backed unrelated effect after memo refresh saw %v, want [0 10]", memoSeen)
		}

		// Mutating the unrelated signal must still schedule both surviving
		// effects cleanly (neither stuck with queued==true or non-clean state).
		other.Set(2)
		if !slices.Equal(directSeen, []int{0, 2}) {
			t.Fatalf("direct unrelated effect saw %v, want [0 2]", directSeen)
		}
		if !slices.Equal(memoSeen, []int{0, 10, 20}) {
			t.Fatalf("memo-backed unrelated effect saw %v, want [0 10 20]", memoSeen)
		}
	})

	t.Run("memo-backed effect wakes without intermediate memo read", func(t *testing.T) {
		var trigger *Signal[bool]
		var other *Signal[int]
		var memoSeen []int

		h := newHost(t, Size{Width: 100, Height: 100}, func(cx *Scope) Node {
			trigger = NewSignal(cx, false)
			other = NewSignal(cx, 0)
			m1 := NewMemo(cx, func() int { return other.Get() + 1 })
			m2 := NewMemo(cx, func() int { return m1.Get() * 2 })
			cx.Effect(func() {
				memoSeen = append(memoSeen, m2.Get())
			})
			return Catch{
				Try: func(cx *Scope) Node {
					cycle := NewSignal(cx, 0)
					return Text{ContentFunc: func() string {
						v := cycle.Get()
						if trigger.Get() {
							cycle.Set(v + 1)
						}
						return fmt.Sprint(v)
					}}
				},
				Fallback: func(cx *Scope, _ error, _ func()) Node {
					return Text{Content: "recovered", TestID: "fb"}
				},
			}
		})
		h.commit()

		h.root.Batch(func() {
			other.Set(1)
			trigger.Set(true)
		})
		h.commit()
		h.find("fb")

		// Do NOT read m1 or m2 directly first; mutate other directly and verify
		// m1 -> m2 -> effect still propagates and runs.
		other.Set(5)
		if !slices.Equal(memoSeen, []int{2, 12}) {
			t.Fatalf("chained memo effect saw %v, want [2 12]", memoSeen)
		}
	})

	t.Run("injectable low MaxFlushRuns resets remaining user queue items", func(t *testing.T) {
		var reported []error
		cx := testRoot(RootOptions{
			MaxComputationRuns: 100,
			MaxFlushRuns:       3,
			Report:             func(err error) { reported = append(reported, err) },
		})
		t.Cleanup(cx.Dispose)

		runCycle := NewSignal(cx, false)
		cycleSig := NewSignal(cx, 0)
		other := NewSignal(cx, 0)
		var otherSeen []int

		cx.Effect(func() {
			v := cycleSig.Get()
			if runCycle.Get() {
				cycleSig.Set(v + 1)
			}
		})
		cx.Effect(func() {
			otherSeen = append(otherSeen, other.Get())
		})
		if !slices.Equal(otherSeen, []int{0}) {
			t.Fatalf("initial otherSeen = %v, want [0]", otherSeen)
		}

		// Queue the cycling effect first, and other's effect after it in rt.user.
		// With MaxFlushRuns=3, flush aborts cleanly while resetting both effects.
		cx.Batch(func() {
			runCycle.Set(true)
			other.Set(1)
		})
		// Stop the cycle before testing recovery on the surviving graph.
		runCycle.Set(false)
		other.Set(2)

		if len(reported) == 0 {
			t.Fatal("expected flush budget error to be reported")
		}
		if cycleErr, ok := errors.AsType[*CycleError](reported[0]); !ok || !cycleErr.BudgetExceeded {
			t.Fatalf("reported[0] = %v, want *CycleError with BudgetExceeded=true", reported[0])
		}
		if len(otherSeen) == 0 || otherSeen[len(otherSeen)-1] != 2 {
			t.Fatalf("unrelated effect did not recover after MaxFlushRuns abort: saw %v", otherSeen)
		}
	})
}

// TestCycleDetectionSeparatesCyclesFromLargeFanOut verifies #3800:
// mutual-update effect cycles trip quickly with causal context instead of
// burning 1,000,000 runs, while large non-cyclic fan-out succeeds without
// false positives and updates FlushStats accurately.
func TestCycleDetectionSeparatesCyclesFromLargeFanOut(t *testing.T) {
	t.Run("mutual update cycle trips fast with causal chain", func(t *testing.T) {
		var reported []error
		cx := testRoot(RootOptions{
			Report: func(err error) { reported = append(reported, err) },
		})
		t.Cleanup(cx.Dispose)

		active := NewSignal(cx, false)
		a := NewSignal(cx, 0)
		b := NewSignal(cx, 0)
		var aRuns, bRuns int

		cx.Effect(func() {
			v := a.Get()
			if active.Get() {
				aRuns++
				b.Set(v + 1)
			}
		})
		cx.Effect(func() {
			v := b.Get()
			if active.Get() {
				bRuns++
				a.Set(v + 1)
			}
		})

		active.Set(true)

		if len(reported) != 1 {
			t.Fatalf("reported %d errors (%v), want 1", len(reported), reported)
		}
		var panicErr *PanicError
		if !errors.As(reported[0], &panicErr) {
			t.Fatalf("reported error %T, want *PanicError", reported[0])
		}
		var cycleErr *CycleError
		if !errors.As(reported[0], &cycleErr) {
			t.Fatalf("unwrapped error %T (%v), want *CycleError", panicErr.Value, reported[0])
		}
		if cycleErr.BudgetExceeded {
			t.Fatalf("expected per-computation cycle detection, got BudgetExceeded: %v", cycleErr)
		}
		if cycleErr.Limit != defaultMaxCompRuns {
			t.Fatalf("Limit = %d, want %d", cycleErr.Limit, defaultMaxCompRuns)
		}
		if cycleErr.Runs != defaultMaxCompRuns+1 {
			t.Fatalf("Runs = %d, want %d", cycleErr.Runs, defaultMaxCompRuns+1)
		}
		if cycleErr.TotalRuns > 2*defaultMaxCompRuns+2 {
			t.Fatalf("TotalRuns = %d, expected bounded stall around 201 (not 1,000,000)", cycleErr.TotalRuns)
		}
		if aRuns > defaultMaxCompRuns+1 || bRuns > defaultMaxCompRuns+1 {
			t.Fatalf("aRuns=%d bRuns=%d, expected each <= %d", aRuns, bRuns, defaultMaxCompRuns+1)
		}
		if cycleErr.Kind != "effect" {
			t.Fatalf("Kind = %q, want %q", cycleErr.Kind, "effect")
		}
		if cycleErr.Site == "" {
			t.Fatal("Site is empty; expected diagnostic source location")
		}
		if len(cycleErr.Chain) < 3 {
			t.Fatalf("Chain = %v, want at least 3 entries (A -> B -> A)", cycleErr.Chain)
		}
		if cycleErr.Chain[0] != cycleErr.Chain[len(cycleErr.Chain)-1] {
			t.Fatalf("Chain = %v, want cycle starting and ending on same computation", cycleErr.Chain)
		}
		if !strings.Contains(cycleErr.Error(), "chain:") {
			t.Fatalf("Error() = %q, expected causal chain in message", cycleErr.Error())
		}
		stats := cx.FlushStats()
		if stats.CycleAborts != 1 {
			t.Fatalf("CycleAborts = %d, want 1", stats.CycleAborts)
		}
	})

	t.Run("custom MaxComputationRuns threshold", func(t *testing.T) {
		var reported []error
		cx := testRoot(RootOptions{
			MaxComputationRuns: 5,
			Report:             func(err error) { reported = append(reported, err) },
		})
		t.Cleanup(cx.Dispose)

		s := NewSignal(cx, 0)
		cx.Effect(func() {
			s.Set(s.Get() + 1)
		})

		if len(reported) != 1 {
			t.Fatalf("reported %d errors, want 1", len(reported))
		}
		var cycleErr *CycleError
		if !errors.As(reported[0], &cycleErr) {
			t.Fatalf("reported[0] = %v, want *CycleError", reported[0])
		}
		if cycleErr.Limit != 5 || cycleErr.Runs != 6 || cycleErr.BudgetExceeded {
			t.Fatalf("cycleErr = %+v, want Limit=5 Runs=6 BudgetExceeded=false", cycleErr)
		}
	})

	t.Run("large non-cyclic fan-out succeeds without false positive", func(t *testing.T) {
		const fanOut = 2500
		var reported []error
		cx := testRoot(RootOptions{
			Report: func(err error) { reported = append(reported, err) },
		})
		t.Cleanup(cx.Dispose)

		src := NewSignal(cx, 0)
		sum := 0
		for range fanOut {
			cx.Effect(func() {
				sum += src.Get()
			})
		}
		sum = 0
		src.Set(1)

		if len(reported) != 0 {
			t.Fatalf("unexpected errors on non-cyclic fan-out: %v", reported)
		}
		if sum != fanOut {
			t.Fatalf("sum = %d, want %d", sum, fanOut)
		}
		stats := cx.FlushStats()
		if stats.CycleAborts != 0 {
			t.Fatalf("CycleAborts = %d, want 0", stats.CycleAborts)
		}
		if stats.LastRuns != fanOut || stats.MaxRuns < fanOut {
			t.Fatalf("FlushStats runs = last:%d max:%d, want >= %d", stats.LastRuns, stats.MaxRuns, fanOut)
		}
		if stats.PeakUserCap < fanOut {
			t.Fatalf("PeakUserCap = %d, want >= %d", stats.PeakUserCap, fanOut)
		}
		if stats.Flushes == 0 || stats.MaxDuration < 0 {
			t.Fatalf("unexpected FlushStats: %+v", stats)
		}
	})

	t.Run("self-settling effect below threshold succeeds", func(t *testing.T) {
		var reported []error
		cx := testRoot(RootOptions{
			MaxComputationRuns: 10,
			Report:             func(err error) { reported = append(reported, err) },
		})
		t.Cleanup(cx.Dispose)

		n := NewSignal(cx, 0)
		cx.Effect(func() {
			if v := n.Get(); v < 5 {
				n.Set(v + 1)
			}
		})
		if len(reported) != 0 {
			t.Fatalf("unexpected errors: %v", reported)
		}
		if got := n.GetUntracked(); got != 5 {
			t.Fatalf("n = %d, want 5", got)
		}
	})
}

// TestFlushQueuePeakMetricsAndLowFrequencyShrink verifies #3802:
// transient bursts grow flush queue capacity and record peak metrics, then
// sustained low-utilization steady-state flushes shrink the backing slice
// without causing steady-state allocation churn.
func TestFlushQueuePeakMetricsAndLowFrequencyShrink(t *testing.T) {
	t.Run("user queue shrinks after sustained low utilization with zero steady-state allocs", func(t *testing.T) {
		// Use NewRoot without CheckCommits so goroutine-ID stack checks do not
		// interfere with steady-state allocation measurement.
		cx := NewRoot(RootOptions{})
		t.Cleanup(cx.Dispose)

		burst := NewSignal(cx, 0)
		burstScope := cx.Child()
		const burstSize = 2500
		for range burstSize {
			burstScope.Effect(func() {
				_ = burst.Get()
			})
		}

		// Trigger one huge flush to spike rt.user capacity past flushQueueShrinkMinCap.
		burst.Set(1)
		burstScope.Dispose()

		afterBurst := cx.FlushStats()
		if afterBurst.PeakUserCap < burstSize || afterBurst.UserCap < burstSize {
			t.Fatalf("expected user queue peak/cap >= %d after burst, got %+v", burstSize, afterBurst)
		}
		peakCap := afterBurst.PeakUserCap

		// Run steady-state single-effect flushes.
		steady := NewSignal(cx, 0)
		hits := 0
		cx.Effect(func() {
			hits += steady.Get()
		})

		// First flushQueueShrinkStreak-1 steady flushes must not shrink prematurely.
		for i := 1; i < flushQueueShrinkStreak-1; i++ {
			steady.Set(i)
		}
		mid := cx.FlushStats()
		if mid.Shrinks != 0 {
			t.Fatalf("shrunk prematurely after %d low flushes: %+v", flushQueueShrinkStreak-2, mid)
		}

		// Complete the low-utilization streak (plus a couple extra flushes).
		for i := flushQueueShrinkStreak - 1; i <= flushQueueShrinkStreak+5; i++ {
			steady.Set(i)
		}
		afterShrink := cx.FlushStats()
		if afterShrink.Shrinks == 0 {
			t.Fatalf("expected queue shrink after sustained low utilization, got %+v", afterShrink)
		}
		if afterShrink.UserCap >= peakCap {
			t.Fatalf("UserCap did not shrink: peak=%d current=%d", peakCap, afterShrink.UserCap)
		}
		if afterShrink.UserCap > flushQueueShrinkMinCap {
			t.Fatalf("UserCap = %d, expected <= %d after shrink", afterShrink.UserCap, flushQueueShrinkMinCap)
		}
		if afterShrink.PeakUserCap != peakCap {
			t.Fatalf("PeakUserCap changed from %d to %d", peakCap, afterShrink.PeakUserCap)
		}

		// Steady-state flushes after shrinking must allocate nothing.
		if !devtools.Enabled {
			v := flushQueueShrinkStreak + 10
			allocs := testing.AllocsPerRun(100, func() {
				v++
				steady.Set(v)
			})
			if allocs != 0 {
				t.Fatalf("steady-state flush allocated %.2f times/run, want 0", allocs)
			}
		}
		if hits == 0 {
			t.Fatal("steady effect never ran")
		}
	})

	t.Run("render queue peak and shrink", func(t *testing.T) {
		cx := NewRoot(RootOptions{})
		t.Cleanup(cx.Dispose)

		burst := NewSignal(cx, 0)
		burstScope := cx.Child()
		const burstSize = 2000
		for range burstSize {
			burstScope.renderEffect(func() {
				_ = burst.Get()
			})
		}

		burst.Set(1)
		burstScope.Dispose()

		afterBurst := cx.FlushStats()
		if afterBurst.PeakRenderCap < burstSize || afterBurst.RenderCap < burstSize {
			t.Fatalf("expected render queue peak/cap >= %d, got %+v", burstSize, afterBurst)
		}

		steady := NewSignal(cx, 0)
		cx.renderEffect(func() {
			_ = steady.Get()
		})
		for i := 1; i <= flushQueueShrinkStreak+2; i++ {
			steady.Set(i)
		}

		afterShrink := cx.FlushStats()
		if afterShrink.RenderCap >= afterBurst.PeakRenderCap {
			t.Fatalf("RenderCap did not shrink: peak=%d current=%d", afterBurst.PeakRenderCap, afterShrink.RenderCap)
		}
		if afterShrink.Shrinks == 0 {
			t.Fatalf("expected render queue shrink count > 0, got %+v", afterShrink)
		}
	})
}

// TestPanicPartialMutationAndCatchRecovery verifies #3803:
// Batching defers flushes rather than rolling back Signal.Set writes on panic.
// When a handler writes signal A and panics before writing signal B, A retains
// its written value, B is unchanged, Catch receives *PanicError and disposes
// Try's scope (running cleanups), surviving graph observers flush and keep
// responding to subsequent events, and reset cleanly remounts Try.
func TestPanicPartialMutationAndCatchRecovery(t *testing.T) {
	t.Run("partial mutation on panic inside Catch", func(t *testing.T) {
		var a, b *Signal[int]
		var caught error
		var reset func()
		var outsideSeen []string
		var tryCleanupRuns int
		var tryEffectRuns int
		var shouldPanic *Signal[bool]

		h := newHost(t, Size{Width: 200, Height: 200}, func(cx *Scope) Node {
			a = NewSignal(cx, 0)
			b = NewSignal(cx, 0)
			shouldPanic = NewSignal(cx, true)

			// Outside observer watches both A and B.
			cx.Effect(func() {
				outsideSeen = append(outsideSeen, fmt.Sprintf("a=%d,b=%d", a.Get(), b.Get()))
			})

			return View{Children: []Node{
				Text{
					TestID:      "status",
					ContentFunc: func() string { return fmt.Sprintf("a=%d,b=%d", a.Get(), b.Get()) },
				},
				View{
					TestID:  "outside-btn",
					Style:   Style{Height: Pt(30)},
					OnPress: func(PressEvent) { b.Set(b.GetUntracked() + 2) },
				},
				Catch{
					Try: func(cx *Scope) Node {
						cx.Cleanup(func() { tryCleanupRuns++ })
						cx.Effect(func() {
							_ = a.Get()
							tryEffectRuns++
						})
						return View{
							TestID: "panic-btn",
							Style:  Style{Height: Pt(30)},
							OnPress: func(PressEvent) {
								cx.Batch(func() {
									a.Set(a.GetUntracked() + 1)
									if shouldPanic.GetUntracked() {
										panic("boom before B")
									}
									b.Set(b.GetUntracked() + 1)
								})
							},
						}
					},
					Fallback: func(cx *Scope, err error, r func()) Node {
						caught = err
						reset = r
						return Text{TestID: "fallback", Content: "recovered"}
					},
				},
			}}
		})
		h.commit()

		if !slices.Equal(outsideSeen, []string{"a=0,b=0"}) {
			t.Fatalf("initial outsideSeen = %v, want [a=0,b=0]", outsideSeen)
		}
		if tryEffectRuns != 1 || tryCleanupRuns != 0 {
			t.Fatalf("initial try state: effectRuns=%d cleanupRuns=%d", tryEffectRuns, tryCleanupRuns)
		}

		// Press the panicking button: writes A=1, panics before writing B.
		h.tree.Dispatch(driver.Event{Kind: driver.EventPress, ID: h.find("panic-btn").id})
		h.commit()

		// 1. Catch received *PanicError and mounted Fallback, with no unhandled error.
		if caught == nil {
			t.Fatal("Catch did not receive panic error")
		}
		var panicErr *PanicError
		if !errors.As(caught, &panicErr) {
			t.Fatalf("caught %T, want *PanicError", caught)
		}
		if panicErr.Value != "boom before B" {
			t.Fatalf("PanicError.Value = %v, want %q", panicErr.Value, "boom before B")
		}
		if len(panicErr.Stack) == 0 {
			t.Fatal("PanicError.Stack is empty")
		}
		if len(h.errs) != 0 {
			t.Fatalf("unexpected unhandled errors: %v", h.errs)
		}
		h.find("fallback")

		// 2. Partial mutation semantics: A kept its written value, B stayed unchanged.
		if a.GetUntracked() != 1 || b.GetUntracked() != 0 {
			t.Fatalf("signals after panic = (a=%d, b=%d), want (1, 0)", a.GetUntracked(), b.GetUntracked())
		}
		if got := h.find("status").text.content; got != "a=1,b=0" {
			t.Fatalf("outside status text = %q, want %q", got, "a=1,b=0")
		}
		if !slices.Equal(outsideSeen, []string{"a=0,b=0", "a=1,b=0"}) {
			t.Fatalf("outsideSeen = %v, want [a=0,b=0 a=1,b=0]", outsideSeen)
		}

		// 3. Try's cleanup ran and Try's scope was disposed.
		if tryCleanupRuns != 1 {
			t.Fatalf("tryCleanupRuns = %d, want 1", tryCleanupRuns)
		}

		// 4. Subsequent events on surviving views continue cleanly, and disposed Try effect does not run.
		h.tree.Dispatch(driver.Event{Kind: driver.EventPress, ID: h.find("outside-btn").id})
		h.commit()
		if a.GetUntracked() != 1 || b.GetUntracked() != 2 {
			t.Fatalf("signals after outside press = (a=%d, b=%d), want (1, 2)", a.GetUntracked(), b.GetUntracked())
		}
		if got := h.find("status").text.content; got != "a=1,b=2" {
			t.Fatalf("outside status text after event = %q, want %q", got, "a=1,b=2")
		}
		if tryEffectRuns != 1 {
			t.Fatalf("disposed Try effect ran again: tryEffectRuns = %d, want 1", tryEffectRuns)
		}

		// 5. Reconcile shared state and reset Catch: Try remounts and normal updates work.
		h.root.Batch(func() {
			a.Set(0)
			b.Set(0)
			shouldPanic.Set(false)
			reset()
		})
		h.commit()
		h.tree.Dispatch(driver.Event{Kind: driver.EventPress, ID: h.find("panic-btn").id})
		h.commit()
		if a.GetUntracked() != 1 || b.GetUntracked() != 1 {
			t.Fatalf("signals after reset press = (a=%d, b=%d), want (1, 1)", a.GetUntracked(), b.GetUntracked())
		}
	})

	t.Run("compute-then-commit avoids partial mutation on panic", func(t *testing.T) {
		var a, b *Signal[int]
		var caught error
		h := newHost(t, Size{Width: 100, Height: 100}, func(cx *Scope) Node {
			a = NewSignal(cx, 10)
			b = NewSignal(cx, 20)
			return Catch{
				Try: func(cx *Scope) Node {
					return View{
						TestID: "btn",
						Style:  Style{Height: Pt(30)},
						OnPress: func(PressEvent) {
							// Validate/compute next state before mutating any signal.
							nextA := a.GetUntracked() + 1
							if nextA > 10 {
								panic("validation failed")
							}
							nextB := b.GetUntracked() + 1
							cx.Batch(func() {
								a.Set(nextA)
								b.Set(nextB)
							})
						},
					}
				},
				Fallback: func(cx *Scope, err error, _ func()) Node {
					caught = err
					return Text{TestID: "fb", Content: "failed"}
				},
			}
		})
		h.commit()

		h.tree.Dispatch(driver.Event{Kind: driver.EventPress, ID: h.find("btn").id})
		h.commit()
		if caught == nil {
			t.Fatal("expected Catch to handle validation panic")
		}
		if a.GetUntracked() != 10 || b.GetUntracked() != 20 {
			t.Fatalf("compute-then-commit mutated signals on panic: a=%d b=%d, want 10, 20", a.GetUntracked(), b.GetUntracked())
		}
	})
}

// BenchmarkFlushSteadyState measures steady-state single-effect reactive flush
// overhead and verifies zero allocations per flush.
func BenchmarkFlushSteadyState(b *testing.B) {
	cx := NewRoot(RootOptions{})
	defer cx.Dispose()

	s := NewSignal(cx, 0)
	sink := 0
	cx.Effect(func() { sink += s.Get() })

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		s.Set(i + 1)
	}
	if sink == 0 && b.N > 0 {
		b.Fatal("unexpected zero sink")
	}
}

// BenchmarkFlushBurstThenSteady verifies that after a large transient burst,
// steady-state flushes reclaim oversized backing queues without allocation churn.
func BenchmarkFlushBurstThenSteady(b *testing.B) {
	cx := NewRoot(RootOptions{})
	defer cx.Dispose()

	burst := NewSignal(cx, 0)
	burstScope := cx.Child()
	for range 2500 {
		burstScope.Effect(func() { _ = burst.Get() })
	}
	burst.Set(1)
	burstScope.Dispose()

	steady := NewSignal(cx, 0)
	sink := 0
	cx.Effect(func() { sink += steady.Get() })

	// Warm past the low-utilization shrink threshold.
	for i := 1; i <= flushQueueShrinkStreak+2; i++ {
		steady.Set(i)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		steady.Set(flushQueueShrinkStreak + 10 + i)
	}
	if sink == 0 && b.N > 0 {
		b.Fatal("unexpected zero sink")
	}
}
