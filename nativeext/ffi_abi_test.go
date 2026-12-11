//go:build (darwin && !ios) || (linux && !android && (amd64 || arm64)) || (windows && (amd64 || arm64))

package nativeext

import (
	"context"
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"
)

// TestFFIABIStructSizesAlignmentsAndZeroPadding verifies every C ABI mirror
// struct's exact size, alignment, and field offsets on 64-bit desktop targets,
// matching include/nsgo_nativeext.h with zero implicit padding.
func TestFFIABIStructSizesAlignmentsAndZeroPadding(t *testing.T) {
	structs := []struct {
		name      string
		size      uintptr
		align     uintptr
		wantSize  uintptr
		wantAlign uintptr
	}{
		{"nsgo_nativeext_bytes_v1", unsafe.Sizeof(cBytesV1{}), unsafe.Alignof(cBytesV1{}), 16, 8},
		{"nsgo_nativeext_buffer_v1", unsafe.Sizeof(cBufferV1{}), unsafe.Alignof(cBufferV1{}), 24, 8},
		{"nsgo_nativeext_handshake_v1", unsafe.Sizeof(cHandshakeV1{}), unsafe.Alignof(cHandshakeV1{}), 24, 8},
		{"nsgo_nativeext_host_v1", unsafe.Sizeof(cHostV1{}), unsafe.Alignof(cHostV1{}), 80, 8},
		{"nsgo_nativeext_invoke_v1", unsafe.Sizeof(cInvokeV1{}), unsafe.Alignof(cInvokeV1{}), 96, 8},
		{"nsgo_nativeext_descriptor_v1", unsafe.Sizeof(cDescriptorV1{}), unsafe.Alignof(cDescriptorV1{}), 120, 8},
	}
	for _, s := range structs {
		if s.size != s.wantSize || s.align != s.wantAlign {
			t.Errorf("%s: size=%d align=%d, want size=%d align=%d", s.name, s.size, s.align, s.wantSize, s.wantAlign)
		}
	}

	// Verify exact field offsets with zero implicit padding across every struct.
	offsets := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		// cBytesV1 (16 bytes)
		{"cBytesV1.ptr", unsafe.Offsetof(cBytesV1{}.ptr), 0},
		{"cBytesV1.len", unsafe.Offsetof(cBytesV1{}.len), 8},
		// cBufferV1 (24 bytes)
		{"cBufferV1.ptr", unsafe.Offsetof(cBufferV1{}.ptr), 0},
		{"cBufferV1.cap", unsafe.Offsetof(cBufferV1{}.cap), 8},
		{"cBufferV1.len", unsafe.Offsetof(cBufferV1{}.len), 16},
		// cHandshakeV1 (24 bytes)
		{"cHandshakeV1.structSize", unsafe.Offsetof(cHandshakeV1{}.structSize), 0},
		{"cHandshakeV1.hostABIMajor", unsafe.Offsetof(cHandshakeV1{}.hostABIMajor), 4},
		{"cHandshakeV1.hostABIMinor", unsafe.Offsetof(cHandshakeV1{}.hostABIMinor), 8},
		{"cHandshakeV1.reserved", unsafe.Offsetof(cHandshakeV1{}.reserved), 12},
		{"cHandshakeV1.hostCapabilities", unsafe.Offsetof(cHandshakeV1{}.hostCapabilities), 16},
		// cHostV1 (80 bytes)
		{"cHostV1.structSize", unsafe.Offsetof(cHostV1{}.structSize), 0},
		{"cHostV1.abiMajor", unsafe.Offsetof(cHostV1{}.abiMajor), 4},
		{"cHostV1.abiMinor", unsafe.Offsetof(cHostV1{}.abiMinor), 8},
		{"cHostV1.reserved", unsafe.Offsetof(cHostV1{}.reserved), 12},
		{"cHostV1.grantedCapabilities", unsafe.Offsetof(cHostV1{}.grantedCapabilities), 16},
		{"cHostV1.hostHandle", unsafe.Offsetof(cHostV1{}.hostHandle), 24},
		{"cHostV1.fnLog", unsafe.Offsetof(cHostV1{}.fnLog), 32},
		{"cHostV1.fnPostEngine", unsafe.Offsetof(cHostV1{}.fnPostEngine), 40},
		{"cHostV1.fnCancelTask", unsafe.Offsetof(cHostV1{}.fnCancelTask), 48},
		{"cHostV1.fnInvokeHost", unsafe.Offsetof(cHostV1{}.fnInvokeHost), 56},
		{"cHostV1.fnCreateResource", unsafe.Offsetof(cHostV1{}.fnCreateResource), 64},
		{"cHostV1.fnReleaseHandle", unsafe.Offsetof(cHostV1{}.fnReleaseHandle), 72},
		// cInvokeV1 (96 bytes)
		{"cInvokeV1.structSize", unsafe.Offsetof(cInvokeV1{}.structSize), 0},
		{"cInvokeV1.flags", unsafe.Offsetof(cInvokeV1{}.flags), 4},
		{"cInvokeV1.service", unsafe.Offsetof(cInvokeV1{}.service), 8},
		{"cInvokeV1.method", unsafe.Offsetof(cInvokeV1{}.method), 24},
		{"cInvokeV1.payload", unsafe.Offsetof(cInvokeV1{}.payload), 40},
		{"cInvokeV1.callback", unsafe.Offsetof(cInvokeV1{}.callback), 56},
		{"cInvokeV1.release", unsafe.Offsetof(cInvokeV1{}.release), 64},
		{"cInvokeV1.userData", unsafe.Offsetof(cInvokeV1{}.userData), 72},
		{"cInvokeV1.outHandle", unsafe.Offsetof(cInvokeV1{}.outHandle), 80},
		{"cInvokeV1.output", unsafe.Offsetof(cInvokeV1{}.output), 88},
		// cDescriptorV1 (120 bytes)
		{"cDescriptorV1.structSize", unsafe.Offsetof(cDescriptorV1{}.structSize), 0},
		{"cDescriptorV1.abiMajor", unsafe.Offsetof(cDescriptorV1{}.abiMajor), 4},
		{"cDescriptorV1.abiMinor", unsafe.Offsetof(cDescriptorV1{}.abiMinor), 8},
		{"cDescriptorV1.flags", unsafe.Offsetof(cDescriptorV1{}.flags), 12},
		{"cDescriptorV1.requiredCapabilities", unsafe.Offsetof(cDescriptorV1{}.requiredCapabilities), 16},
		{"cDescriptorV1.optionalCapabilities", unsafe.Offsetof(cDescriptorV1{}.optionalCapabilities), 24},
		{"cDescriptorV1.id", unsafe.Offsetof(cDescriptorV1{}.id), 32},
		{"cDescriptorV1.name", unsafe.Offsetof(cDescriptorV1{}.name), 48},
		{"cDescriptorV1.version", unsafe.Offsetof(cDescriptorV1{}.version), 64},
		{"cDescriptorV1.fnInitialize", unsafe.Offsetof(cDescriptorV1{}.fnInitialize), 80},
		{"cDescriptorV1.fnActivate", unsafe.Offsetof(cDescriptorV1{}.fnActivate), 88},
		{"cDescriptorV1.fnDeactivate", unsafe.Offsetof(cDescriptorV1{}.fnDeactivate), 96},
		{"cDescriptorV1.fnDestroy", unsafe.Offsetof(cDescriptorV1{}.fnDestroy), 104},
		{"cDescriptorV1.fnInvoke", unsafe.Offsetof(cDescriptorV1{}.fnInvoke), 112},
	}
	for _, o := range offsets {
		if o.got != o.want {
			t.Errorf("offsetof(%s) = %d, want %d", o.name, o.got, o.want)
		}
	}

	// Verify embedded C header documents matching struct sizes and ABI constants.
	hdr := CHeader()
	for _, snippet := range []string{
		"#define NSGO_NATIVEEXT_ABI_MAJOR 1u",
		"#define NSGO_NATIVEEXT_ABI_MINOR 0u",
		"NSGO_NATIVEEXT_ERR_TIMEOUT          = 14",
		"Size: 16 bytes.",
		"Size: 24 bytes.",
		"Size: 80 bytes.",
		"Size: 96 bytes.",
		"Size: 120 bytes.",
	} {
		if !strings.Contains(hdr, snippet) {
			t.Errorf("embedded C header missing expected ABI contract line %q", snippet)
		}
	}
}

// TestFFIStaticCallbackTableStabilityAndPanicRecovery verifies that nativeext
// allocates one immutable process-wide set of six static trampolines, rejects
// invalid/stale handles deterministically across every trampoline, and converts
// panics at the FFI boundary into StatusInternal.
func TestFFIStaticCallbackTableStabilityAndPanicRecovery(t *testing.T) {
	ensureTrampolines()
	want := [6]uintptr{cbLog, cbPostEngine, cbCancelTask, cbInvokeHost, cbCreateRes, cbReleaseHandle}
	seen := make(map[uintptr]int, len(want))
	for i, fn := range want {
		if fn == 0 {
			t.Fatalf("trampoline[%d] is 0", i)
		}
		if prev, dup := seen[fn]; dup {
			t.Fatalf("trampoline[%d] duplicates trampoline[%d] (%#x)", i, prev, fn)
		}
		seen[fn] = i
	}

	// Concurrent ensureTrampolines calls must preserve exact pointer identity.
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 64 {
				ensureTrampolines()
				got := [6]uintptr{cbLog, cbPostEngine, cbCancelTask, cbInvokeHost, cbCreateRes, cbReleaseHandle}
				if got != want {
					t.Errorf("trampoline table changed: got %v, want %v", got, want)
					return
				}
			}
		})
	}
	wg.Wait()

	// Invoking every static trampoline with InvalidHandle or an unregistered
	// handle must deterministically return StatusInvalidHandle.
	stale := allocGlobalHandle()
	for _, h := range []Handle{InvalidHandle, stale} {
		if st := Status(int32(callNative(cbLog, uintptr(h), uintptr(LogInfo), 0, 0))); st != StatusInvalidHandle {
			t.Errorf("cbLog(handle=%d) = %s, want %s", h, st, StatusInvalidHandle)
		}
		if st := Status(int32(callNative(cbPostEngine, uintptr(h), 0, 0, 0))); st != StatusInvalidHandle {
			t.Errorf("cbPostEngine(handle=%d) = %s, want %s", h, st, StatusInvalidHandle)
		}
		if st := Status(int32(callNative(cbCancelTask, uintptr(h), 1))); st != StatusInvalidHandle {
			t.Errorf("cbCancelTask(handle=%d) = %s, want %s", h, st, StatusInvalidHandle)
		}
		if st := Status(int32(callNative(cbInvokeHost, uintptr(h), 0))); st != StatusInvalidHandle {
			t.Errorf("cbInvokeHost(handle=%d) = %s, want %s", h, st, StatusInvalidHandle)
		}
		if st := Status(int32(callNative(cbCreateRes, uintptr(h), 1, 0, 0, 0))); st != StatusInvalidHandle {
			t.Errorf("cbCreateRes(handle=%d) = %s, want %s", h, st, StatusInvalidHandle)
		}
		if st := Status(int32(callNative(cbReleaseHandle, uintptr(h), 1))); st != StatusInvalidHandle {
			t.Errorf("cbReleaseHandle(handle=%d) = %s, want %s", h, st, StatusInvalidHandle)
		}
	}

	// Verify panic recovery at the C-to-Go callback boundary maps to StatusInternal.
	var ret uintptr
	func() {
		defer recoverCallbackStatus(&ret)
		panic("simulated callback panic")
	}()
	if Status(int32(ret)) != StatusInternal {
		t.Fatalf("recoverCallbackStatus = %s, want %s", Status(int32(ret)), StatusInternal)
	}
}

// TestFFIPinnedBufferOwnershipUnderGCStress exercises runtime.Pinner byte
// pinning, foreign byte copying, and caller-owned output buffer retries under
// aggressive concurrent garbage collection.
func TestFFIPinnedBufferOwnershipUnderGCStress(t *testing.T) {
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
				payload := []byte(fmt.Sprintf("worker-%d-iter-%d-%s", w, i, strings.Repeat("Z", i%64)))

				var pinner runtime.Pinner
				ptr, n := pinBytes(&pinner, payload)
				if i%16 == 0 {
					runtime.GC()
				}

				copied := copyForeignBytes(ptr, n)
				if string(copied) != string(payload) {
					pinner.Unpin()
					t.Errorf("copyForeignBytes mismatch: got %q want %q", copied, payload)
					return
				}

				// Mutating the copied Go slice must never alias the pinned source.
				if len(copied) > 0 {
					copied[0] ^= 0xff
					if copied[0] == payload[0] {
						pinner.Unpin()
						t.Errorf("copyForeignBytes aliased foreign memory")
						return
					}
				}

				// Undersized output buffer reports StatusBufferTooSmall and exact required length.
				smallStorage := make([]byte, 4)
				smallPtr, smallCap := pinBytes(&pinner, smallStorage)
				smallBuf := cBufferV1{ptr: smallPtr, cap: smallCap}
				pinner.Pin(&smallBuf)
				if st := writeOutputBuffer(uintptr(unsafe.Pointer(&smallBuf)), payload); st != StatusBufferTooSmall {
					pinner.Unpin()
					t.Errorf("writeOutputBuffer(small) = %s, want %s", st, StatusBufferTooSmall)
					return
				}
				if smallBuf.len != uint64(len(payload)) {
					pinner.Unpin()
					t.Errorf("writeOutputBuffer(small) required len = %d, want %d", smallBuf.len, len(payload))
					return
				}

				// Exact-fit output buffer succeeds and copies all bytes cleanly.
				fitStorage := make([]byte, len(payload))
				fitPtr, fitCap := pinBytes(&pinner, fitStorage)
				fitBuf := cBufferV1{ptr: fitPtr, cap: fitCap}
				pinner.Pin(&fitBuf)
				if st := writeOutputBuffer(uintptr(unsafe.Pointer(&fitBuf)), payload); st != StatusOK {
					pinner.Unpin()
					t.Errorf("writeOutputBuffer(fit) = %s, want %s", st, StatusOK)
					return
				}
				if fitBuf.len != uint64(len(payload)) || string(fitStorage) != string(payload) {
					pinner.Unpin()
					t.Errorf("writeOutputBuffer(fit) mismatch: len=%d data=%q", fitBuf.len, fitStorage)
					return
				}
				pinner.Unpin()
			}
		})
	}
	wg.Wait()
}

// TestFFICallbackLifetimeAndCrossThreadStress exercises a live compiled C
// extension across buffer-growth retries, background pthread post_engine and
// async invoke_host calls, resource handle create/release cycles, aggressive
// concurrent GC, and post-close stale handle invalidation.
func TestFFICallbackLifetimeAndCrossThreadStress(t *testing.T) {
	libPath, sha := buildFixtureLibrary(t)
	sched := &manualScheduler{}
	var (
		logCount       atomic.Int64
		engineCalls    atomic.Int64
		threadSafeCall atomic.Int64
	)

	host := NewHost(nil, HostOptions{
		Scheduler: sched,
		Log: func(_ string, _ LogLevel, _ string) {
			logCount.Add(1)
		},
	})
	defer host.Close()

	if err := host.RegisterService("test.engine", "echo", ServiceOptions{ThreadSafe: false}, func(_ *ServiceContext, req ServiceRequest) ([]byte, error) {
		engineCalls.Add(1)
		return req.Payload, nil
	}); err != nil {
		t.Fatalf("RegisterService(test.engine): %v", err)
	}
	if err := host.RegisterService("test.concurrent", "ping", ServiceOptions{ThreadSafe: true}, func(_ *ServiceContext, req ServiceRequest) ([]byte, error) {
		threadSafeCall.Add(1)
		return req.Payload, nil
	}); err != nil {
		t.Fatalf("RegisterService(test.concurrent): %v", err)
	}

	mp := writeTestManifest(t, libPath, sha, DefaultEntrySymbol, string(UnloadResident), 1, 0, []string{
		"log", "engine_post", "host_service", "resources",
	})
	ext, err := host.LoadManifest(context.Background(), mp, LoadOptions{})
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	if err := ext.Initialize([]byte("mode=ffi-stress")); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if err := ext.Activate(); err != nil {
		t.Fatalf("Activate: %v", err)
	}

	prevGC := debug.SetGCPercent(5)
	defer debug.SetGCPercent(prevGC)

	// Run concurrent Go-side GC and metadata inspection alongside engine-side
	// cross-thread C extension calls to catch any pinning, locking, or race issues.
	stopChurn := make(chan struct{})
	var churnWG sync.WaitGroup
	churnWG.Add(2)
	go func() {
		defer churnWG.Done()
		for {
			select {
			case <-stopChurn:
				return
			default:
				runtime.GC()
				runtime.Gosched()
			}
		}
	}()
	go func() {
		defer churnWG.Done()
		for {
			select {
			case <-stopChurn:
				return
			default:
				_ = ext.Status()
				_ = host.ResidentMetrics()
				runtime.Gosched()
			}
		}
	}()

	const cycles = 24
	for i := range cycles {
		// 1. Buffer-too-small automatic reallocation across FFI.
		big, err := ext.Invoke("big_response", nil)
		if err != nil || len(big) != 10000 || big[0] != 'X' || big[9999] != 'X' {
			close(stopChurn)
			churnWG.Wait()
			t.Fatalf("cycle %d big_response: len=%d err=%v", i, len(big), err)
		}

		// 2. Background C pthread calling host->log, host->post_engine, and ThreadSafe host service.
		if _, err := ext.Invoke("bg_post", nil); err != nil {
			close(stopChurn)
			churnWG.Wait()
			t.Fatalf("cycle %d bg_post: %v", i, err)
		}

		// 3. Background C pthread invoking an engine-bound service asynchronously.
		if _, err := ext.Invoke("bg_invoke_async", nil); err != nil {
			close(stopChurn)
			churnWG.Wait()
			t.Fatalf("cycle %d bg_invoke_async: %v", i, err)
		}

		// 4. Post a task and cancel it before draining, plus create/release a resource handle.
		tidBytes, err := ext.Invoke("post_task", nil)
		if err != nil {
			close(stopChurn)
			churnWG.Wait()
			t.Fatalf("cycle %d post_task: %v", i, err)
		}
		if _, err := ext.Invoke("cancel_task", tidBytes); err != nil {
			close(stopChurn)
			churnWG.Wait()
			t.Fatalf("cycle %d cancel_task: %v", i, err)
		}
		handleBytes, err := ext.Invoke("create_resource", nil)
		if err != nil {
			close(stopChurn)
			churnWG.Wait()
			t.Fatalf("cycle %d create_resource: %v", i, err)
		}
		if _, err := ext.Invoke("release_handle", handleBytes); err != nil {
			close(stopChurn)
			churnWG.Wait()
			t.Fatalf("cycle %d release_handle: %v", i, err)
		}

		// Drain engine-scheduled tasks from bg_post and bg_invoke_async.
		sched.Drain()
	}

	close(stopChurn)
	churnWG.Wait()
	sched.Drain()

	if got := engineCalls.Load(); got < cycles {
		t.Fatalf("engine-bound async calls = %d, want at least %d", got, cycles)
	}
	if got := threadSafeCall.Load(); got < cycles {
		t.Fatalf("thread-safe background calls = %d, want at least %d", got, cycles)
	}
	if got := logCount.Load(); got < cycles {
		t.Fatalf("cross-thread log calls = %d, want at least %d", got, cycles)
	}

	// Capture fixture slot and resident library handle before closing, verifying
	// stale native calls against the resident host_handle deterministically fail
	// with StatusInvalidHandle.
	slot := uint64(ext.instance)
	lib := ext.lib
	staleFn, err := lookupSymbol(lib, "nsgo_test_stale_host_call")
	if err != nil {
		t.Fatalf("lookupSymbol(nsgo_test_stale_host_call): %v", err)
	}

	if err := ext.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if sched.Pending() != 0 {
		t.Fatalf("scheduler still has %d pending tasks after Close", sched.Pending())
	}

	var postStatus int32
	logStatus := Status(int32(callNative(staleFn, uintptr(slot), uintptr(unsafe.Pointer(&postStatus)))))
	runtime.KeepAlive(&postStatus)
	if logStatus != StatusInvalidHandle || Status(postStatus) != StatusInvalidHandle {
		t.Fatalf("stale host calls after Close = (log=%s, post=%s), want (%s, %s)", logStatus, Status(postStatus), StatusInvalidHandle, StatusInvalidHandle)
	}
}
