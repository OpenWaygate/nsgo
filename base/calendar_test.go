package base

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo/base/locales"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/nsgotest"
)

func date(y int, m time.Month, d int) time.Time { return NewDate(y, m, d, TimeOfDay{}) }

func TestRangesStartEndAndStartAgain(t *testing.T) {
	a, b := date(2025, 2, 10), date(2025, 2, 12)
	var r rangeRules
	v := DateValue{Range: true}.picked(a, r)
	if v != (DateValue{Range: true, Start: a}) {
		t.Fatalf("started: %+v", v)
	}
	v = v.picked(b, r)
	if v != (DateValue{Range: true, Start: a, End: b}) || !v.Complete() {
		t.Fatalf("ended: %+v", v)
	}
	if v.picked(a, r) != (DateValue{Range: true, Start: a}) {
		t.Fatal("a complete range does not start again")
	}
	if (DateValue{Range: true, Start: b}).picked(a, r) != (DateValue{Range: true, Start: a, End: b}) {
		t.Fatal("a day before the start does not swap the ends")
	}
}

func TestRangesKeepTheirRules(t *testing.T) {
	start := DateValue{Range: true, Start: date(2026, 3, 10)}
	weekend := DaysOfWeek(0, 6)
	for _, c := range []struct {
		name string
		r    rangeRules
		day  time.Time
		want DateValue
	}{
		{"too short starts again", rangeRules{minDays: 3}, date(2026, 3, 11), DateValue{Range: true, Start: date(2026, 3, 11)}},
		{"long enough", rangeRules{minDays: 3}, date(2026, 3, 12), DateValue{Range: true, Start: date(2026, 3, 10), End: date(2026, 3, 12)}},
		{"too long starts again", rangeRules{maxDays: 3}, date(2026, 3, 13), DateValue{Range: true, Start: date(2026, 3, 13)}},
		{"backwards within the most", rangeRules{maxDays: 3}, date(2026, 3, 8), DateValue{Range: true, Start: date(2026, 3, 8), End: date(2026, 3, 10)}},
		// 2026-03-14 is a Saturday.
		{"over a blocked day starts again", rangeRules{blocked: weekend}, date(2026, 3, 16), DateValue{Range: true, Start: date(2026, 3, 16)}},
		{"short of a blocked day", rangeRules{blocked: weekend}, date(2026, 3, 13), DateValue{Range: true, Start: date(2026, 3, 10), End: date(2026, 3, 13)}},
	} {
		if got := start.picked(c.day, c.r); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
	day := date(2026, 3, 10)
	if got := (DateValue{Start: day}).picked(day, rangeRules{deselectable: true}); got.IsSet() {
		t.Errorf("a selected date pressed again stays: %+v", got)
	}
	if got := (DateValue{Start: day}).picked(day, rangeRules{}); got.Start != day {
		t.Errorf("a date not deselectable cleared: %+v", got)
	}
	full := DateValue{Range: true, Start: day, End: date(2026, 3, 12)}
	if got := full.picked(date(2026, 3, 12), rangeRules{deselectable: true}); got != (DateValue{Range: true}) {
		t.Errorf("a range's end pressed again leaves %+v", got)
	}
}

func TestSeveralDaysToggle(t *testing.T) {
	a, b, c := date(2026, 1, 1), date(2026, 1, 2), date(2026, 1, 3)
	days := toggledDay(toggledDay(toggledDay(nil, c), a), b)
	if len(days) != 3 || days[0] != a || days[1] != b || days[2] != c {
		t.Fatalf("added: %v", days)
	}
	if days = toggledDay(days, b); len(days) != 2 || days[1] != c {
		t.Fatalf("taken out: %v", days)
	}
	if got := sortedDays([]time.Time{c, a, c, {}}); len(got) != 2 || got[0] != a {
		t.Fatalf("sorted: %v", got)
	}
}

func TestMonthsSpanTheirWeeks(t *testing.T) {
	// February 2026 starts on a Sunday; August 2026 on a Saturday.
	for _, c := range []struct {
		month    time.Time
		firstDay int
		want     int
	}{{date(2026, 2, 1), 7, 4}, {date(2026, 2, 1), 1, 5}, {date(2026, 8, 1), 7, 6}, {date(2026, 11, 1), 1, 6}} {
		if got := weeksOf(c.month, c.firstDay); got != c.want {
			t.Errorf("%v from %d: %d weeks, want %d", c.month, c.firstDay, got, c.want)
		}
	}
}

func TestMonthsStartTheirWeeks(t *testing.T) {
	august := date(2025, 8, 1)
	if got := firstShown(august, 0); got != date(2025, 7, 27) {
		t.Errorf("first shown: %v", got)
	}
	if got := firstShown(august, 1); got != date(2025, 7, 28) {
		t.Errorf("first shown: %v", got)
	}
}

func TestMatchers(t *testing.T) {
	sunday := date(2026, 10, 25)
	if !DaysOfWeek(0, 6)(sunday) || DaysOfWeek(6)(sunday) {
		t.Error("DaysOfWeek")
	}
	i := DatesOutside(date(2026, 10, 10), date(2026, 10, 20))
	if !i(date(2026, 10, 9)) || i(date(2026, 10, 10)) || !i(date(2026, 10, 21)) {
		t.Error("DatesOutside")
	}
	r := DatesBetween(date(2026, 10, 10), time.Time{})
	if r(date(2026, 10, 9)) || !r(date(2030, 1, 1)) {
		t.Error("DatesBetween")
	}
}

func TestAddMonthsStaysInShortMonths(t *testing.T) {
	if got := addMonths(date(2026, 1, 31), 1); got != date(2026, 2, 28) {
		t.Errorf("got %v", got)
	}
	if got := addMonths(date(2026, 3, 31), -12); got != date(2025, 3, 31) {
		t.Errorf("got %v", got)
	}
}

func TestStrftime(t *testing.T) {
	at := NewDate(2026, 10, 9, TimeOfDay{Hour: 15, Minute: 4, Second: 5})
	for format, want := range map[string]string{
		"%d.%m.%Y": "09.10.2026", "%Y/%m/%d %I:%M %p": "2026/10/09 03:04 PM", "%H:%M:%S": "15:04:05", "%y %j %%": "26 282 %",
		"%a %b": "Fri Oct",
	} {
		if got := strftime(at, format); got != want {
			t.Errorf("%q = %q, want %q", format, got, want)
		}
	}
}

// calendarApp runs c, with a Cell that writes each day's state, and
// returns the label of a day by its date.
func calendarApp(t *testing.T, c Calendar, opts ...nsgotest.Option) (*nsgotest.App, func(time.Time) string) {
	t.Helper()
	var tr locales.Messages
	if c.Children == nil {
		c.Parts = true
		c.Children = []core.Node{CalendarControl{Kind: CalendarPrevious, TestID: "previous"}, CalendarHeading{TestID: "heading"}, CalendarControl{Kind: CalendarNext, TestID: "next"},
			CalendarGrid{TestID: "grid", RowStyle: core.Style{Height: core.Pt(20)}, Cell: func(day func() CalendarDayState) core.Node {
				return CalendarCell{Children: []core.Node{core.Text{ContentFunc: func() string { return dayMarksText(day()) }}}}
			}}}
	}
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		tr = locales.For(cx)
		return c
	}, opts...)
	return app, func(d time.Time) string { return "label:" + tr.CalendarDay(d) }
}

// dayMarksText is a day's number and a letter for each state it is in.
func dayMarksText(s CalendarDayState) string {
	text := strconv.Itoa(s.Date.Day())
	for _, f := range []struct {
		on   bool
		mark string
	}{{s.Selected, "s"}, {s.Today, "t"}, {s.Outside, "o"}, {s.RangeStart, "<"}, {s.RangeMiddle, "-"}, {s.RangeEnd, ">"},
		{s.Disabled, "d"}, {s.Unavailable, "u"}, {s.Preview, "p"}} {
		if f.on {
			text += f.mark
		}
	}
	return text
}

// cellText is what the cell of a day labelled label shows.
func cellText(app *nsgotest.App, label string) string {
	return app.Find(label).Children[0].Text
}

// The parts an app places pick several days, turn the months and report
// why.
func TestCalendarPartsPickSeveralDays(t *testing.T) {
	var changes, months []string
	app, day := calendarApp(t, Calendar{Multiple: true, DefaultMonth: date(2026, 11, 1),
		OnValueChange: func(c CalendarChange) { changes = append(changes, fmt.Sprint(len(c.Dates), c.Reason)) },
		OnMonthChange: func(m time.Time, r CalendarReason) { months = append(months, ISODate(m)+" "+r.String()) }})
	app.Press(day(date(2026, 11, 3)))
	app.Press(day(date(2026, 11, 5)))
	app.Press(day(date(2026, 11, 3)))
	if got := cellText(app, day(date(2026, 11, 5))); got != "5s" || cellText(app, day(date(2026, 11, 3))) != "3" {
		t.Errorf("the 5th shows %q, the 3rd %q", got, cellText(app, day(date(2026, 11, 3))))
	}
	if got := strings.Join(changes, ","); got != "1 press,2 press,1 press" {
		t.Errorf("changes: %s", got)
	}
	if got := app.Find("id:heading").Children[0].Text; got != "November 2026" {
		t.Errorf("heading %q", got)
	}
	app.Press("id:next")
	if got := app.Find("id:heading").Children[0].Text; got != "December 2026" {
		t.Errorf("heading after Next %q", got)
	}
	if got := strings.Join(months, ","); got != "2026-12-01 press" {
		t.Errorf("months: %s", got)
	}
	if n := len(app.Announced); n == 0 || app.Announced[n-1] != "December 2026" {
		t.Errorf("announced %q", app.Announced)
	}
}

// A range shows a preview up to the day the keyboard is on, which Escape
// drops with the start.
func TestCalendarRangePreviewsAndCancels(t *testing.T) {
	var changes []DateValue
	app, day := calendarApp(t, Calendar{Range: true, DefaultMonth: date(2026, 3, 1), OnChange: func(v DateValue) { changes = append(changes, v) }},
		nsgotest.Environment(core.Environment{OS: core.OSMacOS, Idiom: core.IdiomDesktop}))
	app.Press(day(date(2026, 3, 10)))
	if got := cellText(app, day(date(2026, 3, 10))); got != "10s" {
		t.Fatalf("the start shows %q", got)
	}
	app.Hover(day(date(2026, 3, 12)))
	if got := cellText(app, day(date(2026, 3, 11))); got != "11p" {
		t.Errorf("a day before the hovered one shows %q", got)
	}
	app.Focus(day(date(2026, 3, 10)))
	app.Key("Left")
	if !app.FindMounted(day(date(2026, 3, 9))).Focused {
		t.Fatal("the keyboard did not move to the 9th")
	}
	if got := cellText(app, day(date(2026, 3, 9))); got != "9p" {
		t.Errorf("the focused day shows %q", got)
	}
	app.Key("Escape")
	if got := cellText(app, day(date(2026, 3, 10))); got != "10" {
		t.Errorf("Escape left the start as %q", got)
	}
	app.Press(day(date(2026, 3, 14)))
	app.Press(day(date(2026, 3, 12)))
	if len(changes) != 1 || changes[0] != (DateValue{Range: true, Start: date(2026, 3, 12), End: date(2026, 3, 14)}) {
		t.Errorf("changes %+v", changes)
	}
	if got := cellText(app, day(date(2026, 3, 13))); got != "13s-" {
		t.Errorf("the middle shows %q", got)
	}
}

// An unavailable day takes the focus but no press, and a range spans it
// only with AllowUnavailable; a disabled one takes neither, and the Tab
// stop passes over both.
func TestCalendarUnavailableIsNotDisabled(t *testing.T) {
	for _, allow := range []bool{false, true} {
		var got DateValue
		cfg := CalendarConfig{UnavailableMatcher: func(d time.Time) bool { return d.Day() <= 2 || d.Day() == 6 }, DisabledMatcher: DatesBetween(time.Time{}, date(2026, 2, 28)),
			AllowUnavailable: allow, Today: date(2026, 2, 1)}
		app, day := calendarApp(t, Calendar{Range: true, DefaultMonth: date(2026, 3, 1), CalendarConfig: cfg, OnChange: func(v DateValue) { got = v }},
			nsgotest.Environment(core.Environment{OS: core.OSMacOS, Idiom: core.IdiomDesktop}))
		// Past Previous and Next.
		app.Focus("id:next")
		app.Key("Tab")
		if !app.FindMounted(day(date(2026, 3, 3))).Focused {
			t.Fatalf("the Tab stop is not the first day to pick")
		}
		app.Key("Left")
		if !app.FindMounted(day(date(2026, 3, 2))).Focused {
			t.Fatal("an unavailable day took no focus")
		}
		app.Key("Enter")
		if cellText(app, day(date(2026, 3, 2))) != "2u" {
			t.Errorf("an unavailable day was picked: %q", cellText(app, day(date(2026, 3, 2))))
		}
		app.Key("Left")
		app.Key("Left")
		if !app.FindMounted(day(date(2026, 3, 1))).Focused {
			t.Error("the keyboard went to a disabled day")
		}
		app.Press(day(date(2026, 3, 5)))
		app.Press(day(date(2026, 3, 8)))
		if want := (DateValue{Range: true, Start: date(2026, 3, 5), End: date(2026, 3, 8)}); allow != (got == want) {
			t.Errorf("AllowUnavailable %v: %+v", allow, got)
		}
	}
}

// Min and Max stop the months and the keyboard.
func TestCalendarStopsAtItsBounds(t *testing.T) {
	app, day := calendarApp(t, Calendar{DefaultValue: DateValue{Start: date(2026, 3, 30)},
		Min: date(2026, 3, 5), Max: date(2026, 4, 2)},
		nsgotest.Environment(core.Environment{OS: core.OSMacOS, Idiom: core.IdiomDesktop}))
	if app.Enabled("id:previous") || !app.Enabled("id:next") {
		t.Error("Previous is enabled in Min's month or Next is not")
	}
	app.Focus(day(date(2026, 3, 30)))
	app.Key("Down")
	if !app.FindMounted(day(date(2026, 4, 2))).Focused {
		t.Fatal("the keyboard went past Max")
	}
	if app.Enabled("id:next") {
		t.Error("Next is enabled in Max's month")
	}
	if cellText(app, day(date(2026, 4, 3))) != "3d" {
		t.Errorf("a day past Max shows %q", cellText(app, day(date(2026, 4, 3))))
	}
}

// A controlled month turns only as the app says, by the months shown
// with PageByVisible.
func TestCalendarMonthIsTheApps(t *testing.T) {
	var asked []time.Time
	app, _ := calendarApp(t, Calendar{Month: func() time.Time { return date(2026, 5, 9) }, NumberOfMonths: 2, PageBy: CalendarPageByVisible,
		OnMonthChange: func(m time.Time, _ CalendarReason) { asked = append(asked, m) }})
	app.Press("id:next")
	if len(asked) != 1 || asked[0] != date(2026, 7, 1) {
		t.Errorf("asked for %v", asked)
	}
	if got := app.Find("id:heading").Children[0].Text; got != "May 2026" {
		t.Errorf("heading %q", got)
	}
}

// FitWeeks shows a month's weeks only, and HideOutsideDays leaves the
// days around it blank.
func TestCalendarFitsItsWeeks(t *testing.T) {
	// February 2026 starts on a Sunday and has four weeks.
	month := DateValue{Start: date(2026, 2, 10)}
	sunday := CalendarConfig{FirstDayOfWeek: 7}
	tall, _ := calendarApp(t, Calendar{DefaultValue: month, CalendarConfig: sunday})
	fit := sunday
	fit.FitWeeks = true
	short, _ := calendarApp(t, Calendar{DefaultValue: month, CalendarConfig: fit})
	if a, b := tall.Find("id:grid").Frame.Size.Height, short.Find("id:grid").Frame.Size.Height; b != a-40 {
		t.Errorf("six weeks are %v high, four %v", a, b)
	}
	count := func(app *nsgotest.App, text string) int {
		n := 0
		for _, s := range app.Texts() {
			if s == text {
				n++
			}
		}
		return n
	}
	october := DateValue{Start: date(2026, 10, 10)}
	hidden := sunday
	hidden.HideOutsideDays = true
	all, _ := calendarApp(t, Calendar{DefaultValue: october, CalendarConfig: sunday, Children: []core.Node{CalendarGrid{}}, Parts: true})
	some, _ := calendarApp(t, Calendar{DefaultValue: october, CalendarConfig: hidden, Children: []core.Node{CalendarGrid{}}, Parts: true})
	// September 28th shows before October's first week.
	if a, b := count(all, "28"), count(some, "28"); a != 2 || b != 1 {
		t.Errorf("28 shows %d times, %d with the days around hidden", a, b)
	}
}

// ReadOnly keeps the value; Deselectable clears it.
func TestCalendarReadOnlyAndDeselectable(t *testing.T) {
	var got []DateValue
	picked := DateValue{Start: date(2026, 6, 3)}
	app, day := calendarApp(t, Calendar{DefaultValue: picked, ReadOnly: func() bool { return true }, OnChange: func(v DateValue) { got = append(got, v) }})
	app.Press(day(date(2026, 6, 4)))
	if len(got) != 0 {
		t.Errorf("a read-only calendar changed: %+v", got)
	}
	app, day = calendarApp(t, Calendar{DefaultValue: picked, Deselectable: true, OnChange: func(v DateValue) { got = append(got, v) }})
	app.Press(day(date(2026, 6, 3)))
	if len(got) != 1 || got[0].IsSet() || cellText(app, day(date(2026, 6, 3))) != "3" {
		t.Errorf("pressed again: %+v", got)
	}
}

// Left and Right trade places right to left.
func TestCalendarMirrorsRightToLeft(t *testing.T) {
	app, day := calendarApp(t, Calendar{DefaultValue: DateValue{Start: date(2026, 6, 10)}},
		nsgotest.Environment(core.Environment{OS: core.OSMacOS, Idiom: core.IdiomDesktop, RTL: true}))
	app.Focus(day(date(2026, 6, 10)))
	app.Key("Left")
	if !app.FindMounted(day(date(2026, 6, 11))).Focused {
		t.Error("Left did not go to the next day right to left")
	}
}

// Today is the app's, or the wall time's day in TimeZone.
func TestCalendarTodayFollowsItsZone(t *testing.T) {
	tokyo := time.FixedZone("JST", 9*60*60)
	wall := func(a *nsgotest.App) { a.Clock.SetWallTime(time.Date(2026, 11, 16, 8, 0, 0, 0, tokyo)) }
	app, day := calendarApp(t, Calendar{DefaultMonth: date(2026, 11, 1), TimeZone: time.UTC}, wall)
	if got := cellText(app, day(date(2026, 11, 15))); got != "15t" {
		t.Errorf("today in UTC shows %q", got)
	}
	app, day = calendarApp(t, Calendar{DefaultMonth: date(2026, 11, 1), Today: date(2026, 11, 3)}, wall)
	if got := cellText(app, day(date(2026, 11, 3))); got != "3t" {
		t.Errorf("the app's today shows %q", got)
	}
}
