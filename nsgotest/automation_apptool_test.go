//go:build nsgoautomation || nsgotest || nsgocheck

package nsgotest

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nsgo-dev/nsgo/audio"
	"github.com/nsgo-dev/nsgo/automation"
	"github.com/nsgo-dev/nsgo/core"
	protocol "github.com/nsgo-dev/nsgo/internal/automation"
	"github.com/nsgo-dev/nsgo/internal/devtools"
)

func TestAppAutomationTool(t *testing.T) {
	var cx, owner *core.Scope
	var registration error
	var count *core.Signal[string]
	schema := json.RawMessage(`{"type":"object"}`)
	tool := automation.Tool{
		Name: "set_count", InputSchema: schema,
		Handler: func(_ context.Context, args json.RawMessage) (any, error) {
			var input struct{ Count string }
			if err := json.Unmarshal(args, &input); err != nil {
				return nil, err
			}
			count.Set(input.Count)
			return input.Count, nil
		},
	}
	app := Start(t, func(scope *core.Scope) core.Node {
		cx = scope
		count = core.NewSignal(cx, "0")
		owner = cx.Child()
		registration = automation.Register(owner, tool)
		return core.Text{ContentFunc: count.Get}
	})
	if registration != nil {
		t.Fatal(registration)
	}
	call := func(scope *core.Scope, args string) (json.RawMessage, error) {
		t.Helper()
		var result json.RawMessage
		var err error
		app.Post(func() { result, err = automation.Call(scope, t.Context(), "set_count", json.RawMessage(args)) })
		app.Settle()
		return result, err
	}
	if result, err := call(cx, `{"count":"3"}`); err != nil || string(result) != `"3"` {
		t.Fatalf("set_count returned %s, %v", result, err)
	}
	if view := app.Query("text:3"); len(view) != 1 {
		t.Fatalf("set_count did not update the view: %+v", view)
	}
	if _, err := call(cx, `[]`); !errors.Is(err, protocol.ErrAppToolInput) {
		t.Fatalf("array arguments: %v", err)
	}
	if _, err := call(cx, `{"count":4}`); err == nil || !strings.Contains(err.Error(), "cannot unmarshal") {
		t.Fatalf("handler error: %v", err)
	}

	var duplicate, reserved, invalid, neither, both error
	app.Post(func() {
		duplicate = automation.Register(cx, tool)
		tool.Name = "status"
		reserved = automation.Register(cx, tool)
		tool.Name, tool.InputSchema = "other", json.RawMessage(`{"type":"array"}`)
		invalid = automation.Register(cx, tool)
		tool.Name, tool.InputSchema = "other", json.RawMessage(`{"type":"object"}`)
		tool.Start = func(context.Context, json.RawMessage, func(any, error)) {}
		both = automation.Register(cx, tool)
		tool.Start, tool.Handler = nil, nil
		neither = automation.Register(cx, tool)
	})
	app.Settle()
	if duplicate == nil || reserved == nil || invalid == nil || neither == nil || both == nil {
		t.Fatalf("invalid registrations: duplicate %v, reserved %v, schema %v, neither %v, both %v", duplicate, reserved, invalid, neither, both)
	}
	var isolated error
	other := Start(t, func(scope *core.Scope) core.Node {
		_, isolated = automation.Call(scope, t.Context(), "set_count", nil)
		return core.Text{}
	})
	other.Settle()
	if !errors.Is(isolated, protocol.ErrUnknownAppTool) {
		t.Fatalf("another graph found set_count: %v", isolated)
	}
	app.Post(owner.Dispose)
	app.Settle()
	if _, err := call(cx, `{"count":"4"}`); !errors.Is(err, protocol.ErrUnknownAppTool) {
		t.Fatalf("set_count survived owner disposal: %v", err)
	}
}

func TestAppAutomationToolAsync(t *testing.T) {
	var cx *core.Scope
	var started context.Context
	var reply func(any, error)
	var registration error
	app := Start(t, func(scope *core.Scope) core.Node {
		cx = scope
		registration = automation.Register(cx, automation.Tool{
			Name: "deferred", InputSchema: json.RawMessage(`{"type":"object"}`),
			Start: func(ctx context.Context, args json.RawMessage, done func(any, error)) {
				switch string(args) {
				case `{"post":true}`:
					cx.Post(func() {
						done("later", nil)
						done("duplicate", nil)
					})
				case `{"panic":true}`:
					panic("start failed")
				case `{"marshal":true}`:
					go done(make(chan int), nil)
				default:
					started, reply = ctx, done
				}
			},
		})
		return core.Text{}
	})
	if registration != nil {
		t.Fatal(registration)
	}
	var syncErr error
	app.Post(func() { _, syncErr = automation.Call(cx, t.Context(), "deferred", nil) })
	app.Settle()
	if syncErr == nil || !strings.Contains(syncErr.Error(), "CallAsync") || started != nil {
		t.Fatalf("synchronous call of deferred tool: %v, started %v", syncErr, started != nil)
	}

	type outcome struct {
		result json.RawMessage
		err    error
	}
	begin := func(ctx context.Context, args string) <-chan outcome {
		done := make(chan outcome, 2)
		app.Post(func() {
			automation.CallAsync(cx, ctx, "deferred", json.RawMessage(args), func(result json.RawMessage, err error) {
				done <- outcome{result, err}
			})
		})
		app.Settle()
		return done
	}
	receive := func(done <-chan outcome) outcome {
		t.Helper()
		select {
		case r := <-done:
			return r
		case <-time.After(2 * time.Second):
			t.Fatal("no reply")
			return outcome{}
		}
	}
	posted := begin(t.Context(), `{"post":true}`)
	if r := receive(posted); r.err != nil || string(r.result) != `"later"` {
		t.Fatalf("posted result: %s, %v", r.result, r.err)
	}
	select {
	case r := <-posted:
		t.Fatalf("duplicate reply delivered: %+v", r)
	default:
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := begin(ctx, "")
	if reply == nil || started == nil {
		t.Fatal("deferred tool did not start")
	}
	cancel()
	if r := receive(done); !errors.Is(r.err, context.Canceled) || len(r.result) != 0 {
		t.Fatalf("canceled call: %s, %v", r.result, r.err)
	}
	if !errors.Is(started.Err(), context.Canceled) {
		t.Fatalf("tool context not canceled: %v", started.Err())
	}
	reply("too late", nil)
	select {
	case r := <-done:
		t.Fatalf("late reply delivered: %+v", r)
	default:
	}
	for _, tc := range []struct{ args, want string }{
		{`{"panic":true}`, `tool "deferred" panicked: start failed`},
		{`{"marshal":true}`, "unsupported type: chan int"},
	} {
		if r := receive(begin(t.Context(), tc.args)); r.err == nil || !strings.Contains(r.err.Error(), tc.want) {
			t.Fatalf("%s: %s, %v", tc.args, r.result, r.err)
		}
	}
}

func TestAppAutomationToolAgent(t *testing.T) {
	if onTarget() {
		t.Skip("exercises the agent with the headless audio model")
	}
	synctest.Test(t, func(t *testing.T) {
		g := newAgent()
		t.Cleanup(g.close)
		// Don't start the unrelated idle model drain: it takes the agent's
		// request lock while the test advances fake time to the reply deadline.
		g.tick.Do(func() {})
		enabled, agent := devtools.Enabled, devtools.Automation
		devtools.Enabled, devtools.Automation = true, g
		t.Cleanup(func() { devtools.Enabled, devtools.Automation = enabled, agent })

		const soundURI = "asset:sound.wav"
		const duration = 80 * time.Millisecond
		var owner *core.Scope
		var pendingContext context.Context
		var lateReply func(any, error)
		app := Start(t, func(cx *core.Scope) core.Node {
			owner = cx.Child()
			text := core.NewSignal(cx, "ready")
			key := core.NewKey("tool owner", "wrong scope")
			owner.Post(func() { key.Provide(cx, "owning scope") })
			register := func(tool automation.Tool) {
				tool.InputSchema = json.RawMessage(`{"type":"object"}`)
				if err := automation.Register(owner, tool); err != nil {
					t.Error(err)
				}
			}
			register(automation.Tool{Name: "post_result", Start: func(_ context.Context, _ json.RawMessage, reply func(any, error)) {
				value := key.Use(cx)
				owner.Post(func() {
					text.Set("posted")
					reply(value, nil)
					reply("duplicate", nil)
				})
			}})
			register(automation.Tool{Name: "sound_duration", Start: func(_ context.Context, _ json.RawMessage, reply func(any, error)) {
				audio.LoadSound(owner, audio.Source{URI: soundURI}, func(sound *audio.Sound, err error) {
					if err != nil {
						reply(nil, err)
						return
					}
					reply(sound.Duration().Milliseconds(), nil)
				})
			}})
			register(automation.Tool{Name: "pending_result", Start: func(ctx context.Context, _ json.RawMessage, reply func(any, error)) {
				pendingContext, lateReply = ctx, reply
				text.Set("waiting")
			}})
			register(automation.Tool{Name: "immediate", Handler: func(context.Context, json.RawMessage) (any, error) {
				return "legacy", nil
			}})
			return core.Text{ContentFunc: text.Get}
		}, Environment(core.Environment{Audio: true}), func(a *App) {
			a.AudioDurations = map[string]time.Duration{soundURI: duration}
		})

		begin := func(name string) <-chan []byte {
			req, _ := json.Marshal(protocol.Request{ID: 9, Method: name, Params: json.RawMessage(`{}`)})
			done := make(chan []byte, 1)
			go func() { done <- g.Do(req) }()
			synctest.Wait() // The agent has queued its graph post.
			app.Settle()
			return done
		}
		answer := func(done <-chan []byte) protocol.Answer {
			t.Helper()
			var a protocol.Answer
			if err := json.Unmarshal(<-done, &a); err != nil || a.ID != 9 {
				t.Fatalf("agent reply: %+v, %v", a, err)
			}
			return a
		}
		for _, tc := range []struct{ name, want string }{
			{"post_result", `"owning scope"`}, {"sound_duration", "80"}, {"immediate", `"legacy"`},
		} {
			if a := answer(begin(tc.name)); a.Error != nil || string(a.Result) != tc.want {
				t.Fatalf("%s: %s, %v", tc.name, a.Result, a.Error)
			}
		}

		began := time.Now()
		pending := begin("pending_result")
		if pendingContext == nil || len(app.Query("text:waiting")) != 1 {
			t.Fatal("the app did not render while the tool was pending")
		}
		if deadline, ok := pendingContext.Deadline(); !ok || !deadline.Equal(began.Add(maxWait)) {
			t.Fatalf("tool deadline: %v, %v", deadline, ok)
		}
		if a := answer(pending); a.Error == nil || a.Error.Code != protocol.Timeout || time.Since(began) < maxWait {
			t.Fatalf("missing bounded Timeout: %+v", a)
		}
		lateReply("too late", nil)

		pending = begin("pending_result")
		app.Post(owner.Dispose)
		app.Settle()
		if a := answer(pending); a.Error == nil || a.Error.Code != protocol.Failed || !strings.Contains(a.Error.Message, "scope") {
			t.Fatalf("disposal did not fail the pending request: %+v", a)
		}
		if pendingContext.Err() != context.Canceled {
			t.Fatalf("disposed tool context: %v", pendingContext.Err())
		}
		lateReply("disposed", nil)
		if a := answer(begin("pending_result")); a.Error == nil || a.Error.Code != protocol.UnknownMethod {
			t.Fatalf("disposed tool remained callable: %+v", a)
		}
	})
}

func TestAppAutomationResource(t *testing.T) {
	var cx, owner *core.Scope
	var regText, regBin, regEmpty, regOverride, regBoth, regErr, regPanic error
	var state *core.Signal[string]
	app := Start(t, func(scope *core.Scope) core.Node {
		cx = scope
		state = core.NewSignal(cx, "initial")
		owner = cx.Child()
		regText = automation.RegisterResource(owner, automation.Resource{
			URI:         "app://state",
			Name:        "state",
			Description: "Current state",
			MIMEType:    "text/plain",
			Read: func(context.Context) (automation.ResourceContent, error) {
				return automation.ResourceContent{Text: "state=" + state.Get()}, nil
			},
		})
		regBin = automation.RegisterResource(owner, automation.Resource{
			URI:      "app://bytes",
			Name:     "bytes",
			MIMEType: "application/octet-stream",
			Read: func(context.Context) (automation.ResourceContent, error) {
				return automation.ResourceContent{Blob: []byte{0xde, 0xad, 0xbe, 0xef}}, nil
			},
		})
		regEmpty = automation.RegisterResource(owner, automation.Resource{
			URI:      "app://empty",
			Name:     "empty",
			MIMEType: "text/plain",
			Read: func(context.Context) (automation.ResourceContent, error) {
				return automation.ResourceContent{}, nil
			},
		})
		regOverride = automation.RegisterResource(owner, automation.Resource{
			URI:      "app://dynamic",
			Name:     "dynamic",
			MIMEType: "text/plain",
			Read: func(context.Context) (automation.ResourceContent, error) {
				return automation.ResourceContent{Text: `{"ok":true}`, MIMEType: "application/json"}, nil
			},
		})
		regBoth = automation.RegisterResource(owner, automation.Resource{
			URI:  "app://both",
			Name: "both",
			Read: func(context.Context) (automation.ResourceContent, error) {
				return automation.ResourceContent{Text: "x", Blob: []byte{1}}, nil
			},
		})
		regErr = automation.RegisterResource(owner, automation.Resource{
			URI:  "app://fail",
			Name: "fail",
			Read: func(context.Context) (automation.ResourceContent, error) {
				return automation.ResourceContent{}, errors.New("boom")
			},
		})
		regPanic = automation.RegisterResource(owner, automation.Resource{
			URI:  "app://panic",
			Name: "panic",
			Read: func(context.Context) (automation.ResourceContent, error) {
				panic("read exploded")
			},
		})
		return core.Text{ContentFunc: state.Get}
	})
	for _, err := range []error{regText, regBin, regEmpty, regOverride, regBoth, regErr, regPanic} {
		if err != nil {
			t.Fatal(err)
		}
	}
	read := func(scope *core.Scope, uri string) (automation.ResourceContent, error) {
		t.Helper()
		var content automation.ResourceContent
		var err error
		app.Post(func() { content, err = automation.ReadResource(scope, t.Context(), uri) })
		app.Settle()
		return content, err
	}
	if got, err := read(cx, "app://state"); err != nil || got.Text != "state=initial" || got.Blob != nil || got.MIMEType != "text/plain" {
		t.Fatalf("read app://state: %+v, %v", got, err)
	}
	app.Post(func() { state.Set("updated") })
	app.Settle()
	if got, err := read(cx, "app://state"); err != nil || got.Text != "state=updated" {
		t.Fatalf("read updated app://state: %+v, %v", got, err)
	}
	if got, err := read(cx, "app://bytes"); err != nil || string(got.Blob) != "\xde\xad\xbe\xef" || got.Text != "" || got.MIMEType != "application/octet-stream" {
		t.Fatalf("read app://bytes: %+v, %v", got, err)
	}
	if got, err := read(cx, "app://empty"); err != nil || got.Text != "" || got.Blob != nil || got.MIMEType != "text/plain" {
		t.Fatalf("read app://empty: %+v, %v", got, err)
	}
	if got, err := read(cx, "app://dynamic"); err != nil || got.Text != `{"ok":true}` || got.MIMEType != "application/json" {
		t.Fatalf("read app://dynamic: %+v, %v", got, err)
	}
	if _, err := read(cx, "app://both"); err == nil || !strings.Contains(err.Error(), "both Text and Blob") {
		t.Fatalf("both Text and Blob: %v", err)
	}
	if _, err := read(cx, "app://fail"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("handler error: %v", err)
	}
	if _, err := read(cx, "app://panic"); err == nil || !strings.Contains(err.Error(), "read exploded") {
		t.Fatalf("handler panic: %v", err)
	}
	if _, err := read(cx, "app://unknown"); !errors.Is(err, protocol.ErrUnknownAppResource) {
		t.Fatalf("unknown URI: %v", err)
	}

	var dup, badURI, noName, noRead error
	app.Post(func() {
		dup = automation.RegisterResource(cx, automation.Resource{
			URI: "app://state", Name: "dup",
			Read: func(context.Context) (automation.ResourceContent, error) { return automation.ResourceContent{}, nil },
		})
		badURI = automation.RegisterResource(cx, automation.Resource{
			URI: "/relative", Name: "rel",
			Read: func(context.Context) (automation.ResourceContent, error) { return automation.ResourceContent{}, nil },
		})
		noName = automation.RegisterResource(cx, automation.Resource{
			URI: "app://noname", Name: "",
			Read: func(context.Context) (automation.ResourceContent, error) { return automation.ResourceContent{}, nil },
		})
		noRead = automation.RegisterResource(cx, automation.Resource{
			URI: "app://noread", Name: "noread",
		})
	})
	app.Settle()
	if dup == nil || badURI == nil || noName == nil || noRead == nil {
		t.Fatalf("invalid registrations: dup=%v badURI=%v noName=%v noRead=%v", dup, badURI, noName, noRead)
	}

	var isolated error
	other := Start(t, func(scope *core.Scope) core.Node {
		_, isolated = automation.ReadResource(scope, t.Context(), "app://state")
		return core.Text{}
	})
	other.Settle()
	if !errors.Is(isolated, protocol.ErrUnknownAppResource) {
		t.Fatalf("another graph found app://state: %v", isolated)
	}

	app.Post(owner.Dispose)
	app.Settle()
	if _, err := read(cx, "app://state"); !errors.Is(err, protocol.ErrUnknownAppResource) {
		t.Fatalf("app://state survived owner disposal: %v", err)
	}
}

func TestAppAutomationResourceAgent(t *testing.T) {
	if onTarget() {
		t.Skip("exercises the agent directly against the headless graph")
	}
	g := newAgent()
	t.Cleanup(g.close)
	g.tick.Do(func() {})
	enabled, prevAgent := devtools.Enabled, devtools.Automation
	devtools.Enabled, devtools.Automation = true, g
	t.Cleanup(func() { devtools.Enabled, devtools.Automation = enabled, prevAgent })

	var owner *core.Scope
	var label *core.Signal[string]
	var key *core.Key[string]
	app := Start(t, func(cx *core.Scope) core.Node {
		owner = cx.Child()
		label = core.NewSignal(cx, "hello")
		key = core.NewKey("resource owner", "wrong scope")
		owner.Post(func() { key.Provide(cx, "owning scope") })
		return core.Text{ContentFunc: label.Get}
	})
	app.Settle()

	doReq := func(method string, params any) protocol.Answer {
		t.Helper()
		var raw json.RawMessage
		if params != nil {
			raw, _ = json.Marshal(params)
		}
		req, _ := json.Marshal(protocol.Request{ID: 11, Method: method, Params: raw})
		done := make(chan []byte, 1)
		go func() { done <- g.Do(req) }()
		deadline := time.Now().Add(2 * time.Second)
		for {
			app.Settle()
			select {
			case resp := <-done:
				var a protocol.Answer
				if err := json.Unmarshal(resp, &a); err != nil || a.ID != 11 {
					t.Fatalf("agent reply: %+v, %v", a, err)
				}
				return a
			default:
				if time.Now().After(deadline) {
					t.Fatalf("%s timed out", method)
				}
				time.Sleep(time.Millisecond)
			}
		}
	}

	// An app with no resources returns an empty list and NoMatch on read.
	empty := doReq(protocol.ListAppResources, nil)
	if empty.Error != nil {
		t.Fatalf("empty list: %+v", empty.Error)
	}
	var listed []protocol.AppResource
	if err := json.Unmarshal(empty.Result, &listed); err != nil || len(listed) != 0 {
		t.Fatalf("empty list result: %s, %v", empty.Result, err)
	}
	if miss := doReq(protocol.ReadAppResource, protocol.ReadAppResourceParams{URI: "app://missing"}); miss.Error == nil || miss.Error.Code != protocol.NoMatch {
		t.Fatalf("missing resource: %+v", miss)
	}
	if bad := doReq(protocol.ReadAppResource, protocol.ReadAppResourceParams{}); bad.Error == nil || bad.Error.Code != protocol.InvalidRequest {
		t.Fatalf("empty URI: %+v", bad)
	}

	// Register resources on the owning scope; Read runs on the graph goroutine under owner.
	var regErr1, regErr2 error
	app.Post(func() {
		regErr1 = automation.RegisterResource(owner, automation.Resource{
			URI:         "app://guide",
			Name:        "guide",
			Description: "Agent guide",
			MIMEType:    "text/markdown",
			Read: func(context.Context) (automation.ResourceContent, error) {
				return automation.ResourceContent{Text: key.Use(owner) + ":" + label.Get()}, nil
			},
		})
		regErr2 = automation.RegisterResource(owner, automation.Resource{
			URI:      "app://bin",
			Name:     "bin",
			MIMEType: "application/octet-stream",
			Read: func(context.Context) (automation.ResourceContent, error) {
				return automation.ResourceContent{Blob: []byte{1, 2, 3}}, nil
			},
		})
	})
	app.Settle()
	if regErr1 != nil || regErr2 != nil {
		t.Fatalf("register resources: %v, %v", regErr1, regErr2)
	}

	listAns := doReq(protocol.ListAppResources, nil)
	if listAns.Error != nil {
		t.Fatalf("list resources: %+v", listAns.Error)
	}
	if err := json.Unmarshal(listAns.Result, &listed); err != nil || len(listed) != 2 {
		t.Fatalf("list resources: %s, %v", listAns.Result, err)
	}
	if listed[0].URI != "app://bin" || listed[1].URI != "app://guide" || listed[1].Description != "Agent guide" || listed[1].MIMEType != "text/markdown" {
		t.Fatalf("listed resources: %+v", listed)
	}

	readAns := doReq(protocol.ReadAppResource, protocol.ReadAppResourceParams{URI: "app://guide"})
	if readAns.Error != nil {
		t.Fatalf("read app://guide: %+v", readAns.Error)
	}
	var content protocol.AppResourceContent
	if err := json.Unmarshal(readAns.Result, &content); err != nil || content.URI != "app://guide" || content.MIMEType != "text/markdown" || content.Text != "owning scope:hello" || content.Blob != nil {
		t.Fatalf("read app://guide content: %+v, %v", content, err)
	}

	binAns := doReq(protocol.ReadAppResource, protocol.ReadAppResourceParams{URI: "app://bin"})
	if binAns.Error != nil {
		t.Fatalf("read app://bin: %+v", binAns.Error)
	}
	var binContent protocol.AppResourceContent
	if err := json.Unmarshal(binAns.Result, &binContent); err != nil || string(binContent.Blob) != "\x01\x02\x03" || binContent.Text != "" {
		t.Fatalf("read app://bin content: %+v, %v", binContent, err)
	}

	app.Post(owner.Dispose)
	app.Settle()
	if after := doReq(protocol.ReadAppResource, protocol.ReadAppResourceParams{URI: "app://guide"}); after.Error == nil || after.Error.Code != protocol.NoMatch {
		t.Fatalf("disposed resource remained readable: %+v", after)
	}
}

func TestAppAutomationMultiGraphToolsAndResources(t *testing.T) {
	if onTarget() {
		t.Skip("exercises the agent directly against headless graphs")
	}
	g := newAgent()
	t.Cleanup(g.close)
	g.tick.Do(func() {})
	enabled, prevAgent := devtools.Enabled, devtools.Automation
	devtools.Enabled, devtools.Automation = true, g
	t.Cleanup(func() { devtools.Enabled, devtools.Automation = enabled, prevAgent })

	var cx1, cx2, dupOwner *core.Scope
	app1 := Start(t, func(cx *core.Scope) core.Node {
		cx1 = cx
		if err := automation.Register(cx, automation.Tool{
			Name:        "set_count",
			Description: "Graph 1 tool",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Handler: func(_ context.Context, _ json.RawMessage) (any, error) {
				return "from-g1", nil
			},
		}); err != nil {
			t.Error(err)
		}
		if err := automation.RegisterResource(cx, automation.Resource{
			URI:      "app://g1",
			Name:     "g1",
			MIMEType: "text/plain",
			Read: func(context.Context) (automation.ResourceContent, error) {
				return automation.ResourceContent{Text: "res-g1"}, nil
			},
		}); err != nil {
			t.Error(err)
		}
		return core.Text{Content: "graph1"}
	})
	app2 := Start(t, func(cx *core.Scope) core.Node {
		cx2 = cx
		if err := automation.Register(cx, automation.Tool{
			Name:        "export_doc",
			Description: "Graph 2 tool",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Handler: func(_ context.Context, _ json.RawMessage) (any, error) {
				return "from-g2", nil
			},
		}); err != nil {
			t.Error(err)
		}
		if err := automation.RegisterResource(cx, automation.Resource{
			URI:      "app://g2",
			Name:     "g2",
			MIMEType: "text/plain",
			Read: func(context.Context) (automation.ResourceContent, error) {
				return automation.ResourceContent{Text: "res-g2"}, nil
			},
		}); err != nil {
			t.Error(err)
		}
		return core.Text{Content: "graph2"}
	})
	app1.Settle()
	app2.Settle()

	doReq := func(method string, params any) protocol.Answer {
		t.Helper()
		var raw json.RawMessage
		if params != nil {
			raw, _ = json.Marshal(params)
		}
		req, _ := json.Marshal(protocol.Request{ID: 17, Method: method, Params: raw})
		done := make(chan []byte, 1)
		go func() { done <- g.Do(req) }()
		deadline := time.Now().Add(2 * time.Second)
		for {
			app1.Settle()
			app2.Settle()
			select {
			case resp := <-done:
				var a protocol.Answer
				if err := json.Unmarshal(resp, &a); err != nil || a.ID != 17 {
					t.Fatalf("agent reply: %+v, %v", a, err)
				}
				return a
			default:
				if time.Now().After(deadline) {
					t.Fatalf("%s timed out", method)
				}
				time.Sleep(time.Millisecond)
			}
		}
	}

	// Repeated requests must return deterministic merged lists and always route to the owning graph.
	for i := range 20 {
		listTools := doReq(protocol.ListAppTools, nil)
		if listTools.Error != nil {
			t.Fatalf("iter %d list tools: %+v", i, listTools.Error)
		}
		var tools []protocol.AppTool
		if err := json.Unmarshal(listTools.Result, &tools); err != nil {
			t.Fatalf("iter %d unmarshal tools: %v", i, err)
		}
		if len(tools) != 2 || tools[0].Name != "export_doc" || tools[1].Name != "set_count" {
			t.Fatalf("iter %d tools = %+v, want [export_doc set_count]", i, tools)
		}

		if r := doReq("set_count", map[string]any{}); r.Error != nil || string(r.Result) != `"from-g1"` {
			t.Fatalf("iter %d set_count = %s, %+v", i, r.Result, r.Error)
		}
		if r := doReq("export_doc", map[string]any{}); r.Error != nil || string(r.Result) != `"from-g2"` {
			t.Fatalf("iter %d export_doc = %s, %+v", i, r.Result, r.Error)
		}

		listRes := doReq(protocol.ListAppResources, nil)
		if listRes.Error != nil {
			t.Fatalf("iter %d list resources: %+v", i, listRes.Error)
		}
		var resources []protocol.AppResource
		if err := json.Unmarshal(listRes.Result, &resources); err != nil {
			t.Fatalf("iter %d unmarshal resources: %v", i, err)
		}
		if len(resources) != 2 || resources[0].URI != "app://g1" || resources[1].URI != "app://g2" {
			t.Fatalf("iter %d resources = %+v, want [app://g1 app://g2]", i, resources)
		}

		var c1, c2 protocol.AppResourceContent
		r1 := doReq(protocol.ReadAppResource, protocol.ReadAppResourceParams{URI: "app://g1"})
		if r1.Error != nil || json.Unmarshal(r1.Result, &c1) != nil || c1.Text != "res-g1" {
			t.Fatalf("iter %d read app://g1 = %s, %+v", i, r1.Result, r1.Error)
		}
		r2 := doReq(protocol.ReadAppResource, protocol.ReadAppResourceParams{URI: "app://g2"})
		if r2.Error != nil || json.Unmarshal(r2.Result, &c2) != nil || c2.Text != "res-g2" {
			t.Fatalf("iter %d read app://g2 = %s, %+v", i, r2.Result, r2.Error)
		}
	}

	// Unknown tool/resource returns UnknownMethod / NoMatch.
	if miss := doReq("no_such_tool", map[string]any{}); miss.Error == nil || miss.Error.Code != protocol.UnknownMethod {
		t.Fatalf("unknown tool = %+v, want UnknownMethod", miss)
	}
	if miss := doReq(protocol.ReadAppResource, protocol.ReadAppResourceParams{URI: "app://missing"}); miss.Error == nil || miss.Error.Code != protocol.NoMatch {
		t.Fatalf("unknown resource = %+v, want NoMatch", miss)
	}

	// A name or URI registered by both graphs is omitted from listings and rejected deterministically.
	app1.Post(func() {
		dupOwner = cx1.Child()
		if err := automation.Register(dupOwner, automation.Tool{
			Name:        "shared_tool",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Handler:     func(context.Context, json.RawMessage) (any, error) { return "dup-g1", nil },
		}); err != nil {
			t.Error(err)
		}
		if err := automation.RegisterResource(dupOwner, automation.Resource{
			URI:  "app://shared",
			Name: "shared",
			Read: func(context.Context) (automation.ResourceContent, error) {
				return automation.ResourceContent{Text: "dup-g1"}, nil
			},
		}); err != nil {
			t.Error(err)
		}
	})
	app2.Post(func() {
		if err := automation.Register(cx2, automation.Tool{
			Name:        "shared_tool",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Handler:     func(context.Context, json.RawMessage) (any, error) { return "dup-g2", nil },
		}); err != nil {
			t.Error(err)
		}
		if err := automation.RegisterResource(cx2, automation.Resource{
			URI:  "app://shared",
			Name: "shared",
			Read: func(context.Context) (automation.ResourceContent, error) {
				return automation.ResourceContent{Text: "dup-g2"}, nil
			},
		}); err != nil {
			t.Error(err)
		}
	})
	app1.Settle()
	app2.Settle()

	var tools []protocol.AppTool
	if err := json.Unmarshal(doReq(protocol.ListAppTools, nil).Result, &tools); err != nil {
		t.Fatal(err)
	}
	if len(tools) != 2 || tools[0].Name != "export_doc" || tools[1].Name != "set_count" {
		t.Fatalf("duplicate tool leaked into list: %+v", tools)
	}
	if dupCall := doReq("shared_tool", map[string]any{}); dupCall.Error == nil || dupCall.Error.Code != protocol.Failed || !strings.Contains(dupCall.Error.Message, "multiple graphs") {
		t.Fatalf("duplicate tool call = %+v, want Failed mentioning multiple graphs", dupCall)
	}

	var resources []protocol.AppResource
	if err := json.Unmarshal(doReq(protocol.ListAppResources, nil).Result, &resources); err != nil {
		t.Fatal(err)
	}
	if len(resources) != 2 || resources[0].URI != "app://g1" || resources[1].URI != "app://g2" {
		t.Fatalf("duplicate resource leaked into list: %+v", resources)
	}
	if dupRead := doReq(protocol.ReadAppResource, protocol.ReadAppResourceParams{URI: "app://shared"}); dupRead.Error == nil || dupRead.Error.Code != protocol.Failed || !strings.Contains(dupRead.Error.Message, "multiple graphs") {
		t.Fatalf("duplicate resource read = %+v, want Failed mentioning multiple graphs", dupRead)
	}

	// Once graph 1 disposes its duplicate, graph 2's tool and resource become unambiguous and callable.
	app1.Post(dupOwner.Dispose)
	app1.Settle()

	if r := doReq("shared_tool", map[string]any{}); r.Error != nil || string(r.Result) != `"dup-g2"` {
		t.Fatalf("unambiguous shared_tool = %s, %+v", r.Result, r.Error)
	}
	var c protocol.AppResourceContent
	if r := doReq(protocol.ReadAppResource, protocol.ReadAppResourceParams{URI: "app://shared"}); r.Error != nil || json.Unmarshal(r.Result, &c) != nil || c.Text != "dup-g2" {
		t.Fatalf("unambiguous app://shared = %s, %+v", r.Result, r.Error)
	}
}
