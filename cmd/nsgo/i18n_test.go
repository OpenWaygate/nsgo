package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseMessage(t *testing.T) {
	for src, want := range map[string]string{
		"Hello, {name}!":                                 `[text "Hello, " arg name text "!"]`,
		"Use '{braces}' and don't":                       `[text "Use {braces} and don't"]`,
		"It''s {n, number, percent}":                     `[text "It's " arg n number percent]`,
		"{n, plural, =0 {none} one {# x} other {'#' #}}": `[plural n =0[text "none"] one[pound text " x"] other[text "# " pound]]`,
		"{g, select, female {She} other {They}}":         `[select g female[text "She"] other[text "They"]]`,
		"{n, plural, offset:1 other {#}}":                `[plural n other[pound]]`,
		"{d, date, short} {d, time} {d, date, ::yMMMd}":  `[arg d date short text " " arg d time text " " arg d date ::yMMMd]`,
		"{n, number, ::.00 group-off}":                   `[arg n number ::.00 group-off]`,
	} {
		parts, err := parseMessage(src)
		if err != nil {
			t.Errorf("%q: %v", src, err)
			continue
		}
		if got := dumpParts(parts); got != want {
			t.Errorf("%q:\n got %s\nwant %s", src, got, want)
		}
	}
	for src, want := range map[string]string{
		"{n, plural, one {x}}":                   "no other case",
		"{n, plural, lots {x} other {y}}":        "not a plural category",
		"{d, date, shortish}":                    "date style",
		"{d, date, ::yMMMQ}":                     "date skeleton",
		"{n, number, ::currency/EUR}":            "not supported",
		"{n":                                     "want",
		"a } b":                                  "unexpected }",
		"{n, plural, one {x} one {y} other {z}}": "twice",
	} {
		if _, err := parseMessage(src); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: error %v, want one saying %q", src, err, want)
		}
	}
}

func dumpParts(parts []msgPart) string {
	var out []string
	for _, p := range parts {
		switch p := p.(type) {
		case msgText:
			out = append(out, "text "+strconvQuote(string(p)))
		case msgPound:
			out = append(out, "pound")
		case msgArg:
			out = append(out, strings.TrimSpace("arg "+p.name+" "+p.kind+" "+p.style))
		case msgChoice:
			s := p.kind + " " + p.name
			for _, c := range p.cases {
				s += " " + c.key + dumpParts(c.parts)
			}
			out = append(out, s)
		}
	}
	return "[" + strings.Join(out, " ") + "]"
}

func strconvQuote(s string) string { return `"` + s + `"` }

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCatalogDiagnostics(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"en.yaml": `
files: "{count, plural, one {# file} few {# files} other {# files}}"
name: "{who}"
FooBar: x
fooBar: y
counted:
  message: "{n, plural, other {#}}"
  placeholders:
    n: {type: String}
unused:
  message: plain
  placeholders:
    extra: {}
when:
  message: "{d, date} {d, plural, other {#}}"
`,
		"de.yaml": `
files: "{count, plural, other {# Dateien}} {other}"
extra: "Mehr"
`,
		"EN-gb.yaml": `name: x`,
		"ru.yaml":    `files: "{count, plural, one {# файл} other {# файлов}}"`,
	})
	_, ds := loadCatalog(dir, "en")
	var errs, warns []string
	for _, d := range ds {
		if d.warn {
			warns = append(warns, d.String())
		} else {
			errs = append(errs, d.String())
		}
	}
	all := strings.Join(errs, "\n")
	for _, want := range []string{
		"not named after a canonical BCP 47 tag (en-GB.yaml)",
		"FooBar and fooBar make functions of the same name",
		"n is a string, which a number or plural cannot count",
		"extra is not a message of en.yaml",
		"{other} is not an argument",
		"d is both a date and a number or a choice",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("no error saying %q in\n%s", want, all)
		}
	}
	all = strings.Join(warns, "\n")
	for _, want := range []string{
		"en has no few plural case",
		"lacks ru's few case",
		"lacks ru's many case",
		"placeholder extra is not in the message",
		"lacks 6 of the source's messages",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("no warning saying %q in\n%s", want, all)
		}
	}
}

// TestCatalogsUpToDate checks the code of NSGo's own catalogs against
// what nsgo i18n writes.
func TestCatalogsUpToDate(t *testing.T) {
	for _, dir := range []string{"../../base/locales", "../../base/textview/locales"} {
		source, app, ok := generatedCatalog(dir)
		if !ok {
			t.Errorf("%s: no generated catalog", dir)
			continue
		}
		c, ds := loadCatalog(dir, source)
		c.app = app
		if err := ds.err(); err != nil {
			t.Fatal(err)
		}
		code, err := c.generate()
		if err != nil {
			t.Fatal(err)
		}
		old, _ := os.ReadFile(filepath.Join(dir, genFile))
		if string(old) != string(code) {
			t.Errorf("%s is out of date: run go generate ./...", filepath.Join(dir, genFile))
		}
	}
}

// TestCatalogApp writes an app's catalogs, which supply base's, and runs
// a test of the code in the app's module.
func TestCatalogApp(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a module")
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	sum, err := os.ReadFile(filepath.Join(root, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27.3\n\nrequire github.com/nsgo-dev/nsgo v0.0.0\n\nreplace github.com/nsgo-dev/nsgo => " + root + "\n",
		"go.sum": string(sum),
		"app.go": "package app\n\nimport _ \"example.com/app/locales\"\n",
		"locales/en.yaml": `
filesSelected:
  message: "{count, plural, =0 {No files selected} one {# file selected} other {# files selected}}"
  description: The status bar, while files are selected.
greeting: "Hello, {name}!"
replied: "{gender, select, female {She} male {He} other {They}} replied."
guests: "{n, plural, offset:1 =0 {Nobody} =1 {{host}} one {{host} and # other} other {{host} and # others}}"
place: "You came {n, selectordinal, one {#st} two {#nd} few {#rd} other {#th}}"
progress: "{done, number, percent} done"
quoted: "Use '{braces}' and don't"
positional: "{0} of {1}"
type: "{type} {string}"
object:
  message: "Item {item}"
  placeholders:
    item: {type: Object}
ratio:
  message: "Ratio {r}"
  placeholders:
    r: {type: double}
due: "Due {d, date, medium} at {d, time, short}"
month: "{d, date, ::yMMMM}"
sent:
  message: "Sent {at}"
  placeholders:
    at: {type: DateTime}
fixed:
  message: "{n, number, ::.00} or {n, number, ::group-off}"
  placeholders:
    n: {type: double}
`,
		"locales/de.yaml": `
filesSelected: "{count, plural, =0 {Keine Dateien ausgewählt} one {# Datei ausgewählt} other {# Dateien ausgewählt}}"
greeting: "Hallo, {name}!"
github.com/nsgo-dev/nsgo/base/locales:
  sortBy: "Nach {column} sortieren"
  diffExpandAll: "Alle aufklappen"
  calendarMonth: "Monat: {d, date, ::yMMMM}"
  calendarMonthName: "Monat: {d, date, ::MMM}, {d, time, short}"
  calendarWeekday: "Tag: {d, date, ::EEEEE}"
`,
		"locales/en-GB.yaml": `greeting: "Hiya, {name}!"`,
		"locales/ar.yaml": `
due: "{d, date, medium}"
github.com/nsgo-dev/nsgo/base/locales:
  calendarWeekday: "يوم"
`,
		"locales/en.yaml.txt": "",
		"app_test.go": `package app

import (
	"testing"
	"time"

	"example.com/app/locales"
	baselocales "github.com/nsgo-dev/nsgo/base/locales"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/nsgotest"
)

func TestMessages(t *testing.T) {
	en, de := locales.In("en-US"), locales.In("de-CH")
	day := time.Date(2026, 1, 5, 13, 7, 0, 0, time.UTC)
	for _, c := range []struct{ got, want string }{
		{en.FilesSelected(0), "No files selected"},
		{en.FilesSelected(1), "1 file selected"},
		{en.FilesSelected(1234), "1,234 files selected"},
		{de.FilesSelected(1234), "1.234 Dateien ausgewählt"},
		{de.Greeting("Ada"), "Hallo, Ada!"},
		{de.Replied("female"), "She replied."},
		{locales.In("en-AU").Greeting("Ada"), "Hiya, Ada!"},
		{locales.In("en-AU").FilesSelected(2), "2 files selected"},
		{locales.In("fr").Greeting("Ada"), "Hello, Ada!"},
		{en.Replied("male"), "He replied."},
		{en.Replied(""), "They replied."},
		{en.Guests(0, "Ada"), "Nobody"},
		{en.Guests(1, "Ada"), "Ada"},
		{en.Guests(2, "Ada"), "Ada and 1 other"},
		{en.Guests(3, "Ada"), "Ada and 2 others"},
		{en.Place(22), "You came 22nd"},
		{en.Place(11), "You came 11th"},
		{en.Progress(0.25), "25% done"},
		{en.Quoted(), "Use {braces} and don't"},
		{en.Positional("1", "2"), "1 of 2"},
		{en.Type("a", "b"), "a b"},
		{en.Object(true), "Item true"},
		{en.Ratio(1.5), "Ratio 1.5"},
		{en.Due(day), "Due Jan 5, 2026 at 1:07 PM"},
		{de.Due(day), "Due Jan 5, 2026 at 1:07 PM"},
		{locales.In("ar-EG").Due(day), "05\u200f/01\u200f/2026"},
		{en.Month(day), "January 2026"},
		{en.Sent(day), "Sent 1/5/26, 1:07 PM"},
		{en.Fixed(1234.5), "1,234.50 or 1234.5"},
		{locales.In("en-XA").Greeting("Ada"), "[Ĥéĺĺó, Ada! ~~~]"},
		{locales.In("en-XA").Quoted(), "[Úśé {ƀŕáćéś} áńď ďóń'ť ~~~~~~~~]"},
		{locales.In("ar-XB").Positional("1", "2"), "\u200f1\u200f \u200f\u202eof\u202c\u200f \u200f2\u200f"},
		{baselocales.In("en-XA").SortBy("Name"), "[Śóŕť ƀý Name ~~~]"},
		{baselocales.In("de-AT").SortBy("Name"), "Nach Name sortieren"},
		{baselocales.In("de-AT").DiffExpandAll(), "Alle aufklappen"},
		{baselocales.In("de-AT").CalendarMonth(day), "Monat: Januar 2026"},
		{baselocales.In("de-AT").CalendarMonthName(day), "Monat: Jan, 13:07"},
		{baselocales.In("de-AT").CalendarWeekday(day), "Tag: M"},
		{baselocales.In("ar").CalendarWeekday(day), "يوم"},
		{baselocales.In("fr").DiffExpandAll(), "Expand all"},
		{baselocales.In("zh-CN").SortBy("名称"), "按名称排序"},
		{baselocales.In("fr").SortBy("Nom"), "Sort by Nom"},
	} {
		if c.got != c.want {
			t.Errorf("got %q, want %q", c.got, c.want)
		}
	}
	if got := locales.Catalog.Languages(); len(got) != 4 || got[0] != "en" {
		t.Errorf("languages %v", got)
	}
}

// A supplied time follows the hour cycle the user set, as the package's own do.
func TestSuppliedHours(t *testing.T) {
	day := time.Date(2026, 1, 5, 13, 7, 0, 0, time.UTC)
	for _, c := range []struct {
		locale, hc, want string
	}{
		{"de-AT", "", "Monat: Jan, 13:07"},
		{"de-AT", "h12", "Monat: Jan, 1:07 PM"},
		{"en-US", "", "Jan"},
		{"en-US", "h23", "Jan"},
	} {
		var got, own string
		nsgotest.Start(t, func(cx *core.Scope) core.Node {
			got = baselocales.CalendarMonthName(cx, day)
			own = locales.Sent(cx, day)
			return core.View{}
		}, nsgotest.Environment(core.Environment{Locale: c.locale, LocaleSettings: core.LocaleSettings{HourCycle: c.hc}}))
		if got != c.want {
			t.Errorf("%s with %q hours: %q, want %q", c.locale, c.hc, got, c.want)
		}
		if c.locale == "en-US" && c.hc == "h23" && own != "Sent 1/5/26, 13:07" {
			t.Errorf("the app's own message with h23 hours: %q", own)
		}
	}
}
`,
	})
	// The module requires what NSGo's go.mod does once go adds it.
	t.Setenv("GOFLAGS", "-mod=mod")
	t.Setenv("GOWORK", "off")
	p := &project{Dir: dir}
	p.I18n.Dir, p.I18n.Source = filepath.Join(dir, "locales"), "en"
	ctx := context.Background()
	if err := p.prepareCatalogs(ctx, false, "./..."); err != nil {
		t.Fatal(err)
	}
	if err := p.prepareCatalogs(ctx, true, "./..."); err != nil {
		t.Errorf("check after writing: %v", err)
	}
	code, _ := os.ReadFile(filepath.Join(dir, "locales", genFile))
	if err := os.WriteFile(filepath.Join(dir, "locales", genFile), bytes.ReplaceAll(code, []byte("\n"), []byte("\r\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := p.prepareCatalogs(ctx, true, "./..."); err != nil {
		t.Errorf("check after a CRLF checkout: %v", err)
	}
	if source, app, ok := generatedCatalog(filepath.Join(dir, "locales")); !ok || !app || source != "en" {
		t.Errorf("a CRLF checkout of the app's catalogs reads as source %q, app %v, ok %v", source, app, ok)
	}
	for _, want := range []string{
		"i18n.SetApp(Catalog)", `baselocales.Supply("de"`, "func Type(cx *core.Scope, type_ string, string_ string) string",
		// Messages with dates take the hour cycle; others keep their parameters alone, and one that writes no date makes no Messages.
		"CalendarMonth: func(hc string, d time.Time) string {\n\t\t\tmsgs := Messages{hc: hc}\n",
		"SortBy: func(column string) string {\n\t\t\treturn ",
		"CalendarWeekday: func(hc string, d time.Time) string {\n\t\t\treturn ",
	} {
		if !strings.Contains(string(code), want) {
			t.Errorf("generated code lacks %q", want)
		}
	}
	cmd := exec.Command("go", "test", "./...")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go test: %v\n%s\n%s", err, out, code)
	}

	// A message changed makes the code out of date.
	writeFiles(t, dir, map[string]string{"locales/en-GB.yaml": `greeting: "Hello there, {name}!"`})
	if err := p.prepareCatalogs(ctx, true, "./..."); err == nil || !strings.Contains(err.Error(), "out of date") {
		t.Errorf("check after a change: %v", err)
	}
}

func TestCatalogCoverage(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	widgets := filepath.Join(dir, "widgets/locales")
	const widgetsPath = "example.com/app/widgets/locales"
	writeFiles(t, dir, map[string]string{
		"go.mod":                  "module example.com/app\n",
		"locales/en.yaml":         "title: Example\n",
		"locales/de.yaml":         "title: Beispiel\n" + widgetsPath + ":\n  open: Öffnen\n  close: Schließen\n  clear: Leeren\n",
		"locales/fr.yaml":         "title: Exemple\n" + widgetsPath + ":\n  close: Fermer\n  clear: \"\"\n",
		"locales/ja.yaml":         "title: 例\n",
		"locales/pt-BR.yaml":      "title: Exemplo\n" + widgetsPath + ":\n  open: Abrir\n",
		"widgets/locales/en.yaml": "open: Open\nclose: Close\nclear: Clear\n",
		"widgets/locales/fr.yaml": "open: Ouvrir\n",
		"widgets/locales/pt.yaml": "close: Fechar\nclear: Limpar\n",
	})
	if err := generateCatalog(ctx, widgets, "en"); err != nil {
		t.Fatal(err)
	}
	pkgs := []goPackage{
		{importPath: "example.com/app/locales", dir: filepath.Join(dir, "locales"), main: true},
		{importPath: widgetsPath, dir: widgets, main: true},
	}
	for _, mode := range []string{"", "warn", "off", "mute"} {
		t.Run(mode, func(t *testing.T) {
			yaml := "name: Coverage\n"
			if mode != "" {
				yaml += "i18n: {coverage: " + mode + "}\n"
			}
			writeFiles(t, dir, map[string]string{"nsgo.yaml": yaml})
			p, err := load(dir)
			if mode == "mute" {
				if err == nil || !strings.Contains(err.Error(), `i18n.coverage is "mute"`) {
					t.Fatalf("invalid coverage: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			out := captureStderr(t, func() {
				_, err = p.writeCatalogs(ctx, pkgs, false)
			})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out, "lacks 2 of the source's messages") {
				t.Errorf("catalog diagnostics missing with coverage %q:\n%s", mode, out)
			}
			coverage := strings.Count(out, "the app's catalogs can supply")
			if mode == "off" {
				if coverage != 0 {
					t.Errorf("coverage warnings not suppressed:\n%s", out)
				}
				return
			}
			if coverage != 2 || !strings.Contains(out, "in fr, falls back to en for: clear;") ||
				!strings.Contains(out, "has no ja, so says en there;") {
				t.Errorf("want a missing French key and missing Japanese locale only:\n%s", out)
			}
		})
	}
}

func TestCatalogInternalVisibility(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	const (
		modulePath = nsgoModule + "-app" // Not a child of nsgoModule.
		appDir     = "widgets/internal/tools-extra/locales"
		localDir   = "widgets/internal/tools-extra/internal"
		hiddenDir  = "widgets/internal/tools/internal/locales"
		localPath  = modulePath + "/" + localDir
		hiddenPath = modulePath + "/" + hiddenDir
		devPath    = nsgoModule + "/internal/dev/locales"
		publicPath = nsgoModule + "/base/locales"
	)
	const german = "title: Beispiel\n"
	writeFiles(t, dir, map[string]string{
		"go.mod":               "module " + modulePath + "\n",
		appDir + "/en.yaml":    "title: Example\n",
		appDir + "/de.yaml":    german,
		localDir + "/en.yaml":  "open: Open\n",
		hiddenDir + "/en.yaml": "open: Open\n",
	})
	for _, subdir := range []string{localDir, hiddenDir} {
		if err := generateCatalog(ctx, filepath.Join(dir, subdir), "en"); err != nil {
			t.Fatal(err)
		}
	}
	p := &project{Config: projectcfg.Config{Dir: dir}}
	p.I18n.Dir, p.I18n.Source = filepath.Join(dir, appDir), "en"
	pkgs := []goPackage{
		{importPath: modulePath + "/" + appDir, dir: p.I18n.Dir, main: true},
		{importPath: localPath, dir: filepath.Join(dir, localDir), main: true},
		{importPath: hiddenPath, dir: filepath.Join(dir, hiddenDir), main: true},
		{importPath: devPath, dir: "../../internal/dev/locales"},
		{importPath: publicPath, dir: "../../base/locales"},
	}
	var err error
	out := captureStderr(t, func() { _, err = p.writeCatalogs(ctx, pkgs, false) })
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(out, "has no de, so says en there;") != 2 ||
		!strings.Contains(out, "under the key "+publicPath) || !strings.Contains(out, "under the key "+localPath) ||
		strings.Contains(out, "under the key "+devPath) || strings.Contains(out, "under the key "+hiddenPath) {
		t.Errorf("want coverage warnings only for the two importable catalogs:\n%s", out)
	}

	const override = german + localPath + ":\n  open: Öffnen\n"
	writeFiles(t, dir, map[string]string{appDir + "/de.yaml": override})
	out = captureStderr(t, func() { _, err = p.writeCatalogs(ctx, pkgs, false) })
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "under the key "+localPath) {
		t.Errorf("the supplied German text should cover the internal catalog:\n%s", out)
	}
	generated := filepath.Join(p.I18n.Dir, genFile)
	valid, err := os.ReadFile(generated)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(valid, []byte(`"`+localPath+`"`)) ||
		!bytes.Contains(valid, []byte(`.Supply("de"`)) || !bytes.Contains(valid, []byte(`"open": "Öffnen"`)) {
		t.Fatalf("generated catalog did not supply the allowed internal translation:\n%s", valid)
	}

	for _, denied := range []struct{ path, key string }{{devPath, "appFailed"}, {hiddenPath, "open"}} {
		t.Run(denied.path, func(t *testing.T) {
			writeFiles(t, dir, map[string]string{appDir + "/de.yaml": override + denied.path + ":\n  " + denied.key + ": Verboten\n"})
			captureStderr(t, func() { _, err = p.writeCatalogs(ctx, pkgs, false) })
			want := filepath.Join(p.I18n.Dir, "de.yaml") + ":4: cannot supply " + denied.path
			if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "internal package") {
				t.Errorf("want a YAML-line error naming the inaccessible catalog: %v", err)
			}
			got, err := os.ReadFile(generated)
			if err != nil || !bytes.Equal(got, valid) {
				t.Fatalf("invalid override changed the previously generated Go: %v\n%s", err, got)
			}
		})
	}
}

func TestTranslationTimeSignature(t *testing.T) {
	params := []param{{name: "d", typ: "time.Time"}}
	if got := translationSignature(params); got != "hc string, d time.Time" {
		t.Fatalf("translationSignature = %q", got)
	}
	if got := translationArguments(params); got != "msgs.hc, d" {
		t.Fatalf("translationArguments = %q", got)
	}
	plain := []param{{name: "name", typ: "string"}}
	if got := translationSignature(plain); got != "name string" {
		t.Fatalf("plain translationSignature = %q", got)
	}
	if got := translationArguments(plain); got != "name" {
		t.Fatalf("plain translationArguments = %q", got)
	}
}

func TestLacksModule(t *testing.T) {
	for _, c := range []struct {
		err  string
		want bool
	}{
		{"missing go.sum entry for module providing package github.com/yuin/goldmark (imported by github.com/nsgo-dev/nsgo/base/textview); to add:", true},
		{"no required module provides package example.com/x; to add it:", true},
		{"go: updates to go.mod needed; to update it:\n\tgo mod tidy", true},
		{"cannot find package \"fmtx\" in GOROOT", false},
		{"", false},
	} {
		if got := lacksModule(c.err); got != c.want {
			t.Errorf("lacksModule(%q) = %v, want %v", c.err, got, c.want)
		}
	}
}
