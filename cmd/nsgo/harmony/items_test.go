package harmony_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// This file is the HarmonyOS target's coverage table: what the driver can
// send and what the renderer answers. A kind with no case in mount.go or no
// KIND_ constant in Index.ets used to disappear with no error anywhere; it
// must appear in one of the groups below instead. Adding a case without
// removing its group, or adding a driver constant without a group, fails the
// suite, so the table only ever shrinks as the target grows.
var (
	itemCase = regexp.MustCompile(`(?m)^\s*case\s+((?:driver\.Item\w+)(?:\s*,\s*driver\.Item\w+)*)`)
	usedEv   = regexp.MustCompile(`driver\.(Event[A-Z]\w*)`)
)

// unsupportedItems are the mount items the HarmonyOS mounter drops, grouped
// by the work that would answer them. "platform limits" holds what no public
// SDK interface here answers; each has its reason in harmonyos.md's
// constraints. Android's runtime answers 8 of these, the core already
// mirrors right-to-left frames, Direction and Overflow need no answer here,
// and the rest are desktop-only or unimplemented on every mobile backend.
var unsupportedItems = map[string]string{
	"overlays and navigation": `ItemBackPreview ItemHistory`,
	"platform limits": `ItemPickScreenColor
		ItemSpeech ItemCanInstallPackages ItemInstallSettings
		ItemInputSource
		ItemNativeCommand ItemBlockNative ItemShader ItemShaderInput
		ItemShaderTransition ItemGPU`,
	"accessibility":            `ItemAccessibilityFocus`,
	"notifications and badges": `ItemBadge ItemCloseNotification ItemHaptic`,
	"desktop only": `ItemDock ItemMenu ItemPopupMenu ItemLaunchAtLogin
		ItemSetLaunchAtLogin ItemOpenSurface ItemQuit ItemTray ItemTrayMenu
		ItemWindow ItemHotKeys ItemQuitResponse ItemDockMenu ItemRecentFile
		ItemQuickLook ItemCursorPoint ItemIdleTime ItemPointerLock ItemWatchPointer`,
	"Apple only":         `ItemAppleCredentialState ItemSignInWithApple ItemAppClipOverlay`,
	"Android wire only":  `ItemSaveFilePreflight ItemSavePhoto`,
	"mini programs only": `ItemMiniProgramSignIn`,
	"web only":           `ItemPageHead`,
	// Services no HarmonyOS kit answers here yet, which the core never sends while the Env gate envGates names is false, as it is here. A request with no such gate must be answered in mount.go instead, as ItemSensor and ItemAuthSession are, or the app waits for an answer that never comes.
	"gated by the core on Env": `ItemPurchase ItemSpeak ItemLookUp ItemScanCode
		ItemRequestReview ItemDiscovery ItemAgeRange`,
	// Commands and settings that expect no answer, which no HarmonyOS kit carries out here yet.
	"no answer expected": `ItemPictureInPicture ItemPictureInPictureCommand
		ItemReleaseOffscreen ItemSavePreflightAnswer ItemSystemGestures
		ItemHapticPattern ItemEditMenu`,
	// The core answers these before the platform sees them: it resolves a
	// path with os.Stat, which js/wasm does not implement, answers the
	// install family itself off Android, and sends no audio or clipboard
	// representation or file writes where the environment says none.
	"answered by the core": `ItemAudio ItemRevealFile ItemTrashFile ItemSetClipboardItems ItemSetClipboardFiles ItemNowPlaying`,
}

// unsupportedEvents are the events no HarmonyOS code reads or dispatches.
var unsupportedEvents = map[string]string{
	"pointers, gestures and drops": `EventMouseDown EventMouseEnter EventMouseLeave EventMouseMove EventMouseUp
		EventPan EventPinch EventRotation EventWheel EventVirtualScroll EventPressOutside
		EventContextMenu EventFileDragEnter EventFileDragLeave EventFileDrop EventDragFilesEnd
		EventPointerDelta EventPointerUnlocked`,
	"keyboard, text and selection": `EventKeyPress EventCompositionChange
		EventCaretMove EventAccessibilityAction EventTextCommand
		EventSelectionAction EventCaretDrag`,
	"loading, media and animation": `EventLoadEnd
		EventAnimation EventBuffer EventVideoPause EventVideoPlay`,
	"overlays, navigation and windows": `EventRequestClose EventModalSize
		EventScreenHeader EventScreenSearch EventOverlayArea EventOverlayPlaced
		EventMenu EventMenuClosed
		EventBackStarted EventBackCancelled EventWindowClose
		EventWindowHidden EventReopen EventOpenFiles
		EventFullScreenError EventOrientationError`,
	"notifications and input modality": `EventNotificationPress EventInputModality
		EventWindowEnded`,
	"system and desktop": `EventTray EventTrayVisible EventHotKey EventLaunchAtLogin EventSpeech
		EventQuitRequest EventDockMenu EventHotKeyState EventWindowPlacementFailed EventCursorPoint EventIdleTime EventPointerWatch`,
	"Apple only":         `EventSignInWithApple EventOpenScene`,
	"mini programs only": `EventMiniProgramSignIn`,
	// Services main added after this target, which no HarmonyOS kit answers here yet.
	"services added since": `EventOpenLinks EventShared EventPurchase
		EventPurchaseUpdate EventSpeak EventGPU EventSavePreflight EventDiscovery EventEditAction EventAgeRange`,
	// The app hears neither: the core sends no audio where the environment
	// says none, and asks about a quit only where the platform ends apps
	// itself.
	"answered by the core": `EventAudio EventMediaCommand`,
}

// unsupportedKinds are the view kinds Index.ets has no constant for.
// KindView is the default branch of NodeView, so it needs no constant of
// its own but still has no dedicated renderer.
var unsupportedKinds = map[string]string{
	"no view drawn yet": `KindShader KindGPU`,
	"default branch":    `KindView`,
}

func TestItemCoverage(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	all := driverNames(t, filepath.Join(root, "internal", "driver", "mount.go"), "ItemCreate", itemNameOf("Item"))
	handled := map[string]bool{}
	data, err := os.ReadFile(filepath.Join(root, "internal", "platform", "harmonyos", "mount.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range itemCase.FindAllStringSubmatch(string(data), -1) {
		for _, n := range regexp.MustCompile(`Item\w+`).FindAllString(c[1], -1) {
			handled[n] = true
		}
	}
	checkCoverage(t, "item", all, handled, unsupportedItems)
}

func TestEventCoverage(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	eventsPath := filepath.Join(root, "internal", "driver", "events.go")
	re := itemNameOf("Event")
	all := driverNames(t, eventsPath, "EventPress", re)
	for n := range driverNames(t, eventsPath, "EventBack", re) {
		all[n] = true
	}
	used := map[string]bool{}
	dir := filepath.Join(root, "internal", "platform", "harmonyos")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range usedEv.FindAllStringSubmatch(string(data), -1) {
			used[m[1]] = true
		}
	}
	checkCoverage(t, "event", all, used, unsupportedEvents)
}

// envGates names the core.Env method that keeps the core from sending each item of the "gated by the core on Env" group: HarmonyOS's environment leaves every one false.
var envGates = map[string]string{
	"ItemPurchase":      "CanPurchase",
	"ItemSpeak":         "CanSpeak",
	"ItemLookUp":        "CanLookUp",
	"ItemScanCode":      "CanScanCode",
	"ItemRequestReview": "CanRequestReview",
	"ItemDiscovery":     "CanDiscoverServices",
	"ItemAgeRange":      "CanRequestAgeRange",
}

// TestGatedItemsHaveEnvGates keeps a request the core sends regardless of the environment out of the gated group, where the mounter would drop it and leave the app waiting, as ItemSensor and ItemAuthSession once were.
func TestGatedItemsHaveEnvGates(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	files, err := filepath.Glob(filepath.Join(root, "core", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	var core strings.Builder
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		core.Write(data)
	}
	gated := map[string]bool{}
	for n := range strings.FieldsSeq(unsupportedItems["gated by the core on Env"]) {
		gated[n] = true
		gate, ok := envGates[n]
		if !ok {
			t.Errorf("%s is gated by no Env method: answer it in mount.go or name its gate in envGates", n)
			continue
		}
		if !strings.Contains(core.String(), "cx.Env()."+gate) {
			t.Errorf("%s: the core never checks Env.%s", n, gate)
		}
	}
	for n := range envGates {
		if !gated[n] {
			t.Errorf("envGates names %s, which is not in the gated group", n)
		}
	}
}

func TestViewKindCoverage(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	all := driverNames(t, filepath.Join(root, "internal", "driver", "mount.go"), "KindView", kindName)
	data, err := os.ReadFile(filepath.Join(root, "cmd", "nsgo", "harmony", "templates", "entry", "src", "main", "ets", "pages", "Index.ets"))
	if err != nil {
		t.Fatal(err)
	}
	declared := map[string]bool{}
	for _, m := range hostKind.FindAllStringSubmatch(string(data), -1) {
		declared[driverKindName(m[1])] = true
	}
	checkCoverage(t, "view kind", all, declared, unsupportedKinds)
}

// checkCoverage fails when a driver name has no renderer and no group, or a
// group still names something the renderer now handles or the driver lost.
func checkCoverage(t *testing.T, label string, all, handled map[string]bool, groups map[string]string) {
	t.Helper()
	if len(all) == 0 || len(handled) == 0 {
		t.Fatalf("%s: parsed %d driver names and %d handled ones: the patterns no longer match", label, len(all), len(handled))
	}
	registered := map[string]string{}
	for group, list := range groups {
		for n := range strings.FieldsSeq(list) {
			if !all[n] {
				t.Errorf("%s: %s in group %q is not a driver name", label, n, group)
			}
			if handled[n] {
				t.Errorf("%s: %s has a renderer now: remove it from group %q", label, n, group)
			}
			if prior, dup := registered[n]; dup {
				t.Errorf("%s: %s is in groups %q and %q", label, n, prior, group)
			}
			registered[n] = group
		}
	}
	var unregistered []string
	for n := range all {
		if !handled[n] && registered[n] == "" {
			unregistered = append(unregistered, n)
		}
	}
	slices.Sort(unregistered)
	if len(unregistered) > 0 {
		t.Errorf("%s: %d with no renderer and no group: %s", label, len(unregistered), strings.Join(unregistered, ", "))
	}
}

// itemNameOf matches the constants of one const block in a driver file.
func itemNameOf(prefix string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^\s*(` + prefix + `[A-Z]\w*)\b`)
}

// driverNames returns the constants of the block that starts with first.
func driverNames(t *testing.T, path, first string, re *regexp.Regexp) map[string]bool {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, b := range constBlock.FindAllStringSubmatch(string(data), -1) {
		found := re.FindAllStringSubmatch(b[1], -1)
		if len(found) == 0 || found[0][1] != first {
			continue
		}
		for _, n := range found {
			out[n[1]] = true
		}
	}
	if len(out) == 0 {
		t.Fatalf("no %s constants in %s: the pattern no longer matches", first, path)
	}
	return out
}
