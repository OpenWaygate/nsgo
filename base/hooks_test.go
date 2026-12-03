package base

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/internal/testhost"
	"github.com/nsgo-dev/nsgo/nsgotest"
)

// hooked are base's components with a root view, each of which embeds
// Hooks.
var hooked = []core.Node{
	Accordion{}, AccordionItem{}, AccordionHeader{}, AccordionTrigger{}, AccordionPanel{},
	Avatar{}, AvatarGroup{}, Button{}, Calendar{}, CalendarControl{Kind: CalendarNext}, CalendarHeading{}, CalendarGrid{}, CalendarHeaderCell{}, CalendarCell{},
	Carousel{}, CarouselItem{}, CarouselPrevious{}, CarouselNext{}, CarouselPagination{}, CarouselPaginationItem{},
	Checkbox{}, Collapsible{}, CollapsibleTrigger{}, CollapsiblePanel{}, ColorArea{}, ColorChannels{}, ColorEyeDropper{}, ColorPicker{}, ColorSlider{}, ColorSwatch{},
	Combobox{Items: func() []SelectItem { return nil }}, Command{Items: func() []CommandItem { return nil }}, ContextMenu{}, DatePicker{}, EmojiPicker{}, HoverCard{}, Link{}, List{},
	Menu{}, MenuItem{}, MenuSeparator{}, NumberInput{}, OtpInput{}, Pagination{Page: func() int { return 1 }, TotalPages: func() int { return 3 }}, Popover{}, Progress{},
	AvatarFallback{}, PaginationControl{Page: 2}, ProgressTrack{}, ProgressIndicator{}, ScrollbarThumb{}, ResizablePanel{}, ResizableHandle{},
	Radio{}, RadioGroup{}, Rating{}, ResizablePanelGroup{}, ResizeHandle{}, Scrollbar{}, Select{Items: func() []SelectItem { return nil }}, Slider{}, Submenu{}, Switch{},
	Table{}, TableHeader{}, TableBody{}, TableFooter{}, TableRow{}, TableHead{}, TableCell{}, TableCaption{},
	Tab{}, Tabs{}, TimeField{}, TimeFieldSegments{}, TimeFieldSegment{}, DateField{},
	DatePickerInput{}, DatePickerTrigger{}, DatePickerClear{}, DatePickerPreset{}, Toggle{}, ToggleGroup{}, Toolbar{}, ToolbarGroup{}, ToolbarSeparator{}, Tooltip{}, Tree{Items: func() []TreeItem { return nil }},
}

// partOf puts each part checked in hooked inside the component it is a
// part of.
var partOf = map[string]func(core.Node) core.Node{
	"AvatarFallback":  func(n core.Node) core.Node { return Avatar{Parts: true, Children: []core.Node{n}} },
	"CalendarControl": func(n core.Node) core.Node { return Calendar{Parts: true, Children: []core.Node{n}} },
	"CalendarHeading": func(n core.Node) core.Node { return Calendar{Parts: true, Children: []core.Node{n}} },
	"CalendarGrid":    func(n core.Node) core.Node { return Calendar{Parts: true, Children: []core.Node{n}} },
	"CalendarHeaderCell": func(n core.Node) core.Node {
		return Calendar{Parts: true, Children: []core.Node{CalendarGrid{HeaderCell: func(w time.Weekday) core.Node {
			if w == time.Monday {
				return n
			}
			return CalendarHeaderCell{}
		}}}}
	},
	// The calendar's Tab stop is today's cell.
	"CalendarCell": func(n core.Node) core.Node {
		today := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
		return Calendar{Parts: true, Today: today, DefaultMonth: today, Children: []core.Node{CalendarGrid{Cell: func(day func() CalendarDayState) core.Node {
			if day().Date == today {
				return n
			}
			return CalendarCell{}
		}}}}
	},
	"PaginationControl": func(n core.Node) core.Node {
		return Pagination{Parts: true, Page: func() int { return 1 }, TotalPages: func() int { return 3 }, Children: []core.Node{n}}
	},
	"TimeFieldSegments": func(n core.Node) core.Node { return TimeField{Parts: true, Children: []core.Node{n}} },
	"TimeFieldSegment": func(n core.Node) core.Node {
		first := true
		return TimeField{Parts: true, Children: []core.Node{TimeFieldSegments{Segment: func(func() TimeFieldSegmentEntry) core.Node {
			if first {
				first = false
				return n
			}
			return TimeFieldSegment{}
		}}}}
	},
	"DatePickerInput":   func(n core.Node) core.Node { return DatePicker{Parts: true, Children: []core.Node{n}} },
	"DatePickerTrigger": func(n core.Node) core.Node { return DatePicker{Parts: true, Children: []core.Node{n}} },
	"DatePickerClear": func(n core.Node) core.Node {
		return DatePicker{Parts: true, DefaultValue: DateValue{Start: time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)}, Children: []core.Node{n}}
	},
	"DatePickerPreset": func(n core.Node) core.Node {
		return DatePicker{Parts: true, DefaultOpen: true, Children: []core.Node{DatePickerContent{Children: []core.Node{n}}}}
	},
	"ProgressTrack":     func(n core.Node) core.Node { return Progress{Parts: true, Children: []core.Node{n}} },
	"ProgressIndicator": func(n core.Node) core.Node { return Progress{Parts: true, Children: []core.Node{n}} },
	"ScrollbarThumb":    func(n core.Node) core.Node { return Scrollbar{Parts: true, Children: []core.Node{n}} },
	"ResizablePanel": func(n core.Node) core.Node {
		return ResizablePanelGroup{Style: core.Style{Width: core.Pt(400), Height: core.Pt(40)}, Children: []core.Node{n}}
	},
	"ResizableHandle": func(n core.Node) core.Node {
		return ResizablePanelGroup{Style: core.Style{Width: core.Pt(400), Height: core.Pt(40)}, Children: []core.Node{ResizablePanel{}, n, ResizablePanel{}}}
	},
}

// TestComponentsTakeHooks checks that each component's root view, the
// one with its TestID, takes its Ref and Hooks.
func TestComponentsTakeHooks(t *testing.T) {
	stops := map[string]bool{}
	for _, c := range hooked {
		v := reflect.New(reflect.TypeOf(c)).Elem()
		v.Set(reflect.ValueOf(c))
		name := v.Type().Name()
		t.Run(name, func(t *testing.T) {
			ref := new(core.Ref)
			var focused, blurred, keyed bool
			v.FieldByName("Hooks").Set(reflect.ValueOf(Hooks{
				ClassFunc:  func() string { return "data-hooked:opacity-50" },
				PartStates: func() core.PartStates { return core.PartStates{Data: []string{"hooked"}} },
				OnFocus:    func() { focused = true },
				OnBlur:     func() { blurred = true },
				OnKeyDown:  func(core.KeyEvent) bool { keyed = true; return false },
			}))
			refField := v.FieldByName("ViewRef")
			if !refField.IsValid() {
				refField = v.FieldByName("Ref")
			}
			refField.Set(reflect.ValueOf(ref))
			v.FieldByName("TestID").SetString("hooked")
			// Sized, as the host focuses only what it shows.
			if f := v.FieldByName("Style"); f.IsValid() && f.Type() == reflect.TypeFor[core.Style]() {
				f.Set(reflect.ValueOf(core.Style{Width: core.Pt(40), Height: core.Pt(20)}))
			}
			node := v.Interface().(core.Node)
			if wrap := partOf[name]; wrap != nil {
				node = wrap(node)
			}
			app := nsgotest.Start(t, func(*core.Scope) core.Node {
				return core.View{Children: []core.Node{node,
					core.View{TestID: "after", Focusable: func() bool { return true }, Style: core.Style{Width: core.Pt(10), Height: core.Pt(10)}}}}
			}, nsgotest.Environment(core.Environment{OS: core.OSMacOS}))
			root := app.FindMounted("id:hooked")
			if root.Style.Opacity != 0.5 {
				t.Errorf("the root's opacity is %v, not the hooked class's in the hooked state", root.Style.Opacity)
			}
			if _, ok := ref.Bounds(); !ok {
				t.Error("the ref is not on a mounted view")
			}
			// A root that is a keyboard stop is the first; Tab leaves it
			// for the stop after it, through any inside it.
			app.Key("Tab")
			if !root.Focused {
				if focused {
					t.Error("OnFocus ran while the root is not focused")
				}
				return
			}
			app.Key("x")
			for range 20 {
				if app.FindMounted("id:after").Focused {
					break
				}
				app.Key("Tab")
			}
			if !focused || !keyed || !blurred {
				t.Errorf("focus %v, key %v, blur %v reached the hooks", focused, keyed, blurred)
			}
			stops[name] = true
		})
	}
	// Those whose root is a keyboard stop heard their focus, key and blur.
	for _, name := range []string{"AccordionTrigger", "Button", "CalendarCell", "CalendarControl", "Carousel", "Checkbox", "CollapsibleTrigger", "DatePicker", "DatePickerInput", "DatePickerTrigger", "Link", "Menu", "MenuItem",
		"PaginationControl", "Popover", "Radio", "Rating", "Select", "Submenu", "Switch", "Tab", "Toggle", "Tree"} {
		if !stops[name] {
			t.Errorf("%s's root took no focus", name)
		}
	}
}

// TestComponentsEmbedHooks checks that each component with a root view
// in base's files is in hooked.
func TestComponentsEmbedHooks(t *testing.T) {
	testhost.RequireSource(t)
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, c := range hooked {
		listed[reflect.TypeOf(c).Name()] = true
	}
	// Components without a root view of their own: popups, which put
	// their parts in layers, and fields and menus the app draws.
	rootless := map[string]bool{"DatePickerContent": true, "Dialog": true, "Sheet": true, "SuggestList": true, "ColorField": true,
		"ColorNotationMenu": true, "ColorCopyMenu": true, "CarouselContent": true, "AvatarImage": true}
	for _, f := range pkgs["base"].Files {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Name.Name != "Render" || fn.Recv == nil {
				continue
			}
			typ := fn.Recv.List[0].Type
			if s, ok := typ.(*ast.StarExpr); ok {
				typ = s.X
			}
			name := typ.(*ast.Ident).Name
			if ast.IsExported(name) && !listed[name] && !rootless[name] {
				t.Errorf("%s renders a root view but is not checked for Hooks", name)
			}
		}
	}
}

// TestHooksMergeWithTheComponentsOwn checks the order Hooks take beside
// what a component sets on its root.
func TestHooksMergeWithTheComponentsOwn(t *testing.T) {
	var order []string
	own := core.View{
		ClassFunc:  func() string { return "a" },
		PartStates: func() core.PartStates { return core.PartStates{Checked: true, Data: []string{"own"}} },
		OnFocus:    func() { order = append(order, "own focus") },
		OnKeyDown:  func(e core.KeyEvent) bool { order = append(order, "own "+e.Key); return true },
	}
	ref := new(core.Ref)
	v := Hooks{
		ClassFunc:  func() string { return "b" },
		PartStates: func() core.PartStates { return core.PartStates{Focused: true, Data: []string{"hooked"}} },
		OnFocus:    func() { order = append(order, "hooked focus") },
		OnKeyDown:  func(e core.KeyEvent) bool { order = append(order, "hooked "+e.Key); return e.Key == "x" },
	}.apply(ref, own)
	if v.Ref != ref || v.ClassFunc() != "a b" {
		t.Errorf("ref %v, classes %q", v.Ref == ref, v.ClassFunc())
	}
	if p := v.PartStates(); !p.Checked || !p.Focused || !reflect.DeepEqual(p.Data, []string{"own", "hooked"}) {
		t.Errorf("states %+v", p)
	}
	v.OnFocus()
	v.OnKeyDown(core.KeyEvent{Key: "x"})
	v.OnKeyDown(core.KeyEvent{Key: "y"})
	if want := []string{"own focus", "hooked focus", "hooked x", "hooked y", "own y"}; !reflect.DeepEqual(order, want) {
		t.Errorf("ran %q, want %q", order, want)
	}
}
