package main

import (
	"path/filepath"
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
	pats, allActive := idx.narrowPatterns(tuiEval, []string{"./..."}, idx.affectedSet(baseEval, tuiEval))
	if allActive {
		t.Fatalf("expected narrowed patterns for nsgotui, got allActive=true (%v)", pats)
	}
	wantTUI := []string{"./caller", "./caller_testpkg", "./internal/backend"}
	if !slices.Equal(pats, wantTUI) {
		t.Errorf("nsgotui narrowed patterns = %v, want %v", pats, wantTUI)
	}

	// Overlay pass (nsgotest on ./internal/platform/...): only ./internal/platform/macos changes; shared and windows portable tests are skipped.
	testEval := idx.eval(darwinEnv, []string{"nsgotest"})
	platPats, platAll := idx.narrowPatterns(testEval, []string{"./internal/platform/..."}, idx.affectedSet(baseEval, testEval))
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
		idx.affectedSet(tuiEval, tuiTestEval),
		idx.affectedSet(testEval, tuiTestEval),
	)
	if len(tuiPlatPats) != 0 {
		t.Errorf("tui_macos_arm64 nsgotest patterns alongside macos_arm64 = %v, want empty", tuiPlatPats)
	}
}

// An overlay pass's scope, such as ./internal/platform/..., must still vet a scoped package whose own files are unchanged when a package outside the scope that it imports, such as core, changes under the overlay's tags.
func TestCheckIndexOverlayFollowsChangesOutsideItsScope(t *testing.T) {
	p := checkFixture(t)
	writeFiles(t, p.Dir, map[string]string{
		"go.mod":                             "module " + nsgoModule + "\n\ngo 1.27\n",
		"core/core.go":                       "package core\n",
		"core/tool_on.go":                    "//go:build nsgotest\n\npackage core\n\nfunc Register(name string) {}\n",
		"core/tool_off.go":                   "//go:build !nsgotest\n\npackage core\n\nfunc Register() {}\n",
		"internal/platform/menutext/menu.go": "package menutext\n\nimport \"" + nsgoModule + "/core\"\n\nfunc Init() { core.Register() }\n",
		"internal/platform/shared/shared.go": "package shared\n",
		"internal/platform/macos/macos.go":   "//go:build darwin\n\npackage macos\n",
	})
	idx := loadCheckIndex(p.Dir)
	if idx == nil {
		t.Fatal("loadCheckIndex returned nil")
	}
	env := []string{"GOOS=darwin", "GOARCH=arm64", "CGO_ENABLED=0"}
	baseEval := idx.eval(env, nil)
	testEval := idx.eval(env, []string{"nsgotest"})
	pats, _ := idx.narrowPatterns(testEval, []string{"./internal/platform/..."}, idx.affectedSet(baseEval, testEval))
	if want := []string{"./internal/platform/menutext"}; !slices.Equal(pats, want) {
		t.Errorf("nsgotest platform patterns = %v, want %v", pats, want)
	}
}

// go fix reads a package's dependencies, so a package whose own files match another target's must still be fixed again when a module-local package it imports compiles different files.
func TestCheckIndexFixKeysFollowDependencies(t *testing.T) {
	p := checkFixture(t)
	writeFiles(t, p.Dir, map[string]string{
		"go.mod":                "module " + nsgoModule + "\n\ngo 1.27\n",
		"dep/dep_darwin.go":     "package dep\n",
		"dep/dep_windows.go":    "package dep\n",
		"user/user.go":          "package user\n\nimport _ \"" + nsgoModule + "/dep\"\n",
		"user/user_test.go":     "package user\n",
		"portable/portable.go":  "package portable\n",
		"tested/tested.go":      "package tested\n",
		"tested/tested_test.go": "package tested_test\n\nimport _ \"" + nsgoModule + "/user\"\n",
	})
	idx := loadCheckIndex(p.Dir)
	if idx == nil {
		t.Fatal("loadCheckIndex returned nil")
	}
	darwin := idx.fixKeys(idx.eval([]string{"GOOS=darwin", "GOARCH=arm64", "CGO_ENABLED=0"}, nil))
	windows := idx.fixKeys(idx.eval([]string{"GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0"}, nil))
	for _, rel := range []string{"user", "tested", "dep"} {
		if darwin[rel] == windows[rel] {
			t.Errorf("fix key of %s matches across darwin and windows though its dependencies differ", rel)
		}
	}
	if darwin["portable"] == "" || darwin["portable"] != windows["portable"] {
		t.Errorf("fix key of portable = %q and %q, want one shared key", darwin["portable"], windows["portable"])
	}
}

func TestCheckTargetCatchesErrorsInNarrowedTagVariantAndSecondaryFix(t *testing.T) {
	if testing.Short() {
		t.Skip("cross-checks real packages")
	}
	t.Parallel()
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

func TestCheckIndexMatchesGoBuild(t *testing.T) {
	p := checkFixture(t)
	writeFiles(t, p.Dir, map[string]string{
		"go.mod": "module " + nsgoModule + "\n\ngo 1.27\n",
		"cases/plain.go": `package cases

var Plain = 1
`,
		"cases/linux.go": `package cases

var BareOSNameIsNotConstrained = 1
`,
		"cases/foo_linux.go": `package cases

var SuffixLinux = 1
`,
		"cases/foo_darwin_arm64_test.go": `package cases

import "testing"

func TestDarwinArm64(t *testing.T) {}
`,
		"cases/unix_only.go": `//go:build unix

package cases

var UnixOnly = 1
`,
		"cases/cgo_only.go": `//go:build cgo

package cases

var CgoOnly = 1
`,
		"cases/plusbuild.go": `// +build linux darwin
// +build !cgo

package cases

var PlusBuild = 1
`,
		"cases/plusbuild_attached_doc.go": `// +build ignore
package cases

var AttachedToPackageIsNotConstraint = 1
`,
		"cases/block_comment.go": `/* copyright header */

//go:build js && wasm && nsgoharmony

package cases

var BlockComment = 1
`,
		"cases/release_tag.go": `//go:build go1.26

package cases

var ReleaseTag = 1
`,
		"cases/bom_windows.go": "\xef\xbb\xbf//go:build windows\n\npackage cases\n\nvar BOMWindows = 1\n",
		"cases/boring.go": `//go:build boringcrypto

package cases

var Boring = 1
`,
		"cases/malformed.go": `//go:build (unclosed

package cases

var Malformed = 1
`,
	})

	idx := loadCheckIndex(p.Dir)
	if idx == nil {
		t.Fatal("loadCheckIndex returned nil")
	}
	pkg := idx.byRel["cases"]
	if pkg == nil {
		t.Fatal("missing cases package")
	}
	if !pkg.uncertain {
		t.Errorf("expected cases package with malformed //go:build to be marked uncertain")
	}
	for _, f := range pkg.files {
		switch f.name {
		case "plain.go", "linux.go", "plusbuild_attached_doc.go":
			if f.expr != nil || len(f.fileTags) != 0 || f.fallbackHdr != nil {
				t.Errorf("%s should be unconstrained fast-path, got expr=%v fileTags=%v fallback=%v", f.name, f.expr, f.fileTags, f.fallbackHdr != nil)
			}
		case "malformed.go":
			if f.fallbackHdr == nil {
				t.Errorf("malformed.go should retain fallbackHdr for MatchFile")
			}
		default:
			if f.fallbackHdr != nil {
				t.Errorf("%s should parse without MatchFile fallback", f.name)
			}
		}
	}

	combos := []struct {
		env  []string
		tags []string
	}{
		{[]string{"GOOS=darwin", "GOARCH=arm64", "CGO_ENABLED=0"}, nil},
		{[]string{"GOOS=ios", "GOARCH=arm64", "CGO_ENABLED=1"}, nil},
		{[]string{"GOOS=android", "GOARCH=arm64", "CGO_ENABLED=0"}, nil},
		{[]string{"GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0"}, nil},
		{[]string{"GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0"}, []string{"boringcrypto"}},
		{[]string{"GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0"}, []string{"goexperiment.boringcrypto"}},
		{[]string{"GOOS=js", "GOARCH=wasm"}, []string{"nsgoharmony"}},
	}
	casesDir := filepath.Join(p.Dir, "cases")
	for _, combo := range combos {
		ev := idx.eval(combo.env, combo.tags)
		bctx, _, _ := checkBuildContext(combo.env, combo.tags)
		bctx.OpenFile = nil // use real files on disk via go/build.Context.MatchFile
		var wantProd, wantTest []string
		for _, f := range pkg.files {
			match, err := bctx.MatchFile(casesDir, f.name)
			if err != nil {
				match = true
			}
			if !match {
				continue
			}
			if f.isTest {
				wantTest = append(wantTest, f.name)
			} else {
				wantProd = append(wantProd, f.name)
			}
		}
		got := ev["cases"]
		if got.prodSig != strings.Join(wantProd, "\n") || got.testSig != strings.Join(wantTest, "\n") {
			t.Errorf("env=%v tags=%v:\n got prod=%q test=%q\nwant prod=%q test=%q",
				combo.env, combo.tags, got.prodSig, got.testSig, strings.Join(wantProd, "\n"), strings.Join(wantTest, "\n"))
		}
	}
}
