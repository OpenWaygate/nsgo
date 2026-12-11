// Package terminal is a terminal for NSGo apps: a View that runs the
// user's shell, or any program, in a pseudo-terminal, with Ghostty's
// terminal emulator, libghostty-vt, loaded at run time with no cgo.
//
// It runs programs on macOS, Linux and Windows, and remote sessions (Options.Conn) there, on iOS, Android and in the browser; elsewhere New returns an error. It does what terminals do: colors (16, 256 and 24-bit) and styles, wide characters and grapheme clusters, a scrollback that reflows, the alternate screen, the keyboard as programs ask (legacy sequences, modifyOtherKeys or the Kitty keyboard protocol), bracketed paste, the title (OSC 0 and 2) and the working directory (OSC 7).
package terminal

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nsgo-dev/nsgo/base/terminal/internal/library"
	"github.com/nsgo-dev/nsgo/base/terminal/internal/pty"
	"github.com/nsgo-dev/nsgo/base/terminal/internal/vt"
	"github.com/nsgo-dev/nsgo/base/terminal/locales"
)

// Options configure a terminal.
type Options struct {
	// Command is the program and its arguments: the user's login shell
	// when empty ($SHELL, else /bin/zsh on macOS and /bin/sh elsewhere,
	// and PowerShell on Windows).
	Command []string
	// Dir is the program's working directory: the home directory when
	// empty.
	Dir string
	// Env adds to the app's environment, which has TERM=xterm-256color,
	// COLORTERM=truecolor, and LANG=en_US.UTF-8 when no locale is set.
	Env []string
	// Conn connects the terminal to what reads and writes, as an SSH
	// session, instead of a program. A Conn with ResizePixels(cols, rows,
	// cellWidth, cellHeight int) error, or else Resize(cols, rows int) error,
	// is told the screen's size; resize calls are made one at a time, in
	// order, and may be coalesced so the latest size is always delivered last.
	Conn io.ReadWriteCloser
	// ResizeByConn leaves the size of the screen to whoever reads Conn: a
	// view asks Conn's ResizePixels(cols, rows, cellWidth, cellHeight int)
	// error, or else its Resize, for the size it fits, and the screen keeps
	// its size until Resize sets it, as a terminal showing a server's
	// (see Mirror) does for the frames that come.
	ResizeByConn bool
	// Scrollback is about how many bytes of output to keep above the
	// screen: 10 MB when zero, none when negative.
	Scrollback int
	// ImageLimit bounds Kitty graphics storage in bytes: 64 MiB when zero, disabled when negative.
	ImageLimit int64
	// Cursor is the cursor programs reset to: a block when zero.
	Cursor CursorStyle
	// CursorBlink sets the default blinking state. Programs
	// can override it with DECSCUSR or DEC mode 12.
	CursorBlink bool
	// OnTitle, OnDir, OnExit and OnBell run on a goroutine of the terminal
	// when the program sets the title, changes the working directory (OSC 7),
	// ends or rings the bell. OnBell also fires when input cannot be queued
	// because the input buffer is full.
	OnTitle func(title string)
	OnDir   func(dir string)
	OnExit  func(code int)
	OnBell  func()
	// OnNotification runs on a goroutine of the terminal when the program
	// requests a desktop notification (OSC 9 or OSC 777), outside the
	// terminal's lock. OSC 9 has an empty title.
	OnNotification func(title, body string)
	// OnOutput runs on a goroutine of the terminal with a copy of each chunk
	// of raw bytes read from the program or Conn (or passed to Feed), after
	// the emulator processes it and outside the terminal's lock.
	OnOutput func(p []byte)
	// OnSearch runs on the engine as the status of the search changes.
	OnSearch func(s SearchStatus)
	// OnCommandMark runs on a goroutine of the terminal when the shell reports
	// an OSC 133 prompt or command boundary (A, B, C, or D).
	OnCommandMark func(mark CommandMark)
}

// Modes is a snapshot of a terminal's active protocol and screen modes.
type Modes struct {
	AltScreen          bool
	BracketedPaste     bool
	ApplicationCursor  bool
	ApplicationKeypad  bool
	MouseTracking      bool
	SynchronizedOutput bool
	FocusEvents        bool
	InBandResize       bool
	ModifyOtherKeys    bool
	KittyKeyboardFlags int
}

// KeyModes returns the subset of m that affects keyboard encoding.
func (m Modes) KeyModes() KeyModes {
	return KeyModes{
		ApplicationCursor: m.ApplicationCursor,
		ApplicationKeypad: m.ApplicationKeypad,
		KittyFlags:        m.KittyKeyboardFlags,
		ModifyOtherKeys:   m.ModifyOtherKeys,
	}
}

// CursorStyle is the shape of the cursor.
type CursorStyle int

const (
	CursorBlock CursorStyle = iota
	CursorBar
	CursorUnderline
)

// Terminal is a terminal emulator and the program it runs. Its methods are
// safe from any goroutine.
type Terminal struct {
	opts      Options
	clipboard *clipboardHost // guarded by mu
	in        inputQueue
	resizes   resizeQueue

	// rsMu guards rs so painting and EndUpdate run outside mu without racing
	// renderHold or Close. Lock order when both are needed: rsMu before mu.
	rsMu sync.Mutex
	rs   *vt.RenderState

	// mu guards the emulator, which the reader changes and views read.
	mu      sync.Mutex
	term    *vt.Terminal
	keys    *vt.KeyEncoder
	size    gridSize
	events  events
	lastDir string
	closed  bool
	// held is a program's synchronized update (mode 2026), during which
	// views draw the render state as it was when it started.
	held      bool
	heldSince time.Time
	// animEpoch is the first clock reading passed to AnimationTick so the
	// terminal keeps one monotonic millisecond origin for its lifetime.
	animEpoch  time.Time
	animLastMS uint64
	theme      *Theme
	// mirrors are the terminal's Mirrors, each passing on what programs
	// copy; asked is the size a view last asked Conn for.
	mirrors    []*Mirror
	asked      gridSize
	find       search
	contentGen uint64
	marks      commandTracker
	// lang is the language of the app showing the terminal, which says
	// the terminal's own lines.
	lang string

	// src is the program's pseudo-terminal, or Conn: nil until the
	// program starts, from launch.
	src io.ReadWriteCloser
	// srcClosed tells that src was closed, which happens once.
	srcClosed bool
	proc      *pty.PTY
	launch    *pty.Options
	timer     *time.Timer

	draw     atomic.Pointer[func()] // asks the view for a frame
	done     chan struct{}
	doneOnce sync.Once
	code     atomic.Int64
}

// gridSize is the size of the screen in cells and of a cell in pixels.
type gridSize struct{ cols, rows, cellW, cellH int }

type notification struct {
	title, body string
}

// events are what a program did while the reader wrote its output, for
// the callbacks, which run once the lock is released.
type events struct {
	title         bool
	dir           bool
	bells         int
	notifications []notification
	clipboard     []func()
	marks         []CommandMark
}

var load struct {
	once sync.Once
	err  error
}

// Load loads libghostty-vt, once, from LibraryPath. New calls it; call it
// earlier to report a missing library before showing a terminal.
func Load() error {
	load.once.Do(func() {
		if !vt.Supported {
			load.err = fmt.Errorf("terminal: not supported on %s/%s", runtime.GOOS, runtime.GOARCH)
			return
		}
		var path string
		if path, load.err = LibraryPath(); load.err == nil {
			load.err = vt.Load(path)
		}
	})
	return load.err
}

// LibraryPath returns the embedded module identity in a browser, or the libghostty-vt the native terminal loads, the first of: the file $NSGO_GHOSTTY_VT names; the one beside the executable, or in its iOS or Catalyst GhosttyVT.framework or macOS Frameworks; the build the package embeds for the platform, written once into the user's cache (<cache>/nsgo/libghostty-vt/<sha256>/).
func LibraryPath() (string, error) { return library.Find() }

// New makes a terminal running opts.Command, or connected to opts.Conn.
// The program starts once a view shows the terminal, at the size of the
// view, or half a second later at 80×24 when none does.
func New(opts Options) (*Terminal, error) {
	if err := Load(); err != nil {
		return nil, err
	}
	t := &Terminal{opts: opts, done: make(chan struct{}), size: gridSize{80, 24, 8, 16}}
	var err error
	t.term, err = vt.NewTerminal(80, 24, vt.Effects{
		WritePTY: func(p []byte) {
			if t.in.pushKind(bytes.Clone(p), inputNormal) == pushRefused {
				t.events.bells++
			}
		},
		Bell:          func() { t.events.bells++ },
		TitleChanged:  func() { t.events.title = true },
		PwdChanged:    func() { t.events.dir = true },
		RenderHold:    t.renderHold,
		Clipboard:     t.writeClipboard,
		ClipboardRead: t.requestClipboard,
		Size:          func() (int, int, int, int) { return t.size.cols, t.size.rows, t.size.cellW, t.size.cellH },
		Dark:          func() bool { return t.theme == nil || t.theme.dark() },
		Notify: func(title, body string) {
			t.events.notifications = append(t.events.notifications, notification{title: title, body: body})
		},
		SemanticPrompt: t.handleSemanticPrompt,
	})
	if err != nil {
		return nil, err
	}
	t.term.SetTerminfoName("xterm-256color")
	limit := opts.ImageLimit
	if limit == 0 {
		limit = 64 << 20
	}
	t.term.SetImageLimit(uint64(max(limit, 0)))
	// Grapheme clusters take the cells of their width, as in Ghostty.
	t.term.SetModeDefault(vt.ModeGraphemes, true)
	switch {
	case opts.Scrollback < 0:
		t.term.SetScrollback(0)
	case opts.Scrollback > 0:
		t.term.SetScrollback(opts.Scrollback)
	default:
		t.term.SetScrollback(10 << 20)
	}
	t.term.SetDefaultCursor(vtCursor(opts.Cursor), opts.CursorBlink)
	if t.rs, err = vt.NewRenderState(); err != nil {
		t.term.Free()
		return nil, err
	}
	t.useTheme(DarkTheme())
	if opts.Conn != nil {
		t.src = opts.Conn
		t.run()
		return t, nil
	}
	if runtime.GOOS == "ios" || runtime.GOOS == "android" || runtime.GOOS == "js" {
		t.rs.Free()
		t.term.Free()
		return nil, fmt.Errorf("terminal: %s runs no local programs; give Options.Conn a remote session", runtime.GOOS)
	}
	path, args, err := command(opts.Command)
	if err != nil {
		t.rs.Free()
		t.term.Free()
		return nil, err
	}
	dir := opts.Dir
	if dir == "" {
		dir, _ = os.UserHomeDir()
	}
	if absolute, err := filepath.Abs(dir); err == nil {
		dir = absolute
	}
	t.opts.Dir = dir
	t.launch = &pty.Options{Path: path, Args: args, Dir: dir, Env: environment(opts.Env)}
	if runtime.GOOS == "windows" {
		// ConPTY keeps a screen of its own, which a resize pulling rows
		// back from the scrollback would disagree with.
		t.term.SetResizePullBack(false)
	}
	t.mu.Lock()
	t.timer = time.AfterFunc(500*time.Millisecond, func() {
		t.mu.Lock()
		o := t.launch
		t.launch = nil
		t.mu.Unlock()
		t.start(o)
	})
	t.mu.Unlock()
	return t, nil
}

// queueClip adds what a program copied to what a Mirror has to pass on,
// keeping the latest few if nothing frames them.
func queueClip(q []string, text string) []string {
	if len(q) >= 16 {
		q = q[1:]
	}
	return append(q, text)
}

// run reads the output and writes the input of the program, or Conn.
func (t *Terminal) run() {
	go t.read()
	go t.in.run(t.src)
	if fn := connResizer(t.src); fn != nil {
		go t.resizes.run(fn)
	}
}

func connResizer(src io.ReadWriteCloser) func(gridSize) {
	switch c := src.(type) {
	case *pty.PTY:
		return nil
	case interface {
		ResizePixels(cols, rows, cellWidth, cellHeight int) error
	}:
		return func(s gridSize) { _ = c.ResizePixels(s.cols, s.rows, s.cellW, s.cellH) }
	case interface{ Resize(cols, rows int) error }:
		return func(s gridSize) { _ = c.Resize(s.cols, s.rows) }
	}
	return nil
}

// start starts the program of o, which the caller took, in a
// pseudo-terminal of the screen's size.
func (t *Terminal) start(o *pty.Options) {
	if o == nil {
		return
	}
	t.mu.Lock()
	s := t.size
	t.mu.Unlock()
	o.Cols, o.Rows, o.Width, o.Height = s.cols, s.rows, s.cols*s.cellW, s.rows*s.cellH
	proc, err := pty.Start(*o)
	if err != nil {
		t.write([]byte("\x1b[31m" + err.Error() + "\x1b[0m"))
		t.code.Store(-1)
		t.finish()
		return
	}
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		proc.Close()
		t.finish()
		return
	}
	t.proc, t.src = proc, proc
	if t.size != s {
		proc.Resize(t.size.cols, t.size.rows, t.size.cols*t.size.cellW, t.size.rows*t.size.cellH)
	}
	t.mu.Unlock()
	go func() {
		code, _ := proc.Wait()
		t.code.Store(int64(code))
		// What the program wrote before exiting is still to be read; then
		// hang up whatever else has the terminal, as terminal apps do.
		select {
		case <-t.done:
		case <-time.After(100 * time.Millisecond):
			proc.Close()
		}
	}()
	t.run()
}

// command returns the program to run and its arguments, with args[0] its
// name: the user's shell as a login shell ("-zsh") when cmd is empty.
func command(cmd []string) (path string, args []string, err error) {
	if len(cmd) > 0 {
		path, err = exec.LookPath(cmd[0])
		if err != nil {
			return "", nil, err
		}
		return path, cmd, nil
	}
	if runtime.GOOS == "windows" {
		for _, name := range []string{"pwsh.exe", "powershell.exe", os.Getenv("COMSPEC"), "cmd.exe"} {
			if p, err := exec.LookPath(name); name != "" && err == nil {
				return p, []string{name}, nil
			}
		}
		return "", nil, errors.New("terminal: no shell found")
	}
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/sh"
		if runtime.GOOS == "darwin" {
			shell = "/bin/zsh"
		}
	}
	return shell, []string{"-" + filepath.Base(shell)}, nil
}

// environment returns the program's environment: this process's with the
// terminal's variables and extra.
func environment(extra []string) []string {
	env := os.Environ()
	set := func(kv string) {
		k, _, _ := strings.Cut(kv, "=")
		for i, e := range env {
			if strings.HasPrefix(e, k+"=") {
				env[i] = kv
				return
			}
		}
		env = append(env, kv)
	}
	set("TERM=xterm-256color")
	set("COLORTERM=truecolor")
	if runtime.GOOS != "windows" && os.Getenv("LANG") == "" && os.Getenv("LC_ALL") == "" && os.Getenv("LC_CTYPE") == "" {
		set("LANG=en_US.UTF-8")
	}
	for _, kv := range extra {
		set(kv)
	}
	return env
}

// read processes the program's output until it ends.
func (t *Terminal) read() {
	buf := make([]byte, 64<<10)
	for {
		n, err := t.src.Read(buf)
		if n > 0 {
			t.write(buf[:n])
		}
		if err != nil {
			break
		}
	}
	t.ended()
}

// write processes output, then runs the callbacks of what it did.
func (t *Terminal) write(p []byte) {
	t.mu.Lock()
	var ev events
	var title, dir string
	var dirChanged bool
	if t.term != nil {
		t.term.Write(p)
		t.contentGen++
		ev, t.events = t.events, events{}
		if ev.title {
			title = t.term.Title()
		}
		if ev.dir {
			if d := fileURLPath(t.term.Pwd()); d != t.lastDir {
				t.lastDir = d
				dir, dirChanged = d, true
			}
		}
	}
	t.mu.Unlock()
	if len(p) > 0 && t.opts.OnOutput != nil {
		t.opts.OnOutput(bytes.Clone(p))
	}
	if ev.title && t.opts.OnTitle != nil {
		t.opts.OnTitle(title)
	}
	if dirChanged && t.opts.OnDir != nil {
		t.opts.OnDir(dir)
	}
	for _, dispatch := range ev.clipboard {
		dispatch()
	}
	for range ev.bells {
		if t.opts.OnBell != nil {
			t.opts.OnBell()
		}
	}
	if t.opts.OnNotification != nil {
		for _, n := range ev.notifications {
			t.opts.OnNotification(n.title, n.body)
		}
	}
	if t.opts.OnCommandMark != nil {
		for _, mark := range ev.marks {
			t.opts.OnCommandMark(mark)
		}
	}
	t.redraw()
}

// ended marks the program ended, once its output did.
func (t *Terminal) ended() {
	t.closeSrc()
	if t.proc != nil {
		code, _ := t.proc.Wait()
		t.code.Store(int64(code))
	}
	t.mu.Lock()
	if t.term != nil && !t.closed {
		m := locales.In(t.lang)
		msg := m.ProcessExited()
		if code := t.code.Load(); code != 0 {
			msg = m.ProcessExitedWithCode(int(code))
		}
		if t.opts.Conn != nil {
			msg = m.Disconnected()
		}
		if x, _ := t.term.Cursor(); x > 0 {
			msg = "\r\n" + msg
		}
		t.term.Write([]byte("\x1b[0;2m" + msg + "\x1b[0m"))
		t.contentGen++
	}
	t.mu.Unlock()
	t.finish()
}

// finish closes Done and calls OnExit, once.
func (t *Terminal) finish() {
	t.doneOnce.Do(func() {
		close(t.done)
		t.in.close()
		t.resizes.close()
		if t.opts.OnExit != nil {
			t.opts.OnExit(int(t.code.Load()))
		}
		t.redraw()
	})
}

// Done is closed once the program exited (or Conn ended).
func (t *Terminal) Done() <-chan struct{} { return t.done }

// ExitCode returns the exit code of the program once it exited: -1 for a
// program that could not start.
func (t *Terminal) ExitCode() int { return int(t.code.Load()) }

// Pid returns the OS process ID of the spawned PTY child process, or 0 if the
// terminal uses an external Conn, has not launched yet, or is running on a
// platform without local PTY processes.
func (t *Terminal) Pid() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.proc == nil {
		return 0
	}
	return t.proc.Pid()
}

// Title returns the title the program set (OSC 0, OSC 2).
func (t *Terminal) Title() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.term == nil {
		return ""
	}
	return t.term.Title()
}

// Dir returns the working directory the shell reported (OSC 7), as a path
// when it is a file URL.
func (t *Terminal) Dir() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.term == nil {
		return ""
	}
	return fileURLPath(t.term.Pwd())
}

// Size returns the size of the screen in cells.
func (t *Terminal) Size() (cols, rows int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.size.cols, t.size.rows
}

// Text returns the text of the screen and its scrollback, with the lines a
// program soft-wrapped joined.
func (t *Terminal) Text() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.term == nil {
		return ""
	}
	return t.term.Text()
}

// VT returns the screen and scrollback as VT escape sequences that restore
// the terminal's visible state and modes in another terminal of the same size.
func (t *Terminal) VT() []byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.term == nil {
		return nil
	}
	return t.term.VT()
}

// AltScreen reports whether the alternate screen is active, as in
// full-screen programs.
func (t *Terminal) AltScreen() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.term != nil && t.term.AltScreen()
}

// Modes returns a snapshot of the terminal's active protocol and screen modes.
func (t *Terminal) Modes() Modes {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.term == nil {
		return Modes{}
	}
	return Modes{
		AltScreen:          t.term.AltScreen(),
		BracketedPaste:     t.term.Mode(vt.ModeBracketedPaste),
		ApplicationCursor:  t.term.Mode(vt.ModeCursorKeys),
		ApplicationKeypad:  t.term.Mode(vt.ModeKeypad),
		MouseTracking:      t.term.MouseTracking(),
		SynchronizedOutput: t.term.Mode(vt.ModeSyncOutput),
		FocusEvents:        t.term.Mode(vt.ModeFocusEvent),
		InBandResize:       t.term.Mode(vt.ModeInBandResize),
		ModifyOtherKeys:    t.term.ModifyOtherKeys(),
		KittyKeyboardFlags: t.term.KittyKeyboardFlags(),
	}
}

// Reset resets the terminal emulator (RIS), clearing the screen and
// scrollback and restoring default modes while keeping the running program.
func (t *Terminal) Reset() {
	t.mu.Lock()
	if t.term != nil {
		t.term.SetSelection(nil)
		t.term.Reset()
		t.contentGen++
		t.held = false
		t.lastDir = fileURLPath(t.term.Pwd())
		t.syncMarks()
	}
	t.mu.Unlock()
	t.redraw()
}

// Resize sets the size of the screen in cells, for a terminal no view
// shows. For a mounted View, set View.Cols and View.Rows or call Ref.SetGridSize.
func (t *Terminal) Resize(cols, rows int) {
	t.mu.Lock()
	t.resize(gridSize{max(cols, 1), max(rows, 1), t.size.cellW, t.size.cellH})
	t.mu.Unlock()
	t.redraw()
}

// ResizePixels is Resize with the size of a cell in pixels, for a terminal
// no view shows that stands for one that does, as a server's for the
// window showing its session: programs asking the size in pixels get it. A
// zero cell size keeps the one before.
func (t *Terminal) ResizePixels(cols, rows, cellWidth, cellHeight int) {
	t.mu.Lock()
	if cellWidth <= 0 || cellHeight <= 0 {
		cellWidth, cellHeight = t.size.cellW, t.size.cellH
	}
	t.resize(gridSize{max(cols, 1), max(rows, 1), cellWidth, cellHeight})
	t.mu.Unlock()
	t.redraw()
}

// ClearScreen clears the scrollback and the screen above the cursor's line,
// which moves to the top, so the prompt the shell shows stays. A
// full-screen program's screen, which this would break, is left alone; it
// reports whether it cleared.
func (t *Terminal) ClearScreen() bool {
	t.mu.Lock()
	if t.term == nil || t.term.AltScreen() {
		t.mu.Unlock()
		return false
	}
	t.term.SetSelection(nil)
	t.term.ScrollToBottom()
	x, y := t.term.Cursor()
	seq := "\x1b[3J"
	if y > 0 {
		// Delete the rows above the cursor's from the top, then put the
		// cursor back on its line, now the first.
		seq += "\x1b[H\x1b[" + strconv.Itoa(y) + "M\x1b[1;" + strconv.Itoa(x+1) + "H"
	}
	// Under the lock, so that no output comes between the cursor read and
	// the rows deleted.
	t.term.Write([]byte(seq))
	t.contentGen++
	t.syncMarks()
	t.mu.Unlock()
	t.redraw()
	return true
}

// Send queues data for the program as if typed. It reports whether the data
// was accepted; when the input queue is full, Send refuses data without
// discarding earlier queued input and rings the bell.
func (t *Terminal) Send(data []byte) bool {
	res := t.in.pushKind(bytes.Clone(data), inputNormal)
	if res == pushRefused {
		t.notifyInputDropped()
	}
	return res == pushAccepted
}

// notifyInputDropped rings the terminal bell when non-coalesceable input is
// refused under backpressure; must be called outside t.mu and t.rsMu.
func (t *Terminal) notifyInputDropped() {
	if t.opts.OnBell != nil {
		t.opts.OnBell()
	}
}

// EncodeKey returns the bytes the program receives for a key named as core
// names keys (such as "ctrl+shift+left", "enter", "alt+b" or "a"), encoded
// with the terminal's current modes. It returns nil for an unknown key name
// or after the terminal is closed.
func (t *Terminal) EncodeKey(name string) []byte {
	ev, ok := keyEvent(name)
	if !ok {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.encodeKeyLocked(ev)
}

// SendKey encodes a key named as core names keys with the terminal's current
// modes and sends it to the program, scrolling to the bottom and clearing any
// selection as a mounted View does. It reports whether any bytes were queued.
func (t *Terminal) SendKey(name string) bool {
	ev, ok := keyEvent(name)
	if !ok {
		return false
	}
	t.mu.Lock()
	b := t.encodeKeyLocked(ev)
	if len(b) == 0 {
		t.mu.Unlock()
		return false
	}
	res := t.in.pushKind(b, inputNormal)
	if res == pushAccepted {
		t.term.ScrollToBottom()
		t.term.SetSelection(nil)
	}
	t.mu.Unlock()
	if res == pushRefused {
		t.notifyInputDropped()
		return false
	}
	if res != pushAccepted {
		return false
	}
	t.redraw()
	return true
}

// encodeKeyLocked encodes ev with the terminal's live modes; t.mu is held.
func (t *Terminal) encodeKeyLocked(ev vt.KeyEvent) []byte {
	if t.term == nil {
		return nil
	}
	if t.keys == nil {
		var err error
		if t.keys, err = vt.NewKeyEncoder(); err != nil {
			return nil
		}
	}
	t.keys.Sync(t.term, true)
	b := t.keys.Encode(ev)
	if len(b) == 0 {
		return nil
	}
	return bytes.Clone(b)
}

// Paste pastes text, bracketed when the program asks (mode 2004), so that
// pasted lines do not run as commands. It reports whether the text was
// accepted; when the input queue is full, Paste refuses it without discarding
// earlier queued input and rings the bell.
func (t *Terminal) Paste(text string) bool {
	t.mu.Lock()
	if t.term == nil {
		t.mu.Unlock()
		return false
	}
	p := vt.EncodePaste(text, t.term.Mode(vt.ModeBracketedPaste))
	t.mu.Unlock()
	res := pushAccepted
	if len(p) > 0 {
		res = t.in.pushKind(p, inputNormal)
	}
	if res == pushRefused {
		t.notifyInputDropped()
		return false
	}
	if res != pushAccepted {
		return false
	}
	t.mu.Lock()
	if t.term != nil {
		t.term.ScrollToBottom()
		t.term.SetSelection(nil)
	}
	t.mu.Unlock()
	t.redraw()
	return true
}

// Feed shows data as if the program wrote it: text and escape sequences.
func (t *Terminal) Feed(data []byte) { t.write(data) }

// SetCursor changes the cursor programs reset to, as Options.Cursor, and
// shows it now.
func (t *Terminal) SetCursor(s CursorStyle) {
	t.mu.Lock()
	t.opts.Cursor = s
	if t.term != nil {
		t.term.SetDefaultCursor(vtCursor(s), t.opts.CursorBlink)
		t.term.Write([]byte("\x1b[0 q"))
	}
	t.mu.Unlock()
	t.redraw()
}

// SetCursorBlink changes whether the cursor programs reset to blinks, as
// Options.CursorBlink, and applies it now.
func (t *Terminal) SetCursorBlink(blink bool) {
	t.mu.Lock()
	t.opts.CursorBlink = blink
	if t.term != nil {
		t.term.SetDefaultCursor(vtCursor(t.opts.Cursor), blink)
		t.term.Write([]byte("\x1b[0 q"))
	}
	t.mu.Unlock()
	t.redraw()
}

// ClearScrollback clears the scrollback, leaving the screen as it is.
func (t *Terminal) ClearScrollback() { t.write([]byte("\x1b[3J")) }

// Close closes the terminal and frees the emulator. On Unix it hangs up the program and the jobs it started, the process groups of the terminal's session, then escalates to SIGTERM and SIGKILL if needed; on Windows it closes the console. A Conn is closed instead.
func (t *Terminal) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	if t.clipboard != nil {
		t.clipboard.revoke()
		t.clipboard = nil
	}
	if t.timer != nil {
		t.timer.Stop()
	}
	t.launch = nil
	src := t.src
	t.resizes.close()
	t.mu.Unlock()
	var err error
	if src != nil {
		err = t.closeSrc()
	} else {
		t.finish()
	}
	// The reader stops once the source is closed; the emulator goes once
	// no view or reader can reach it.
	go func() {
		<-t.done
		t.rsMu.Lock()
		t.mu.Lock()
		if t.term != nil {
			t.endSearch()
			if t.keys != nil {
				t.keys.Free()
				t.keys = nil
			}
			t.rs.Free()
			t.term.Free()
			t.term, t.rs = nil, nil
		}
		t.mu.Unlock()
		t.rsMu.Unlock()
		t.redraw()
	}()
	return err
}

func (t *Terminal) closeSrc() error {
	t.mu.Lock()
	src := t.src
	if t.srcClosed {
		src = nil
	}
	t.srcClosed = src != nil || t.srcClosed
	t.mu.Unlock()
	if src == nil {
		return nil
	}
	return src.Close()
}

// useTheme gives the terminal the colors of a view; t.mu held or not yet
// shared. It reports whether a mode 2031 color-scheme report was refused by a
// full input queue.
func (t *Terminal) useTheme(th *Theme) bool {
	if th == t.theme {
		return false
	}
	old := t.theme
	t.theme = th
	th.apply(t.term)
	// Programs that asked are told when the colors go from light to dark
	// or back (mode 2031).
	if old != nil && old.dark() != th.dark() && t.term.Mode(vt.ModeColorScheme) {
		report := "\x1b[?997;2n"
		if th.dark() {
			report = "\x1b[?997;1n"
		}
		return t.in.pushKind([]byte(report), inputNormal) == pushRefused
	}
	return false
}

// resize sets the size of the screen, from a view; t.mu is held. The
// program starts at the first size a view gives.
func (t *Terminal) resize(s gridSize) {
	if t.term == nil {
		return
	}
	if o := t.launch; o != nil {
		t.launch = nil
		t.timer.Stop()
		defer func() { go t.start(o) }()
	}
	if s == t.size {
		return
	}
	t.size = s
	switch src := t.src.(type) {
	case *pty.PTY:
		// Update the PTY winsize (posting SIGWINCH on Unix) before the
		// emulator emits any DEC mode 2048 in-band resize report, so a
		// program reading the report sees the new size from TIOCGWINSZ too.
		src.Resize(s.cols, s.rows, s.cols*s.cellW, s.rows*s.cellH)
	default:
		if src != nil && !t.opts.ResizeByConn { // else the size came from Conn's reader
			t.resizes.push(s)
		}
	}
	t.term.Resize(s.cols, s.rows, s.cellW, s.cellH)
	t.contentGen++
}

// viewResize gives the screen the size the view fits, s, or with
// Options.ResizeByConn asks Conn for it, the screen keeping its size and
// taking the cells' new metrics only; t.mu is held.
func (t *Terminal) viewResize(s gridSize) {
	if !t.opts.ResizeByConn {
		t.resize(s)
		return
	}
	if t.term == nil {
		return
	}
	if s.cellW != t.size.cellW || s.cellH != t.size.cellH {
		t.size.cellW, t.size.cellH = s.cellW, s.cellH
		t.term.Resize(t.size.cols, t.size.rows, s.cellW, s.cellH)
	}
	if s == t.asked {
		return
	}
	t.asked = s
	if t.src != nil {
		t.resizes.push(s)
	}
}

// renderHold starts or ends a program's synchronized update; t.mu is held.
// TryLock preserves the rsMu -> mu lock order: if a view is already painting
// t.rs outside t.mu, t.rs already holds a valid pre-update snapshot.
func (t *Terminal) renderHold(held bool) {
	if held {
		t.heldSince = time.Now()
		if t.rs != nil && t.rsMu.TryLock() {
			t.rs.Update(t.term)
			t.rsMu.Unlock()
		}
	}
	t.held = held
}

// redraw asks the view for a frame.
func (t *Terminal) redraw() {
	if f := t.draw.Load(); f != nil {
		(*f)()
	}
}

// fileURLPath returns the path of a file URL, as shells report their
// directory (file://host/path), or s when it is not one.
func fileURLPath(s string) string {
	rest, ok := strings.CutPrefix(s, "file://")
	if !ok {
		return s
	}
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		rest = rest[i:]
	}
	return unescapePath(rest)
}

func unescapePath(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			hi, ok1 := unhex(s[i+1])
			lo, ok2 := unhex(s[i+2])
			if ok1 && ok2 {
				b.WriteByte(hi<<4 | lo)
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func unhex(c byte) (byte, bool) {
	switch {
	case '0' <= c && c <= '9':
		return c - '0', true
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10, true
	case 'A' <= c && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

const (
	defaultInputQueueChunks = 1024
	defaultInputQueueBytes  = 256 << 10 // 256 KiB
)

type inputKind uint8

const (
	inputNormal inputKind = iota
	inputMotion
)

type inputChunk struct {
	data []byte
	kind inputKind
}

type pushResult uint8

const (
	pushAccepted pushResult = iota
	pushRefused
	pushClosed
)

// inputQueue writes what is typed to the program in order, from a
// goroutine of its own: a program that does not read its input must not
// block the reader, which answers its queries. Its ring buffer is bounded by
// chunk count and total bytes: mouse motion reports coalesce in place and are
// dropped first under backpressure, while other queued input is never evicted
// from the middle; when the queue is still full, new chunks are refused at the
// tail so what the program reads stays a prefix of accepted input.
type inputQueue struct {
	mu          sync.Mutex
	cond        *sync.Cond
	buf         []inputChunk
	head        int
	count       int
	bytes       int
	motionCount int
	motionBytes int
	maxChunks   int
	maxBytes    int
	dropped     uint64
	closed      bool
}

func (q *inputQueue) init() {
	if q.cond == nil {
		q.cond = sync.NewCond(&q.mu)
	}
}

func (q *inputQueue) maxChunksLimit() int {
	if q.maxChunks > 0 {
		return q.maxChunks
	}
	return defaultInputQueueChunks
}

func (q *inputQueue) maxBytesLimit() int {
	if q.maxBytes > 0 {
		return q.maxBytes
	}
	return defaultInputQueueBytes
}

func (q *inputQueue) grow() {
	capLimit := q.maxChunksLimit()
	newCap := len(q.buf) * 2
	if newCap == 0 {
		newCap = min(16, capLimit)
	} else if newCap > capLimit {
		newCap = capLimit
	}
	next := make([]inputChunk, newCap)
	if q.count > 0 {
		first := min(q.count, len(q.buf)-q.head)
		copy(next, q.buf[q.head:q.head+first])
		if rem := q.count - first; rem > 0 {
			copy(next[first:], q.buf[:rem])
		}
	}
	q.buf = next
	q.head = 0
}

func (q *inputQueue) popLocked() []byte {
	item := q.buf[q.head]
	q.buf[q.head] = inputChunk{}
	q.head++
	if q.head == len(q.buf) {
		q.head = 0
	}
	q.count--
	q.bytes -= len(item.data)
	if item.kind == inputMotion {
		q.motionCount--
		q.motionBytes -= len(item.data)
	}
	if q.count == 0 {
		q.head = 0
	}
	return item.data
}

func (q *inputQueue) appendLocked(item inputChunk) {
	if q.count == len(q.buf) {
		q.grow()
	}
	tail := (q.head + q.count) % len(q.buf)
	q.buf[tail] = item
	q.count++
	q.bytes += len(item.data)
	if item.kind == inputMotion {
		q.motionCount++
		q.motionBytes += len(item.data)
	}
	q.cond.Signal()
}

// dropMotionLocked removes the oldest queued mouse motion reports while
// preserving the FIFO order of remaining chunks, stopping once enough returns
// true or no motion reports remain.
func (q *inputQueue) dropMotionLocked(enough func() bool) {
	if q.motionCount == 0 || enough() {
		return
	}
	n := len(q.buf)
	origCount := q.count
	write := 0
	for read := range origCount {
		item := q.buf[(q.head+read)%n]
		if item.kind == inputMotion && !enough() {
			q.bytes -= len(item.data)
			q.motionBytes -= len(item.data)
			q.motionCount--
			q.count--
			q.dropped++
			continue
		}
		if write != read {
			q.buf[(q.head+write)%n] = item
		}
		write++
	}
	for i := write; i < origCount; i++ {
		q.buf[(q.head+i)%n] = inputChunk{}
	}
	if q.count == 0 {
		q.head = 0
	}
}

func (q *inputQueue) push(p []byte) bool {
	return q.pushKind(p, inputNormal) == pushAccepted
}

func (q *inputQueue) pushMotion(p []byte) bool {
	return q.pushKind(p, inputMotion) == pushAccepted
}

func (q *inputQueue) pushKind(p []byte, kind inputKind) pushResult {
	q.mu.Lock()
	q.init()
	if q.closed {
		q.mu.Unlock()
		return pushClosed
	}
	if len(p) == 0 {
		q.mu.Unlock()
		return pushAccepted
	}
	maxChunks := q.maxChunksLimit()
	maxBytes := q.maxBytesLimit()

	if kind == inputMotion {
		// Coalesce consecutive mouse motion reports at the tail in place so
		// rapid pointer movement does not fill the queue.
		if q.count > 0 {
			tailIdx := (q.head + q.count - 1) % len(q.buf)
			if tail := q.buf[tailIdx]; tail.kind == inputMotion {
				newBytes := q.bytes - len(tail.data) + len(p)
				if newBytes <= maxBytes {
					q.buf[tailIdx].data = p
					q.bytes = newBytes
					q.motionBytes += len(p) - len(tail.data)
					q.dropped++
					q.mu.Unlock()
					return pushAccepted
				}
			}
		}
		fits := func() bool {
			return q.count < maxChunks && q.bytes+len(p) <= maxBytes
		}
		if !fits() {
			if q.motionCount > 0 && q.count-q.motionCount < maxChunks && q.bytes-q.motionBytes+len(p) <= maxBytes {
				q.dropMotionLocked(fits)
			} else {
				q.dropped++
				q.mu.Unlock()
				return pushRefused
			}
		}
		q.appendLocked(inputChunk{data: p, kind: inputMotion})
		q.mu.Unlock()
		return pushAccepted
	}

	fits := func() bool {
		return q.count == 0 || (q.count < maxChunks && q.bytes+len(p) <= maxBytes)
	}
	if !fits() {
		nonMotionCount := q.count - q.motionCount
		nonMotionBytes := q.bytes - q.motionBytes
		if q.motionCount > 0 && (nonMotionCount == 0 || (nonMotionCount < maxChunks && nonMotionBytes+len(p) <= maxBytes)) {
			q.dropMotionLocked(fits)
		} else {
			q.dropped++
			q.mu.Unlock()
			return pushRefused
		}
	}
	q.appendLocked(inputChunk{data: p, kind: inputNormal})
	q.mu.Unlock()
	return pushAccepted
}

func (q *inputQueue) close() {
	q.mu.Lock()
	q.init()
	q.closed = true
	clear(q.buf)
	q.buf = nil
	q.head, q.count, q.bytes = 0, 0, 0
	q.motionCount, q.motionBytes = 0, 0
	q.cond.Broadcast()
	q.mu.Unlock()
}

func (q *inputQueue) run(w io.Writer) {
	for {
		q.mu.Lock()
		q.init()
		for q.count == 0 && !q.closed {
			q.cond.Wait()
		}
		if q.closed {
			q.mu.Unlock()
			return
		}
		p := q.popLocked()
		q.mu.Unlock()
		if _, err := w.Write(p); err != nil {
			q.close()
			return
		}
	}
}

// resizeQueue delivers size changes to Conn one at a time on a single
// goroutine, coalescing bursts so the latest requested size always wins.
type resizeQueue struct {
	mu      sync.Mutex
	cond    *sync.Cond
	pending gridSize
	has     bool
	closed  bool
}

func (q *resizeQueue) init() {
	if q.cond == nil {
		q.cond = sync.NewCond(&q.mu)
	}
}

func (q *resizeQueue) push(s gridSize) {
	q.mu.Lock()
	q.init()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.pending = s
	q.has = true
	q.cond.Signal()
	q.mu.Unlock()
}

func (q *resizeQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.has = false
	if q.cond != nil {
		q.cond.Broadcast()
	}
	q.mu.Unlock()
}

func (q *resizeQueue) run(fn func(gridSize)) {
	for {
		q.mu.Lock()
		q.init()
		for !q.has && !q.closed {
			q.cond.Wait()
		}
		if q.closed {
			q.mu.Unlock()
			return
		}
		s := q.pending
		q.has = false
		q.mu.Unlock()
		fn(s)
	}
}

func vtCursor(s CursorStyle) vt.CursorStyle {
	switch s {
	case CursorBar:
		return vt.CursorBar
	case CursorUnderline:
		return vt.CursorUnderline
	}
	return vt.CursorBlock
}
