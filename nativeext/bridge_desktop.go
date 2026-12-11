//go:build (darwin && !ios) || (linux && !android && (amd64 || arm64)) || (windows && (amd64 || arm64))

package nativeext

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

const (
	initialInvokeBufSize = 4096
	maxInvokeBufSize     = 16 << 20 // 16 MiB cap on automatic retry growth
)

// C ABI mirror structs matching include/nsgo_nativeext.h byte-for-byte.

type cBytesV1 struct {
	ptr uintptr
	len uint64
}

type cBufferV1 struct {
	ptr uintptr
	cap uint64
	len uint64
}

type cInvokeV1 struct {
	structSize uint32
	flags      uint32
	service    cBytesV1
	method     cBytesV1
	payload    cBytesV1
	callback   uintptr
	release    uintptr
	userData   uintptr
	outHandle  uint64
	output     uintptr // *cBufferV1
}

type cHandshakeV1 struct {
	structSize       uint32
	hostABIMajor     uint32
	hostABIMinor     uint32
	reserved         uint32
	hostCapabilities uint64
}

type cHostV1 struct {
	structSize          uint32
	abiMajor            uint32
	abiMinor            uint32
	reserved            uint32
	grantedCapabilities uint64
	hostHandle          uint64
	fnLog               uintptr
	fnPostEngine        uintptr
	fnCancelTask        uintptr
	fnInvokeHost        uintptr
	fnCreateResource    uintptr
	fnReleaseHandle     uintptr
}

type cDescriptorV1 struct {
	structSize           uint32
	abiMajor             uint32
	abiMinor             uint32
	flags                uint32
	requiredCapabilities uint64
	optionalCapabilities uint64
	id                   cBytesV1
	name                 cBytesV1
	version              cBytesV1
	fnInitialize         uintptr
	fnActivate           uintptr
	fnDeactivate         uintptr
	fnDestroy            uintptr
	fnInvoke             uintptr
}

const (
	flagSafeUnload uint32 = 1 << 0

	invokeFlagDefault uint32 = 0
	invokeFlagAsync   uint32 = 1 << 0
)

type nativeExtensionState struct {
	cHost  cHostV1
	pinner runtime.Pinner
}

// Process-wide handle table and static callback trampolines.
// Using one fixed set of static trampolines avoids exhausting purego/syscall
// callback slots and ensures stale calls from resident modules always hit a
// valid Go trampoline that safely rejects invalidated handles.
var (
	nextGlobalHandle atomic.Uint64

	extTableMu sync.RWMutex
	extTable   = make(map[Handle]*Extension)

	trampolinesOnce sync.Once
	cbLog           uintptr
	cbPostEngine    uintptr
	cbCancelTask    uintptr
	cbInvokeHost    uintptr
	cbCreateRes     uintptr
	cbReleaseHandle uintptr
)

func allocGlobalHandle() Handle {
	return Handle(nextGlobalHandle.Add(1))
}

func registerExtensionHandle(ext *Extension) Handle {
	h := allocGlobalHandle()
	extTableMu.Lock()
	extTable[h] = ext
	extTableMu.Unlock()
	return h
}

func unregisterExtensionHandle(h Handle) {
	if !h.Valid() {
		return
	}
	extTableMu.Lock()
	delete(extTable, h)
	extTableMu.Unlock()
}

func lookupExtensionHandle(h Handle) *Extension {
	if !h.Valid() {
		return nil
	}
	extTableMu.RLock()
	ext := extTable[h]
	extTableMu.RUnlock()
	return ext
}

func ensureTrampolines() {
	trampolinesOnce.Do(func() {
		cbLog = newNativeCallback(func(hostHandle, level, msgPtr, msgLen uintptr) (ret uintptr) {
			defer recoverCallbackStatus(&ret)
			return uintptr(handleHostLog(Handle(hostHandle), LogLevel(level), msgPtr, uint64(msgLen)))
		})
		cbPostEngine = newNativeCallback(func(hostHandle, taskFn, userData, outTaskID uintptr) (ret uintptr) {
			defer recoverCallbackStatus(&ret)
			return uintptr(handleHostPostEngine(Handle(hostHandle), taskFn, userData, outTaskID))
		})
		cbCancelTask = newNativeCallback(func(hostHandle, taskID uintptr) (ret uintptr) {
			defer recoverCallbackStatus(&ret)
			return uintptr(handleHostCancelTask(Handle(hostHandle), uint64(taskID)))
		})
		cbInvokeHost = newNativeCallback(func(hostHandle, reqPtr uintptr) (ret uintptr) {
			defer recoverCallbackStatus(&ret)
			return uintptr(handleHostInvoke(Handle(hostHandle), reqPtr))
		})
		cbCreateRes = newNativeCallback(func(hostHandle, kind, releaseFn, userData, outHandle uintptr) (ret uintptr) {
			defer recoverCallbackStatus(&ret)
			return uintptr(handleHostCreateResource(Handle(hostHandle), uint32(kind), releaseFn, userData, outHandle))
		})
		cbReleaseHandle = newNativeCallback(func(hostHandle, resHandle uintptr) (ret uintptr) {
			defer recoverCallbackStatus(&ret)
			return uintptr(handleHostReleaseHandle(Handle(hostHandle), Handle(resHandle)))
		})
	})
}

func recoverCallbackStatus(ret *uintptr) {
	if r := recover(); r != nil {
		*ret = uintptr(StatusInternal)
	}
}

// foreignPtr converts a C pointer received as uintptr into unsafe.Pointer.
// The memory belongs to the C caller and is never moved by Go's GC.
func foreignPtr(p uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&p))
}

func copyForeignBytes(ptr uintptr, n uint64) []byte {
	if ptr == 0 || n == 0 {
		return nil
	}
	n = min(n, maxInvokeBufSize)
	src := unsafe.Slice((*byte)(foreignPtr(ptr)), int(n))
	out := make([]byte, int(n))
	copy(out, src)
	return out
}

func copyForeignString(b cBytesV1) string {
	if b.ptr == 0 || b.len == 0 {
		return ""
	}
	return string(copyForeignBytes(b.ptr, b.len))
}

func pinBytes(p *runtime.Pinner, b []byte) (uintptr, uint64) {
	if len(b) == 0 {
		return 0, 0
	}
	data := unsafe.SliceData(b)
	p.Pin(data)
	return uintptr(unsafe.Pointer(data)), uint64(len(b))
}

func writeOutputBuffer(bufPtr uintptr, data []byte) Status {
	if bufPtr == 0 {
		return StatusOK
	}
	buf := (*cBufferV1)(foreignPtr(bufPtr))
	need := uint64(len(data))
	if need == 0 {
		buf.len = 0
		return StatusOK
	}
	if buf.ptr == 0 || buf.cap < need {
		buf.len = need
		return StatusBufferTooSmall
	}
	dst := unsafe.Slice((*byte)(foreignPtr(buf.ptr)), int(buf.cap))
	copy(dst, data)
	buf.len = need
	return StatusOK
}

// runOnEngineCall locks the calling OS thread and records its thread ID while
// calling into native extension code so synchronous re-entrant C->Go host calls
// are recognized as running on the engine goroutine and do not deadlock.
func (h *Host) runOnEngineCall(fn func()) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	tid := currentThreadID()
	prev := h.engineTID.Swap(tid)
	defer h.engineTID.Store(prev)

	h.engineCallDepth.Add(1)
	defer h.engineCallDepth.Add(-1)

	fn()
}

func (h *Host) onEngineThread() bool {
	active := h.engineTID.Load()
	return active != 0 && active == currentThreadID()
}

func (h *Host) loadNative(ctx context.Context, spec loadSpec) (*Extension, error) {
	staged, err := h.stageAndVerify(ctx, spec)
	if err != nil {
		return nil, err
	}
	lib, err := openLibrary(staged.stagedPath)
	if err != nil {
		_ = removeStagedDirImmediate(staged.stageDir)
		return nil, err
	}
	h.recordResidentLoad()

	cleanupLib := func(safeUnload bool, extID, version string) {
		if spec.allowUnload && safeUnload {
			if closeLibrary(lib) == nil {
				h.recordUnloaded()
				_ = removeStagedDirImmediate(staged.stageDir)
				return
			}
		}
		if extID == "" && spec.manifest != nil {
			extID = spec.manifest.ID
		}
		if version == "" && spec.manifest != nil {
			version = spec.manifest.Version
		}
		// Module stays mapped until process exit.
		h.recordOrphanedResident(ResidentLibraryInfo{
			ExtensionID: extID,
			Version:     version,
			BinaryPath:  spec.binaryPath,
			StagedPath:  staged.stagedPath,
			SHA256:      staged.sha256,
			CanUnload:   spec.allowUnload && safeUnload,
		})
		cleanupStagedDir(staged.stageDir, true)
	}

	entryFn, err := lookupSymbol(lib, spec.entrySymbol)
	if err != nil {
		cleanupLib(false, "", "")
		return nil, fmt.Errorf("nativeext: entry symbol %q in %s: %w", spec.entrySymbol, spec.binaryPath, err)
	}

	handshake := cHandshakeV1{
		structSize:       uint32(unsafe.Sizeof(cHandshakeV1{})),
		hostABIMajor:     ABIMajor,
		hostABIMinor:     ABIMinor,
		hostCapabilities: uint64(spec.allowedCaps),
	}
	var rawDesc cDescriptorV1
	rawDesc.structSize = uint32(unsafe.Sizeof(cDescriptorV1{}))

	var status Status
	h.runOnEngineCall(func() {
		r := callNative(entryFn, uintptr(unsafe.Pointer(&handshake)), uintptr(unsafe.Pointer(&rawDesc)))
		status = Status(int32(r))
	})
	runtime.KeepAlive(&handshake)
	runtime.KeepAlive(&rawDesc)

	safeUnload := rawDesc.flags&flagSafeUnload != 0
	if status != StatusOK {
		cleanupLib(safeUnload, "", "")
		if status == StatusABIMismatch {
			return nil, &ABIMismatchError{
				Host:      HostABIVersion(),
				Extension: ABIVersion{Major: rawDesc.abiMajor, Minor: rawDesc.abiMinor},
				Detail:    "extension entry rejected host ABI",
			}
		}
		return nil, &StatusError{Op: spec.entrySymbol, Status: status}
	}

	minDescSize := uint32(unsafe.Sizeof(cDescriptorV1{}))
	if rawDesc.structSize < minDescSize {
		cleanupLib(safeUnload, "", "")
		return nil, &ABIMismatchError{
			Host:      HostABIVersion(),
			Extension: ABIVersion{Major: rawDesc.abiMajor, Minor: rawDesc.abiMinor},
			Detail:    fmt.Sprintf("descriptor struct_size %d is smaller than required %d", rawDesc.structSize, minDescSize),
		}
	}

	extABI := ABIVersion{Major: rawDesc.abiMajor, Minor: rawDesc.abiMinor}
	if !extABI.CompatibleWith(HostABIVersion()) {
		cleanupLib(safeUnload, "", "")
		return nil, &ABIMismatchError{
			Host:      HostABIVersion(),
			Extension: extABI,
		}
	}

	id := copyForeignString(rawDesc.id)
	name := copyForeignString(rawDesc.name)
	version := copyForeignString(rawDesc.version)
	if id == "" || name == "" || version == "" {
		cleanupLib(safeUnload, id, version)
		return nil, fmt.Errorf("%w: descriptor id, name, and version are required", ErrInvalidDescriptor)
	}

	reqCaps := Capability(rawDesc.requiredCapabilities)
	optCaps := Capability(rawDesc.optionalCapabilities)
	if unknown := reqCaps &^ CapAll; unknown != 0 {
		cleanupLib(safeUnload, id, version)
		return nil, &CapabilityError{
			Required: reqCaps,
			Granted:  spec.allowedCaps,
			Missing:  unknown,
		}
	}

	if spec.manifest != nil {
		if id != spec.manifest.ID {
			cleanupLib(safeUnload, id, version)
			return nil, fmt.Errorf("%w: descriptor id %q does not match manifest id %q", ErrInvalidDescriptor, id, spec.manifest.ID)
		}
		if extABI != spec.manifest.ABI {
			cleanupLib(safeUnload, id, version)
			return nil, &ABIMismatchError{
				Host:      spec.manifest.ABI,
				Extension: extABI,
				Detail:    "descriptor ABI does not match manifest ABI",
			}
		}
		manifestReq, _ := spec.manifest.RequiredCapabilities()
		if extra := reqCaps &^ manifestReq; extra != 0 {
			cleanupLib(safeUnload, id, version)
			return nil, fmt.Errorf("%w: descriptor requires capabilities %s not declared in manifest", ErrInvalidDescriptor, extra)
		}
	}

	granted := (reqCaps | optCaps) & spec.allowedCaps
	if missing := reqCaps &^ granted; missing != 0 {
		cleanupLib(safeUnload, id, version)
		return nil, &CapabilityError{
			Required: reqCaps,
			Granted:  granted,
			Missing:  missing,
		}
	}

	ensureTrampolines()
	ext := &Extension{
		host:       h,
		manifest:   spec.manifest,
		binaryPath: spec.binaryPath,
		stagedPath: staged.stagedPath,
		stageDir:   staged.stageDir,
		sha256:     staged.sha256,
		desc: Descriptor{
			ID:                   id,
			Name:                 name,
			Version:              version,
			ABI:                  extABI,
			SafeUnload:           safeUnload,
			RequiredCapabilities: reqCaps,
			OptionalCapabilities: optCaps,
			GrantedCapabilities:  granted,
		},
		lib:          lib,
		fnInit:       rawDesc.fnInitialize,
		fnActivate:   rawDesc.fnActivate,
		fnDeact:      rawDesc.fnDeactivate,
		fnDestroy:    rawDesc.fnDestroy,
		fnInvoke:     rawDesc.fnInvoke,
		allowUnload:  spec.allowUnload,
		state:        StateLoaded,
		resident:     true,
		pendingTasks: make(map[uint64]*postedTask),
		resources:    make(map[Handle]*resourceEntry),
	}
	ext.hostHandle = registerExtensionHandle(ext)
	ext.native.cHost = cHostV1{
		structSize:          uint32(unsafe.Sizeof(cHostV1{})),
		abiMajor:            ABIMajor,
		abiMinor:            ABIMinor,
		grantedCapabilities: uint64(granted),
		hostHandle:          uint64(ext.hostHandle),
		fnLog:               cbLog,
		fnPostEngine:        cbPostEngine,
		fnCancelTask:        cbCancelTask,
		fnInvokeHost:        cbInvokeHost,
		fnCreateResource:    cbCreateRes,
		fnReleaseHandle:     cbReleaseHandle,
	}
	// Pin cHost so native code holding a pointer across calls never sees it
	// moved or collected. Unpinned only if the module is actually unloaded.
	ext.native.pinner.Pin(&ext.native.cHost)
	h.trackExtension(ext)
	return ext, nil
}

func (e *Extension) initializeNative(config []byte) error {
	e.mu.Lock()
	if e.state != StateLoaded {
		st := e.state
		e.mu.Unlock()
		return fmt.Errorf("%w: cannot initialize from state %s", ErrInvalidState, st)
	}
	fnInit := e.fnInit
	e.mu.Unlock()

	if fnInit == 0 {
		e.mu.Lock()
		if e.state == StateLoaded {
			e.initialized = true
			e.state = StateInitialized
		}
		e.mu.Unlock()
		return nil
	}

	var pinner runtime.Pinner
	defer pinner.Unpin()
	ptr, n := pinBytes(&pinner, config)
	cCfg := cBytesV1{ptr: ptr, len: n}
	pinner.Pin(&cCfg)
	var instance uint64
	pinner.Pin(&instance)
	var status Status
	e.host.runOnEngineCall(func() {
		r := callNative(
			fnInit,
			uintptr(unsafe.Pointer(&e.native.cHost)),
			uintptr(unsafe.Pointer(&cCfg)),
			uintptr(unsafe.Pointer(&instance)),
		)
		status = Status(int32(r))
	})
	runtime.KeepAlive(config)
	runtime.KeepAlive(&cCfg)
	runtime.KeepAlive(&instance)

	if status != StatusOK {
		return &StatusError{Op: "initialize", Status: status}
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.state != StateLoaded {
		return ErrInvalidState
	}
	e.instance = Handle(instance)
	e.initialized = true
	e.state = StateInitialized
	return nil
}

func (e *Extension) activateNative() error {
	e.mu.Lock()
	if e.state != StateInitialized && e.state != StateDeactivated {
		st := e.state
		e.mu.Unlock()
		return fmt.Errorf("%w: cannot activate from state %s", ErrInvalidState, st)
	}
	if e.host.isDisposed() {
		e.mu.Unlock()
		return ErrDisposed
	}
	e.activating = true
	e.activeDone = make(chan struct{})
	instance := e.instance
	fnActivate := e.fnActivate
	e.mu.Unlock()

	var status Status
	if fnActivate != 0 {
		e.host.runOnEngineCall(func() {
			r := callNative(fnActivate, uintptr(instance))
			status = Status(int32(r))
		})
	}

	if status != StatusOK {
		e.mu.Lock()
		e.activating = false
		if e.activeDone != nil {
			close(e.activeDone)
			e.activeDone = nil
		}
		e.mu.Unlock()
		// Clean up any partial tasks or handles bound during the failed activate.
		e.drainTasksAndResources(StatusCancelled)
		return &StatusError{Op: "activate", Status: status}
	}

	e.mu.Lock()
	e.activating = false
	e.state = StateActive
	e.mu.Unlock()
	return nil
}

func (e *Extension) deactivateWithStatus(drainStatus Status) error {
	e.mu.Lock()
	switch e.state {
	case StateDeactivated:
		e.mu.Unlock()
		return nil
	case StateActive:
	default:
		st := e.state
		e.mu.Unlock()
		return fmt.Errorf("%w: cannot deactivate from state %s", ErrInvalidState, st)
	}
	e.deactivating = true
	e.state = StateDeactivated
	if e.activeDone != nil {
		close(e.activeDone)
		e.activeDone = nil
	}
	instance := e.instance
	fnDeact := e.fnDeact
	e.mu.Unlock()

	var deactErr error
	if fnDeact != 0 {
		var status Status
		e.host.runOnEngineCall(func() {
			r := callNative(fnDeact, uintptr(instance))
			status = Status(int32(r))
		})
		if status != StatusOK {
			deactErr = &StatusError{Op: "deactivate", Status: status}
		}
	}

	e.drainTasksAndResources(drainStatus)

	e.mu.Lock()
	e.deactivating = false
	e.mu.Unlock()
	return deactErr
}

func (e *Extension) closeWithStatus(drainStatus Status) error {
	e.mu.Lock()
	if e.state == StateClosed {
		e.mu.Unlock()
		return nil
	}
	wasActive := e.state == StateActive
	e.mu.Unlock()

	var errs []error
	if wasActive {
		if err := e.deactivateWithStatus(drainStatus); err != nil {
			errs = append(errs, err)
		}
	} else {
		e.mu.Lock()
		if e.activeDone != nil {
			close(e.activeDone)
			e.activeDone = nil
		}
		e.mu.Unlock()
		e.drainTasksAndResources(drainStatus)
	}

	e.mu.Lock()
	if e.state == StateClosed {
		e.mu.Unlock()
		return errors.Join(errs...)
	}
	wasInit := e.initialized
	instance := e.instance
	fnDestroy := e.fnDestroy
	e.state = StateClosed
	e.mu.Unlock()

	if wasInit && fnDestroy != 0 {
		var status Status
		e.host.runOnEngineCall(func() {
			r := callNative(fnDestroy, uintptr(instance))
			status = Status(int32(r))
		})
		if status != StatusOK {
			errs = append(errs, &StatusError{Op: "destroy", Status: status})
		}
	}

	// Permanently invalidate the host handle so any future call from a resident
	// library fails safely with ERR_INVALID_HANDLE.
	unregisterExtensionHandle(e.hostHandle)

	e.mu.Lock()
	canUnload := e.allowUnload && e.desc.SafeUnload
	lib := e.lib
	e.mu.Unlock()

	if canUnload && lib != 0 {
		if err := closeLibrary(lib); err != nil {
			errs = append(errs, fmt.Errorf("nativeext: unload %s: %w", e.binaryPath, err))
			e.host.restartNeeded.Store(true)
			e.cleanupStaged(true)
		} else {
			e.mu.Lock()
			e.resident = false
			e.unloaded = true
			e.lib = 0
			e.mu.Unlock()
			e.native.pinner.Unpin()
			e.host.recordUnloaded()
			e.cleanupStaged(false)
		}
	} else {
		e.host.restartNeeded.Store(true)
		e.cleanupStaged(true)
	}

	return errors.Join(errs...)
}

func (e *Extension) drainTasksAndResources(drainStatus Status) {
	e.mu.Lock()
	tasks := make([]*postedTask, 0, len(e.pendingTasks))
	for _, id := range e.taskOrder {
		if t, ok := e.pendingTasks[id]; ok {
			tasks = append(tasks, t)
			delete(e.pendingTasks, id)
		}
	}
	e.taskOrder = nil

	// Drain resources in LIFO order.
	res := make([]*resourceEntry, 0, len(e.resources))
	for _, h := range slices.Backward(e.resourceOrder) {
		if r, ok := e.resources[h]; ok {
			res = append(res, r)
			delete(e.resources, h)
		}
	}
	e.resourceOrder = nil
	instance := e.instance
	e.mu.Unlock()

	for _, t := range tasks {
		e.host.runOnEngineCall(func() {
			callNative(t.fn, uintptr(instance), uintptr(t.id), uintptr(drainStatus), t.userData)
		})
	}
	for _, r := range res {
		e.finalizeResource(r, instance, true)
	}
}

func (e *Extension) finalizeResource(r *resourceEntry, instance Handle, onEngine bool) {
	if r == nil || !r.released.CompareAndSwap(false, true) {
		return
	}
	if r.onRelease != nil {
		if onEngine || e.host.isDisposed() {
			r.onRelease()
		} else {
			fn := r.onRelease
			if !e.host.scheduler.Post(fn) {
				fn()
			}
		}
	}
	if r.release != 0 {
		e.host.runOnEngineCall(func() {
			callNative(r.release, uintptr(instance), uintptr(r.handle), r.userData)
		})
	}
}

func (e *Extension) bindResource(kind uint32, cbFn, relFn, userData uintptr, onRelease func()) (Handle, *Callback, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.state == StateClosed {
		return InvalidHandle, nil, ErrInvalidState
	}
	h := allocGlobalHandle()
	e.resources[h] = &resourceEntry{
		handle:    h,
		kind:      kind,
		callback:  cbFn,
		release:   relFn,
		userData:  userData,
		onRelease: onRelease,
	}
	e.resourceOrder = append(e.resourceOrder, h)
	var cb *Callback
	if cbFn != 0 {
		cb = &Callback{ext: e, handle: h}
	}
	return h, cb, nil
}

func (e *Extension) invokeResourceCallback(handle Handle, input []byte) ([]byte, error) {
	e.mu.Lock()
	if e.state != StateActive {
		st := e.state
		e.mu.Unlock()
		return nil, fmt.Errorf("%w: extension is in state %s", ErrInvalidState, st)
	}
	r, ok := e.resources[handle]
	instance := e.instance
	e.mu.Unlock()
	if !ok || r == nil || r.released.Load() || r.callback == 0 {
		return nil, ErrInvalidHandle
	}

	buf := make([]byte, initialInvokeBufSize)
	for attempt := range 2 {
		var pinner runtime.Pinner
		inPtr, inLen := pinBytes(&pinner, input)
		cIn := cBytesV1{ptr: inPtr, len: inLen}
		pinner.Pin(&cIn)
		outPtr, outCap := pinBytes(&pinner, buf)
		cOut := cBufferV1{ptr: outPtr, cap: outCap}
		pinner.Pin(&cOut)
		var status Status
		e.host.runOnEngineCall(func() {
			res := callNative(
				r.callback,
				uintptr(instance),
				uintptr(handle),
				uintptr(unsafe.Pointer(&cIn)),
				uintptr(unsafe.Pointer(&cOut)),
				r.userData,
			)
			status = Status(int32(res))
		})
		pinner.Unpin()
		runtime.KeepAlive(input)
		runtime.KeepAlive(&cIn)
		runtime.KeepAlive(buf)
		runtime.KeepAlive(&cOut)

		if status == StatusOK {
			if cOut.len > cOut.cap {
				return nil, &StatusError{Op: "callback", Status: StatusInternal}
			}
			out := make([]byte, int(cOut.len))
			copy(out, buf[:int(cOut.len)])
			return out, nil
		}
		if status == StatusBufferTooSmall && attempt == 0 && cOut.len > uint64(len(buf)) && cOut.len <= maxInvokeBufSize {
			buf = make([]byte, int(cOut.len))
			continue
		}
		return nil, &StatusError{Op: "callback", Status: status}
	}
	return nil, &StatusError{Op: "callback", Status: StatusBufferTooSmall}
}

func (e *Extension) invokeDirectNative(method string, input []byte) ([]byte, error) {
	e.mu.Lock()
	if e.state != StateActive {
		st := e.state
		e.mu.Unlock()
		return nil, fmt.Errorf("%w: cannot invoke in state %s", ErrInvalidState, st)
	}
	fnInvoke := e.fnInvoke
	instance := e.instance
	e.mu.Unlock()
	if fnInvoke == 0 {
		return nil, ErrUnsupported
	}

	methodBytes := []byte(method)
	buf := make([]byte, initialInvokeBufSize)
	for attempt := range 2 {
		var pinner runtime.Pinner
		mPtr, mLen := pinBytes(&pinner, methodBytes)
		cMethod := cBytesV1{ptr: mPtr, len: mLen}
		pinner.Pin(&cMethod)
		inPtr, inLen := pinBytes(&pinner, input)
		cIn := cBytesV1{ptr: inPtr, len: inLen}
		pinner.Pin(&cIn)
		outPtr, outCap := pinBytes(&pinner, buf)
		cOut := cBufferV1{ptr: outPtr, cap: outCap}
		pinner.Pin(&cOut)
		var status Status
		e.host.runOnEngineCall(func() {
			res := callNative(
				fnInvoke,
				uintptr(instance),
				uintptr(unsafe.Pointer(&cMethod)),
				uintptr(unsafe.Pointer(&cIn)),
				uintptr(unsafe.Pointer(&cOut)),
			)
			status = Status(int32(res))
		})
		pinner.Unpin()
		runtime.KeepAlive(methodBytes)
		runtime.KeepAlive(&cMethod)
		runtime.KeepAlive(input)
		runtime.KeepAlive(&cIn)
		runtime.KeepAlive(buf)
		runtime.KeepAlive(&cOut)

		if status == StatusOK {
			if cOut.len > cOut.cap {
				return nil, &StatusError{Op: "invoke", Status: StatusInternal}
			}
			out := make([]byte, int(cOut.len))
			copy(out, buf[:int(cOut.len)])
			return out, nil
		}
		if status == StatusBufferTooSmall && attempt == 0 && cOut.len > uint64(len(buf)) && cOut.len <= maxInvokeBufSize {
			buf = make([]byte, int(cOut.len))
			continue
		}
		return nil, &StatusError{Op: "invoke", Status: status}
	}
	return nil, &StatusError{Op: "invoke", Status: StatusBufferTooSmall}
}

func (e *Extension) runPostedTask(taskID uint64) {
	e.mu.Lock()
	task, ok := e.pendingTasks[taskID]
	if !ok {
		e.mu.Unlock()
		return
	}
	delete(e.pendingTasks, taskID)
	status := StatusOK
	if e.host.isDisposed() {
		status = StatusDisposed
	} else if e.state != StateActive {
		status = StatusCancelled
	}
	instance := e.instance
	e.mu.Unlock()

	e.host.runOnEngineCall(func() {
		callNative(task.fn, uintptr(instance), uintptr(task.id), uintptr(status), task.userData)
	})
}

// Host callback implementations invoked by the static trampolines.

func handleHostLog(hostHandle Handle, level LogLevel, msgPtr uintptr, msgLen uint64) Status {
	ext := lookupExtensionHandle(hostHandle)
	if ext == nil {
		return StatusInvalidHandle
	}
	if !ext.desc.GrantedCapabilities.Has(CapLog) {
		return StatusCapability
	}
	if msgLen > 0 && msgPtr == 0 {
		return StatusInvalidArg
	}
	msg := string(copyForeignBytes(msgPtr, msgLen))
	if ext.host.opts.Log != nil {
		ext.host.opts.Log(ext.desc.ID, level, msg)
	}
	return StatusOK
}

func handleHostPostEngine(hostHandle Handle, taskFn, userData, outTaskID uintptr) Status {
	ext := lookupExtensionHandle(hostHandle)
	if ext == nil {
		return StatusInvalidHandle
	}
	if !ext.desc.GrantedCapabilities.Has(CapEnginePost) {
		return StatusCapability
	}
	if taskFn == 0 {
		return StatusInvalidArg
	}
	if ext.host.isDisposed() {
		return StatusDisposed
	}

	ext.mu.Lock()
	if ext.state != StateActive && !ext.activating {
		ext.mu.Unlock()
		return StatusInvalidState
	}
	id := ext.nextTaskID.Add(1)
	ext.pendingTasks[id] = &postedTask{id: id, fn: taskFn, userData: userData}
	ext.taskOrder = append(ext.taskOrder, id)
	if outTaskID != 0 {
		*(*uint64)(foreignPtr(outTaskID)) = id
	}
	ext.mu.Unlock()

	if !ext.host.scheduler.Post(func() { ext.runPostedTask(id) }) {
		ext.mu.Lock()
		delete(ext.pendingTasks, id)
		ext.mu.Unlock()
		return StatusDisposed
	}
	return StatusOK
}

func handleHostCancelTask(hostHandle Handle, taskID uint64) Status {
	ext := lookupExtensionHandle(hostHandle)
	if ext == nil {
		return StatusInvalidHandle
	}
	if !ext.desc.GrantedCapabilities.Has(CapEnginePost) {
		return StatusCapability
	}
	if taskID == 0 {
		return StatusInvalidArg
	}
	ext.mu.Lock()
	defer ext.mu.Unlock()
	if _, ok := ext.pendingTasks[taskID]; !ok {
		return StatusNotFound
	}
	delete(ext.pendingTasks, taskID)
	return StatusOK
}

func handleHostInvoke(hostHandle Handle, reqPtr uintptr) Status {
	ext := lookupExtensionHandle(hostHandle)
	if ext == nil {
		return StatusInvalidHandle
	}
	if !ext.desc.GrantedCapabilities.Has(CapHostService) {
		return StatusCapability
	}
	if reqPtr == 0 {
		return StatusInvalidArg
	}
	req := (*cInvokeV1)(foreignPtr(reqPtr))
	if req.structSize < uint32(unsafe.Sizeof(cInvokeV1{})) {
		return StatusABIMismatch
	}
	if req.flags&^invokeFlagAsync != 0 {
		return StatusInvalidArg
	}
	isAsync := req.flags&invokeFlagAsync != 0
	if isAsync && req.output != 0 {
		return StatusInvalidArg
	}
	if ext.host.isDisposed() {
		return StatusDisposed
	}

	ext.mu.Lock()
	active := ext.state == StateActive || ext.activating
	activeDone := ext.activeDone
	ext.mu.Unlock()
	if !active {
		return StatusInvalidState
	}

	serviceName := copyForeignString(req.service)
	methodName := copyForeignString(req.method)
	if serviceName == "" || methodName == "" {
		return StatusInvalidArg
	}
	svc, ok := ext.host.lookupService(serviceName, methodName)
	if !ok {
		return StatusNotFound
	}

	payload := copyForeignBytes(req.payload.ptr, req.payload.len)
	svcReq := ServiceRequest{
		ExtensionID: ext.desc.ID,
		Service:     serviceName,
		Method:      methodName,
		Payload:     payload,
		HasCallback: req.callback != 0,
	}

	cbFn := req.callback
	relFn := req.release
	userData := req.userData
	runHandler := func() ([]byte, Handle, error) {
		var h Handle
		sctx := &ServiceContext{
			ext:       ext,
			cbFn:      cbFn,
			relFn:     relFn,
			userData:  userData,
			outHandle: &h,
		}
		out, callErr := svc.handler(sctx, svcReq)
		return out, h, callErr
	}

	if isAsync {
		posted := ext.host.scheduler.Post(func() {
			ext.mu.Lock()
			stillActive := ext.state == StateActive || ext.activating
			ext.mu.Unlock()
			if ext.host.isDisposed() || !stillActive {
				return
			}
			_, h, callErr := runHandler()
			if callErr != nil && h.Valid() {
				ext.discardUnreturnedHandle(h)
			}
		})
		if !posted {
			return StatusDisposed
		}
		return StatusOK
	}

	var (
		out         []byte
		boundHandle Handle
		err         error
	)
	if svc.opts.ThreadSafe || ext.host.onEngineThread() {
		out, boundHandle, err = runHandler()
	} else {
		timeout := ext.host.effectiveSyncInvokeTimeout()
		const (
			callPending int32 = 0
			callRunning int32 = 1
			callAborted int32 = 2
		)
		var (
			callState atomic.Int32
			handedOff atomic.Bool
		)
		type invokeRes struct {
			out    []byte
			handle Handle
			err    error
		}
		done := make(chan invokeRes, 1)
		posted := ext.host.scheduler.Post(func() {
			if !callState.CompareAndSwap(callPending, callRunning) {
				return
			}
			ext.mu.Lock()
			stillActive := ext.state == StateActive || ext.activating
			ext.mu.Unlock()
			if ext.host.isDisposed() {
				if handedOff.CompareAndSwap(false, true) {
					done <- invokeRes{err: ErrDisposed}
				}
				return
			}
			if !stillActive {
				if handedOff.CompareAndSwap(false, true) {
					done <- invokeRes{err: ErrCancelled}
				}
				return
			}
			o, h, callErr := runHandler()
			if handedOff.CompareAndSwap(false, true) {
				done <- invokeRes{out: o, handle: h, err: callErr}
			} else if h.Valid() {
				ext.discardUnreturnedHandle(h)
			}
		})
		if !posted {
			return StatusDisposed
		}
		abortWait := func() {
			callState.CompareAndSwap(callPending, callAborted)
			if !handedOff.CompareAndSwap(false, true) {
				res := <-done
				if res.handle.Valid() {
					ext.discardUnreturnedHandle(res.handle)
				}
			}
		}
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case res := <-done:
			out, boundHandle, err = res.out, res.handle, res.err
		case <-ext.host.disposedCh:
			abortWait()
			return StatusDisposed
		case <-activeDone:
			abortWait()
			return StatusCancelled
		case <-timer.C:
			abortWait()
			ext.host.syncInvokeTimeouts.Add(1)
			if ext.host.opts.Log != nil {
				if ext.host.engineCallDepth.Load() > 0 {
					ext.host.opts.Log(ext.desc.ID, LogWarn, fmt.Sprintf(
						"synchronous invoke_host(%s.%s) from background thread timed out after %s while engine thread was inside a native extension callback (possible wait cycle; prefer post_engine, NSGO_NATIVEEXT_INVOKE_ASYNC, or a ThreadSafe service)",
						serviceName, methodName, timeout,
					))
				} else {
					ext.host.opts.Log(ext.desc.ID, LogWarn, fmt.Sprintf(
						"synchronous invoke_host(%s.%s) from background thread timed out after %s waiting for engine goroutine",
						serviceName, methodName, timeout,
					))
				}
			}
			return StatusTimeout
		}
	}

	if err != nil {
		if boundHandle.Valid() {
			ext.discardUnreturnedHandle(boundHandle)
		}
		return statusFromError(err)
	}
	if boundHandle.Valid() {
		req.outHandle = uint64(boundHandle)
	}
	if req.output != 0 {
		return writeOutputBuffer(req.output, out)
	}
	return StatusOK
}

func (e *Extension) discardUnreturnedHandle(h Handle) {
	if !h.Valid() {
		return
	}
	e.mu.Lock()
	r, ok := e.resources[h]
	if ok {
		delete(e.resources, h)
	}
	e.mu.Unlock()
	if !ok || r == nil || !r.released.CompareAndSwap(false, true) {
		return
	}
	if r.onRelease != nil {
		if e.host.onEngineThread() || e.host.isDisposed() {
			r.onRelease()
		} else {
			fn := r.onRelease
			if !e.host.scheduler.Post(fn) {
				fn()
			}
		}
	}
}

func handleHostCreateResource(hostHandle Handle, kind uint32, releaseFn, userData, outHandle uintptr) Status {
	ext := lookupExtensionHandle(hostHandle)
	if ext == nil {
		return StatusInvalidHandle
	}
	if !ext.desc.GrantedCapabilities.Has(CapResources) {
		return StatusCapability
	}
	if outHandle == 0 {
		return StatusInvalidArg
	}
	ext.mu.Lock()
	active := ext.state == StateActive || ext.activating || ext.state == StateInitialized
	ext.mu.Unlock()
	if !active {
		return StatusInvalidState
	}
	h, _, err := ext.bindResource(kind, 0, releaseFn, userData, nil)
	if err != nil {
		return statusFromError(err)
	}
	*(*uint64)(foreignPtr(outHandle)) = uint64(h)
	return StatusOK
}

func handleHostReleaseHandle(hostHandle Handle, resHandle Handle) Status {
	ext := lookupExtensionHandle(hostHandle)
	if ext == nil {
		return StatusInvalidHandle
	}
	if !resHandle.Valid() {
		return StatusInvalidHandle
	}
	ext.mu.Lock()
	r, ok := ext.resources[resHandle]
	if !ok {
		ext.mu.Unlock()
		return StatusInvalidHandle
	}
	delete(ext.resources, resHandle)
	instance := ext.instance
	ext.mu.Unlock()

	ext.finalizeResource(r, instance, ext.host.onEngineThread())
	return StatusOK
}
