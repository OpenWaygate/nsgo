package gamepad

import (
	"encoding/binary"
	"encoding/hex"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

// SDL hat bitmask constants (matching SDL_HAT_*).
const (
	hatCentered uint8 = 0
	hatUp       uint8 = 1
	hatRight    uint8 = 2
	hatDown     uint8 = 4
	hatLeft     uint8 = 8
)

// Common SDL GUID bus type values (matching Linux BUS_* / SDL_HARDWARE_BUS_*).
const (
	busUSB       uint16 = 0x0003
	busBluetooth uint16 = 0x0005
)

// Canonical platform names in SDL GameControllerDB lines.
const (
	mappingPlatformWindows = "Windows"
	mappingPlatformLinux   = "Linux"
	mappingPlatformWeb     = "Web"
	mappingPlatformMacOS   = "Mac OS X"
	mappingPlatformAndroid = "Android"
	mappingPlatformIOS     = "iOS"
)

type sourceKind uint8

const (
	sourceButton sourceKind = iota + 1
	sourceAxis
	sourceHat
)

type axisHalf int8

const (
	axisFull axisHalf = 0
	axisPos  axisHalf = 1
	axisNeg  axisHalf = -1
)

type inputSource struct {
	kind   sourceKind
	index  int
	mask   uint8 // hat bitmask when kind == sourceHat
	half   axisHalf
	invert bool
}

type targetKind uint8

const (
	targetButton targetKind = iota + 1
	targetAxis
)

type controlBinding struct {
	targetKind targetKind
	button     Button
	axis       Axis
	targetHalf axisHalf
	src        inputSource
}

type controllerMapping struct {
	guid     string
	name     string
	platform string
	bustype  uint16
	vendor   uint16
	product  uint16
	version  uint16
	bindings []controlBinding
}

// rawGamepadInput holds normalized, unmapped device inputs before a
// controllerMapping translates them to the W3C Standard Gamepad layout.
type rawGamepadInput struct {
	Buttons []float32 // values in [0, 1]
	Axes    []float32 // values in [-1, 1]
	Hats    []uint8   // SDL hat bitmasks (hatUp|hatRight|hatDown|hatLeft)
}

type mappingKey struct {
	guid     string
	platform string
}

type mappingBusVIDPIDVer struct {
	platform string
	bustype  uint16
	vendor   uint16
	product  uint16
	version  uint16
}

type mappingBusVIDPID struct {
	platform string
	bustype  uint16
	vendor   uint16
	product  uint16
}

type mappingVIDPID struct {
	platform string
	vendor   uint16
	product  uint16
}

type mappingTable struct {
	exact    map[mappingKey]*controllerMapping
	byBusVer map[mappingBusVIDPIDVer]*controllerMapping
	byBus    map[mappingBusVIDPID]*controllerMapping
	byVIDPID map[mappingVIDPID]*controllerMapping
}

func newMappingTable() *mappingTable {
	return &mappingTable{
		exact:    map[mappingKey]*controllerMapping{},
		byBusVer: map[mappingBusVIDPIDVer]*controllerMapping{},
		byBus:    map[mappingBusVIDPID]*controllerMapping{},
		byVIDPID: map[mappingVIDPID]*controllerMapping{},
	}
}

func (t *mappingTable) add(m *controllerMapping) {
	t.exact[mappingKey{guid: m.guid, platform: m.platform}] = m
	if m.vendor != 0 || m.product != 0 {
		t.byBusVer[mappingBusVIDPIDVer{
			platform: m.platform,
			bustype:  m.bustype,
			vendor:   m.vendor,
			product:  m.product,
			version:  m.version,
		}] = m
		t.byBus[mappingBusVIDPID{
			platform: m.platform,
			bustype:  m.bustype,
			vendor:   m.vendor,
			product:  m.product,
		}] = m
		t.byVIDPID[mappingVIDPID{
			platform: m.platform,
			vendor:   m.vendor,
			product:  m.product,
		}] = m
	}
}

func (t *mappingTable) lookupForPlatform(guid string, bustype, vendor, product, version uint16, platform string, allowBusFallback bool) *controllerMapping {
	if m := t.exact[mappingKey{guid: guid, platform: platform}]; m != nil {
		return m
	}
	if vendor != 0 || product != 0 {
		if m := t.byBusVer[mappingBusVIDPIDVer{
			platform: platform,
			bustype:  bustype,
			vendor:   vendor,
			product:  product,
			version:  version,
		}]; m != nil {
			return m
		}
		if m := t.byBus[mappingBusVIDPID{
			platform: platform,
			bustype:  bustype,
			vendor:   vendor,
			product:  product,
		}]; m != nil {
			return m
		}
		if allowBusFallback {
			if m := t.byVIDPID[mappingVIDPID{
				platform: platform,
				vendor:   vendor,
				product:  product,
			}]; m != nil {
				return m
			}
		}
	}
	return nil
}

type mappingDB struct {
	mu      sync.RWMutex
	builtin *mappingTable
	user    *mappingTable
	gen     atomic.Uint64
}

func newMappingDB() *mappingDB {
	return &mappingDB{
		builtin: newMappingTable(),
		user:    newMappingTable(),
	}
}

func (db *mappingDB) addLines(text string, user bool) int {
	var parsed []*controllerMapping
	for line := range strings.SplitSeq(text, "\n") {
		if m, ok := parseMappingLine(line); ok {
			parsed = append(parsed, m)
		}
	}
	if len(parsed) == 0 {
		return 0
	}
	db.mu.Lock()
	tbl := db.builtin
	if user {
		tbl = db.user
	}
	for _, m := range parsed {
		tbl.add(m)
	}
	db.mu.Unlock()
	if user {
		db.gen.Add(1)
	}
	return len(parsed)
}

func (db *mappingDB) lookup(guid, platform string, allowBusFallback bool) *controllerMapping {
	guid = strings.ToLower(strings.TrimSpace(guid))
	bustype, vendor, product, version, ok := parseSDLGUID(guid)
	if !ok {
		return nil
	}
	platform = normalizePlatform(platform)
	db.mu.RLock()
	defer db.mu.RUnlock()

	// User mappings always take precedence over built-in mappings.
	if platform != "" {
		if m := db.user.lookupForPlatform(guid, bustype, vendor, product, version, platform, allowBusFallback); m != nil {
			return m
		}
	}
	if m := db.user.lookupForPlatform(guid, bustype, vendor, product, version, "", allowBusFallback); m != nil {
		return m
	}

	if platform != "" {
		if m := db.builtin.lookupForPlatform(guid, bustype, vendor, product, version, platform, allowBusFallback); m != nil {
			return m
		}
	}
	return db.builtin.lookupForPlatform(guid, bustype, vendor, product, version, "", allowBusFallback)
}

func (db *mappingDB) lookupUserOnly(guid, platform string, allowBusFallback bool) *controllerMapping {
	guid = strings.ToLower(strings.TrimSpace(guid))
	bustype, vendor, product, version, ok := parseSDLGUID(guid)
	if !ok {
		return nil
	}
	platform = normalizePlatform(platform)
	db.mu.RLock()
	defer db.mu.RUnlock()
	if platform != "" {
		if m := db.user.lookupForPlatform(guid, bustype, vendor, product, version, platform, allowBusFallback); m != nil {
			return m
		}
	}
	return db.user.lookupForPlatform(guid, bustype, vendor, product, version, "", allowBusFallback)
}

func (db *mappingDB) generation() uint64 {
	return db.gen.Load()
}

var (
	defaultDBOnce sync.Once
	defaultDB     *mappingDB
)

func globalMappingDB() *mappingDB {
	defaultDBOnce.Do(func() {
		db := newMappingDB()
		loadBuiltinMappings(db)
		defaultDB = db
	})
	return defaultDB
}

// AddMappings parses SDL GameControllerDB mapping lines from text and adds
// them to the controller mapping database, overriding any built-in or earlier
// entries for the same GUID and platform. Blank lines and lines starting with
// '#' are ignored. Entries with a platform: field apply only to that platform;
// entries without one apply on any platform. Returns the number of valid
// mappings added or updated.
func AddMappings(text string) int {
	return globalMappingDB().addLines(text, true)
}

// makeSDLGUID encodes bus type, USB vendor ID, product ID and version into the
// 32-character lowercase hexadecimal SDL GameControllerDB GUID format.
func makeSDLGUID(bustype, vendor, product, version uint16) string {
	var b [16]byte
	binary.LittleEndian.PutUint16(b[0:2], bustype)
	binary.LittleEndian.PutUint16(b[4:6], vendor)
	binary.LittleEndian.PutUint16(b[8:10], product)
	binary.LittleEndian.PutUint16(b[12:14], version)
	return hex.EncodeToString(b[:])
}

func parseSDLGUID(guid string) (bustype, vendor, product, version uint16, ok bool) {
	if len(guid) != 32 {
		return 0, 0, 0, 0, false
	}
	var b [16]byte
	if _, err := hex.Decode(b[:], []byte(guid)); err != nil {
		return 0, 0, 0, 0, false
	}
	return binary.LittleEndian.Uint16(b[0:2]),
		binary.LittleEndian.Uint16(b[4:6]),
		binary.LittleEndian.Uint16(b[8:10]),
		binary.LittleEndian.Uint16(b[12:14]),
		true
}

func normalizePlatform(p string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "":
		return ""
	case "windows", "win32":
		return mappingPlatformWindows
	case "linux":
		return mappingPlatformLinux
	case "web", "browser", "emscripten":
		return mappingPlatformWeb
	case "mac os x", "macos", "darwin", "osx":
		return mappingPlatformMacOS
	case "android":
		return mappingPlatformAndroid
	case "ios":
		return mappingPlatformIOS
	default:
		return strings.TrimSpace(p)
	}
}

func parseMappingLine(line string) (*controllerMapping, bool) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return nil, false
	}
	parts := strings.Split(line, ",")
	if len(parts) < 3 {
		return nil, false
	}
	guid := strings.ToLower(strings.TrimSpace(parts[0]))
	bustype, vendor, product, version, ok := parseSDLGUID(guid)
	if !ok {
		return nil, false
	}
	m := &controllerMapping{
		guid:    guid,
		name:    strings.TrimSpace(parts[1]),
		bustype: bustype,
		vendor:  vendor,
		product: product,
		version: version,
	}
	for _, field := range parts[2:] {
		field = strings.TrimSpace(field)
		if field == "" {
			continue
		}
		key, val, found := strings.Cut(field, ":")
		if !found {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		if key == "" || val == "" {
			continue
		}
		if strings.EqualFold(key, "platform") {
			m.platform = normalizePlatform(val)
			continue
		}
		b, ok := parseControlBinding(key, val)
		if ok {
			m.bindings = append(m.bindings, b)
		}
	}
	if len(m.bindings) == 0 {
		return nil, false
	}
	return m, true
}

func parseControlBinding(key, val string) (controlBinding, bool) {
	var targetHalf axisHalf
	if strings.HasPrefix(key, "+") {
		targetHalf = axisPos
		key = key[1:]
	} else if strings.HasPrefix(key, "-") {
		targetHalf = axisNeg
		key = key[1:]
	}

	var b controlBinding
	switch strings.ToLower(key) {
	case "a":
		b.targetKind, b.button = targetButton, ButtonSouth
	case "b":
		b.targetKind, b.button = targetButton, ButtonEast
	case "x":
		b.targetKind, b.button = targetButton, ButtonWest
	case "y":
		b.targetKind, b.button = targetButton, ButtonNorth
	case "leftshoulder":
		b.targetKind, b.button = targetButton, ButtonLB
	case "rightshoulder":
		b.targetKind, b.button = targetButton, ButtonRB
	case "lefttrigger":
		b.targetKind, b.button = targetButton, ButtonLT
	case "righttrigger":
		b.targetKind, b.button = targetButton, ButtonRT
	case "back":
		b.targetKind, b.button = targetButton, ButtonBack
	case "start":
		b.targetKind, b.button = targetButton, ButtonStart
	case "leftstick":
		b.targetKind, b.button = targetButton, ButtonLeftStick
	case "rightstick":
		b.targetKind, b.button = targetButton, ButtonRightStick
	case "dpup":
		b.targetKind, b.button = targetButton, ButtonDPadUp
	case "dpdown":
		b.targetKind, b.button = targetButton, ButtonDPadDown
	case "dpleft":
		b.targetKind, b.button = targetButton, ButtonDPadLeft
	case "dpright":
		b.targetKind, b.button = targetButton, ButtonDPadRight
	case "guide":
		b.targetKind, b.button = targetButton, ButtonHome
	case "leftx":
		b.targetKind, b.axis, b.targetHalf = targetAxis, AxisLeftX, targetHalf
	case "lefty":
		b.targetKind, b.axis, b.targetHalf = targetAxis, AxisLeftY, targetHalf
	case "rightx":
		b.targetKind, b.axis, b.targetHalf = targetAxis, AxisRightX, targetHalf
	case "righty":
		b.targetKind, b.axis, b.targetHalf = targetAxis, AxisRightY, targetHalf
	default:
		// Ignore known non-W3C or hint fields (crc, hint, misc1, paddle1-4, touchpad, sdk*).
		return controlBinding{}, false
	}

	src, ok := parseInputSource(val)
	if !ok {
		return controlBinding{}, false
	}
	b.src = src
	return b, true
}

func parseInputSource(val string) (inputSource, bool) {
	var src inputSource
	if strings.HasSuffix(val, "~") {
		src.invert = true
		val = val[:len(val)-1]
	}
	if strings.HasPrefix(val, "+") {
		src.half = axisPos
		val = val[1:]
	} else if strings.HasPrefix(val, "-") {
		src.half = axisNeg
		val = val[1:]
	}
	if len(val) < 2 {
		return inputSource{}, false
	}
	switch val[0] {
	case 'b', 'B':
		idx, err := strconv.Atoi(val[1:])
		if err != nil || idx < 0 {
			return inputSource{}, false
		}
		src.kind = sourceButton
		src.index = idx
		return src, true
	case 'a', 'A':
		idx, err := strconv.Atoi(val[1:])
		if err != nil || idx < 0 {
			return inputSource{}, false
		}
		src.kind = sourceAxis
		src.index = idx
		return src, true
	case 'h', 'H':
		hatStr, maskStr, ok := strings.Cut(val[1:], ".")
		if !ok {
			return inputSource{}, false
		}
		hatIdx, err1 := strconv.Atoi(hatStr)
		mask, err2 := strconv.Atoi(maskStr)
		if err1 != nil || err2 != nil || hatIdx < 0 || mask <= 0 || mask > 0xFF {
			return inputSource{}, false
		}
		src.kind = sourceHat
		src.index = hatIdx
		src.mask = uint8(mask)
		return src, true
	default:
		return inputSource{}, false
	}
}

func (m *controllerMapping) usesHat() bool {
	for _, b := range m.bindings {
		if b.src.kind == sourceHat {
			return true
		}
	}
	return false
}

func (m *controllerMapping) usesAxis(idx int) bool {
	for _, b := range m.bindings {
		if b.src.kind == sourceAxis && b.src.index == idx {
			return true
		}
	}
	return false
}

// apply translates raw device inputs into the W3C Standard Gamepad layout on dst.
func (m *controllerMapping) apply(raw rawGamepadInput, dst *driver.GamepadState) {
	dst.Buttons = [driver.GamepadButtonCount]float32{}
	dst.Axes = [driver.GamepadAxisCount]float32{}
	dst.Mapped = true

	var axisPosAcc [driver.GamepadAxisCount]float32
	var axisNegAcc [driver.GamepadAxisCount]float32
	var axisHasHalf [driver.GamepadAxisCount]bool

	for _, b := range m.bindings {
		switch b.targetKind {
		case targetButton:
			isTrigger := b.button == ButtonLT || b.button == ButtonRT
			v := evalSourceForButton(b.src, raw, isTrigger)
			dst.Buttons[b.button] = max(dst.Buttons[b.button], v)
		case targetAxis:
			switch b.targetHalf {
			case axisFull:
				dst.Axes[b.axis] = evalSourceForFullAxis(b.src, raw)
			case axisPos:
				v := evalSourceForButton(b.src, raw, true)
				axisPosAcc[b.axis] = max(axisPosAcc[b.axis], v)
				axisHasHalf[b.axis] = true
			case axisNeg:
				v := evalSourceForButton(b.src, raw, true)
				axisNegAcc[b.axis] = max(axisNegAcc[b.axis], v)
				axisHasHalf[b.axis] = true
			}
		}
	}
	for i := range driver.GamepadAxisCount {
		if axisHasHalf[i] {
			dst.Axes[i] = clampAxis(axisPosAcc[i] - axisNegAcc[i])
		}
	}
}

func evalSourceForButton(src inputSource, raw rawGamepadInput, analog bool) float32 {
	switch src.kind {
	case sourceButton:
		if src.index < 0 || src.index >= len(raw.Buttons) {
			return 0
		}
		v := clamp01(raw.Buttons[src.index])
		if src.invert {
			v = 1 - v
		}
		return v
	case sourceHat:
		if src.index < 0 || src.index >= len(raw.Hats) {
			return 0
		}
		pressed := raw.Hats[src.index]&src.mask != 0
		if src.invert {
			pressed = !pressed
		}
		if pressed {
			return 1
		}
		return 0
	case sourceAxis:
		if src.index < 0 || src.index >= len(raw.Axes) {
			return 0
		}
		rawVal := clampAxis(raw.Axes[src.index])
		var t float32
		switch src.half {
		case axisPos:
			t = clamp01(rawVal)
		case axisNeg:
			t = clamp01(-rawVal)
		default:
			if analog {
				// Full axis mapped to an analog trigger ([-1, 1] -> [0, 1]).
				t = clamp01((rawVal + 1) * 0.5)
			} else {
				// Full axis mapped to a digital button ([0, 1] -> [0, 1]).
				t = clamp01(rawVal)
			}
		}
		if src.invert {
			t = clamp01(1 - t)
		}
		if !analog {
			if t >= 0.5 {
				return 1
			}
			return 0
		}
		return t
	default:
		return 0
	}
}

func evalSourceForFullAxis(src inputSource, raw rawGamepadInput) float32 {
	switch src.kind {
	case sourceAxis:
		if src.index < 0 || src.index >= len(raw.Axes) {
			return 0
		}
		rawVal := clampAxis(raw.Axes[src.index])
		var out float32
		switch src.half {
		case axisPos:
			// [0, 1] -> [-1, 1]
			out = clamp01(rawVal)*2 - 1
		case axisNeg:
			// [0, -1] -> [-1, 1]
			out = clamp01(-rawVal)*2 - 1
		default:
			out = rawVal
		}
		if src.invert {
			out = -out
		}
		return clampAxis(out)
	case sourceButton:
		if src.index < 0 || src.index >= len(raw.Buttons) {
			return 0
		}
		out := clamp01(raw.Buttons[src.index])*2 - 1
		if src.invert {
			out = -out
		}
		return clampAxis(out)
	case sourceHat:
		if src.index < 0 || src.index >= len(raw.Hats) {
			return 0
		}
		var out float32 = -1
		if raw.Hats[src.index]&src.mask != 0 {
			out = 1
		}
		if src.invert {
			out = -out
		}
		return out
	default:
		return 0
	}
}

// copyRawUnmapped writes unmapped raw button and axis indices into dst and
// clears dst.Mapped.
func copyRawUnmapped(raw rawGamepadInput, dst *driver.GamepadState) {
	dst.Buttons = [driver.GamepadButtonCount]float32{}
	dst.Axes = [driver.GamepadAxisCount]float32{}
	dst.Mapped = false
	for i := range min(len(raw.Buttons), driver.GamepadButtonCount) {
		dst.Buttons[i] = clamp01(raw.Buttons[i])
	}
	for i := range min(len(raw.Axes), driver.GamepadAxisCount) {
		dst.Axes[i] = clampAxis(raw.Axes[i])
	}
}

// decodeWebPOVHat decodes a browser (Firefox) single-axis 8-way HID POV hat
// value in [-1, 1] (with neutral outside [-1.05, 1.05], e.g. ~1.2857 or ~3.2857)
// into an SDL hat bitmask.
func decodeWebPOVHat(v float32) uint8 {
	if math.IsNaN(float64(v)) || v < -1.05 || v > 1.05 {
		return hatCentered
	}
	oct := int(math.Round((float64(v) + 1.0) * 3.5))
	return hatFromOctant(oct)
}

// hatFromOctant converts a standard 8-way HID hat switch value (0=N, 1=NE, ...,
// 7=NW; anything else=centered) into an SDL hat bitmask.
func hatFromOctant(oct int) uint8 {
	switch oct {
	case 0:
		return hatUp
	case 1:
		return hatUp | hatRight
	case 2:
		return hatRight
	case 3:
		return hatDown | hatRight
	case 4:
		return hatDown
	case 5:
		return hatDown | hatLeft
	case 6:
		return hatLeft
	case 7:
		return hatUp | hatLeft
	default:
		return hatCentered
	}
}

// mapWebGamepad maps one browser Gamepad snapshot to driver.GamepadState.
// When browserMapping is "standard", browser button/axis indices are trusted
// directly; otherwise the vendor/product IDs parsed from rawID are looked up in
// db for the Web platform, falling back to raw indices with Mapped == false.
func mapWebGamepad(db *mappingDB, index int, rawID, browserMapping string, rawButtons, rawAxes []float32, canRumble bool) driver.GamepadState {
	vid, pid := parseWebGamepadID(rawID)
	name := rawID
	if name == "" {
		name = "Gamepad"
	}
	st := driver.GamepadState{
		ID:        index,
		Name:      name,
		VendorID:  vid,
		ProductID: pid,
		Family:    driver.GamepadFamily(DetectFamily(vid, pid, rawID)),
		CanRumble: canRumble,
	}

	if browserMapping == "standard" {
		st.Mapped = true
		for i := range min(len(rawButtons), driver.GamepadButtonCount) {
			st.Buttons[i] = clamp01(rawButtons[i])
		}
		for i := range min(len(rawAxes), driver.GamepadAxisCount) {
			st.Axes[i] = clampAxis(rawAxes[i])
		}
		return st
	}

	raw := rawGamepadInput{
		Buttons: rawButtons,
		Axes:    rawAxes,
	}

	if vid != 0 || pid != 0 {
		guid := makeSDLGUID(busUSB, vid, pid, 0)
		if m := db.lookup(guid, mappingPlatformWeb, true); m != nil {
			if m.usesHat() {
				if hat, ok := extractWebHat(m, rawAxes); ok {
					raw.Hats = []uint8{hat}
				}
			}
			m.apply(raw, &st)
			return st
		}
	}

	copyRawUnmapped(raw, &st)
	return st
}

// extractWebHat extracts a D-pad hat bitmask from browser raw axes when a
// browser exposes the HID hat switch as a single POV axis (Firefox on
// macOS/Windows: axis 9 with neutral > 1.05) or as a pair of digital axes
// (Firefox on Linux: unused trailing X/Y axes).
func extractWebHat(m *controllerMapping, rawAxes []float32) (uint8, bool) {
	if len(rawAxes) >= 10 && !m.usesAxis(9) {
		return decodeWebPOVHat(rawAxes[9]), true
	}
	if len(rawAxes) >= 8 && !m.usesAxis(6) && !m.usesAxis(7) {
		return hatFromXY(rawAxes[6], rawAxes[7]), true
	}
	if len(rawAxes) >= 6 && !m.usesAxis(4) && !m.usesAxis(5) {
		return hatFromXY(rawAxes[4], rawAxes[5]), true
	}
	return hatCentered, false
}

func hatFromXY(x, y float32) uint8 {
	var h uint8
	if x < -0.5 {
		h |= hatLeft
	} else if x > 0.5 {
		h |= hatRight
	}
	if y < -0.5 {
		h |= hatUp
	} else if y > 0.5 {
		h |= hatDown
	}
	return h
}
