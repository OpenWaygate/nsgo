package cldr

import (
	"slices"
	"strings"
)

// Tag is a parsed BCP 47 language tag (language, optional script and region,
// and optional -u- Unicode extension key-value pairs).
type Tag struct {
	Lang   string
	Script string
	Region string
	Ext    map[string]string
}

// ParseTag parses a BCP 47 tag (accepting '_' or '-' separators). It returns
// ok=false for empty or malformed tags.
func ParseTag(s string) (Tag, bool) {
	if s == "" {
		return Tag{}, false
	}
	s = strings.ReplaceAll(s, "_", "-")
	parts := strings.Split(s, "-")
	if len(parts) == 0 {
		return Tag{}, false
	}
	lang := parts[0]
	if !isASCIIAlpha(lang) || len(lang) < 2 || len(lang) > 8 {
		return Tag{}, false
	}
	t := Tag{Lang: strings.ToLower(lang)}
	i := 1
	// Optional 4-letter script.
	if i < len(parts) && len(parts[i]) == 4 && isASCIIAlpha(parts[i]) {
		p := parts[i]
		t.Script = strings.ToUpper(p[:1]) + strings.ToLower(p[1:])
		i++
	}
	// Optional 2-letter or 3-digit region.
	if i < len(parts) && ((len(parts[i]) == 2 && isASCIIAlpha(parts[i])) || (len(parts[i]) == 3 && isASCIIDigit(parts[i]))) {
		t.Region = strings.ToUpper(parts[i])
		i++
	}
	// Remaining subtags: variants and extensions.
	for i < len(parts) {
		sub := parts[i]
		if sub == "" || !isASCIIAlnum(sub) {
			return Tag{}, false
		}
		if len(sub) == 1 {
			ext := strings.ToLower(sub)
			i++
			if ext == "u" {
				for i < len(parts) && len(parts[i]) > 1 {
					if !isASCIIAlnum(parts[i]) {
						return Tag{}, false
					}
					if len(parts[i]) == 2 {
						k := strings.ToLower(parts[i])
						i++
						var vals []string
						for i < len(parts) && len(parts[i]) >= 3 {
							if !isASCIIAlnum(parts[i]) {
								return Tag{}, false
							}
							vals = append(vals, strings.ToLower(parts[i]))
							i++
						}
						if t.Ext == nil {
							t.Ext = map[string]string{}
						}
						t.Ext[k] = strings.Join(vals, "-")
					} else {
						i++
					}
				}
				continue
			}
			if ext == "x" {
				if i >= len(parts) {
					return Tag{}, false
				}
				for i < len(parts) {
					if parts[i] == "" || len(parts[i]) > 8 || !isASCIIAlnum(parts[i]) {
						return Tag{}, false
					}
					i++
				}
				break
			}
			// Skip other singleton extensions (-t-, etc.).
			for i < len(parts) && len(parts[i]) > 1 {
				if !isASCIIAlnum(parts[i]) {
					return Tag{}, false
				}
				i++
			}
			continue
		}
		// Variant subtag: 5-8 alnum or digit + 3 alnum.
		if len(sub) < 4 || len(sub) > 8 || (len(sub) == 4 && (sub[0] < '0' || sub[0] > '9')) {
			return Tag{}, false
		}
		i++
	}
	return t, true
}

// String formats t as a canonical BCP 47 tag.
func (t Tag) String() string {
	lang := t.Lang
	if lang == "" {
		lang = "und"
	}
	var b strings.Builder
	b.WriteString(lang)
	if t.Script != "" {
		b.WriteByte('-')
		b.WriteString(t.Script)
	}
	if t.Region != "" {
		b.WriteByte('-')
		b.WriteString(t.Region)
	}
	if len(t.Ext) > 0 {
		keys := make([]string, 0, len(t.Ext))
		for k := range t.Ext {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		b.WriteString("-u")
		for _, k := range keys {
			b.WriteByte('-')
			b.WriteString(k)
			if v := t.Ext[k]; v != "" {
				b.WriteByte('-')
				b.WriteString(v)
			}
		}
	}
	return b.String()
}

// TypeForKey returns the value of Unicode extension key k (e.g. "hc", "fw").
func (t Tag) TypeForKey(k string) string {
	if t.Ext == nil {
		return ""
	}
	return t.Ext[k]
}

// CanonicalScript returns t.Script if present, else CLDR's likely script for t.Lang and t.Region.
func (t Tag) CanonicalScript() string {
	if t.Script != "" {
		return t.Script
	}
	return LikelyScript(t.Lang, t.Region)
}

// CanonicalRegion returns t.Region if present, else CLDR's likely region for t.Lang and script.
func (t Tag) CanonicalRegion() string {
	if t.Region != "" {
		return t.Region
	}
	return LikelyRegion(t.Lang, t.CanonicalScript())
}

// LikelyScript returns CLDR's likely script for lang and optional region,
// by likelySubtags: lang's in region, else lang's, else Latin.
func LikelyScript(lang, region string) string {
	v := likelyOf(lang, region)
	if v == "" {
		return "Latn"
	}
	script, _, _ := strings.Cut(v, "-")
	return script
}

// LikelyRegion returns CLDR's likely region for lang and optional script,
// by likelySubtags: lang's in script, else lang's, else "".
func LikelyRegion(lang, script string) string {
	_, region, _ := strings.Cut(likelyOf(lang, script), "-")
	return region
}

// likelyOf is the likely script and region of lang with sub, a script
// or a region, else of lang alone, as "Latn-US"; "" for a language
// likelySubtags does not have.
func likelyOf(lang, sub string) string {
	at := func(key string) string {
		if i, ok := slices.BinarySearch(likelyKeys[:], key); ok {
			return likelyValues[i]
		}
		return ""
	}
	if sub != "" {
		if v := at(lang + "-" + sub); v != "" {
			return v
		}
	}
	return at(lang)
}

// ParentLocale returns the CLDR parent locale of lang, or "" after the base
// language (or a non-default script root such as zh-Hant).
func ParentLocale(lang string) string {
	t, ok := ParseTag(lang)
	if !ok || t.Lang == "und" {
		return ""
	}
	switch t.Lang {
	case "en":
		if t.Region != "" && t.Script == "" {
			switch t.Region {
			case "001":
				return "en"
			case "150":
				return "en-001"
			case "US", "AS", "BI", "GU", "MH", "MP", "PR", "UM", "VI":
				return "en"
			case "AT", "BE", "CH", "CY", "CZ", "DE", "DK", "EE", "ES", "FI", "FR", "HU", "IT", "LT", "LU", "LV", "NL", "NO", "PL", "PT", "RO", "SE", "SI", "SK":
				return "en-150"
			default:
				return "en-001"
			}
		}
	case "zh":
		if t.Region != "" {
			if t.Script == "Hant" || (t.Script == "" && (t.Region == "TW" || t.Region == "HK" || t.Region == "MO")) {
				if t.Region == "MO" && t.Script == "Hant" {
					return "zh-Hant-HK"
				}
				return "zh-Hant"
			}
			if t.Script == "Hans" {
				return "zh-Hans"
			}
			return "zh-Hans"
		}
		if t.Script == "Hant" {
			return ""
		}
		if t.Script == "Hans" {
			return "zh"
		}
		return ""
	case "pt":
		if t.Region != "" && t.Script == "" {
			switch t.Region {
			case "AO", "CH", "CV", "GQ", "GW", "LU", "MO", "MZ", "ST", "TL":
				return "pt-PT"
			}
			return "pt"
		}
	case "es":
		if t.Region != "" && t.Script == "" {
			switch t.Region {
			case "419", "ES", "EA", "IC", "GQ", "PH":
				return "es"
			default:
				return "es-419"
			}
		}
	}
	if t.Region != "" {
		if t.Script != "" {
			return t.Lang + "-" + t.Script
		}
		return t.Lang
	}
	if t.Script != "" {
		if t.Script != LikelyScript(t.Lang, "") {
			return ""
		}
		return t.Lang
	}
	return ""
}

// MatchCatalog selects the best supported language in langs for locale, or
// langs[0] when no supported language matches with high confidence.
func MatchCatalog(langs []string, locale string) string {
	if len(langs) == 0 {
		return ""
	}
	want, ok := ParseTag(locale)
	if !ok || want.Lang == "und" {
		return langs[0]
	}
	wantScript := want.CanonicalScript()
	wantRegion := want.CanonicalRegion()
	wantAnc := ancestors(want)

	bestIdx := -1
	bestScore := 1000
	for i, cand := range langs {
		ct, ok := ParseTag(cand)
		if !ok || ct.Lang != want.Lang {
			continue
		}
		cScript := ct.CanonicalScript()
		if cScript != wantScript {
			continue
		}
		cRegion := ct.CanonicalRegion()
		var score int
		switch {
		case cand == locale:
			score = 0
		case ct.Region == want.Region && ct.Script == want.Script:
			score = 1
		case cRegion == wantRegion:
			if ct.Region != "" {
				score = 2
			} else {
				score = 3
			}
		case ct.Region != "" && shareNonRootParent(wantAnc, ancestors(ct)):
			// E.g. en-AU matches en-GB via shared parent en-001 better than en (en-US).
			score = 4
		case ct.Region == "":
			// Language (or language+script) catch-all such as de for de-CH or zh-Hant for zh-HK.
			score = 5
		default:
			score = 6
		}
		if score < bestScore {
			bestScore = score
			bestIdx = i
		}
	}
	if bestIdx >= 0 {
		return langs[bestIdx]
	}
	return langs[0]
}

func ancestors(t Tag) []string {
	var out []string
	cur := t.Lang
	if t.Script != "" {
		cur += "-" + t.Script
	}
	if t.Region != "" {
		cur += "-" + t.Region
	}
	for cur != "" {
		out = append(out, cur)
		cur = ParentLocale(cur)
	}
	return out
}

func shareNonRootParent(a, b []string) bool {
	for _, x := range a {
		if !strings.Contains(x, "-") {
			continue
		}
		if slices.Contains(b, x) {
			return true
		}
	}
	return false
}

func isASCIIAlpha(s string) bool {
	for i := range len(s) {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return false
		}
	}
	return len(s) > 0
}

func isASCIIDigit(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

func isASCIIAlnum(s string) bool {
	for i := range len(s) {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return len(s) > 0
}
