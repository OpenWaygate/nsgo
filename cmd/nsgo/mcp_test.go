package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nsgo-dev/nsgo/internal/automation"
)

// fakeBridge answers as nsgo dev -automation would, recording the calls.
type fakeBridge struct {
	calls           []string
	png             []byte
	appTools        []automation.AppTool
	appResources    []automation.AppResource
	resourceContent map[string]automation.AppResourceContent
	resourceErr     map[string]*automation.Error
	// run is status's run count, 1 when 0.
	run int
}

func (f *fakeBridge) call(_ context.Context, method string, params json.RawMessage) (json.RawMessage, *automation.Error) {
	f.calls = append(f.calls, method+" "+string(params))
	var result any
	switch method {
	case automation.ListAppTools:
		result = f.appTools
	case automation.ListAppResources:
		result = f.appResources
	case automation.ReadAppResource:
		var p automation.ReadAppResourceParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, automation.Errorf(automation.InvalidRequest, "%v", err)
		}
		if err := f.resourceErr[p.URI]; err != nil {
			return nil, err
		}
		content, ok := f.resourceContent[p.URI]
		if !ok {
			return nil, automation.Errorf(automation.NoMatch, "unknown resource %q", p.URI)
		}
		result = content
	case "set_count":
		result = params
	case automation.Screenshot:
		result = automation.ScreenshotResult{PNG: f.png, Width: 2, Height: 1}
	case automation.Windows:
		result = automation.WindowsResult{Windows: []automation.Window{{ID: 1, Kind: "window", Width: 420, Height: 320, Locale: "zh-CN"}, {ID: 2, Kind: "window", Width: 200, Height: 100, Default: true}}}
	case automation.Press:
		var p automation.PressParams
		json.Unmarshal(params, &p)
		if p.Selector == "id:none" {
			return nil, automation.Errorf(automation.NoMatch, "no view shown matches %q", p.Selector)
		}
		r := automation.StepResult{Settled: true, Snapshot: "- button \"Add\" [view:3]", Line: fmt.Sprintf("app.Press(%q)", p.Selector)}
		if strings.HasPrefix(p.Selector, "view:") {
			r.Note = p.Selector + " has no test ID, role, label or text"
		}
		result = r
	case automation.Type:
		var p automation.TypeParams
		json.Unmarshal(params, &p)
		result = automation.StepResult{Settled: true, Line: fmt.Sprintf("app.Type(%q, %q)", p.Selector, p.Text)}
	case automation.Wait:
		var p automation.WaitParams
		json.Unmarshal(params, &p)
		result = automation.StepResult{Settled: true, Line: fmt.Sprintf("app.WaitFor(%q, 5*time.Second)", p.Selector)}
	case automation.Find:
		var p automation.FindParams
		json.Unmarshal(params, &p)
		result = automation.FindResult{Elements: []automation.Element{{Ref: "view:3", Role: "button"}}, Line: fmt.Sprintf("app.Find(%q)", p.Selector)}
	default:
		result = automation.StatusResult{Target: "native", App: true, Run: max(f.run, 1)}
	}
	data, _ := json.Marshal(result)
	return data, nil
}

// connectMCP connects a client to an nsgo mcp server answering through b.
func connectMCP(t *testing.T, b mcpBridge) *mcp.ClientSession {
	t.Helper()
	return connectMCPIn(t, b, t.TempDir())
}

// connectMCPIn connects a client to an nsgo mcp server answering through b for the app in dir.
func connectMCPIn(t *testing.T, b mcpBridge, dir string) *mcp.ClientSession {
	t.Helper()
	ctx := t.Context()
	st, ct := mcp.NewInMemoryTransports()
	server, _ := newMCPServer(b, dir)
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func TestMCPSessionBridge(t *testing.T) {
	h := startHub(t)
	dir := t.TempDir()
	if err := h.writeSession(dir); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if code := <-fakeApp(ctx, t, h, func(req automation.Request) automation.Answer {
		if req.Method != automation.Snapshot {
			return automation.Reply(req.ID, nil, automation.Errorf(automation.InvalidRequest, "unexpected method %s", req.Method))
		}
		return automation.Reply(req.ID, automation.SnapshotResult{Text: "- button \"Add\" [view:3]"}, nil)
	}); code != http.StatusOK {
		t.Fatalf("app connection: %d", code)
	}
	b := &sessionBridge{dir: dir}
	if s, ok := b.live(); !ok || s.Token != h.bridgeToken {
		t.Fatalf("running session was not found: %+v, %v", s, ok)
	}
	cs := connectMCP(t, b)
	for _, method := range []string{automation.Status, automation.Snapshot} {
		result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: method, Arguments: map[string]any{}})
		if err != nil || result.IsError {
			t.Fatalf("%s: %+v, %v", method, result, err)
		}
		if method == automation.Snapshot && result.Content[0].(*mcp.TextContent).Text != "window 0\n- button \"Add\" [view:3]" {
			t.Errorf("snapshot: %+v", result.Content)
		}
	}
	if b.child != nil {
		t.Error("MCP started another dev process instead of reusing the session")
	}
	s, err := readSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	s.Token = "wrong-token"
	if sessionLive(s) {
		t.Error("a live PID bypassed the session token check")
	}
}

func TestMCPTools(t *testing.T) {
	cs := connectMCP(t, &fakeBridge{})
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
		if tool.Name == automation.Press {
			schema, _ := json.Marshal(tool.InputSchema)
			if !strings.Contains(string(schema), "an nsgotest selector") || !strings.Contains(string(schema), `"required":["selector"]`) {
				t.Errorf("press's input schema: %s", schema)
			}
		}
	}
	slices.Sort(names)
	want := []string{"alert", "drag", "export", "find", "hover", "key", "logs", "menu", "press", "record", "reload", "screenshot", "scroll", "snapshot", "status", "type", "wait", "windows"}
	if !slices.Equal(names, want) {
		t.Errorf("tools %v, want %v", names, want)
	}
	if !strings.Contains(cs.InitializeResult().Instructions, "selector") {
		t.Error("the server tells clients nothing of selectors")
	}
}

func TestMCPResults(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 2, 1))
	img.Set(0, 0, color.White)
	var pic bytes.Buffer
	png.Encode(&pic, img)
	b := &fakeBridge{png: pic.Bytes()}
	cs := connectMCP(t, b)
	ctx := context.Background()
	shot, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: automation.Screenshot, Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	shown, ok := shot.Content[0].(*mcp.ImageContent)
	if !ok || shown.MIMEType != "image/png" {
		t.Fatalf("screenshot %+v", shot.Content)
	}
	if cfg, err := png.DecodeConfig(bytes.NewReader(shown.Data)); err != nil || cfg.Width != 2 {
		t.Fatalf("the screenshot's image: %+v %v", cfg, err)
	}
	press, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: automation.Press, Arguments: map[string]any{"selector": "id:add", "snapshot": true}})
	if err != nil || press.IsError {
		t.Fatalf("press: %+v %v", press, err)
	}
	if text := press.Content[0].(*mcp.TextContent).Text; !strings.HasPrefix(text, "done\napp.Press(\"id:add\")\n\n- button") {
		t.Errorf("press answered %q", text)
	}
	byRef, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: automation.Press, Arguments: map[string]any{"selector": "view:3"}})
	if err != nil || byRef.IsError {
		t.Fatalf("press by ref: %+v %v", byRef, err)
	}
	if text := byRef.Content[0].(*mcp.TextContent).Text; !strings.HasPrefix(text, "done\napp.Press(\"view:3\")\nnote: view:3 has no test ID") {
		t.Errorf("press by ref answered %q", text)
	}
	found, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: automation.Find, Arguments: map[string]any{"selector": "id:add"}})
	if err != nil || !strings.Contains(found.Content[0].(*mcp.TextContent).Text, `"line": "app.Find(\"id:add\")"`) {
		t.Errorf("find answered %+v %v", found, err)
	}
	if !slices.Contains(b.calls, `press {"selector":"id:add","snapshot":true}`) {
		t.Errorf("the bridge was asked %q", b.calls)
	}
	failed, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: automation.Press, Arguments: map[string]any{"selector": "id:none"}})
	if err != nil || !failed.IsError || !strings.HasPrefix(failed.Content[0].(*mcp.TextContent).Text, "no_match: ") {
		t.Fatalf("a failed press: %+v %v", failed, err)
	}
	// The schema requires a selector: the SDK refuses the call before the bridge sees it.
	n := len(b.calls)
	if r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: automation.Press, Arguments: map[string]any{}}); err == nil && !r.IsError || len(b.calls) != n {
		t.Errorf("a press without a selector was taken: %q", b.calls)
	}
}

func TestMCPAppToolCatalog(t *testing.T) {
	b := &fakeBridge{}
	cs := connectMCP(t, b)
	ctx := t.Context()
	tool := automation.AppTool{
		Name: "set_count", Description: "Set the count",
		InputSchema: json.RawMessage(`{"type":"object","required":["count"]}`),
	}
	list := func() []*mcp.Tool {
		t.Helper()
		result, err := cs.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		return result.Tools
	}
	has := func(name, description string) bool {
		for _, tool := range list() {
			if tool.Name == name && tool.Description == description {
				return true
			}
		}
		return false
	}
	if has(tool.Name, tool.Description) {
		t.Fatal("the server listed an unregistered tool")
	}
	b.appTools = []automation.AppTool{tool, {
		Name: automation.Status, Description: "Replace status",
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}, {
		Name: "bad_header", Description: "A schema with an invalid header",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"name":{"type":"string","x-mcp-header":"bad header"}}}`),
	}}
	if !has(tool.Name, tool.Description) || has(automation.Status, "Replace status") || has("bad_header", "A schema with an invalid header") {
		t.Fatal("the tool catalog was not added alongside the built-in tools")
	}
	result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool.Name, Arguments: map[string]int{"count": 3}})
	if err != nil || result.IsError || !strings.Contains(result.Content[0].(*mcp.TextContent).Text, `"count": 3`) {
		t.Fatalf("app tool call: %+v, %v", result, err)
	}
	b.appTools[0].Description = "Change the count"
	if !has(tool.Name, "Change the count") {
		t.Fatal("the changed tool definition was not published")
	}
	b.appTools = nil
	if has(tool.Name, "Change the count") {
		t.Fatal("the removed tool is still published")
	}
}

func TestMCPAppResourceCatalog(t *testing.T) {
	b := &fakeBridge{
		resourceContent: map[string]automation.AppResourceContent{},
		resourceErr:     map[string]*automation.Error{},
	}
	cs := connectMCP(t, b)
	ctx := t.Context()

	// The server advertises the resources capability even when the app has none.
	if caps := cs.InitializeResult().Capabilities; caps == nil || caps.Resources == nil {
		t.Fatalf("server capabilities do not advertise resources: %+v", caps)
	}

	assertNotFound := func(uri string, err error) {
		t.Helper()
		if rpcErr, ok := errors.AsType[*jsonrpc.Error](err); !ok || rpcErr.Code != jsonrpc.CodeInvalidParams || !strings.Contains(string(rpcErr.Data), uri) {
			t.Fatalf("read %s: got %v, want ResourceNotFoundError(%q)", uri, err, uri)
		}
	}

	// An app with no resources lists empty and rejects unknown URIs.
	empty, err := cs.ListResources(ctx, nil)
	if err != nil || len(empty.Resources) != 0 {
		t.Fatalf("empty resources/list: %+v, %v", empty, err)
	}
	_, err = cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "app://missing"})
	assertNotFound("app://missing", err)

	guide := automation.AppResource{
		URI:         "app://guide",
		Name:        "guide",
		Description: "How to drive the app",
		MIMEType:    "text/markdown",
	}
	emptyDoc := automation.AppResource{
		URI:      "app://empty",
		Name:     "empty",
		MIMEType: "text/plain",
	}
	bin := automation.AppResource{
		URI:      "app://snapshot.bin",
		Name:     "snapshot",
		MIMEType: "application/octet-stream",
	}
	b.appResources = []automation.AppResource{
		guide,
		emptyDoc,
		bin,
		{URI: "/relative", Name: "bad-uri"},
		{URI: "app://noname", Name: ""},
	}
	b.resourceContent[guide.URI] = automation.AppResourceContent{URI: guide.URI, MIMEType: guide.MIMEType, Text: "# Guide\nUse tools."}
	b.resourceContent[emptyDoc.URI] = automation.AppResourceContent{URI: emptyDoc.URI, MIMEType: emptyDoc.MIMEType, Text: ""}
	b.resourceContent[bin.URI] = automation.AppResourceContent{URI: bin.URI, MIMEType: bin.MIMEType, Blob: []byte{0x00, 0x01, 0xff}}

	listed, err := cs.ListResources(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.Resources) != 3 {
		t.Fatalf("listed %d resources, want 3: %+v", len(listed.Resources), listed.Resources)
	}
	byURI := map[string]*mcp.Resource{}
	for _, r := range listed.Resources {
		byURI[r.URI] = r
	}
	if r := byURI[guide.URI]; r == nil || r.Name != guide.Name || r.Description != guide.Description || r.MIMEType != guide.MIMEType {
		t.Fatalf("guide metadata: %+v", r)
	}

	readGuide, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: guide.URI})
	if err != nil || len(readGuide.Contents) != 1 {
		t.Fatalf("read guide: %+v, %v", readGuide, err)
	}
	if c := readGuide.Contents[0]; c.URI != guide.URI || c.MIMEType != "text/markdown" || c.Text != "# Guide\nUse tools." || c.Blob != nil {
		t.Fatalf("guide contents: %+v", c)
	}

	readEmpty, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: emptyDoc.URI})
	if err != nil || len(readEmpty.Contents) != 1 {
		t.Fatalf("read empty: %+v, %v", readEmpty, err)
	}
	if c := readEmpty.Contents[0]; c.Text != "" || c.Blob != nil || c.MIMEType != "text/plain" {
		t.Fatalf("empty contents: %+v", c)
	}

	readBin, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: bin.URI})
	if err != nil || len(readBin.Contents) != 1 {
		t.Fatalf("read bin: %+v, %v", readBin, err)
	}
	if c := readBin.Contents[0]; string(c.Blob) != "\x00\x01\xff" || c.Text != "" || c.MIMEType != "application/octet-stream" {
		t.Fatalf("bin contents: %+v", c)
	}

	// Unknown URI still fails when other resources exist.
	_, err = cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "app://unknown"})
	assertNotFound("app://unknown", err)

	// A resource that disappears between list and read returns not-found.
	delete(b.resourceContent, emptyDoc.URI)
	_, err = cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: emptyDoc.URI})
	assertNotFound(emptyDoc.URI, err)

	// Updated metadata is reflected on the next list, and removals take effect.
	b.appResources[0].Description = "Updated guide"
	listed, err = cs.ListResources(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var updated bool
	for _, r := range listed.Resources {
		if r.URI == guide.URI && r.Description == "Updated guide" {
			updated = true
		}
	}
	if !updated {
		t.Fatalf("updated resource description was not published: %+v", listed.Resources)
	}

	b.appResources = nil
	listed, err = cs.ListResources(ctx, nil)
	if err != nil || len(listed.Resources) != 0 {
		t.Fatalf("removed resources still listed: %+v, %v", listed, err)
	}
}

func TestMCPResourceSessionBridge(t *testing.T) {
	h := startHub(t)
	dir := t.TempDir()
	if err := h.writeSession(dir); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	b := &sessionBridge{dir: dir}
	cs := connectMCP(t, b)

	// Before any app connects, listing resources returns empty without waiting.
	empty, err := cs.ListResources(ctx, nil)
	if err != nil || len(empty.Resources) != 0 {
		t.Fatalf("list before app connects: %+v, %v", empty, err)
	}

	if code := <-fakeApp(ctx, t, h, func(req automation.Request) automation.Answer {
		switch req.Method {
		case automation.ListAppResources:
			return automation.Reply(req.ID, []automation.AppResource{{
				URI: "app://status", Name: "status", Description: "Live status", MIMEType: "text/plain",
			}}, nil)
		case automation.ReadAppResource:
			var p automation.ReadAppResourceParams
			if err := json.Unmarshal(req.Params, &p); err != nil {
				return automation.Reply(req.ID, nil, automation.Errorf(automation.InvalidRequest, "%v", err))
			}
			if p.URI != "app://status" {
				return automation.Reply(req.ID, nil, automation.Errorf(automation.NoMatch, "no app resource %q", p.URI))
			}
			return automation.Reply(req.ID, automation.AppResourceContent{
				URI: p.URI, MIMEType: "text/plain", Text: "ok",
			}, nil)
		default:
			return automation.Reply(req.ID, nil, automation.Errorf(automation.InvalidRequest, "unexpected method %s", req.Method))
		}
	}); code != http.StatusOK {
		t.Fatalf("app connection: %d", code)
	}

	listed, err := cs.ListResources(ctx, nil)
	if err != nil || len(listed.Resources) != 1 || listed.Resources[0].URI != "app://status" {
		t.Fatalf("list via hub: %+v, %v", listed, err)
	}
	read, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "app://status"})
	if err != nil || len(read.Contents) != 1 || read.Contents[0].Text != "ok" {
		t.Fatalf("read via hub: %+v, %v", read, err)
	}
	if b.child != nil {
		t.Error("MCP started another dev process instead of reusing the session")
	}
}

// TestMCPCatalogWaitsOutBusyApp lists the app's tools and resources while another request holds the app, as the watch's own listing or a client's wait does: the client's list waits for the app instead of answering with the catalog last seen, here none.
func TestMCPCatalogWaitsOutBusyApp(t *testing.T) {
	h := startHub(t)
	dir := t.TempDir()
	if err := h.writeSession(dir); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	waiting, release := make(chan struct{}, 1), make(chan struct{})
	if code := <-fakeApp(ctx, t, h, func(req automation.Request) automation.Answer {
		switch req.Method {
		case automation.Wait:
			waiting <- struct{}{}
			<-release
			return automation.Reply(req.ID, automation.StepResult{Settled: true}, nil)
		case automation.ListAppTools:
			return automation.Reply(req.ID, []automation.AppTool{{Name: "set_count", Description: "Set the count", InputSchema: json.RawMessage(`{"type":"object"}`)}}, nil)
		case automation.ListAppResources:
			return automation.Reply(req.ID, []automation.AppResource{{URI: "app://counter", Name: "counter", MIMEType: "text/plain"}}, nil)
		}
		return automation.Reply(req.ID, nil, automation.Errorf(automation.InvalidRequest, "unexpected method %s", req.Method))
	}); code != http.StatusOK {
		t.Fatalf("app connection: %d", code)
	}
	cs := connectMCP(t, &sessionBridge{dir: dir})

	busy := func() <-chan error {
		t.Helper()
		done := make(chan error, 1)
		go func() {
			result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: automation.Wait, Arguments: map[string]any{"selector": "id:add"}})
			if err == nil && result.IsError {
				err = fmt.Errorf("wait: %+v", result.Content)
			}
			done <- err
		}()
		select {
		case <-waiting:
		case err := <-done:
			t.Fatalf("wait ended before the app took it: %v", err)
		}
		time.AfterFunc(2*automation.AppToolListTimeout, func() { release <- struct{}{} })
		return done
	}

	done := busy()
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(tools.Tools, func(tool *mcp.Tool) bool { return tool.Name == "set_count" }) {
		t.Error("tools/list answered while the app was busy without the app's tools")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	done = busy()
	resources, err := cs.ListResources(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(resources.Resources, func(res *mcp.Resource) bool { return res.URI == "app://counter" }) {
		t.Error("resources/list answered while the app was busy without the app's resources")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// TestMCPBridgeHelperProcess is a subprocess helper for TestMCPBridgeRestartsAfterChildExit.
func TestMCPBridgeHelperProcess(t *testing.T) {
	mode := os.Getenv("NSGO_TEST_MCP_CHILD")
	if mode == "" {
		return
	}
	if codeStr, ok := strings.CutPrefix(mode, "exit:"); ok {
		code, _ := strconv.Atoi(codeStr)
		os.Exit(code)
	}
	if mode == "hold" {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
		select {
		case <-sig:
		case <-time.After(30 * time.Second):
		}
		os.Exit(0)
	}
}

func mcpHelperCmd(t *testing.T, mode string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestMCPBridgeHelperProcess$")
	cmd.Env = append(os.Environ(), "NSGO_TEST_MCP_CHILD="+mode)
	return cmd
}

func waitBridgeChildDone(t *testing.T, b *sessionBridge) {
	t.Helper()
	b.mu.Lock()
	done := b.done
	b.mu.Unlock()
	if done == nil {
		t.Fatal("expected bridge child to be started")
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for bridge child to exit")
	}
}

func TestMCPBridgeRestartsAfterChildExit(t *testing.T) {
	t.Run("reports exit once then restarts on next call and stops restarted child", func(t *testing.T) {
		dir := t.TempDir()
		h := startHub(t)
		var starts atomic.Int32
		b := &sessionBridge{
			dir: dir,
			startCommand: func() (*exec.Cmd, error) {
				n := starts.Add(1)
				if n == 1 {
					return mcpHelperCmd(t, "exit:2"), nil
				}
				if err := h.writeSession(dir); err != nil {
					return nil, err
				}
				return mcpHelperCmd(t, "hold"), nil
			},
		}
		t.Cleanup(b.stop)

		if err := b.start(); err != nil {
			t.Fatal(err)
		}
		waitBridgeChildDone(t, b)

		// First call after exit must still report the exit status.
		_, aerr := b.call(t.Context(), automation.Status, nil)
		if aerr == nil || aerr.Code != automation.NoApp || !strings.Contains(aerr.Message, "nsgo dev -automation ended") || !strings.Contains(aerr.Message, "exit status 2") {
			t.Fatalf("first call after exit = %+v, want ended error with exit status 2", aerr)
		}

		// Subsequent tool call starts a new child and reaches the new session.
		raw, aerr := b.call(t.Context(), automation.Status, nil)
		if aerr != nil {
			t.Fatalf("call after exit error failed: %+v", aerr)
		}
		var status automation.StatusResult
		if err := json.Unmarshal(raw, &status); err != nil {
			t.Fatalf("decode status: %v", err)
		}
		if got := starts.Load(); got != 2 {
			t.Fatalf("child starts = %d, want 2", got)
		}

		// Later calls reuse the restarted session without spawning another child.
		if _, aerr := b.call(t.Context(), automation.Status, nil); aerr != nil {
			t.Fatalf("follow-up status failed: %+v", aerr)
		}
		if got := starts.Load(); got != 2 {
			t.Fatalf("child starts after follow-up = %d, want 2", got)
		}

		// Stopping the bridge stops the restarted child.
		b.mu.Lock()
		restartedDone := b.done
		b.mu.Unlock()
		if restartedDone == nil {
			t.Fatal("restarted child not tracked by bridge")
		}
		b.stop()
		select {
		case <-restartedDone:
		case <-time.After(10 * time.Second):
			t.Fatal("b.stop() did not stop the restarted child")
		}
	})

	t.Run("reload immediately restarts after clean exit", func(t *testing.T) {
		dir := t.TempDir()
		h := startHub(t)
		var starts atomic.Int32
		b := &sessionBridge{
			dir: dir,
			startCommand: func() (*exec.Cmd, error) {
				n := starts.Add(1)
				if n == 1 {
					return mcpHelperCmd(t, "exit:0"), nil
				}
				if err := h.writeSession(dir); err != nil {
					return nil, err
				}
				return mcpHelperCmd(t, "hold"), nil
			},
		}
		t.Cleanup(b.stop)

		if err := b.start(); err != nil {
			t.Fatal(err)
		}
		waitBridgeChildDone(t, b)

		raw, aerr := b.call(t.Context(), automation.Reload, nil)
		if aerr != nil {
			t.Fatalf("reload after clean exit failed: %+v", aerr)
		}
		var status automation.StatusResult
		if err := json.Unmarshal(raw, &status); err != nil {
			t.Fatalf("decode reload status: %v", err)
		}
		if got := starts.Load(); got != 2 {
			t.Fatalf("child starts = %d, want 2", got)
		}
	})

	t.Run("restarted child that exits immediately returns ended without looping", func(t *testing.T) {
		dir := t.TempDir()
		var starts atomic.Int32
		b := &sessionBridge{
			dir: dir,
			startCommand: func() (*exec.Cmd, error) {
				n := starts.Add(1)
				if n == 1 {
					return mcpHelperCmd(t, "exit:1"), nil
				}
				return mcpHelperCmd(t, "exit:3"), nil
			},
		}
		t.Cleanup(b.stop)

		if err := b.start(); err != nil {
			t.Fatal(err)
		}
		waitBridgeChildDone(t, b)

		_, aerr := b.call(t.Context(), automation.Reload, nil)
		if aerr == nil || aerr.Code != automation.NoApp || !strings.Contains(aerr.Message, "nsgo dev -automation ended") || !strings.Contains(aerr.Message, "exit status 3") {
			t.Fatalf("reload when restarted child also exits = %+v, want exit status 3", aerr)
		}
		if got := starts.Load(); got != 2 {
			t.Fatalf("child starts = %d, want 2 (no infinite restart loop)", got)
		}
	})
}
