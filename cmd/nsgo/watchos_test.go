package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha1"
	"debug/macho"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestCompileWatchHostCache(t *testing.T) {
	home := t.TempDir()
	cache := filepath.Join(home, "cache")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("LocalAppData", cache)

	sdkPath := "/Xcode.app/WatchSimulator.sdk"
	swiftVersion := "Apple Swift version 6.2"
	var compiles int
	ctx := withProcessRunner(t, func(_ context.Context, cmd processCommand) ([]byte, error) {
		if cmd.name != "xcrun" {
			t.Fatalf("unexpected command: %s %q", cmd.name, cmd.args)
		}
		switch {
		case slices.Contains(cmd.args, "--show-sdk-path"):
			return []byte(sdkPath + "\n"), nil
		case slices.Contains(cmd.args, "--version"):
			return []byte(swiftVersion + "\n"), nil
		case slices.Contains(cmd.args, "swiftc"):
			compiles++
			outIdx := slices.Index(cmd.args, "-o")
			if outIdx < 0 || outIdx+1 >= len(cmd.args) {
				t.Fatalf("swiftc missing -o: %q", cmd.args)
			}
			return nil, os.WriteFile(cmd.args[outIdx+1], []byte("watch-host-obj"), 0o644)
		default:
			t.Fatalf("unexpected xcrun args: %q", cmd.args)
			return nil, nil
		}
	})

	obj1, err := compileWatchHost(ctx, true)
	if err != nil {
		t.Fatalf("first compileWatchHost: %v", err)
	}
	if compiles != 1 {
		t.Fatalf("first compile count = %d, want 1", compiles)
	}
	userCache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	wantPrefix := filepath.Join(userCache, "nsgo", "watch") + string(filepath.Separator)
	if !strings.HasPrefix(obj1, wantPrefix) || filepath.Base(obj1) != "Host.o" {
		t.Fatalf("cached object path = %q, want under %q", obj1, wantPrefix)
	}

	// Second call with identical inputs hits the disk cache without running swiftc.
	obj2, err := compileWatchHost(ctx, true)
	if err != nil {
		t.Fatalf("second compileWatchHost: %v", err)
	}
	if obj2 != obj1 {
		t.Errorf("cache hit path = %q, want %q", obj2, obj1)
	}
	if compiles != 1 {
		t.Errorf("cache hit re-ran swiftc: compiles = %d, want 1", compiles)
	}

	// Changing simulator/device or SDK invalidates the key and writes a separate cache entry.
	sdkPath = "/Xcode.app/WatchOS.sdk"
	obj3, err := compileWatchHost(ctx, false)
	if err != nil {
		t.Fatalf("device compileWatchHost: %v", err)
	}
	if obj3 == obj1 {
		t.Errorf("device object reused simulator cache path %q", obj3)
	}
	if compiles != 2 {
		t.Errorf("device compile count = %d, want 2", compiles)
	}
}

// TestWatchHostCompile compiles watch/Host.swift for both watchOS device and
// watchOS simulator SDKs and verifies the exported C bridge symbols and
// permission/usage-description guards stay intact.
func TestWatchHostCompile(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("needs Xcode")
	}
	if err := exec.Command("xcrun", "--find", "swiftc").Run(); err != nil {
		t.Skip("needs Xcode's swiftc")
	}
	for _, sim := range []bool{true, false} {
		sdk := watchOS.sdkName(sim)
		t.Run(sdk, func(t *testing.T) {
			if err := exec.Command("xcrun", "--sdk", sdk, "--show-sdk-path").Run(); err != nil {
				t.Skipf("needs the %s SDK", sdk)
			}
			obj, err := compileWatchHost(t.Context(), sim)
			if err != nil {
				t.Fatal(err)
			}

			out, err := exec.Command("nm", "-gU", obj).Output()
			if err != nil {
				t.Fatalf("nm %s: %v", obj, err)
			}
			syms := string(out)
			for _, sym := range []string{
				"_nsgo_watch_connect",
				"_nsgo_watch_main",
				"_nsgo_watch_apply",
				"_nsgo_watch_snapshot",
				"_nsgo_watch_tick",
				"_nsgo_watch_schedule_refresh",
				"_nsgo_watch_finish_refresh",
			} {
				if !strings.Contains(syms, sym) {
					t.Errorf("%s host object exports no %s", sdk, sym)
				}
			}
		})
	}
}

// TestWatchHostUsageDescriptionGuards checks that Host.swift verifies the
// required Info.plist usage description keys before prompting for watchOS
// permissions, preventing TCC termination on missing keys.
func TestWatchHostUsageDescriptionGuards(t *testing.T) {
	src := string(watchHost)
	for _, key := range []string{
		"NSMicrophoneUsageDescription",
		"NSCalendarsFullAccessUsageDescription",
		"NSCalendarsUsageDescription",
		"NSRemindersFullAccessUsageDescription",
		"NSRemindersUsageDescription",
		"NSBluetoothAlwaysUsageDescription",
		"CBCentralManagerOptionShowPowerAlertKey",
		"digitalCrownRotation",
		"CrownReceiver",
		"case .crown:",
		`Button("OK", role: .cancel)`,
		"store.answerAlert(a.id, index: -1)",
		"store.dismissedAlert()",
	} {
		if !strings.Contains(src, key) {
			t.Errorf("watch/Host.swift is missing %s", key)
		}
	}
}

// TestWatchHostReaderAndStoreApply extracts Reader and Store verbatim from
// watch/Host.swift, compiles them with swiftc on macOS, and runs regression
// checks for:
//  1. opInput on an unknown node followed by valid ops (no stream desync),
//  2. truncated buffers and corrupt string/count lengths (no OOB or OOM),
//  3. opAlert with > 255 actions followed by valid ops (no count truncation).
func TestWatchHostReaderAndStoreApply(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("needs macOS swiftc")
	}
	if err := exec.Command("xcrun", "--find", "swiftc").Run(); err != nil {
		t.Skip("needs swiftc")
	}

	src := string(watchHost)
	const startMarker = "// MARK: The tree"
	const endMarker = "// MARK: The views"
	start := strings.Index(src, startMarker)
	end := strings.Index(src, endMarker)
	if start < 0 || end <= start {
		t.Fatalf("watch/Host.swift missing %q .. %q markers", startMarker, endMarker)
	}
	treeSection := src[start:end]

	harness := `import Foundation
import SwiftUI
import Observation

final class AuthSessions {
	var opened: [(UInt32, String, String, String, String, Bool)] = []
	var cancelled: [UInt32] = []
	func open(_ id: UInt32, url: String, scheme: String, host: String, path: String, ephemeral: Bool) {
		opened.append((id, url, scheme, host, path, ephemeral))
	}
	func cancel(_ id: UInt32) { cancelled.append(id) }
}

final class Permissions {
	var handled: [(UInt32, UInt8, Bool)] = []
	func handle(_ id: UInt32, kind: UInt8, ask: Bool) { handled.append((id, kind, ask)) }
}

` + treeSection + `

struct Writer {
	var buf: [UInt8] = []

	mutating func u8(_ v: UInt8) { buf.append(v) }
	mutating func u32(_ v: UInt32) {
		var le = v.littleEndian
		withUnsafeBytes(of: &le) { buf.append(contentsOf: $0) }
	}
	mutating func f64(_ v: Double) {
		var le = v.bitPattern.littleEndian
		withUnsafeBytes(of: &le) { buf.append(contentsOf: $0) }
	}
	mutating func str(_ s: String) {
		let bytes = Array(s.utf8)
		u32(UInt32(bytes.count))
		buf.append(contentsOf: bytes)
	}
	mutating func op(_ op: Store.Op, _ ids: UInt32...) {
		u8(op.rawValue)
		for id in ids { u32(id) }
	}
}

func fail(_ msg: String) -> Never {
	fputs("FAIL: \(msg)\n", stderr)
	exit(1)
}

func check(_ cond: Bool, _ msg: String) {
	if !cond { fail(msg) }
}

func apply(_ store: Store, _ bytes: [UInt8]) {
	if bytes.isEmpty {
		var dummy: UInt8 = 0
		withUnsafePointer(to: &dummy) { p in
			store.apply(Reader(base: p, count: 0))
		}
		return
	}
	bytes.withUnsafeBufferPointer { buf in
		store.apply(Reader(base: buf.baseAddress!, count: buf.count))
	}
}

// 1. opInput for an unknown node must consume trailing value string so subsequent ops stay aligned.
do {
	let store = Store()
	var w = Writer()
	// Create live input node 10.
	w.op(.create, 10); w.u8(Kind.input.rawValue)
	// Send opInput for unknown/deleted node 999 with non-empty placeholder and value
	// whose bytes could otherwise be misread as opcodes.
	w.op(.input, 999)
	w.str("ghost placeholder")
	w.u8(1)
	w.u8(0)
	w.str("value-bytes-that-must-be-skipped-completely")
	// Subsequent ops that must execute cleanly after the skipped opInput:
	w.op(.input, 10)
	w.str("Name")
	w.u8(0)
	w.u8(1)
	w.str("Alice")
	w.op(.create, 20); w.u8(Kind.view.rawValue)
	w.op(.frame, 20); w.f64(1); w.f64(2); w.f64(30); w.f64(40)
	w.op(.crown); w.u8(2)

	apply(store, w.buf)

	check(store.nodes[999] == nil, "unknown node 999 should not exist")
	guard let n10 = store.nodes[10] else { fail("node 10 missing") }
	check(n10.placeholder == "Name", "n10.placeholder = \(n10.placeholder)")
	check(!n10.secure && n10.disabled, "n10 flags wrong")
	check(n10.text == "Alice", "n10.text = \(n10.text)")
	guard let n20 = store.nodes[20] else { fail("node 20 missing after unknown opInput") }
	check(n20.frame == CGRect(x: 1, y: 2, width: 30, height: 40), "n20.frame = \(n20.frame)")
	check(store.crownMode == 2, "crownMode = \(store.crownMode), want 2")
}

// 2. Reader direct bounds checks: empty, negative count, short reads, overflow/huge string length.
do {
	var dummy: UInt8 = 0x42
	withUnsafePointer(to: &dummy) { p in
		var rNeg = Reader(base: p, count: -5)
		check(!rNeg.more, "negative count must not have more")
		check(rNeg.remaining == 0, "negative count remaining must be 0")
		var threw = false
		do { _ = try rNeg.u8() } catch { threw = true }
		check(threw, "negative count u8 must throw")
	}

	let short3: [UInt8] = [1, 2, 3]
	short3.withUnsafeBufferPointer { buf in
		var r = Reader(base: buf.baseAddress!, count: buf.count)
		var threw = false
		do { _ = try r.u32() } catch { threw = true }
		check(threw, "3-byte u32 must throw")
	}

	let short7: [UInt8] = [1, 2, 3, 4, 5, 6, 7]
	short7.withUnsafeBufferPointer { buf in
		var r = Reader(base: buf.baseAddress!, count: buf.count)
		var threw = false
		do { _ = try r.f64() } catch { threw = true }
		check(threw, "7-byte f64 must throw")
	}

	// Corrupt string lengths: UInt32.max, Int32.max, and remaining+1.
	for badLen: UInt32 in [UInt32.max, UInt32(Int32.max), 5] {
		var w = Writer()
		w.u32(badLen)
		w.u8(65); w.u8(66); w.u8(67); w.u8(68) // 4 bytes present
		w.buf.withUnsafeBufferPointer { buf in
			var r = Reader(base: buf.baseAddress!, count: buf.count)
			var threw = false
			do { _ = try r.string() } catch { threw = true }
			check(threw, "corrupt string length \(badLen) must throw")
		}
	}
}

// 3. Every prefix truncation of a rich multi-op batch aborts cleanly with no OOB or crash,
//    and a truncated final op never commits partial state.
do {
	var w = Writer()
	w.op(.create, 1); w.u8(Kind.input.rawValue)
	w.op(.input, 1); w.str("ph"); w.u8(1); w.u8(1); w.str("val")
	w.op(.alert, 5); w.str("Title"); w.str("Msg"); w.u32(2)
	w.str("OK"); w.u8(0)
	w.str("Cancel"); w.u8(1)
	w.op(.stickyCells, 1); w.u32(1); w.u32(1); w.f64(0); w.f64(100)
	w.op(.crown); w.u8(1)

	for prefixLen in 0..<w.buf.count {
		let store = Store()
		apply(store, Array(w.buf.prefix(prefixLen)))
	}

	// Specifically verify a truncated opCreate does not insert a bogus node.
	var truncCreate = Writer()
	truncCreate.op(.create, 55) // missing kind byte
	let sCreate = Store()
	apply(sCreate, truncCreate.buf)
	check(sCreate.nodes[55] == nil, "truncated opCreate must not insert node 55")

	// Specifically verify a truncated opInput does not partially update node 1.
	var truncInput = Writer()
	truncInput.op(.create, 1); truncInput.u8(Kind.input.rawValue)
	truncInput.op(.input, 1); truncInput.str("new-ph"); truncInput.u8(1); truncInput.u8(1)
	truncInput.u32(10) // claims 10-byte text, 0 bytes follow
	let sInput = Store()
	apply(sInput, truncInput.buf)
	guard let n1 = sInput.nodes[1] else { fail("node 1 should exist from first op") }
	check(n1.placeholder == "" && !n1.secure && !n1.disabled && n1.text == "",
		"truncated opInput must not partially mutate node")

	// Corrupt opAlert and opStickyCells counts (UInt32.max) must fail cleanly without OOM.
	var badAlert = Writer()
	badAlert.op(.alert, 9); badAlert.str("T"); badAlert.str("M"); badAlert.u32(UInt32.max)
	let sBadAlert = Store()
	apply(sBadAlert, badAlert.buf)
	check(sBadAlert.alert == nil, "corrupt opAlert count must not set alert")

	var badSticky = Writer()
	badSticky.op(.create, 7); badSticky.u8(Kind.scroll.rawValue)
	badSticky.op(.stickyCells, 7); badSticky.u32(UInt32.max)
	let sBadSticky = Store()
	apply(sBadSticky, badSticky.buf)
	check(sBadSticky.nodes[7]?.stickyCells.isEmpty == true, "corrupt opStickyCells count must not mutate")
}

// 4. opAlert with 300 actions (> 255) decodes all actions and preserves trailing ops.
do {
	let store = Store()
	var w = Writer()
	let total = 300
	w.op(.alert, 42)
	w.str("Many Actions")
	w.str("Pick one")
	w.u32(UInt32(total))
	for i in 0..<total {
		w.str("Item \(i)")
		w.u8(UInt8(i % 3))
	}
	w.op(.crown); w.u8(2)

	apply(store, w.buf)

	guard let alert = store.alert else { fail("alert missing") }
	check(alert.id == 42, "alert.id = \(alert.id)")
	check(alert.title == "Many Actions", "alert.title = \(alert.title)")
	check(alert.message == "Pick one", "alert.message = \(alert.message)")
	check(alert.actions.count == total, "alert.actions.count = \(alert.actions.count), want \(total)")
	for i in 0..<total {
		check(alert.actions[i].0 == "Item \(i)", "action[\(i)] label mismatch")
		check(alert.actions[i].1 == UInt8(i % 3), "action[\(i)] role mismatch")
	}
	check(store.crownMode == 2, "trailing crownMode after 300-action alert = \(store.crownMode)")
}

// 5. Alert with no actions: tapping default OK answers -1 once, and a follow-up
//    binding dismissal does not answer a second time.
do {
	let store = Store()
	var answers: [(UInt32, Int32)] = []
	store.onAlertAnswer = { id, idx in answers.append((id, idx)) }

	var w = Writer()
	w.op(.alert, 10)
	w.str("Saved")
	w.str("")
	w.u32(0)
	apply(store, w.buf)

	guard let a = store.alert else { fail("no-action alert not presented") }
	check(a.id == 10 && a.actions.isEmpty, "no-action alert mismatch")
	store.answerAlert(a.id, index: -1)
	store.dismissedAlert()
	store.finishPendingDismiss(a.id)
	check(store.alert == nil, "alert should be cleared after OK")
	check(answers.count == 1 && answers[0].0 == 10 && answers[0].1 == -1,
		"no-action answers = \(answers), want [(10, -1)]")
}

// 6. Dismissal without a button press answers -1 once; button press arriving in
//    the same tick after SwiftUI clears isPresented wins with its index and
//    suppresses the pending -1.
do {
	let store = Store()
	var answers: [(UInt32, Int32)] = []
	store.onAlertAnswer = { id, idx in answers.append((id, idx)) }

	// Implicit dismissal only.
	var w1 = Writer()
	w1.op(.alert, 20); w1.str("Info"); w1.str(""); w1.u32(1); w1.str("Done"); w1.u8(0)
	apply(store, w1.buf)
	store.dismissedAlert()
	store.finishPendingDismiss(20)
	store.answerAlert(20, index: 0) // late button press ignored
	check(answers.count == 1 && answers[0].0 == 20 && answers[0].1 == -1,
		"implicit dismiss answers = \(answers), want [(20, -1)]")

	// Reverse order: isPresented cleared before button closure runs.
	store.presentNextAlert()
	answers.removeAll()
	var w2 = Writer()
	w2.op(.alert, 21); w2.str("Confirm"); w2.str(""); w2.u32(2)
	w2.str("Cancel"); w2.u8(1); w2.str("Delete"); w2.u8(2)
	apply(store, w2.buf)
	store.dismissedAlert()
	store.answerAlert(21, index: 1)
	store.finishPendingDismiss(21)
	check(answers.count == 1 && answers[0].0 == 21 && answers[0].1 == 1,
		"reverse-order button answers = \(answers), want [(21, 1)]")
}

// 7. Second alert arriving while one is showing (or synchronously from its
//    callback) is queued and presented in order so both callbacks run once.
do {
	let store = Store()
	var answers: [(UInt32, Int32)] = []
	store.onAlertAnswer = { id, idx in
		answers.append((id, idx))
		// Answering alert 31 synchronously enqueues alert 32 while 31 is dismissing.
		if id == 31 {
			var w3 = Writer()
			w3.op(.alert, 32); w3.str("Third"); w3.str(""); w3.u32(0)
			apply(store, w3.buf)
		}
	}

	var w = Writer()
	w.op(.alert, 30); w.str("First"); w.str(""); w.u32(1); w.str("OK"); w.u8(0)
	w.op(.alert, 31); w.str("Second"); w.str(""); w.u32(1); w.str("Yes"); w.u8(0)
	apply(store, w.buf)

	check(store.alert?.id == 30, "first alert should stay active, got \(String(describing: store.alert?.id))")
	check(store.alertQueue.map(\.id) == [31], "second alert should be queued, got \(store.alertQueue.map(\.id))")

	store.answerAlert(30, index: 0)
	check(store.alert == nil, "alert 30 should clear before next alert presents")
	store.presentNextAlert()
	check(store.alert?.id == 31, "alert 31 should present next, got \(String(describing: store.alert?.id))")

	store.answerAlert(31, index: 0)
	// Alert 32 arrived synchronously inside alert 31's callback and must stay queued until dismissal settles.
	check(store.alert == nil, "re-entrant alert 32 must wait for dismissal")
	check(store.alertQueue.map(\.id) == [32], "re-entrant alert 32 queue = \(store.alertQueue.map(\.id))")
	store.presentNextAlert()
	check(store.alert?.id == 32, "alert 32 should present next, got \(String(describing: store.alert?.id))")

	store.answerAlert(32, index: -1)
	check(answers.count == 3, "expected 3 answers, got \(answers)")
	check(answers[0].0 == 30 && answers[0].1 == 0, "answer[0] = \(answers[0])")
	check(answers[1].0 == 31 && answers[1].1 == 0, "answer[1] = \(answers[1])")
	check(answers[2].0 == 32 && answers[2].1 == -1, "answer[2] = \(answers[2])")
}

// 8. opDismiss clears active or queued alerts without calling onAlertAnswer and
//    advances the queue cleanly.
do {
	let store = Store()
	var answers: [(UInt32, Int32)] = []
	store.onAlertAnswer = { id, idx in answers.append((id, idx)) }

	var w = Writer()
	w.op(.alert, 40); w.str("A"); w.str(""); w.u32(0)
	w.op(.alert, 41); w.str("B"); w.str(""); w.u32(0)
	w.op(.alert, 42); w.str("C"); w.str(""); w.u32(0)
	apply(store, w.buf)

	var d = Writer()
	d.op(.dismiss, 41) // remove queued alert 41
	d.op(.dismiss, 40) // dismiss active alert 40
	apply(store, d.buf)

	store.dismissedAlert()
	store.finishPendingDismiss(40)
	check(answers.isEmpty, "opDismiss must not invoke onAlertAnswer, got \(answers)")
	store.presentNextAlert()
	check(store.alert?.id == 42, "alert 42 should present after dismissing 40 and 41, got \(String(describing: store.alert?.id))")
}
`

	dir := t.TempDir()
	swiftSrc := filepath.Join(dir, "reader_test.swift")
	bin := filepath.Join(dir, "reader_test")
	if err := os.WriteFile(swiftSrc, []byte(harness), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "xcrun", "swiftc", "-Onone", swiftSrc, "-o", bin)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile watch Host.swift Reader/Store test harness: %v\n%s", err, out)
	}
	if out, err := exec.CommandContext(t.Context(), bin).CombinedOutput(); err != nil {
		t.Fatalf("run watch Host.swift Reader/Store test harness: %v\n%s", err, out)
	}
}

func makeWatchFixtureApp(t *testing.T, dir string, p *project) string {
	t.Helper()
	app := filepath.Join(dir, p.Name+".app")
	if err := os.MkdirAll(app, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app, p.Name), []byte("watch-arm64-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	info := map[string]any{
		"CFBundleExecutable":             p.Name,
		"CFBundleIdentifier":             p.ID,
		"CFBundleName":                   p.Name,
		"CFBundlePackageType":            "APPL",
		"CFBundleShortVersionString":     p.Version,
		"CFBundleVersion":                p.BundleVersion(),
		"CFBundleSupportedPlatforms":     []any{"WatchOS"},
		"MinimumOSVersion":               "26.0",
		"UIDeviceFamily":                 []any{int64(4)},
		"UIRequiredDeviceCapabilities":   []any{"arm64"},
		"WKApplication":                  true,
		"WKWatchOnly":                    true,
		"WKCompanionAppBundleIdentifier": "stale.companion.id",
	}
	if err := os.WriteFile(filepath.Join(app, "Info.plist"), encodePlist(info), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := p.writePrivacyManifest(app); err != nil {
		t.Fatal(err)
	}
	return app
}

func makeFakeXcodePlatforms(t *testing.T, stubBytes, wkBytes []byte) (iphonePlatform, watchSDK string) {
	t.Helper()
	root := t.TempDir()
	iphonePlatform = filepath.Join(root, "iPhoneOS.platform")
	stubPath := filepath.Join(iphonePlatform, filepath.FromSlash(watchStubBinaryRelPath))
	if err := os.MkdirAll(filepath.Dir(stubPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stubPath, stubBytes, 0o755); err != nil {
		t.Fatal(err)
	}
	watchSDK = filepath.Join(root, "WatchOS.sdk")
	if wkBytes != nil {
		wkPath := filepath.Join(watchSDK, filepath.FromSlash(watchKitWKRelPath))
		if err := os.MkdirAll(filepath.Dir(wkPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(wkPath, wkBytes, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return iphonePlatform, watchSDK
}

func readZipMap(t *testing.T, path string) (map[string][]byte, map[string]os.FileMode) {
	t.Helper()
	z, err := zip.OpenReader(path)
	if err != nil {
		t.Fatalf("open zip %s: %v", path, err)
	}
	defer z.Close()
	contents := map[string][]byte{}
	modes := map[string]os.FileMode{}
	for _, f := range z.File {
		modes[f.Name] = f.Mode()
		if strings.HasSuffix(f.Name, "/") {
			continue
		}
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		contents[f.Name] = data
	}
	return contents, modes
}

func writeTestProfile(t *testing.T, dir, name string, ents map[string]any, certs ...[]byte) (string, []byte) {
	t.Helper()
	certList := make([]any, len(certs))
	for i, c := range certs {
		certList[i] = c
	}
	data := encodePlist(map[string]any{
		"Name":                  name,
		"Entitlements":          ents,
		"DeveloperCertificates": certList,
	})
	path := filepath.Join(dir, name+".mobileprovision")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path, data
}

func TestWatchStoreIPALayoutAndStubPlist(t *testing.T) {
	dir := t.TempDir()
	p := &project{
		Dir:         dir,
		Name:        "Pulse",
		ID:          "dev.example.pulse",
		Version:     "1.2.0",
		BuildNumber: 7}
	p.Apple.Info = map[string]any{
		"ITSAppUsesNonExemptEncryption": false,
	}
	watchApp := makeWatchFixtureApp(t, dir, p)
	iphonePlatform, watchSDK := makeFakeXcodePlatforms(t, []byte("thin-ios-stub"), []byte("watchkit-wk-binary"))

	ctx := withProcessRunner(t, func(_ context.Context, cmd processCommand) ([]byte, error) {
		switch cmd.name {
		case "xcrun":
			switch {
			case slices.Equal(cmd.args, []string{"--sdk", "iphoneos", "--show-sdk-platform-path"}):
				return []byte(iphonePlatform + "\n"), nil
			case slices.Equal(cmd.args, []string{"--sdk", "iphoneos", "--show-sdk-version"}):
				return []byte("27.2\n"), nil
			case slices.Equal(cmd.args, []string{"--sdk", "iphoneos", "--show-sdk-build-version"}):
				return []byte("24B8118\n"), nil
			case slices.Equal(cmd.args, []string{"--sdk", "watchos", "--show-sdk-path"}):
				return []byte(watchSDK + "\n"), nil
			}
		case "xcodebuild":
			return []byte("Xcode 27.2\nBuild version 27B52\n"), nil
		case "codesign":
			t.Fatalf("unsigned build invoked codesign: %q", cmd.args)
		}
		t.Fatalf("unexpected command: %s %q", cmd.name, cmd.args)
		return nil, nil
	})

	ipa, err := packageWatchStoreIPA(ctx, p, watchApp, dir)
	if err != nil {
		t.Fatalf("packageWatchStoreIPA: %v", err)
	}
	if got, want := filepath.Base(ipa), "Pulse.ipa"; got != want {
		t.Fatalf("ipa name = %q, want %q", got, want)
	}

	files, modes := readZipMap(t, ipa)
	for _, want := range []string{
		"Payload/Pulse.app/Pulse",
		"Payload/Pulse.app/Info.plist",
		"Payload/Pulse.app/PrivacyInfo.xcprivacy",
		"Payload/Pulse.app/Watch/Pulse.app/Pulse",
		"Payload/Pulse.app/Watch/Pulse.app/Info.plist",
		"Payload/Pulse.app/Watch/Pulse.app/PrivacyInfo.xcprivacy",
		"WatchKitSupport2/WK",
	} {
		if _, ok := files[want]; !ok {
			t.Fatalf("IPA missing %s; entries: %v", want, slices.Sorted(func(yield func(string) bool) {
				for k := range files {
					if !yield(k) {
						return
					}
				}
			}))
		}
	}
	for _, unexpected := range []string{
		"Payload/Pulse.app/embedded.mobileprovision",
		"Payload/Pulse.app/Watch/Pulse.app/embedded.mobileprovision",
	} {
		if _, ok := files[unexpected]; ok {
			t.Errorf("unsigned IPA unexpectedly contains %s", unexpected)
		}
	}
	if !bytes.Equal(files["Payload/Pulse.app/Pulse"], []byte("thin-ios-stub")) {
		t.Errorf("stub executable mismatch: %q", files["Payload/Pulse.app/Pulse"])
	}
	if !bytes.Equal(files["WatchKitSupport2/WK"], []byte("watchkit-wk-binary")) {
		t.Errorf("WatchKitSupport2/WK mismatch: %q", files["WatchKitSupport2/WK"])
	}
	for _, exe := range []string{"Payload/Pulse.app/Pulse", "Payload/Pulse.app/Watch/Pulse.app/Pulse", "WatchKitSupport2/WK"} {
		if modes[exe]&0o111 == 0 {
			t.Errorf("%s is not executable in IPA (mode %v)", exe, modes[exe])
		}
	}

	// Verify outer iOS stub Info.plist matches Apple's watchapp2-container rules.
	stubRaw, err := decodePlist(files["Payload/Pulse.app/Info.plist"])
	if err != nil {
		t.Fatalf("decode stub Info.plist: %v", err)
	}
	stubPlist := stubRaw.(map[string]any)
	for key, want := range map[string]any{
		"CFBundleExecutable":            "Pulse",
		"CFBundleIdentifier":            "dev.example.pulse",
		"CFBundleName":                  "Pulse",
		"CFBundleDisplayName":           "Pulse",
		"CFBundlePackageType":           "APPL",
		"CFBundleShortVersionString":    "1.2.0",
		"CFBundleVersion":               "7",
		"CFBundleSupportedPlatforms":    []any{"iPhoneOS"},
		"ITSWatchOnlyContainer":         true,
		"LSApplicationLaunchProhibited": true,
		"LSRequiresIPhoneOS":            true,
		"MinimumOSVersion":              "15.0",
		"UIDeviceFamily":                []any{int64(1), int64(2)},
		"UIRequiredDeviceCapabilities":  []any{"arm64"},
		"DTPlatformName":                "iphoneos",
		"DTSDKName":                     "iphoneos27.2",
		"DTXcode":                       "2720",
		"ITSAppUsesNonExemptEncryption": false,
	} {
		if !reflect.DeepEqual(stubPlist[key], want) {
			t.Errorf("stub Info.plist[%s] = %#v, want %#v", key, stubPlist[key], want)
		}
	}

	// Verify nested watchOS app Info.plist uses <id>.watchkitapp and drops companion key.
	watchRaw, err := decodePlist(files["Payload/Pulse.app/Watch/Pulse.app/Info.plist"])
	if err != nil {
		t.Fatalf("decode nested watch Info.plist: %v", err)
	}
	watchPlist := watchRaw.(map[string]any)
	for key, want := range map[string]any{
		"CFBundleIdentifier":         "dev.example.pulse.watchkitapp",
		"CFBundleSupportedPlatforms": []any{"WatchOS"},
		"WKApplication":              true,
		"WKWatchOnly":                true,
		"UIDeviceFamily":             []any{int64(4)},
	} {
		if !reflect.DeepEqual(watchPlist[key], want) {
			t.Errorf("nested watch Info.plist[%s] = %#v, want %#v", key, watchPlist[key], want)
		}
	}
	if _, ok := watchPlist["WKCompanionAppBundleIdentifier"]; ok {
		t.Error("nested watch Info.plist kept WKCompanionAppBundleIdentifier for a watch-only app")
	}

	// Standalone <dir>/<Name>.app stays untouched for -run installs.
	standaloneData, err := os.ReadFile(filepath.Join(watchApp, "Info.plist"))
	if err != nil {
		t.Fatal(err)
	}
	standaloneRaw, err := decodePlist(standaloneData)
	if err != nil {
		t.Fatal(err)
	}
	if got := standaloneRaw.(map[string]any)["CFBundleIdentifier"]; got != "dev.example.pulse" {
		t.Errorf("standalone watch Info.plist bundle ID changed to %#v", got)
	}

	// Verify App Store Connect IPA reader accepts the watch-only IPA.
	upload, err := readAppleIPA(t.Context(), ipa)
	if err != nil {
		t.Fatalf("readAppleIPA rejected watch-only IPA: %v", err)
	}
	wantUpload := appleUpload{bundle: "dev.example.pulse", version: "1.2.0", build: "7", platform: "IOS", hasExportCompliance: true}
	if upload != wantUpload {
		t.Errorf("readAppleIPA = %+v, want %+v", upload, wantUpload)
	}
}

func TestWatchStoreSigningOrderAndProfiles(t *testing.T) {
	sharedCert := []byte("shared-distribution-cert")
	otherCert := []byte("other-cert")
	sum := sha1.Sum(sharedCert)
	sharedSHA := strings.ToUpper(hex.EncodeToString(sum[:]))

	t.Run("explicit stub and watch profiles", func(t *testing.T) {
		dir := t.TempDir()
		p := &project{Dir: dir, Name: "Pulse", ID: "dev.example.pulse", Version: "1.0.0"}
		p.Apple.SignInWithApple = true
		p.Cloud.KVStore = true

		stubProfile, stubProfileData := writeTestProfile(t, dir, "stub", map[string]any{
			"application-identifier":                "TEAM123456.dev.example.pulse",
			"com.apple.developer.team-identifier":   "TEAM123456",
			"com.apple.developer.applesignin":       []any{"Default"},
			"com.apple.security.application-groups": []any{"group.dev.example.pulse"},
			keychainAccessGroupsEntitlement:         []any{"TEAM123456.*", "com.apple.token"},
		}, otherCert, sharedCert)
		watchProfile, watchProfileData := writeTestProfile(t, dir, "watch", map[string]any{
			"application-identifier":                          "TEAM123456.dev.example.pulse.watchkitapp",
			"com.apple.developer.team-identifier":             "TEAM123456",
			"com.apple.developer.applesignin":                 []any{"Default"},
			"com.apple.developer.ubiquity-kvstore-identifier": "TEAM123456.dev.example.pulse.watchkitapp",
			keychainAccessGroupsEntitlement:                   []any{"TEAM123456.*", "com.apple.token"},
		}, sharedCert)
		p.Sign.Profile = stubProfile
		p.Sign.WatchProfile = watchProfile

		stage := t.TempDir()
		stubApp := filepath.Join(stage, "Pulse.app")
		watchApp := filepath.Join(stubApp, "Watch", "Pulse.app")
		if err := os.MkdirAll(watchApp, 0o755); err != nil {
			t.Fatal(err)
		}

		type signCall struct {
			target   string
			identity string
			der      bool
			ents     map[string]any
		}
		var calls []signCall
		ctx := withProcessRunner(t, func(_ context.Context, cmd processCommand) ([]byte, error) {
			switch cmd.name {
			case "security":
				if slices.Equal(cmd.args, []string{"find-identity", "-v", "-p", "codesigning"}) {
					return []byte("  1) " + sharedSHA + ` "Apple Distribution: Example (TEAM123456)"` + "\n"), nil
				}
			case "codesign":
				c := signCall{
					target: cmd.args[len(cmd.args)-1],
					der:    slices.Contains(cmd.args, "--generate-entitlement-der"),
				}
				if i := slices.Index(cmd.args, "--sign"); i >= 0 {
					c.identity = cmd.args[i+1]
				}
				if i := slices.Index(cmd.args, "--entitlements"); i >= 0 {
					data, err := os.ReadFile(cmd.args[i+1])
					if err != nil {
						t.Fatalf("read entitlements: %v", err)
					}
					v, err := decodePlist(data)
					if err != nil {
						t.Fatalf("decode entitlements: %v", err)
					}
					c.ents, _ = v.(map[string]any)
				}
				calls = append(calls, c)
				return nil, nil
			}
			t.Fatalf("unexpected command: %s %q", cmd.name, cmd.args)
			return nil, nil
		})

		if err := signWatchStore(ctx, p, stubApp, watchApp); err != nil {
			t.Fatalf("signWatchStore: %v", err)
		}
		if len(calls) != 2 {
			t.Fatalf("got %d codesign calls, want 2: %+v", len(calls), calls)
		}
		// Inside-out signing order: nested watch app strictly before outer iOS stub.
		if calls[0].target != watchApp || calls[1].target != stubApp {
			t.Fatalf("signing order = [%s, %s], want [%s, %s]", calls[0].target, calls[1].target, watchApp, stubApp)
		}
		for i, c := range calls {
			if c.identity != sharedSHA || !c.der {
				t.Errorf("call %d: identity=%q der=%v, want %q / true", i, c.identity, c.der, sharedSHA)
			}
		}
		if got := calls[0].ents["application-identifier"]; got != "TEAM123456.dev.example.pulse.watchkitapp" {
			t.Errorf("watch app-id = %#v", got)
		}
		if got := calls[0].ents[signInWithAppleEntitlement]; !reflect.DeepEqual(got, []any{"Default"}) {
			t.Errorf("watch Sign in with Apple = %#v", got)
		}
		if got := calls[0].ents[kvStoreEntitlement]; got != "TEAM123456.dev.example.pulse.watchkitapp" {
			t.Errorf("watch KV store = %#v", got)
		}
		if got := calls[0].ents[keychainAccessGroupsEntitlement]; !reflect.DeepEqual(got, []any{"TEAM123456.dev.example.pulse.watchkitapp"}) {
			t.Errorf("watch keychain-access-groups = %#v", got)
		}
		if got := calls[1].ents["application-identifier"]; got != "TEAM123456.dev.example.pulse" {
			t.Errorf("stub app-id = %#v", got)
		}
		for _, stripped := range []string{signInWithAppleEntitlement, "com.apple.security.application-groups", keychainAccessGroupsEntitlement} {
			if _, ok := calls[1].ents[stripped]; ok {
				t.Errorf("stub entitlements did not strip %s", stripped)
			}
		}

		// Embedded provisioning profiles must match each bundle.
		gotWatchProv, err := os.ReadFile(filepath.Join(watchApp, "embedded.mobileprovision"))
		if err != nil || !bytes.Equal(gotWatchProv, watchProfileData) {
			t.Errorf("watch embedded.mobileprovision mismatch: %v", err)
		}
		gotStubProv, err := os.ReadFile(filepath.Join(stubApp, "embedded.mobileprovision"))
		if err != nil || !bytes.Equal(gotStubProv, stubProfileData) {
			t.Errorf("stub embedded.mobileprovision mismatch: %v", err)
		}
	})

	t.Run("wildcard sign.profile signs both bundles", func(t *testing.T) {
		dir := t.TempDir()
		p := &project{Dir: dir, Name: "Pulse", ID: "dev.example.pulse", Version: "1.0.0"}
		wildProfile, wildData := writeTestProfile(t, dir, "wildcard", map[string]any{
			"application-identifier":              "TEAM123456.dev.example.*",
			"com.apple.developer.team-identifier": "TEAM123456",
		}, sharedCert)
		p.Sign.Profile = wildProfile
		p.Sign.Identity = "Apple Distribution: Example (TEAM123456)"

		stage := t.TempDir()
		stubApp := filepath.Join(stage, "Pulse.app")
		watchApp := filepath.Join(stubApp, "Watch", "Pulse.app")
		if err := os.MkdirAll(watchApp, 0o755); err != nil {
			t.Fatal(err)
		}

		var signedIDs []string
		var targets []string
		ctx := withProcessRunner(t, func(_ context.Context, cmd processCommand) ([]byte, error) {
			if cmd.name != "codesign" {
				t.Fatalf("unexpected command: %s %q", cmd.name, cmd.args)
			}
			targets = append(targets, cmd.args[len(cmd.args)-1])
			i := slices.Index(cmd.args, "--entitlements")
			data, err := os.ReadFile(cmd.args[i+1])
			if err != nil {
				t.Fatal(err)
			}
			v, err := decodePlist(data)
			if err != nil {
				t.Fatal(err)
			}
			signedIDs = append(signedIDs, v.(map[string]any)["application-identifier"].(string))
			return nil, nil
		})

		if err := signWatchStore(ctx, p, stubApp, watchApp); err != nil {
			t.Fatalf("signWatchStore wildcard: %v", err)
		}
		if !slices.Equal(targets, []string{watchApp, stubApp}) {
			t.Fatalf("targets = %v, want [%s %s]", targets, watchApp, stubApp)
		}
		wantIDs := []string{"TEAM123456.dev.example.pulse.watchkitapp", "TEAM123456.dev.example.pulse"}
		if !slices.Equal(signedIDs, wantIDs) {
			t.Fatalf("signed application-identifiers = %v, want %v", signedIDs, wantIDs)
		}
		for _, bundle := range []string{watchApp, stubApp} {
			got, err := os.ReadFile(filepath.Join(bundle, "embedded.mobileprovision"))
			if err != nil || !bytes.Equal(got, wildData) {
				t.Errorf("%s embedded.mobileprovision mismatch: %v", bundle, err)
			}
		}
	})
}

func TestWatchStoreProfileValidationErrors(t *testing.T) {
	dir := t.TempDir()
	certA := []byte("cert-a")
	certB := []byte("cert-b")

	validStub, _ := writeTestProfile(t, dir, "valid-stub", map[string]any{
		"application-identifier":              "TEAM111111.dev.example.pulse",
		"com.apple.developer.team-identifier": "TEAM111111",
	}, certA)
	wrongStubID, _ := writeTestProfile(t, dir, "wrong-stub", map[string]any{
		"application-identifier":              "TEAM111111.dev.example.other",
		"com.apple.developer.team-identifier": "TEAM111111",
	}, certA)
	wrongWatchID, _ := writeTestProfile(t, dir, "wrong-watch", map[string]any{
		"application-identifier":              "TEAM111111.dev.example.other.watchkitapp",
		"com.apple.developer.team-identifier": "TEAM111111",
	}, certA)
	otherTeamWatch, _ := writeTestProfile(t, dir, "other-team-watch", map[string]any{
		"application-identifier":              "TEAM222222.dev.example.pulse.watchkitapp",
		"com.apple.developer.team-identifier": "TEAM222222",
	}, certA)
	validWatchCertB, _ := writeTestProfile(t, dir, "valid-watch-certb", map[string]any{
		"application-identifier":              "TEAM111111.dev.example.pulse.watchkitapp",
		"com.apple.developer.team-identifier": "TEAM111111",
	}, certB)
	noEnts := filepath.Join(dir, "no-ents.mobileprovision")
	if err := os.WriteFile(noEnts, encodePlist(map[string]any{"Name": "Empty"}), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name         string
		profile      string
		watchProfile string
		identity     string
		signInApple  bool
		wantErr      string
	}{
		{
			name:         "watch_profile without profile",
			watchProfile: validWatchCertB,
			wantErr:      "needs sign.profile for the iOS stub dev.example.pulse",
		},
		{
			name:    "missing profile file",
			profile: filepath.Join(dir, "missing.mobileprovision"),
			wantErr: "no such file",
		},
		{
			name:    "profile missing entitlements",
			profile: noEnts,
			wantErr: "has no entitlements",
		},
		{
			name:    "mismatched stub bundle ID",
			profile: wrongStubID,
			wantErr: "sign.profile is for TEAM111111.dev.example.other, not dev.example.pulse",
		},
		{
			name:    "explicit stub profile without watch_profile",
			profile: validStub,
			wantErr: "needs sign.watch_profile",
		},
		{
			name:         "mismatched watch bundle ID",
			profile:      validStub,
			watchProfile: wrongWatchID,
			wantErr:      "sign.watch_profile is for TEAM111111.dev.example.other.watchkitapp, not dev.example.pulse.watchkitapp",
		},
		{
			name:         "mismatched team ID",
			profile:      validStub,
			watchProfile: otherTeamWatch,
			wantErr:      "must belong to sign.profile's team TEAM111111",
		},
		{
			name:         "missing Sign in with Apple entitlement",
			profile:      validStub,
			watchProfile: validWatchCertB,
			identity:     "Apple Distribution",
			signInApple:  true,
			wantErr:      "does not grant Sign in with Apple",
		},
		{
			name:         "no shared signing certificate",
			profile:      validStub,
			watchProfile: validWatchCertB,
			wantErr:      "share no signing certificate",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &project{Dir: dir, Name: "Pulse", ID: "dev.example.pulse", Version: "1.0.0"}
			p.Sign.Profile = tc.profile
			p.Sign.WatchProfile = tc.watchProfile
			p.Sign.Identity = tc.identity
			p.Apple.SignInWithApple = tc.signInApple

			stage := t.TempDir()
			stubApp := filepath.Join(stage, "Pulse.app")
			watchApp := filepath.Join(stubApp, "Watch", "Pulse.app")
			if err := os.MkdirAll(watchApp, 0o755); err != nil {
				t.Fatal(err)
			}
			ctx := withProcessRunner(t, func(_ context.Context, cmd processCommand) ([]byte, error) {
				t.Fatalf("unexpected external command during validation failure: %s %q", cmd.name, cmd.args)
				return nil, nil
			})
			err := signWatchStore(ctx, p, stubApp, watchApp)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("signWatchStore error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestWatchStubThinsFatBinary(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "MessagesApplicationStub")
	dst := filepath.Join(dir, "Pulse")
	// 0xcafebabe is the big-endian Mach-O universal ("fat") magic.
	if err := os.WriteFile(src, []byte{0xca, 0xfe, 0xba, 0xbe, 0x00, 0x00, 0x00, 0x01}, 0o755); err != nil {
		t.Fatal(err)
	}
	var ranLipo bool
	ctx := withProcessRunner(t, func(_ context.Context, cmd processCommand) ([]byte, error) {
		if cmd.name != "lipo" || !slices.Equal(cmd.args, []string{"-thin", "arm64", src, "-output", dst}) {
			t.Fatalf("unexpected command: %s %q", cmd.name, cmd.args)
		}
		ranLipo = true
		return nil, os.WriteFile(dst, []byte("thinned-arm64"), 0o644)
	})
	if err := copyWatchStubBinary(ctx, src, dst); err != nil {
		t.Fatalf("copyWatchStubBinary: %v", err)
	}
	if !ranLipo {
		t.Fatal("expected lipo -thin arm64 for fat stub binary")
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&0o111 == 0 {
		t.Errorf("thinned stub is not executable: mode %v", info.Mode())
	}
}

func TestWatchStoreRealXcodeStubAndWK(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("needs macOS Xcode iPhoneOS and WatchOS SDKs")
	}
	if _, err := output(t.Context(), "xcrun", "--sdk", "watchos", "--show-sdk-path"); err != nil {
		t.Skipf("watchOS SDK unavailable: %v", err)
	}
	if _, err := output(t.Context(), "xcrun", "--sdk", "iphoneos", "--show-sdk-platform-path"); err != nil {
		t.Skipf("iPhoneOS platform unavailable: %v", err)
	}
	dir := t.TempDir()
	p := &project{Dir: dir, Name: "Pulse", ID: "dev.example.pulse", Version: "1.0.0", BuildNumber: 3}
	watchApp := makeWatchFixtureApp(t, dir, p)
	ipa, err := packageWatchStoreIPA(t.Context(), p, watchApp, dir)
	if err != nil {
		t.Fatalf("packageWatchStoreIPA with real Xcode: %v", err)
	}
	files, _ := readZipMap(t, ipa)
	stubBin, ok := files["Payload/Pulse.app/Pulse"]
	if !ok {
		t.Fatal("missing stub executable in IPA")
	}
	mf, err := macho.NewFile(bytes.NewReader(stubBin))
	if err != nil {
		t.Fatalf("stub executable is not a thin Mach-O binary: %v", err)
	}
	if mf.Cpu != macho.CpuArm64 {
		t.Errorf("stub executable CPU = %v, want Arm64", mf.Cpu)
	}
	if _, ok := files["Payload/Pulse.app/Assets.car"]; !ok {
		t.Error("stub bundle missing compiled Assets.car from MessagesApplicationStub.xcassets")
	}
	if _, ok := files["WatchKitSupport2/WK"]; !ok {
		t.Error("IPA missing WatchKitSupport2/WK from WatchOS SDK")
	}
	stubPlistRaw, err := decodePlist(files["Payload/Pulse.app/Info.plist"])
	if err != nil {
		t.Fatal(err)
	}
	stubPlist := stubPlistRaw.(map[string]any)
	if _, ok := stubPlist["CFBundleIcons"]; !ok {
		t.Error("stub Info.plist missing CFBundleIcons from MessagesApplicationStub.xcassets")
	}
	if stubPlist["ITSWatchOnlyContainer"] != true || stubPlist["LSApplicationLaunchProhibited"] != true {
		t.Errorf("stub Info.plist watch-only flags: ITSWatchOnlyContainer=%v LSApplicationLaunchProhibited=%v",
			stubPlist["ITSWatchOnlyContainer"], stubPlist["LSApplicationLaunchProhibited"])
	}
}
