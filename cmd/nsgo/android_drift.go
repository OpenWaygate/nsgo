package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	androidruntime "github.com/nsgo-dev/nsgo/internal/platform/android/runtime"
)

// warnAndroidRuntimeDrift warns when the prebuilt Android runtime embedded in
// the nsgo tool diverges from internal/platform/android/java in the NSGo
// checkout or module that the project builds against. It never fails a build
// so development on main between releases keeps working while surfacing drift.
func warnAndroidRuntimeDrift(ctx context.Context, p *project) {
	if p == nil {
		return
	}
	warnAndroidRuntimeDriftWith(ctx, p.Dir, androidruntime.ClassesJar, androidruntime.ClassesDex)
}

func warnAndroidRuntimeDriftWith(ctx context.Context, projectDir string, classesJar, classesDex []byte) {
	drift, ok, err := checkAndroidRuntimeDriftWith(ctx, projectDir, classesJar, classesDex)
	if err != nil {
		warn("checking Android runtime drift: %v", err)
		return
	}
	if ok && drift.Drifted() {
		warn("%s", drift.Summary())
	}
}

func checkAndroidRuntimeDriftWith(ctx context.Context, projectDir string, classesJar, classesDex []byte) (androidruntime.Drift, bool, error) {
	modDir := findNSGoModuleDir(ctx, projectDir)
	if modDir == "" {
		return androidruntime.Drift{}, false, nil
	}
	javaDir := filepath.Join(modDir, "internal", "platform", "android", "java")
	runtimeDir := filepath.Join(modDir, "internal", "platform", "android", "runtime")
	drift, err := androidruntime.CheckDrift(javaDir, runtimeDir, classesJar, classesDex)
	if err != nil {
		return androidruntime.Drift{}, true, err
	}
	return drift, true, nil
}

// findNSGoModuleDir returns the directory of the NSGo checkout or module
// containing internal/platform/android/java for projectDir, or "" when none is
// present.
func findNSGoModuleDir(ctx context.Context, projectDir string) string {
	if projectDir == "" {
		return ""
	}
	abs, err := filepath.Abs(projectDir)
	if err != nil {
		return ""
	}
	// Fast path: projectDir is inside an NSGo checkout (such as examples/gallery).
	for dir := abs; ; dir = filepath.Dir(dir) {
		if hasAndroidRuntimeTree(dir) {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
	}
	// External app path: ask go list for the resolved github.com/nsgo-dev/nsgo
	// module directory (covers pseudo-versions, nightlies and local replace).
	if !hasGoModuleOrWork(abs) {
		return ""
	}
	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(listCtx, "go", "list", "-m", "-f", "{{.Dir}}", nsgoModule)
	cmd.Dir = abs
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return ""
	}
	dir := strings.TrimSpace(stdout.String())
	if dir != "" && hasAndroidRuntimeTree(dir) {
		return dir
	}
	return ""
}

func hasAndroidRuntimeTree(root string) bool {
	javaInfo, err := os.Stat(filepath.Join(root, "internal", "platform", "android", "java"))
	if err != nil || !javaInfo.IsDir() {
		return false
	}
	rtInfo, err := os.Stat(filepath.Join(root, "internal", "platform", "android", "runtime"))
	return err == nil && rtInfo.IsDir()
}

func hasGoModuleOrWork(start string) bool {
	for dir := start; ; dir = filepath.Dir(dir) {
		for _, name := range []string{"go.mod", "go.work"} {
			if info, err := os.Stat(filepath.Join(dir, name)); err == nil && !info.IsDir() {
				return true
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
	}
}
