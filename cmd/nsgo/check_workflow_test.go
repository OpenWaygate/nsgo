package main

import (
	"os"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// check.yml splits -target all between a Linux job and a Mac one, as Apple's targets need Xcode, so a target added to targets must join one of its lists or no workflow vets it. The Linux job also names the experimental HarmonyOS target, which all leaves out, so its nsgoharmony backend is vetted too, and lists each terminal target, the primary architectures on pull requests and the secondary ones in the merge queue.
func TestCheckWorkflowVetsEveryTargetOnce(t *testing.T) {
	data, err := os.ReadFile("../../.github/workflows/check.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Run string
				Env map[string]string
			}
		}
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, job := range workflow.Jobs {
		for _, step := range job.Steps {
			// A step with its own GOFLAGS vets extra build tags, such as Android host development, on top of the default lists.
			if step.Env["GOFLAGS"] != "" {
				continue
			}
			if list, ok := strings.CutPrefix(step.Run, "go tool nsgo check -target "); ok {
				// A flag after the list, such as -jobs, is no target.
				list, _, _ = strings.Cut(list, " ")
				// A group such as tui stands for its targets, as nsgo check expands it; each name expands on its own so a target listed twice still shows twice.
				for name := range strings.SplitSeq(strings.TrimSpace(list), ",") {
					expanded, err := expandTargets([]string{name})
					if err != nil {
						t.Fatal(err)
					}
					got = append(got, expanded...)
				}
			}
		}
	}
	slices.Sort(got)
	want := append(goAndXcodeTargets(), "harmonyos")
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("check.yml vets %v, want each required target %v once", got, want)
	}
}

// Test binaries never build with nsgo_noupdates (noUpdatesBuild), so the updater's _none.go files and the tests constrained to !nsgo_noupdates are vetted only by a check.yml step whose GOFLAGS sets the tag, for each platform that has them.
func TestCheckWorkflowVetsNoUpdatesBuild(t *testing.T) {
	data, err := os.ReadFile("../../.github/workflows/check.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Run string
				Env map[string]string
			}
		}
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	vetted := map[string]bool{}
	for _, job := range workflow.Jobs {
		for _, step := range job.Steps {
			if !slices.Contains(goFlagTags(step.Env["GOFLAGS"]), noUpdatesBuildTag) {
				continue
			}
			if list, ok := strings.CutPrefix(step.Run, "go tool nsgo check -target "); ok {
				list, _, _ = strings.Cut(list, " ")
				for name := range strings.SplitSeq(strings.TrimSpace(list), ",") {
					vetted[name] = true
				}
			}
		}
	}
	for _, name := range []string{"macos_arm64", "linux_x64", "windows_x64", "android_arm64"} {
		if !vetted[name] {
			t.Errorf("no check.yml step vets %s with GOFLAGS -tags=%s; vetted %v", name, noUpdatesBuildTag, vetted)
		}
	}
}
