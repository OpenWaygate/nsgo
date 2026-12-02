package i18n

import (
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/internal/cldr"
)

// Category is a number's plural category in a language, by CLDR's
// rules: one and other in English, other alone in Chinese, six in Arabic.
type Category uint8

const (
	Other Category = iota
	Zero
	One
	Two
	Few
	Many
)

// String returns the category's name in a message: "one", "other", ...
func (c Category) String() string {
	return [...]string{"other", "zero", "one", "two", "few", "many"}[c]
}

// Cardinal returns the plural category of n in lang, as FormatNumber
// writes it: 1.0004 is written 1, whose category in English is one.
func Cardinal(lang string, n float64) Category { return cardinalCategory(lang, n) }

// Ordinal returns the ordinal category of n in lang: one, two, few and
// other in English (1st, 2nd, 3rd, 4th).
func Ordinal(lang string, n float64) Category { return ordinalCategory(lang, n) }

func formatDecimal(lang string, n float64, minFrac, maxFrac int, group, percent bool) string {
	return cldr.FormatNumber(lang, n, cldr.NumberOptions{MinFraction: minFrac, MaxFraction: maxFrac, NoGroup: !group, Percent: percent})
}

// FormatNumber writes n in lang's way, with up to three fraction digits
// and grouped, in the digits, symbols and grouping of its default
// numbering system by CLDR: 1,234.5 in English, 1.234,5 in German,
// ١٬٢٣٤٫٥ in Egyptian Arabic, −2 in Swedish.
func FormatNumber(lang string, n float64) string { return formatDecimal(lang, n, 0, 3, true, false) }

// FormatInteger writes n rounded to an integer in lang's way.
func FormatInteger(lang string, n float64) string { return formatDecimal(lang, n, 0, 0, true, false) }

// FormatPercent writes n, a fraction, as a percentage in lang's way: 25%
// in English for 0.25, 25 % in German.
func FormatPercent(lang string, n float64) string { return formatDecimal(lang, n, 0, 0, true, true) }

// FormatNumberSkeleton writes n in lang's way by an ICU number skeleton,
// as a message's {n, number, ::.00} does: of its stems percent, integer,
// the fraction digits (.00 two, .0# one or two) and group-off.
func FormatNumberSkeleton(lang string, n float64, skeleton string) string {
	percent := false
	group := true
	minFrac, maxFrac := 0, 3
	setFrac := false
	for stem := range strings.FieldsSeq(skeleton) {
		switch {
		case stem == "percent":
			percent = true
			if !setFrac {
				maxFrac = 0
			}
		case stem == "integer", stem == "precision-integer":
			minFrac, maxFrac, setFrac = 0, 0, true
		case stem == "group-off":
			group = false
		case strings.HasPrefix(stem, "."):
			minFrac = strings.Count(stem, "0")
			maxFrac = len(stem) - 1
			setFrac = true
		}
	}
	return formatDecimal(lang, n, minFrac, maxFrac, group, percent)
}

// Style is the length of a date or a time as CLDR's patterns write it.
type Style = cldr.Style

const (
	// NoStyle leaves the date, or the time, out.
	NoStyle = cldr.NoStyle
	// ShortStyle is numeric: "1/5/26", "1:07 PM".
	ShortStyle = cldr.ShortStyle
	// MediumStyle abbreviates: "Jan 5, 2026", "1:07:09 PM".
	MediumStyle = cldr.MediumStyle
	// LongStyle writes the month out: "January 5, 2026".
	LongStyle = cldr.LongStyle
	// FullStyle writes everything: "Monday, January 5, 2026".
	FullStyle = cldr.FullStyle
)

// DateOptions are how FormatDate writes a time: its date, its time or
// both by style, or else the fields of a skeleton of CLDR's letters
// ("yMMMd", "jm") in the order and form the language writes them.
type DateOptions = cldr.DateOptions

// FormatDate writes t, in its location, in lang's way, in the Gregorian
// calendar, by CLDR's patterns and names: "Jan 5, 2026", "2026年1月5日".
// Time zones are written as offsets from GMT.
func FormatDate(lang string, t time.Time, o DateOptions) string { return cldr.FormatDate(lang, t, o) }

// DatePattern returns the CLDR pattern FormatDate writes for lang and o,
// as "M/d/y" or "MMM d, y, h:mm a", for a date input's fields and their
// order. Text in apostrophes is literal: "d 'de' MMMM 'de' y".
func DatePattern(lang string, o DateOptions) string { return cldr.Pattern(lang, o) }

// DateField is what a part of a written date is: a field, or the text
// between fields. String returns Intl's name for it, as "dayPeriod".
type DateField = cldr.DateField

const (
	LiteralField   = cldr.LiteralField
	EraField       = cldr.EraField
	YearField      = cldr.YearField
	MonthField     = cldr.MonthField
	DayField       = cldr.DayField
	WeekdayField   = cldr.WeekdayField
	DayPeriodField = cldr.DayPeriodField
	HourField      = cldr.HourField
	MinuteField    = cldr.MinuteField
	SecondField    = cldr.SecondField
	FractionField  = cldr.FractionField
	ZoneField      = cldr.ZoneField
)

// DatePart is a piece of a written date: a field's value, or the text
// between fields.
type DatePart = cldr.DatePart

// FormatDateToParts writes t as FormatDate does, in pieces, as Intl's
// formatToParts: {MonthField "Jan"} {LiteralField " "} {DayField "5"}
// ... Joined, their values are FormatDate's text.
func FormatDateToParts(lang string, t time.Time, o DateOptions) []DatePart {
	return cldr.FormatDateToParts(lang, t, o)
}

// NameWidth is how long a name of a month, a weekday or a day period is.
type NameWidth = cldr.NameWidth

const (
	// WideName is a name in full: "January", "Monday".
	WideName = cldr.WideName
	// AbbreviatedName is "Jan", "Mon".
	AbbreviatedName = cldr.AbbreviatedName
	// NarrowName is a letter or so: "J", "M".
	NarrowName = cldr.NarrowName
	// ShortName is between abbreviated and narrow, for weekdays: "Mo";
	// months and day periods take their abbreviated names.
	ShortName = cldr.ShortName
)

// NameContext is where a name stands: in a date, or alone, as a
// calendar's heading.
type NameContext = cldr.NameContext

const (
	// FormatContext is a name in a date: Russian "5 ноября".
	FormatContext = cldr.FormatContext
	// StandAloneContext is a name alone: Russian "ноябрь".
	StandAloneContext = cldr.StandAloneContext
)

// MonthNames returns lang's names of the twelve months, January first,
// in the Gregorian calendar.
func MonthNames(lang string, w NameWidth, c NameContext) []string {
	return cldr.MonthNames(lang, w, c)
}

// WeekdayNames returns lang's names of the seven weekdays, Sunday first,
// indexed by time.Weekday. RegionalOf(lang).FirstDayOfWeek says which
// starts a week.
func WeekdayNames(lang string, w NameWidth, c NameContext) []string {
	return cldr.WeekdayNames(lang, w, c)
}

// DayPeriod is a part of the day as a language names it: AM and PM, and
// the flexible periods its times may write, such as 中午 and 晚上 in
// Chinese. From and Before are minutes after midnight; a period of an
// instant, midnight or noon, has them equal, and one past midnight has
// Before less than From.
type DayPeriod = cldr.DayPeriod

// DayPeriods returns lang's day periods, for reading typed times: AM and
// PM, then the flexible periods of its language that it names, by when
// they start.
func DayPeriods(lang string, w NameWidth) []DayPeriod { return cldr.DayPeriods(lang, w) }

// RegionalSettings are how weeks, times and measures read, in Intl's
// names: FirstDayOfWeek 1 for Monday to 7 for Sunday, HourCycle "h11",
// "h12", "h23" or "h24", MeasurementSystem "metric", "us" or "uk",
// TemperatureUnit "celsius" or "fahrenheit".
type RegionalSettings = cldr.Regional

// RegionalOf returns how lang's region reads weeks, times and measures,
// by CLDR's data: what its Unicode extension sets (-u-fw-, -u-hc-,
// -u-ms-, -u-mu-), else its region's, given or likely ("zh" is China's),
// else its language's hours. Regional reads the user's settings too.
func RegionalOf(lang string) RegionalSettings { return cldr.RegionalOf(lang) }

// Regional returns how the user reads weeks, times and measures under
// cx: what they set on the platform (core.Env.LocaleSettings), else what
// the region of the locale the app runs in does, by CLDR's data. Read in
// a binding, it follows them as they change.
func Regional(cx *core.Scope) RegionalSettings {
	env := cx.Env()
	locale, s := env.Locale(), env.LocaleSettings()
	if s.Region != "" {
		// The language's, in the region whose formats the user chose.
		lang, _, _ := strings.Cut(locale, "-")
		if lang == "" {
			lang = "und"
		}
		locale = lang + "-" + s.Region
	}
	r := cldr.RegionalOf(locale)
	if s.FirstDayOfWeek >= 1 && s.FirstDayOfWeek <= 7 {
		r.FirstDayOfWeek = s.FirstDayOfWeek
	}
	if s.HourCycle != "" {
		r.HourCycle = s.HourCycle
	}
	if s.MeasurementSystem != "" {
		r.MeasurementSystem = s.MeasurementSystem
	}
	if s.TemperatureUnit != "" {
		r.TemperatureUnit = s.TemperatureUnit
	}
	return r
}

// WithHourCycle is lang with the hour cycle the user set under cx as its
// Unicode extension (-u-hc-), which FormatDate writes times in; lang as
// it is where they set none.
func WithHourCycle(cx *core.Scope, lang string) string {
	if strings.Contains(lang, "-u-") {
		return lang
	}
	hc := cx.Env().LocaleSettings().HourCycle
	if hc == "" {
		return lang
	}
	return lang + "-u-hc-" + hc
}
