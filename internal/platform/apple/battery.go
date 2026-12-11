//go:build darwin

package apple

import (
	"math"
	"runtime"
	"slices"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

const (
	batteryIOKitPath     = "/System/Library/Frameworks/IOKit.framework/IOKit"
	batteryUIKitPath     = "/System/Library/Frameworks/UIKit.framework/UIKit"
	batteryCoreFoundPath = "/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation"
)

var (
	batteryOnce                         sync.Once
	iopsCopyPowerSourcesInfo            func() uintptr
	iopsCopyPowerSourcesList            func(uintptr) uintptr
	iopsGetPowerSourceDescription       func(uintptr, uintptr) uintptr
	iopsNotificationCreateRunLoopSource func(uintptr, uintptr) uintptr
	cfArrayGetCountBattery              func(uintptr) int
	cfArrayGetValueAtIndexBattery       func(uintptr, int) uintptr
	cfDictionaryGetValueBattery         func(uintptr, uintptr) uintptr
	cfNumberGetValueBattery             func(uintptr, int, unsafe.Pointer) bool
	cfEqualBattery                      func(uintptr, uintptr) bool
	cfRunLoopGetMainBattery             func() uintptr
	cfRunLoopAddSourceBattery           func(uintptr, uintptr, uintptr)
	keyBatteryCurrentCapacity           uintptr
	keyBatteryMaxCapacity               uintptr
	keyBatteryIsCharging                uintptr
	keyBatteryIsCharged                 uintptr
	keyBatteryIsPresent                 uintptr
	keyBatteryPowerSourceState          uintptr
	valBatteryACPower                   uintptr
	keyBatteryType                      uintptr
	valBatteryInternal                  uintptr
	kCFBooleanTrueBattery               uintptr
	kCFRunLoopCommonModesBattery        uintptr
)

func loadBattery() {
	batteryOnce.Do(func() {
		cf := load(batteryCoreFoundPath)
		iokit := load(batteryIOKitPath)
		reg := purego.RegisterLibFunc
		reg(&cfArrayGetCountBattery, cf, "CFArrayGetCount")
		reg(&cfArrayGetValueAtIndexBattery, cf, "CFArrayGetValueAtIndex")
		reg(&cfDictionaryGetValueBattery, cf, "CFDictionaryGetValue")
		reg(&cfNumberGetValueBattery, cf, "CFNumberGetValue")
		reg(&cfEqualBattery, cf, "CFEqual")
		reg(&cfRunLoopGetMainBattery, cf, "CFRunLoopGetMain")
		reg(&cfRunLoopAddSourceBattery, cf, "CFRunLoopAddSource")
		reg(&iopsCopyPowerSourcesInfo, iokit, "IOPSCopyPowerSourcesInfo")
		reg(&iopsCopyPowerSourcesList, iokit, "IOPSCopyPowerSourcesList")
		reg(&iopsGetPowerSourceDescription, iokit, "IOPSGetPowerSourceDescription")
		reg(&iopsNotificationCreateRunLoopSource, iokit, "IOPSNotificationCreateRunLoopSource")
		// IOPSKeys.h defines kIOPS* keys as C string macros, not exported symbols.
		keyBatteryCurrentCapacity = CFString("Current Capacity")
		keyBatteryMaxCapacity = CFString("Max Capacity")
		keyBatteryIsCharging = CFString("Is Charging")
		keyBatteryIsCharged = CFString("Is Charged")
		keyBatteryIsPresent = CFString("Is Present")
		keyBatteryPowerSourceState = CFString("Power Source State")
		valBatteryACPower = CFString("AC Power")
		keyBatteryType = CFString("Type")
		valBatteryInternal = CFString("InternalBattery")
		kCFBooleanTrueBattery = uintptr(Global(batteryCoreFoundPath, "kCFBooleanTrue"))
		kCFRunLoopCommonModesBattery = uintptr(Global(batteryCoreFoundPath, "kCFRunLoopCommonModes"))
	})
}

// ProcessBattery reads the device's battery as the platform reports it.
func ProcessBattery() driver.Battery {
	switch runtime.GOOS {
	case "darwin":
		return macBattery()
	case "ios":
		if Class("WKInterfaceDevice") != 0 {
			return watchBattery()
		}
		if Class("UIDevice") != 0 && !television() {
			return deviceBattery()
		}
	}
	return driver.Battery{}
}

// macBattery reads the first present internal battery IOKit lists.
func macBattery() driver.Battery {
	loadBattery()
	info := iopsCopyPowerSourcesInfo()
	if info == 0 {
		return driver.Battery{}
	}
	defer Release(info)
	list := iopsCopyPowerSourcesList(info)
	if list == 0 {
		return driver.Battery{}
	}
	defer Release(list)
	for i, n := 0, cfArrayGetCountBattery(list); i < n; i++ {
		desc := iopsGetPowerSourceDescription(info, cfArrayGetValueAtIndexBattery(list, i))
		if b, ok := macBatteryDesc(desc); ok {
			return b
		}
	}
	return driver.Battery{}
}

// macBatteryDesc decodes one IOKit power source description dictionary for an internal battery.
func macBatteryDesc(desc uintptr) (driver.Battery, bool) {
	loadBattery()
	if desc == 0 || !batteryBool(desc, keyBatteryIsPresent) {
		return driver.Battery{}, false
	}
	if !batteryStringEqual(desc, keyBatteryType, valBatteryInternal) {
		return driver.Battery{}, false
	}
	level := float32(-1)
	if cur, okCur := batteryInt(desc, keyBatteryCurrentCapacity); okCur {
		if max, okMax := batteryInt(desc, keyBatteryMaxCapacity); okMax && max > 0 {
			l := float32(cur) / float32(max)
			if l < 0 {
				l = 0
			} else if l > 1 {
				l = 1
			}
			level = l
		}
	}
	state := driver.BatteryUnplugged
	switch {
	case batteryBool(desc, keyBatteryIsCharging):
		state = driver.BatteryCharging
	case batteryStringEqual(desc, keyBatteryPowerSourceState, valBatteryACPower) || batteryBool(desc, keyBatteryIsCharged):
		// On external power without taking a charge (fully charged or held at a charge limit).
		state = driver.BatteryFull
	}
	return driver.Battery{Level: level, State: state}, true
}

func batteryInt(dict, key uintptr) (int64, bool) {
	if dict == 0 || key == 0 {
		return 0, false
	}
	n := cfDictionaryGetValueBattery(dict, key)
	if n == 0 {
		return 0, false
	}
	const sint64Type = 4 // kCFNumberSInt64Type
	var v int64
	if !cfNumberGetValueBattery(n, sint64Type, unsafe.Pointer(&v)) {
		return 0, false
	}
	return v, true
}

func batteryBool(dict, key uintptr) bool {
	return dict != 0 && key != 0 && kCFBooleanTrueBattery != 0 && cfDictionaryGetValueBattery(dict, key) == kCFBooleanTrueBattery
}

func batteryStringEqual(dict, key, want uintptr) bool {
	if dict == 0 || key == 0 || want == 0 {
		return false
	}
	v := cfDictionaryGetValueBattery(dict, key)
	return v != 0 && cfEqualBattery(v, want)
}

func normalizeBatteryLevel(level float32) float32 {
	f := float64(level)
	if math.IsNaN(f) || math.IsInf(f, 0) || level < 0 {
		return -1
	}
	if level > 1 {
		return 1
	}
	return level
}

// deviceBattery reads UIDevice's battery, which reports a level in 0 to 1 or -1.
func deviceBattery() driver.Battery {
	if television() {
		return driver.Battery{}
	}
	class := Class("UIDevice")
	if class == 0 {
		return driver.Battery{}
	}
	device := objc.ID(class).Send(sel("currentDevice"))
	if device == 0 || !responds(device, "setBatteryMonitoringEnabled:") || !responds(device, "batteryState") || !responds(device, "batteryLevel") {
		return driver.Battery{}
	}
	device.Send(sel("setBatteryMonitoringEnabled:"), true)
	state := batteryStateOf(objc.Send[int](device, sel("batteryState")))
	if state == driver.BatteryUnknown {
		return driver.Battery{}
	}
	level := normalizeBatteryLevel(objc.Send[float32](device, sel("batteryLevel")))
	return driver.Battery{Level: level, State: state}
}

// watchBattery reads WKInterfaceDevice's battery on a watch.
func watchBattery() driver.Battery {
	class := Class("WKInterfaceDevice")
	if class == 0 {
		return driver.Battery{}
	}
	device := objc.ID(class).Send(sel("currentDevice"))
	if device == 0 || !responds(device, "setBatteryMonitoringEnabled:") || !responds(device, "batteryState") || !responds(device, "batteryLevel") {
		return driver.Battery{}
	}
	device.Send(sel("setBatteryMonitoringEnabled:"), true)
	state := batteryStateOf(objc.Send[int](device, sel("batteryState")))
	if state == driver.BatteryUnknown {
		return driver.Battery{}
	}
	level := normalizeBatteryLevel(objc.Send[float32](device, sel("batteryLevel")))
	return driver.Battery{Level: level, State: state}
}

// batteryStateOf maps UIDevice's and WKInterfaceDevice's battery state.
func batteryStateOf(state int) driver.BatteryState {
	switch state {
	case 1:
		return driver.BatteryUnplugged
	case 2:
		return driver.BatteryCharging
	case 3:
		return driver.BatteryFull
	}
	return driver.BatteryUnknown
}

// ObserveBattery calls changed on the main thread when the battery changes, until the returned function stops it. watchOS and tvOS post no such change.
func ObserveBattery(changed func()) func() {
	switch runtime.GOOS {
	case "darwin":
		return observeMacBattery(changed)
	case "ios":
		if Class("WKInterfaceDevice") != 0 || television() {
			return func() {}
		}
		class := Class("UIDevice")
		if class == 0 {
			return func() {}
		}
		device := objc.ID(class).Send(sel("currentDevice"))
		if device == 0 || !responds(device, "setBatteryMonitoringEnabled:") || !responds(device, "batteryState") || !responds(device, "batteryLevel") {
			return func() {}
		}
		device.Send(sel("setBatteryMonitoringEnabled:"), true)
		center := objc.ID(Class("NSNotificationCenter")).Send(sel("defaultCenter"))
		refresh := func(objc.ID) { changed() }
		stopLevel := Observe(center, Global(batteryUIKitPath, "UIDeviceBatteryLevelDidChangeNotification"), refresh)
		stopState := Observe(center, Global(batteryUIKitPath, "UIDeviceBatteryStateDidChangeNotification"), refresh)
		return func() {
			stopLevel()
			stopState()
		}
	}
	return func() {}
}

type batteryHandler struct {
	fn     func()
	active bool
}

var (
	batteryHandlersMu sync.Mutex
	batteryHandlers   []*batteryHandler
	batterySourceOnce sync.Once
	batterySource     uintptr
	batteryCallback   uintptr
)

// observeMacBattery follows IOKit's power source changes on the main run loop.
func observeMacBattery(changed func()) func() {
	loadBattery()
	handler := &batteryHandler{fn: changed, active: true}
	batteryHandlersMu.Lock()
	batteryHandlers = append(batteryHandlers, handler)
	batteryHandlersMu.Unlock()
	batterySourceOnce.Do(func() {
		batteryCallback = purego.NewCallback(func(uintptr) {
			batteryHandlersMu.Lock()
			handlers := make([]func(), 0, len(batteryHandlers))
			for _, h := range batteryHandlers {
				if h.active && h.fn != nil {
					handlers = append(handlers, h.fn)
				}
			}
			batteryHandlersMu.Unlock()
			for _, fn := range handlers {
				fn()
			}
		})
		batterySource = iopsNotificationCreateRunLoopSource(batteryCallback, 0)
		if batterySource != 0 && kCFRunLoopCommonModesBattery != 0 {
			cfRunLoopAddSourceBattery(cfRunLoopGetMainBattery(), batterySource, kCFRunLoopCommonModesBattery)
		}
	})
	return sync.OnceFunc(func() {
		batteryHandlersMu.Lock()
		handler.active = false
		handler.fn = nil
		for i, h := range batteryHandlers {
			if h == handler {
				batteryHandlers = slices.Delete(batteryHandlers, i, i+1)
				break
			}
		}
		batteryHandlersMu.Unlock()
	})
}
