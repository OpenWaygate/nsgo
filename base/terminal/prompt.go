package terminal

import (
	"bytes"
	"slices"
	"strings"

	"github.com/nsgo-dev/nsgo/base/terminal/internal/vt"
	"github.com/nsgo-dev/nsgo/core"
)

// CommandMarkKind identifies an OSC 133 shell integration boundary.
type CommandMarkKind uint8

const (
	// CommandPromptStart marks the start of a shell prompt (OSC 133;A).
	CommandPromptStart CommandMarkKind = iota + 1
	// CommandInputStart marks the start of command input after the prompt (OSC 133;B).
	CommandInputStart
	// CommandOutputStart marks the start of command execution and output (OSC 133;C).
	CommandOutputStart
	// CommandEnd marks the end of a command, with its exit status when reported (OSC 133;D).
	CommandEnd
)

// CommandMark is an OSC 133 prompt or command boundary reported by the shell.
type CommandMark struct {
	// Kind is the OSC 133 boundary (prompt start, input start, output start, or command end).
	Kind CommandMarkKind
	// Command is the command text when available: from OSC 133;C's cmdline
	// parameter or captured from the marked input cells between B and C.
	// Populated on CommandOutputStart and carried to CommandEnd.
	Command string
	// ExitCode is the command's exit status from OSC 133;D when HasExitCode is true.
	ExitCode    int
	HasExitCode bool
	// Row is the 0-based row in the screen and scrollback where the mark sits.
	Row int
}

// trackedMark pairs a CommandMark with whether it represents a primary prompt.
// Non-primary OSC 133;A variants (such as k=r) that libghostty-vt places on a
// PromptStart row keep trackedMark aligned 1-to-1 with libghostty-vt's rows
// without appearing as separate commands.
type trackedMark struct {
	mark    CommandMark
	primary bool
}

// commandTracker tracks OSC 133 command marks for a Terminal; guarded by Terminal.mu.
type commandTracker struct {
	marks     []trackedMark
	active    int
	hasActive bool
	inputRow  int
	hasInput  bool
	hasAux    bool
}

// handleSemanticPrompt records an OSC 133 boundary during vt.Terminal.Write; Terminal.mu is held.
func (t *Terminal) handleSemanticPrompt(sp vt.SemanticPrompt) {
	if t.term == nil || t.term.AltScreen() {
		return
	}
	_, y := t.term.Cursor()
	row := t.term.ScrollbackRows() + y
	tr := &t.marks
	switch sp.Kind {
	case vt.SemanticPromptStart:
		if sp.PromptKind != vt.SemanticPromptPrimary {
			if p, _ := t.term.ScreenRowInfo(row); p == vt.PromptStart {
				if n := len(tr.marks); n == 0 || tr.marks[n-1].mark.Row != row {
					tr.marks = append(tr.marks, trackedMark{mark: CommandMark{Row: row}, primary: false})
					tr.hasAux = true
				}
			}
			return
		}
		mark := CommandMark{Kind: CommandPromptStart, Row: row}
		if n := len(tr.marks); n > 0 && tr.marks[n-1].mark.Row == row && tr.marks[n-1].primary && tr.marks[n-1].mark.Kind == CommandPromptStart {
			tr.marks[n-1].mark = mark
		} else {
			tr.marks = append(tr.marks, trackedMark{mark: mark, primary: true})
		}
		tr.active = len(tr.marks) - 1
		tr.hasActive = true
		tr.hasInput = false
		if len(tr.marks) > 1024 {
			t.syncMarks()
		}
		t.events.marks = append(t.events.marks, mark)
	case vt.SemanticInputStart:
		if !tr.hasInput {
			tr.inputRow = row
			tr.hasInput = true
		}
		if tr.hasActive && tr.active < len(tr.marks) {
			tr.marks[tr.active].mark.Kind = CommandInputStart
		}
		t.events.marks = append(t.events.marks, CommandMark{Kind: CommandInputStart, Row: row})
	case vt.SemanticOutputStart:
		cmd := sp.Command
		if cmd == "" && tr.hasInput {
			start := tr.inputRow
			if tr.hasActive && tr.active < len(tr.marks) && tr.marks[tr.active].mark.Row < start {
				start = tr.marks[tr.active].mark.Row
			}
			cmd = t.extractCommandInput(start, row)
		}
		tr.hasInput = false
		if tr.hasActive && tr.active < len(tr.marks) {
			tr.marks[tr.active].mark.Kind = CommandOutputStart
			tr.marks[tr.active].mark.Command = cmd
		}
		t.events.marks = append(t.events.marks, CommandMark{Kind: CommandOutputStart, Command: cmd, Row: row})
	case vt.SemanticCommandEnd:
		cmd := sp.Command
		if cmd == "" && tr.hasActive && tr.active < len(tr.marks) {
			cmd = tr.marks[tr.active].mark.Command
		}
		tr.hasInput = false
		if tr.hasActive && tr.active < len(tr.marks) {
			tr.marks[tr.active].mark.Kind = CommandEnd
			tr.marks[tr.active].mark.Command = cmd
			tr.marks[tr.active].mark.ExitCode = sp.ExitCode
			tr.marks[tr.active].mark.HasExitCode = sp.HasExitCode
		}
		t.events.marks = append(t.events.marks, CommandMark{
			Kind:        CommandEnd,
			Command:     cmd,
			ExitCode:    sp.ExitCode,
			HasExitCode: sp.HasExitCode,
			Row:         row,
		})
	}
}

// extractCommandInput reads cells marked as OSC 133 input across startRow..endRow,
// joining soft-wrapped rows and keeping explicit newlines; Terminal.mu is held.
func (t *Terminal) extractCommandInput(startRow, endRow int) string {
	if t.term == nil {
		return ""
	}
	_, rows := t.term.Size()
	total := t.term.ScrollbackRows() + rows
	if total == 0 {
		return ""
	}
	endRow = min(max(endRow, 0), total-1)
	if startRow < 0 || startRow > endRow {
		startRow = endRow
		for startRow > 0 && endRow-startRow < 64 {
			if p, _ := t.term.ScreenRowInfo(startRow); p == vt.PromptStart {
				break
			}
			startRow--
		}
	}
	var b strings.Builder
	var line strings.Builder
	prevWrap := false
	wroteAny := false
	for y := startRow; y <= endRow; y++ {
		_, wrap := t.term.ScreenRowInfo(y)
		text, cols := t.term.ScreenRowText(y)
		line.Reset()
		lastCol := -1
		lastInput := false
		for i, r := range text {
			col := cols[i]
			if col != lastCol {
				lastCol = col
				ref, ok := t.term.ScreenCellAt(col, y)
				lastInput = ok && t.term.CellIsInput(ref)
			}
			if lastInput {
				line.WriteRune(r)
			}
		}
		s := line.String()
		if !wrap {
			s = strings.TrimRight(s, " ")
		}
		if s != "" {
			if wroteAny && !prevWrap {
				b.WriteByte('\n')
			}
			b.WriteString(s)
			wroteAny = true
		}
		prevWrap = wrap
	}
	return strings.TrimRight(b.String(), " \n")
}

// promptRows returns the 0-based screen+scrollback row indices of all rows marked
// PromptStart by libghostty-vt; Terminal.mu is held.
func (t *Terminal) promptRows() []int {
	if t.term == nil || t.term.AltScreen() {
		return nil
	}
	_, rows := t.term.Size()
	total := t.term.ScrollbackRows() + rows
	var out []int
	for y := range total {
		if p, _ := t.term.ScreenRowInfo(y); p == vt.PromptStart {
			out = append(out, y)
		}
	}
	return out
}

// syncMarks reconciles tracked marks against libghostty-vt's live PromptStart rows
// after reflow, scrollback eviction or clears; Terminal.mu is held.
func (t *Terminal) syncMarks() []CommandMark {
	if t.term == nil || t.term.AltScreen() {
		return nil
	}
	rows := t.promptRows()
	tr := &t.marks
	if len(rows) == 0 {
		tr.marks = nil
		tr.active = 0
		tr.hasActive = false
		tr.hasAux = false
		return nil
	}
	if len(tr.marks) > len(rows) {
		drop := len(tr.marks) - len(rows)
		tr.marks = slices.Clone(tr.marks[drop:])
		if tr.hasActive {
			if tr.active < drop {
				tr.hasActive = false
				tr.active = 0
			} else {
				tr.active -= drop
			}
		}
	}
	out := make([]CommandMark, 0, len(rows))
	offset := len(rows) - len(tr.marks)
	for i := range offset {
		out = append(out, CommandMark{Kind: CommandPromptStart, Row: rows[i]})
	}
	hasAux := false
	for i := range tr.marks {
		tr.marks[i].mark.Row = rows[offset+i]
		if tr.marks[i].primary {
			out = append(out, tr.marks[i].mark)
		} else {
			hasAux = true
		}
	}
	tr.hasAux = hasAux
	return out
}

// CommandMarks returns the OSC 133 command marks currently present in the scrollback
// and screen, oldest first, with their live row positions, command text and exit
// status when available. It returns nil while the alternate screen is active.
func (t *Terminal) CommandMarks() []CommandMark {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.syncMarks()
}

// PreviousCommandMark scrolls the viewport up to the previous OSC 133 command
// prompt mark in the scrollback. It reports whether the viewport moved.
func (t *Terminal) PreviousCommandMark() bool {
	return t.jumpCommandMark(-1)
}

// NextCommandMark scrolls the viewport down to the next OSC 133 command
// prompt mark in the scrollback. It reports whether the viewport moved.
func (t *Terminal) NextCommandMark() bool {
	return t.jumpCommandMark(1)
}

func (t *Terminal) jumpCommandMark(dir int) bool {
	t.mu.Lock()
	if t.term == nil || t.term.AltScreen() {
		t.mu.Unlock()
		return false
	}
	sb := t.term.Scrollbar()
	total := int(sb.Total)
	offset := int(sb.Offset)
	maxOffset := max(total-int(sb.Len), 0)
	moved := false
	if t.marks.hasAux {
		marks := t.syncMarks()
		if dir < 0 {
			for _, mark := range slices.Backward(marks) {
				if mark.Row < offset {
					t.term.ScrollToRow(mark.Row)
					moved = true
					break
				}
			}
		} else if offset < maxOffset {
			for _, m := range marks {
				if m.Row > offset {
					if m.Row >= maxOffset {
						t.term.ScrollToBottom()
					} else {
						t.term.ScrollToRow(m.Row)
					}
					moved = true
					break
				}
			}
		}
	} else if dir < 0 {
		for y := min(offset-1, total-1); y >= 0; y-- {
			if p, _ := t.term.ScreenRowInfo(y); p == vt.PromptStart {
				t.term.ScrollToRow(y)
				moved = true
				break
			}
		}
	} else if offset < maxOffset {
		for y := offset + 1; y < total; y++ {
			if p, _ := t.term.ScreenRowInfo(y); p == vt.PromptStart {
				if y >= maxOffset {
					t.term.ScrollToBottom()
				} else {
					t.term.ScrollToRow(y)
				}
				moved = true
				break
			}
		}
	}
	t.mu.Unlock()
	if moved {
		t.redraw()
	}
	return moved
}

// promptDistance counts editable graphemes in the current logical input line, ignoring prompt prefixes and the spacer cells of wide characters. The cursor may sit just after its last printed input cell. Terminal.mu is held.
func (t *Terminal) promptDistance(col, row int) (int, bool) {
	if t.term == nil || !t.term.AtBottom() || !t.term.CursorInInput() {
		return 0, false
	}
	if ref, ok := t.term.CellAt(col, row); ok && col > 0 && t.term.CellWide(ref) == vt.SpacerTail {
		col--
	}
	x, y := t.term.Cursor()
	_, rows := t.term.Size()
	first, last := y, y
	for first > 0 {
		kind, _ := t.term.Row(first)
		_, wrap := t.term.Row(first - 1)
		if kind != vt.PromptContinuation || !wrap {
			break
		}
		first--
	}
	for last+1 < rows {
		_, wrap := t.term.Row(last)
		kind, _ := t.term.Row(last + 1)
		if !wrap || kind != vt.PromptContinuation {
			break
		}
		last++
	}
	if row < first || row > last {
		return 0, false
	}
	var input []gridCell
	for line := first; line <= last; line++ {
		_, cols := t.term.RowText(line)
		previous := -1
		for _, cell := range cols {
			if cell == previous {
				continue
			}
			previous = cell
			ref, ok := t.term.CellAt(cell, line)
			if ok && t.term.CellIsInput(ref) {
				input = append(input, gridCell{cell, line})
			}
		}
	}
	before := func(a, b gridCell) bool { return a.y < b.y || a.y == b.y && a.x < b.x }
	index := func(at gridCell) int {
		i := 0
		for i < len(input) && before(input[i], at) {
			i++
		}
		return i
	}
	return index(gridCell{col, row}) - index(gridCell{x, y}), true
}

// movePrompt sends ordinary cursor keys, encoded in the program's active key modes, as one contiguous input. The release rechecks the prompt because output may have ended input or replaced the prompt since the press.
func (v *view) movePrompt(col, row int) {
	t := v.t
	if t == nil {
		return
	}
	var dropped bool
	defer func() {
		if dropped {
			t.notifyInputDropped()
		}
	}()
	t.mu.Lock()
	defer t.redraw()
	defer t.mu.Unlock()
	distance, ok := t.promptDistance(col, row)
	if !ok || distance == 0 {
		return
	}
	if v.keys == nil {
		var err error
		v.keys, err = vt.NewKeyEncoder()
		if err != nil {
			return
		}
	}
	key := vt.KeyArrowRight
	if distance < 0 {
		key = vt.KeyArrowLeft
		distance = -distance
	}
	v.keys.Sync(t.term, false)
	data := v.keys.Encode(vt.KeyEvent{Action: vt.KeyPress, Key: key})
	if len(data) > 0 {
		res := t.in.pushKind(bytes.Repeat(data, distance), inputNormal)
		if res == pushRefused {
			dropped = true
		} else if res == pushAccepted {
			t.term.SetSelection(nil)
		}
	}
}

// promptCell excludes padding and points beyond the viewport instead of clamping an outside release onto an edge cell.
func (v *view) promptCell(p core.Point) (col, row int, inside bool) {
	x, y := float32(p.X), float32(float64(p.Y)-v.scrollY)
	if x < v.padX || y < v.padY || x >= v.padX+float32(v.cols)*v.cellW || y >= v.padY+float32(v.rows)*v.cellH {
		return 0, 0, false
	}
	col, row, _, _ = v.cellAt(p)
	return col, row, true
}
