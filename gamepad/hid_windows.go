//go:build windows && !nsgoandroidhost

package gamepad

import (
	"runtime"
	"slices"
	"strings"
	"structs"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

const (
	winHIDUsagePageGenericDesktop uint16 = 0x01
	winHIDUsagePageButton         uint16 = 0x09

	winHIDUsageJoystick  uint16 = 0x04
	winHIDUsageGamePad   uint16 = 0x05
	winHIDUsageMultiAxis uint16 = 0x08

	winHIDUsageX         uint16 = 0x30
	winHIDUsageY         uint16 = 0x31
	winHIDUsageZ         uint16 = 0x32
	winHIDUsageRx        uint16 = 0x33
	winHIDUsageRy        uint16 = 0x34
	winHIDUsageRz        uint16 = 0x35
	winHIDUsageSlider    uint16 = 0x36
	winHIDUsageDial      uint16 = 0x37
	winHIDUsageHatSwitch uint16 = 0x39

	winRIMTypeHID       uint32  = 2
	winRIDInput         uint32  = 0x10000003
	winRIDIPreparsed    uint32  = 0x20000005
	winRIDIDeviceName   uint32  = 0x20000007
	winRIDIDeviceInfo   uint32  = 0x2000000b
	winRIDEVInputSink   uint32  = 0x00000100
	winRIDEVDevNotify   uint32  = 0x00002000
	winWMInput          uint32  = 0x00FF
	winWMInputDevChange uint32  = 0x00FE
	winGIDCArrival      uintptr = 1
	winGIDCRemoval      uintptr = 2

	winHIDPInput         uintptr = 0
	winHIDPStatusSuccess uint32  = 0x00110000

	winGenericRead    uint32 = 0x80000000
	winGenericWrite   uint32 = 0x40000000
	winFileShareRead  uint32 = 0x00000001
	winFileShareWrite uint32 = 0x00000002
	winOpenExisting   uint32 = 3

	winHWNDMessage = ^uintptr(2) // HWND_MESSAGE = (HWND)-3
)

type winWndClassExW struct {
	_          structs.HostLayout
	size       uint32
	style      uint32
	wndProc    uintptr
	clsExtra   int32
	wndExtra   int32
	instance   uintptr
	icon       uintptr
	cursor     uintptr
	background uintptr
	menuName   *uint16
	className  *uint16
	iconSm     uintptr
}

type winMsg struct {
	_       structs.HostLayout
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	ptX     int32
	ptY     int32
}

type winRawInputDevice struct {
	_         structs.HostLayout
	usagePage uint16
	usage     uint16
	flags     uint32
	target    uintptr
}

type winRawInputDeviceList struct {
	_      structs.HostLayout
	device uintptr
	typ    uint32
}

type winRIDDeviceInfo struct {
	_             structs.HostLayout
	size          uint32
	typ           uint32
	vendorID      uint32
	productID     uint32
	versionNumber uint32
	usagePage     uint16
	usage         uint16
	_pad          [2]uint32
}

type winRawInputHeader struct {
	_      structs.HostLayout
	typ    uint32
	size   uint32
	device uintptr
	param  uintptr
}

type winHIDPCaps struct {
	_                         structs.HostLayout
	usage                     uint16
	usagePage                 uint16
	inputReportByteLength     uint16
	outputReportByteLength    uint16
	featureReportByteLength   uint16
	reserved                  [17]uint16
	numberLinkCollectionNodes uint16
	numberInputButtonCaps     uint16
	numberInputValueCaps      uint16
	numberInputDataIndices    uint16
	numberOutputButtonCaps    uint16
	numberOutputValueCaps     uint16
	numberOutputDataIndices   uint16
	numberFeatureButtonCaps   uint16
	numberFeatureValueCaps    uint16
	numberFeatureDataIndices  uint16
}

type winHIDPButtonCaps struct {
	_               structs.HostLayout
	usagePage       uint16
	reportID        uint8
	isAlias         uint8
	bitField        uint16
	linkCollection  uint16
	linkUsage       uint16
	linkUsagePage   uint16
	isRange         uint8
	isStringRange   uint8
	isDesignatorRng uint8
	isAbsolute      uint8
	reportCount     uint16
	reserved2       uint16
	reserved        [9]uint32
	usageMin        uint16
	usageMax        uint16
	stringMin       uint16
	stringMax       uint16
	designatorMin   uint16
	designatorMax   uint16
	dataIndexMin    uint16
	dataIndexMax    uint16
}

type winHIDPValueCaps struct {
	_               structs.HostLayout
	usagePage       uint16
	reportID        uint8
	isAlias         uint8
	bitField        uint16
	linkCollection  uint16
	linkUsage       uint16
	linkUsagePage   uint16
	isRange         uint8
	isStringRange   uint8
	isDesignatorRng uint8
	isAbsolute      uint8
	hasNull         uint8
	reserved        uint8
	bitSize         uint16
	reportCount     uint16
	reserved2       [5]uint16
	unitsExp        uint32
	units           uint32
	logicalMin      int32
	logicalMax      int32
	physicalMin     int32
	physicalMax     int32
	usageMin        uint16
	usageMax        uint16
	stringMin       uint16
	stringMax       uint16
	designatorMin   uint16
	designatorMax   uint16
	dataIndexMin    uint16
	dataIndexMax    uint16
}

var (
	winUser32   = syscall.NewLazyDLL("user32.dll")
	winKernel32 = syscall.NewLazyDLL("kernel32.dll")
	winHIDDLL   = syscall.NewLazyDLL("hid.dll")

	procRegisterClassExW        = winUser32.NewProc("RegisterClassExW")
	procCreateWindowExW         = winUser32.NewProc("CreateWindowExW")
	procDefWindowProcW          = winUser32.NewProc("DefWindowProcW")
	procGetMessageW             = winUser32.NewProc("GetMessageW")
	procTranslateMessage        = winUser32.NewProc("TranslateMessage")
	procDispatchMessageW        = winUser32.NewProc("DispatchMessageW")
	procRegisterRawInputDevices = winUser32.NewProc("RegisterRawInputDevices")
	procGetRawInputDeviceList   = winUser32.NewProc("GetRawInputDeviceList")
	procGetRawInputDeviceInfoW  = winUser32.NewProc("GetRawInputDeviceInfoW")
	procGetRawInputData         = winUser32.NewProc("GetRawInputData")

	procGetModuleHandleW = winKernel32.NewProc("GetModuleHandleW")
	procCreateFileW      = winKernel32.NewProc("CreateFileW")
	procWriteFile        = winKernel32.NewProc("WriteFile")
	procCloseHandle      = winKernel32.NewProc("CloseHandle")

	procHidPGetCaps             = winHIDDLL.NewProc("HidP_GetCaps")
	procHidPGetButtonCaps       = winHIDDLL.NewProc("HidP_GetButtonCaps")
	procHidPGetValueCaps        = winHIDDLL.NewProc("HidP_GetValueCaps")
	procHidPGetUsages           = winHIDDLL.NewProc("HidP_GetUsages")
	procHidPGetUsageValue       = winHIDDLL.NewProc("HidP_GetUsageValue")
	procHidPGetScaledUsageValue = winHIDDLL.NewProc("HidP_GetScaledUsageValue")
	procHidDGetProductString    = winHIDDLL.NewProc("HidD_GetProductString")
	procHidDGetFeature          = winHIDDLL.NewProc("HidD_GetFeature")
)

type winHIDAxisSpec struct {
	usage      uint16
	usagePage  uint16
	logicalMin int32
	logicalMax int32
	signed     bool
	isHat      bool
}

type winHIDDevice struct {
	handle    uintptr
	id        int
	path      string
	name      string
	vendorID  uint16
	productID uint16
	version   uint16
	bustype   uint16
	bluetooth bool
	guid      string
	direct    directHIDKind

	preparsed  []byte
	numButtons int
	axes       []winHIDAxisSpec
	hats       []winHIDAxisSpec

	ioMu       sync.Mutex
	fileHandle syscall.Handle
	canWrite   bool
	ledR       byte
	ledG       byte
	ledB       byte

	rumbleTimer *time.Timer
	rumbleGen   uint64

	lastRaw     rawGamepadInput
	hasRaw      bool
	directState driver.GamepadState
	hasDirect   bool
	mapping     *controllerMapping
	mappingGen  uint64
	lookedUp    bool
	state       driver.GamepadState
}

type winHIDManager struct {
	startOnce sync.Once
	ready     chan struct{}

	mu       sync.Mutex
	devices  map[uintptr]*winHIDDevice
	watchers map[uint64]func()
	nextW    uint64
	wndProc  uintptr
}

var winHID = &winHIDManager{
	ready:    make(chan struct{}),
	devices:  map[uintptr]*winHIDDevice{},
	watchers: map[uint64]func(){},
}

func (m *winHIDManager) ensureStarted() {
	m.startOnce.Do(func() {
		go m.runLoop()
	})
	<-m.ready
}

func (m *winHIDManager) runLoop() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	signaled := false
	signalReady := func() {
		if !signaled {
			signaled = true
			close(m.ready)
		}
	}
	defer signalReady()

	if procRegisterClassExW.Find() != nil || procCreateWindowExW.Find() != nil ||
		procRegisterRawInputDevices.Find() != nil || procGetRawInputData.Find() != nil ||
		procHidPGetCaps.Find() != nil {
		return
	}

	hInst, _, _ := procGetModuleHandleW.Call(0)
	clsName, err := syscall.UTF16PtrFromString("NSGoGamepadRawInput")
	if err != nil {
		return
	}
	m.wndProc = syscall.NewCallback(m.handleWindowMessage)
	wc := winWndClassExW{
		size:      uint32(unsafe.Sizeof(winWndClassExW{})),
		wndProc:   m.wndProc,
		instance:  hInst,
		className: clsName,
	}
	_, _, _ = procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	hwnd, _, _ := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(clsName)),
		uintptr(unsafe.Pointer(clsName)),
		0, 0, 0, 0, 0,
		winHWNDMessage,
		0,
		hInst,
		0,
	)
	if hwnd == 0 {
		return
	}

	rids := []winRawInputDevice{
		{usagePage: winHIDUsagePageGenericDesktop, usage: winHIDUsageJoystick, flags: winRIDEVInputSink | winRIDEVDevNotify, target: hwnd},
		{usagePage: winHIDUsagePageGenericDesktop, usage: winHIDUsageGamePad, flags: winRIDEVInputSink | winRIDEVDevNotify, target: hwnd},
		{usagePage: winHIDUsagePageGenericDesktop, usage: winHIDUsageMultiAxis, flags: winRIDEVInputSink | winRIDEVDevNotify, target: hwnd},
	}
	ok, _, _ := procRegisterRawInputDevices.Call(
		uintptr(unsafe.Pointer(&rids[0])),
		uintptr(len(rids)),
		unsafe.Sizeof(winRawInputDevice{}),
	)
	if ok == 0 {
		return
	}

	m.enumerateInitialDevices()
	signalReady()

	var msg winMsg
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), hwnd, 0, 0)
		if int32(ret) <= 0 {
			return
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

func (m *winHIDManager) handleWindowMessage(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	switch msg {
	case winWMInput:
		m.onRawInput(lParam)
		return 0
	case winWMInputDevChange:
		switch wParam {
		case winGIDCArrival:
			if m.addDevice(lParam) {
				m.notifyWatchers()
			}
		case winGIDCRemoval:
			if m.removeDevice(lParam) {
				m.notifyWatchers()
			}
		}
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return r
}

func (m *winHIDManager) enumerateInitialDevices() {
	var count uint32
	elemSize := unsafe.Sizeof(winRawInputDeviceList{})
	_, _, _ = procGetRawInputDeviceList.Call(0, uintptr(unsafe.Pointer(&count)), elemSize)
	if count == 0 {
		return
	}
	list := make([]winRawInputDeviceList, count)
	n, _, _ := procGetRawInputDeviceList.Call(uintptr(unsafe.Pointer(&list[0])), uintptr(unsafe.Pointer(&count)), elemSize)
	if n == ^uintptr(0) {
		return
	}
	for _, entry := range list[:int(n)] {
		if entry.typ == winRIMTypeHID {
			m.addDevice(entry.device)
		}
	}
}

func (m *winHIDManager) addDevice(hDevice uintptr) bool {
	if hDevice == 0 {
		return false
	}
	m.mu.Lock()
	if _, exists := m.devices[hDevice]; exists {
		m.mu.Unlock()
		return false
	}
	m.mu.Unlock()

	var info winRIDDeviceInfo
	info.size = uint32(unsafe.Sizeof(info))
	infoSize := info.size
	r, _, _ := procGetRawInputDeviceInfoW.Call(hDevice, uintptr(winRIDIDeviceInfo), uintptr(unsafe.Pointer(&info)), uintptr(unsafe.Pointer(&infoSize)))
	if r == ^uintptr(0) || info.typ != winRIMTypeHID {
		return false
	}
	if info.usagePage != winHIDUsagePageGenericDesktop ||
		(info.usage != winHIDUsageJoystick && info.usage != winHIDUsageGamePad && info.usage != winHIDUsageMultiAxis) {
		return false
	}

	path := queryRawInputDevicePath(hDevice)
	if path != "" && isXInputDevicePath(path) {
		// Skip XInput devices; XInputGetState already handles them in slots 0..3.
		return false
	}

	preparsed := queryRawInputPreparsed(hDevice)
	if len(preparsed) == 0 {
		return false
	}

	vid := uint16(info.vendorID)
	pid := uint16(info.productID)
	ver := uint16(info.versionNumber)
	bt := isWindowsBluetoothHIDPath(path)
	bustype := busUSB
	if bt {
		bustype = busBluetooth
	}

	fh, canWrite := openWindowsHIDFile(path)
	name := ""
	if fh != syscall.InvalidHandle {
		name = queryHIDProductString(fh)
	}
	if name == "" {
		name = defaultControllerName(vid, pid)
	}

	direct := classifyDirectHID(vid, pid)
	numButtons, axes, hats := parseHIDCaps(preparsed)

	m.mu.Lock()
	if _, exists := m.devices[hDevice]; exists {
		m.mu.Unlock()
		if fh != syscall.InvalidHandle {
			_, _, _ = procCloseHandle.Call(uintptr(fh))
		}
		return false
	}
	id := m.nextFreeIDLocked()
	ledR, ledG, ledB := defaultSonyLightBar(id - xinputMaxUsers)
	canRumble := canWrite && (direct == directHIDDualShock4 || direct == directHIDDualSense)
	dev := &winHIDDevice{
		handle:     hDevice,
		id:         id,
		path:       path,
		name:       name,
		vendorID:   vid,
		productID:  pid,
		version:    ver,
		bustype:    bustype,
		bluetooth:  bt,
		guid:       makeSDLGUID(bustype, vid, pid, ver),
		direct:     direct,
		preparsed:  preparsed,
		numButtons: numButtons,
		axes:       axes,
		hats:       hats,
		fileHandle: fh,
		canWrite:   canWrite,
		ledR:       ledR,
		ledG:       ledG,
		ledB:       ledB,
		state: driver.GamepadState{
			ID:        id,
			Name:      name,
			VendorID:  vid,
			ProductID: pid,
			Family:    driver.GamepadFamily(DetectFamily(vid, pid, name)),
			CanRumble: canRumble,
			Mapped:    direct != directHIDNone,
		},
	}
	dev.refreshMappingLocked()
	m.devices[hDevice] = dev
	m.mu.Unlock()

	// Initialize Bluetooth extended reports / Switch Pro USB handshake outside the lock.
	dev.initializeDevice()
	return true
}

func (m *winHIDManager) removeDevice(hDevice uintptr) bool {
	m.mu.Lock()
	dev, ok := m.devices[hDevice]
	if !ok {
		m.mu.Unlock()
		return false
	}
	delete(m.devices, hDevice)
	if dev.rumbleTimer != nil {
		dev.rumbleTimer.Stop()
		dev.rumbleTimer = nil
	}
	dev.rumbleGen++
	dev.canWrite = false
	m.mu.Unlock()

	dev.closeFile()
	return true
}

func (d *winHIDDevice) closeFile() {
	d.ioMu.Lock()
	fh := d.fileHandle
	d.fileHandle = syscall.InvalidHandle
	if fh != syscall.InvalidHandle {
		_, _, _ = procCloseHandle.Call(uintptr(fh))
	}
	d.ioMu.Unlock()
}

func (d *winHIDDevice) writeReport(pkt []byte) {
	if len(pkt) == 0 {
		return
	}
	d.ioMu.Lock()
	defer d.ioMu.Unlock()
	if d.fileHandle == syscall.InvalidHandle {
		return
	}
	writeWindowsHID(d.fileHandle, pkt)
}

func (m *winHIDManager) nextFreeIDLocked() int {
	used := make(map[int]bool, len(m.devices))
	for _, dev := range m.devices {
		used[dev.id] = true
	}
	for id := xinputMaxUsers; ; id++ {
		if !used[id] {
			return id
		}
	}
}

func (m *winHIDManager) onRawInput(lParam uintptr) {
	var size uint32
	hdrSize := unsafe.Sizeof(winRawInputHeader{})
	r, _, _ := procGetRawInputData.Call(lParam, uintptr(winRIDInput), 0, uintptr(unsafe.Pointer(&size)), hdrSize)
	if r != 0 || size < uint32(hdrSize)+8 {
		return
	}
	buf := make([]byte, size)
	r, _, _ = procGetRawInputData.Call(lParam, uintptr(winRIDInput), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), hdrSize)
	if r == ^uintptr(0) || r < hdrSize+8 {
		return
	}
	hdr := (*winRawInputHeader)(unsafe.Pointer(&buf[0]))
	if hdr.typ != winRIMTypeHID {
		return
	}
	sizeHID := *(*uint32)(unsafe.Pointer(&buf[hdrSize]))
	count := *(*uint32)(unsafe.Pointer(&buf[hdrSize+4]))
	if sizeHID == 0 || count == 0 {
		return
	}
	dataStart := int(hdrSize) + 8
	m.mu.Lock()
	dev := m.devices[hdr.device]
	if dev != nil {
		for i := range int(count) {
			off := dataStart + i*int(sizeHID)
			end := off + int(sizeHID)
			if end > len(buf) {
				break
			}
			dev.processReportLocked(buf[off:end])
		}
	}
	m.mu.Unlock()
}

func (d *winHIDDevice) initializeDevice() {
	d.ioMu.Lock()
	defer d.ioMu.Unlock()
	if d.fileHandle == syscall.InvalidHandle {
		return
	}
	switch d.direct {
	case directHIDDualShock4:
		if d.bluetooth {
			// Reading feature report 0x02 switches DualShock 4 over BT to full 0x11 reports.
			var feat [37]byte
			feat[0] = 0x02
			_, _, _ = procHidDGetFeature.Call(uintptr(d.fileHandle), uintptr(unsafe.Pointer(&feat[0])), uintptr(len(feat)))
		}
		if d.canWrite {
			pkt := buildDualShock4OutputReport(d.bluetooth, 0, 0, d.ledR, d.ledG, d.ledB)
			writeWindowsHID(d.fileHandle, pkt)
		}
	case directHIDDualSense:
		if d.bluetooth {
			// Reading feature report 0x05 switches DualSense over BT to full 0x31 reports.
			var feat [41]byte
			feat[0] = 0x05
			_, _, _ = procHidDGetFeature.Call(uintptr(d.fileHandle), uintptr(unsafe.Pointer(&feat[0])), uintptr(len(feat)))
		}
		if d.canWrite {
			pkt := buildDualSenseOutputReport(d.bluetooth, 0, 0, d.ledR, d.ledG, d.ledB)
			writeWindowsHID(d.fileHandle, pkt)
		}
	case directHIDSwitchPro:
		if !d.bluetooth && d.canWrite {
			for _, pkt := range buildSwitchProInitPackets() {
				writeWindowsHID(d.fileHandle, pkt)
			}
		}
	}
}

func (d *winHIDDevice) refreshMappingLocked() {
	db := globalMappingDB()
	gen := db.generation()
	if d.lookedUp && d.mappingGen == gen {
		return
	}
	d.mappingGen = gen
	d.lookedUp = true
	if d.direct != directHIDNone {
		// Direct native parsers (DS4, DualSense, Switch Pro) are used unless the
		// app explicitly registered a user override via AddMappings.
		d.mapping = db.lookupUserOnly(d.guid, mappingPlatformWindows, true)
		return
	}
	d.mapping = db.lookup(d.guid, mappingPlatformWindows, true)
}

func (d *winHIDDevice) processReportLocked(report []byte) {
	if len(report) == 0 {
		return
	}
	switch d.direct {
	case directHIDDualShock4:
		if parsed, ok := parseDualShock4Report(report); ok {
			d.bluetooth = parsed.bluetooth
			d.directState = parsed.state
			d.hasDirect = true
			d.lastRaw = parsed.raw
			d.hasRaw = true
			d.applyLatestLocked()
			return
		}
	case directHIDDualSense:
		if parsed, ok := parseDualSenseReport(report); ok {
			d.bluetooth = parsed.bluetooth
			d.directState = parsed.state
			d.hasDirect = true
			d.lastRaw = parsed.raw
			d.hasRaw = true
			d.applyLatestLocked()
			return
		}
	case directHIDSwitchPro:
		if st, raw, ok := parseSwitchProReport(report); ok {
			if len(report) > 0 && report[0] == 0x21 && d.hasDirect {
				st.Motion = d.directState.Motion
			}
			d.directState = st
			d.hasDirect = true
			d.lastRaw = raw
			d.hasRaw = true
			d.applyLatestLocked()
			return
		}
	}

	raw := d.parseGenericHIDReport(report)
	d.lastRaw = raw
	d.hasRaw = true
	d.applyLatestLocked()
}

func (d *winHIDDevice) applyLatestLocked() {
	d.refreshMappingLocked()
	switch {
	case d.mapping != nil:
		if d.hasRaw {
			d.mapping.apply(d.lastRaw, &d.state)
		} else {
			d.state.Mapped = true
		}
	case d.direct != directHIDNone:
		d.state.Mapped = true
		if d.hasDirect {
			d.state.Buttons = d.directState.Buttons
			d.state.Axes = d.directState.Axes
		}
	case d.hasRaw:
		copyRawUnmapped(d.lastRaw, &d.state)
	default:
		d.state.Mapped = false
	}
	// A user mapping override changes buttons and axes only; motion still comes
	// from the native report.
	if d.hasDirect {
		d.state.Motion = d.directState.Motion
	}
}

func (d *winHIDDevice) parseGenericHIDReport(report []byte) rawGamepadInput {
	raw := rawGamepadInput{
		Buttons: make([]float32, d.numButtons),
		Axes:    make([]float32, len(d.axes)),
		Hats:    make([]uint8, len(d.hats)),
	}
	if len(d.preparsed) == 0 || len(report) == 0 {
		return raw
	}
	pp := uintptr(unsafe.Pointer(&d.preparsed[0]))
	repPtr := uintptr(unsafe.Pointer(&report[0]))
	repLen := uintptr(len(report))

	if d.numButtons > 0 {
		usageList := make([]uint16, d.numButtons)
		usageLen := uint32(len(usageList))
		st, _, _ := procHidPGetUsages.Call(
			winHIDPInput,
			uintptr(winHIDUsagePageButton),
			0,
			uintptr(unsafe.Pointer(&usageList[0])),
			uintptr(unsafe.Pointer(&usageLen)),
			pp,
			repPtr,
			repLen,
		)
		if uint32(st) == winHIDPStatusSuccess {
			for _, u := range usageList[:min(int(usageLen), len(usageList))] {
				if u >= 1 && int(u-1) < len(raw.Buttons) {
					raw.Buttons[u-1] = 1
				}
			}
		}
	}

	for i, ax := range d.axes {
		if ax.signed && procHidPGetScaledUsageValue.Find() == nil {
			var sv int32
			st, _, _ := procHidPGetScaledUsageValue.Call(
				winHIDPInput,
				uintptr(ax.usagePage),
				0,
				uintptr(ax.usage),
				uintptr(unsafe.Pointer(&sv)),
				pp,
				repPtr,
				repLen,
			)
			if uint32(st) == winHIDPStatusSuccess {
				raw.Axes[i] = normalizeHIDAxis(sv, ax.logicalMin, ax.logicalMax)
			}
		} else {
			var uv uint32
			st, _, _ := procHidPGetUsageValue.Call(
				winHIDPInput,
				uintptr(ax.usagePage),
				0,
				uintptr(ax.usage),
				uintptr(unsafe.Pointer(&uv)),
				pp,
				repPtr,
				repLen,
			)
			if uint32(st) == winHIDPStatusSuccess {
				raw.Axes[i] = normalizeHIDAxis(int32(uv), ax.logicalMin, ax.logicalMax)
			}
		}
	}

	for i, hat := range d.hats {
		var uv uint32
		st, _, _ := procHidPGetUsageValue.Call(
			winHIDPInput,
			uintptr(hat.usagePage),
			0,
			uintptr(hat.usage),
			uintptr(unsafe.Pointer(&uv)),
			pp,
			repPtr,
			repLen,
		)
		if uint32(st) == winHIDPStatusSuccess {
			raw.Hats[i] = hidHatToSDL(int32(uv), hat.logicalMin, hat.logicalMax)
		}
	}
	return raw
}

func (m *winHIDManager) poll() []driver.GamepadState {
	m.ensureStarted()
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.devices) == 0 {
		return nil
	}
	out := make([]driver.GamepadState, 0, len(m.devices))
	for _, dev := range m.devices {
		dev.applyLatestLocked()
		out = append(out, dev.state)
	}
	return out
}

func (m *winHIDManager) watch(onChange func()) func() {
	if onChange == nil {
		return func() {}
	}
	m.ensureStarted()
	m.mu.Lock()
	m.nextW++
	id := m.nextW
	m.watchers[id] = onChange
	m.mu.Unlock()
	return sync.OnceFunc(func() {
		m.mu.Lock()
		delete(m.watchers, id)
		m.mu.Unlock()
	})
}

func (m *winHIDManager) notifyWatchers() {
	m.mu.Lock()
	ws := make([]func(), 0, len(m.watchers))
	for _, fn := range m.watchers {
		ws = append(ws, fn)
	}
	m.mu.Unlock()
	for _, fn := range ws {
		fn()
	}
}

func (m *winHIDManager) findByIDLocked(id int) *winHIDDevice {
	for _, dev := range m.devices {
		if dev.id == id {
			return dev
		}
	}
	return nil
}

func (m *winHIDManager) rumble(id int, lowFreq, highFreq float32, duration time.Duration) {
	m.mu.Lock()
	dev := m.findByIDLocked(id)
	if dev == nil || !dev.canWrite {
		m.mu.Unlock()
		return
	}
	if dev.rumbleTimer != nil {
		dev.rumbleTimer.Stop()
		dev.rumbleTimer = nil
	}
	dev.rumbleGen++
	gen := dev.rumbleGen
	pkt := dev.buildRumblePacketLocked(lowFreq, highFreq)
	if duration > 0 && (lowFreq > 0 || highFreq > 0) && len(pkt) > 0 {
		dev.rumbleTimer = time.AfterFunc(duration, func() {
			m.mu.Lock()
			cur := m.findByIDLocked(id)
			if cur == nil || cur.rumbleGen != gen || !cur.canWrite {
				m.mu.Unlock()
				return
			}
			cur.rumbleTimer = nil
			stopPkt := cur.buildRumblePacketLocked(0, 0)
			m.mu.Unlock()
			cur.writeReport(stopPkt)
		})
	}
	m.mu.Unlock()

	dev.writeReport(pkt)
}

func (m *winHIDManager) stopRumble(id int) {
	m.mu.Lock()
	dev := m.findByIDLocked(id)
	if dev == nil || !dev.canWrite {
		m.mu.Unlock()
		return
	}
	if dev.rumbleTimer != nil {
		dev.rumbleTimer.Stop()
		dev.rumbleTimer = nil
	}
	dev.rumbleGen++
	pkt := dev.buildRumblePacketLocked(0, 0)
	m.mu.Unlock()

	dev.writeReport(pkt)
}

func (d *winHIDDevice) buildRumblePacketLocked(lowFreq, highFreq float32) []byte {
	switch d.direct {
	case directHIDDualShock4:
		return buildDualShock4OutputReport(d.bluetooth, lowFreq, highFreq, d.ledR, d.ledG, d.ledB)
	case directHIDDualSense:
		return buildDualSenseOutputReport(d.bluetooth, lowFreq, highFreq, d.ledR, d.ledG, d.ledB)
	default:
		return nil
	}
}

func queryRawInputDevicePath(hDevice uintptr) string {
	var chars uint32
	_, _, _ = procGetRawInputDeviceInfoW.Call(hDevice, uintptr(winRIDIDeviceName), 0, uintptr(unsafe.Pointer(&chars)))
	if chars == 0 || chars > 4096 {
		return ""
	}
	buf := make([]uint16, chars)
	r, _, _ := procGetRawInputDeviceInfoW.Call(hDevice, uintptr(winRIDIDeviceName), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&chars)))
	if r == ^uintptr(0) {
		return ""
	}
	return syscall.UTF16ToString(buf)
}

func queryRawInputPreparsed(hDevice uintptr) []byte {
	var size uint32
	_, _, _ = procGetRawInputDeviceInfoW.Call(hDevice, uintptr(winRIDIPreparsed), 0, uintptr(unsafe.Pointer(&size)))
	if size == 0 || size > 1<<20 {
		return nil
	}
	buf := make([]byte, size)
	r, _, _ := procGetRawInputDeviceInfoW.Call(hDevice, uintptr(winRIDIPreparsed), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)))
	if r == ^uintptr(0) {
		return nil
	}
	return buf
}

func openWindowsHIDFile(path string) (syscall.Handle, bool) {
	if path == "" {
		return syscall.InvalidHandle, false
	}
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return syscall.InvalidHandle, false
	}
	h, _, _ := procCreateFileW.Call(
		uintptr(unsafe.Pointer(p)),
		uintptr(winGenericRead|winGenericWrite),
		uintptr(winFileShareRead|winFileShareWrite),
		0,
		uintptr(winOpenExisting),
		0,
		0,
	)
	if syscall.Handle(h) != syscall.InvalidHandle {
		return syscall.Handle(h), true
	}
	// Fall back to metadata-only handle so HidD_GetProductString still works.
	h, _, _ = procCreateFileW.Call(
		uintptr(unsafe.Pointer(p)),
		0,
		uintptr(winFileShareRead|winFileShareWrite),
		0,
		uintptr(winOpenExisting),
		0,
		0,
	)
	return syscall.Handle(h), false
}

func queryHIDProductString(h syscall.Handle) string {
	if h == syscall.InvalidHandle || procHidDGetProductString.Find() != nil {
		return ""
	}
	var buf [128]uint16
	ok, _, _ := procHidDGetProductString.Call(uintptr(h), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)*2))
	if ok == 0 {
		return ""
	}
	return strings.TrimSpace(syscall.UTF16ToString(buf[:]))
}

func writeWindowsHID(h syscall.Handle, data []byte) {
	if h == syscall.InvalidHandle || len(data) == 0 {
		return
	}
	var written uint32
	_, _, _ = procWriteFile.Call(
		uintptr(h),
		uintptr(unsafe.Pointer(&data[0])),
		uintptr(len(data)),
		uintptr(unsafe.Pointer(&written)),
		0,
	)
}

func parseHIDCaps(preparsed []byte) (numButtons int, axes []winHIDAxisSpec, hats []winHIDAxisSpec) {
	if len(preparsed) == 0 {
		return 0, nil, nil
	}
	pp := uintptr(unsafe.Pointer(&preparsed[0]))
	var caps winHIDPCaps
	st, _, _ := procHidPGetCaps.Call(pp, uintptr(unsafe.Pointer(&caps)))
	if uint32(st) != winHIDPStatusSuccess {
		return 0, nil, nil
	}

	if caps.numberInputButtonCaps > 0 {
		bcaps := make([]winHIDPButtonCaps, caps.numberInputButtonCaps)
		n := caps.numberInputButtonCaps
		st, _, _ := procHidPGetButtonCaps.Call(winHIDPInput, uintptr(unsafe.Pointer(&bcaps[0])), uintptr(unsafe.Pointer(&n)), pp)
		if uint32(st) == winHIDPStatusSuccess {
			for _, bc := range bcaps[:n] {
				if bc.usagePage != winHIDUsagePageButton {
					continue
				}
				if bc.isRange != 0 {
					if int(bc.usageMax) > numButtons {
						numButtons = int(bc.usageMax)
					}
				} else if int(bc.usageMin) > numButtons {
					numButtons = int(bc.usageMin)
				}
			}
		}
	}

	if caps.numberInputValueCaps > 0 {
		vcaps := make([]winHIDPValueCaps, caps.numberInputValueCaps)
		n := caps.numberInputValueCaps
		st, _, _ := procHidPGetValueCaps.Call(winHIDPInput, uintptr(unsafe.Pointer(&vcaps[0])), uintptr(unsafe.Pointer(&n)), pp)
		if uint32(st) == winHIDPStatusSuccess {
			seenUsage := map[uint16]bool{}
			for _, vc := range vcaps[:n] {
				if vc.usagePage != winHIDUsagePageGenericDesktop {
					continue
				}
				uMin, uMax := vc.usageMin, vc.usageMin
				if vc.isRange != 0 {
					uMax = vc.usageMax
				}
				lMin, lMax := vc.logicalMin, vc.logicalMax
				if lMax == 0 && lMin == 0 && vc.bitSize > 0 && vc.bitSize <= 16 {
					lMax = (1 << vc.bitSize) - 1
				}
				if lMax < lMin && vc.bitSize > 0 && vc.bitSize <= 16 {
					lMin = 0
					lMax = (1 << vc.bitSize) - 1
				}
				for u32 := uint32(uMin); u32 <= uint32(uMax); u32++ {
					u := uint16(u32)
					if seenUsage[u] {
						continue
					}
					switch u {
					case winHIDUsageHatSwitch:
						seenUsage[u] = true
						hats = append(hats, winHIDAxisSpec{
							usage:      u,
							usagePage:  vc.usagePage,
							logicalMin: lMin,
							logicalMax: lMax,
							isHat:      true,
						})
					case winHIDUsageX, winHIDUsageY, winHIDUsageZ, winHIDUsageRx, winHIDUsageRy, winHIDUsageRz, winHIDUsageSlider, winHIDUsageDial:
						seenUsage[u] = true
						axes = append(axes, winHIDAxisSpec{
							usage:      u,
							usagePage:  vc.usagePage,
							logicalMin: lMin,
							logicalMax: lMax,
							signed:     lMin < 0,
						})
					}
				}
			}
		}
	}

	// Sort axes in standard HID Generic Desktop usage order (X, Y, Z, Rx, Ry, Rz, Slider, Dial)
	// matching DirectInput/SDL2 Windows axis ordering.
	slices.SortFunc(axes, func(a, b winHIDAxisSpec) int {
		return int(a.usage) - int(b.usage)
	})
	return numButtons, axes, hats
}

func isWindowsBluetoothHIDPath(path string) bool {
	upper := strings.ToUpper(path)
	return strings.Contains(upper, "BTHENUM") ||
		strings.Contains(upper, "BTHLE") ||
		strings.Contains(upper, "00001124-0000-1000-8000-00805F9B34FB")
}

func defaultControllerName(vid, pid uint16) string {
	switch classifyDirectHID(vid, pid) {
	case directHIDDualShock4:
		return "DualShock 4 Wireless Controller"
	case directHIDDualSense:
		if pid == pidDualSenseEdge {
			return "DualSense Edge Wireless Controller"
		}
		return "DualSense Wireless Controller"
	case directHIDSwitchPro:
		return "Pro Controller"
	default:
		return "HID Gamepad"
	}
}
