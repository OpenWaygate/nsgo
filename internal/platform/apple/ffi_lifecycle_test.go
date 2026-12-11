//go:build darwin

package apple

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"

	"github.com/nsgo-dev/nsgo/internal/driver"
	"github.com/nsgo-dev/nsgo/internal/platform/objcblock"
)

// TestABIStructLayouts verifies that CoreGraphics and Foundation mirror structs
// match the 64-bit Apple C ABI in size, alignment, field offsets, and live
// Objective-C struct-by-value marshaling across purego.
func TestABIStructLayouts(t *testing.T) {
	checks := []struct {
		name      string
		size      uintptr
		align     uintptr
		wantSize  uintptr
		wantAlign uintptr
	}{
		{"CGPoint", unsafe.Sizeof(CGPoint{}), unsafe.Alignof(CGPoint{}), 16, 8},
		{"CGSize", unsafe.Sizeof(CGSize{}), unsafe.Alignof(CGSize{}), 16, 8},
		{"CGRect", unsafe.Sizeof(CGRect{}), unsafe.Alignof(CGRect{}), 32, 8},
		{"NSRange", unsafe.Sizeof(NSRange{}), unsafe.Alignof(NSRange{}), 16, 8},
		{"cfRange", unsafe.Sizeof(cfRange{}), unsafe.Alignof(cfRange{}), 16, 8},
	}
	for _, c := range checks {
		if c.size != c.wantSize || c.align != c.wantAlign {
			t.Errorf("%s: size=%d align=%d, want size=%d align=%d", c.name, c.size, c.align, c.wantSize, c.wantAlign)
		}
	}

	offsets := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"CGPoint.X", unsafe.Offsetof(CGPoint{}.X), 0},
		{"CGPoint.Y", unsafe.Offsetof(CGPoint{}.Y), 8},
		{"CGSize.Width", unsafe.Offsetof(CGSize{}.Width), 0},
		{"CGSize.Height", unsafe.Offsetof(CGSize{}.Height), 8},
		{"CGRect.Origin", unsafe.Offsetof(CGRect{}.Origin), 0},
		{"CGRect.Size", unsafe.Offsetof(CGRect{}.Size), 16},
		{"NSRange.Location", unsafe.Offsetof(NSRange{}.Location), 0},
		{"NSRange.Length", unsafe.Offsetof(NSRange{}.Length), 8},
		{"cfRange.Location", unsafe.Offsetof(cfRange{}.Location), 0},
		{"cfRange.Length", unsafe.Offsetof(cfRange{}.Length), 8},
	}
	for _, o := range offsets {
		if o.got != o.want {
			t.Errorf("offsetof(%s) = %d, want %d", o.name, o.got, o.want)
		}
	}

	// Verify BoundsRect conversion preserves all four coordinates.
	gotRect := BoundsRect(driver.Bounds{
		Origin: driver.Point{X: 12.5, Y: 24.25},
		Size:   driver.Size{Width: 320.5, Height: 180.75},
	})
	wantRect := Rect(12.5, 24.25, 320.5, 180.75)
	if gotRect != wantRect {
		t.Fatalf("BoundsRect = %+v, want %+v", gotRect, wantRect)
	}

	// Exercise live Objective-C struct-by-value argument and return marshaling
	// across purego using NSValue/NSString in Foundation.
	WithPool(func() {
		load("/System/Library/Frameworks/Foundation.framework/Foundation")
		wantRange := NSRange{Location: 7, Length: 4}
		val := objc.Send[objc.ID](objc.ID(Class("NSValue")), Sel("valueWithRange:"), wantRange)
		if val == 0 {
			t.Fatal("NSValue valueWithRange: returned nil")
		}
		roundTrip := objc.Send[NSRange](val, Sel("rangeValue"))
		if roundTrip != wantRange {
			t.Fatalf("NSValue rangeValue = %+v, want %+v", roundTrip, wantRange)
		}

		haystack := NSString("hello, nsgo ffi")
		needle := NSString("nsgo")
		found := objc.Send[NSRange](haystack, Sel("rangeOfString:"), needle)
		if found != wantRange {
			t.Fatalf("NSString rangeOfString: = %+v, want %+v", found, wantRange)
		}
	})
}

// TestPoolOSThreadAffinityUnderChurn verifies that WithPool locks the calling
// goroutine to a single OS thread across objc_autoreleasePoolPush and
// objc_autoreleasePoolPop even under heavy scheduler preemption, channel hops,
// nested pools, and panic recovery.
func TestPoolOSThreadAffinityUnderChurn(t *testing.T) {
	libSys := load("/usr/lib/libSystem.B.dylib")
	symPthreadSelf := symbol(libSys, "pthread_self")
	pthreadSelf := func() uintptr {
		r, _, _ := purego.SyscallN(symPthreadSelf)
		return r
	}

	prevGC := debug.SetGCPercent(10)
	defer debug.SetGCPercent(prevGC)

	const (
		workers    = 8
		iterations = 48
	)
	var wg sync.WaitGroup
	var mismatch atomic.Int64

	for w := range workers {
		wg.Go(func() {
			for i := range iterations {
				WithPool(func() {
					startTID := pthreadSelf()
					if startTID == 0 {
						mismatch.Add(1)
						return
					}
					// Allocate autoreleased Foundation objects while forcing
					// goroutine scheduling churn and nested pools.
					s := NSString(fmt.Sprintf("pool-worker-%d-iter-%d", w, i))
					runtime.Gosched()

					// Channel round-trip forces this goroutine to park and resume;
					// because WithPool holds runtime.LockOSThread, it must wake on
					// the exact same OS thread before poolPop runs.
					ack := make(chan struct{})
					go func() { close(ack) }()
					<-ack

					WithPool(func() {
						nestedTID := pthreadSelf()
						if nestedTID != startTID {
							mismatch.Add(1)
						}
						_ = NSString("nested-autorelease")
					})

					if got := GoString(s); !strings.HasPrefix(got, "pool-worker-") {
						t.Errorf("worker %d iter %d: GoString corrupted = %q", w, i, got)
					}
					if endTID := pthreadSelf(); endTID != startTID {
						mismatch.Add(1)
					}
				})
			}
		})
	}
	wg.Wait()
	if n := mismatch.Load(); n != 0 {
		t.Fatalf("WithPool migrated OS threads %d times across push/pop", n)
	}

	// Verify panic inside WithPool still pops the pool and unlocks the OS thread cleanly.
	var panicTIDBefore, panicTIDDefer uintptr
	recovered := false
	func() {
		defer func() {
			if r := recover(); r == "expected-pool-panic" {
				recovered = true
			}
		}()
		WithPool(func() {
			panicTIDBefore = pthreadSelf()
			defer func() {
				panicTIDDefer = pthreadSelf()
			}()
			_ = NSString("before-panic")
			panic("expected-pool-panic")
		})
	}()
	if !recovered {
		t.Fatal("expected panic inside WithPool to propagate after cleanup")
	}
	if panicTIDBefore == 0 || panicTIDBefore != panicTIDDefer {
		t.Fatalf("WithPool panic unwind changed OS thread: before=%#x defer=%#x", panicTIDBefore, panicTIDDefer)
	}
}

// TestFFIStringLifetimeUnderAggressiveGC stresses CFString/NSString/GoString
// KeepAlive and retain/release ownership under aggressive concurrent garbage
// collection.
func TestFFIStringLifetimeUnderAggressiveGC(t *testing.T) {
	prevGC := debug.SetGCPercent(1)
	defer debug.SetGCPercent(prevGC)

	const (
		workers    = 8
		iterations = 128
	)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			for i := range iterations {
				// Heap-allocate a fresh non-constant string every iteration so
				// KeepAlive in CFString is exercised against live GC sweeps.
				var input string
				switch i % 4 {
				case 0:
					input = ""
				case 1:
					input = fmt.Sprintf("ascii-worker-%d-iter-%d", w, i)
				case 2:
					input = fmt.Sprintf("utf8-日本語-🚀-%d-%d", w, i)
				case 3:
					input = strings.Repeat(fmt.Sprintf("%d:", (w+i)%10), 256)
				}

				ref := CFString(input)
				if ref == 0 {
					t.Errorf("CFString returned 0 for worker %d iter %d", w, i)
					return
				}
				retained := Retain(ref)
				Release(ref)

				if i%32 == 0 {
					runtime.GC()
				}

				got := GoString(objc.ID(retained))
				Release(retained)
				if got != input {
					t.Errorf("CFString/GoString round-trip mismatch: got len=%d want len=%d", len(got), len(input))
					return
				}

				WithPool(func() {
					opt := OptionalNSString(input)
					if input == "" {
						if opt != 0 {
							t.Errorf("OptionalNSString(\"\") = %#x, want 0", opt)
						}
						return
					}
					if gotOpt := GoString(opt); gotOpt != input {
						t.Errorf("OptionalNSString round-trip mismatch: got %q want %q", gotOpt, input)
					}
				})
			}
		})
	}
	wg.Wait()
}

// TestFFIObjCBlockCallbackLifecycleUnderGC verifies concurrent Foundation
// invocation of objcblock callbacks inside WithPool under aggressive GC.
func TestFFIObjCBlockCallbackLifecycleUnderGC(t *testing.T) {
	load("/System/Library/Frameworks/Foundation.framework/Foundation")

	prevGC := debug.SetGCPercent(2)
	defer debug.SetGCPercent(prevGC)

	const (
		workers    = 6
		iterations = 32
	)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			for i := range iterations {
				WithPool(func() {
					text := NSString("alpha\nbeta\ngamma\n")
					var seen []string
					block := objcblock.New(func(_ objc.Block, line objc.ID, stop *bool) {
						seen = append(seen, GoString(line))
						if len(seen) == 2 {
							*stop = true
						}
					})
					defer block.Release()

					if i%8 == 0 {
						runtime.GC()
					}
					text.Send(Sel("enumerateLinesUsingBlock:"), block)

					if len(seen) != 2 || seen[0] != "alpha" || seen[1] != "beta" {
						t.Errorf("worker %d iter %d: enumerated %v, want [alpha beta]", w, i, seen)
					}
				})
			}
		})
	}
	wg.Wait()
}
