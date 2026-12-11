//go:build android || nsgoandroidhost

package android

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

// powerSupplyRoot lists the device's power supplies.
const powerSupplyRoot = "/sys/class/power_supply"

// readBattery reads the device's battery from its power supply files.
func readBattery() driver.Battery {
	return batteryAt(powerSupplyRoot)
}

// batteryAt reads the first system battery under root.
func batteryAt(root string) driver.Battery {
	entries, err := os.ReadDir(root)
	if err != nil {
		return driver.Battery{}
	}
	for _, entry := range entries {
		dir := filepath.Join(root, entry.Name())
		kind, err := os.ReadFile(filepath.Join(dir, "type"))
		if err != nil || strings.TrimSpace(string(kind)) != "Battery" {
			continue
		}
		// Skip peripheral batteries such as Bluetooth headsets or styluses.
		scope, _ := os.ReadFile(filepath.Join(dir, "scope"))
		if strings.TrimSpace(string(scope)) == "Device" {
			continue
		}
		capacity, err := os.ReadFile(filepath.Join(dir, "capacity"))
		if err != nil {
			continue
		}
		level, err := strconv.Atoi(strings.TrimSpace(string(capacity)))
		if err != nil || level < 0 || level > 100 {
			continue
		}
		status, _ := os.ReadFile(filepath.Join(dir, "status"))
		state := batteryState(strings.TrimSpace(string(status)))
		if state == driver.BatteryUnknown {
			continue
		}
		return driver.Battery{Level: float32(level) / 100, State: state}
	}
	return driver.Battery{}
}

// batteryState maps a power supply's status to the battery state.
func batteryState(status string) driver.BatteryState {
	switch status {
	case "Charging":
		return driver.BatteryCharging
	case "Full":
		return driver.BatteryFull
	case "Discharging":
		return driver.BatteryUnplugged
	case "Not charging":
		// A device on external power that takes no charge, as at its limit.
		return driver.BatteryFull
	}
	return driver.BatteryUnknown
}

// watchBatteryPoll polls for battery changes on a cancellable ticker and waits for its goroutine to exit when stopped.
func watchBatteryPoll(interval time.Duration, changed func()) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				changed()
			}
		}
	}()
	return sync.OnceFunc(func() {
		close(stop)
		<-done
	})
}

// batteryChanged reports a new battery reading to the engine.
func (s *surface) batteryChanged() {
	s.updateBattery(readBattery())
}

// updateBattery records b and pushes the updated environment to the engine while holding s.envMu so it cannot overtake newer runtime environment snapshots.
func (s *surface) updateBattery(b driver.Battery) {
	s.envMu.Lock()
	defer s.envMu.Unlock()
	if s.env.OS == "" || s.env.Battery == b {
		return
	}
	s.env.Battery = b
	if s.engine != nil {
		s.engine.SetEnvironment(s.env)
	}
}
