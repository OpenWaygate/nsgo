package main

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// A test.yml step that runs `go tool nsgo test -run` on the host passes as long as go test does, and go test passes when the pattern matches no test: a test renamed or moved, or one in a file the step's build tags leave out (such as the test hosts' files, which build only with nsgotest), makes the step report "0 passed" and test nothing. So every such step's pattern must match a test in the files its runner and tags build, and a pattern that names its tests outright must name tests that exist.
func TestWorkflowRunPatternsMatchTestsTheyBuild(t *testing.T) {
	if testing.Short() {
		t.Skip("lists packages for each runner")
	}
	t.Parallel()
	tests := map[string][]string{}
	checked := 0
	for _, workflowFile := range []string{"test.yml", "cache.yml"} {
		data, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", workflowFile))
		if err != nil {
			t.Fatal(err)
		}
		var workflow struct {
			Jobs map[string]struct {
				RunsOn string `yaml:"runs-on"`
				Steps  []struct {
					Name string
					Run  string
				}
			}
		}
		if err := yaml.Unmarshal(data, &workflow); err != nil {
			t.Fatal(err)
		}
		for jobName, job := range workflow.Jobs {
			goos := "linux"
			switch {
			case strings.Contains(job.RunsOn, "windows"):
				goos = "windows"
			case strings.Contains(job.RunsOn, "macos"):
				goos = "darwin"
			}
			for _, step := range job.Steps {
				for line := range strings.SplitSeq(strings.ReplaceAll(step.Run, "\\\n", " "), "\n") {
					run, ok := parseWorkflowNsgoTest(line, goos)
					if !ok || run.run == "^$" {
						continue
					}
					where := workflowFile + ": " + jobName + ": " + step.Name
					top, _ := splitTestRun(run.run)
					re, err := regexp.Compile(top)
					if err != nil {
						t.Errorf("%s: -run %q: %v", where, run.run, err)
						continue
					}
					key := strings.Join([]string{run.goos, run.goarch, strings.Join(run.tags, ","), strings.Join(run.packages, " ")}, "|")
					names, seen := tests[key]
					if !seen {
						names = workflowPackageTests(t, run)
						tests[key] = names
					}
					checked++
					matched := slices.ContainsFunc(names, re.MatchString)
					if !matched {
						t.Errorf("%s: -run %q matches no test that %s/%s builds with tags %v in %v, so the step tests nothing", where, run.run, run.goos, run.goarch, run.tags, run.packages)
						continue
					}
					// A pattern that names its tests, such as ^(TestA|TestB)$, must name each of them: one renamed or left out otherwise goes unnoticed beside the others.
					for _, name := range literalTestNames(top) {
						if !slices.Contains(names, name) {
							t.Errorf("%s: -run %q names %s, which %s/%s does not build with tags %v in %v", where, run.run, name, run.goos, run.goarch, run.tags, run.packages)
						}
					}
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("found no host nsgo test -run step in test.yml or cache.yml")
	}
}

func TestParseWorkflowNsgoTestRecognizesPrebuiltBinary(t *testing.T) {
	for _, line := range []string{
		`xvfb-run -a dbus-run-session -- "$NSGO" test -run '^TestQuickLookWithSushi$' ./internal/platform/linux -- -count=1`,
		`PULSE_SINK=nsgo_test "$NSGO" test ./internal/platform/linux -run '^TestLinuxAudio' -- -count=1`,
		`  $NSGO test -run "^TestWindowConstraints" -timeout 2m ./internal/platform/linux`,
	} {
		got, ok := parseWorkflowNsgoTest(line, "linux")
		if !ok || got.run == "" || !slices.Equal(got.packages, []string{"./internal/platform/linux"}) {
			t.Errorf("parseWorkflowNsgoTest(%q) = %+v, %v", line, got, ok)
		}
	}
}

// workflowRun is a host `go tool nsgo test -run` command of a workflow step.
type workflowRun struct {
	run, goos, goarch string
	tags, packages    []string
}

// cutWorkflowNsgoTest returns the arguments after an nsgo test invocation on line, whether run via go tool or a prebuilt $NSGO binary.
func cutWorkflowNsgoTest(line string) (string, bool) {
	for _, prefix := range []string{"go tool nsgo test ", `"$NSGO" test `, "$NSGO test "} {
		if _, rest, ok := strings.Cut(line, prefix); ok {
			return rest, true
		}
	}
	return "", false
}

// parseWorkflowNsgoTest reads the nsgo test command on line, when it runs on the host with a -run pattern and local packages. Steps that build their pattern in the shell, such as from a list of files, are left out.
func parseWorkflowNsgoTest(line, goos string) (workflowRun, bool) {
	rest, ok := cutWorkflowNsgoTest(line)
	if !ok {
		return workflowRun{}, false
	}
	run := workflowRun{goos: goos, goarch: "amd64"}
	if goos == "darwin" {
		run.goarch = "arm64"
	}
	words := shellWords(rest)
	// nsgo test adds nsgocheck to the tags of every host run (test.go), and tags after -- replace the others.
	tags := []string{}
	afterDashes := false
	for i := 0; i < len(words); i++ {
		w := words[i]
		value := func() string {
			if _, v, ok := strings.Cut(w, "="); ok {
				return v
			}
			if i+1 < len(words) {
				i++
				return words[i]
			}
			return ""
		}
		name, _, _ := strings.Cut(strings.TrimLeft(w, "-"), "=")
		switch {
		case w == "--":
			afterDashes = true
		case !strings.HasPrefix(w, "-"):
			if !afterDashes && (w == "." || strings.HasPrefix(w, "./")) {
				run.packages = append(run.packages, w)
			}
		case name == "target":
			return workflowRun{}, false
		case name == "run":
			run.run = value()
		case name == "tags" && afterDashes:
			tags = strings.Split(value(), ",")
		case name == "env" && !afterDashes:
			if k, v, ok := strings.Cut(value(), "="); ok {
				switch k {
				case "GOOS":
					run.goos = v
				case "GOARCH":
					run.goarch = v
				}
			}
		case !afterDashes && slices.Contains([]string{"timeout", "ldflags", "junit", "screenshots", "bench", "device"}, name) && !strings.Contains(w, "="):
			i++
		}
	}
	if run.run == "" || len(run.packages) == 0 || shellExpansion.MatchString(run.run) {
		return workflowRun{}, false
	}
	run.tags = uniqueTags(append(tags, "nsgocheck"))
	return run, true
}

// shellExpansion finds a variable the shell expands into a pattern, which the test cannot read.
var shellExpansion = regexp.MustCompile(`\$[A-Za-z_{(]`)

// shellWords splits a shell command line into words, with quotes removed, up to the end of the first command.
func shellWords(s string) []string {
	var words []string
	var cur strings.Builder
	inWord := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'':
			inWord = true
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				j = len(s) - i - 1
			}
			cur.WriteString(s[i+1 : i+1+j])
			i += j + 1
		case c == '"':
			inWord = true
			for i++; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' && i+1 < len(s) {
					i++
				}
				cur.WriteByte(s[i])
			}
		case c == ' ' || c == '\t':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		case c == '|' || c == '&' || c == ';' || c == '>' || c == '<':
			if inWord {
				words = append(words, cur.String())
			}
			return words
		case c == '\\' && i+1 < len(s):
			i++
			cur.WriteByte(s[i])
			inWord = true
		default:
			cur.WriteByte(c)
			inWord = true
		}
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words
}

// workflowPackageTests lists the top-level tests of run's packages, as go test builds them for its system, architecture and tags.
func workflowPackageTests(t *testing.T, run workflowRun) []string {
	t.Helper()
	cmd := exec.Command("go", append([]string{"list", "-e", "-json=Dir,TestGoFiles,XTestGoFiles", "-tags", strings.Join(run.tags, ",")}, run.packages...)...)
	cmd.Dir = "../.."
	// Listing reads build constraints only; cgo stays on so a cgo package's files list as its runner builds them.
	cmd.Env = append(os.Environ(), "GOOS="+run.goos, "GOARCH="+run.goarch, "CGO_ENABLED=1", "GOFLAGS=")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list %v for %s/%s: %v", run.packages, run.goos, run.goarch, err)
	}
	var names []string
	dec := json.NewDecoder(strings.NewReader(string(out)))
	for dec.More() {
		var pkg struct {
			Dir                       string
			TestGoFiles, XTestGoFiles []string
		}
		if err := dec.Decode(&pkg); err != nil {
			t.Fatal(err)
		}
		for _, name := range slices.Concat(pkg.TestGoFiles, pkg.XTestGoFiles) {
			f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(pkg.Dir, name), nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			for _, decl := range f.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && strings.HasPrefix(fn.Name.Name, "Test") {
					names = append(names, fn.Name.Name)
				}
			}
		}
	}
	return names
}

// literalTestNames returns the names an anchored pattern such as ^(TestA|TestB(C|D))$ matches, when it matches only a finite set of names; nil when it matches by prefix or other means.
func literalTestNames(pattern string) []string {
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return nil
	}
	re = re.Simplify()
	if re.Op != syntax.OpConcat || len(re.Sub) < 2 || re.Sub[0].Op != syntax.OpBeginText || re.Sub[len(re.Sub)-1].Op != syntax.OpEndText {
		return nil
	}
	names, ok := finiteStrings(&syntax.Regexp{Op: syntax.OpConcat, Sub: re.Sub[1 : len(re.Sub)-1]})
	if !ok {
		return nil
	}
	return names
}

// finiteStrings lists every string re matches, when re is made of literals, concatenations, alternations, groups and single characters.
func finiteStrings(re *syntax.Regexp) ([]string, bool) {
	switch re.Op {
	case syntax.OpEmptyMatch:
		return []string{""}, true
	case syntax.OpLiteral:
		if re.Flags&syntax.FoldCase != 0 {
			return nil, false
		}
		return []string{string(re.Rune)}, true
	case syntax.OpCharClass:
		// A small class such as [ab] lists its characters.
		var out []string
		for i := 0; i+1 < len(re.Rune); i += 2 {
			if re.Rune[i+1]-re.Rune[i] > 8 {
				return nil, false
			}
			for r := re.Rune[i]; r <= re.Rune[i+1]; r++ {
				out = append(out, string(r))
			}
		}
		return out, true
	case syntax.OpCapture:
		return finiteStrings(re.Sub[0])
	case syntax.OpQuest:
		sub, ok := finiteStrings(re.Sub[0])
		return append(sub, ""), ok
	case syntax.OpAlternate:
		var out []string
		for _, sub := range re.Sub {
			s, ok := finiteStrings(sub)
			if !ok {
				return nil, false
			}
			out = append(out, s...)
		}
		return out, true
	case syntax.OpConcat:
		out := []string{""}
		for _, sub := range re.Sub {
			s, ok := finiteStrings(sub)
			if !ok {
				return nil, false
			}
			var next []string
			for _, a := range out {
				for _, b := range s {
					next = append(next, a+b)
				}
			}
			out = next
		}
		return out, true
	}
	return nil, false
}
