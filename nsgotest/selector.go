package nsgotest

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

// selector is a parsed selector: its parts in order, each looking inside
// what the one before matched.
type selector struct {
	parts  []part
	source string
}

// part is one matcher of a selector and the match it keeps.
type part struct {
	kind string // id, label, text, role, view or "" for a bare one
	text textMatch
	role string
	// named is set when a role part names its view.
	named bool
	view  driver.NodeID
	nth   int // -1 keeps every match
}

// textMatch is the text a matcher wants: a substring (text:), the whole
// text, spaces around it aside (label:, bare, a quoted text:), or a
// regular expression's match.
type textMatch struct {
	want  string
	whole bool
	re    *regexp.Regexp
	// quoted is set for a text in quotes, which is whole wherever it is
	// read.
	quoted bool
}

// within reports whether s, the texts in a view, hold the text: as a
// substring unless it is quoted or a regular expression.
func (m textMatch) within(s string) bool {
	if m.re == nil && !m.quoted {
		return strings.Contains(s, m.want)
	}
	return m.matches(s)
}

func (m textMatch) matches(s string) bool {
	switch {
	case m.re != nil:
		return m.re.MatchString(s)
	case m.whole:
		return strings.TrimSpace(s) == m.want
	}
	return strings.Contains(s, m.want)
}

// parseText reads a matcher's text: /pattern/flags is a regular
// expression, with JavaScript's i, m and s flags, and "text" in quotes
// the whole text, as Playwright's text="..." is; anything else is
// literal.
func parseText(s string, whole bool, source string) (textMatch, error) {
	if len(s) >= 2 && strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) {
		return textMatch{want: strings.TrimSpace(s[1 : len(s)-1]), whole: true, quoted: true}, nil
	}
	if rest, ok := strings.CutPrefix(s, "/"); ok {
		if pattern, flags, ok := strings.CutLast(rest, "/"); ok {
			var inline strings.Builder
			for _, f := range flags {
				switch f {
				case 'i', 'm', 's':
					inline.WriteString(string(f))
				case 'u', 'g', 'y', 'd':
				default:
					return textMatch{}, fmt.Errorf("%q: %q is not a regular expression flag", source, f)
				}
			}
			if inline.String() != "" {
				pattern = "(?" + inline.String() + ")" + pattern
			}
			re, err := regexp.Compile(pattern)
			if err != nil {
				return textMatch{}, fmt.Errorf("%q: %v", source, err)
			}
			return textMatch{re: re}, nil
		}
	}
	if whole {
		s = strings.TrimSpace(s)
	}
	return textMatch{want: s, whole: whole}, nil
}

func parseSelector(s string) (*selector, error) {
	sel := &selector{source: s}
	for piece := range strings.SplitSeq(s, " >> ") {
		piece = strings.TrimSpace(piece)
		if n, ok := strings.CutPrefix(piece, "nth="); ok {
			at, err := strconv.Atoi(n)
			if err != nil || at < 0 {
				return nil, fmt.Errorf("%q: %q is not an index", s, piece)
			}
			if len(sel.parts) == 0 {
				return nil, fmt.Errorf("%q: nth= follows what it picks from", s)
			}
			sel.parts[len(sel.parts)-1].nth = at
			continue
		}
		p := part{nth: -1}
		kind, arg, qualified := strings.Cut(piece, ":")
		if !qualified {
			kind = ""
		}
		var err error
		switch kind {
		case "id":
			p.kind, p.text = kind, textMatch{want: arg, whole: true}
		case "label":
			p.kind = kind
			p.text, err = parseText(arg, true, s)
		case "text":
			p.kind = kind
			p.text, err = parseText(arg, false, s)
		case "hint":
			p.kind = kind
			p.text, err = parseText(arg, true, s)
		case "value":
			p.kind = kind
			p.text, err = parseText(arg, true, s)
		case "live":
			p.kind = kind
			p.text = textMatch{want: strings.TrimSpace(arg), whole: true}
		case "state":
			p.kind = kind
			p.text = textMatch{want: strings.TrimSpace(arg), whole: true}
		case "role":
			p.kind = kind
			role, name, named := strings.Cut(arg, " ")
			p.role, p.named = role, named
			if named {
				p.text, err = parseText(name, true, s)
			}
		case "view":
			p.kind = kind
			id, perr := strconv.ParseUint(arg, 10, 32)
			if perr != nil {
				return nil, fmt.Errorf("%q: %q is not a view id", s, arg)
			}
			p.view = driver.NodeID(id)
		default:
			p.text = textMatch{want: piece, whole: true}
		}
		if err != nil {
			return nil, err
		}
		sel.parts = append(sel.parts, p)
	}
	if len(sel.parts) == 0 {
		return nil, fmt.Errorf("%q: an empty selector", s)
	}
	return sel, nil
}

// clip is the area a view's parent lets show, in surface points; all
// lets everything show.
type clip struct {
	all  bool
	area driver.Bounds
}

func (c clip) shows(b driver.Bounds) bool {
	if c.all {
		return true
	}
	return b.Origin.X < c.area.Origin.X+c.area.Size.Width && c.area.Origin.X < b.Origin.X+b.Size.Width &&
		b.Origin.Y < c.area.Origin.Y+c.area.Size.Height && c.area.Origin.Y < b.Origin.Y+b.Size.Height
}

func (c clip) within(b driver.Bounds) clip {
	if c.all {
		return clip{area: b}
	}
	x0, y0 := max(c.area.Origin.X, b.Origin.X), max(c.area.Origin.Y, b.Origin.Y)
	x1 := min(c.area.Origin.X+c.area.Size.Width, b.Origin.X+b.Size.Width)
	y1 := min(c.area.Origin.Y+c.area.Size.Height, b.Origin.Y+b.Size.Height)
	return clip{area: driver.Bounds{Origin: driver.Point{X: x0, Y: y0},
		Size: driver.Size{Width: max(x1-x0, 0), Height: max(y1-y0, 0)}}}
}

// shown returns the views a user sees, in tree order, as Playwright
// decides visibility: those with an area that nothing around them hides
// or clips away (Style.Clip, a scroll view the user cannot scroll, the
// window). A scroll view the user can scroll shows all of its content
// after its start, which scrolling brings in; a modal shows over the
// window wherever it is in the tree. Header views and the bar above the
// keyboard show where the platform puts them. Opacity and transforms do
// not hide.
func (a *App) shown() []*View { return a.shownWith(false) }

// shownWith is shown, with images and native components of no size where they would show when unsized: an image that sizes itself as it loads, and a component the platform sizes, which has no size headless.
func (a *App) shownWith(unsized bool) []*View {
	var out []*View
	window := clip{area: driver.Bounds{Size: a.size}}
	if r := a.views[a.rootID]; r != nil && r.Frame.Size.Width > 0 {
		// The surface the platform gives, which a phone fixes.
		window.area.Size = r.Frame.Size
	}
	var visit func(v *View, origin driver.Point, scale driver.Points, c clip, placed bool)
	visit = func(v *View, origin driver.Point, scale driver.Points, c clip, placed bool) {
		if v.Style.Hidden {
			return
		}
		if v.Kind == KindModal {
			origin, scale, c, placed = driver.Point{}, 1, window, true
		}
		b := v.Frame
		b.Origin.X = b.Origin.X*scale + origin.X
		b.Origin.Y = b.Origin.Y*scale + origin.Y
		b.Size.Width *= scale
		b.Size.Height *= scale
		if placed || b.Size.Width > 0 && b.Size.Height > 0 && c.shows(b) {
			out = append(out, v)
		} else if unsized && (v.Kind == KindImage || v.Kind == KindNative) && c.shows(driver.Bounds{Origin: b.Origin, Size: driver.Size{Width: max(b.Size.Width, 1), Height: max(b.Size.Height, 1)}}) {
			out = append(out, v)
		}
		inner := c
		content := b.Origin
		childScale := scale
		switch {
		case v.Kind == KindScroll:
			content.X -= v.Offset.X * scale
			content.Y -= v.Offset.Y * scale
			childScale *= v.contentScale()
			switch {
			case v.Scroll.Behavior.NoScroll:
				inner = c.within(b)
			case c.shows(b) || placed:
				// Any content scrolls into view, but nothing before its
				// start along its axis, where lists park unused cells.
				const far = 1e9
				area := driver.Bounds{Origin: driver.Point{X: -far, Y: content.Y}, Size: driver.Size{Width: 2 * far, Height: 2 * far}}
				if v.Scroll.Horizontal {
					area.Origin = driver.Point{X: content.X, Y: -far}
				}
				inner = clip{area: area}
			default:
				inner = clip{area: driver.Bounds{}}
			}
		case v.Style.Clip && v.ID != a.rootID:
			inner = c.within(b)
		}
		for _, k := range v.Children {
			visit(k, content, childScale, inner, false)
		}
	}
	if r := a.views[a.rootID]; r != nil {
		visit(r, driver.Point{}, 1, window, false)
	}
	// The views the platform places itself: the header views of the
	// screens shown and the bar above the keyboard of the focused field.
	shownSet := map[*View]bool{}
	for _, v := range out {
		shownSet[v] = true
	}
	for _, v := range append([]*View(nil), out...) {
		var extra []driver.NodeID
		if !v.Screen.Equal(ScreenConfig{}) && !v.Screen.HeaderHidden {
			extra = append(extra, v.Screen.Left, v.Screen.Right, v.Screen.TitleView)
			if v.searchField != nil {
				out = append(out, v.searchField)
				if v.searchCancel != nil && (v.searchField.Focused || v.searchField.Text != "") {
					out = append(out, v.searchCancel)
				}
				out = append(out, v.searchScopes...)
			}
		}
		if v.Focused && v.Kind == KindInput {
			extra = append(extra, v.Input.Accessory)
		}
		for _, id := range extra {
			if r := a.views[id]; id != 0 && r != nil && r.Parent == nil && !shownSet[r] {
				visit(r, driver.Point{}, 1, clip{all: true}, true)
			}
		}
	}
	return out
}

// byLayer returns the views shown in the order a user's eyes find them:
// the topmost modal's first, then the rest in tree order.
func (a *App) byLayer() []*View { return a.byLayerWith(false) }

func (a *App) byLayerWith(unsized bool) []*View {
	views := a.shownWith(unsized)
	var top *View
	for _, v := range views {
		if v.Kind == KindModal {
			top = v
		}
	}
	if top == nil {
		return views
	}
	first := make([]*View, 0, len(views))
	var rest []*View
	for _, v := range views {
		if v.within(top) {
			first = append(first, v)
		} else {
			rest = append(rest, v)
		}
	}
	return append(first, rest...)
}

// resolve returns the views shown that sel matches, by layer, each part
// looking inside what the one before matched.
func (a *App) resolve(sel *selector) []*View { return a.resolveWith(sel, false) }

// resolveWith is resolve, with unsized images when unsized.
func (a *App) resolveWith(sel *selector, unsized bool) []*View {
	if a.offscreen {
		var shown []*View
		for _, v := range a.mounted() {
			hidden := false
			for p := v; p != nil && !hidden; p = p.Parent {
				hidden = p.Style.Hidden
			}
			if !hidden {
				shown = append(shown, v)
			}
		}
		return a.resolveIn(sel, shown)
	}
	return a.resolveIn(sel, a.byLayerWith(unsized))
}

// mounted returns every view mounted, shown or not, in tree order: the
// root's tree, then the trees the platform places itself.
func (a *App) mounted() []*View {
	var out []*View
	seen := map[*View]bool{}
	var visit func(v *View)
	visit = func(v *View) {
		if seen[v] {
			return
		}
		seen[v] = true
		out = append(out, v)
		for _, k := range v.Children {
			visit(k)
		}
	}
	if r := a.views[a.rootID]; r != nil {
		visit(r)
	}
	// The roots the platform places: header views and the keyboard's
	// bar; an element taken out of the tree is no root.
	var loose []*View
	for _, v := range a.views {
		ids := []driver.NodeID{v.Screen.Left, v.Screen.Right, v.Screen.TitleView, v.Screen.Header, v.Input.Accessory}
		if v.PictureInPicture.Size != (driver.Size{}) {
			ids = append(ids, v.ID)
		}
		for _, id := range ids {
			if r := a.views[id]; id != 0 && r != nil && r.Parent == nil && !seen[r] && !slices.Contains(loose, r) {
				loose = append(loose, r)
			}
		}
	}
	slices.SortFunc(loose, func(x, y *View) int { return int(x.ID) - int(y.ID) })
	for _, v := range loose {
		visit(v)
	}
	for _, v := range append([]*View(nil), out...) {
		if v.searchField != nil {
			out = append(out, v.searchField)
			if v.searchCancel != nil {
				out = append(out, v.searchCancel)
			}
			out = append(out, v.searchScopes...)
		}
	}
	return out
}

// resolveIn returns the views of layers sel matches, each part looking
// inside what the one before matched.
func (a *App) resolveIn(sel *selector, layers []*View) []*View {
	var scope []*View
	for i, p := range sel.parts {
		var found []*View
		inside := func(v *View) bool {
			if i == 0 {
				return true
			}
			for _, s := range scope {
				if v != s && v.within(s) {
					return true
				}
			}
			return false
		}
		match := func(test func(*View) bool) {
			for _, v := range layers {
				if inside(v) && test(v) {
					found = append(found, v)
				}
			}
		}
		switch p.kind {
		case "id":
			match(func(v *View) bool { return v.matchesID(p.text.want) })
		case "label":
			match(func(v *View) bool { return v.Props.Label != "" && p.text.matches(v.Props.Label) })
		case "text":
			match(func(v *View) bool { return v.showsText(p.text) })
		case "hint":
			match(func(v *View) bool { return v.Props.Hint != "" && p.text.matches(v.Props.Hint) })
		case "value":
			match(func(v *View) bool { return v.matchesValue(p.text) })
		case "live":
			match(func(v *View) bool { return v.matchesLive(p.text.want) })
		case "state":
			match(func(v *View) bool { return v.matchesState(p.text.want) })
		case "role":
			match(func(v *View) bool {
				return v.Props.Role != driver.RoleNone && roleName(v.Props.Role) == p.role &&
					(!p.named || p.text.matches(v.Props.Label) || p.text.within(v.textWithin()))
			})
		case "view":
			match(func(v *View) bool { return v.ID == p.view })
		default:
			match(func(v *View) bool { return v.matchesID(p.text.want) })
			if len(found) == 0 {
				match(func(v *View) bool { return v.Props.Label != "" && p.text.matches(v.Props.Label) })
			}
			if len(found) == 0 {
				match(func(v *View) bool { return v.showsText(p.text) })
			}
		}
		if p.nth >= 0 {
			if p.nth < len(found) {
				found = found[p.nth : p.nth+1]
			} else {
				found = nil
			}
		}
		scope = found
	}
	return scope
}

func (v *View) matchesID(want string) bool {
	if want == "" {
		return false
	}
	return v.Props.TestID == want || v.Node != nil && v.Node.ID == want
}

func (v *View) matchesValue(m textMatch) bool {
	if v.Props.Value.Text != "" && m.matches(v.Props.Value.Text) {
		return true
	}
	if v.Props.Value.IsRange() && !v.Props.Value.NoNow {
		return m.matches(strconv.FormatFloat(float64(v.Props.Value.Now), 'g', -1, 32))
	}
	return false
}

func (v *View) matchesLive(want string) bool {
	switch want {
	case "polite":
		return v.Props.LiveRegion == driver.LiveRegionPolite
	case "assertive":
		return v.Props.LiveRegion == driver.LiveRegionAssertive
	case "none", "off":
		return v.Props.LiveRegion == driver.LiveRegionNone
	}
	return false
}

func (v *View) matchesState(want string) bool {
	switch want {
	case "disabled":
		return v.Props.Disabled
	case "enabled":
		return !v.Props.Disabled
	case "selected":
		return v.Props.Selected
	case "unselected":
		return !v.Props.Selected
	case "expanded":
		return v.Props.Expandable && v.Props.Expanded
	case "collapsed":
		return v.Props.Expandable && !v.Props.Expanded
	case "checked":
		return v.Props.Checked && !v.Props.Indeterminate
	case "mixed":
		return v.Props.Indeterminate
	case "unchecked":
		if v.Node != nil {
			return v.Node.IsCheckable() && !v.Props.Checked && !v.Props.Indeterminate
		}
		switch v.Props.Role {
		case driver.RoleCheckbox, driver.RoleSwitch, driver.RoleRadio, driver.RoleMenuItemCheckbox, driver.RoleMenuItemRadio:
			return !v.Props.Checked && !v.Props.Indeterminate
		}
		return false
	case "busy":
		return v.Props.Busy
	}
	return false
}

// showsText reports whether v reads text: a text view's text, a canvas
// node's label, an input's text or, while it is empty, its placeholder.
func (v *View) showsText(m textMatch) bool {
	switch {
	case v.Node != nil:
		return m.matches(v.Node.Label)
	case v.Kind == KindText:
		return m.matches(driver.VisibleText(v.Text, v.Spans)) || v.spanAt(m) >= 0
	case v.Kind == KindInput:
		return v.Text != "" && m.matches(v.Text) || v.Text == "" && v.Input.Placeholder != "" && m.matches(v.Input.Placeholder)
	}
	return false
}

// spanAt returns the start of the first of text view v's spans that
// reads what a whole or regular expression's m wants, or -1.
func (v *View) spanAt(m textMatch) int {
	if m.re == nil && !m.whole {
		return -1
	}
	for _, sp := range v.Spans {
		if !sp.Hidden && sp.Start >= 0 && sp.Start < sp.End && sp.End <= len(v.Text) && m.matches(v.Text[sp.Start:sp.End]) {
			return sp.Start
		}
	}
	return -1
}

func (v *View) textWithin() string {
	var b strings.Builder
	var walk func(*View)
	walk = func(v *View) {
		if v.Kind == KindText {
			if b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(strings.TrimSpace(driver.VisibleText(v.Text, v.Spans)))
		}
		for _, c := range v.Children {
			walk(c)
		}
	}
	walk(v)
	return b.String()
}

func roleName(r driver.Role) string { return driver.RoleName(r) }

// disabled reports whether v, or a view around it up to until (the root
// when nil), takes no input.
func (v *View) disabled(until *View) bool {
	for p := v; p != nil; p = p.Parent {
		if p.Props.Disabled || p.Kind == KindInput && p.Input.Disabled {
			return true
		}
		if p == until {
			return false
		}
	}
	return false
}

// upTo returns v or its nearest ancestor that ok accepts.
func (v *View) upTo(ok func(*View) bool) *View {
	for p := v; p != nil; p = p.Parent {
		if ok(p) {
			return p
		}
	}
	return nil
}

// downTo returns v or the first view inside it, in tree order, that ok
// accepts.
func (v *View) downTo(ok func(*View) bool) *View {
	if ok(v) {
		return v
	}
	for _, c := range v.Children {
		if c.Style.Hidden {
			continue
		}
		if f := c.downTo(ok); f != nil {
			return f
		}
	}
	return nil
}

// pick resolves selector to the one view its matches lead to through
// target (several matches leading to one view are one), failing the test
// when none or several do; what names the view in the message, and a
// target that reports disabled fails as well.
func (a *App) pick(selector, what string, target func(*View) (*View, bool)) *View {
	a.t.Helper()
	sel, err := parseSelector(selector)
	if err != nil {
		a.t.Fatalf("nsgotest: %v", err)
	}
	var out []*View
	off := 0
	for _, v := range a.resolve(sel) {
		t, ok := target(v)
		switch {
		case t == nil:
		case !ok:
			off++
		case !containsView(out, t):
			out = append(out, t)
		}
	}
	switch {
	case len(out) == 1:
		return out[0]
	case len(out) > 1:
		a.t.Fatalf("nsgotest: %q matches %d %ss: say which (%q), or look inside a view around it (\"id:list >> %s\")\n%s",
			selector, len(out), what, selector+" >> nth=0", selector, a.Dump())
	case off > 0:
		a.t.Fatalf("nsgotest: %q is disabled: a %s that takes no input\n%s", selector, what, a.Dump())
	default:
		a.t.Fatalf("nsgotest: no %s matches %q\n%s", what, selector, a.Dump())
	}
	return nil
}

func containsView(vs []*View, v *View) bool {
	return slices.Contains(vs, v)
}
