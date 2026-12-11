//go:build windows

package windows

import (
	"math/bits"
	"os"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

// Global pointer observation on Windows installs one process-wide WH_MOUSE_LL
// hook on a dedicated OS thread with its own message loop. Keeping a single
// framework-owned hook consumes only one of Go's fixed syscall.NewCallback
// slots for the lifetime of the process regardless of how many observers start
// and stop, and keeps the low-level hook responsive even during slow UI frames.

const (
	whMouseLL  = 14
	wmQuit     = 0x0012
	pmNoRemove = 0x0000
)

var (
	setWindowsHookExW   = user32.NewProc("SetWindowsHookExW")
	unhookWindowsHookEx = user32.NewProc("UnhookWindowsHookEx")
	callNextHookEx      = user32.NewProc("CallNextHookEx")
	postThreadMessageW  = user32.NewProc("PostThreadMessageW")
	peekMessageW        = user32.NewProc("PeekMessageW")

	winQPCFreqOnce sync.Once
	winQPCFreq     uint64

	winCurrentPID = uint32(os.Getpid())
)

// msllHookStruct mirrors Win32's MSLLHOOKSTRUCT.
type msllHookStruct struct {
	pt          point
	mouseData   uint32
	flags       uint32
	time        uint32
	dwExtraInfo uintptr
}

var winPointerHookCallback = sync.OnceValue(func() uintptr {
	return syscall.NewCallback(winPointerHookProc)
})

func winQueryPerformanceFrequency() uint64 {
	winQPCFreqOnce.Do(func() {
		var freq uint64
		wasapiQueryPerformanceFrequency.Call(uintptr(unsafe.Pointer(&freq)))
		winQPCFreq = freq
	})
	return winQPCFreq
}

func winQueryPerformanceNow() time.Duration {
	freq := winQueryPerformanceFrequency()
	if freq == 0 {
		return 0
	}
	var counter uint64
	wasapiQueryPerformanceCounter.Call(uintptr(unsafe.Pointer(&counter)))
	return qpcToDuration(counter, freq)
}

func qpcToDuration(counter, freq uint64) time.Duration {
	if freq == 0 {
		return 0
	}
	sec := counter / freq
	rem := counter % freq
	hi, lo := bits.Mul64(rem, uint64(time.Second))
	ns, _ := bits.Div64(hi, lo, freq)
	return time.Duration(sec)*time.Second + time.Duration(ns)
}

type winRawPointerEvent struct {
	message   uint32
	pt        point
	mouseData uint32
	at        time.Duration
}

type winPointerSession struct {
	ready      chan struct{}
	done       chan struct{}
	events     chan winRawPointerEvent
	workerDone chan struct{}
	threadID   uint32
	coalescer  *driver.PointerCoalescer

	// Accessed exclusively on the drain worker goroutine.
	state      driver.PointerWatchState
	placements []displayPlacement
	layoutAt   time.Duration
}

var winPointerWatch struct {
	mu       sync.RWMutex
	watchers map[*window]struct{}
	session  *winPointerSession
}

func (w *window) setPointerWatch(on bool) {
	if on {
		w.startPointerWatch()
	} else {
		w.stopPointerWatch()
	}
}

func (w *window) startPointerWatch() {
	winPointerWatch.mu.Lock()
	if winPointerWatch.watchers == nil {
		winPointerWatch.watchers = map[*window]struct{}{}
	}
	winPointerWatch.watchers[w] = struct{}{}
	if winPointerWatch.session != nil {
		winPointerWatch.mu.Unlock()
		return
	}
	placements := monitorLayout()
	rate := winMaxDisplayRate(placements)
	s := &winPointerSession{
		ready:      make(chan struct{}),
		done:       make(chan struct{}),
		events:     make(chan winRawPointerEvent, 256),
		workerDone: make(chan struct{}),
		coalescer:  driver.NewPointerCoalescer(rate, dispatchWinPointerEvent),
		placements: placements,
		layoutAt:   winQueryPerformanceNow(),
		state: driver.PointerWatchState{
			Clicks: winClickTracker(),
		},
	}
	winPointerWatch.session = s
	winPointerWatch.mu.Unlock()

	go s.drain()
	go s.run()
}

func (w *window) stopPointerWatch() {
	winPointerWatch.mu.Lock()
	if _, ok := winPointerWatch.watchers[w]; !ok {
		winPointerWatch.mu.Unlock()
		return
	}
	delete(winPointerWatch.watchers, w)
	var s *winPointerSession
	if len(winPointerWatch.watchers) == 0 {
		s = winPointerWatch.session
		winPointerWatch.session = nil
	}
	winPointerWatch.mu.Unlock()

	if s != nil {
		s.stop()
	}
}

func (s *winPointerSession) stop() {
	<-s.ready
	if s.threadID != 0 {
		postThreadMessageW.Call(uintptr(s.threadID), wmQuit, 0, 0)
	}
	<-s.done
	close(s.events)
	<-s.workerDone
	if s.coalescer != nil {
		s.coalescer.Stop()
	}
}

func (s *winPointerSession) drain() {
	defer close(s.workerDone)
	for raw := range s.events {
		s.handle(raw.message, msllHookStruct{pt: raw.pt, mouseData: raw.mouseData}, raw.at)
	}
}

func (s *winPointerSession) run() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(s.done)

	// Force creation of this thread's Win32 message queue before publishing its
	// thread ID so PostThreadMessageW(WM_QUIT) cannot fail with ERROR_INVALID_THREAD_ID.
	var m msg
	peekMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0, pmNoRemove)
	tid, _, _ := getCurrentThreadID.Call()
	s.threadID = uint32(tid)

	inst, _, _ := getModuleHandleW.Call(0)
	hook, _, _ := setWindowsHookExW.Call(whMouseLL, winPointerHookCallback(), inst, 0)
	close(s.ready)
	if hook == 0 {
		return
	}
	defer unhookWindowsHookEx.Call(hook)

	for {
		r, _, _ := getMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		translateMessage.Call(uintptr(unsafe.Pointer(&m)))
		dispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}

func winPointerHookProc(nCode int32, wParam, lParam uintptr) uintptr {
	if nCode >= 0 && lParam != 0 {
		winPointerWatch.mu.RLock()
		s := winPointerWatch.session
		winPointerWatch.mu.RUnlock()
		if s != nil {
			at := winQueryPerformanceNow()
			info := *(**msllHookStruct)(unsafe.Pointer(&lParam)) // the hook's, valid while the callback runs
			select {
			case s.events <- winRawPointerEvent{
				message:   uint32(wParam),
				pt:        info.pt,
				mouseData: info.mouseData,
				at:        at,
			}:
			default:
			}
		}
	}
	r, _, _ := callNextHookEx.Call(0, uintptr(nCode), wParam, lParam)
	return r
}

func (s *winPointerSession) handle(message uint32, info msllHookStruct, at time.Duration) {
	pt, ok := s.screenPoint(info.pt, at)
	if !ok {
		return
	}
	own := isOwnWin32Window(info.pt)
	if ev, emit := decodeWinPointerMessage(&s.state, message, info.mouseData, pt, at, own); emit {
		s.coalescer.Push(ev)
	}
}

func (s *winPointerSession) screenPoint(at point, now time.Duration) (driver.Point, bool) {
	if len(s.placements) == 0 || now-s.layoutAt > time.Second {
		s.placements = monitorLayout()
		s.layoutAt = now
		if s.coalescer != nil {
			s.coalescer.SetRate(winMaxDisplayRate(s.placements))
		}
	}
	bounds := rect{Left: at.X, Right: at.X + 1, Top: at.Y, Bottom: at.Y + 1}
	monitor, _, _ := monitorFromRect.Call(uintptr(unsafe.Pointer(&bounds)), monitorDefaultNear)
	for _, p := range s.placements {
		if p.monitor == monitor {
			return p.point(at.X, at.Y), true
		}
	}
	// Monitor set may have changed; refresh once and retry.
	s.placements = monitorLayout()
	s.layoutAt = now
	for _, p := range s.placements {
		if p.monitor == monitor {
			return p.point(at.X, at.Y), true
		}
	}
	if len(s.placements) > 0 {
		return s.placements[0].point(at.X, at.Y), true
	}
	return driver.Point{}, false
}

func isOwnWin32Window(at point) bool {
	hwnd := windowAtScreenPoint(at)
	if hwnd == 0 {
		return false
	}
	var pid uint32
	getWindowThreadProcessID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	return pid == winCurrentPID
}

func winMaxDisplayRate(placements []displayPlacement) float64 {
	var rate float64
	for _, p := range placements {
		cur, maximum := displayRates(p.info.Device)
		rate = max(rate, cur, maximum)
	}
	if rate <= 0 {
		return driver.DefaultPointerRate
	}
	return rate
}

func winClickTracker() driver.PointerClickTracker {
	interval := 500 * time.Millisecond
	if ms, _, _ := getDoubleClickTime.Call(); ms > 0 {
		interval = time.Duration(ms) * time.Millisecond
	}
	dist := driver.Points(4)
	cx, _, _ := getSystemMetrics.Call(smCXDoubleClk)
	cy, _, _ := getSystemMetrics.Call(smCYDoubleClk)
	if m := max(cx, cy); m > 0 {
		dist = driver.Points(m)
	}
	return driver.PointerClickTracker{
		MaxInterval: interval,
		MaxDistance: dist,
	}
}

func decodeWinPointerMessage(state *driver.PointerWatchState, message uint32, mouseData uint32, pt driver.Point, at time.Duration, ownWindow bool) (driver.PointerEvent, bool) {
	switch message {
	case wmMouseMove:
		return state.Move(pt, at, ownWindow, driver.MouseButtonNone)
	case wmLButtonDown:
		return state.Down(driver.MouseButtonLeft, pt, at, ownWindow)
	case wmLButtonUp:
		return state.Up(driver.MouseButtonLeft, pt, at, ownWindow)
	case wmRButtonDown:
		return state.Down(driver.MouseButtonRight, pt, at, ownWindow)
	case wmRButtonUp:
		return state.Up(driver.MouseButtonRight, pt, at, ownWindow)
	case wmMButtonDown:
		return state.Down(driver.MouseButtonMiddle, pt, at, ownWindow)
	case wmMButtonUp:
		return state.Up(driver.MouseButtonMiddle, pt, at, ownWindow)
	case wmXButtonDown:
		return state.Down(winXButton(mouseData), pt, at, ownWindow)
	case wmXButtonUp:
		return state.Up(winXButton(mouseData), pt, at, ownWindow)
	case wmMouseWheel:
		delta := driver.Points(int16(mouseData>>16)) / 120
		return state.Scroll(pt, driver.Point{Y: delta}, at, ownWindow)
	case wmMouseHWheel:
		delta := driver.Points(int16(mouseData>>16)) / 120
		return state.Scroll(pt, driver.Point{X: delta}, at, ownWindow)
	default:
		return driver.PointerEvent{}, false
	}
}

func winXButton(mouseData uint32) driver.MouseButton {
	switch uint16(mouseData >> 16) {
	case 1:
		return driver.MouseButtonBack
	case 2:
		return driver.MouseButtonForward
	default:
		return driver.MouseButtonNone
	}
}

func dispatchWinPointerEvent(ev driver.PointerEvent) {
	winPointerWatch.mu.RLock()
	if len(winPointerWatch.watchers) == 0 {
		winPointerWatch.mu.RUnlock()
		return
	}
	targets := make([]*window, 0, len(winPointerWatch.watchers))
	for w := range winPointerWatch.watchers {
		if w.engine != nil {
			targets = append(targets, w)
		}
	}
	winPointerWatch.mu.RUnlock()

	for _, w := range targets {
		cp := ev
		w.engine.Dispatch(driver.Event{Kind: driver.EventPointerWatch, Data: &cp})
	}
}
