package main

import (
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestCLIProcess lets the real main reject arguments in a subprocess, before loading a project, opening a browser, building or starting an MCP server.
func TestCLIProcess(t *testing.T) {
	if os.Getenv("NSGO_CLI_PROCESS") != "1" {
		return
	}
	i := slices.Index(os.Args, "--")
	if i < 0 {
		t.Fatal("missing command arguments")
	}
	os.Args = append([]string{"nsgo"}, os.Args[i+1:]...)
	main()
	os.Exit(0)
}

func TestCommandsRefuseTrailingArguments(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"build", "missing-app", "-target", "web"}, "directory: nsgo build -target"},
		{[]string{"dev", "missing-app", "--target=web"}, "directory: nsgo dev -target=web"},
		{[]string{"mcp", "missing-app", "-target", "web"}, "directory: nsgo mcp -target"},
		{[]string{"check", "missing-app", "-target", "all"}, "directory: nsgo check -target"},
		{[]string{"test", "missing-app", "-target", "web"}, "directory: nsgo test -target"},
		{[]string{"test", ".", "./cmd/...", "-target", "web"}, `directory: nsgo test -target "web" "." "./cmd/..."`},
		{[]string{"test", "missing-app", "--", "-test.target=web"}, "directory: nsgo test -target=web"},
		{[]string{"test", "--", "-target", "web"}, "directory: nsgo test -target"},
		{[]string{"test", "missing.fake", "-v", "./extra"}, `takes package patterns before its flags, not "./extra" after them`},
		{[]string{"test", "--", "-v", "./extra"}, `takes package patterns before its flags, not "./extra" after them`},
		{[]string{"init", "missing-app", "-name", "Name"}, "directory: nsgo init -name"},
		{[]string{"init", "-list", "app"}, "-list takes only -template"},
		{[]string{"init", "platformer2d", "missing-app", "-name", "Name"}, `directory: nsgo init -name "Name" "platformer2d" "missing-app"`},
		{[]string{"init", "platformer2d", "app", "extra"}, "init: takes at most 2 arguments, not \"extra\" as well"},
		{[]string{"init", "-template", "platformer2d", "go", "app"}, "not both"},
		{[]string{"init", "-list", "-name", "Name"}, "-list takes only -template"},
		{[]string{"init", "-list", "-module", "example.com/app"}, "-list takes only -template"},
		{[]string{"i18n", "missing-app", "-source", "en"}, "directory: nsgo i18n -source"},
		{[]string{"publish", "missing-app", "-store", "all"}, "directory: nsgo publish -store"},
		{[]string{"publish", "vitals", "missing-app", "-store", "play"}, "directory: nsgo publish vitals -store"},
		{[]string{"publish", "reports", "missing-app", "-store", "appstore"}, "directory: nsgo publish reports -store"},
		{[]string{"publish", "release", "missing-app", "-store", "all"}, "directory: nsgo publish release -store"},
		{[]string{"build", "first", "second"}, "takes one path"},
		{[]string{"dev", "first", "second"}, "takes one path"},
		{[]string{"mcp", "first", "second"}, "takes one path"},
		{[]string{"check", "first", "second"}, "takes one path"},
		{[]string{"doctor", "extra"}, "takes no positional arguments"},
		{[]string{"keygen", "extra"}, "takes no positional arguments"},
		{[]string{"certify", "-key", "k"}, "run nsgo tsx certify"},
		{[]string{"verify", "app.nsgopkg"}, "run nsgo tsx verify"},
		{[]string{"fetch", "-target", "linux_x64", "extra"}, "takes no positional arguments"},
		{[]string{"fetch"}, "fetch: set -target"},
		{[]string{"fetch", "-target", "linux_x64,unknown"}, `unknown target "unknown"`},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			cmd := exec.Command(exe, append([]string{"-test.run=^TestCLIProcess$", "--"}, tc.args...)...)
			cmd.Dir = t.TempDir()
			// NSGO_DELEGATED=1 names the command nsgo wherever the test binary lives.
			cmd.Env = append(os.Environ(), "NSGO_CLI_PROCESS=1", "NSGO_DELEGATED=1")
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), tc.want) {
				t.Fatalf("exit %v, output %s; want a failure containing %q", err, out, tc.want)
			}
		})
	}
}

// The flags-order error names the command as it was called: go tool nsgo for the module's tool, nsgo for an installed one (#2420).
func TestMisplacedFlagsNameTheCommand(t *testing.T) {
	t.Setenv("NSGO_DELEGATED", "")
	t.Cleanup(func() { executable = os.Executable })
	for exe, want := range map[string]string{
		filepath.Join("/home/ada/.cache/go-build", "ab", strings.Repeat("ab", 32)+"-d", "nsgo"): "build: flags go before the directory: go tool nsgo build -target \"web\" \"app\"",
		filepath.Join("/home/ada/.local/bin", "nsgo"):                                           "build: flags go before the directory: nsgo build -target \"web\" \"app\"",
	} {
		executable = func() (string, error) { return exe, nil }
		fs := flag.NewFlagSet("build", flag.ContinueOnError)
		fs.String("target", "", "")
		if err := misplacedFlags(fs, []string{"app"}, []string{"-target", "web"}, nil); err == nil || err.Error() != want {
			t.Errorf("from %s: %v, want %q", exe, err, want)
		}
	}
	executable = func() (string, error) { return filepath.Join("/home/ada/.local/bin", "nsgo"), nil }
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.String("target", "", "")
	const wantMulti = `test: flags go before the directory: nsgo test -target "web" "." "./cmd/..."`
	if err := misplacedFlags(fs, []string{".", "./cmd/..."}, []string{"-target", "web"}, nil); err == nil || err.Error() != wantMulti {
		t.Errorf("multiple patterns: %v, want %q", err, wantMulti)
	}
}

func TestTestArgumentsKeepGoTestFlags(t *testing.T) {
	for _, tc := range []struct {
		args     []string
		patterns []string
		rest     []string
	}{
		{[]string{"-target", "web", "app", "--", "-short"}, []string{"app"}, []string{"-short"}},
		{[]string{"--", "-short", "-count=2"}, nil, []string{"-short", "-count=2"}},
		{[]string{"app", "--", "-short"}, []string{"app"}, []string{"-short"}},
		{[]string{"app", "-count", "2"}, []string{"app"}, []string{"-count", "2"}},
		{[]string{"app", "--", "-args", "-target", "custom"}, []string{"app"}, []string{"-args", "-target", "custom"}},
		{[]string{"app", "--", "-update=--target=custom"}, []string{"app"}, []string{"-update=--target=custom"}},
		// go test owns these too, so after the patterns they are its flags, not misplaced ones.
		{[]string{"--", "-timeout=20m", "-run", "TestOne"}, nil, []string{"-timeout=20m", "-run", "TestOne"}},
		{[]string{"app", "-test.bench=.", "-trace", "trace.out"}, []string{"app"}, []string{"-test.bench=.", "-trace", "trace.out"}},
		{[]string{"-ldflags", "-X a.b=c", "app", "-ldflags", "-X a.b=d"}, []string{"app"}, []string{"-ldflags", "-X a.b=d"}},
		{[]string{"-target", "web", "app", "--", "-failfast"}, []string{"app"}, []string{"-failfast"}},
		{[]string{"app", "--", "-failfast"}, []string{"app"}, []string{"-failfast"}},
		{[]string{"--", "-failfast"}, nil, []string{"-failfast"}},
		{[]string{"app", "--", "-v"}, []string{"app"}, []string{"-v"}},
		{[]string{"--", "-v"}, nil, []string{"-v"}},
	} {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		fs.String("target", "", "")
		fs.String("run", "", "")
		fs.Duration("timeout", 0, "")
		fs.String("bench", "", "")
		fs.Bool("failfast", false, "")
		fs.Bool("trace", false, "")
		fs.Bool("v", false, "")
		fs.String("ldflags", "", "")
		if err := parseCommand(fs, tc.args, -1); err != nil {
			t.Fatal(err)
		}
		if patterns, rest := splitTestArgs(fs.Args()); !slices.Equal(patterns, tc.patterns) || !slices.Equal(rest, tc.rest) {
			t.Errorf("%q: patterns=%q flags=%q, want %q %q", tc.args, patterns, rest, tc.patterns, tc.rest)
		}
	}
}

// A shard of the suite names the packages it tests, so test takes go package patterns rather than one directory.
func TestTestTakesPackagePatterns(t *testing.T) {
	var o testOptions
	fs := testFlagSet(&o)
	if err := parseCommand(fs, []string{".", "./cmd/...", "./ui/...", "--", "-short"}, -1); err != nil {
		t.Fatal(err)
	}
	patterns, rest := splitTestArgs(fs.Args())
	if !slices.Equal(patterns, []string{".", "./cmd/...", "./ui/..."}) || !slices.Equal(rest, []string{"-short"}) {
		t.Fatalf("patterns=%q forwarded=%q", patterns, rest)
	}
}

// testsOwnDir takes an app's directory, a plugin's entry, or another Go module's directory whole, and leaves the current module's packages to their patterns.
func TestTestEntryTakesAnAppButNotAModule(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod":            "module rootmod\n\ngo 1.26\n",
		"pkg/pkg.go":        "package pkg\n",
		"app/nsgo.yaml":     "name: App\n",
		"app/App.fake":      "",
		"pkg/pkg_test.go":   "package pkg\n",
		"nested/go.mod":     "module nestedmod\n\ngo 1.26\n",
		"nested/sub/sub.go": "package sub\n",
	})
	writeFiles(t, outside, map[string]string{
		"go.mod": "module outsidemod\n\ngo 1.26\n",
	})
	t.Chdir(dir)
	for _, tc := range []struct {
		path string
		want bool
	}{
		{".", false},
		{"./pkg", false},
		{"./pkg/...", false},
		{"./missing", false},
		{"./app", true},
		{"./app/...", true},
		{"./app/App.fake", true},
		{"./app/Missing.fake", false},
		{"./pkg/pkg_test.go", false},
		{"./nested", true},
		{"./nested/sub", true},
		{outside, true},
	} {
		if got := testsOwnDir(tc.path); got != tc.want {
			t.Errorf("testsOwnDir(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestHeadlessCLIFlagsWithoutDirectory(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod": "module headlessflags\n\ngo 1.26\n",
		"flags_test.go": `package fixture
import ("os"; "testing")
func TestShort(t *testing.T) {
 if !testing.Short() { t.Fatal("short was not forwarded") }
 if err := os.WriteFile(os.Getenv("NSGO_CLI_MARK"), []byte("short"), 0600); err != nil { t.Fatal(err) }
}
`,
	})
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	mark := filepath.Join(dir, "mark")
	cmd := exec.Command(exe, "-test.run=^TestCLIProcess$", "--", "test", "--", "-short", "-count=1", "-timeout=5m", "-run=^TestShort$")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "NSGO_CLI_PROCESS=1", "NSGO_CLI_MARK="+mark)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("test -- -short -timeout -run: %v\n%s", err, out)
	}
	if got, err := os.ReadFile(mark); err != nil || string(got) != "short" {
		t.Fatalf("headless test did not run with -short: %q, %v", got, err)
	}
}

func TestHeadlessCLITimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the test command")
	}
	t.Parallel()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod": "module headlesstimeout\n\ngo 1.26\n",
		"deadline_test.go": `package fixture

import (
	"os"
	"testing"
	"time"
)

var started time.Time

func TestMain(m *testing.M) {
	started = time.Now()
	os.Exit(m.Run())
}

func TestDeadline(t *testing.T) {
	want, err := time.ParseDuration(os.Getenv("NSGO_WANT_TIMEOUT"))
	if err != nil {
		t.Fatal(err)
	}
	deadline, ok := t.Deadline()
	if want == 0 {
		if ok {
			t.Fatalf("got deadline %v, want no deadline", deadline)
		}
	} else if !ok || deadline.Before(started.Add(want)) || deadline.After(time.Now().Add(want)) {
		t.Fatalf("deadline = %v (%v), want %v from the start of testing", deadline, ok, want)
	}
}
`,
	})
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, goflags, want string
		args                []string
	}{
		{"default", "", "10m", []string{"."}},
		{"goflags", "-timeout=7m", "7m", []string{"."}},
		{"explicit", "-timeout=7m", "3m", []string{"-timeout", "3m", "."}},
		{"disabled", "", "0", []string{"-timeout=0", "."}},
		{"forwarded override", "", "5m", []string{"-timeout", "2m", ".", "--", "-timeout=5m"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			args := append([]string{"-test.run=^TestCLIProcess$", "--", "test"}, tc.args...)
			cmd := exec.CommandContext(t.Context(), exe, append(args, "-count=1")...)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS="+tc.goflags, "NSGO_CLI_PROCESS=1", "NSGO_WANT_TIMEOUT="+tc.want)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("nsgo test %v: %v\n%s", tc.args, err, out)
			}
		})
	}
}

// TestHeadlessCLILdflags: test's -ldflags, repeated, adds to nsgo.yaml's build.ldflags in the test binary.
func TestHeadlessCLILdflags(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the test command")
	}
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod":    "module headlessldflags\n\ngo 1.26\n",
		"nsgo.yaml": "name: Stamp\nbuild:\n  ldflags:\n    - -X headlessldflags.fromYAML=yaml\n",
		"stamp.go":  "package stamp\n\nvar fromYAML, fromFlag, fromSecond string\n",
		"stamp_test.go": `package stamp
import ("os"; "testing")
func TestStamp(t *testing.T) {
 if err := os.WriteFile(os.Getenv("NSGO_CLI_MARK"), []byte(fromYAML+"|"+fromFlag+"|"+fromSecond), 0600); err != nil { t.Fatal(err) }
}
`,
	})
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	mark := filepath.Join(dir, "mark")
	cmd := exec.Command(exe, "-test.run=^TestCLIProcess$", "--", "test", "-ldflags", "-X 'headlessldflags.fromFlag=two words'", "-ldflags=-X headlessldflags.fromSecond=2", "--", "-count=1")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "NSGO_CLI_PROCESS=1", "NSGO_CLI_MARK="+mark)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("test -ldflags: %v\n%s", err, out)
	}
	if got, err := os.ReadFile(mark); err != nil || string(got) != "yaml|two words|2" {
		t.Fatalf("the test binary's variables: %q, %v; want yaml|two words|2", got, err)
	}
}

func TestTargetTestFlagsNeverDisappear(t *testing.T) {
	f, err := parseTargetTestFlags([]string{"-short", "-test.count", "2", "--test.cpu=1,2", "-parallel=3", "-fullpath=false", "-failfast"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"-test.count=2", "-test.cpu=1,2", "-test.failfast=true", "-test.fullpath=false", "-test.parallel=3", "-test.short=true"}
	if !slices.Equal(f.args, want) || f.count != 2 || !f.failfast {
		t.Fatalf("flags=%+v, want %q with count=2 and failfast", f, want)
	}
	for _, args := range [][]string{
		{"-race"}, {"-shuffle=on"}, {"-run=TestOne"}, {"-test.timeout=1s"},
		{"-skip=TestOne"}, {"-args", "-custom=one"}, {"-coverprofile=cover.out"}, {"-v=false"},
		{"-short=maybe"}, {"-count"}, {"-count=x"}, {"-parallel=0"}, {"-cpu=1,0"},
	} {
		// A nil project proves the error precedes catalogs, listing, building and device discovery on every target.
		for _, target := range []string{"macos", "linux", "windows", "web", "ios", "tvos_simulator", "watchos_simulator", "android", "harmonyos"} {
			if err := runTests(t.Context(), nil, testOptions{target: target, args: args}); err == nil || !strings.Contains(err.Error(), "test:") {
				t.Errorf("%s %q: %v, want an explicit argument error", target, args, err)
			}
		}
	}
}

// The test command registers -json itself, so nsgo test -json <dir> parses before the directory is split off (#2273).
func TestTestCommandRegistersJSON(t *testing.T) {
	var o testOptions
	fs := testFlagSet(&o)
	if err := parseCommand(fs, []string{"-json", "app"}, -1); err != nil {
		t.Fatal(err)
	}
	if !o.jsonOutput {
		t.Fatal("-json did not reach the test options")
	}
	if patterns, rest := splitTestArgs(fs.Args()); !slices.Equal(patterns, []string{"app"}) || len(rest) != 0 {
		t.Fatalf("patterns=%q flags=%q, want app and no forwarded flags", patterns, rest)
	}
}

// The test command registers -v itself so nsgo test -v <dir> parses before the directory, while still allowing -- -v headless (#2850).
func TestTestCommandRegistersVerbose(t *testing.T) {
	var o testOptions
	fs := testFlagSet(&o)
	if err := parseCommand(fs, []string{"-v", "app"}, -1); err != nil {
		t.Fatal(err)
	}
	if !o.verbose {
		t.Fatal("-v did not reach the test options")
	}
	if patterns, rest := splitTestArgs(fs.Args()); !slices.Equal(patterns, []string{"app"}) || len(rest) != 0 {
		t.Fatalf("patterns=%q flags=%q, want app and no forwarded flags", patterns, rest)
	}
}

func TestHeadlessCLIVerboseOutput(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the test command")
	}
	t.Parallel()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod": "module verbosefixture\n\ngo 1.26\n",
		"verbose_test.go": `package fixture

import (
	"fmt"
	"testing"
)

func TestLogged(t *testing.T) {
	t.Logf("frames=%d\navg=1.25ms", 120)
	fmt.Println("stdout-metric=7")
}

func TestQuiet(t *testing.T) {}

func TestSkipped(t *testing.T) {
	t.Skip("needs hardware")
}

func BenchmarkSample(b *testing.B) {
	for b.Loop() {
	}
	b.Logf("samples=%d", 42)
}
`,
	})
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	runCLI := func(t *testing.T, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), exe, append([]string{"-test.run=^TestCLIProcess$", "--", "test"}, args...)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=", "NSGO_CLI_PROCESS=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("nsgo test %q: %v\n%s", args, err, out)
		}
		return string(out)
	}

	quietOut := runCLI(t, ".", "--", "-count=1")
	for _, hidden := range []string{"frames=120", "stdout-metric=7", "needs hardware"} {
		if strings.Contains(quietOut, hidden) {
			t.Errorf("default output showed %q:\n%s", hidden, quietOut)
		}
	}

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"flag before path", []string{"-v", ".", "--", "-count=1"}},
		{"forwarded -v", []string{".", "--", "-v", "-count=1"}},
		{"forwarded -test.v", []string{".", "--", "-test.v", "-count=1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out := runCLI(t, tc.args...)
			for _, want := range []string{"✓ TestLogged", "frames=120", "avg=1.25ms", "stdout-metric=7", "✓ TestQuiet", "- TestSkipped", "needs hardware"} {
				if !strings.Contains(out, want) {
					t.Errorf("output misses %q:\n%s", want, out)
				}
			}
			// Quiet passing tests print no empty indented line under them.
			if strings.Contains(out, "\n"+margin+"    \n") {
				t.Errorf("output has a blank indented line:\n%s", out)
			}
		})
	}

	// A later forwarded -v=false overrides an earlier -v without breaking go test -json.
	overrideOut := runCLI(t, "-v", ".", "--", "-v=false", "-count=1")
	if strings.Contains(overrideOut, "frames=120") || !strings.Contains(overrideOut, "✓ TestLogged") {
		t.Errorf("-v overridden by -v=false:\n%s", overrideOut)
	}

	// Benchmarks print their result lines always, and b.Logf lines under each repetition with -v.
	benchQuiet := runCLI(t, "-bench", "^BenchmarkSample$", ".", "--", "-benchtime=1x", "-count=2")
	if strings.Count(benchQuiet, "✓ BenchmarkSample-") != 2 || strings.Contains(benchQuiet, "samples=42") {
		t.Errorf("benchmark without -v:\n%s", benchQuiet)
	}
	benchVerbose := runCLI(t, "-v", "-bench", "^BenchmarkSample$", ".", "--", "-benchtime=1x", "-count=2")
	if strings.Count(benchVerbose, "✓ BenchmarkSample-") != 2 || strings.Count(benchVerbose, "samples=42") != 2 {
		t.Errorf("benchmark with -v:\n%s", benchVerbose)
	}
}

// The test command parses -failfast before the directory as its own flag, and still accepts -failfast after the directory or -- as a forwarded go test flag.
func TestTestCommandRegistersFailFast(t *testing.T) {
	var o testOptions
	fs := testFlagSet(&o)
	if err := parseCommand(fs, []string{"-failfast", "app"}, -1); err != nil {
		t.Fatal(err)
	}
	if !o.failfast {
		t.Fatal("-failfast did not reach the test options")
	}
	if patterns, rest := splitTestArgs(fs.Args()); !slices.Equal(patterns, []string{"app"}) || len(rest) != 0 {
		t.Fatalf("patterns=%q flags=%q, want app and no forwarded flags", patterns, rest)
	}
	for _, tc := range []struct {
		args     []string
		target   string
		patterns []string
		rest     []string
	}{
		{[]string{"-target", "web", "app", "--", "-failfast"}, "web", []string{"app"}, []string{"-failfast"}},
		{[]string{"app", "--", "-failfast"}, "", []string{"app"}, []string{"-failfast"}},
		{[]string{"--", "-failfast"}, "", nil, []string{"-failfast"}},
	} {
		var o testOptions
		fs := testFlagSet(&o)
		if err := parseCommand(fs, tc.args, -1); err != nil {
			t.Fatalf("%q: %v", tc.args, err)
		}
		if o.failfast || o.target != tc.target {
			t.Fatalf("%q: options=%+v, want failfast=false target=%q", tc.args, o, tc.target)
		}
		if patterns, rest := splitTestArgs(fs.Args()); !slices.Equal(patterns, tc.patterns) || !slices.Equal(rest, tc.rest) {
			t.Fatalf("%q: patterns=%q flags=%q, want %q %q", tc.args, patterns, rest, tc.patterns, tc.rest)
		}
	}
}

func TestWithTargetFailFast(t *testing.T) {
	base, err := parseTargetTestFlags([]string{"-count=3"})
	if err != nil {
		t.Fatal(err)
	}
	got := withTargetFailFast(base)
	if !got.failfast || !slices.Equal(got.args, []string{"-test.count=3", "-test.failfast=true"}) {
		t.Fatalf("appended failfast = %+v, want failfast=true and -test.failfast=true", got)
	}
	if base.failfast || slices.Contains(base.args, "-test.failfast=true") {
		t.Fatalf("withTargetFailFast mutated input: %+v", base)
	}

	disabled, err := parseTargetTestFlags([]string{"-count=3", "-failfast=false"})
	if err != nil {
		t.Fatal(err)
	}
	got = withTargetFailFast(disabled)
	if !got.failfast || !slices.Equal(got.args, []string{"-test.count=3", "-test.failfast=true"}) {
		t.Fatalf("replaced failfast = %+v, want failfast=true and a single -test.failfast=true", got)
	}
}

// -tags adds build tags, before the path as the command's own flag, and after it on a target, where the test binary never sees them (#4728).
func TestTestTags(t *testing.T) {
	var o testOptions
	fs := testFlagSet(&o)
	if err := parseCommand(fs, []string{"-tags", "a,b", "-tags=c", "."}, -1); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(o.tags, []string{"a", "b", "c"}) {
		t.Fatalf("tags = %q, want a, b and c", o.tags)
	}
	f, err := parseTargetTestFlags([]string{"-tags=x,y", "-short"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.tags, []string{"x", "y"}) || !slices.Equal(f.args, []string{"-test.short=true"}) {
		t.Fatalf("target flags = %+v, want tags x and y and only -test.short for the binary", f)
	}
}
