package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// testOptions are nsgo test's flags.
type testOptions struct {
	run         string        // the tests to run, as go test's -run
	timeout     time.Duration // per-package headless or per-test target timeout; zero means none
	timeoutSet  bool          // only pass an explicit timeout to go test
	bench       string        // the benchmarks to run, as go test's -bench
	junit       string        // where to write a JUnit report
	trace       bool          // print each step's batches and commit times
	failfast    bool          // stop the run at the first failing test
	activate    bool          // explicitly activate macOS's test app for keyboard input
	target      string        // the platform to run on; headless when ""
	screenshots string        // screenshot output directory for target runs
	fps         bool          // log the performance monitor's readings on target
	device      string        // the simulator or device a mobile target runs on
	team        string        // the Apple developer team an iPhone's test build is signed with
	ldflags     []string      // app linker flags -ldflags adds to nsgo.yaml's build.ldflags
	// env are the tests' KEY=VALUE variables, on every target: a
	// phone's tests see no others of this machine's.
	env  []string
	args []string
	// patterns are the Go package patterns the run tests, relative to p.Dir;
	// nil tests every package under p.Dir.
	patterns   []string
	verbose    bool // print each test's log output under its line, like go test -v
	jsonOutput bool // write go test's -json stream to stdout, for tools such as benchstat
}

// testEvent is a line of go test -json (test2json's format).
type testEvent struct {
	Action  string
	Package string
	Test    string
	Elapsed float64
	Output  string
	// ImportPath names what a build-output event's compiler output is
	// of, which FailedBuild names on the package's fail event.
	ImportPath  string
	FailedBuild string
}

// testResult is one test's outcome.
type testResult struct {
	Package, Name string
	Status        string // pass, fail or skip
	Elapsed       time.Duration
	Output        string
	// Message is a skip's reason or why the tool failed a test after it ran, used in place of the output's first line.
	Message   string
	reported  int      // how much of a benchmark's Output it reported
	benchLogs []string // log lines preceding the next benchmark result line
	// whole marks a result that counts in the tally whatever its name, such as one target test process's selected subtest or the failing subtest that ended a -failfast run before its parent reported.
	whole    bool
	children []*testResult
}

// summarizeSkips counts a successful group with only skipped children as skipped, preserving their reasons. A group's own failure always wins.
func (t *testResult) summarizeSkips() {
	for _, child := range t.children {
		child.summarizeSkips()
	}
	if t.Status != "pass" || len(t.children) == 0 {
		return
	}
	for _, child := range t.children {
		if child.Status != "skip" {
			return
		}
	}
	t.Status = "skip"
	reasons := []string{"all subtests skipped"}
	for _, child := range t.children {
		if child.Message != "" {
			reasons = append(reasons, child.Name+": "+child.Message)
		}
	}
	t.Message = strings.Join(reasons, "\n")
}

// failFor fails t for why, a reason the tool found after the test ran, and adds why to its output.
func (t *testResult) failFor(why string) {
	if t.Status == "pass" || t.Status == "skip" {
		t.Message = why
	}
	t.Status = "fail"
	if t.Output != "" && !strings.HasSuffix(t.Output, "\n") {
		t.Output += "\n"
	}
	t.Output += why + "\n"
}

// testBuild holds compiler output until a package claims it, or the build's event stream ends without a package failure, as go test -c can do.
type testBuild struct {
	output           string
	failed, attached bool
}

// testRun gathers what go test -json reports.
type testRun struct {
	// raw, when set, receives each line of go test's -json stream before it is read.
	raw     io.Writer
	results []*testResult
	running map[string]*testResult
	// packages hold what a package printed outside its tests, such as
	// build errors, and whether it failed.
	packages map[string]*testResult
	// builds hold the compiler's output by import path.
	builds map[string]*testBuild
	// unbuilt are the packages whose tests did not build.
	unbuilt map[string]bool
	// label follows the names of the packages the current run tests (testCommand).
	label   string
	trace   bool
	verbose bool
	out     io.Writer
	// stop ends the current run's test processes, set when -failfast stops at the first failure.
	stop func()
	// stopped reports that -failfast ended the run.
	stopped bool
}

// runTests runs the app's tests headless, or on a target, printing a line
// per test and failing when any failed.
// testFlagSet registers the nsgo test command's own flags, so a command-line test parses them as the tool does.
func testFlagSet(o *testOptions) *flag.FlagSet {
	fs := flag.NewFlagSet("test", flag.ExitOnError)
	fs.StringVar(&o.run, "run", "", "run only the tests matching this `regexp`, as go test's -run")
	o.timeout = testTimeout
	fs.Func("timeout", "test `duration` limit: per package headless (Go's default), per test on a target (default "+testTimeout.String()+"); 0 disables it", func(value string) error {
		d, err := time.ParseDuration(value)
		if err != nil {
			return err
		}
		o.timeout, o.timeoutSet = d, true
		return nil
	})
	fs.StringVar(&o.bench, "bench", "", "run the benchmarks matching this `regexp`, as go test's -bench, and no tests unless -run names them")
	fs.BoolVar(&o.failfast, "failfast", false, "stop the run at the first failing test")
	fs.StringVar(&o.junit, "junit", "", "write a JUnit XML report to `file`")
	fs.BoolVar(&o.trace, "trace", false, "print each step's mount items and commit times")
	fs.BoolVar(&o.activate, "activate", false, "activate the test app for keyboard input (with -target macos)")
	fs.StringVar(&o.target, "target", "", "run on a `platform`: macos, windows, linux, tui, web, ios, ios_simulator, tvos_simulator, watchos_simulator or android; an arch name such as windows_x64 means its OS when the tests run for that architecture here (default: headless)")
	fs.StringVar(&o.screenshots, "screenshots", "", "write target screenshots under this relative `directory` (default: .nsgo/test/screenshots/<target>)")
	fs.StringVar(&o.device, "device", "", "the `device` the target runs on: an iPhone's name, UDID, serial or ECID, a simulator's name or UDID, or an adb serial (default: the only one connected, or the booted simulator)")
	fs.StringVar(&o.team, "team", "", "the Apple developer `team` -target ios signs the tests with (default: the team Xcode last used)")
	fs.Func("ldflags", "add app linker `flags` to nsgo.yaml's build.ldflags for the test binaries; repeat for more", func(v string) error {
		o.ldflags = append(o.ldflags, v)
		return nil
	})
	fs.BoolVar(&o.fps, "fps", false, "log the performance monitor's readings once a second (with -target macos, windows, linux, ios_simulator, web or android)")
	fs.Func("env", "set `KEY=VALUE` in the tests' environment, a phone's too; repeat for more", func(kv string) error {
		if k, _, ok := strings.Cut(kv, "="); !ok || k == "" {
			return fmt.Errorf("-env wants KEY=VALUE, not %q", kv)
		}
		o.env = append(o.env, kv)
		return nil
	})
	fs.BoolVar(&o.verbose, "v", false, "print each test's log output under its line")
	fs.BoolVar(&o.jsonOutput, "json", false, "write go test's -json event stream to stdout, for tools such as benchstat")
	return fs
}

func runTests(ctx context.Context, p *project, opts testOptions) error {
	ctx = withSmallJSONCache(ctx)
	// -target is normalized and checked before the project is touched:
	// an arch-qualified spelling runs the target of its OS, -activate
	// goes with macos, and an architecture the target cannot run is
	// refused (#589).
	target, err := checkTestTarget(opts.target, opts.activate)
	if err != nil {
		return err
	}
	opts.target = target
	// go test would take another package inside the app's directory, and a target never reads it.
	if err := testPathError(opts.args); err != nil {
		return err
	}
	if rest, on := stripJSONFlag(opts.args); on {
		opts.args, opts.jsonOutput = rest, true
	}
	if opts.target == "" {
		// go test -json already enables -test.v=test2json in the test binary, so strip forwarded -v flags and honor them in the reporter.
		if rest, on, set := stripVerboseFlag(opts.args); set {
			opts.args, opts.verbose = rest, on
		}
	}
	if opts.target != "" {
		if _, err := parseTargetTestFlags(opts.args); err != nil {
			return err
		}
	}
	patterns := opts.patterns
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	if opts.target != "" {
		if len(patterns) > 1 {
			return errors.New("test: a target run tests one directory, not several package patterns")
		}
		if len(opts.patterns) == 1 {
			targetDir := treeOf(opts.patterns[0])
			if !filepath.IsAbs(targetDir) && p != nil && p.Dir != "" {
				targetDir = filepath.Join(p.Dir, targetDir)
			}
			if p == nil || realPath(targetDir) != realPath(p.Dir) {
				loaded, err := loadForTest(targetDir, nil)
				if err != nil {
					return err
				}
				p = loaded
			}
			opts.patterns = nil
			patterns = []string{"./..."}
		}
	}
	fuzz := opts.target == "" && testFuzzEnabled(opts.args)
	if fuzz {
		// Go only fuzzes one package. Prepare and probe only that package too.
		if len(patterns) > 1 {
			return errors.New("test: -fuzz runs one package")
		}
		if len(opts.patterns) == 0 {
			patterns = []string{"."}
		}
	}
	p.Build.LDFlags = append(p.Build.LDFlags, opts.ldflags...)
	// Prepare catalogs for the packages this run tests and their dependencies.
	if err := p.prepareCatalogs(ctx, false, patterns...); err != nil {
		return err
	}
	if opts.fps && !slices.Contains([]string{"macos", "windows", "linux", "ios_simulator", "web", "android"}, opts.target) {
		return errors.New("test: -fps goes with -target macos, windows, linux, ios_simulator, web or android, whose monitors it reads")
	}
	if opts.bench != "" && (opts.target != "" || p.testEntry != nil) {
		return errors.New("test: -bench runs headless, on the package's tests")
	}
	if filepath.IsAbs(opts.screenshots) {
		return errors.New("test: -screenshots takes a relative directory")
	}
	if opts.target != "" {
		return runTargetTests(ctx, p, opts)
	}
	// The parent owns go test's work directory. A fail-fast run kills the
	// process group, so the child cannot remove its work directory. It
	// stays under the GOTMPDIR the user chose, such as one off a noexec /tmp.
	var goEnv map[string]string
	if !hasCustomRunner(ctx) {
		val, err := cachedGoEnv(ctx, p.Dir, opts.env)
		if err != nil {
			return err
		}
		goEnv = map[string]string{
			"GOTMPDIR": val.gotmpdir,
			"GOOS":     val.goos,
			"GOARCH":   val.goarch,
			"GOROOT":   val.goroot,
		}
	} else {
		var err error
		goEnv, err = goEnvValues(ctx, "go", p.Dir, append(os.Environ(), opts.env...), "GOTMPDIR", "GOOS", "GOARCH", "GOROOT")
		if err != nil {
			return err
		}
	}
	workDir, err := os.MkdirTemp(goEnv["GOTMPDIR"], "nsgo-test-work-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(workDir)
	if p.testEntry != nil {
		_, tests, err := p.pluginTests(ctx)
		if err != nil {
			return err
		}
		opts.run = testsPattern(tests)
	}
	args := []string{"test", "-json"}
	// The run's own variables, which js/wasm test binaries keep as nsgo runs them (wasmexec.go).
	keep := append(slices.Clone(opts.env), "NSGO_TEST_RESOURCES=", "NSGO_TEST_TRACE=", "GOTMPDIR=")
	execFlags, execEnv, err := wasmTestExec(goEnv, opts.args, keep)
	if err != nil {
		return err
	}
	args = append(args, execFlags...)
	if ldflags := p.appLdflags(); ldflags != "" {
		args = append(args, "-ldflags", ldflags)
	}
	if opts.bench != "" {
		// Benchmarks alone, unless -run names tests to run with them.
		args = append(args, "-bench", opts.bench)
		if opts.run == "" {
			opts.run = "^$"
		}
	}
	tags, err := goTags(ctx, p, opts.env)
	if err != nil {
		return err
	}
	if opts.run != "" {
		args = append(args, "-run", opts.run)
	}
	if opts.timeoutSet {
		args = append(args, "-timeout="+opts.timeout.String())
	}
	if opts.failfast {
		args = append(args, "-failfast")
	}
	if opts.trace {
		// Traces print as the tests run; -v keeps go test from hiding them.
		args = append(args, "-v", "-count=1")
	}
	// The plugins' tests, such as a TSX app's *.test.tsx, are files they add.
	overlayFlags, err := p.testOverlay(ctx)
	if err != nil {
		return err
	}
	args = append(args, overlayFlags...)
	// Keep core's graph ownership checks even when the command line replaces the app's tags.
	runTags, flags, listFlags, profile := testTagArgs(p.Dir, tags, opts.args)
	command := func(patterns []string, tags, testFlags []string) (*exec.Cmd, error) {
		tagFlags := tagsArgs(tags)
		// Probe the same test packages, leaving package load errors to go test's reporter.
		list := append([]string{"-e", "-test"}, tagFlags...)
		list = append(append(list, overlayFlags...), listFlags...)
		env, err := smallJSON(ctx, p.Dir, opts.env, append(list, patterns...)...)
		if err != nil {
			return nil, err
		}
		a := append(slices.Clone(args), tagFlags...)
		// Packages precede flags a test binary may take, including -args.
		a = append(append(a, patterns...), testFlags...)
		cmd := exec.Command("go", a...)
		cmd.Dir = p.Dir
		cmd.Env = append(append(os.Environ(), env...), execEnv...)
		cmd.Env = append(cmd.Env, "NSGO_TEST_RESOURCES="+filepath.Join(p.Dir, resourcesDir))
		if opts.trace {
			cmd.Env = append(cmd.Env, "NSGO_TEST_TRACE=1")
		}
		cmd.Env = withEnv(cmd.Env, "GOTMPDIR", workDir)
		return cmd, nil
	}
	runFlags := flags
	if profile != "" {
		runFlags = append([]string{"-coverprofile=" + profile}, flags...)
	}
	cmd, err := command(patterns, uniqueTags(append(runTags, "nsgocheck")), runFlags)
	if err != nil {
		return err
	}
	runs := []testCommand{{ctx: ctx, cmd: cmd}}
	if fuzz {
		return reportTests(opts, runs...)
	}
	// As check does, NSGo's own repository also tests the dev client, whose files build only with nsgodev, unless the run's tags already include it; there are no automation-only dev tests. Its coverage profile goes to a file of its own, appended to the run's once both have ended, since go test would overwrite the first run's.
	var cover, devCover string
	if dev, ok := devClientPattern(p.Dir); ok && p.testEntry == nil && !slices.Contains(runTags, "nsgodev") && runCovers(ctx, p.Dir, opts.patterns, nsgoModule+"/internal/dev") {
		if profile != "" {
			f, err := os.CreateTemp("", "nsgo-dev-*.cover")
			if err != nil {
				return err
			}
			f.Close()
			defer os.Remove(f.Name())
			cover, devCover = profile, f.Name()
			flags = append([]string{"-coverprofile=" + devCover}, flags...)
		}
		cmd, err := command([]string{dev}, append(runTags, "nsgodev"), flags)
		if err != nil {
			return err
		}
		runs = append(runs, testCommand{ctx: ctx, cmd: cmd, label: devClientLabel, title: "testing the dev client with nsgodev"})
	}
	err = reportTests(opts, runs...)
	if cover != "" {
		if cerr := appendCoverProfile(cover, devCover); err == nil {
			err = cerr
		}
	}
	return err
}

// withEnv returns env with key set to value, replacing earlier values. The
// child must see one GOTMPDIR: the directory the parent removes.
func withEnv(env []string, key, value string) []string {
	out := make([]string, 0, len(env)+1)
	for _, e := range env {
		if k, _, ok := strings.Cut(e, "="); ok && k == key {
			continue
		}
		out = append(out, e)
	}
	return append(out, key+"="+value)
}

// runCovers reports whether the run's package patterns name importPath, which they name from dir: a run without patterns of its own tests every package.
func runCovers(ctx context.Context, dir string, patterns []string, importPath string) bool {
	if len(patterns) == 0 {
		return true
	}
	// Avoid spawning go list when every pattern is an explicit local directory.
	resolvedAll := true
	for _, pat := range patterns {
		if strings.Contains(pat, "...") || !(pat == "." || strings.HasPrefix(pat, "./") || strings.HasPrefix(pat, "../")) {
			resolvedAll = false
			break
		}
		target := filepath.Join(dir, filepath.FromSlash(pat))
		fi, err := os.Stat(target)
		if err != nil || !fi.IsDir() {
			resolvedAll = false
			break
		}
		got, err := importPathOf(target)
		if err != nil {
			resolvedAll = false
			break
		}
		if got == importPath {
			return true
		}
	}
	if resolvedAll {
		return false
	}
	cmd := exec.CommandContext(ctx, "go", append([]string{"list", "-e", "-f", "{{.ImportPath}}"}, patterns...)...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		// go test reports a listing failure itself.
		return false
	}
	return slices.Contains(strings.Fields(string(out)), importPath)
}

// devClientLabel follows the names of the dev client's packages tested with nsgodev, as go test names a test variant of a package, so the report sets them apart from the ordinary build's.
const devClientLabel = " [nsgodev]"

// devClientPattern is the pattern naming NSGo's dev client, internal/dev, from dir, when dir is the repository's root or a directory holding the dev client.
func devClientPattern(dir string) (string, bool) {
	path, err := importPathOf(dir)
	if err != nil {
		return "", false
	}
	dev := nsgoModule + "/internal/dev"
	if path == dev {
		return ".", true
	}
	sub, ok := strings.CutPrefix(dev, path+"/")
	if !ok || (path != nsgoModule && !strings.HasPrefix(path, nsgoModule+"/")) {
		return "", false
	}
	if fi, err := os.Stat(filepath.Join(dir, filepath.FromSlash(sub))); err != nil || !fi.IsDir() {
		return "", false
	}
	return "./" + sub, true
}

// goTestTakesValue reports whether name is a known go test flag that consumes a value token (even one starting with a dash).
func goTestTakesValue(name string, testPrefix bool) bool {
	switch name {
	case "bench", "benchtime", "blockprofile", "blockprofilerate", "count", "coverprofile", "cpu", "cpuprofile",
		"fuzz", "fuzzminimizetime", "fuzztime", "list", "memprofile", "memprofilerate", "mutexprofile",
		"mutexprofilefraction", "outputdir", "parallel", "run", "shuffle", "skip", "timeout", "trace":
		return true
	case "C", "asmflags", "buildmode", "compiler", "covermode", "coverpkg", "debug-actiongraph",
		"debug-runtime-trace", "debug-trace", "exec", "gccgoflags", "gcflags", "installsuffix",
		"ldflags", "mod", "modfile", "o", "overlay", "p", "pgo", "pkgdir", "tags", "toolexec", "vet":
		return !testPrefix
	}
	return false
}

// testFuzzEnabled reports whether the forwarded flags ask cmd/go to fuzz, not
// whether the test binary's arguments contain the spelling of a fuzz flag.
func testFuzzEnabled(args []string) bool {
	var enabled bool
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		if arg == "-args" || arg == "--args" || arg == "--" {
			break
		}
		flag, ok := strings.CutPrefix(arg, "-")
		if !ok {
			continue
		}
		flag, value, hasValue := strings.Cut(strings.TrimPrefix(flag, "-"), "=")
		name, testPrefix := strings.CutPrefix(flag, "test.")
		if !goTestTakesValue(name, testPrefix) {
			continue
		}
		// Unlike an unknown test-binary flag, a known value flag can
		// consume the next token even when it starts with a dash.
		if !hasValue && len(args) > 0 {
			value, args = args[0], args[1:]
		}
		if name == "fuzz" {
			enabled = value != ""
		}
	}
	return enabled
}

// stripVerboseFlag removes forwarded -v / -test.v flags (before -args or --)
// that nsgo test handles itself, returning the remaining flags, the last value
// set, and whether any verbose flag appeared. Invalid values such as -v=maybe
// stay in rest so go test reports them.
func stripVerboseFlag(args []string) (rest []string, verbose, set bool) {
	rest = make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-args" || arg == "--args" || arg == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		flag, ok := strings.CutPrefix(arg, "-")
		if !ok || flag == "" {
			rest = append(rest, arg)
			continue
		}
		flag, value, hasValue := strings.Cut(strings.TrimPrefix(flag, "-"), "=")
		name, testPrefix := strings.CutPrefix(flag, "test.")
		if name == "v" {
			if !hasValue || value == "test2json" {
				verbose, set = true, true
				continue
			}
			if v, err := strconv.ParseBool(value); err == nil {
				verbose, set = v, true
				continue
			}
			// Leave an invalid value for go test to diagnose.
			rest = append(rest, arg)
			continue
		}
		rest = append(rest, arg)
		if !hasValue && i+1 < len(args) {
			if goTestTakesValue(name, testPrefix) {
				i++
				rest = append(rest, args[i])
			} else if !goTestBoolFlags[name] && !strings.HasPrefix(args[i+1], "-") {
				i++
				rest = append(rest, args[i])
			}
		}
	}
	return rest, verbose, set
}

// testTagArgs lets command-line tags replace earlier ones without dropping the tool's tags.
// It separates flags needed by go list and resolves the coverage path against -outputdir and dir.
func testTagArgs(dir string, tags, args []string) (runTags, flags, listFlags []string, cover string) {
	var outputDir string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-args" || a == "--args" || a == "--" {
			flags = append(flags, args[i:]...)
			break
		}
		start := i
		flag, value, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		name := strings.TrimPrefix(flag, "test.")
		if name == "tags" || name == "coverprofile" {
			if !hasValue && i+1 < len(args) {
				i++
				value = args[i]
			}
			if name == "tags" {
				tags = strings.Fields(strings.ReplaceAll(value, ",", " "))
			} else {
				cover = value
			}
			continue
		}
		flags = append(flags, a)
		if strings.HasPrefix(a, "-") && !hasValue && !goTestBoolFlags[name] && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			i++
			flags = append(flags, args[i])
			value = args[i]
		}
		if name == "outputdir" {
			outputDir = value
		}
		switch flag {
		case "asan", "compiler", "mod", "modfile", "msan", "overlay", "p", "race":
			listFlags = append(listFlags, args[start:i+1]...)
		}
	}
	if cover != "" {
		if !filepath.IsAbs(cover) {
			if !filepath.IsAbs(outputDir) {
				outputDir = filepath.Join(dir, outputDir)
			}
			cover = filepath.Join(outputDir, cover)
		}
	}
	return uniqueTags(tags), flags, listFlags, cover
}

// appendCoverProfile adds the blocks of the coverage profile at from to the one at to, as go test joins its packages' profiles, or moves it there when the first run wrote none.
func appendCoverProfile(to, from string) error {
	data, err := os.ReadFile(from)
	if errors.Is(err, os.ErrNotExist) || len(data) == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	f, err := os.OpenFile(to, os.O_WRONLY|os.O_APPEND, 0)
	if errors.Is(err, os.ErrNotExist) {
		return os.WriteFile(to, data, 0o644)
	}
	if err != nil {
		return err
	}
	if strings.HasPrefix(string(data), "mode:") {
		_, data, _ = bytes.Cut(data, []byte("\n"))
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// splitTestArgs takes the project directory or the go package patterns before forwarded Go flags, and what follows them. flag.Parse already consumes -- when no pattern precedes it.
func splitTestArgs(rest []string) (patterns []string, args []string) {
	for len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		patterns, rest = append(patterns, rest[0]), rest[1:]
	}
	if len(rest) > 0 && rest[0] == "--" {
		rest = rest[1:]
	}
	return patterns, rest
}

// testsOwnDir reports whether path names a project a run loads as its own
// directory rather than as a Go package pattern in the current module: a
// plugin's entry, a file other than Go's, an app directory holding nsgo.yaml,
// or an existing directory in a different Go module (or outside the current
// module, such as ./benchmark).
func testsOwnDir(path string) bool {
	return testsOwnDirIn(".", path)
}

func testsOwnDirIn(cwd, path string) bool {
	if entryFile(cwd, path) {
		return true
	}
	dir := treeOf(path)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(cwd, dir)
	}
	if _, err := os.Stat(filepath.Join(dir, "nsgo.yaml")); err == nil {
		return true
	}
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		return false
	}
	cwdMod := moduleRoot(cwd)
	targetMod := moduleRoot(dir)
	if cwdMod == "" {
		return targetMod != "" || realPath(dir) != realPath(cwd)
	}
	return targetMod != cwdMod
}

// moduleRoot returns the directory of the Go module containing dir, or "" when dir is in no module.
func moduleRoot(dir string) string {
	abs := realPath(dir)
	for {
		if fi, err := os.Stat(filepath.Join(abs, "go.mod")); err == nil && !fi.IsDir() {
			return abs
		}
		parent := filepath.Dir(abs)
		if parent == abs {
			return ""
		}
		abs = parent
	}
}

func realPath(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return dir
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	return abs
}

// entryFile reports whether path, from cwd, is a file a plugin may run as an entry (nsgo test <file>): one of the app's files other than Go's.
func entryFile(cwd, path string) bool {
	if filepath.Ext(path) == ".go" || strings.HasSuffix(path, "...") {
		return false
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(cwd, path)
	}
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

// testEntry is what nsgo test <file> runs: a file of the app, relative to its directory, which a plugin runs with the steps standard input held.
type testEntry struct{ entry, steps string }

// loadForTest reads the app's nsgo.yaml; a directory without one still
// has tests to run headless. dir may end in /..., as go's patterns do,
// which names the same tree. Given a file of an app, which a plugin runs as
// an entry, it reads its directory's, and the steps standard input holds,
// none from a terminal.
func loadForTest(dir string, stdin *os.File) (*project, error) {
	dir = treeOf(dir)
	if entryFile(".", dir) {
		p, err := loadForTest(filepath.Dir(dir), nil)
		if err != nil {
			return nil, err
		}
		e := &testEntry{entry: filepath.ToSlash(filepath.Base(dir))}
		if fi, err := stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice == 0 {
			b, err := io.ReadAll(stdin)
			if err != nil {
				return nil, fmt.Errorf("test: the steps of standard input: %w", err)
			}
			e.steps = string(b)
		}
		p.testEntry = e
		return p, nil
	}
	return loadOrDir(dir)
}

// testsPattern is the -run pattern running tests alone.
func testsPattern(tests []string) string {
	quoted := make([]string, len(tests))
	for i, t := range tests {
		quoted[i] = regexp.QuoteMeta(t)
	}
	return "^(" + strings.Join(quoted, "|") + ")$"
}

// treeOf is the directory a go pattern ending in /... names, or dir.
func treeOf(dir string) string {
	if dir == "..." {
		return "."
	}
	if t, ok := strings.CutSuffix(filepath.ToSlash(dir), "/..."); ok {
		if t == "" {
			return "/"
		}
		return filepath.FromSlash(t)
	}
	return dir
}

// goTestBoolFlags are go test's flags that take no value, its build flags' and the test binary's it forwards, with or without the test. prefix.
var goTestBoolFlags = map[string]bool{
	"a": true, "n": true, "x": true, "asan": true, "msan": true, "race": true, "linkshared": true, "trimpath": true, "work": true, "modcacherw": true, "buildvcs": true, "cover": true,
	"c": true, "json": true, "artifacts": true, "benchmem": true, "failfast": true, "fullpath": true, "short": true, "v": true,
	"test.artifacts": true, "test.benchmem": true, "test.failfast": true, "test.fullpath": true, "test.short": true, "test.v": true,
}

// packageArgs reports the arguments among go test's that it would take as packages: those that are neither flags nor their values, before -args or --. As go test does, it takes a flag it does not know, one of the test binary's own, to have a value unless the flag is written -name=value.
func packageArgs(args []string) []string {
	var packages []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" || a == "-args" || a == "--args" {
			break
		}
		if len(a) < 2 || a[0] != '-' {
			packages = append(packages, a)
			continue
		}
		name, _, hasValue := strings.Cut(strings.TrimPrefix(a[1:], "-"), "=")
		if !hasValue && !goTestBoolFlags[name] && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			i++
		}
	}
	return packages
}

// testCommand is a go test -json run. label, when set, follows the names of its packages, which another run tests too, with other tags, and title names the run on the console before it starts.
type testCommand struct {
	ctx          context.Context
	cmd          *exec.Cmd
	label, title string
}

// reportTests runs the commands one after another, as go test goes on past a package's failures, and reports their tests together. A run that did not start or end by itself, as when the command is interrupted, stops the rest.
func reportTests(opts testOptions, runs ...testCommand) error {
	r := &testRun{running: map[string]*testResult{}, packages: map[string]*testResult{}, trace: opts.trace, verbose: opts.verbose, out: os.Stderr}
	if opts.jsonOutput {
		// The stream goes on untouched for tools that read go test's own events.
		r.raw = os.Stdout
	}
	var waitErr error
	for _, run := range runs {
		if run.title != "" {
			event("%s", run.title)
		}
		runCtx := run.ctx
		if runCtx == nil {
			runCtx = context.Background()
		}
		proc, stdout, err := startTestProcess(runCtx, run.cmd, os.Stderr)
		if err != nil {
			waitErr = cmp.Or(waitErr, err)
			break
		}
		r.label, r.builds = run.label, nil
		r.stop = nil
		if opts.failfast {
			r.stop = proc.kill
		}
		r.read(stdout)
		err = proc.wait()
		waitErr = cmp.Or(waitErr, err)
		if r.stopped || runCtx.Err() != nil {
			break
		}
		if err != nil {
			if exit, ok := errors.AsType[*exec.ExitError](err); !ok || !exit.Exited() {
				break
			}
		}
	}
	if err := r.finish(opts, waitErr); err != nil {
		return err
	}
	return waitErr
}

func (r *testRun) read(in io.Reader) {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		if r.raw != nil {
			fmt.Fprintln(r.raw, sc.Text())
		}
		var ev testEvent
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			fmt.Fprintln(r.out, sc.Text())
			continue
		}
		r.event(ev)
		if r.stopped {
			_, _ = io.Copy(io.Discard, in)
			r.builds = nil
			return
		}
	}
	for path, build := range r.builds {
		if !build.failed || build.attached {
			continue
		}
		name := path + r.label
		pkg := r.packages[name]
		if pkg == nil {
			pkg = &testResult{Package: name}
			r.packages[name] = pkg
		}
		pkg.Status = "fail"
		pkg.Output += build.output
		if r.unbuilt == nil {
			r.unbuilt = map[string]bool{}
		}
		r.unbuilt[name] = true
	}
	r.builds = nil
}

func (r *testRun) event(ev testEvent) {
	if ev.Action == "build-output" || ev.Action == "build-fail" {
		if r.builds == nil {
			r.builds = map[string]*testBuild{}
		}
		build := r.builds[ev.ImportPath]
		if build == nil {
			build = &testBuild{}
			r.builds[ev.ImportPath] = build
		}
		if ev.Action == "build-output" {
			build.output += ev.Output
		} else {
			build.failed = true
		}
		return
	}
	ev.Package += r.label
	if ev.Test == "" {
		pkg := r.packages[ev.Package]
		if pkg == nil {
			pkg = &testResult{Package: ev.Package}
			r.packages[ev.Package] = pkg
		}
		switch ev.Action {
		case "output":
			pkg.Output += ev.Output
			r.packageBenchmark(pkg)
		case "fail":
			pkg.Status = "fail"
			// A package that did not build shows why.
			if ev.FailedBuild != "" {
				if build := r.builds[ev.FailedBuild]; build != nil {
					pkg.Output += build.output
					build.attached = true
				}
				if r.unbuilt == nil {
					r.unbuilt = map[string]bool{}
				}
				r.unbuilt[ev.Package] = true
			}
			r.interrupted(ev.Package)
			r.stopOnFailure()
		case "pass", "skip":
			pkg.Status = ev.Action
		}
		return
	}
	key := ev.Package + "\x00" + ev.Test
	t := r.running[key]
	if t == nil {
		t = &testResult{Package: ev.Package, Name: ev.Test}
		r.running[key] = t
	}
	switch ev.Action {
	case "output":
		t.Output += ev.Output
		if strings.HasPrefix(ev.Test, "Benchmark") {
			r.benchmark(t)
		}
		if r.trace && !strings.HasPrefix(ev.Output, "=== ") && !strings.HasPrefix(ev.Output, "--- ") {
			fmt.Fprint(r.out, ev.Output)
		}
	case "pass", "fail", "skip":
		t.Status, t.Elapsed = ev.Action, time.Duration(ev.Elapsed*float64(time.Second))
		if t.Status == "skip" {
			t.Message = skipMessage(t.Output)
		}
		t.summarizeSkips()
		if parentTest, _, ok := strings.CutLast(ev.Test, "/"); ok {
			if parent := r.running[ev.Package+"\x00"+parentTest]; parent != nil {
				parent.children = append(parent.children, t)
			}
		}
		delete(r.running, key)
		r.results = append(r.results, t)
		r.print(t)
		if t.Status == "fail" && r.stopOnFailure() && strings.Contains(t.Name, "/") {
			t.whole = true
		}
	}
}

// stopOnFailure ends the run at its first failing test when -failfast asked for it, reporting whether it stopped the run.
func (r *testRun) stopOnFailure() bool {
	if r.stop == nil || r.stopped {
		return false
	}
	r.stopped = true
	r.stop()
	return true
}

// interrupted fails the tests still running when pkg's process ends without
// their closing events, as after a panic or timeout. Each shows its own output.
// A benchmark hands its output to the package because it has no closing event.
func (r *testRun) interrupted(pkg string) {
	var keys []string
	for key, t := range r.running {
		if t.Package == pkg {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	for _, key := range keys {
		t := r.running[key]
		delete(r.running, key)
		if strings.HasPrefix(t.Name, "Benchmark") {
			r.packages[pkg].Output += t.Output
			continue
		}
		t.failFor("the test process exited before reporting an outcome")
		r.results = append(r.results, t)
		r.print(t)
	}
	// finish skips package output when a failed test already explains the failure.
	// An interrupted test can leave diagnostic lines attached to the package.
	if len(keys) > 0 && r.anyFailed(pkg) {
		var diagnostics strings.Builder
		for line := range strings.SplitSeq(r.packages[pkg].Output, "\n") {
			if line == "" || goTestLine(line) || strings.HasPrefix(line, "FAIL\t") {
				continue
			}
			diagnostics.WriteString(line)
			diagnostics.WriteByte('\n')
		}
		if diagnostics.Len() > 0 {
			fmt.Fprintf(r.out, "%s  %s\n%s", margin, pkg, indent(diagnostics.String()))
		}
	}
}

// stripJSONFlag removes the -json flag nsgo test takes for itself, so the rest of the flags go to go test.
func stripJSONFlag(args []string) ([]string, bool) {
	for i, a := range args {
		switch a {
		case "-json", "--json", "-json=true", "--json=true":
			return slices.Delete(slices.Clone(args), i, i+1), true
		case "-json=false", "--json=false":
			return slices.Delete(slices.Clone(args), i, i+1), false
		}
	}
	return args, false
}

// benchmarkName returns the benchmark a package-level output line reports, which carries its name before the -GOMAXPROCS suffix.
func benchmarkName(line string) (string, bool) {
	line = strings.TrimSuffix(line, "\n")
	if !strings.HasPrefix(line, "Benchmark") || !strings.Contains(line, " ns/op") {
		return "", false
	}
	name := strings.Fields(line)[0]
	if i := strings.LastIndexByte(name, '-'); i > 0 {
		name = name[:i]
	}
	return name, true
}

// packageBenchmark scans complete package-level lines for benchmark repetitions
// after the first (which go test attaches to the package rather than the
// benchmark, and may split across output events) and any log lines before them.
func (r *testRun) packageBenchmark(pkg *testResult) {
	for {
		line, _, ok := strings.Cut(pkg.Output[pkg.reported:], "\n")
		if !ok {
			return
		}
		pkg.reported += len(line) + 1
		if name, ok := benchmarkName(line); ok {
			res := &testResult{Package: pkg.Package, Name: name, Output: line + "\n", benchLogs: pkg.benchLogs}
			pkg.benchLogs = nil
			r.benchmark(res)
		} else if r.hasRunningBenchmark(pkg.Package) && line != "" && !goTestLine(line) && !benchmarkMetaLine(line) {
			pkg.benchLogs = append(pkg.benchLogs, line)
		}
	}
}

// hasRunningBenchmark reports whether pkg has a benchmark that started in this run (benchmarks end with no closing event).
func (r *testRun) hasRunningBenchmark(pkg string) bool {
	for _, t := range r.running {
		if t.Package == pkg && strings.HasPrefix(t.Name, "Benchmark") {
			return true
		}
	}
	return false
}

// benchmarkMetaLine reports whether a package-level line is go test's own header or summary rather than a benchmark's log line.
func benchmarkMetaLine(line string) bool {
	return strings.HasPrefix(line, "ok  \t") || strings.HasPrefix(line, "FAIL\t") || strings.HasPrefix(line, "?   \t") ||
		strings.HasPrefix(line, "goos: ") || strings.HasPrefix(line, "goarch: ") ||
		strings.HasPrefix(line, "pkg: ") || strings.HasPrefix(line, "cpu: ")
}

// benchmark reports each result line a benchmark has printed whole as a
// passed test, since go test -json ends benchmarks with no event.
func (r *testRun) benchmark(t *testResult) {
	for {
		line, _, ok := strings.Cut(t.Output[t.reported:], "\n")
		if !ok {
			return
		}
		t.reported += len(line) + 1
		if !strings.Contains(line, " ns/op") {
			if !goTestLine(line) && line != t.Name {
				t.benchLogs = append(t.benchLogs, line)
			}
			continue
		}
		res := &testResult{Package: t.Package, Name: t.Name, Status: "pass", Output: line}
		r.results = append(r.results, res)
		fmt.Fprintf(r.out, "%s✓ %s\n", margin, strings.Join(strings.Fields(line), " "))
		if r.verbose && len(t.benchLogs) > 0 {
			r.printOutput(strings.Join(t.benchLogs, "\n"))
		}
		t.benchLogs = nil
	}
}

// print shows one finished test: a line, and its output when it failed or -v asked for it, a
// subtest's under its own line (go test gives each test its own).
func (r *testRun) print(t *testResult) {
	mark := map[string]string{"pass": "✓", "fail": "✗", "skip": "-"}[t.Status]
	fmt.Fprintf(r.out, "%s%s %s (%s)\n", margin, mark, t.Name, t.Elapsed.Round(time.Millisecond))
	if t.Status == "fail" || r.verbose {
		r.printOutput(t.Output)
	}
}

// printOutput prints a test's own lines indented under its result line, without go test's framing lines.
func (r *testRun) printOutput(output string) {
	trimmed := strings.TrimRight(output, "\n")
	if trimmed == "" {
		return
	}
	var lines []string
	for line := range strings.SplitSeq(trimmed, "\n") {
		if goTestLine(line) {
			continue
		}
		lines = append(lines, line)
	}
	// go test indents the lines it writes, a test's log lines among them, and leaves what the test prints at the left edge: remove the indentation they share, so an Example's output keeps its own.
	cut := commonIndent(lines)
	for _, line := range lines {
		fmt.Fprintf(r.out, "%s    %s\n", margin, strings.TrimPrefix(line, cut))
	}
}

// commonIndent is the run of spaces every non-blank line starts with, which go test adds to the lines it writes and to none that a test prints itself.
func commonIndent(lines []string) string {
	n := -1
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		lead := len(line) - len(strings.TrimLeft(line, " "))
		if n < 0 || lead < n {
			n = lead
		}
	}
	if n <= 0 {
		return ""
	}
	return strings.Repeat(" ", n)
}

// finish prints the tally, writes the JUnit report and reports failure.
func (r *testRun) finish(opts testOptions, waitErr error) error {
	var passed, failed, skipped int
	for _, t := range r.results {
		// Subtests count with their test, unless a target process reported one alone; a benchmark's every result counts, its subbenchmarks' too.
		if !t.whole && strings.Contains(t.Name, "/") && !strings.HasPrefix(t.Name, "Benchmark") {
			continue
		}
		switch t.Status {
		case "pass":
			passed++
		case "fail":
			failed++
		case "skip":
			skipped++
		}
	}
	pkgFailed, unbuilt := false, false
	names := make([]string, 0, len(r.packages))
	for name := range r.packages {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		pkg := r.packages[name]
		// A package that failed with no failed test did not build or
		// crashed outside a test.
		if pkg.Status == "fail" && !r.anyFailed(name) {
			pkgFailed = true
			unbuilt = unbuilt || r.unbuilt[name]
			fmt.Fprintf(r.out, "%s✗ %s\n%s", margin, name, indent(pkg.Output))
		}
	}
	fmt.Fprintf(r.out, "%s%d passed, %d failed, %d skipped\n", margin, passed, failed, skipped)
	if opts.junit != "" {
		if err := writeJUnit(opts.junit, r.results, r.packages); err != nil {
			return err
		}
		note("%s", rel(opts.junit))
	}
	switch {
	case failed > 0:
		if failed == 1 {
			return errors.New("1 test failed")
		}
		return fmt.Errorf("%d tests failed", failed)
	case unbuilt:
		return errors.New("tests did not build")
	case pkgFailed:
		return errors.New("a test process failed outside its tests")
	case waitErr != nil && passed+skipped == 0:
		return waitErr
	}
	return nil
}

func (r *testRun) anyFailed(pkg string) bool {
	for _, t := range r.results {
		if t.Package == pkg && t.Status == "fail" {
			return true
		}
	}
	return false
}

func indent(s string) string {
	var b strings.Builder
	for line := range strings.SplitSeq(strings.TrimRight(s, "\n"), "\n") {
		b.WriteString(margin + "    " + line + "\n")
	}
	return b.String()
}

// The JUnit report's format, as CI systems read it.
type junitSuites struct {
	XMLName  xml.Name     `xml:"testsuites"`
	Tests    int          `xml:"tests,attr"`
	Failures int          `xml:"failures,attr"`
	Time     string       `xml:"time,attr"`
	Suites   []junitSuite `xml:"testsuite"`
}

type junitSuite struct {
	Name     string      `xml:"name,attr"`
	Tests    int         `xml:"tests,attr"`
	Failures int         `xml:"failures,attr"`
	Skipped  int         `xml:"skipped,attr"`
	Time     string      `xml:"time,attr"`
	Cases    []junitCase `xml:"testcase"`
}

type junitCase struct {
	Class   string        `xml:"classname,attr"`
	Name    string        `xml:"name,attr"`
	Time    string        `xml:"time,attr"`
	Failure *junitFailure `xml:"failure,omitempty"`
	Skipped *junitSkipped `xml:"skipped,omitempty"`
}

type junitSkipped struct {
	Message string `xml:"message,attr"`
}

type junitFailure struct {
	Message string `xml:"message,attr"`
	Body    string `xml:",chardata"`
}

// writeJUnit writes results as a JUnit XML report at path, a suite per
// package; a package that did not build is a failed case of its own.
func writeJUnit(path string, results []*testResult, packages map[string]*testResult) error {
	bySuite := map[string]*junitSuite{}
	var order []string
	suite := func(pkg string) *junitSuite {
		s := bySuite[pkg]
		if s == nil {
			s = &junitSuite{Name: pkg}
			bySuite[pkg] = s
			order = append(order, pkg)
		}
		return s
	}
	var total, failures int
	var elapsed time.Duration
	add := func(t *testResult) {
		s := suite(t.Package)
		c := junitCase{Class: t.Package, Name: t.Name, Time: seconds(t.Elapsed)}
		switch t.Status {
		case "fail":
			msg := t.Message
			if msg == "" {
				msg = firstLine(t.Output)
			}
			c.Failure = &junitFailure{Message: msg, Body: t.Output}
			s.Failures++
			failures++
		case "skip":
			// Message holds the reason wherever a skip is reported; a target result's Output is its whole process's, host logs included.
			c.Skipped = &junitSkipped{Message: t.Message}
			s.Skipped++
		}
		s.Tests++
		total++
		s.Cases = append(s.Cases, c)
		elapsed += t.Elapsed
	}
	for _, t := range results {
		add(t)
	}
	for name, pkg := range packages {
		failed := false
		for _, t := range results {
			failed = failed || t.Package == name && t.Status == "fail"
		}
		if pkg.Status == "fail" && !failed {
			add(&testResult{Package: name, Name: "build", Status: "fail", Output: pkg.Output})
		}
	}
	slices.Sort(order)
	out := junitSuites{Tests: total, Failures: failures, Time: seconds(elapsed)}
	for _, name := range order {
		s := bySuite[name]
		var d time.Duration
		for _, c := range s.Cases {
			v, _ := time.ParseDuration(c.Time + "s")
			d += v
		}
		s.Time = seconds(d)
		out.Suites = append(out.Suites, *s)
	}
	data, err := xml.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append([]byte(xml.Header), append(data, '\n')...), 0o644)
}

func seconds(d time.Duration) string { return fmt.Sprintf("%.3f", d.Seconds()) }

// firstLine is a failure's message: the first line it printed that is not go test's own.
func firstLine(output string) string {
	for line := range strings.SplitSeq(output, "\n") {
		if line = strings.TrimSpace(line); line != "" && !goTestLine(line) {
			return line
		}
	}
	return ""
}

// skipMessage keeps the test's diagnostics, including multiline Skip reasons, without Go's progress and result lines.
func skipMessage(output string) string {
	var lines []string
	for line := range strings.SplitSeq(output, "\n") {
		if line = strings.TrimSpace(line); line != "" && !goTestLine(line) {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// goTestLine reports whether line is go test -v's own rather than the test's: a test's start or result, or the process's closing PASS or FAIL.
func goTestLine(line string) bool {
	trimmed := strings.TrimLeft(line, " \t")
	return strings.HasPrefix(trimmed, "=== ") || strings.HasPrefix(trimmed, "--- ") || line == "PASS" || line == "FAIL"
}
