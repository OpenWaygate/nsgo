package main

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// test.yml's test job runs the suite as one nsgo test of go package patterns.
// A package the patterns miss is never tested; the dev client's nsgodev
// variant runs only when they list its package. So this checks the patterns
// against the module's own packages, expanding them as nsgo test does.
func TestSuiteStepTestsEveryPackage(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../.github/workflows/test.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string
				Run  string
			}
		}
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	var run string
	for _, step := range workflow.Jobs["test"].Steps {
		if step.Name == "Test every package" {
			run = step.Run
		}
	}
	args, ok := cutWorkflowNsgoTest(run)
	if !ok {
		t.Fatalf("the test job has no step Test every package that runs nsgo test: %q", run)
	}
	// The patterns are the arguments that are not flags, before -- hands the rest to go test.
	args, _, _ = strings.Cut(args, " -- ")
	var patterns []string
	for arg := range strings.FieldsSeq(args) {
		if !strings.HasPrefix(arg, "-") {
			patterns = append(patterns, arg)
		}
	}
	if len(patterns) == 0 {
		t.Fatalf("Test every package names no packages: %q", run)
	}
	if len(patterns) == 1 && testsOwnDirIn("../..", patterns[0]) {
		t.Errorf("Test every package names %q, a single path testsOwnDir takes, which nsgo test would not expand as a package pattern", patterns[0])
	}
	tested := goList(t, patterns...)
	all := goList(t, "./...")
	slices.Sort(all)
	slices.Sort(tested)
	if !slices.Equal(all, slices.Compact(tested)) {
		t.Errorf("Test every package tests %d packages, the module has %d; missing %v, unknown %v", len(tested), len(all), difference(all, tested), difference(tested, all))
	}
	if !slices.Contains(tested, nsgoModule+"/internal/dev") {
		t.Errorf("Test every package does not list the dev client, so its nsgodev variant never runs")
	}
}

// goList expands the patterns as `go tool nsgo test` does: from the module
// root, where a directory names its own package and /... its tree.
func goList(t *testing.T, patterns ...string) []string {
	t.Helper()
	cmd := exec.Command("go", append([]string{"list"}, patterns...)...)
	// The patterns are written from the module root, as test.yml has them.
	cmd.Dir = "../.."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list %v: %v: %s", patterns, err, out)
	}
	return strings.Fields(string(out))
}

func difference(a, b []string) []string {
	var out []string
	for _, v := range a {
		if !slices.Contains(b, v) {
			out = append(out, v)
		}
	}
	return out
}
