package main

import (
	"slices"
	"strings"
	"testing"
)

func TestCheckIndexNarrowsTagVariantsAndOverlays(t *testing.T) {
	p := checkFixture(t)
	writeFiles(t, p.Dir, map[string]string{
		"go.mod": "module " + nsgoModule + "\n\ngo 1.27\n",
		"portable/portable.go": `package portable

var Value = 1
`,
		"internal/backend/run_macos.go": `//go:build darwin && !ios && !nsgotui

package backend

func Run() {}
`,
		"internal/backend/run_tui.go": `//go:build nsgotui

package backend

func Run() {}
`,
		"caller/caller.go": `package caller

import "` + nsgoModule + `/internal/backend"

func Start() { backend.Run() }
`,
		"caller_testpkg/caller_test.go": `package caller_testpkg

import (
	"testing"
	"` + nsgoModule + `/caller"
)

func TestStart(t *testing.T) { caller.Start() }
`,
		"indirect_after_test/indirect.go": `package indirect_after_test

import "` + nsgoModule + `/caller_testpkg"

var _ = caller_testpkg.Unused
`,
		"caller_testpkg/keep.go": `package caller_testpkg

var Unused = 1
`,
		"internal/platform/macos/macos.go": `//go:build darwin && !ios

package macos

var OK = 1
`,
		"internal/platform/macos/testhost.go": `//go:build darwin && !ios && nsgotest

package macos

var TestHost = 1
`,
		"internal/platform/shared/shared.go": `package shared

var Shared = 1
`,
		"internal/platform/windows/host_test.go": `package windows

import "testing"

func TestPortable(t *testing.T) {}
`,
	})

	idx := loadCheckIndex(p.Dir)
	if idx == nil {
		t.Fatal("loadCheckIndex returned nil")
	}
	darwinEnv := []string{"GOOS=darwin", "GOARCH=arm64", "CGO_ENABLED=0"}

	// Tag-variant target (tui_macos_arm64 vs macos_arm64): only internal/backend, its prod importer caller, and 1-hop test importer caller_testpkg are affected; portable, indirect_after_test, and internal/platform/* are excluded.
	baseEval := idx.eval(darwinEnv, nil)
	tuiEval := idx.eval(darwinEnv, []string{"nsgotui"})
	pats, allActive := idx.narrowPatterns(tuiEval, []string{"./..."}, idx.affectedSet(idx.pkgs, baseEval, tuiEval))
	if allActive {
		t.Fatalf("expected narrowed patterns for nsgotui, got allActive=true (%v)", pats)
	}
	wantTUI := []string{"./caller", "./caller_testpkg", "./internal/backend"}
	if !slices.Equal(pats, wantTUI) {
		t.Errorf("nsgotui narrowed patterns = %v, want %v", pats, wantTUI)
	}

	// Overlay pass (nsgotest on ./internal/platform/...): only ./internal/platform/macos changes; shared and windows portable tests are skipped.
	platCandidates := idx.matchingPackages([]string{"./internal/platform/..."})
	testEval := idx.eval(darwinEnv, []string{"nsgotest"})
	platPats, platAll := idx.narrowPatterns(testEval, []string{"./internal/platform/..."}, idx.affectedSet(platCandidates, baseEval, testEval))
	if platAll {
		t.Fatalf("expected narrowed nsgotest platform patterns, got allActive=true (%v)", platPats)
	}
	wantPlat := []string{"./internal/platform/macos"}
	if !slices.Equal(platPats, wantPlat) {
		t.Errorf("nsgotest platform patterns = %v, want %v", platPats, wantPlat)
	}

	// tui_macos_arm64's nsgotest overlay when macos_arm64 already ran nsgotest: intersection is empty because macos does not depend on nsgotui.
	tuiTestEval := idx.eval(darwinEnv, []string{"nsgotui", "nsgotest"})
	tuiPlatPats, _ := idx.narrowPatterns(
		tuiTestEval,
		[]string{"./internal/platform/..."},
		idx.affectedSet(platCandidates, tuiEval, tuiTestEval),
		idx.affectedSet(platCandidates, testEval, tuiTestEval),
	)
	if len(tuiPlatPats) != 0 {
		t.Errorf("tui_macos_arm64 nsgotest patterns alongside macos_arm64 = %v, want empty", tuiPlatPats)
	}
}

func TestCheckTargetCatchesErrorsInNarrowedTagVariantAndSecondaryFix(t *testing.T) {
	if testing.Short() {
		t.Skip("cross-checks real packages")
	}
	p := checkFixture(t)
	writeFiles(t, p.Dir, map[string]string{
		"go.mod": "module " + nsgoModule + "\n\ngo 1.27\n",
		"portable/portable.go": `package portable

var Value any = 1
`,
		"internal/backend/run_macos.go": `//go:build darwin && !ios && !nsgotui

package backend

func Run() {}
`,
		"internal/backend/run_windows.go": `//go:build windows && !nsgotui

package backend

func Run() {}
`,
		"internal/backend/run_tui.go": `//go:build nsgotui

package backend

func Run(missing int) {}
`,
		"caller/caller.go": `package caller

import "` + nsgoModule + `/internal/backend"

func Start() { backend.Run() }
`,
		"internal/dev/dev.go": "package dev\n",
		"nsgotest/test.go":    "package nsgotest\n",
	})

	// macos_arm64 passes, while tui_macos_arm64's narrowed vet must still catch caller's broken call into internal/backend under nsgotui.
	err := checkTargets(t.Context(), p, "macos_arm64,tui_macos_arm64", 1)
	if err == nil || !strings.Contains(err.Error(), "tui_macos_arm64") || !strings.Contains(err.Error(), "not enough arguments") {
		t.Fatalf("narrowed tui_macos_arm64 vet missed caller breakage: %v", err)
	}

	// Fix the nsgotui signature, then add an unmodernized Windows-only file and verify secondary-target go fix still catches it.
	writeFiles(t, p.Dir, map[string]string{
		"internal/backend/run_tui.go": `//go:build nsgotui

package backend

func Run() {}
`,
		"winonly/winonly_windows.go": `package winonly

var Legacy interface{}
`,
		"winonly/winonly_other.go": `//go:build !windows

package winonly

var Legacy any
`,
	})
	err = checkTargets(t.Context(), p, "macos_arm64,windows_x64", 1)
	if err == nil || !strings.Contains(err.Error(), "windows_x64") || !strings.Contains(err.Error(), "go fix:") || !strings.Contains(err.Error(), "any") {
		t.Fatalf("narrowed secondary-target go fix missed Windows-only modernization issue: %v", err)
	}
}

func TestVetBaseTarget(t *testing.T) {
	active := []string{
		"macos_arm64", "windows_x64", "linux_x64", "web",
		"tui_macos_arm64", "tui_windows_x64", "tui_linux_x64",
		"android_arm64", "harmonyos",
		"miniprogram_wechat", "miniprogram_alipay",
		"minigame_wechat", "minigame_douyin",
	}
	for _, tc := range []struct {
		target, want string
	}{
		{"macos_arm64", ""},
		{"tui_macos_arm64", "macos_arm64"},
		{"tui_windows_x64", "windows_x64"},
		{"tui_linux_x64", "linux_x64"},
		{"harmonyos", "web"},
		{"miniprogram_wechat", ""},
		{"miniprogram_alipay", "miniprogram_wechat"},
		{"minigame_wechat", "miniprogram_wechat"},
		{"minigame_douyin", "minigame_wechat"},
		{"android_arm64", ""},
	} {
		if got := vetBaseTarget(tc.target, active); got != tc.want {
			t.Errorf("vetBaseTarget(%q) = %q, want %q", tc.target, got, tc.want)
		}
	}
	// Standalone tag-variant targets have no base target.
	if got := vetBaseTarget("tui_macos_arm64", []string{"tui_macos_arm64"}); got != "" {
		t.Errorf("standalone tui_macos_arm64 base = %q, want empty", got)
	}
}

func TestSmallJSONCacheKeys(t *testing.T) {
	env := []string{"GOOS=darwin", "GOARCH=arm64", "CGO_ENABLED=0"}
	exact1, all1 := smallJSONCacheKeys("/repo", env, []string{"-e", "-test", "-tags", "nsgotui", "-p", "2", "./..."})
	exact2, all2 := smallJSONCacheKeys("/repo", env, []string{"-e", "-test", "-tags", "nsgotui", "-p", "4", "./audio/voice", "./camera"})
	if exact1 == exact2 {
		t.Fatalf("different package subsets collided: %q", exact1)
	}
	if all1 != exact1 {
		t.Errorf("all1 = %q, want exact1 = %q", all1, exact1)
	}
	if all2 != all1 {
		t.Errorf("subset allKey %q != module allKey %q", all2, all1)
	}
}
