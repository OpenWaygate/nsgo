//go:build linux && !android && !nsgoandroidhost

package gamepad

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"structs"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

// Linux input event constants from <linux/input.h>.
const (
	evSyn = 0x00
	evKey = 0x01
	evAbs = 0x03
	evFF  = 0x15

	synReport  = 0
	synDropped = 3

	// Force-feedback rumble constants.
	ffRumble = 0x50
	ffMax    = 0x7f

	// Linux ioctl direction/bit encoding (identical on amd64 and arm64).
	iocNRShift   = 0
	iocTypeShift = 8
	iocSizeShift = 16
	iocDirShift  = 30
	iocWrite     = 1
	iocRead      = 2
)

func evIor(nr, size uintptr) uintptr {
	return (iocRead << iocDirShift) | (uintptr('E') << iocTypeShift) | (nr << iocNRShift) | (size << iocSizeShift)
}

func evIow(nr, size uintptr) uintptr {
	return (iocWrite << iocDirShift) | (uintptr('E') << iocTypeShift) | (nr << iocNRShift) | (size << iocSizeShift)
}

func eviocGID() uintptr                  { return evIor(0x02, unsafe.Sizeof(evdevInputID{})) }
func eviocGName(size uintptr) uintptr    { return evIor(0x06, size) }
func eviocGPhys(size uintptr) uintptr    { return evIor(0x07, size) }
func eviocGKey(size uintptr) uintptr     { return evIor(0x18, size) }
func eviocGBit(ev, size uintptr) uintptr { return evIor(0x20+ev, size) }
func eviocGAbs(abs uintptr) uintptr      { return evIor(0x40+abs, unsafe.Sizeof(evdevAbsInfo{})) }
func eviocSFF() uintptr                  { return evIow(0x80, unsafe.Sizeof(evdevFFEffect{})) }
func eviocRMFF() uintptr                 { return evIow(0x81, unsafe.Sizeof(int32(0))) }

type evdevInputID struct {
	_       structs.HostLayout
	bustype uint16
	vendor  uint16
	product uint16
	version uint16
}

type evdevAbsInfo struct {
	_          structs.HostLayout
	value      int32
	minimum    int32
	maximum    int32
	fuzz       int32
	flat       int32
	resolution int32
}

type evdevInputEvent struct {
	_     structs.HostLayout
	time  syscall.Timeval
	typ   uint16
	code  uint16
	value int32
}

// evdevFFEffect matches Linux <linux/input.h> struct ff_effect with its
// ff_rumble_effect union arm. Union size matches struct ff_periodic_effect
// (32 bytes on 64-bit, 28 bytes on 32-bit; total 48 / 44 bytes).
type evdevFFEffect struct {
	_               structs.HostLayout
	typ             uint16
	id              int16
	direction       uint16
	triggerButton   uint16
	triggerInterval uint16
	replayLength    uint16
	replayDelay     uint16
	_pad            uint16
	strongMagnitude uint16
	weakMagnitude   uint16
	_uPad           [5]uint32
	_uPtr           uintptr
}

type evdevDevice struct {
	id         int
	path       string
	fd         int
	name       string
	phys       string
	ffEffectID int16
	mapper     *evdevMapper
	motion     *evdevMotionDevice
	state      driver.GamepadState
}

// evdevMotionDevice is the separate evdev node Linux's hid-nintendo exposes for
// a controller's IMU, named "<controller> (IMU)". Its ABS_RX/RY/RZ axes carry
// the gyroscope in units of 1/resolution degrees per second.
type evdevMotionDevice struct {
	path       string
	fd         int
	name       string
	phys       string
	parent     string
	resolution float64
	gyro       [3]int32
	motion     driver.GamepadMotion
}

var linuxDefault = &linuxSource{
	devices: map[string]*evdevDevice{},
	motions: map[string]*evdevMotionDevice{},
}

func platformSource() driver.GamepadSource {
	return linuxDefault
}

type linuxSource struct {
	mu      sync.Mutex
	devices map[string]*evdevDevice
	motions map[string]*evdevMotionDevice
	scanned bool
}

func (l *linuxSource) Poll() []driver.GamepadState {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.scanned {
		l.rescanLocked()
		l.scanned = true
	}
	changed := false
	for path, dev := range l.devices {
		if !dev.drain() {
			dev.close()
			delete(l.devices, path)
			changed = true
		}
	}
	for path, motion := range l.motions {
		if !motion.drain() {
			motion.close()
			delete(l.motions, path)
			changed = true
		}
	}
	if changed {
		l.linkMotionsLocked()
	}
	if len(l.devices) == 0 {
		return nil
	}
	out := make([]driver.GamepadState, 0, len(l.devices))
	for _, dev := range l.devices {
		dev.mapper.apply(&dev.state)
		dev.state.Motion = driver.GamepadMotion{}
		if dev.motion != nil {
			dev.state.Motion = dev.motion.motion
		}
		out = append(out, dev.state)
	}
	slices.SortFunc(out, func(a, b driver.GamepadState) int { return a.ID - b.ID })
	return out
}

func (l *linuxSource) Watch(onChange func()) func() {
	if onChange == nil {
		return func() {}
	}
	done := make(chan struct{})
	l.mu.Lock()
	l.rescanLocked()
	l.scanned = true
	l.mu.Unlock()
	go func() {
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				l.mu.Lock()
				changed := l.rescanLocked()
				l.mu.Unlock()
				if changed {
					onChange()
				}
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(done) }) }
}

func (l *linuxSource) Rumble(id int, lowFreq, highFreq float32, duration time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	dev := l.findByIDLocked(id)
	if dev == nil || !dev.state.CanRumble {
		return
	}
	ms := duration.Milliseconds()
	if ms <= 0 && duration > 0 {
		ms = 1
	}
	if ms > 0xffff {
		ms = 0xffff
	}
	eff := evdevFFEffect{
		typ:             ffRumble,
		id:              dev.ffEffectID,
		replayLength:    uint16(ms),
		strongMagnitude: uint16(math.Round(float64(clamp01(lowFreq)) * 0xffff)),
		weakMagnitude:   uint16(math.Round(float64(clamp01(highFreq)) * 0xffff)),
	}
	if err := ioctlPtr(dev.fd, eviocSFF(), unsafe.Pointer(&eff)); err != nil {
		return
	}
	dev.ffEffectID = eff.id
	dev.writeFFPlay(1)
}

func (l *linuxSource) StopRumble(id int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	dev := l.findByIDLocked(id)
	if dev == nil || dev.ffEffectID < 0 {
		return
	}
	dev.writeFFPlay(0)
}

func (l *linuxSource) findByIDLocked(id int) *evdevDevice {
	for _, dev := range l.devices {
		if dev.id == id {
			return dev
		}
	}
	return nil
}

func (l *linuxSource) rescanLocked() bool {
	changed := false
	entries, err := os.ReadDir("/dev/input")
	if err != nil {
		return false
	}
	present := map[string]bool{}
	var paths []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "event") {
			continue
		}
		if _, err := strconv.Atoi(name[len("event"):]); err != nil {
			continue
		}
		p := filepath.Join("/dev/input", name)
		present[p] = true
		paths = append(paths, p)
	}
	slices.SortFunc(paths, func(a, b string) int {
		na, _ := strconv.Atoi(strings.TrimPrefix(filepath.Base(a), "event"))
		nb, _ := strconv.Atoi(strings.TrimPrefix(filepath.Base(b), "event"))
		return na - nb
	})

	if l.motions == nil {
		l.motions = map[string]*evdevMotionDevice{}
	}
	for path, motion := range l.motions {
		if !present[path] {
			motion.close()
			delete(l.motions, path)
			changed = true
		}
	}
	for path, dev := range l.devices {
		if !present[path] {
			dev.close()
			delete(l.devices, path)
			changed = true
		}
	}
	for _, path := range paths {
		if _, exists := l.devices[path]; exists {
			continue
		}
		if _, exists := l.motions[path]; exists {
			continue
		}
		if motion := openEvdevMotion(path); motion != nil {
			l.motions[path] = motion
			changed = true
			continue
		}
		dev := openEvdevGamepad(path, l.nextFreeIDLocked())
		if dev != nil {
			l.devices[path] = dev
			changed = true
		}
	}
	l.linkMotionsLocked()
	return changed
}

func (l *linuxSource) nextFreeIDLocked() int {
	used := make(map[int]bool, len(l.devices))
	for _, dev := range l.devices {
		used[dev.id] = true
	}
	for id := 0; ; id++ {
		if !used[id] {
			return id
		}
	}
}

func openEvdevGamepad(path string, id int) *evdevDevice {
	writable := true
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		writable = false
		fd, err = syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
		if err != nil {
			return nil
		}
	}
	var evBits [4]byte
	if err := ioctlBytes(fd, eviocGBit(0, uintptr(len(evBits))), evBits[:]); err != nil {
		_ = syscall.Close(fd)
		return nil
	}
	if !testEvdevBit(evBits[:], evKey) {
		_ = syscall.Close(fd)
		return nil
	}
	var keyBits [(evdevKeyMax / 8) + 1]byte
	if err := ioctlBytes(fd, eviocGBit(evKey, uintptr(len(keyBits))), keyBits[:]); err != nil {
		_ = syscall.Close(fd)
		return nil
	}
	var absBits [(evdevAbsMax / 8) + 1]byte
	if testEvdevBit(evBits[:], evAbs) {
		_ = ioctlBytes(fd, eviocGBit(evAbs, uintptr(len(absBits))), absBits[:])
	}

	var inID evdevInputID
	var vid, pid uint16
	if ioctlPtr(fd, eviocGID(), unsafe.Pointer(&inID)) == nil {
		vid = inID.vendor
		pid = inID.product
	}

	var nameBuf [256]byte
	name := "Gamepad"
	if err := ioctlBytes(fd, eviocGName(uintptr(len(nameBuf))), nameBuf[:]); err == nil {
		if n := strings.TrimRight(string(nameBuf[:]), "\x00"); n != "" {
			name = n
		}
	}
	if strings.HasSuffix(name, " (IMU)") {
		// The separate IMU node is not a gamepad; openEvdevMotion reads it.
		_ = syscall.Close(fd)
		return nil
	}
	phys := evdevString(fd, eviocGPhys(256))

	isGamepad := testEvdevBit(keyBits[:], evdevBtnSouth) ||
		testEvdevBit(keyBits[:], evdevBtnEast) ||
		(testEvdevBit(keyBits[:], evdevBtnJoystick) && testEvdevBit(absBits[:], evdevAbsX) && testEvdevBit(absBits[:], evdevAbsY))
	if !isGamepad && (vid != 0 || pid != 0) && (testEvdevBit(keyBits[:], evdevBtnJoystick) || testEvdevBit(evBits[:], evAbs)) {
		guid := makeSDLGUID(inID.bustype, vid, pid, inID.version)
		if globalMappingDB().lookup(guid, mappingPlatformLinux, false) != nil {
			isGamepad = true
		}
	}
	if !isGamepad {
		_ = syscall.Close(fd)
		return nil
	}

	canRumble := false
	if writable && testEvdevBit(evBits[:], evFF) {
		var ffBits [(ffMax / 8) + 1]byte
		if ioctlBytes(fd, eviocGBit(evFF, uintptr(len(ffBits))), ffBits[:]) == nil && testEvdevBit(ffBits[:], ffRumble) {
			canRumble = true
		}
	}

	absRanges := map[uint16]evdevAxisRange{}
	initialAbs := map[uint16]int32{}
	for code := 0; code <= evdevAbsMax; code++ {
		if code >= evdevAbsMTSlot && code <= evdevAbsMTMax {
			continue
		}
		if !testEvdevBit(absBits[:], code) {
			continue
		}
		var info evdevAbsInfo
		if err := ioctlPtr(fd, eviocGAbs(uintptr(code)), unsafe.Pointer(&info)); err == nil {
			c := uint16(code)
			absRanges[c] = evdevAxisRange{
				minimum: info.minimum,
				maximum: info.maximum,
				flat:    info.flat,
			}
			initialAbs[c] = info.value
		}
	}

	mapper := newEvdevMapper(globalMappingDB(), inID.bustype, vid, pid, inID.version, keyBits[:], absBits[:], absRanges)
	for code, val := range initialAbs {
		mapper.setAbs(code, val)
	}

	dev := &evdevDevice{
		id:         id,
		path:       path,
		fd:         fd,
		name:       name,
		phys:       phys,
		ffEffectID: -1,
		mapper:     mapper,
		state: driver.GamepadState{
			ID:        id,
			Name:      name,
			VendorID:  vid,
			ProductID: pid,
			Family:    driver.GamepadFamily(DetectFamily(vid, pid, name)),
			CanRumble: canRumble,
		},
	}
	dev.resyncKeys()
	dev.mapper.apply(&dev.state)
	return dev
}

// openEvdevMotion opens Linux's separate IMU evdev node, which hid-nintendo
// names "<controller> (IMU)" and reports as ABS_RX/RY/RZ, in units of
// 1/resolution degrees per second.
func openEvdevMotion(path string) *evdevMotionDevice {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil
	}
	ok := false
	defer func() {
		if !ok {
			_ = syscall.Close(fd)
		}
	}()

	var evBits [4]byte
	if ioctlBytes(fd, eviocGBit(0, uintptr(len(evBits))), evBits[:]) != nil || !testEvdevBit(evBits[:], evAbs) {
		return nil
	}
	var absBits [(evdevAbsMax / 8) + 1]byte
	if ioctlBytes(fd, eviocGBit(evAbs, uintptr(len(absBits))), absBits[:]) != nil {
		return nil
	}
	if !testEvdevBit(absBits[:], evdevAbsRX) ||
		!testEvdevBit(absBits[:], evdevAbsRY) ||
		!testEvdevBit(absBits[:], evdevAbsRZ) {
		return nil
	}

	name := evdevString(fd, eviocGName(256))
	parent := evdevMotionParentName(name)
	if parent == name {
		// Read only hid-nintendo's IMU node. Other drivers name theirs
		// differently and report different units.
		return nil
	}

	resolution := 0.0
	for _, code := range []uint16{evdevAbsRX, evdevAbsRY, evdevAbsRZ} {
		var info evdevAbsInfo
		if ioctlPtr(fd, eviocGAbs(uintptr(code)), unsafe.Pointer(&info)) == nil && info.resolution > 0 {
			resolution = float64(info.resolution)
			break
		}
	}
	if resolution <= 0 {
		// hid-nintendo's JC_IMU_GYRO_RES_PER_DPS.
		resolution = 14247
	}

	ok = true
	return &evdevMotionDevice{
		path:       path,
		fd:         fd,
		name:       name,
		phys:       evdevString(fd, eviocGPhys(256)),
		parent:     parent,
		resolution: resolution,
	}
}

func evdevString(fd int, req uintptr) string {
	var buf [256]byte
	if ioctlBytes(fd, req, buf[:]) != nil {
		return ""
	}
	return strings.TrimRight(string(buf[:]), "\x00")
}

func evdevMotionParentName(name string) string {
	return strings.TrimSuffix(name, " (IMU)")
}

// motionFromEvdev converts hid-nintendo's gyroscope values, in units of
// 1/resolution degrees per second, from its controller frame (x forward, y
// left, z up) into the engine's sensor frame (x right, y up, z toward the
// player).
func motionFromEvdev(x, y, z int32, resolution float64) driver.GamepadMotion {
	if resolution <= 0 {
		resolution = 14247
	}
	scale := (math.Pi / 180) / resolution
	return driver.GamepadMotion{
		GyroX:   -float32(float64(y) * scale),
		GyroY:   float32(float64(z) * scale),
		GyroZ:   -float32(float64(x) * scale),
		Present: true,
	}
}

func (m *evdevMotionDevice) drain() bool {
	var events [64]evdevInputEvent
	evSize := int(unsafe.Sizeof(evdevInputEvent{}))
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&events[0])), len(events)*evSize)
	for {
		n, err := syscall.Read(m.fd, buf)
		if err != nil {
			if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EINTR) {
				return true
			}
			return false
		}
		if n <= 0 {
			return true
		}
		count := n / evSize
		for i := range count {
			ev := events[i]
			switch ev.typ {
			case evAbs:
				switch ev.code {
				case evdevAbsRX:
					m.gyro[0] = ev.value
				case evdevAbsRY:
					m.gyro[1] = ev.value
				case evdevAbsRZ:
					m.gyro[2] = ev.value
				}
			case evSyn:
				if ev.code == synReport {
					m.motion = motionFromEvdev(m.gyro[0], m.gyro[1], m.gyro[2], m.resolution)
				}
			}
		}
		if count < len(events) {
			return true
		}
	}
}

func (m *evdevMotionDevice) close() {
	_ = syscall.Close(m.fd)
}

// linkMotionsLocked pairs each IMU node with its gamepad by phys, which
// hid-nintendo gives both input devices, falling back to the IMU name without
// its " (IMU)" suffix.
func (l *linuxSource) linkMotionsLocked() {
	for _, dev := range l.devices {
		dev.motion = nil
	}
	for _, motion := range l.motions {
		for _, dev := range l.devices {
			if dev.motion != nil {
				continue
			}
			if motion.phys != "" && dev.phys != "" && motion.phys == dev.phys {
				dev.motion = motion
				break
			}
			if motion.parent != "" && strings.EqualFold(motion.parent, dev.name) {
				dev.motion = motion
				break
			}
		}
	}
}

func (d *evdevDevice) writeFFPlay(value int32) {
	if d.ffEffectID < 0 {
		return
	}
	ev := evdevInputEvent{
		typ:   evFF,
		code:  uint16(d.ffEffectID),
		value: value,
	}
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&ev)), unsafe.Sizeof(ev))
	_, _ = syscall.Write(d.fd, buf)
}

func (d *evdevDevice) close() {
	if d.ffEffectID >= 0 {
		d.writeFFPlay(0)
		_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, uintptr(d.fd), eviocRMFF(), uintptr(d.ffEffectID))
		d.ffEffectID = -1
	}
	_ = syscall.Close(d.fd)
}

func (d *evdevDevice) resyncKeys() {
	var pressed [(evdevKeyMax / 8) + 1]byte
	if err := ioctlBytes(d.fd, eviocGKey(uintptr(len(pressed))), pressed[:]); err != nil {
		return
	}
	for _, code := range d.mapper.keyCodes {
		if testEvdevBit(pressed[:], int(code)) {
			d.mapper.setKey(code, 1)
		} else {
			d.mapper.setKey(code, 0)
		}
	}
}

func (d *evdevDevice) resyncAbs() {
	for _, code := range d.mapper.absCodes {
		var info evdevAbsInfo
		if err := ioctlPtr(d.fd, eviocGAbs(uintptr(code)), unsafe.Pointer(&info)); err == nil {
			d.mapper.setAbsRange(code, evdevAxisRange{
				minimum: info.minimum,
				maximum: info.maximum,
				flat:    info.flat,
			})
			d.mapper.setAbs(code, info.value)
		}
	}
}

func (d *evdevDevice) drain() bool {
	var events [64]evdevInputEvent
	evSize := int(unsafe.Sizeof(evdevInputEvent{}))
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&events[0])), len(events)*evSize)
	for {
		n, err := syscall.Read(d.fd, buf)
		if err != nil {
			if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EINTR) {
				return true
			}
			return false
		}
		if n <= 0 {
			return true
		}
		count := n / evSize
		for i := range count {
			ev := events[i]
			switch ev.typ {
			case evKey:
				d.mapper.setKey(ev.code, ev.value)
			case evAbs:
				d.mapper.setAbs(ev.code, ev.value)
			case evSyn:
				if ev.code == synDropped {
					d.resyncKeys()
					d.resyncAbs()
				}
			}
		}
		if count < len(events) {
			return true
		}
	}
}

func ioctlBytes(fd int, req uintptr, buf []byte) error {
	if len(buf) == 0 {
		return nil
	}
	return ioctlPtr(fd, req, unsafe.Pointer(&buf[0]))
}

func ioctlPtr(fd int, req uintptr, ptr unsafe.Pointer) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, uintptr(ptr))
	if errno != 0 {
		return errno
	}
	return nil
}
