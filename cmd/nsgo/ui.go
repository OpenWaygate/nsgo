package main

// The tool's terminal output follows NSH's CLI
// (nsh/crates/nsh-cli/src/ui.rs, nsh/docs/dev/tooling.md "Output"): one
// line per step, and the details only when a step fails.
//
//   - The tool's lines are indented by margin, so the app's own lines,
//     printed as they are, stand apart from them.
//   - ✓ a step that finished, → where to find something, • what a server
//     or device did, warn and error for problems; plain lines are the app's
//     own output.
//   - A step that takes a while shows a spinner in its line on a terminal,
//     with what it does at the moment (stage), replaced by its ✓ line, or
//     cleared when it fails and the error follows. Steps running at once,
//     such as nsgo build's targets, show a spinner line each.
//   - Colors on terminals unless NO_COLOR is set. Redirected, there is no spinner: a step prints its label with "…" as it begins, so a log names the step a slow, failed or interrupted run was on, then its result line.
//   - All of it is stderr, so stdout stays free for what a command prints.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"
)

// terminal says how much stderr can be decorated, decided once.
type terminal struct{ tty, color bool }

var terminalOf = sync.OnceValue(func() terminal {
	info, err := os.Stderr.Stat()
	tty := err == nil && info.Mode()&os.ModeCharDevice != 0 && enableVT()
	return terminal{tty: tty, color: tty && os.Getenv("NO_COLOR") == ""}
})

func paint(code, text string) string {
	if !terminalOf().color {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

// dim is secondary text: timings, sizes, hints.
func dim(text string) string { return paint("2", text) }

func bold(text string) string   { return paint("1", text) }
func green(text string) string  { return paint("32", text) }
func cyan(text string) string   { return paint("36", text) }
func yellow(text string) string { return paint("33", text) }
func red(text string) string    { return paint("31", text) }

// link is url, clickable in terminals that support hyperlinks (OSC 8).
func link(url string) string {
	if !terminalOf().color {
		return url
	}
	return "\x1b]8;;" + url + "\x1b\\" + cyan(url) + "\x1b]8;;\x1b\\"
}

// formatSize is how large a package is, as its line says: 500 B, 3.2 KB
// or 1.4 MB.
func formatSize(n int64) string {
	const k = 1024
	switch {
	case n < k:
		return fmt.Sprintf("%d B", n)
	case n < k*k:
		return fmt.Sprintf("%.1f KB", float64(n)/k)
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/(k*k))
	}
}

// formatDuration is how long a step took: 21ms, 1.2s or 1m 3s.
func formatDuration(d time.Duration) string {
	ms := d.Milliseconds()
	switch {
	case ms < 1000:
		return fmt.Sprintf("%dms", ms)
	case ms < 60_000:
		return fmt.Sprintf("%.1fs", d.Seconds())
	default:
		return fmt.Sprintf("%dm %ds", ms/60_000, ms%60_000/1000)
	}
}

// toolVersion is the nsgo module's version as the tool was built: its
// release tag, the pseudo-version of a commit, or nothing when the build
// records none.
func toolVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	return nsgoBuildVersion(info)
}

// nsgoBuildVersion is the nsgo module's version in info, its replacement's
// when replaced. go build and go tool of cmd/nsgo from an app's module make
// nsgo the main module, keeping the app's replacement in Main.Replace.
func nsgoBuildVersion(info *debug.BuildInfo) string {
	const module = "github.com/nsgo-dev/nsgo"
	mods := append([]*debug.Module{&info.Main}, info.Deps...)
	for _, mod := range mods {
		if mod.Path != module {
			continue
		}
		if mod.Replace != nil {
			mod = mod.Replace
		}
		return builtVersion(mod.Version)
	}
	return ""
}

// builtVersion is a version worth showing; a checkout's "(devel)" is not.
func builtVersion(v string) string {
	if v == "(devel)" {
		return ""
	}
	return v
}

// margin indents the tool's lines.
const margin = "  "

// header titles a command's output: which NSGo built it, the app's name
// and version, then what it builds, set apart by blank lines.
func header(name, version, what string) {
	emit("")
	line(headerLine(toolVersion(), name, version, what))
	emit("")
}

func headerLine(tool, name, version, what string) string {
	line := bold("NSGo")
	if tool != "" {
		line += " " + dim(tool)
	}
	line += " " + dim("·") + " " + bold(name) + " " + dim(version)
	if what != "" {
		line += " " + dim("· "+what)
	}
	return line
}

// done prints "✓ message": a step that finished.
func done(format string, args ...any) {
	line(green("✓") + " " + fmt.Sprintf(format, args...))
}

// note prints "→ message": where to find something.
func note(format string, args ...any) {
	line(cyan("→") + " " + fmt.Sprintf(format, args...))
}

// event prints "• message": what a server or device did.
func event(format string, args ...any) {
	line(cyan("•") + " " + fmt.Sprintf(format, args...))
}

// detail prints a line under the one above, dimmed.
func detail(format string, args ...any) {
	line("  " + dim(fmt.Sprintf(format, args...)))
}

// warn prints "warn message": a problem that does not end the command.
func warn(format string, args ...any) {
	line(yellow("warn") + " " + fmt.Sprintf(format, args...))
}

// fail prints "error message": why the command ends.
func fail(format string, args ...any) {
	line(red("error") + " " + fmt.Sprintf(format, args...))
}

// plain prints a line as it is: an app's or a test's own output.
func plain(format string, args ...any) {
	emit(fmt.Sprintf(format, args...))
}

// report prints a command's error: "error message", then the lines it
// carries after the first, such as a tool's output, indented.
func report(err error) {
	message, rest, _ := strings.Cut(err.Error(), "\n")
	fail("%s", message)
	if rest = strings.TrimRight(rest, "\n"); rest == "" {
		return
	}
	for l := range strings.SplitSeq(rest, "\n") {
		line("  " + l)
	}
}

// screen is what is printed and the steps whose spinners are drawn below
// it, a line each.
type screen struct {
	terminalLog io.Writer
	// w and width override os.Stderr and stderrWidth in tests.
	w     io.Writer
	width func() int
	sync.Mutex
	steps []*Step
	drawn int
	frame int
}

func (o *screen) writer() io.Writer {
	if o.w != nil {
		return o.w
	}
	return os.Stderr
}

func (o *screen) cols() int {
	if o.width != nil {
		return o.width()
	}
	return stderrWidth()
}

var out screen

// console is where a running app's output goes: each of its lines is
// printed above a step's spinner, so the app's log and the tool's lines
// never tear each other.
type console struct {
	mu  sync.Mutex
	buf []byte
	// tee hears each line too: nsgo dev -automation keeps them for its logs.
	tee func(line string)
}

// teeTo has each of the app's lines go to tee too.
func (c *console) teeTo(tee func(line string)) {
	c.mu.Lock()
	c.tee = tee
	c.mu.Unlock()
}

var appConsole console

func (c *console) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.buf = append(c.buf, p...)
	for {
		i := bytes.IndexByte(c.buf, '\n')
		if i < 0 {
			break
		}
		line := strings.TrimSuffix(string(c.buf[:i]), "\r")
		c.buf = c.buf[i+1:]
		if c.tee != nil {
			c.tee(line)
		}
		emit(line)
	}
	return len(p), nil
}

// line writes one of the tool's lines, indented by margin.
func line(text string) { emit(margin + text) }

// emit writes a whole line above the running step's spinner.
func emit(text string) {
	out.Lock()
	defer out.Unlock()
	out.emitLinesLocked([]string{text})
}

const (
	// DEC synchronized update (mode 2026) tells terminals such as Windows
	// Terminal, iTerm2, Ghostty and Kitty to hold repainting until the whole
	// frame is written, eliminating intermediate flicker; terminals without
	// it ignore the private mode sequence.
	syncBegin = "\x1b[?2026h"
	syncEnd   = "\x1b[?2026l"
)

func moveToBlockStart(buf *bytes.Buffer, drawn int) {
	if drawn <= 0 {
		return
	}
	buf.WriteByte('\r')
	if drawn > 1 {
		fmt.Fprintf(buf, "\x1b[%dA", drawn-1)
	}
}

// emitLinesLocked writes lines above any active spinners and updates the
// spinner block in place in a single write. The caller holds o's lock.
func (o *screen) emitLinesLocked(lines []string) {
	if o.terminalLog != nil {
		for _, text := range lines {
			fmt.Fprintln(o.terminalLog, text)
		}
		return
	}
	if o.drawn == 0 && len(o.steps) == 0 {
		var buf bytes.Buffer
		for _, text := range lines {
			buf.WriteString(text)
			if !strings.HasSuffix(text, "\n") {
				buf.WriteByte('\n')
			}
		}
		_, _ = o.writer().Write(buf.Bytes())
		return
	}
	var buf bytes.Buffer
	buf.WriteString(syncBegin)
	moveToBlockStart(&buf, o.drawn)
	emitted := 0
	for _, text := range lines {
		text = strings.TrimSuffix(text, "\n")
		for sub := range strings.SplitSeq(text, "\n") {
			buf.WriteString(sub)
			buf.WriteString("\x1b[K\n")
			emitted++
		}
	}
	o.writeSteps(&buf, o.drawn-emitted)
	buf.WriteString(syncEnd)
	_, _ = o.writer().Write(buf.Bytes())
}

// clear removes the spinner lines, leaving the cursor at the start of the
// first. The caller holds out's lock.
func (o *screen) clear() {
	if o.terminalLog != nil || o.drawn == 0 {
		return
	}
	var buf bytes.Buffer
	buf.WriteString(syncBegin)
	moveToBlockStart(&buf, o.drawn)
	buf.WriteString("\x1b[J")
	buf.WriteString(syncEnd)
	o.drawn = 0
	_, _ = o.writer().Write(buf.Bytes())
}

// draw updates the running steps' spinners in place in a single write, or
// clears them when none runs. The caller holds out's lock.
func (o *screen) draw() {
	if o.terminalLog != nil || (len(o.steps) == 0 && o.drawn == 0) {
		return
	}
	var buf bytes.Buffer
	buf.WriteString(syncBegin)
	moveToBlockStart(&buf, o.drawn)
	o.writeSteps(&buf, o.drawn)
	buf.WriteString(syncEnd)
	_, _ = o.writer().Write(buf.Bytes())
}

// writeSteps writes each active step's spinner line followed by EL (\x1b[K)
// so existing content is overwritten in place without blanking first, then
// clears any leftover rows when the block shrank. prevRows is how many old
// spinner rows remain from the cursor downward.
func (o *screen) writeSteps(buf *bytes.Buffer, prevRows int) {
	if len(o.steps) == 0 {
		if prevRows > 0 {
			buf.WriteString("\x1b[J")
		}
		o.drawn = 0
		return
	}
	maxCols := 0
	if cols := o.cols(); cols > 1 {
		// Leave one column unused so terminals (especially Windows ConHost)
		// never auto-wrap the cursor onto an extra physical row.
		maxCols = cols - 1
	}
	frame := cyan(spinnerFrames[o.frame%len(spinnerFrames)])
	for i, s := range o.steps {
		if i > 0 {
			buf.WriteByte('\n')
		}
		buf.WriteString(formatStepLine(frame, s, maxCols))
		buf.WriteString("\x1b[K")
	}
	if len(o.steps) < prevRows {
		buf.WriteString("\x1b[J")
	}
	o.drawn = len(o.steps)
}

func formatStepLine(spinner string, s *Step, maxCols int) string {
	label := clipRunes(s.label, 64)
	elapsed := ""
	if d := time.Since(s.start); d >= time.Second {
		elapsed = fmt.Sprintf("%ds", int(d.Seconds()))
	}
	stageText := s.stage
	if maxCols > 0 {
		// Prefix is margin (2) + spinner (1) + space (1) = 4 columns.
		const prefixCols = len(margin) + 2
		avail := max(maxCols-prefixCols, 0)
		if avail == 0 {
			return margin + spinner
		}
		if labelW := runeWidth(label); labelW > avail {
			return margin + spinner + " " + clipWidth(label, avail)
		} else {
			avail -= labelW
		}
		if elapsed != "" {
			if ew := 1 + len(elapsed); ew <= avail {
				avail -= ew
			} else {
				elapsed = ""
			}
		}
		if stageText != "" {
			// " · " takes 3 columns.
			if avail > 3 {
				stageText = clipWidth(stageText, avail-3)
			} else {
				stageText = ""
			}
		}
	}
	line := margin + spinner + " " + label
	if elapsed != "" {
		line += " " + dim(elapsed)
	}
	if stageText != "" {
		line += " " + dim("· "+stageText)
	}
	return line
}

func clipRunes(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	if maxRunes <= 1 {
		return "…"
	}
	return string(append(r[:maxRunes-1], '…'))
}

func runeWidth(s string) int {
	w := 0
	for _, r := range s {
		w += cellWidth(r)
	}
	return w
}

func clipWidth(s string, maxCols int) string {
	if runeWidth(s) <= maxCols {
		return s
	}
	if maxCols <= 1 {
		return "…"
	}
	var out []rune
	w := 0
	for _, r := range s {
		cw := cellWidth(r)
		if w+cw > maxCols-1 {
			break
		}
		out = append(out, r)
		w += cw
	}
	return string(append(out, '…'))
}

func cellWidth(r rune) int {
	// CJK / fullwidth ranges occupy two terminal cells.
	if r >= 0x1100 && (r <= 0x115f ||
		r == 0x2329 || r == 0x232a ||
		(r >= 0x2e80 && r <= 0xa4cf && r != 0x303f) ||
		(r >= 0xac00 && r <= 0xd7a3) ||
		(r >= 0xf900 && r <= 0xfaff) ||
		(r >= 0xfe10 && r <= 0xfe19) ||
		(r >= 0xfe30 && r <= 0xfe6f) ||
		(r >= 0xff00 && r <= 0xff60) ||
		(r >= 0xffe0 && r <= 0xffe6) ||
		(r >= 0x20000 && r <= 0x3fffd)) {
		return 2
	}
	return 1
}

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

var spinnerOnce sync.Once

// spin animates the spinner, once.
func spin() {
	spinnerOnce.Do(func() {
		go func() {
			for range time.Tick(80 * time.Millisecond) {
				out.Lock()
				if len(out.steps) > 0 {
					out.frame++
					out.draw()
				}
				out.Unlock()
			}
		}()
	})
}

// Step is a step that takes a while. On a terminal its spinner line is shown while it runs, and done replaces it with the step's ✓ line; fail clears it, since the error printed next says what went wrong. Redirected, begin prints the step's label as a line of its own, which stays.
type Step struct {
	label string
	stage string
	start time.Time
	// hold keeps the lines said in the step (detailIn, warnIn) until it
	// ends, when they print together above its own, so a step running
	// beside others keeps its lines apart from theirs.
	hold bool
	held []string
}

// begin starts the step label names, such as "building web".
func begin(format string, args ...any) *Step {
	s := &Step{label: fmt.Sprintf(format, args...), start: time.Now()}
	if terminalOf().tty {
		out.Lock()
		out.steps = append(out.steps, s)
		out.draw()
		out.Unlock()
		spin()
	} else {
		// Without a spinner, a line says the step has begun, even when it holds its other lines, so a slow or interrupted run still names it.
		line(s.label + "…")
	}
	return s
}

type stepKey struct{}

// withStep returns ctx carrying s, the step what runs with ctx belongs to.
func withStep(ctx context.Context, s *Step) context.Context {
	return context.WithValue(ctx, stepKey{}, s)
}

// stepOf is the step ctx carries, or nil.
func stepOf(ctx context.Context) *Step {
	s, _ := ctx.Value(stepKey{}).(*Step)
	return s
}

// stage says what the step ctx carries does at the moment, such as
// "compiling Go", after its label in the spinner; without one, the last
// step begun. Without a terminal it does nothing.
func stage(ctx context.Context, format string, args ...any) {
	if !terminalOf().tty {
		return
	}
	out.Lock()
	defer out.Unlock()
	s := stepOf(ctx)
	if s == nil {
		if len(out.steps) == 0 {
			return
		}
		s = out.steps[len(out.steps)-1]
	}
	s.stage = fmt.Sprintf(format, args...)
	out.draw()
}

// doneIn is done, said in the step ctx carries.
func doneIn(ctx context.Context, format string, args ...any) {
	lineIn(ctx, green("✓")+" "+fmt.Sprintf(format, args...))
}

// detailIn is detail, said in the step ctx carries.
func detailIn(ctx context.Context, format string, args ...any) {
	lineIn(ctx, "  "+dim(fmt.Sprintf(format, args...)))
}

// warnIn is warn, said in the step ctx carries.
func warnIn(ctx context.Context, format string, args ...any) {
	lineIn(ctx, yellow("warn")+" "+fmt.Sprintf(format, args...))
}

// lineIn prints one of the tool's lines, or keeps it for later when the
// step ctx carries holds its lines.
func lineIn(ctx context.Context, text string) {
	if s := stepOf(ctx); s != nil && s.hold {
		out.Lock()
		s.held = append(s.held, text)
		out.Unlock()
		return
	}
	line(text)
}

// done ends the step with "✓ message (time, note)", without the note when
// it is empty, under the lines it held.
func (s *Step) done(message, extra string) {
	elapsed := formatDuration(time.Since(s.start))
	if extra != "" {
		elapsed += ", " + extra
	}
	s.finish(margin + green("✓") + " " + message + " " + dim("("+elapsed+")"))
}

// fail ends a step that failed, without a line of its own: only the lines
// it held print.
func (s *Step) fail() { s.finish("") }

// remove takes the step's spinner away, if it had one, and prints the
// lines it held in a single update.
func (s *Step) remove() { s.finish("") }

// finish removes the step's spinner and prints any held lines and finalLine
// above the remaining spinners in a single atomic update.
func (s *Step) finish(finalLine string) {
	out.Lock()
	defer out.Unlock()
	held := s.held
	s.held = nil
	for i, step := range out.steps {
		if step == s {
			out.steps = append(out.steps[:i], out.steps[i+1:]...)
			break
		}
	}
	var lines []string
	for _, l := range held {
		lines = append(lines, margin+l)
	}
	if finalLine != "" {
		lines = append(lines, finalLine)
	}
	if len(lines) > 0 {
		out.emitLinesLocked(lines)
	} else {
		out.draw()
	}
}
