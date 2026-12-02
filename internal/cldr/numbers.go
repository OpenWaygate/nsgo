package cldr

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// numberFormat is how a locale writes numbers in its default numbering
// system, by CLDR's symbols and standard patterns.
type numberFormat struct {
	// digits are the system's ten digits, empty for 0 to 9.
	digits                           string
	decimal, group, minus            string
	nan, infinity                    string
	primary, secondary               uint8 // grouping sizes, 0 for none
	minGroup                         uint8 // integer digits a group needs before the first separator
	percentPrefix                    string
	percentSuffix                    string
	percentNegPrefix                 string // with percentNegSuffix, a negative subpattern's; else minus and percentPrefix
	percentNegSuffix                 string
	percentPrimary, percentSecondary uint8
}

// NumberOptions are how FormatNumber writes a number.
type NumberOptions struct {
	// MinFraction and MaxFraction bound the fraction digits it keeps,
	// rounding to MaxFraction and dropping trailing zeros past
	// MinFraction.
	MinFraction, MaxFraction int
	// NoGroup leaves the integer digits ungrouped.
	NoGroup bool
	// Percent writes the number times 100 by the percent pattern.
	Percent bool
}

// FormatNumber writes n in the way of locale: its digits, symbols and
// grouping, by CLDR's data of its default numbering system.
func FormatNumber(locale string, n float64, o NumberOptions) string {
	f := &numberFormats[localeNumbers[find(locale)]]
	if math.IsNaN(n) {
		return f.nan
	}
	if o.Percent {
		n *= 100
	}
	neg := math.Signbit(n)
	var whole, frac string
	if math.IsInf(n, 0) {
		whole = f.infinity
	} else {
		raw := strconv.FormatFloat(math.Abs(n), 'f', o.MaxFraction, 64)
		var hasFrac bool
		whole, frac, hasFrac = strings.Cut(raw, ".")
		if hasFrac {
			for len(frac) > o.MinFraction && frac[len(frac)-1] == '0' {
				frac = frac[:len(frac)-1]
			}
		}
		if neg && strings.Trim(whole+frac, "0") == "" {
			neg = false
		}
		primary, secondary := f.primary, f.secondary
		if o.Percent {
			primary, secondary = f.percentPrimary, f.percentSecondary
		}
		if !o.NoGroup && primary > 0 && len(whole) >= int(primary)+int(f.minGroup) {
			whole = group(whole, f.group, int(primary), int(secondary))
		}
		whole = f.localize(whole)
		frac = f.localize(frac)
	}
	var b strings.Builder
	switch {
	case o.Percent && neg && (f.percentNegPrefix != "" || f.percentNegSuffix != ""):
		b.WriteString(f.percentNegPrefix)
	case o.Percent:
		if neg {
			b.WriteString(f.minus)
		}
		b.WriteString(f.percentPrefix)
	case neg:
		b.WriteString(f.minus)
	}
	b.WriteString(whole)
	if frac != "" {
		b.WriteString(f.decimal)
		b.WriteString(frac)
	}
	if o.Percent {
		if neg && (f.percentNegPrefix != "" || f.percentNegSuffix != "") {
			b.WriteString(f.percentNegSuffix)
		} else {
			b.WriteString(f.percentSuffix)
		}
	}
	return b.String()
}

// localize writes the ASCII digits of s in f's.
func (f *numberFormat) localize(s string) string {
	if f.digits == "" || s == "" {
		return s
	}
	var digits [10]rune
	i := 0
	for _, r := range f.digits {
		digits[i] = r
		i++
	}
	var b strings.Builder
	b.Grow(len(s) * utf8.UTFMax)
	for _, c := range s {
		if c >= '0' && c <= '9' {
			b.WriteRune(digits[c-'0'])
		} else {
			b.WriteRune(c)
		}
	}
	return b.String()
}

// group separates whole's digits by sep: primary digits in the last
// group, secondary in each before it.
func group(whole, sep string, primary, secondary int) string {
	if secondary <= 0 {
		secondary = primary
	}
	var parts []string
	end := len(whole)
	size := primary
	for end > size {
		parts = append(parts, whole[end-size:end])
		end -= size
		size = secondary
	}
	parts = append(parts, whole[:end])
	var b strings.Builder
	for i, part := range slices.Backward(parts) {
		b.WriteString(part)
		if i > 0 {
			b.WriteString(sep)
		}
	}
	return b.String()
}
