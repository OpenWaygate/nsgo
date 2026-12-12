package core

import (
	"go/ast"
	"go/constant"
	"go/parser"
	gotoken "go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

// TestCoreViewEventMasksUniqueBits scans core's non-test Go sources for every
// driver.Event* kind subscribed to in a view's EventMask and checks that each
// one fits in EventMask and gets its own bit without colliding with any other.
func TestCoreViewEventMasksUniqueBits(t *testing.T) {
	if _, err := os.Stat("tree.go"); err != nil {
		t.Skip("reads core source on the development machine")
	}

	// Load driver EventKind constants directly from internal/driver/events.go.
	driverFset := gotoken.NewFileSet()
	eventsPath := filepath.Join("..", "internal", "driver", "events.go")
	eventsFile, err := parser.ParseFile(driverFset, eventsPath, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	conf := types.Config{
		IgnoreFuncBodies: true,
		Error:            func(error) {},
	}
	driverPkg, _ := conf.Check("github.com/nsgo-dev/nsgo/internal/driver", driverFset, []*ast.File{eventsFile}, nil)
	if driverPkg == nil {
		t.Fatal("type checker returned nil package for internal/driver/events.go")
	}
	eventKindType := driverPkg.Scope().Lookup("EventKind").Type()
	driverKinds := map[string]driver.EventKind{}
	for _, name := range driverPkg.Scope().Names() {
		c, ok := driverPkg.Scope().Lookup(name).(*types.Const)
		if !ok || !types.Identical(c.Type(), eventKindType) {
			continue
		}
		if v, ok := constant.Int64Val(c.Val()); ok {
			driverKinds[name] = driver.EventKind(v)
		}
	}

	// Scan core/*.go for EventMask bit operations on driver.Event*.
	coreFset := gotoken.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var coreFiles []*ast.File
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(coreFset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		if f.Name.Name == "core" {
			coreFiles = append(coreFiles, f)
		}
	}
	subscribed := map[string]bool{}
	driverEventName := func(expr ast.Expr) (string, bool) {
		sel, ok := expr.(*ast.SelectorExpr)
		if !ok {
			return "", false
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok || id.Name != "driver" {
			return "", false
		}
		if _, exists := driverKinds[sel.Sel.Name]; !exists {
			return "", false
		}
		return sel.Sel.Name, true
	}
	for _, f := range coreFiles {
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CallExpr:
				switch fn := x.Fun.(type) {
				case *ast.Ident:
					if fn.Name == "bit" && len(x.Args) > 0 {
						if name, ok := driverEventName(x.Args[0]); ok {
							subscribed[name] = true
						}
					} else if fn.Name == "maskOf" {
						for _, arg := range x.Args {
							if name, ok := driverEventName(arg); ok {
								subscribed[name] = true
							}
						}
					}
				case *ast.SelectorExpr:
					if fn.Sel.Name == "Has" && len(x.Args) == 1 {
						if name, ok := driverEventName(x.Args[0]); ok {
							subscribed[name] = true
						}
					}
				}
			case *ast.BinaryExpr:
				if x.Op == gotoken.SHL {
					if name, ok := driverEventName(x.Y); ok {
						subscribed[name] = true
					}
				}
			}
			return true
		})
	}

	if len(subscribed) < 40 {
		t.Fatalf("found only %d view-subscribable EventKind constants in core, expected at least 40", len(subscribed))
	}

	bitsUsed := map[driver.EventMask]string{}
	for name := range subscribed {
		k := driverKinds[name]
		if k == 0 || k >= 64 {
			t.Errorf("view-subscribable kind driver.%s = %d does not fit in 64-bit EventMask", name, k)
			continue
		}
		bit := driver.EventMask(1) << k
		if !bit.Has(k) {
			t.Errorf("EventMask(1 << driver.%s).Has(driver.%s) = false", name, name)
		}
		if prev, dup := bitsUsed[bit]; dup {
			t.Errorf("view-subscribable kinds driver.%s and driver.%s share EventMask bit %#x", prev, name, uint64(bit))
		}
		bitsUsed[bit] = name
	}
}

// TestAnswerEventsWithViewIDDoNotTriggerViewHandlers checks that answer-only
// kinds and other view kinds never collide with view-subscribable events, even
// if dispatched with a view's ID or overlapping fields.
func TestAnswerEventsWithViewIDDoNotTriggerViewHandlers(t *testing.T) {
	var mouseDown, keyDown, dragEnd, videoPause, videoPlay, videoEnd, webOpen int
	h := newHost(t, Size{Width: 400, Height: 300}, func(cx *Scope) Node {
		return View{Children: []Node{
			View{
				TestID:      "box",
				OnMouseDown: func(MouseButtonEvent) { mouseDown++ },
				OnKeyDown:   func(KeyEvent) bool { keyDown++; return true },
				Desktop: DesktopViewProps{
					DragFiles:      func() []string { return []string{"/tmp/a.txt"} },
					OnDragFilesEnd: func(DragOperation) { dragEnd++ },
				},
			},
			Video{
				TestID:  "video",
				Source:  "https://example.com/clip.mp4",
				OnPause: func(VideoPauseReason) { videoPause++ },
				OnPlay:  func() { videoPlay++ },
				OnEnd:   func() { videoEnd++ },
			},
			WebView{
				TestID:       "web",
				OnOpenWindow: func(WebWindowRequest) { webOpen++ },
			},
		}}
	})
	h.commit()
	boxID := h.find("box").id
	videoID := h.find("video").id
	webID := h.find("web").id

	// Dispatch each previously-shared answer/other kind with a view ID and
	// fields that used to disambiguate them: none may invoke the view handlers.
	h.tree.Dispatch(driver.Event{Kind: driver.EventAlert, ID: boxID, Button: driver.MouseButtonLeft, Count: 1})
	h.tree.Dispatch(driver.Event{Kind: driver.EventKey, ID: boxID, Text: "k"})
	h.tree.Dispatch(driver.Event{Kind: driver.EventOpenURL, ID: boxID, Index: driver.DragOperationCopy, Finished: true})
	h.tree.Dispatch(driver.Event{Kind: driver.EventImageInfo, ID: videoID, Index: driver.VideoPauseControls})
	h.tree.Dispatch(driver.Event{Kind: driver.EventMenuClosed, ID: videoID})
	h.tree.Dispatch(driver.Event{Kind: driver.EventWebOpenWindow, ID: videoID})
	h.tree.Dispatch(driver.Event{Kind: driver.EventEnd, ID: webID, Data: driver.WebWindowRequest{URL: "https://example.com/popup"}})

	if mouseDown != 0 || keyDown != 0 || dragEnd != 0 || videoPause != 0 || videoPlay != 0 || videoEnd != 0 || webOpen != 0 {
		t.Fatalf("cross-delivered events: mouseDown=%d keyDown=%d dragEnd=%d videoPause=%d videoPlay=%d videoEnd=%d webOpen=%d",
			mouseDown, keyDown, dragEnd, videoPause, videoPlay, videoEnd, webOpen)
	}

	// Dispatch the actual view events and verify each reaches its own handler.
	h.tree.Dispatch(driver.Event{Kind: driver.EventMouseDown, ID: boxID, Button: driver.MouseButtonLeft, Count: 1})
	h.tree.Dispatch(driver.Event{Kind: driver.EventKeyDown, ID: boxID, Text: "k"})
	h.tree.Dispatch(driver.Event{Kind: driver.EventDragFilesEnd, ID: boxID, Index: driver.DragOperationCopy})
	h.tree.Dispatch(driver.Event{Kind: driver.EventVideoPause, ID: videoID, Index: driver.VideoPauseControls})
	h.tree.Dispatch(driver.Event{Kind: driver.EventVideoPlay, ID: videoID})
	h.tree.Dispatch(driver.Event{Kind: driver.EventEnd, ID: videoID})
	h.tree.Dispatch(driver.Event{Kind: driver.EventWebOpenWindow, ID: webID, Data: driver.WebWindowRequest{URL: "https://example.com/popup"}})

	if mouseDown != 1 || keyDown != 1 || dragEnd != 1 || videoPause != 1 || videoPlay != 1 || videoEnd != 1 || webOpen != 1 {
		t.Fatalf("missing view events: mouseDown=%d keyDown=%d dragEnd=%d videoPause=%d videoPlay=%d videoEnd=%d webOpen=%d",
			mouseDown, keyDown, dragEnd, videoPause, videoPlay, videoEnd, webOpen)
	}
}
