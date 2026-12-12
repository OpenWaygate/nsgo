package richeditor

import (
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/internal/logging"
)

// Styles are the styles of the editor's parts, which supply its whole look.
type Styles struct {
	// Content is the box that scrolls, whose padding is the text's.
	Content core.Style
	// Nodes style blocks by type name, then "type[attr=value]"; Marks
	// inline text by mark name, as "mention" does its leaves.
	Nodes, Marks map[string]core.Style
	// Placeholder is the text of an empty document; Caret the caret, 2
	// points wide unless it gives a width; Selection behind selected text;
	// Composition what an input method composes; GapCursor the cursor
	// between blocks, 20 by 2 points unless it gives a size; DropCursor
	// the line where blocks a handle drags will land, 2 points tall.
	Placeholder, Caret, Selection, Composition, GapCursor, DropCursor core.Style
	// SelectedNode goes on the block a node selection holds, and SelectedCell
	// on the box in each selected cell.
	SelectedNode, SelectedCell core.Style
	// SelectionHandle is the knobs at a touch selection's ends.
	SelectionHandle core.Style
	// ListMarker is the marker a list's item shows; TaskCheckbox a task
	// item's box, whose Selected state is its check.
	ListMarker, TaskCheckbox core.Style
	// TableResizeHandle is the line of a column or row being resized;
	// TableGrip a table's grip over a column or beside a row;
	// TableDropIndicator the line where one dragged will land.
	TableResizeHandle, TableGrip, TableDropIndicator core.Style
}

// Classes are Tailwind classes of the parts, by Styles' names, each under
// its part's style.
type Classes struct {
	Content                                          string
	Nodes, Marks                                     map[string]string
	Placeholder, Caret, Selection, Composition       string
	GapCursor, DropCursor                            string
	SelectedNode, SelectedCell                       string
	SelectionHandle                                  string
	ListMarker, TaskCheckbox                         string
	TableResizeHandle, TableGrip, TableDropIndicator string
}

// NodeProps is what a node view follows.
type NodeProps struct {
	// Node is the node now, and Pos where it is.
	Node func() *Node
	Pos  func() int
	// Selected says a node selection holds it.
	Selected func() bool
	// Content is the editor's rendering of the node's content, editable
	// where the view places it; nil for a leaf.
	Content core.Node
	Editor  *Session
	// SetAttrs changes attributes as a transaction, undoable as any other.
	SetAttrs func(attrs Attrs)
}

// NodeView renders a node type in place of the editor's: its element
// follows Node, and never changes the node but through SetAttrs. A block's
// is its block; an inline node's is a view in the text's lines, an
// attachment in place of what RenderText or LeafText calls it, which copy
// takes instead, and a press on it selects the node, atomically as it stays
// one position.
type NodeView func(cx *core.Scope, props NodeProps) core.Node

// View is a rich text editor over a Session: the document's blocks in a
// scroll view, the app styling every part (Classes, Styles), with typing,
// input methods composing in the line, selections by press and drag, keys
// through the session's keymaps, and tables' handles while they can be edited.
type View struct {
	// Editor is the session it shows; without one it makes its own of
	// StarterKit and TableKit from Markdown.
	Editor   *Session
	Markdown string
	// Placeholder shows while the document is empty.
	Placeholder string
	// NodeViews render node types by name: a block's in place of its own,
	// an inline node's as a view in the line where the node stands.
	NodeViews map[string]NodeView
	// BubbleMenu is the app's content in an overlay over the selection's
	// lines, shown while it returns one.
	BubbleMenu func() core.Node
	// BubbleMenuPlacement is its side, above when 0, and BubbleMenuOffset
	// its gap.
	BubbleMenuPlacement core.Placement
	BubbleMenuOffset    core.Points
	// OnChange receives the revision after a change of the document,
	// and OnSelectionChange after a move of the selection: read them from
	// the session.
	OnChange          func(revision int)
	OnSelectionChange func(s Selection)
	// OnPasteFiles receives pasted files and images, which insert nothing.
	OnPasteFiles func(paths []string)
	OnFocus      func()
	OnBlur       func()
	AutoFocus    bool
	Label        string
	Classes      Classes
	Styles       Styles
	StylesFunc   func() Styles
	Class        string
	Style        core.Style
	StyleFunc    func() core.Style
	TestID       string
	// OnLayout and Tooltip are its view's, as a core.View's.
	OnLayout func(core.Bounds)
	Tooltip  core.Node
	Ref      *Ref
}

// Ref is a View's methods.
type Ref struct{ v *rv }

// Session is the session it shows.
func (r *Ref) Session() *Session {
	if r.v == nil {
		return nil
	}
	return r.v.s
}

// PageBounds is the caret's box at pos in the surface, for an Overlay the app
// places by the text, such as a mention's list.
func (r *Ref) PageBounds(pos int) core.Bounds {
	if r.v == nil {
		return core.Bounds{}
	}
	r.v.rev.Get()
	r.v.geo.Get()
	c, ok := r.v.CoordsAtPos(pos)
	origin, have := r.v.content.Bounds()
	if !ok || !have {
		return core.Bounds{}
	}
	return core.Bounds{Origin: core.Point{X: origin.Origin.X + core.Points(c.X), Y: origin.Origin.Y + core.Points(c.Y)}, Size: core.Size{Height: core.Points(c.Height)}}
}

// Focus takes the keyboard.
func (r *Ref) Focus() {
	if r.v != nil {
		r.v.sinkRef.Focus()
	}
}

// Blur gives the keyboard back.
func (r *Ref) Blur() {
	if r.v != nil {
		r.v.sinkRef.Blur()
	}
}

// block is a document's block as the view holds it: a view keyed by id,
// which keeps its id while it is the same node, or the node at its index
// with its type.
type block struct {
	id   int
	typ  *NodeType
	node *core.Signal[*Node]
	// pos is where it is, and nowNode what node holds, off the graph.
	pos     int
	nowNode *Node
	// parent is its block, and index its place among the kids.
	parent *block
	kids   *core.Signal[[]*block]
	ref    *core.Ref
	// runs and pieces are a textblock's; textRev counts their changes.
	runs    []textRun
	pieces  []piece
	textRev *core.Signal[int]
	// rect is a table cell's place in its table's grid; posRev changes as
	// pos does (allocated lazily when a NodeView reads Pos).
	rect   *core.Signal[Rect]
	posRev *core.Signal[int]
	// listIndex is its place in an ordered list.
	listIndex *core.Signal[int]
	// selected is true when a NodeSelection holds this block; decoClass holds
	// the space-joined classes of node decorations at pos.
	selected  *core.Signal[bool]
	decoClass *core.Signal[string]
	// Incremental reconcile state: built is true after the first reconcile;
	// hadTextState / hadNodeDeco track whether this block's last render had
	// composition/inline/widget decorations or node decorations; subHas* track
	// whether this block or any descendant had them so clearing them descends.
	built           bool
	hadTextState    bool
	hadNodeDeco     bool
	subHasTextState bool
	subHasNodeDeco  bool
	lastComp        string
	lastCompAt      int
	lastDecos       []relDeco
}

func (b *block) posSignal(cx *core.Scope) *core.Signal[int] {
	if b.posRev == nil {
		b.posRev = core.NewSignal(cx, 0)
	}
	return b.posRev
}

// indexedDeco pairs a decoration with its original plugin order.
type indexedDeco struct {
	Decoration
	order int
}

// relDeco is a textblock-relative decoration signature used to skip buildText
// when the decorations intersecting an unchanged textblock have not changed.
type relDeco struct {
	from, to int
	class    string
	side     int
	key      string
	widget   bool
}

// textRun is a stretch of a textblock: DocLen positions at DocAt shown as
// TextLen characters at TextAt. An atom's text is one position however long;
// a composition takes none.
type textRun struct {
	docAt, docLen, textAt, textLen int
	atom                           bool
	// before is a widget's that shows before a cursor at its place.
	before bool
}

// piece is a span of a textblock.
type piece struct {
	text        string
	marks       []*Mark
	classes     []string
	composition bool
	leaf        *Node
	widget      *Decoration
	// attach is a leaf a NodeView renders, a view in place of the piece's
	// text and still one position.
	attach bool
}

// rv is a View's controller.
type rv struct {
	p  View
	cx *core.Scope
	s  *Session
	// looks are the parts' styles.
	looks *core.Memo[*Styles]
	root  *block
	// textblocks are in document order.
	textblocks []*block
	// leaves are the blocks that are atoms, in document order.
	leaves []*block
	tables []*block
	// tableList is tables as a signal, for their handles.
	tableList *core.Signal[[]*block]
	nextID    int
	// Indexed decorations rebuilt each sync from st.Plugins.
	widgetDecos   []indexedDeco
	inlineDecos   []indexedDeco
	inlineMaxTo   []int
	nodeDecos     []indexedDeco
	inlineScratch []indexedDeco
	sigScratch    []relDeco
	// Active composition snapshot for the current sync.
	compText string
	compHead int
	// selectedNode is the block currently held by a NodeSelection, if any.
	selectedNode *block
	// buildTextCount counts buildText invocations (for tests).
	buildTextCount int
	// rev counts states; geo the layouts they took.
	rev, geo        *core.Signal[int]
	focused         *core.Signal[bool]
	composing, sink *core.Signal[string]
	typed           string
	// The sink holds, while held, sinkText: the text of a local window around
	// the active textblock (centered at sinkCenter in sinkDoc), a line each,
	// which sinkBlocks place. It selects sinkSel there, so input methods see
	// and move the caret through the text.
	// edits counts the sink's flushes; dirty notes a change made by one.
	held            bool
	sinkDoc         *Node
	sinkCenter      int
	sinkText        string
	sinkBlocks      []sinkBlock
	sinkSel         core.TextRange
	fieldSel        core.TextRange // selection reported by the field or expected with its latest edit
	edits           int
	flushing, dirty bool
	// dragging is a keyboard's caret control moving the caret, from
	// dragX, dragY.
	dragging             bool
	dragX, dragY         float64
	compID               int
	content, vs, sinkRef *core.Ref
	viewport             *core.Signal[core.Size]
	scrollY              *core.Signal[core.Points]
	reveal               bool
	lastSel              Selection
	lastDoc              *Node
	goalX                float64
	hasGoal              bool
	lineUpstream         bool
	press                pressState
	touch                touchState
	tableDrag            *core.Signal[tableDragState]
	blockDrag            *core.Signal[blockDragState]
	hovered              *core.Signal[string]
	stop                 func() bool
}

func parseStyles(p View) func() *Styles {
	return func() *Styles {
		s := p.Styles
		if p.StylesFunc != nil {
			s = p.StylesFunc()
		}
		return &s
	}
}

// Render implements core.Node.
func (p View) Render(cx *core.Scope) core.Node {
	s := p.Editor
	if s == nil {
		var err error
		s, err = NewSession(SessionConfig{Extensions: append(StarterKit(StarterOptions{}), TableKit(TableOptions{})), Markdown: p.Markdown})
		if err != nil {
			logging.Errorf("richeditor: %v", err)
			return core.Group{}
		}
	}
	v := &rv{p: p, cx: cx, s: s, rev: core.NewSignal(cx, 0), geo: core.NewSignal(cx, 0), focused: core.NewSignal(cx, false),
		composing: core.NewSignal(cx, ""), sink: core.NewSignal(cx, ""), sinkCenter: -1, content: new(core.Ref), vs: new(core.Ref), sinkRef: new(core.Ref),
		viewport: core.NewSignal(cx, core.Size{}), scrollY: core.NewSignal(cx, core.Points(0)),
		touch:     touchState{rev: core.NewSignal(cx, 0)},
		tableDrag: core.NewSignal(cx, tableDragState{}), blockDrag: core.NewSignal(cx, blockDragState{target: -1}), hovered: core.NewSignal(cx, ""), tableList: core.NewSignalFunc(cx, []*block(nil), slices.Equal[[]*block])}
	v.looks = core.NewMemoFunc(cx, parseStyles(p), func(a, b *Styles) bool { return false })
	v.root = v.newBlock(s.State().Doc, nil)
	v.sync(s.State())
	v.lastSel, v.lastDoc = s.State().Selection, s.State().Doc
	h := &viewHandle{focus: v.sinkRef.Focus, blur: v.sinkRef.Blur, geometry: v, page: v,
		dragBlock: v.dragBlock, dragTo: v.dragTo, endDrag: v.endDrag, nextWord: v.cx.NextWord}
	s.views = append(s.views, h)
	stop := s.Subscribe(func(st *State, trs []*Transaction) { v.changed(st, trs) })
	cx.Cleanup(func() {
		stop()
		s.views = slices.DeleteFunc(s.views, func(o *viewHandle) bool { return o == h })
	})
	if p.Ref != nil {
		p.Ref.v = v
	}
	cx.Effect(func() {
		v.geo.Get()
		v.rev.Get()
		cx.Untrack(v.revealCaret)
	})
	return core.View{
		Class: p.Class, Style: core.Style{Overflow: core.Hidden}.Merge(p.Style), StyleFunc: p.StyleFunc, TestID: p.TestID, OnLayout: p.OnLayout, Tooltip: p.Tooltip,
		Role: core.RoleGroup, Label: p.Label,
		Children: []core.Node{
			v.sinkView(),
			// A tap in the editor's text is the editor's: its own scroll view keeps the software keyboard the editor shows, which the default would put away and the editor bring back.
			core.Scroll{Ref: v.vs, TestID: "rich-editor-scroll", Behavior: core.ScrollBehavior{KeyboardShouldPersistTaps: core.KeyboardTapsAlways},
				Style:    core.Style{Position: core.Absolute, Left: core.Pt(0), Top: core.Pt(0), Right: core.Pt(0), Bottom: core.Pt(0)},
				OnScroll: func(e core.ScrollEvent) { v.scrollY.Set(e.Offset.Y) },
				OnLayout: func(b core.Bounds) { v.viewport.Set(b.Size) },
				Children: []core.Node{v.contentBox()}},
			v.bubbleMenu(),
			core.Show{When: func() bool { return v.focused.Get() && v.composing.Get() == "" }, Then: func(cx *core.Scope) core.Node {
				v.keys(cx)
				return core.Group{}
			}},
		},
	}
}

func (v *rv) newBlock(n *Node, parent *block) *block {
	v.nextID++
	return &block{id: v.nextID, typ: n.Type, node: core.NewSignalFunc(v.cx, n, func(a, b *Node) bool { return a == b }), nowNode: n, parent: parent,
		kids: core.NewSignalFunc(v.cx, []*block(nil), slices.Equal[[]*block]), ref: new(core.Ref), textRev: core.NewSignal(v.cx, 0),
		rect: core.NewSignal(v.cx, Rect{}), listIndex: core.NewSignal(v.cx, 0),
		selected: core.NewSignal(v.cx, false), decoClass: core.NewSignal(v.cx, ""), lastCompAt: -1}
}

// entry is a node and where it is.
type entry struct {
	node *Node
	pos  int
}

// children are n's blocks: a table's are its cells, row after row, since
// rows have no view.
func children(n *Node, start int) []entry {
	if tableRole(n.Type) == "table" {
		var out []entry
		for r, pos := 0, start; r < n.ChildCount(); r++ {
			row := n.Child(r)
			cellPos := pos + 1
			for c := range row.ChildCount() {
				out = append(out, entry{row.Child(c), cellPos})
				cellPos += row.Child(c).NodeSize()
			}
			pos += row.NodeSize()
		}
		return out
	}
	out := make([]entry, len(n.Content.Content))
	pos := start
	for i, c := range n.Content.Content {
		out[i] = entry{c, pos}
		pos += c.NodeSize()
	}
	return out
}

func (v *rv) indexDecos(st *State) {
	v.widgetDecos = v.widgetDecos[:0]
	v.inlineDecos = v.inlineDecos[:0]
	v.inlineMaxTo = v.inlineMaxTo[:0]
	v.nodeDecos = v.nodeDecos[:0]
	order := 0
	for _, p := range st.Plugins {
		if p.Decorations == nil {
			continue
		}
		for _, d := range p.Decorations(st) {
			id := indexedDeco{Decoration: d, order: order}
			order++
			if d.Widget != nil {
				v.widgetDecos = append(v.widgetDecos, id)
			}
			if d.Node {
				v.nodeDecos = append(v.nodeDecos, id)
			}
			if d.Widget == nil && !d.Node {
				v.inlineDecos = append(v.inlineDecos, id)
			}
		}
	}
	if len(v.widgetDecos) > 1 {
		slices.SortFunc(v.widgetDecos, func(a, b indexedDeco) int {
			if a.From != b.From {
				return a.From - b.From
			}
			if a.Side != b.Side {
				return a.Side - b.Side
			}
			return a.order - b.order
		})
	}
	if len(v.inlineDecos) > 1 {
		slices.SortFunc(v.inlineDecos, func(a, b indexedDeco) int {
			if a.From != b.From {
				return a.From - b.From
			}
			return a.order - b.order
		})
	}
	if len(v.inlineDecos) > 0 {
		maxTo := v.inlineDecos[0].To
		for _, d := range v.inlineDecos {
			maxTo = max(maxTo, d.To)
			v.inlineMaxTo = append(v.inlineMaxTo, maxTo)
		}
	}
	if len(v.nodeDecos) > 1 {
		slices.SortFunc(v.nodeDecos, func(a, b indexedDeco) int {
			if a.From != b.From {
				return a.From - b.From
			}
			return a.order - b.order
		})
	}
}

func (v *rv) hasWidgetDecos(lo, hi int) bool {
	if len(v.widgetDecos) == 0 {
		return false
	}
	i := sort.Search(len(v.widgetDecos), func(i int) bool { return v.widgetDecos[i].From >= lo })
	return i < len(v.widgetDecos) && v.widgetDecos[i].From <= hi
}

func (v *rv) hasInlineDecos(lo, hi int) bool {
	if len(v.inlineDecos) == 0 {
		return false
	}
	end := sort.Search(len(v.inlineDecos), func(i int) bool { return v.inlineDecos[i].From >= hi })
	if end == 0 {
		return false
	}
	start := sort.Search(end, func(i int) bool { return v.inlineMaxTo[i] > lo })
	return start < end
}

func (v *rv) hasTextDecos(lo, hi int) bool {
	return v.hasWidgetDecos(lo, hi) || v.hasInlineDecos(lo, hi)
}

func (v *rv) hasNodeDecos(lo, hi int) bool {
	if len(v.nodeDecos) == 0 {
		return false
	}
	i := sort.Search(len(v.nodeDecos), func(i int) bool { return v.nodeDecos[i].From >= lo })
	return i < len(v.nodeDecos) && v.nodeDecos[i].From < hi
}

func (v *rv) nodeDecoClass(pos int) string {
	if len(v.nodeDecos) == 0 {
		return ""
	}
	i := sort.Search(len(v.nodeDecos), func(i int) bool { return v.nodeDecos[i].From >= pos })
	if i >= len(v.nodeDecos) || v.nodeDecos[i].From != pos {
		return ""
	}
	var cls []string
	for ; i < len(v.nodeDecos) && v.nodeDecos[i].From == pos; i++ {
		if c := v.nodeDecos[i].Class; c != "" {
			cls = append(cls, c)
		}
	}
	return strings.Join(cls, " ")
}

func (v *rv) widgetsIn(lo, hi int) []*Decoration {
	if len(v.widgetDecos) == 0 {
		return nil
	}
	i := sort.Search(len(v.widgetDecos), func(i int) bool { return v.widgetDecos[i].From >= lo })
	if i >= len(v.widgetDecos) || v.widgetDecos[i].From > hi {
		return nil
	}
	j := i
	for j < len(v.widgetDecos) && v.widgetDecos[j].From <= hi {
		j++
	}
	out := make([]*Decoration, j-i)
	for k := i; k < j; k++ {
		d := v.widgetDecos[k].Decoration
		out[k-i] = &d
	}
	return out
}

func (v *rv) inlineDecosIn(lo, hi int, dst []indexedDeco) []indexedDeco {
	dst = dst[:0]
	if len(v.inlineDecos) == 0 {
		return dst
	}
	end := sort.Search(len(v.inlineDecos), func(i int) bool { return v.inlineDecos[i].From >= hi })
	if end == 0 {
		return dst
	}
	start := sort.Search(end, func(i int) bool { return v.inlineMaxTo[i] > lo })
	if start >= end {
		return dst
	}
	for i := start; i < end; i++ {
		if v.inlineDecos[i].To > lo {
			dst = append(dst, v.inlineDecos[i])
		}
	}
	if len(dst) > 1 {
		slices.SortFunc(dst, func(a, b indexedDeco) int { return a.order - b.order })
	}
	return dst
}

func (v *rv) textDecoSignature(start, end int) (sigs []relDeco, unkeyed bool) {
	v.sigScratch = v.sigScratch[:0]
	size := end - start
	if len(v.widgetDecos) > 0 {
		i := sort.Search(len(v.widgetDecos), func(i int) bool { return v.widgetDecos[i].From >= start })
		for ; i < len(v.widgetDecos) && v.widgetDecos[i].From <= end; i++ {
			d := v.widgetDecos[i]
			if d.Key == "" {
				return nil, true
			}
			v.sigScratch = append(v.sigScratch, relDeco{from: d.From - start, class: d.Class, side: d.Side, key: d.Key, widget: true})
		}
	}
	v.inlineScratch = v.inlineDecosIn(start, end, v.inlineScratch)
	for _, d := range v.inlineScratch {
		v.sigScratch = append(v.sigScratch, relDeco{
			from:  max(d.From-start, 0),
			to:    min(d.To-start, size),
			class: d.Class,
		})
	}
	return v.sigScratch, false
}

// shiftAndCollect appends an already-reconciled unchanged container subtree's
// blocks to v.textblocks, v.leaves, and v.tables, shifting positions by delta.
func (v *rv) shiftAndCollect(b *block, delta int) {
	for _, k := range b.kids.GetUntracked() {
		if delta != 0 {
			k.pos += delta
			if k.posRev != nil {
				k.posRev.Update(func(i int) int { return i + 1 })
			}
		}
		switch {
		case k.typ.IsTextblock():
			v.textblocks = append(v.textblocks, k)
		case k.typ.IsLeaf() || k.typ.Spec.Atom:
			v.leaves = append(v.leaves, k)
		default:
			if tableRole(k.typ) == "table" {
				v.tables = append(v.tables, k)
			}
			v.shiftAndCollect(k, delta)
		}
	}
}

func (v *rv) reconcile(b *block, n *Node, pos int) {
	sameNode := b.built && b.nowNode == n
	delta := pos - b.pos
	moved := b.built && delta != 0
	b.nowNode, b.pos = n, pos
	if !sameNode {
		b.node.Set(n)
	}
	if moved && b.posRev != nil {
		b.posRev.Update(func(i int) int { return i + 1 })
	}
	if pos >= 0 {
		if cls := v.nodeDecoClass(pos); cls != "" || b.hadNodeDeco {
			b.decoClass.Set(cls)
			b.hadNodeDeco = cls != ""
		}
	}
	if n.IsTextblock() {
		v.textblocks = append(v.textblocks, b)
		start, end := pos+1, pos+1+n.Content.Size
		compAt := -1
		wantComp := ""
		if v.compText != "" && v.compHead >= start && v.compHead <= end {
			compAt = v.compHead - start
			wantComp = v.compText
		}
		hasDecos := v.hasTextDecos(start, end)
		needsBuild := !sameNode
		if !needsBuild {
			if compAt < 0 && !hasDecos && !b.hadTextState {
				needsBuild = false
			} else if compAt != b.lastCompAt || wantComp != b.lastComp {
				needsBuild = true
			} else if !hasDecos && len(b.lastDecos) == 0 {
				needsBuild = false
			} else {
				sigs, unkeyed := v.textDecoSignature(start, end)
				needsBuild = unkeyed || !slices.Equal(sigs, b.lastDecos)
			}
		}
		if needsBuild {
			v.buildText(b)
		}
		b.subHasTextState = b.hadTextState
		b.subHasNodeDeco = b.hadNodeDeco
		b.built = true
		return
	}
	if n.IsLeaf() || n.Type.Spec.Atom {
		v.leaves = append(v.leaves, b)
		b.subHasTextState = false
		b.subHasNodeDeco = b.hadNodeDeco
		b.built = true
		return
	}
	if tableRole(n.Type) == "table" {
		v.tables = append(v.tables, b)
	}
	lo, hi := pos+1, pos+1+n.Content.Size
	if sameNode && !b.subHasTextState && !b.subHasNodeDeco &&
		!v.hasTextDecos(lo, hi) && !v.hasNodeDecos(lo, hi) &&
		!(v.compText != "" && v.compHead >= lo && v.compHead <= hi) {
		v.shiftAndCollect(b, delta)
		b.subHasNodeDeco = b.hadNodeDeco
		return
	}
	entries := children(n, lo)
	old := b.kids.GetUntracked()
	next := make([]*block, len(entries))
	// Fast path 1: unchanged prefix by *Node pointer equality.
	prefix := 0
	for prefix < len(entries) && prefix < len(old) && old[prefix].nowNode == entries[prefix].node {
		next[prefix] = old[prefix]
		prefix++
	}
	// Fast path 2: unchanged suffix by *Node pointer equality.
	oldEnd, entEnd := len(old), len(entries)
	for entEnd > prefix && oldEnd > prefix && old[oldEnd-1].nowNode == entries[entEnd-1].node {
		entEnd--
		oldEnd--
		next[entEnd] = old[oldEnd]
	}
	// Reconcile only the changed middle span entries[prefix:entEnd] vs old[prefix:oldEnd].
	if prefix < entEnd {
		if oldEnd-prefix == 1 && entEnd-prefix == 1 {
			if old[prefix].typ == entries[prefix].node.Type {
				next[prefix] = old[prefix]
			} else {
				next[prefix] = v.newBlock(entries[prefix].node, b)
			}
		} else {
			if prefix < oldEnd {
				midOld := oldEnd - prefix
				used := make([]bool, midOld)
				byNode := make(map[*Node]int, midOld)
				chain := make([]int, midOld)
				for j := midOld - 1; j >= 0; j-- {
					nd := old[prefix+j].nowNode
					if head, ok := byNode[nd]; ok {
						chain[j] = head
					} else {
						chain[j] = -1
					}
					byNode[nd] = j
				}
				for i := prefix; i < entEnd; i++ {
					nd := entries[i].node
					if j, ok := byNode[nd]; ok {
						used[j] = true
						next[i] = old[prefix+j]
						if nxt := chain[j]; nxt >= 0 {
							byNode[nd] = nxt
						} else {
							delete(byNode, nd)
						}
					}
				}
				for i := prefix; i < entEnd; i++ {
					if next[i] == nil && i < oldEnd && !used[i-prefix] && old[i].typ == entries[i].node.Type {
						used[i-prefix] = true
						next[i] = old[i]
					}
				}
			}
			for i := prefix; i < entEnd; i++ {
				if next[i] == nil {
					next[i] = v.newBlock(entries[i].node, b)
				}
			}
		}
	}
	kidsChanged := len(next) != len(old)
	for i := range entries {
		k := next[i]
		k.parent = b
		if k.listIndex.GetUntracked() != i {
			k.listIndex.Set(i)
		}
		if !kidsChanged && old[i] != k {
			kidsChanged = true
		}
	}
	var cells []CellRect
	if tableRole(n.Type) == "table" {
		cells = TableMapOf(n).Cells()
	}
	subText := false
	subNode := b.hadNodeDeco
	for i, e := range entries {
		k := next[i]
		v.reconcile(k, e.node, e.pos)
		if i < len(cells) {
			k.rect.Set(cells[i].Rect)
		}
		if k.subHasTextState {
			subText = true
		}
		if k.subHasNodeDeco {
			subNode = true
		}
	}
	b.subHasTextState = subText
	b.subHasNodeDeco = subNode
	b.built = true
	if kidsChanged {
		b.kids.Set(next)
	}
}

func (v *rv) syncSelectedNode(st *State) {
	var target *block
	if sel, ok := st.Selection.(*NodeSelection); ok {
		target = findBlockAt(v.root, sel.From())
	}
	if target == v.selectedNode {
		return
	}
	if v.selectedNode != nil {
		v.selectedNode.selected.Set(false)
	}
	v.selectedNode = target
	if v.selectedNode != nil {
		v.selectedNode.selected.Set(true)
	}
}

func findBlockAt(b *block, pos int) *block {
	kids := b.kids.GetUntracked()
	if len(kids) == 0 {
		return nil
	}
	i := sort.Search(len(kids), func(i int) bool { return kids[i].pos > pos }) - 1
	if i < 0 {
		return nil
	}
	k := kids[i]
	if k.pos == pos {
		return k
	}
	if pos < k.pos+k.nowNode.NodeSize() {
		return findBlockAt(k, pos)
	}
	return nil
}

// sync gives the blocks the state's document.
func (v *rv) sync(st *State) {
	v.indexDecos(st)
	v.compText = v.composing.GetUntracked()
	v.compHead = st.Selection.From()
	if v.root.built && v.root.nowNode == st.Doc &&
		!v.root.subHasTextState && !v.root.subHasNodeDeco &&
		len(v.widgetDecos) == 0 && len(v.inlineDecos) == 0 && len(v.nodeDecos) == 0 &&
		v.compText == "" {
		v.syncSelectedNode(st)
		return
	}
	v.textblocks, v.leaves, v.tables = v.textblocks[:0], v.leaves[:0], v.tables[:0]
	v.reconcile(v.root, st.Doc, -1)
	if !slices.Equal(v.tableList.GetUntracked(), v.tables) {
		v.tableList.Set(slices.Clone(v.tables))
	}
	v.syncSelectedNode(st)
}

func (v *rv) changed(st *State, trs []*Transaction) {
	if v.flushing {
		v.dirty = true
	} else if st.Doc != v.lastDoc || !st.Selection.Eq(v.lastSel) {
		v.syncSink()
	}
	v.cx.Batch(func() {
		v.sync(st)
		v.rev.Update(func(n int) int { return n + 1 })
		for _, tr := range trs {
			if tr.ScrolledIntoView() {
				v.reveal = true
			}
			if tr.DocChanged() || tr.SelectionSet() {
				upstream, vertical := tr.Meta(keepGoal).(bool)
				v.hasGoal = v.hasGoal && vertical
				v.lineUpstream = upstream
			}
		}
		v.touchFollow()
	})
	if v.p.OnChange != nil && st.Doc != v.lastDoc {
		v.p.OnChange(st.Revision)
	}
	if v.p.OnSelectionChange != nil && !st.Selection.Eq(v.lastSel) {
		v.p.OnSelectionChange(st.Selection)
	}
	v.lastSel, v.lastDoc = st.Selection, st.Doc
}

const keepGoal metaKey = "keepGoal"

// buildText makes a textblock's pieces and runs: its children split at the
// decorations, the composition at the caret.
func (v *rv) buildText(b *block) {
	v.buildTextCount++
	n, start := b.nowNode, b.pos+1
	end := start + n.Content.Size
	var pieces []piece
	var runs []textRun
	comp := v.composing.GetUntracked()
	compAt := -1
	if comp != "" {
		if head := v.s.State().Selection.From(); head >= start && head <= end {
			compAt = head - start
		}
	}
	compAtRaw := compAt
	textAt := 0
	add := func(p piece, docAt, docLen int, atom bool) {
		l := utf16Len(p.text)
		if p.attach {
			// Its view stands in for the text, one position long.
			l = 1
		}
		pieces = append(pieces, p)
		runs = append(runs, textRun{docAt, docLen, textAt, l, atom, p.widget != nil && p.widget.Side < 0})
		textAt += l
	}
	widgets := v.widgetsIn(start, end)
	v.inlineScratch = v.inlineDecosIn(start, end, v.inlineScratch)
	inlines := v.inlineScratch
	widgetsAt := func(at int, before bool) {
		for _, d := range widgets {
			if d.From-start == at && (d.Side < 0) == before {
				add(piece{text: "￼", widget: d, classes: []string{d.Class}}, at, 0, false)
			}
		}
	}
	// composed puts at a place its widgets before a cursor, the
	// composition, then the widgets after it.
	done := -1
	composed := func(at int) {
		if at == done {
			return
		}
		done = at
		widgetsAt(at, true)
		if compAt == at {
			add(piece{text: comp, composition: true}, at, 0, false)
			compAt = -1
		}
		widgetsAt(at, false)
	}
	cuts := func(from, to int) []int {
		out := []int{from, to}
		if compAt > from && compAt < to {
			out = append(out, compAt)
		}
		for _, d := range widgets {
			if d.From-start > from && d.From-start < to {
				out = append(out, d.From-start)
			}
		}
		for _, d := range inlines {
			if d.From-start > from && d.From-start < to {
				out = append(out, d.From-start)
			}
			if d.To-start > from && d.To-start < to {
				out = append(out, d.To-start)
			}
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	classes := func(from, to int) []string {
		if len(inlines) == 0 {
			return nil
		}
		var out []string
		for _, d := range inlines {
			if d.Class != "" && d.From-start <= from && d.To-start >= to {
				out = append(out, d.Class)
			}
		}
		return out
	}
	at := 0
	for _, c := range n.Content.Content {
		size := c.NodeSize()
		switch {
		case c.IsText():
			if compAt < 0 && len(widgets) == 0 && len(inlines) == 0 {
				composed(at)
				add(piece{text: c.Text, marks: c.Marks}, at, size, false)
			} else {
				edges := cuts(at, at+size)
				for i := 0; i+1 < len(edges); i++ {
					composed(edges[i])
					add(piece{text: cut16(c.Text, edges[i]-at, edges[i+1]-at), marks: c.Marks, classes: classes(edges[i], edges[i+1])}, edges[i], edges[i+1]-edges[i], false)
				}
			}
		default:
			composed(at)
			text := "￼"
			switch {
			case c.Type.Spec.RenderText != nil:
				text = c.Type.Spec.RenderText(c)
			case c.Type.Spec.LeafText != nil:
				text = c.Type.Spec.LeafText(c)
			case c.Type.Name == "inlineImage":
				text = imageMarkdown(c)
			}
			add(piece{text: text, marks: c.Marks, leaf: c, classes: classes(at, at+size), attach: v.p.NodeViews[c.Type.Name] != nil}, at, size, true)
		}
		at += size
	}
	composed(at)
	if compAtRaw >= 0 {
		b.lastComp = comp
	} else {
		b.lastComp = ""
	}
	b.lastCompAt = compAtRaw
	if len(widgets) == 0 && len(inlines) == 0 {
		b.lastDecos = nil
		b.hadTextState = compAtRaw >= 0
	} else {
		unkeyed := false
		for _, d := range widgets {
			if d.Key == "" {
				unkeyed = true
				break
			}
		}
		if unkeyed {
			b.lastDecos = nil
		} else {
			sigs := make([]relDeco, 0, len(widgets)+len(inlines))
			for _, d := range widgets {
				sigs = append(sigs, relDeco{from: d.From - start, class: d.Class, side: d.Side, key: d.Key, widget: true})
			}
			size := end - start
			for _, d := range inlines {
				sigs = append(sigs, relDeco{from: max(d.From-start, 0), to: min(d.To-start, size), class: d.Class})
			}
			b.lastDecos = sigs
		}
		b.hadTextState = true
	}
	b.subHasTextState = b.hadTextState
	if b.hadTextState {
		for p := b.parent; p != nil; p = p.parent {
			p.subHasTextState = true
		}
	}
	if slices.EqualFunc(pieces, b.pieces, samePiece) && slices.Equal(runs, b.runs) {
		return
	}
	b.pieces, b.runs = pieces, runs
	b.textRev.Update(func(i int) int { return i + 1 })
}

func samePiece(a, b piece) bool {
	return a.text == b.text && a.composition == b.composition && a.leaf == b.leaf && a.attach == b.attach && marksEqual(a.marks, b.marks) && slices.Equal(a.classes, b.classes) &&
		(a.widget == nil) == (b.widget == nil) && (a.widget == nil || a.widget.Key != "" && a.widget.Key == b.widget.Key && a.widget.Side == b.widget.Side)
}

// textOf is the text offset of document offset off: after the widgets
// before a cursor there, before the composition and the other widgets.
func (b *block) textOf(off int) int {
	t := 0
	for _, r := range b.runs {
		switch {
		case r.docLen == 0:
			if r.docAt != off {
				continue
			}
			if !r.before {
				return r.textAt
			}
			t = r.textAt + r.textLen
		case off >= r.docAt+r.docLen:
			t = r.textAt + r.textLen
		case off <= r.docAt || r.atom:
			return r.textAt
		default:
			return r.textAt + off - r.docAt
		}
	}
	return t
}

// docOf is the document offset of text offset t: inside an atom, its nearer
// side.
func (b *block) docOf(t int) int {
	for _, r := range b.runs {
		if t > r.textAt+r.textLen {
			continue
		}
		switch {
		case r.docLen == 0:
			return r.docAt
		case r.atom:
			if t-r.textAt > r.textLen/2 {
				return r.docAt + r.docLen
			}
			return r.docAt
		}
		return r.docAt + t - r.textAt
	}
	return b.nowNode.Content.Size
}

func (v *rv) markStyle(p piece, s *Styles) (core.Style, string) {
	var st core.Style
	var class []string
	name := func(n string) {
		if m, ok := s.Marks[n]; ok {
			st = st.Merge(m)
		}
		if c := v.p.Classes.Marks[n]; c != "" {
			class = append(class, c)
		}
	}
	for _, m := range p.marks {
		name(m.Type.Name)
	}
	if p.leaf != nil {
		name(p.leaf.Type.Name)
	}
	if p.composition {
		st = st.Merge(core.Style{TextDecoration: core.TextDecorationUnderline}).Merge(s.Composition)
		class = append(class, v.p.Classes.Composition)
	}
	class = append(class, p.classes...)
	return st, strings.TrimSpace(strings.Join(class, " "))
}

func (v *rv) spans(b *block) []core.Span {
	b.textRev.Get()
	s := v.looks.Get()
	if len(b.pieces) == 0 {
		// An empty line still has a height and a caret.
		return []core.Span{{Content: "\u200b"}}
	}
	out := make([]core.Span, len(b.pieces))
	for i, p := range b.pieces {
		if w := p.widget; w != nil {
			out[i] = core.Span{Class: w.Class, Attachment: core.Dynamic(func(cx *core.Scope) core.Node { return w.Widget(cx) })}
			continue
		}
		st, class := v.markStyle(p, s)
		if p.attach {
			// The node's own view is a view in the line; its text is what
			// copying takes.
			out[i] = core.Span{Content: p.text, Class: class, Style: st, Attachment: inlineView{v: v, b: b, leaf: p.leaf}}
			continue
		}
		out[i] = core.Span{Content: p.text, Style: st, Class: class}
	}
	return out
}

// inlineView is an inline node's own view in a textblock's line. It compares
// by the leaf, so the view keeps its scope while the node stays the same.
type inlineView struct {
	v    *rv
	b    *block
	leaf *Node
}

// leafAt is the leaf's offset in its textblock's content, -1 when the block
// no longer holds it.
func (w inlineView) leafAt() int {
	at := 0
	for _, c := range w.b.nowNode.Content.Content {
		if c == w.leaf {
			return at
		}
		at += c.NodeSize()
	}
	return -1
}

// pos is the leaf's document position, -1 once the node is gone.
func (w inlineView) pos() int {
	w.b.posSignal(w.v.cx).Get()
	off := w.leafAt()
	if off < 0 {
		return -1
	}
	return w.b.pos + 1 + off
}

// Render implements core.Node.
func (w inlineView) Render(cx *core.Scope) core.Node {
	v := w.v
	f := v.p.NodeViews[w.leaf.Type.Name]
	if f == nil {
		return core.Group{}
	}
	props := NodeProps{
		Node:   func() *Node { return w.leaf },
		Pos:    w.pos,
		Editor: v.s,
		Selected: func() bool {
			v.rev.Get()
			n, ok := v.s.State().Selection.(*NodeSelection)
			return ok && w.pos() >= 0 && n.From() == w.pos()
		},
		SetAttrs: func(a Attrs) {
			if pos := w.pos(); pos >= 0 {
				tr := v.s.State().Tr()
				for k, val := range a {
					tr.SetNodeAttribute(pos, k, val)
				}
				v.s.Dispatch(tr)
			}
		},
	}
	view := core.View{OnPress: func(core.PressEvent) {
		st := v.s.State()
		if pos := w.pos(); pos >= 0 && isNodeSelectable(w.leaf) {
			v.sinkRef.Focus()
			v.s.Dispatch(st.Tr().SetSelection(NodeSelectionAt(st.Doc, pos)))
		}
	}, Children: []core.Node{f(cx, props)}}
	if !core.Untracked(cx, cx.Env().Desktop) {
		view.OnLongPress = func(core.PressEvent) {
			st := v.s.State()
			if pos := w.pos(); pos >= 0 && isNodeSelectable(w.leaf) {
				v.sinkRef.Focus()
				v.s.Dispatch(st.Tr().SetSelection(NodeSelectionAt(st.Doc, pos)))
				v.takeTouchSelection()
			}
		}
	}
	return view
}

func (v *rv) nodeLook(b *block, s *Styles) (core.Style, string) {
	n := b.node.Get()
	st := s.Nodes[n.Type.Name]
	class := []string{v.p.Classes.Nodes[n.Type.Name]}
	keys := make([]string, 0, len(n.Attrs))
	for k := range n.Attrs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		key := n.Type.Name + "[" + k + "=" + attrText(n.Attrs[k]) + "]"
		if m, ok := s.Nodes[key]; ok {
			st = st.Merge(m)
		}
		if c := v.p.Classes.Nodes[key]; c != "" {
			class = append(class, c)
		}
	}
	switch n.AttrStr("textAlign") {
	case "left":
		st = st.Merge(core.Style{TextAlign: core.TextAlignLeft})
	case "center":
		st = st.Merge(core.Style{TextAlign: core.TextAlignCenter})
	case "right":
		st = st.Merge(core.Style{TextAlign: core.TextAlignRight})
	case "justify":
		st = st.Merge(core.Style{TextAlign: core.TextAlignJustify})
	}
	if dc := b.decoClass.Get(); dc != "" {
		class = append(class, dc)
	}
	if v.nodeSelected(b) {
		st = st.Merge(s.SelectedNode)
		class = append(class, v.p.Classes.SelectedNode)
	}
	return st, strings.Join(slices.DeleteFunc(class, func(s string) bool { return s == "" }), " ")
}

func attrText(v any) string {
	switch n := v.(type) {
	case string:
		return n
	case float64:
		return strconv.FormatFloat(n, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(n)
	}
	return ""
}

func (v *rv) nodeSelected(b *block) bool {
	return b.selected.Get()
}

func (v *rv) kidViews(b *block) core.Node {
	return core.Each(b.kids.Get, func(k *block) int { return k.id }, func(cx *core.Scope, k func() *block, _ func() int) core.Node {
		return v.blockView(cx, k())
	})
}

func (v *rv) blockView(cx *core.Scope, b *block) core.Node {
	if f := v.p.NodeViews[b.typ.Name]; f != nil {
		var content core.Node
		if !b.typ.IsLeaf() {
			content = v.innerView(b)
		}
		return core.View{Ref: b.ref, Children: []core.Node{f(cx, NodeProps{Node: b.node.Get, Editor: v.s, Content: content,
			Pos:      func() int { b.posSignal(v.cx).Get(); return b.pos },
			Selected: func() bool { return v.nodeSelected(b) },
			SetAttrs: func(a Attrs) {
				tr := v.s.State().Tr()
				for k, val := range a {
					tr.SetNodeAttribute(b.pos, k, val)
				}
				v.s.Dispatch(tr)
			}})}}
	}
	return v.innerView(b)
}

func (v *rv) innerView(b *block) core.Node {
	look := func() core.Style {
		st, _ := v.nodeLook(b, v.looks.Get())
		return st
	}
	class := func() string {
		_, c := v.nodeLook(b, v.looks.Get())
		return c
	}
	bump := func(core.Bounds) { v.geo.Update(func(i int) int { return i + 1 }) }
	switch {
	case b.typ.IsTextblock():
		return core.Text{Ref: b.ref, SpansFunc: func() []core.Span { return v.spans(b) }, StyleFunc: look, ClassFunc: class,
			// The text itself takes no presses: the content box places the
			// caret by them; its inline views take their own.
			PointerEvents: core.PointerEventsBoxNone,
			OnLayout:      bump, OnTextLayout: func([]core.TextLine) { v.geo.Update(func(i int) int { return i + 1 }) }}
	case tableRole(b.typ) == "table":
		return v.tableView(b, look, class)
	case b.typ.IsAtom():
		return core.View{Ref: b.ref, StyleFunc: look, ClassFunc: class, OnLayout: bump}
	}
	kids := []core.Node{v.kidViews(b)}
	view := core.View{Ref: b.ref, StyleFunc: look, ClassFunc: class, OnLayout: bump, Children: kids}
	if b.parent != nil && b.parent.typ != nil && isListType(b.parent.typ) {
		view.Style = core.Style{Position: core.Relative}
		view.Children = append(kids, v.marker(b))
	}
	return view
}

// marker is a list item's, placed in the indent before it: it is not in the
// document and takes no positions, but for a task item's box.
func (v *rv) marker(b *block) core.Node {
	list := b.parent
	place := core.Style{Position: core.Absolute, Top: core.Pt(0), Left: core.Pt(-24), Width: core.Pt(20)}
	if b.typ.Name == "taskItem" || list.typ.Spec.Extra["list"] == true {
		return core.View{Role: core.RoleCheckbox, NoFocus: true, Class: v.p.Classes.TaskCheckbox,
			Selected:  func() bool { c, _ := b.node.Get().Attrs["checked"].(bool); return c },
			StyleFunc: func() core.Style { return place.Merge(v.looks.Get().TaskCheckbox) },
			OnPress: func(core.PressEvent) {
				if !v.s.Editable() {
					return
				}
				c, _ := b.nowNode.Attrs["checked"].(bool)
				v.s.Dispatch(v.s.State().Tr().SetNodeAttribute(b.pos, "checked", !c))
			}}
	}
	return core.Text{Class: v.p.Classes.ListMarker, PointerEvents: core.PointerEventsNone,
		StyleFunc: func() core.Style {
			return place.Merge(core.Style{TextAlign: core.TextAlignRight}).Merge(v.looks.Get().ListMarker)
		},
		ContentFunc: func() string {
			if list.typ.Spec.Extra["listMarker"] == "ordered" {
				start := max(int(list.node.Get().AttrNum("start")), 1)
				return strconv.Itoa(start+b.listIndex.Get()) + "."
			}
			depth := 0
			for p := list.parent; p != nil; p = p.parent {
				if p.typ.Spec.Extra["listMarker"] == "bullet" {
					depth++
				}
			}
			return []string{"•", "◦", "▪"}[depth%3]
		}}
}

func (v *rv) contentBox() core.Node {
	desktop := core.Untracked(v.cx, v.cx.Env().Desktop)
	box := core.View{Ref: v.content, TestID: "rich-editor-content", Class: v.p.Classes.Content, NoFocus: true,
		StyleFunc: func() core.Style {
			return core.Style{Position: core.Relative, MinHeight: core.Pt(v.viewport.Get().Height), Cursor: core.CursorText}.Merge(v.looks.Get().Content)
		},
		OnLayout: func(core.Bounds) { v.geo.Update(func(i int) int { return i + 1 }) },
	}
	if desktop {
		box.OnPressDown = func(e core.PressEvent) { v.pressDown(e.Position, e.Clicks, e.Modifiers) }
		box.Responder = &core.Responder{Claims: []core.TouchClaim{{OnMove: true}},
			OnMove:      func(e core.ResponderEvent) { v.dragMove(e.Position) },
			OnRelease:   func(core.ResponderEvent) { v.dragEnd() },
			OnTerminate: func(core.ResponderEvent) { v.dragEnd() }}
	} else {
		box.OnPressDown = func(core.PressEvent) { v.touchDown() }
		box.OnPressUp = func(core.PressEvent) { v.touchUp() }
		box.OnPress = func(e core.PressEvent) { v.tap(e.Position, e.PagePosition, e.Modifiers, e.Clicks) }
		box.OnLongPress = func(e core.PressEvent) { v.longPress(e.Position, e.PagePosition) }
		box.Responder = &core.Responder{
			Claims:      []core.TouchClaim{{OnMove: true, Ask: func(e core.ResponderEvent) bool { return v.sweepArmed(e.PagePosition) }}},
			OnGrant:     func(e core.ResponderEvent) { v.beginSweep(); v.sweepTo(e.PagePosition) },
			OnMove:      func(e core.ResponderEvent) { v.sweepTo(e.PagePosition) },
			OnRelease:   func(core.ResponderEvent) { v.endSweep() },
			OnTerminate: func(core.ResponderEvent) { v.endSweep() },
		}
	}
	box.Children = []core.Node{v.selectionLayer(), v.kidViews(v.root), v.placeholder(), v.caret(), v.gapCursor(), v.dropCursor(), v.tableControls(), v.handles()}
	return box
}

func (v *rv) placeholder() core.Node {
	if v.p.Placeholder == "" {
		return core.Group{}
	}
	empty := func() bool {
		v.rev.Get()
		d := v.s.State().Doc
		return d.ChildCount() == 1 && d.FirstChild().IsTextblock() && d.FirstChild().Content.Size == 0 && v.composing.Get() == ""
	}
	return core.Show{When: empty, Then: func(cx *core.Scope) core.Node {
		return core.Text{Content: v.p.Placeholder, Class: v.p.Classes.Placeholder, PointerEvents: core.PointerEventsNone,
			StyleFunc: func() core.Style {
				v.geo.Get()
				st := core.Style{Position: core.Absolute}
				if len(v.textblocks) > 0 {
					if b, ok := v.boxOf(v.textblocks[0]); ok {
						st.Left, st.Top = core.Pt(core.Points(b.X)), core.Pt(core.Points(b.Y))
					}
				}
				return st.Merge(v.looks.Get().Placeholder)
			}}
	}}
}

func (v *rv) caret() core.Node {
	shown := func() bool {
		v.rev.Get()
		t, ok := v.s.State().Selection.(*TextSelection)
		return ok && t.Empty() && v.focused.Get() && v.s.Editable()
	}
	return core.Show{When: shown, Then: func(cx *core.Scope) core.Node {
		return core.View{Class: v.p.Classes.Caret, TestID: "rich-editor-caret", PointerEvents: core.PointerEventsNone,
			StyleFunc: func() core.Style {
				v.rev.Get()
				v.geo.Get()
				v.composing.Get()
				r, _ := v.CoordsAtPos(v.s.State().Selection.Head())
				return core.Style{Position: core.Absolute, Left: core.Pt(core.Points(r.X)), Top: core.Pt(core.Points(r.Y)),
					Width: core.Pt(2), Height: core.Pt(core.Points(r.Height))}.Merge(v.looks.Get().Caret)
			}}
	}}
}

// gapCursor is a line on the block after the gap, or under the one before.
func (v *rv) gapCursor() core.Node {
	shown := func() bool {
		v.rev.Get()
		_, ok := v.s.State().Selection.(*GapCursor)
		return ok && v.focused.Get() && v.s.Editable()
	}
	return core.Show{When: shown, Then: func(cx *core.Scope) core.Node {
		return core.View{Class: v.p.Classes.GapCursor, TestID: "rich-editor-gap-cursor", PointerEvents: core.PointerEventsNone,
			StyleFunc: func() core.Style {
				v.rev.Get()
				v.geo.Get()
				r, _ := v.gapBox(v.s.State().Selection.Head())
				return core.Style{Position: core.Absolute, Left: core.Pt(core.Points(r.X)), Top: core.Pt(core.Points(r.Y) - 1),
					Width: core.Pt(20), Height: core.Pt(2)}.Merge(v.looks.Get().GapCursor)
			}}
	}}
}

func (v *rv) selectionLayer() core.Node {
	rects := core.NewMemoFunc(v.cx, func() []Rect2 {
		v.rev.Get()
		v.geo.Get()
		return v.selectionRects()
	}, slices.Equal[[]Rect2])
	return core.Each(func() []int {
		out := make([]int, len(rects.Get()))
		for i := range out {
			out[i] = i
		}
		return out
	}, func(i int) int { return i }, func(cx *core.Scope, i func() int, _ func() int) core.Node {
		return core.View{Class: v.p.Classes.Selection, TestID: "rich-editor-selection", PointerEvents: core.PointerEventsNone,
			StyleFunc: func() core.Style {
				r := Rect2{}
				if all := rects.Get(); i() < len(all) {
					r = all[i()]
				}
				return core.Style{Position: core.Absolute, Left: core.Pt(core.Points(r.X)), Top: core.Pt(core.Points(r.Y)),
					Width: core.Pt(core.Points(r.Width)), Height: core.Pt(core.Points(r.Height))}.Merge(v.looks.Get().Selection)
			}}
	})
}

func (v *rv) bubbleMenu() core.Node {
	if v.p.BubbleMenu == nil {
		return core.Group{}
	}
	shown := core.NewMemo(v.cx, func() bool { return v.p.BubbleMenu() != nil })
	return core.Show{When: shown.Get, Then: func(cx *core.Scope) core.Node {
		placement := v.p.BubbleMenuPlacement
		return core.Overlay{Placement: placement, Offset: v.p.BubbleMenuOffset,
			AnchorBounds: func() core.Bounds {
				v.rev.Get()
				v.geo.Get()
				r, ok := v.SelectionRect()
				origin, have := v.content.Bounds()
				if !ok || !have {
					return core.Bounds{}
				}
				return core.Bounds{Origin: core.Point{X: origin.Origin.X + core.Points(r.X), Y: origin.Origin.Y + core.Points(r.Y)},
					Size: core.Size{Width: core.Points(r.Width), Height: core.Points(r.Height)}}
			},
			Children: []core.Node{core.Dynamic(func(*core.Scope) core.Node { return v.p.BubbleMenu() })}}
	}}
}
