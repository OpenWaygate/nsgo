//go:build android || nsgoandroidhost

package android

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

func TestBatteryAt(t *testing.T) {
	root := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("usb/type", "USB\n")
	write("00-headset/type", "Battery\n")
	write("00-headset/scope", "Device\n")
	write("00-headset/capacity", "95\n")
	write("00-headset/status", "Discharging\n")
	write("battery/type", "Battery\n")
	write("battery/scope", "System\n")
	write("battery/capacity", "42\n")
	write("battery/status", "Charging\n")
	if got, want := batteryAt(root), (driver.Battery{Level: 0.42, State: driver.BatteryCharging}); got != want {
		t.Fatalf("battery %+v, want %+v", got, want)
	}
}

func TestBatteryAtSkipsPeripheralOnly(t *testing.T) {
	root := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("stylus/type", "Battery\n")
	write("stylus/scope", "Device\n")
	write("stylus/capacity", "80\n")
	write("stylus/status", "Discharging\n")
	if got := batteryAt(root); got != (driver.Battery{}) {
		t.Fatalf("peripheral battery reported %+v, want unknown", got)
	}
}

func TestBatteryAtWithoutBattery(t *testing.T) {
	if got := batteryAt(filepath.Join(t.TempDir(), "missing")); got != (driver.Battery{}) {
		t.Fatalf("battery %+v, want unknown", got)
	}
}

func TestBatteryState(t *testing.T) {
	for status, want := range map[string]driver.BatteryState{
		"Charging":     driver.BatteryCharging,
		"Full":         driver.BatteryFull,
		"Discharging":  driver.BatteryUnplugged,
		"Not charging": driver.BatteryFull,
		"Unknown":      driver.BatteryUnknown,
	} {
		if got := batteryState(status); got != want {
			t.Errorf("%q reads %v, want %v", status, got, want)
		}
	}
}

func TestWatchBatteryPollAndConcurrentUpdates(t *testing.T) {
	s := &surface{env: driver.Environment{OS: driver.OSAndroid}}
	var ticks atomic.Int32
	var stopped atomic.Bool
	stop := watchBatteryPoll(2*time.Millisecond, func() {
		if stopped.Load() {
			t.Error("battery watcher callback ran after stop returned")
		}
		n := ticks.Add(1)
		s.updateBattery(driver.Battery{Level: float32(n%100) / 100, State: driver.BatteryCharging})
	})

	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 40 {
			s.envMu.Lock()
			s.env.Dark = i%2 == 0
			_ = s.env
			s.envMu.Unlock()
			time.Sleep(time.Millisecond)
		}
	})
	wg.Wait()

	stop()
	stopped.Store(true)
	stop() // idempotent
	time.Sleep(10 * time.Millisecond)
	if ticks.Load() == 0 {
		t.Fatal("watchBatteryPoll never ticked")
	}
}
