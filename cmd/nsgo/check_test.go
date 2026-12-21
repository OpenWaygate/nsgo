package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func checkFixture(t *testing.T) *project {
	t.Helper()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod":  "module checkfixture\n\ngo 1.26\n",
		"main.go": "package fixture\nvar Value = 1\n",
	})
	p, err := loadOrDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCheckTargetCompilesTheRepositoryTestHosts(t *testing.T) {
	p := checkFixture(t)
	writeFiles(t, p.Dir, map[string]string{
		"go.mod": "module " + nsgoModule + "\n\ngo 1.26\n",
		"internal/platform/harmonyos/testhost.go": `//go:build js && wasm && nsgoharmony && nsgotest

package harmonyos

type surface interface { ChooseDockMenu(uint32) error }
type testSurface struct{}
var _ surface = (*testSurface)(nil)
`,
	})
	err := checkTargets(t.Context(), p, "harmonyos", 0)
	if err == nil || !strings.Contains(err.Error(), "ChooseDockMenu") {
		t.Fatalf("a broken test host passed the target check: %v", err)
	}
	file := filepath.Join(p.Dir, "internal/platform/harmonyos/testhost.go")
	source, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, append(source, []byte("\nfunc (*testSurface) ChooseDockMenu(uint32) error { return nil }\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkTargets(t.Context(), p, "harmonyos", 0); err != nil {
		t.Fatalf("a complete test host failed the target check: %v", err)
	}
}

func TestCheckTargetGuardsRepositoryWithGoFix(t *testing.T) {
	if testing.Short() {
		t.Skip("cross-checks with go fix")
	}
	t.Parallel()
	p := checkFixture(t)
	writeFiles(t, p.Dir, map[string]string{
		"go.mod": "module " + nsgoModule + "\n\ngo 1.27\n",
		"main.go": `package fixture

var AnyValue interface{}
`,
		"internal/dev/dev.go": "package dev\n",
		"nsgotest/test.go":    "package nsgotest\n",
		"internal/platform/linux/host.go": `//go:build linux && (nsgotest || nsgoautomation)

package linux

var HostOK = true
`,
	})
	err := checkTargets(t.Context(), p, "linux_x64", 0)
	if err == nil || !strings.Contains(err.Error(), "go fix:") || !strings.Contains(err.Error(), "any") {
		t.Fatalf("unmodernized repository code passed the target check: %v", err)
	}
	if !strings.Contains(err.Error(), "with: GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go fix ./...") {
		t.Fatalf("the failure does not name the command that applies the fix: %v", err)
	}
	writeFiles(t, p.Dir, map[string]string{
		"main.go": `package fixture

var AnyValue any
`,
	})
	if err := checkTargets(t.Context(), p, "linux_x64", 0); err != nil {
		t.Fatalf("modernized repository code failed the target check: %v", err)
	}
}

// A check of one directory of the repository, as a contributor runs it for the package they changed, still fails on what CI's check of the root does, including a test file only that target builds.
func TestCheckTargetGuardsRepositorySubdirectoryWithGoFix(t *testing.T) {
	if testing.Short() {
		t.Skip("cross-checks with go fix")
	}
	t.Parallel()
	root := checkFixture(t)
	writeFiles(t, root.Dir, map[string]string{
		"go.mod":              "module " + nsgoModule + "\n\ngo 1.27\n",
		"internal/dev/dev.go": "package dev\n",
		"nsgotest/test.go":    "package nsgotest\n",
		"internal/platform/linux/host.go": `//go:build linux

package linux

var HostOK = true
`,
		"internal/platform/linux/host_test.go": `//go:build linux

package linux

import "testing"

func TestHost(t *testing.T) {
	var v interface{} = HostOK
	_ = v
}
`,
	})
	p, err := loadOrDir(filepath.Join(root.Dir, "internal/platform/linux"))
	if err != nil {
		t.Fatal(err)
	}
	err = checkTargets(t.Context(), p, "linux_x64", 0)
	if err == nil || !strings.Contains(err.Error(), "go fix:") || !strings.Contains(err.Error(), "any") {
		t.Fatalf("unmodernized code passed the check of its directory: %v", err)
	}
	if !strings.Contains(err.Error(), "with: GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go fix ./internal/platform/linux/...") {
		t.Fatalf("the failure does not name the command that applies the fix at the root: %v", err)
	}
	writeFiles(t, root.Dir, map[string]string{
		"internal/platform/linux/host_test.go": `//go:build linux

package linux

import "testing"

func TestHost(t *testing.T) {
	var v any = HostOK
	_ = v
}
`,
	})
	if err := checkTargets(t.Context(), p, "linux_x64", 0); err != nil {
		t.Fatalf("modernized code failed the check of its directory: %v", err)
	}
}

func TestPatternsInTree(t *testing.T) {
	patterns := []string{"./...", ".", "./internal/dev", "./internal/platform/..."}
	for _, tc := range []struct {
		sub  string
		want []string
	}{
		{".", patterns},
		{"internal", []string{"./internal/...", "./internal/dev", "./internal/platform/..."}},
		{"internal/platform/windows", []string{"./internal/platform/windows/...", "./internal/platform/windows/..."}},
		{"internal/dev", []string{"./internal/dev/...", "./internal/dev"}},
		{"internal/devtools", []string{"./internal/devtools/..."}},
		{"ui", []string{"./ui/..."}},
	} {
		if got := patternsInTree(tc.sub, patterns); !slices.Equal(got, tc.want) {
			t.Errorf("patternsInTree(%q) = %q, want %q", tc.sub, got, tc.want)
		}
	}
}

func TestFixCommand(t *testing.T) {
	got := fixCommand([]string{"GOOS=ios", "CGO_CFLAGS=-isysroot /SDKs/iPhone OS.sdk"}, []string{"fix", "-tags", "a,b", "-diff", "-p", "4", "./..."})
	want := `GOOS=ios 'CGO_CFLAGS=-isysroot /SDKs/iPhone OS.sdk' go fix -tags a,b ./...`
	if got != want {
		t.Fatalf("fixCommand = %s, want %s", got, want)
	}
}

// missingXcode also exercises a Mac whose selected Xcode has no mobile SDKs. The go command remains real, so the tests verify cross-target vetting.
func missingXcode(t *testing.T) {
	checkXcrun(t, "echo 'Xcode SDK unavailable' >&2\nexit 1\n")
}

func checkXcrun(t *testing.T, body string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the unavailable Xcode fixture uses a shell script")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "xcrun"), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestCheckAllWithMissingWatchSDK(t *testing.T) {
	if testing.Short() || runtime.GOOS != "darwin" {
		t.Skip("cross-vets with real iOS and tvOS SDKs")
	}
	for _, name := range []string{"ios", "ios_simulator", "tvos", "tvos_simulator"} {
		if _, err := vetEnv(t.Context(), name); err != nil {
			t.Skipf("needs the %s SDK: %v", name, err)
		}
	}
	checkXcrun(t, "case \"$2\" in\n  watchos|watchsimulator) exit 1;;\nesac\nexec /usr/bin/xcrun \"$@\"\n")
	p := checkFixture(t)
	var err error
	out := captureStderr(t, func() { err = check(t.Context(), p, "all", 0) })
	if err != nil {
		t.Fatalf("check with only watchOS missing: %v\n%s", err, out)
	}
	for _, name := range []string{"ios", "ios_simulator", "tvos", "tvos_simulator", "android_arm64", "web"} {
		if !strings.Contains(out, "vetted for "+name) {
			t.Errorf("did not vet available %s:\n%s", name, out)
		}
	}
	if !strings.Contains(out, "skipped watchos, watchos_simulator: the watchOS SDK needs Xcode") || strings.Count(out, "skipped ") != 1 {
		t.Errorf("missing the unavailable SDK summary:\n%s", out)
	}
}

func TestCheckAllWithoutXcode(t *testing.T) {
	if testing.Short() {
		t.Skip("cross-vets a real package")
	}
	missingXcode(t)
	p := checkFixture(t)
	var err error
	out := captureStderr(t, func() { err = check(t.Context(), p, "all", 0) })
	if err != nil {
		t.Fatalf("check all without Xcode: %v\n%s", err, out)
	}
	for _, name := range []string{"macos_arm64", "macos_x64", "windows_arm64", "windows_x64", "linux_arm64", "linux_x64", "android_arm64", "web"} {
		if !strings.Contains(out, "vetted for "+name) {
			t.Errorf("did not vet %s:\n%s", name, out)
		}
	}
	reason := "they need macOS with Xcode"
	if runtime.GOOS == "darwin" {
		reason = "the iOS SDK needs Xcode: xcrun --sdk iphoneos --show-sdk-path"
	}
	if !strings.Contains(out, "skipped ios, ios_simulator, tvos, tvos_simulator, watchos, watchos_simulator: "+reason) || strings.Count(out, "skipped ") != 1 {
		t.Errorf("missing one summary of unavailable Apple targets and why:\n%s", out)
	}
}

func TestCheckExplicitAppleWithoutXcode(t *testing.T) {
	if testing.Short() {
		t.Skip("cross-vets a real package")
	}
	missingXcode(t)
	p := checkFixture(t)
	for _, target := range []string{"ios", "ios_simulator", "tvos", "tvos_simulator", "watchos", "watchos_simulator", "ios,tvos", "all,ios", "ios,all"} {
		t.Run(target, func(t *testing.T) {
			var err error
			out := captureStderr(t, func() { err = check(t.Context(), p, target, 0) })
			if err == nil || !strings.Contains(err.Error(), "Xcode") {
				t.Fatalf("explicit Apple target: %v\n%s", err, out)
			}
			if strings.Contains(target, "all") && !strings.Contains(out, "vetted for web") {
				t.Errorf("an explicit unavailable target prevented later checks:\n%s", out)
			}
			if target == "ios,tvos" && (!strings.Contains(err.Error(), "iOS") || !strings.Contains(err.Error(), "tvOS")) {
				t.Errorf("lost an explicit target's error: %v", err)
			}
		})
	}
}

func TestCheckTargetsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// Cancellation must fail before any SDK lookup, project access or skip.
	if err := checkTargets(ctx, nil, "all", 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled check: %v", err)
	}
}

func TestCheckTargetFailuresContinue(t *testing.T) {
	if testing.Short() {
		t.Skip("cross-vets a real package")
	}
	p := checkFixture(t)
	writeFiles(t, p.Dir, map[string]string{
		"bad_windows.go": "package fixture\nvar _ = missingWindowsValue\n",
	})
	// One at a time, half the CPUs, and two at once all continue past failures.
	for _, jobs := range []int{0, 1, 2} {
		var err error
		out := captureStderr(t, func() { err = check(t.Context(), p, "windows_arm64,web", jobs) })
		if err == nil || !strings.Contains(err.Error(), "missingWindowsValue") || !strings.Contains(err.Error(), "windows_arm64") {
			t.Fatalf("-jobs %d: target vet error was lost: %v\n%s", jobs, err, out)
		}
		if !strings.Contains(out, "vetted for web") {
			t.Errorf("-jobs %d: a failed vet prevented the following target:\n%s", jobs, out)
		}
	}
}

func TestCheckTargetEmptyPackageSets(t *testing.T) {
	// Use the runner for vet; the JSON policy needs no package scan when
	// the user already picked an experiment.
	t.Setenv("GOEXPERIMENT", "nojsonv2")
	const noPackages = "go: warning: \"./...\" matched no packages\nno packages to vet\n"
	tests := []struct {
		name, targets        string
		linux, web           string
		wantError, neverSays string
		wantLines            []string
		noXcode              bool
	}{
		{
			name: "mixed", targets: "linux,web", web: noPackages,
			wantLines: []string{"vetted for linux_arm64", "vetted for linux_x64", "skipped web: no packages match ./... under the build constraints"},
			neverSays: "vetted for web",
		},
		{
			name: "all empty", targets: "web,linux", linux: noPackages, web: noPackages,
			wantError: "nothing was vetted",
			wantLines: []string{"skipped web, linux_arm64, linux_x64: no packages match ./... under the build constraints"},
			neverSays: "vetted for ",
		},
		{
			name: "additional diagnostic", targets: "web,linux_arm64",
			web:       noPackages + "broken.go:4:9: undefined: missing\n",
			wantError: "web: go vet failed\n" + noPackages + "broken.go:4:9: undefined: missing",
			wantLines: []string{"vetted for linux_arm64"}, neverSays: "skipped web",
		},
		{
			name: "missing SDKs and empty web", targets: "web,all", web: noPackages, noXcode: true,
			wantLines: []string{
				"skipped web: no packages match ./... under the build constraints",
				"skipped ios, ios_simulator, tvos, tvos_simulator, watchos, watchos_simulator:",
				"Xcode",
			},
			neverSays: "vetted for web",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := checkFixture(t)
			ctx := withProcessRunner(t, func(_ context.Context, cmd processCommand) ([]byte, error) {
				switch {
				case cmd.name == "xcrun" && tc.noXcode:
					return nil, errors.New("Xcode SDK unavailable")
				case cmd.name == "go" && len(cmd.args) == 2 && cmd.args[0] == "env" && cmd.args[1] == "GOFLAGS":
					return nil, nil
				case cmd.name == "go" && len(cmd.args) >= 2 && cmd.args[0] == "vet" && cmd.args[len(cmd.args)-1] == "./...":
					var diagnostic string
					switch envTarget(cmd.env) {
					case "linux_arm64", "linux_x64":
						diagnostic = tc.linux
					case "js_wasm":
						diagnostic = tc.web
					}
					if diagnostic != "" {
						return []byte(diagnostic), errors.New("exit status 1")
					}
					return nil, nil
				default:
					return nil, fmt.Errorf("unexpected command %s %q", cmd.name, cmd.args)
				}
			})
			var err error
			out := captureStderr(t, func() { err = checkTargets(ctx, p, tc.targets, 0) })
			if tc.wantError == "" && err != nil || tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
				t.Fatalf("check returned %v, wanted error %q:\n%s", err, tc.wantError, out)
			}
			rest := out
			for _, want := range tc.wantLines {
				if strings.HasPrefix(want, "vetted for ") {
					if !strings.Contains(out, want) {
						t.Fatalf("missing %q:\n%s", want, out)
					}
					continue
				}
				_, after, ok := strings.Cut(rest, want)
				if !ok {
					t.Fatalf("missing or out of order %q:\n%s", want, out)
				}
				rest = after
			}
			if strings.Contains(out, tc.neverSays) {
				t.Errorf("unexpected %q:\n%s", tc.neverSays, out)
			}
		})
	}
}

func TestCheckTargetSkipsRealBuildConstraints(t *testing.T) {
	if testing.Short() {
		t.Skip("cross-vets a real package")
	}
	p := checkFixture(t)
	writeFiles(t, p.Dir, map[string]string{
		"main.go": "//go:build !js && !wasip1\n\npackage fixture\n\nvar Value = 1\n",
	})
	var err error
	out := captureStderr(t, func() { err = check(t.Context(), p, "linux,web", 0) })
	if err != nil || !strings.Contains(out, "vetted for linux_arm64") || !strings.Contains(out, "skipped web: no packages match ./...") {
		t.Fatalf("check did not vet the Linux-only package and skip web: %v\n%s", err, out)
	}
}

// A bare OS name vets that OS, as nsgo test -target spells it (#589).
func TestCheckBareOSTarget(t *testing.T) {
	if testing.Short() {
		t.Skip("cross-vets a real package")
	}
	p := checkFixture(t)
	for _, target := range []string{"windows", "linux"} {
		var err error
		out := captureStderr(t, func() { err = check(t.Context(), p, target, 0) })
		if err != nil {
			t.Fatalf("check %q: %v\n%s", target, err, out)
		}
		for _, name := range []string{target + "_arm64", target + "_x64"} {
			if !strings.Contains(out, "vetted for "+name) {
				t.Errorf("check %q did not vet %s:\n%s", target, name, out)
			}
		}
	}
}

// An explicit target vets that target alone: the host's vet, here failing, is the plain check's (#652).
func TestCheckTargetSkipsTheHostVet(t *testing.T) {
	if testing.Short() {
		t.Skip("vets a real package")
	}
	p := checkFixture(t)
	writeFiles(t, p.Dir, map[string]string{
		"bad_host.go": "//go:build !js\n\npackage fixture\n\nvar _ = missingHostValue\n",
	})
	var err error
	out := captureStderr(t, func() { err = check(t.Context(), p, "", 0) })
	if err == nil || !strings.Contains(err.Error(), "missingHostValue") {
		t.Fatalf("the plain check passed a broken host build: %v\n%s", err, out)
	}
	out = captureStderr(t, func() { err = check(t.Context(), p, "web", 0) })
	if err != nil {
		t.Fatalf("check -target web vetted the host: %v\n%s", err, out)
	}
	if !strings.Contains(out, "vetted for web") || strings.Contains(out, "✓ vetted\n") {
		t.Errorf("check -target web did not vet web alone:\n%s", out)
	}
}

// fakeGo puts a go command first on PATH that answers go env -json with {} and records each go vet's arguments in the returned log, and how many vets ran at its start in the returned counts, each vet taking a while.
func fakeGo(t *testing.T) (log, counts string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake go command is a shell script")
	}
	dir := t.TempDir()
	log, counts = filepath.Join(dir, "vet.log"), filepath.Join(dir, "counts.log")
	running := filepath.Join(dir, "running")
	script := `#!/bin/sh
if [ "$1" = env ] && [ "$2" = -json ]; then
	echo '{}'
	exit 0
fi
[ "$1" = vet ] || exit 0
echo "$*" >> '` + log + `'
mkdir -p '` + running + `'
touch '` + running + `'/$$
ls '` + running + `' | wc -l >> '` + counts + `'
sleep 0.5
rm '` + running + `'/$$
`
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GOENV", filepath.Join(dir, "goenv"))
	return log, counts
}

// -jobs bounds how many targets are vetted at once (defaulting to half the CPUs
// when 0), and compileWorkers(slots) sets each go vet's -p workers (#652).
func TestCheckTargetsJobs(t *testing.T) {
	p := checkFixture(t)
	const targetCount = 5
	defaultSlots := min(max(1, runtime.NumCPU()/2), targetCount)
	for _, tc := range []struct {
		jobs, most, wantP int
	}{
		{0, defaultSlots, compileWorkers(defaultSlots)},
		{1, 1, compileWorkers(1)},
		{2, 2, compileWorkers(2)},
		{3, 3, compileWorkers(3)},
	} {
		log, counts := fakeGo(t)
		if err := checkTargets(t.Context(), p, "linux_x64,linux_arm64,windows_x64,windows_arm64,web", tc.jobs); err != nil {
			t.Fatalf("-jobs %d: %v", tc.jobs, err)
		}
		data, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		vets := strings.Split(strings.TrimSpace(string(data)), "\n")
		if len(vets) != targetCount {
			t.Fatalf("-jobs %d ran %d vets, not one a target:\n%s", tc.jobs, len(vets), data)
		}
		wantFlag := fmt.Sprintf(" -p %d ", tc.wantP)
		for _, vet := range vets {
			if !strings.Contains(vet, wantFlag) {
				t.Errorf("-jobs %d ran go %s, want %s", tc.jobs, vet, strings.TrimSpace(wantFlag))
			}
		}
		data, err = os.ReadFile(counts)
		if err != nil {
			t.Fatal(err)
		}
		most := 0
		for field := range strings.FieldsSeq(string(data)) {
			n, err := strconv.Atoi(field)
			if err != nil {
				t.Fatal(err)
			}
			most = max(most, n)
		}
		// A loaded machine may start them apart, but never more at once than slots.
		if most > tc.most || tc.jobs == 1 && most != 1 {
			t.Errorf("-jobs %d ran up to %d vets at once (max %d)", tc.jobs, most, tc.most)
		}
	}
}

func TestCheckTargetsDedupsGoFixAndCoversHostDev(t *testing.T) {
	t.Setenv("GOEXPERIMENT", "nojsonv2")
	p := checkFixture(t)
	writeFiles(t, p.Dir, map[string]string{
		"go.mod":                                "module " + nsgoModule + "\n\ngo 1.27\n",
		"portable/portable.go":                  "package portable\nvar OK = 1\n",
		"arch/arch_darwin.go":                   "package arch\nvar OS = \"darwin\"\n",
		"arch/arch_windows_arm64.go":            "package arch\nvar OS = \"win-arm64\"\n",
		"arch/arch_windows_amd64.go":            "package arch\nvar OS = \"win-amd64\"\n",
		"arch/arch_linux.go":                    "package arch\nvar OS = \"linux\"\n",
		"internal/platform/macos/testhost.go":   "//go:build darwin && !ios && nsgotest\n\npackage macos\nvar Host = 1\n",
		"internal/platform/windows/testhost.go": "//go:build windows && nsgotest\n\npackage windows\nvar Host = 1\n",
		"internal/platform/linux/testhost.go":   "//go:build linux && !android && nsgotest\n\npackage linux\nvar Host = 1\n",
		"internal/platform/shared/shared.go":    "package shared\nvar Shared = 1\n",
	})

	var mu sync.Mutex
	var calls []string
	ctx := withProcessRunner(t, func(_ context.Context, cmd processCommand) ([]byte, error) {
		if cmd.name == "go" && len(cmd.args) == 2 && cmd.args[0] == "env" {
			return nil, nil
		}
		if cmd.name == "go" && len(cmd.args) > 0 && (cmd.args[0] == "vet" || cmd.args[0] == "fix") {
			mu.Lock()
			calls = append(calls, lastEnvValue(cmd.env, "GOOS")+"/"+lastEnvValue(cmd.env, "GOARCH")+" "+strings.Join(cmd.args, " "))
			mu.Unlock()
		}
		return nil, nil
	})

	// macos_universal vets as darwin/arm64, so it shares macos_arm64's go fix pass; each Windows architecture compiles its own arch file and gets its own narrowed go fix pass, while portable packages are fixed only once. On an arm64 Mac the host is macos_arm64, whose dev client go fix must still run when macos_universal claims the pass first.
	names := []string{"macos_universal", "macos_arm64", "windows_arm64", "windows_x64"}
	want := map[string]int{"darwin/arm64": 1, "windows/arm64": 1, "windows/amd64": 1}
	host := hostTargetName()
	if host != "" && !slices.Contains(names, host) {
		names = append(names, host)
		env, err := vetEnv(t.Context(), host)
		if err != nil {
			t.Fatal(err)
		}
		// An Intel Mac's host compiles the same files as darwin/arm64, which already claimed them.
		if goos := lastEnvValue(env, "GOOS"); goos != "darwin" {
			want[goos+"/"+lastEnvValue(env, "GOARCH")] = 1
		}
	}
	for _, jobs := range []int{1, 0} {
		mu.Lock()
		calls = nil
		mu.Unlock()
		if err := checkTargets(ctx, p, strings.Join(names, ","), jobs); err != nil {
			t.Fatalf("-jobs %d: %v", jobs, err)
		}
		mainFixes := map[string]int{}
		var macosTestFixes, winTestFixes, linuxTestFixes, sharedTestFixes int
		var portableFixes, hostDevVets, hostDevFixes int
		for _, c := range calls {
			platform, args, _ := strings.Cut(c, " ")
			switch {
			case strings.HasPrefix(args, "fix ") && strings.Contains(args, "-tags nsgodev ") && strings.HasSuffix(args, " . ./internal/dev"):
				hostDevFixes++
			case strings.HasPrefix(args, "vet ") && strings.Contains(args, "-tags nsgodev ") && strings.HasSuffix(args, " . ./internal/dev"):
				hostDevVets++
			case strings.HasPrefix(args, "fix ") && strings.Contains(args, "-tags nsgotest "):
				if strings.Contains(args, "./internal/platform/macos") {
					macosTestFixes++
				}
				if strings.Contains(args, "./internal/platform/windows") {
					winTestFixes++
				}
				if strings.Contains(args, "./internal/platform/linux") {
					linuxTestFixes++
				}
				if strings.Contains(args, "./internal/platform/shared") {
					sharedTestFixes++
				}
			case strings.HasPrefix(args, "fix "):
				mainFixes[platform]++
				if strings.HasSuffix(args, " ./...") || strings.Contains(args, "./portable") {
					portableFixes++
				}
			}
		}
		if !maps.Equal(mainFixes, want) {
			t.Errorf("-jobs %d: main fixes %v, want %v\ncalls: %q", jobs, mainFixes, want, calls)
		}
		if portableFixes != 1 {
			t.Errorf("-jobs %d: portable package fixed %d times, want 1\ncalls: %q", jobs, portableFixes, calls)
		}
		if macosTestFixes != 1 || winTestFixes != 1 || sharedTestFixes != 0 {
			t.Errorf("-jobs %d: nsgotest fixes macos=%d windows=%d shared=%d, want 1, 1, 0\ncalls: %q", jobs, macosTestFixes, winTestFixes, sharedTestFixes, calls)
		}
		if host == "linux_x64" || host == "linux_arm64" {
			if linuxTestFixes != 1 {
				t.Errorf("-jobs %d: linux nsgotest fixes=%d, want 1\ncalls: %q", jobs, linuxTestFixes, calls)
			}
		}
		if host != "" && (hostDevVets != 1 || hostDevFixes != 1) {
			t.Errorf("-jobs %d: host nsgodev vets=%d fixes=%d, want 1 each\ncalls: %q", jobs, hostDevVets, hostDevFixes, calls)
		}
	}
}

func TestCheckRejectsNegativeJobs(t *testing.T) {
	if err := check(t.Context(), checkFixture(t), "web", -1); err == nil || !strings.Contains(err.Error(), "-jobs") {
		t.Fatalf("check -jobs -1: %v", err)
	}
}

// A second check of a module waits for the first, saying which process it waits for, and goes on once it ends (#652).
func TestCheckLockWaitsForTheModulesOtherCheck(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("checks take no lock here")
	}
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"go.mod": "module lockfixture\n\ngo 1.26\n", "app/main.go": "package main\n"})
	unlock, err := lockCheck(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	// Cancelling a waiting check ends its wait.
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, err := lockCheck(ctx, filepath.Join(root, "app")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a check of the same module's app did not wait: %v", err)
	}
	released := make(chan time.Time, 1)
	time.AfterFunc(500*time.Millisecond, func() {
		released <- time.Now()
		unlock()
	})
	var second func()
	out := captureStderr(t, func() { second, err = lockCheck(t.Context(), filepath.Join(root, "app")) })
	returned := time.Now()
	if err != nil {
		t.Fatal(err)
	}
	defer second()
	if at := <-released; returned.Before(at) {
		t.Error("the second check went on before the first ended")
	}
	if want := fmt.Sprintf("(pid %d)", os.Getpid()); !strings.Contains(out, want) || strings.Count(out, "waiting") != 1 {
		t.Errorf("want one note naming %s:\n%s", want, out)
	}
}

// A lock file left by a check that ended without unlocking, as a killed one does, holds no later check.
func TestCheckLockOutlivesItsHolder(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"go.mod": "module lockfixture\n\ngo 1.26\n", ".nsgo/check.lock": "99999999\n"})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	unlock, err := lockCheck(ctx, root)
	if err != nil {
		t.Fatalf("a stale lock file held the check: %v", err)
	}
	unlock()
}

// nsgo check -target android_arm64 warns about a linked module whose nsgo-module.yaml targets lacks that target, and says nothing about a module without the file or when the target is listed (#2462).
func TestCheckTargetWarnsOnUnsupportedLinkedModule(t *testing.T) {
	if testing.Short() {
		t.Skip("cross-vets a real package")
	}
	root := t.TempDir()
	mediaDir := filepath.Join(root, "media")
	plainDir := filepath.Join(root, "plain")
	appDir := filepath.Join(root, "app")
	writeFiles(t, mediaDir, map[string]string{
		"go.mod":           "module example.com/media\n\ngo 1.26\n",
		"nsgo-module.yaml": "version: 1\ntargets: [macos, windows_x64, ios]\n",
		"player/player.go": "package player\n\nfunc Play() {}\n",
	})
	writeFiles(t, plainDir, map[string]string{
		"go.mod":   "module example.com/plain\n\ngo 1.26\n",
		"plain.go": "package plain\n\nfunc Hello() {}\n",
	})
	writeFiles(t, appDir, map[string]string{
		"go.mod": `module example.com/app

go 1.26

require (
	example.com/media v0.0.0
	example.com/plain v0.0.0
)

replace (
	example.com/media => ` + filepath.ToSlash(mediaDir) + `
	example.com/plain => ` + filepath.ToSlash(plainDir) + `
)
`,
		"main.go": `package app

import (
	"example.com/media/player"
	"example.com/plain"
)

func Run() {
	player.Play()
	plain.Hello()
}
`,
	})
	p, err := loadOrDir(appDir)
	if err != nil {
		t.Fatal(err)
	}

	out := captureStderr(t, func() { err = check(t.Context(), p, "android_arm64", 0) })
	if err != nil {
		t.Fatalf("check -target android_arm64: %v\n%s", err, out)
	}
	want := "example.com/media does not list android_arm64 in nsgo-module.yaml targets"
	if !strings.Contains(out, want) {
		t.Errorf("check -target android_arm64 output lacks %q:\n%s", want, out)
	}
	if strings.Contains(out, "example.com/plain") {
		t.Errorf("check -target android_arm64 warned about a module without nsgo-module.yaml:\n%s", out)
	}

	out = captureStderr(t, func() { err = check(t.Context(), p, "macos_arm64", 0) })
	if err != nil {
		t.Fatalf("check -target macos_arm64: %v\n%s", err, out)
	}
	if strings.Contains(out, "warn") {
		t.Errorf("check -target macos_arm64 emitted an unexpected warning:\n%s", out)
	}
}

func TestCheckTargetOrderDispatchesBaseTargetsFirst(t *testing.T) {
	t.Parallel()
	names := []string{"macos_arm64", "tui_macos_arm64", "windows_x64", "harmonyos", "linux_x64", "web", "tui_linux_x64", "android_arm64"}
	order := checkTargetOrder(names, names)
	got := make([]string, len(order))
	for i, idx := range order {
		got[i] = names[idx]
	}
	want := []string{"macos_arm64", "windows_x64", "linux_x64", "web", "android_arm64", "tui_macos_arm64", "harmonyos", "tui_linux_x64"}
	if !slices.Equal(got, want) {
		t.Fatalf("checkTargetOrder = %v, want %v", got, want)
	}
}

func TestHasLinkedModuleManifests(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	plainDir := filepath.Join(root, "plain")
	kitDir := filepath.Join(root, "kit")
	appDir := filepath.Join(root, "app")
	writeFiles(t, plainDir, map[string]string{
		"go.mod":   "module example.com/plain\n\ngo 1.26\n",
		"plain.go": "package plain\n",
	})
	writeFiles(t, kitDir, map[string]string{
		"go.mod":           "module example.com/kit\n\ngo 1.26\n",
		"nsgo-module.yaml": "version: 1\ntargets: [linux_x64]\n",
		"kit.go":           "package kit\n",
	})
	writeFiles(t, appDir, map[string]string{
		"go.mod":  "module example.com/app\n\ngo 1.26\n\nrequire example.com/plain v0.0.0\n\nreplace example.com/plain => " + filepath.ToSlash(plainDir) + "\n",
		"main.go": "package app\n\nimport _ \"example.com/plain\"\n",
	})
	if hasLinkedModuleManifests(t.Context(), appDir, []string{"GOWORK=off"}) {
		t.Fatal("reported linked module manifests for a module with none")
	}
	t.Run("escaping manifest symlink", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks need extra privileges on Windows")
		}
		link := filepath.Join(plainDir, moduleManifestName)
		if err := os.Symlink(filepath.Join(root, "missing"), link); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(link)
		p := &project{}
		p.Dir = appDir
		warnings := checkLinkedModuleTargets(t.Context(), p, "linux_x64", []string{"GOWORK=off"}, nil)
		if len(warnings) != 1 || !strings.Contains(warnings[0], "example.com/plain: nsgo-module.yaml") {
			t.Fatalf("expected a warning for a manifest outside the module root, got %v", warnings)
		}
	})
	writeFiles(t, appDir, map[string]string{
		"go.mod":  "module example.com/app\n\ngo 1.26\n\nrequire (\n\texample.com/plain v0.0.0\n\texample.com/kit v0.0.0\n)\n\nreplace (\n\texample.com/plain => " + filepath.ToSlash(plainDir) + "\n\texample.com/kit => " + filepath.ToSlash(kitDir) + "\n)\n",
		"main.go": "package app\n\nimport (\n\t_ \"example.com/plain\"\n\t_ \"example.com/kit\"\n)\n",
	})
	if !hasLinkedModuleManifests(t.Context(), appDir, []string{"GOWORK=off"}) {
		t.Fatal("missed linked module with nsgo-module.yaml")
	}
}
