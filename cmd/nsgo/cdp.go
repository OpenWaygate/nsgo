package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// cdp is a connection to a browser over the Chrome DevTools protocol: a pair
// of NUL-delimited JSON pipes, the sessions of the pages attached to it
// flattened into it.
type cdp struct {
	r       io.ReadCloser
	w       io.WriteCloser
	writeMu sync.Mutex

	mu      sync.Mutex
	closed  bool
	next    int64
	pending map[int64]chan cdpMessage
	// on receives each event, on the reading goroutine.
	on func(cdpMessage)
	// sessions routes session-scoped events by SessionID so concurrent pages
	// share one browser connection without overwriting each other's handler.
	sessions map[string]func(cdpMessage)
	// readDone closes once the reading goroutine exits.
	readDone chan struct{}
	// done closes once the browser has been waited for and exitErr holds its error.
	done      chan struct{}
	exitErr   error
	stop      context.CancelFunc
	kill      func()
	profile   string
	closeOnce sync.Once
	pipeOnce  sync.Once
}

type cdpMessage struct {
	ID        int64           `json:"id,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	Method    string          `json:"method,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// browserPaths are where Chrome, Chromium and Edge install, by system.
var browserPaths = map[string][]string{
	"darwin": {
		"/Applications/Google Chrome for Testing.app/Contents/MacOS/Google Chrome for Testing",
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Chromium.app/Contents/MacOS/Chromium",
		"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
	},
	"linux":   {"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "microsoft-edge"},
	"windows": {`C:\Program Files\Google\Chrome\Application\chrome.exe`, `C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`},
}

const browserShutdownDelay = 10 * time.Second

// findBrowser finds a Chromium browser: NSGO_BROWSER, else an installed
// Chrome, Chromium or Edge. NSGo never downloads one.
func findBrowser() (string, error) {
	if b := os.Getenv("NSGO_BROWSER"); b != "" {
		return b, nil
	}
	for _, p := range browserPaths[runtime.GOOS] {
		if path, err := exec.LookPath(p); err == nil {
			return path, nil
		}
	}
	return "", errors.New("the web target needs Chrome, Chromium or Edge: install one, or set NSGO_BROWSER to its executable")
}

func browserArgs(goos, profile string) []string {
	args := []string{"--headless=new", "--remote-debugging-pipe", "--user-data-dir=" + profile,
		// Match the browser's device scale to the emulated test viewport: mismatched scales halve DOM wheel deltas while native scrolling still moves the full requested CSS distance.
		fmt.Sprintf("--force-device-scale-factor=%d", webTestScale),
		"--no-first-run", "--no-default-browser-check", "--disable-extensions", "--mute-audio",
		// A fine, hovering pointer, as Playwright gives it: headless finds
		// no input device and would measure as a touch screen.
		"--blink-settings=primaryHoverType=2,availableHoverTypes=2,primaryPointerType=4,availablePointerTypes=4",
		// Keep WebGL and WebGPU on SwiftShader where there is no GPU, as on CI runners: Chrome 159 no longer falls back to it on its own and reports neither API.
		"--enable-unsafe-swiftshader",
		// Fake microphones and cameras, whose prompts the browser answers itself, as a headless one has no one to ask: pages capture what their frames allow.
		"--use-fake-device-for-media-stream", "--use-fake-ui-for-media-stream"}
	if goos == "darwin" {
		// Chrome's code-signature clone persists unless the browser exits cleanly.
		args = append(args, "--disable-features=MacAppCodeSignClone")
	}
	return append(args, "about:blank")
}

func newPipeCDP(r io.ReadCloser, w io.WriteCloser) *cdp {
	c := &cdp{
		r:        r,
		w:        w,
		pending:  map[int64]chan cdpMessage{},
		readDone: make(chan struct{}),
	}
	go c.read()
	return c
}

// startBrowser starts a headless browser with a profile of its own and
// connects to it over --remote-debugging-pipe.
func startBrowser(ctx context.Context) (*cdp, error) {
	path, err := findBrowser()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	profile, err := os.MkdirTemp("", "nsgo-browser-")
	if err != nil {
		return nil, err
	}
	logPath := filepath.Join(profile, "browser.log")
	log, err := os.Create(logPath)
	if err != nil {
		os.RemoveAll(profile)
		return nil, err
	}
	toBrowserR, toBrowserW, err := os.Pipe()
	if err != nil {
		log.Close()
		os.RemoveAll(profile)
		return nil, err
	}
	fromBrowserR, fromBrowserW, err := os.Pipe()
	if err != nil {
		toBrowserR.Close()
		toBrowserW.Close()
		log.Close()
		os.RemoveAll(profile)
		return nil, err
	}
	pipes := browserPipes{
		in:     toBrowserR,
		out:    fromBrowserW,
		parent: []*os.File{toBrowserW, fromBrowserR},
	}
	proc, err := startBrowserProcess(path, browserArgs(runtime.GOOS, profile), log, pipes)
	log.Close()
	if err != nil {
		toBrowserW.Close()
		fromBrowserR.Close()
		os.RemoveAll(profile)
		return nil, err
	}
	browserCtx, stop := context.WithCancel(ctx)
	var connected atomic.Pointer[cdp]
	c := &cdp{
		r:        fromBrowserR,
		w:        toBrowserW,
		pending:  map[int64]chan cdpMessage{},
		readDone: make(chan struct{}),
		done:     make(chan struct{}),
		stop:     stop,
		kill:     proc.kill,
		profile:  profile,
	}
	go func() {
		c.exitErr = proc.wait()
		close(c.done)
	}()
	go func() {
		select {
		case <-c.done:
			return
		case <-browserCtx.Done():
		}
		if browser := connected.Load(); browser == nil || browser.requestClose() != nil {
			proc.terminate()
		}
		select {
		case <-c.done:
		case <-time.After(browserShutdownDelay):
			proc.kill()
		}
	}()
	go c.read()
	failed := func(err error) (*cdp, error) {
		stop()
		<-c.done
		c.closePipes()
		<-c.readDone
		// Read only after Wait, when the child has stopped writing.
		if log, readErr := os.Open(logPath); readErr == nil {
			if info, statErr := log.Stat(); statErr == nil {
				log.Seek(max(info.Size()-8192, 0), 0)
			}
			data, _ := io.ReadAll(log)
			log.Close()
			if text := strings.TrimSpace(string(data)); text != "" {
				err = fmt.Errorf("%w\nbrowser stderr: %s", err, text)
			}
		}
		os.RemoveAll(profile)
		return nil, err
	}
	// A cold browser competes with the package tests on hosted runners.
	// Probe readiness over the pipe so a crash or cancellation reports cleanly.
	startup, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := c.callContext(startup, "", "Browser.getVersion", nil); err != nil {
		if ctx.Err() != nil {
			return failed(fmt.Errorf("waiting for the browser's DevTools pipe: %w", ctx.Err()))
		}
		if startup.Err() != nil {
			return failed(fmt.Errorf("waiting for the browser's DevTools pipe: %w", startup.Err()))
		}
		select {
		case <-c.done:
			return failed(fmt.Errorf("the browser exited before its DevTools pipe was ready: %v", c.exitErr))
		case <-time.After(2 * time.Second):
			return failed(fmt.Errorf("waiting for the browser's DevTools pipe: %w", err))
		}
	}
	connected.Store(c)
	return c, nil
}

func (c *cdp) failPending() {
	c.mu.Lock()
	c.closed = true
	for id, ch := range c.pending {
		close(ch)
		delete(c.pending, id)
	}
	c.mu.Unlock()
}

func (c *cdp) read() {
	defer close(c.readDone)
	br := bufio.NewReaderSize(c.r, 64*1024)
	for {
		raw, err := br.ReadBytes(0)
		if err != nil {
			c.failPending()
			return
		}
		raw = raw[:len(raw)-1]
		if len(raw) == 0 {
			continue
		}
		var m cdpMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			c.failPending()
			return
		}
		if m.ID != 0 {
			c.mu.Lock()
			ch := c.pending[m.ID]
			delete(c.pending, m.ID)
			c.mu.Unlock()
			if ch != nil {
				ch <- m
			}
			continue
		}
		c.mu.Lock()
		on := c.on
		var sessionOn func(cdpMessage)
		if m.SessionID != "" {
			sessionOn = c.sessions[m.SessionID]
		}
		c.mu.Unlock()
		if sessionOn != nil {
			sessionOn(m)
		}
		if on != nil {
			on(m)
		}
	}
}

func (c *cdp) onSession(session string, fn func(cdpMessage)) {
	c.mu.Lock()
	if c.sessions == nil {
		c.sessions = map[string]func(cdpMessage){}
	}
	c.sessions[session] = fn
	c.mu.Unlock()
}

func (c *cdp) offSession(session string) {
	if session == "" {
		return
	}
	c.mu.Lock()
	delete(c.sessions, session)
	c.mu.Unlock()
}

func (c *cdp) send(m cdpMessage) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	data = append(data, 0)
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.w == nil {
		return errors.New("the browser pipe is closed")
	}
	_, err = c.w.Write(data)
	return err
}

// call calls method in session ("" for the browser) and returns its
// result.
func (c *cdp) call(session, method string, params any) (json.RawMessage, error) {
	return c.callContext(context.Background(), session, method, params)
}

func (c *cdp) callContext(ctx context.Context, session, method string, params any) (json.RawMessage, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	if params == nil {
		raw = []byte("{}")
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errors.New("the browser closed")
	}
	c.next++
	id := c.next
	ch := make(chan cdpMessage, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	if err := c.send(cdpMessage{ID: id, SessionID: session, Method: method, Params: raw}); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, err
	}
	timer := time.NewTimer(60 * time.Second)
	defer timer.Stop()
	select {
	case m, ok := <-ch:
		if !ok {
			return nil, errors.New("the browser closed")
		}
		if m.Error != nil {
			return nil, fmt.Errorf("%s: %s", method, m.Error.Message)
		}
		return m.Result, nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, ctx.Err()
	case <-timer.C:
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, fmt.Errorf("%s: no answer", method)
	}
}

// requestClose sends Browser.close without waiting for a response. The
// browser may close its pipe before replying, so exec waits on the process.
func (c *cdp) requestClose() error {
	c.mu.Lock()
	c.next++
	id := c.next
	c.mu.Unlock()
	if f, ok := c.w.(*os.File); ok {
		_ = f.SetWriteDeadline(time.Now().Add(time.Second))
	}
	return c.send(cdpMessage{ID: id, Method: "Browser.close"})
}

func (c *cdp) closePipes() {
	c.pipeOnce.Do(func() {
		c.writeMu.Lock()
		if c.w != nil {
			_ = c.w.Close()
		}
		c.writeMu.Unlock()
		if c.r != nil {
			_ = c.r.Close()
		}
	})
}

func (c *cdp) close() {
	c.closeOnce.Do(func() {
		if c.stop != nil {
			c.stop()
		} else if c.w != nil {
			closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			_, _ = c.callContext(closeCtx, "", "Browser.close", nil)
			cancel()
		}
		if c.done != nil {
			select {
			case <-c.done:
			case <-time.After(3 * time.Second):
				c.kill()
				<-c.done
			}
		}
		c.closePipes()
		if c.readDone != nil {
			<-c.readDone
		}
		if c.profile != "" {
			os.RemoveAll(c.profile)
		}
	})
}
