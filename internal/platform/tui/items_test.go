package tui

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/nsgo-dev/nsgo/internal/driver"
	"github.com/nsgo-dev/nsgo/internal/testhost"
)

var (
	itemCaseRe = regexp.MustCompile(`(?m)^\s*case\s+((?:driver\.Item\w+)(?:\s*,\s*driver\.Item\w+)*)`)
	coreReqRe  = regexp.MustCompile(`request(?:For)?\([^;]*?Kind:\s*driver\.(Item[A-Z]\w*)`)
)

// unsupportedItems classifies every driver.ItemKind that (*tree).apply does not
// handle. Every request item that core can send to the terminal backend must
// either be handled in tree.go or be explicitly gated by core before reaching
// the backend (group "gated by core"); adding a new ItemKind without handling
// or classifying it fails TestItemCoverage.
var unsupportedItems = map[string]string{
	// Core checks environment capabilities, OS, Simulated, or rt.windows before
	// sending these request items, so none can reach the terminal backend.
	"gated by core": `ItemAgeRange ItemAppleCredentialState ItemAudio
		ItemCanInstallPackages ItemCursorPoint ItemDiscovery ItemIdleTime
		ItemInstallSettings ItemLaunchAtLogin ItemMiniProgramSignIn
		ItemOverlayPermission ItemPickScreenColor ItemPurchase
		ItemRenderDrawing ItemScanCode ItemSetClipboardFiles
		ItemSetClipboardItems ItemSignInWithApple ItemSpeak ItemSpeech
		ItemTakePhoto`,
	// Fire-and-forget view, layout, or platform-only commands that expect no
	// reply event and do not register a wait in core.Tree.
	"no-reply commands and view items": `ItemAccessibilityFocus ItemAnnounce
		ItemAppClipOverlay ItemAppearance ItemBackPreview ItemBackUnhandled
		ItemBadge ItemBlockNative ItemCanvas ItemClearTextSelection ItemCloseNotification ItemDirection
		ItemDock ItemDockMenu ItemEditMenu ItemGPU ItemHaptic ItemHapticPattern
		ItemHistory ItemHotKeys ItemImage ItemImageCacheLimit ItemInputSource
		ItemKeepAwake ItemKeepImage ItemLookUp ItemMatch ItemMenu ItemModal
		ItemNative ItemNativeCommand ItemNowPlaying ItemOpenSurface
		ItemOrientation ItemPageHead ItemPictureInPicture
		ItemPictureInPictureCommand ItemPointerLock ItemQuickLook
		ItemQuitResponse ItemRecentFile ItemReleaseAwake ItemReleaseImage
		ItemReleaseOffscreen ItemRequestReview ItemSaveFilePreflight
		ItemSavePhoto ItemSavePreflightAnswer ItemScreen ItemSetLaunchAtLogin
		ItemShader ItemShaderInput ItemShaderTransition ItemStatusBar
		ItemSystemGestures ItemTaskProgress ItemTray ItemTrimMemory ItemVideo
		ItemVideoSeek ItemWatchPointer ItemWeb ItemZoomTo`,
}

func TestItemCoverage(t *testing.T) {
	testhost.RequireSource(t)

	root := filepath.Join("..", "..", "..")
	fset := token.NewFileSet()
	mountFile, err := parser.ParseFile(fset, filepath.Join(root, "internal", "driver", "mount.go"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	all := map[string]bool{}
	for _, decl := range mountFile.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		isItemBlock := false
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for _, name := range vs.Names {
				if name.Name == "ItemCreate" {
					isItemBlock = true
				}
				if isItemBlock && strings.HasPrefix(name.Name, "Item") {
					all[name.Name] = true
				}
			}
		}
	}
	if len(all) == 0 {
		t.Fatal("parsed no Item* constants from internal/driver/mount.go")
	}

	treeData, err := os.ReadFile("tree.go")
	if err != nil {
		t.Fatal(err)
	}
	handled := map[string]bool{}
	for _, c := range itemCaseRe.FindAllStringSubmatch(string(treeData), -1) {
		for _, n := range regexp.MustCompile(`Item\w+`).FindAllString(c[1], -1) {
			handled[n] = true
		}
	}
	if len(handled) == 0 {
		t.Fatal("parsed no handled Item* cases from tree.go")
	}

	registered := map[string]string{}
	for group, list := range unsupportedItems {
		for n := range strings.FieldsSeq(list) {
			if !all[n] {
				t.Errorf("%s in group %q is not a driver.ItemKind", n, group)
			}
			if handled[n] {
				t.Errorf("%s is handled in tree.go now: remove it from group %q", n, group)
			}
			if prior, dup := registered[n]; dup {
				t.Errorf("%s is listed in both %q and %q", n, prior, group)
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
		t.Errorf("%d driver.ItemKind values neither handled in tree.go nor classified in unsupportedItems: %s",
			len(unregistered), strings.Join(unregistered, ", "))
	}

	// Verify every ItemKind core sends through t.request / t.requestFor is
	// either handled in tree.go or explicitly gated by core.
	coreDir := filepath.Join(root, "core")
	entries, err := os.ReadDir(coreDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(coreDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range coreReqRe.FindAllStringSubmatch(string(data), -1) {
			kind := m[1]
			if !handled[kind] && registered[kind] != "gated by core" {
				t.Errorf("core/%s sends request %s which is neither handled in tui/tree.go nor in \"gated by core\"", e.Name(), kind)
			}
		}
	}
}

func TestApplyAnswersUnsupportedServiceItems(t *testing.T) {
	var events []driver.Event
	tr := newTree(func(ev driver.Event) { events = append(events, ev) })

	items := []driver.MountItem{
		{Kind: driver.ItemOpenFile, Count: 1, Payload: &driver.SharedFile{Path: "/tmp/a.txt"}},
		{Kind: driver.ItemRevealFile, Count: 2, Payload: &driver.SharedFile{Path: "/tmp/a.txt"}},
		{Kind: driver.ItemTrashFile, Count: 3, Payload: &driver.SharedFile{Path: "/tmp/a.txt"}},
		{Kind: driver.ItemDiskSpace, Count: 4, Value: "/tmp"},
		{Kind: driver.ItemPickImages, Count: 5, Payload: &driver.PickRequest{Limit: 1}},
		{Kind: driver.ItemPickFiles, Count: 6, Payload: &driver.FilesRequest{Limit: 1}},
		{Kind: driver.ItemPickDirectories, Count: 7, Payload: &driver.DirectoriesRequest{Limit: 1}},
		{Kind: driver.ItemSaveFile, Count: 8, Payload: &driver.SaveRequest{Name: "out.txt", Data: []byte("hi")}},
		{Kind: driver.ItemShare, Count: 9, Payload: &driver.ShareRequest{Text: "hello"}},
		{Kind: driver.ItemPermission, Count: 10, Payload: &driver.PermissionRequest{Command: driver.PermissionCheck, Name: driver.PermissionCamera}},
		{Kind: driver.ItemPermission, Count: 11, Payload: &driver.PermissionRequest{Command: driver.PermissionAsk, Name: driver.PermissionCamera}},
		{Kind: driver.ItemPermission, Count: 12, Payload: &driver.PermissionRequest{Command: driver.PermissionOpenSettings, Name: driver.PermissionCamera}},
		{Kind: driver.ItemPermission, Count: 13, Payload: &driver.PermissionRequest{Command: driver.PermissionStopGuide, Name: driver.PermissionCamera}},
		{Kind: driver.ItemBiometricAvailability, Count: 14},
		{Kind: driver.ItemBiometricAuthenticate, Count: 15, Value: "unlock"},
		{Kind: driver.ItemSensor, Count: 16, Payload: &driver.SensorRequest{Command: driver.SensorReadPermission, Kind: driver.SensorLocation}},
		{Kind: driver.ItemSensor, Count: 17, Payload: &driver.SensorRequest{Command: driver.SensorLocate, Kind: driver.SensorLocation}},
		{Kind: driver.ItemSensor, Count: 18, Payload: &driver.SensorRequest{Command: driver.SensorStop, Kind: driver.SensorLocation}},
		{Kind: driver.ItemAuthSession, Count: 19, Payload: &driver.AuthRequest{Command: driver.AuthStart, URL: "https://example.com/auth"}},
		{Kind: driver.ItemAuthSession, Count: 20, Payload: &driver.AuthRequest{Command: driver.AuthCancel}},
		{Kind: driver.ItemWebCookies, Count: 21, Payload: &driver.WebCookiesRequest{Op: driver.WebCookiesList}},
		{Kind: driver.ItemInstallPackage, Count: 22, Payload: &driver.SharedFile{Path: "/tmp/app.deb"}},
		{Kind: driver.ItemPopupMenu, Count: 23},
		{Kind: driver.ItemTrayMenu, Count: 24},
		{Kind: driver.ItemCheckForUpdates, Count: 25},
	}

	tr.apply(&driver.MountBatch{Items: items})

	byCount := map[uint32]driver.Event{}
	for _, ev := range events {
		if _, dup := byCount[ev.Count]; dup {
			t.Fatalf("duplicate event for count %d: %+v", ev.Count, ev)
		}
		byCount[ev.Count] = ev
	}

	// Stop/cancel commands must not emit replies.
	for _, quiet := range []uint32{13, 18, 20} {
		if ev, ok := byCount[quiet]; ok {
			t.Errorf("count %d unexpectedly emitted %+v", quiet, ev)
		}
	}

	expect := func(count uint32, check func(driver.Event) bool, desc string) {
		t.Helper()
		ev, ok := byCount[count]
		if !ok {
			t.Errorf("count %d (%s): no event emitted", count, desc)
			return
		}
		if !check(ev) {
			t.Errorf("count %d (%s): got %+v", count, desc, ev)
		}
	}

	expect(1, func(e driver.Event) bool { return e.Kind == driver.EventFiles && e.Text == driver.NoFileOpener }, "ItemOpenFile")
	expect(2, func(e driver.Event) bool { return e.Kind == driver.EventFiles && e.Text == driver.NoFileRevealer }, "ItemRevealFile")
	expect(3, func(e driver.Event) bool { return e.Kind == driver.EventFiles && e.Text == driver.NoTrash }, "ItemTrashFile")
	expect(4, func(e driver.Event) bool {
		r, ok := e.Data.(driver.DiskSpaceResult)
		return e.Kind == driver.EventDiskSpace && ok && errors.Is(r.Err, driver.ErrDiskSpaceUnavailable)
	}, "ItemDiskSpace")
	expect(5, func(e driver.Event) bool { return e.Kind == driver.EventPick && e.Data == nil && e.Text == "" }, "ItemPickImages")
	expect(6, func(e driver.Event) bool { return e.Kind == driver.EventFiles && e.Data == nil && e.Text == "" }, "ItemPickFiles")
	expect(7, func(e driver.Event) bool { return e.Kind == driver.EventFiles && e.Text == driver.NoDirectoryPicker }, "ItemPickDirectories")
	expect(8, func(e driver.Event) bool { return e.Kind == driver.EventFiles && e.Text == driver.NoSaveDialog }, "ItemSaveFile")
	expect(9, func(e driver.Event) bool { return e.Kind == driver.EventFiles && e.Text == driver.NoShareSheet }, "ItemShare")
	expect(10, func(e driver.Event) bool {
		return e.Kind == driver.EventPermission && e.Index == driver.PermissionUnavailable
	}, "ItemPermission check")
	expect(11, func(e driver.Event) bool {
		return e.Kind == driver.EventPermission && e.Index == driver.PermissionUnavailable
	}, "ItemPermission prompt")
	expect(12, func(e driver.Event) bool { return e.Kind == driver.EventPermission && !e.Finished }, "ItemPermission open settings")
	expect(14, func(e driver.Event) bool { return e.Kind == driver.EventBiometric && e.Index == driver.BiometricNone }, "ItemBiometricAvailability")
	expect(15, func(e driver.Event) bool {
		return e.Kind == driver.EventBiometric && e.Index == driver.BiometricUnavailable
	}, "ItemBiometricAuthenticate")
	expect(16, func(e driver.Event) bool {
		r, ok := e.Data.(*driver.SensorReport)
		return e.Kind == driver.EventSensor && ok && r.Grant != nil && r.Grant.Authorization == driver.SensorUnavailable
	}, "ItemSensor permission")
	expect(17, func(e driver.Event) bool {
		r, ok := e.Data.(*driver.SensorReport)
		return e.Kind == driver.EventSensor && ok && r.Error == "unavailable" && r.End
	}, "ItemSensor locate")
	expect(19, func(e driver.Event) bool {
		a, ok := e.Data.(*driver.AuthEvent)
		return e.Kind == driver.EventAuthSession && ok && a.Phase == driver.AuthEnded && a.Error == driver.AuthUnavailable
	}, "ItemAuthSession start")
	expect(21, func(e driver.Event) bool {
		return e.Kind == driver.EventWebCookies && e.Text == driver.NoWebCookieStore
	}, "ItemWebCookies")
	expect(22, func(e driver.Event) bool { return e.Kind == driver.EventFiles && e.Text == driver.NoInstaller }, "ItemInstallPackage")
	expect(23, func(e driver.Event) bool { return e.Kind == driver.EventMenuClosed }, "ItemPopupMenu")
	expect(24, func(e driver.Event) bool { return e.Kind == driver.EventMenuClosed }, "ItemTrayMenu")
	expect(25, func(e driver.Event) bool {
		u, ok := e.Data.(*driver.Update)
		return e.Kind == driver.EventUpdate && ok && u.Err != ""
	}, "ItemCheckForUpdates")
}
