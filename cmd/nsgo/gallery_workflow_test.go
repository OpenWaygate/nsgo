package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The required check Gallery (web) runs every gallery test in the browser, so the merge queue gates on the whole gallery on the web: one run of the package with no -run filter.
func TestGalleryWebCheckRunsTheWholeGallery(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "test.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Name  string
			Steps []struct {
				Name string
				Run  string
			}
		}
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	job, ok := workflow.Jobs["gallery-web"]
	if !ok {
		t.Fatal("test.yml has no gallery-web job")
	}
	if job.Name != "Gallery (web)" {
		t.Errorf("the gallery-web job is named %q, want the required check's name Gallery (web)", job.Name)
	}
	var runs []string
	for _, step := range job.Steps {
		if step.Name == "Test gallery on the target" {
			runs = append(runs, step.Run)
		}
	}
	if len(runs) != 1 {
		t.Fatalf("the gallery-web job has %d steps named Test gallery on the target, want one", len(runs))
	}
	run := runs[0]
	rest, ok := cutWorkflowNsgoTest(run)
	if !ok || !strings.HasPrefix(rest, "-target web ") || !strings.HasSuffix(strings.TrimSpace(run), " ./examples/gallery") {
		t.Errorf("Test gallery on the target does not test ./examples/gallery on the web: %s", run)
	}
	if strings.Contains(run, " -run ") {
		t.Errorf("Test gallery on the target runs only some of the gallery's tests: %s", run)
	}
}
