package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// vdfNode represents a parsed KeyValues VDF entry (either a string value or child entries).
type vdfNode struct {
	key      string
	value    string
	children []vdfNode
	isBlock  bool
}

func (n vdfNode) get(key string) (string, bool) {
	for _, c := range n.children {
		if !c.isBlock && c.key == key {
			return c.value, true
		}
	}
	return "", false
}

func (n vdfNode) getAll(key string) []string {
	var out []string
	for _, c := range n.children {
		if !c.isBlock && c.key == key {
			out = append(out, c.value)
		}
	}
	return out
}

func (n vdfNode) block(key string) (vdfNode, bool) {
	for _, c := range n.children {
		if c.isBlock && c.key == key {
			return c, true
		}
	}
	return vdfNode{}, false
}

// parseTestVDF strictly parses Valve KeyValues VDF text used by SteamPipe.
func parseTestVDF(t *testing.T, src string) vdfNode {
	t.Helper()
	i := 0
	skipWS := func() {
		for i < len(src) {
			if src[i] == ' ' || src[i] == '\t' || src[i] == '\r' || src[i] == '\n' {
				i++
				continue
			}
			break
		}
	}
	readQuoted := func() string {
		skipWS()
		if i >= len(src) || src[i] != '"' {
			t.Fatalf("expected '\"' at offset %d in VDF:\n%s", i, src)
		}
		i++
		var b strings.Builder
		for i < len(src) {
			c := src[i]
			i++
			if c == '"' {
				return b.String()
			}
			if c == '\\' {
				if i >= len(src) {
					t.Fatalf("unterminated escape in VDF:\n%s", src)
				}
				b.WriteByte(src[i])
				i++
				continue
			}
			b.WriteByte(c)
		}
		t.Fatalf("unterminated string in VDF:\n%s", src)
		return ""
	}
	var readBlock func(key string) vdfNode
	readBlock = func(key string) vdfNode {
		skipWS()
		if i >= len(src) || src[i] != '{' {
			t.Fatalf("expected '{' for %q at offset %d in VDF:\n%s", key, i, src)
		}
		i++
		node := vdfNode{key: key, isBlock: true}
		for {
			skipWS()
			if i >= len(src) {
				t.Fatalf("unterminated block %q in VDF:\n%s", key, src)
			}
			if src[i] == '}' {
				i++
				return node
			}
			k := readQuoted()
			skipWS()
			if i < len(src) && src[i] == '{' {
				node.children = append(node.children, readBlock(k))
			} else {
				v := readQuoted()
				node.children = append(node.children, vdfNode{key: k, value: v})
			}
		}
	}
	rootKey := readQuoted()
	root := readBlock(rootKey)
	skipWS()
	if i != len(src) {
		t.Fatalf("trailing VDF content at offset %d: %q", i, src[i:])
	}
	return root
}

func writeSteamFixtureApp(t *testing.T, name, version string) string {
	t.Helper()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"nsgo.yaml": fmt.Sprintf(`name: %q
version: %s
steam:
  app_id: 480
  depots:
    macos_universal: 481
    windows_x64: 482
    linux_x64: 483
`, name, version),
	})
	// macOS universal app bundle depot
	macDir := filepath.Join(dir, "dist", fmt.Sprintf("%s-%s-macos_universal", name, version))
	writeFiles(t, macDir, map[string]string{
		name + ".app/Contents/MacOS/" + name:   "mac-bin",
		name + ".app/Contents/Info.plist":      "<plist/>",
		name + ".app/Contents/Resources/a.txt": "asset",
	})
	// Windows x64 executable depot
	winDir := filepath.Join(dir, "dist", fmt.Sprintf("%s-%s-windows_x64", name, version))
	writeFiles(t, winDir, map[string]string{
		name + ".exe":   "win-bin",
		"data/save.txt": "asset",
	})
	// Linux x64 depot with steam-launch.sh and nsgo-gtk/
	linuxDir := filepath.Join(dir, "dist", fmt.Sprintf("%s-%s-linux_x64", name, version))
	writeFiles(t, linuxDir, map[string]string{
		name:                           "linux-bin",
		steamLinuxLauncher:             "#!/bin/sh\nexec ./" + name + "\n",
		"nsgo-gtk/lib/libgtk-4.so.1":   "gtk",
		"nsgo-gtk/licenses/NOTICE":     "lgpl",
		"resources/textures/title.png": "png",
	})
	return dir
}

func TestSteamVDFGenerationForAllTargetLayouts(t *testing.T) {
	dir := writeSteamFixtureApp(t, "Sky Runner", "1.4.2")
	// Add a linux_arm64 depot too to verify non-x64 Linux executable layout.
	writeFiles(t, dir, map[string]string{
		"nsgo.yaml": `name: Sky Runner
version: 1.4.2
steam:
  app_id: 480
  depots:
    macos_universal: 481
    windows_x64: 482
    linux_x64: 483
    linux_arm64: 484
`,
	})
	writeFiles(t, filepath.Join(dir, "dist", "Sky Runner-1.4.2-linux_arm64"), map[string]string{
		"Sky Runner": "linux-arm64-bin",
	})

	plan, err := prepareSteamPublish(steamPublishOptions{
		branch:  "beta",
		live:    true,
		preview: true,
	}, dir)
	if err != nil {
		t.Fatalf("prepareSteamPublish: %v", err)
	}
	if err := writeSteamVDFs(plan); err != nil {
		t.Fatalf("writeSteamVDFs: %v", err)
	}

	appData, err := os.ReadFile(plan.appVDFPath)
	if err != nil {
		t.Fatal(err)
	}
	appRoot := parseTestVDF(t, string(appData))
	if appRoot.key != "AppBuild" {
		t.Fatalf("app VDF root = %q, want AppBuild", appRoot.key)
	}
	for k, want := range map[string]string{
		"AppID":       "480",
		"Desc":        "Sky Runner 1.4.2",
		"BuildOutput": filepath.ToSlash(plan.buildOutput),
		"ContentRoot": filepath.ToSlash(plan.contentRoot),
		"SetLive":     "beta",
		"Preview":     "1",
	} {
		if got, ok := appRoot.get(k); !ok || got != want {
			t.Errorf("AppBuild.%s = %q (%v), want %q", k, got, ok, want)
		}
	}
	depotsBlock, ok := appRoot.block("Depots")
	if !ok {
		t.Fatal("AppBuild missing Depots block")
	}
	if len(depotsBlock.children) != 4 {
		t.Fatalf("AppBuild.Depots has %d entries, want 4", len(depotsBlock.children))
	}

	wantTargets := []struct {
		depotID    string
		target     string
		localPath  string
		depotPath  string
		exclusions []string
	}{
		{
			depotID:    "481",
			target:     "macos_universal",
			localPath:  "Sky Runner.app/*",
			depotPath:  "Sky Runner.app",
			exclusions: []string{"*.dSYM", "*.dSYM/*", "*.debug", ".DS_Store", "steam_appid.txt", "*/steam_appid.txt"},
		},
		{
			depotID:    "482",
			target:     "windows_x64",
			localPath:  "*",
			depotPath:  ".",
			exclusions: []string{"*.pdb", "*.debug", ".DS_Store", "steam_appid.txt", "*/steam_appid.txt"},
		},
		{
			depotID:    "483",
			target:     "linux_x64",
			localPath:  "*",
			depotPath:  ".",
			exclusions: []string{"*.debug", "*.dwp", "*.dwo", ".DS_Store", "steam_appid.txt", "*/steam_appid.txt"},
		},
		{
			depotID:    "484",
			target:     "linux_arm64",
			localPath:  "*",
			depotPath:  ".",
			exclusions: []string{"*.debug", "*.dwp", "*.dwo", ".DS_Store", "steam_appid.txt", "*/steam_appid.txt"},
		},
	}

	for i, tc := range wantTargets {
		wantFile := "depot_build_" + tc.depotID + ".vdf"
		if got := depotsBlock.children[i]; got.key != tc.depotID || got.value != wantFile {
			t.Errorf("Depots[%d] = (%q, %q), want (%q, %q)", i, got.key, got.value, tc.depotID, wantFile)
		}
		raw, err := os.ReadFile(filepath.Join(plan.vdfDir, wantFile))
		if err != nil {
			t.Fatalf("read %s: %v", wantFile, err)
		}
		depotRoot := parseTestVDF(t, string(raw))
		if depotRoot.key != "DepotBuild" {
			t.Errorf("%s root = %q, want DepotBuild", wantFile, depotRoot.key)
		}
		if got, _ := depotRoot.get("DepotID"); got != tc.depotID {
			t.Errorf("%s DepotID = %q, want %q", wantFile, got, tc.depotID)
		}
		wantRoot := filepath.ToSlash(filepath.Join(dir, "dist", "Sky Runner-1.4.2-"+tc.target))
		if got, _ := depotRoot.get("ContentRoot"); got != wantRoot {
			t.Errorf("%s ContentRoot = %q, want %q", wantFile, got, wantRoot)
		}
		fm, ok := depotRoot.block("FileMapping")
		if !ok {
			t.Fatalf("%s missing FileMapping block", wantFile)
		}
		if got, _ := fm.get("LocalPath"); got != tc.localPath {
			t.Errorf("%s LocalPath = %q, want %q", wantFile, got, tc.localPath)
		}
		if got, _ := fm.get("DepotPath"); got != tc.depotPath {
			t.Errorf("%s DepotPath = %q, want %q", wantFile, got, tc.depotPath)
		}
		if got, _ := fm.get("recursive"); got != "1" {
			t.Errorf("%s recursive = %q, want 1", wantFile, got)
		}
		if got := depotRoot.getAll("FileExclusion"); !slices.Equal(got, tc.exclusions) {
			t.Errorf("%s FileExclusion = %v, want %v", wantFile, got, tc.exclusions)
		}
	}

	if fi, err := os.Stat(plan.buildOutput); err != nil || !fi.IsDir() {
		t.Errorf("BuildOutput directory %s not created: %v", plan.buildOutput, err)
	}
}

func TestSteamPreflightChecksLayoutsAndChannelGuards(t *testing.T) {
	t.Run("missing steam-launch.sh in linux_x64", func(t *testing.T) {
		dir := writeSteamFixtureApp(t, "Game", "1.0.0")
		if err := os.Remove(filepath.Join(dir, "dist", "Game-1.0.0-linux_x64", steamLinuxLauncher)); err != nil {
			t.Fatal(err)
		}
		if _, err := prepareSteamPublish(steamPublishOptions{}, dir); err == nil || !strings.Contains(err.Error(), steamLinuxLauncher) {
			t.Fatalf("error = %v, want missing %s", err, steamLinuxLauncher)
		}
	})

	t.Run("missing nsgo-gtk in linux_x64", func(t *testing.T) {
		dir := writeSteamFixtureApp(t, "Game", "1.0.0")
		if err := os.RemoveAll(filepath.Join(dir, "dist", "Game-1.0.0-linux_x64", steamLinuxRuntimeDir)); err != nil {
			t.Fatal(err)
		}
		if _, err := prepareSteamPublish(steamPublishOptions{}, dir); err == nil || !strings.Contains(err.Error(), steamLinuxRuntimeDir) {
			t.Fatalf("error = %v, want missing %s", err, steamLinuxRuntimeDir)
		}
	})

	t.Run("empty nsgo-gtk in linux_x64", func(t *testing.T) {
		dir := writeSteamFixtureApp(t, "Game", "1.0.0")
		rt := filepath.Join(dir, "dist", "Game-1.0.0-linux_x64", steamLinuxRuntimeDir)
		if err := os.RemoveAll(rt); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(rt, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := prepareSteamPublish(steamPublishOptions{}, dir); err == nil || !strings.Contains(err.Error(), steamLinuxRuntimeDir) {
			t.Fatalf("error = %v, want empty %s rejected", err, steamLinuxRuntimeDir)
		}
	})

	t.Run("missing macOS app bundle executable", func(t *testing.T) {
		dir := writeSteamFixtureApp(t, "Game", "1.0.0")
		if err := os.Remove(filepath.Join(dir, "dist", "Game-1.0.0-macos_universal", "Game.app", "Contents", "MacOS", "Game")); err != nil {
			t.Fatal(err)
		}
		if _, err := prepareSteamPublish(steamPublishOptions{}, dir); err == nil || !strings.Contains(err.Error(), "macos_universal") {
			t.Fatalf("error = %v, want missing macOS executable", err)
		}
	})

	t.Run("rejects macOS direct-update build with Sparkle.framework", func(t *testing.T) {
		dir := writeSteamFixtureApp(t, "Game", "1.0.0")
		writeFiles(t, filepath.Join(dir, "dist", "Game-1.0.0-macos_universal"), map[string]string{
			"Game.app/Contents/Frameworks/Sparkle.framework/Sparkle": "sparkle",
		})
		if _, err := prepareSteamPublish(steamPublishOptions{}, dir); err == nil || !strings.Contains(err.Error(), "Sparkle.framework") {
			t.Fatalf("error = %v, want Sparkle.framework rejection", err)
		}
	})

	t.Run("missing Windows exe", func(t *testing.T) {
		dir := writeSteamFixtureApp(t, "Game", "1.0.0")
		if err := os.Remove(filepath.Join(dir, "dist", "Game-1.0.0-windows_x64", "Game.exe")); err != nil {
			t.Fatal(err)
		}
		if _, err := prepareSteamPublish(steamPublishOptions{}, dir); err == nil || !strings.Contains(err.Error(), "windows_x64") {
			t.Fatalf("error = %v, want missing Windows exe", err)
		}
	})

	t.Run("rejects Windows direct-update build with WinSparkle.dll", func(t *testing.T) {
		dir := writeSteamFixtureApp(t, "Game", "1.0.0")
		writeFiles(t, filepath.Join(dir, "dist", "Game-1.0.0-windows_x64"), map[string]string{
			"WinSparkle.dll": "sparkle",
		})
		if _, err := prepareSteamPublish(steamPublishOptions{}, dir); err == nil || !strings.Contains(err.Error(), "WinSparkle.dll") {
			t.Fatalf("error = %v, want WinSparkle.dll rejection", err)
		}
	})

	t.Run("missing app_id or depots in nsgo.yaml", func(t *testing.T) {
		d1 := t.TempDir()
		writeFiles(t, d1, map[string]string{"nsgo.yaml": "name: Game\nsteam:\n  depots: {linux_x64: 483}\n"})
		if _, err := prepareSteamPublish(steamPublishOptions{}, d1); err == nil || !strings.Contains(err.Error(), "steam.app_id") {
			t.Fatalf("error = %v, want steam.app_id error", err)
		}
		d2 := t.TempDir()
		writeFiles(t, d2, map[string]string{"nsgo.yaml": "name: Game\nsteam:\n  app_id: 480\n"})
		if _, err := prepareSteamPublish(steamPublishOptions{}, d2); err == nil || !strings.Contains(err.Error(), "steam.depots") {
			t.Fatalf("error = %v, want steam.depots error", err)
		}
	})
}

func TestSteamBranchAndLiveValidation(t *testing.T) {
	dir := writeSteamFixtureApp(t, "Game", "1.0.0")
	for _, tc := range []struct {
		name    string
		branch  string
		live    bool
		wantSet string
		wantErr string
	}{
		{"neither branch nor live", "", false, "", ""},
		{"branch without live leaves SetLive empty", "beta", false, "", ""},
		{"branch with live sets SetLive", "beta", true, "beta", ""},
		{"live without branch fails", "", true, "", "-live requires -branch"},
		{"live on default fails", "default", true, "", "does not allow setting the default branch live"},
		{"live on DEFAULT fails", "DEFAULT", true, "", "does not allow setting the default branch live"},
		{"branch with whitespace fails", "my beta", true, "", "invalid -branch"},
		{"branch with quote fails", `beta"`, true, "", "invalid -branch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := prepareSteamPublish(steamPublishOptions{
				branch: tc.branch, live: tc.live,
			}, dir)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			root := parseTestVDF(t, plan.appVDF)
			if got, _ := root.get("SetLive"); got != tc.wantSet {
				t.Errorf("SetLive = %q, want %q", got, tc.wantSet)
			}
		})
	}
}

func TestSteamDryRunNeedsNoCredentialsAndWritesVDFs(t *testing.T) {
	dir := writeSteamFixtureApp(t, "Game", "2.0.0")
	t.Setenv("STEAM_USERNAME", "")
	t.Setenv("STEAM_CONFIG_VDF", "")
	t.Setenv("PATH", t.TempDir()) // no steamcmd installed

	var stdout bytes.Buffer
	err := publishSteam(context.Background(), steamPublishOptions{
		dryRun:  true,
		branch:  "beta",
		live:    true,
		preview: true,
		stdout:  &stdout,
		findSteamCMD: func(context.Context) (string, error) {
			t.Fatal("dry-run must not download or resolve steamcmd")
			return "", nil
		},
	}, dir)
	if err != nil {
		t.Fatalf("publishSteam -dry-run: %v", err)
	}

	appVDF := filepath.Join(dir, "dist", "steam", "app_build_480.vdf")
	data, err := os.ReadFile(appVDF)
	if err != nil {
		t.Fatalf("expected app VDF at %s: %v", appVDF, err)
	}
	root := parseTestVDF(t, string(data))
	if got, _ := root.get("Preview"); got != "1" {
		t.Errorf("Preview = %q, want 1", got)
	}
	if got, _ := root.get("SetLive"); got != "beta" {
		t.Errorf("SetLive = %q, want beta", got)
	}
	printed := strings.TrimSpace(stdout.String())
	wantCmd := formatSteamCommand("steamcmd", "<STEAM_USERNAME>", appVDF)
	if printed != wantCmd {
		t.Errorf("dry-run command = %q, want %q", printed, wantCmd)
	}
}

func TestSteamPublishRunsSteamCMDWithCredentialsAndConfigVDF(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake steamcmd uses a shell script")
	}
	dir := writeSteamFixtureApp(t, "Game", "1.2.3")
	realHome := t.TempDir()
	t.Setenv("HOME", realHome)

	sampleVDF := "\"InstallConfigStore\"\n{\n\t\"Software\"\n\t{\n\t\t\"Valve\"\n\t\t{\n\t\t\t\"Steam\"\n\t\t\t{\n\t\t\t\t\"ConnectCache\"\n\t\t\t\t{\n\t\t\t\t\t\"ci-token\" \"secret-steam-guard-token-value\"\n\t\t\t\t}\n\t\t\t}\n\t\t}\n\t}\n}\n"

	logFile := filepath.Join(dir, "steamcmd.log")
	seenConfig := filepath.Join(dir, "seen-config.vdf")
	fakeBin := filepath.Join(dir, "bin", "steamcmd")
	writeFiles(t, filepath.Dir(fakeBin), map[string]string{
		"steamcmd": fmt.Sprintf(`#!/bin/sh
printf 'HOME=%%s\n' "$HOME" > %s
for a in "$@"; do printf 'ARG=%%s\n' "$a" >> %s; done
for p in "$HOME/Library/Application Support/Steam/config/config.vdf" "$HOME/.local/share/Steam/config/config.vdf" "$HOME/.steam/steam/config/config.vdf"; do
    if [ -f "$p" ]; then
        cp "$p" %s
        break
    fi
done
if [ "$NSGO_STEAM_TEST_MODE" = "fail-exit" ]; then
    printf 'Logging in user builder\nFAILED (Account Logon Denied)\nsecret-steam-guard-token-value\n' >&2
    exit 5
fi
if [ "$NSGO_STEAM_TEST_MODE" = "fail-output" ]; then
    printf 'ERROR! Failed to load build config\n'
    exit 0
fi
printf 'Successfully finished appID 480\n'
`, shQuote(logFile), shQuote(logFile), shQuote(seenConfig)),
	})
	if err := os.Chmod(fakeBin, 0o700); err != nil {
		t.Fatal(err)
	}

	t.Setenv("STEAM_USERNAME", "builder")
	t.Setenv("STEAM_CONFIG_VDF", base64.StdEncoding.EncodeToString([]byte(sampleVDF)))
	t.Setenv("NSGO_STEAM_TEST_MODE", "")

	opts := steamPublishOptions{
		targets:      []string{"linux_x64", "macos_universal"},
		branch:       "beta",
		live:         true,
		desc:         "Release 1.2.3-rc1",
		findSteamCMD: func(context.Context) (string, error) { return fakeBin, nil },
	}
	if err := publishSteam(context.Background(), opts, dir); err != nil {
		t.Fatalf("publishSteam: %v", err)
	}

	rawLog, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	appVDF := filepath.Join(dir, "dist", "steam", "app_build_480.vdf")
	lines := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
	if len(lines) < 6 {
		t.Fatalf("unexpected steamcmd log:\n%s", rawLog)
	}
	tempHome, ok := strings.CutPrefix(lines[0], "HOME=")
	if !ok || tempHome == realHome {
		t.Fatalf("steamcmd HOME = %q, want isolated temp HOME (not %q)", tempHome, realHome)
	}
	if _, err := os.Stat(tempHome); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("temporary Steam HOME %s was not cleaned up: %v", tempHome, err)
	}
	wantArgs := []string{"ARG=+login", "ARG=builder", "ARG=+run_app_build", "ARG=" + appVDF, "ARG=+quit"}
	if !slices.Equal(lines[1:], wantArgs) {
		t.Errorf("steamcmd args = %v, want %v", lines[1:], wantArgs)
	}
	gotConfig, err := os.ReadFile(seenConfig)
	if err != nil || string(gotConfig) != sampleVDF {
		t.Errorf("staged config.vdf = %q (%v), want %q", gotConfig, err, sampleVDF)
	}
	// Verify real HOME was untouched.
	if entries, err := os.ReadDir(realHome); err != nil || len(entries) != 0 {
		t.Errorf("real HOME was modified: %v, %v", entries, err)
	}
	// Verify subset -target only wrote depots 481 and 483.
	appRaw, err := os.ReadFile(appVDF)
	if err != nil {
		t.Fatal(err)
	}
	appRoot := parseTestVDF(t, string(appRaw))
	if desc, _ := appRoot.get("Desc"); desc != "Release 1.2.3-rc1" {
		t.Errorf("Desc = %q, want Release 1.2.3-rc1", desc)
	}
	depotsBlock, _ := appRoot.block("Depots")
	if len(depotsBlock.children) != 2 {
		t.Errorf("Depots has %d entries, want 2 (filtered targets)", len(depotsBlock.children))
	}

	// Non-zero exit with auth error gives Steam Guard hint and redacts config content.
	t.Setenv("NSGO_STEAM_TEST_MODE", "fail-exit")
	t.Setenv("STEAM_CONFIG_VDF", sampleVDF)
	err = publishSteam(context.Background(), opts, dir)
	if err == nil || !strings.Contains(err.Error(), "STEAM_CONFIG_VDF") {
		t.Fatalf("auth failure error = %v, want STEAM_CONFIG_VDF hint", err)
	}

	// Exit 0 with ERROR! line still fails and points to BuildOutput logs.
	t.Setenv("NSGO_STEAM_TEST_MODE", "fail-output")
	t.Setenv("STEAM_CONFIG_VDF", "")
	err = publishSteam(context.Background(), opts, dir)
	if err == nil || !strings.Contains(err.Error(), "ERROR!") || !strings.Contains(err.Error(), "SteamPipe logs") {
		t.Fatalf("output error = %v, want ERROR! and logs path", err)
	}
	// Without STEAM_CONFIG_VDF, real HOME is preserved for prior Steam Guard login.
	rawLog, _ = os.ReadFile(logFile)
	if !strings.HasPrefix(string(rawLog), "HOME="+realHome+"\n") {
		t.Errorf("without STEAM_CONFIG_VDF, expected real HOME %q, got:\n%s", realHome, rawLog)
	}
}

func TestDecodeSteamConfigVDF(t *testing.T) {
	validVDF := "\"InstallConfigStore\"\n{\n\t\"Software\" {}\n}\n"
	vdfFile := filepath.Join(t.TempDir(), "config.vdf")
	if err := os.WriteFile(vdfFile, []byte(validVDF), 0o600); err != nil {
		t.Fatal(err)
	}

	if got, err := decodeSteamConfigVDF(""); err != nil || got != nil {
		t.Fatalf("empty = %q, %v; want nil, nil", got, err)
	}
	if got, err := decodeSteamConfigVDF(vdfFile); err != nil || string(got) != validVDF {
		t.Fatalf("file path = %q, %v", got, err)
	}
	if got, err := decodeSteamConfigVDF(validVDF); err != nil || string(got) != validVDF {
		t.Fatalf("raw VDF = %q, %v", got, err)
	}
	b64 := base64.StdEncoding.EncodeToString([]byte(validVDF))
	// Insert line breaks as `base64` without -w0 produces.
	wrapped := b64[:12] + "\n" + b64[12:]
	if got, err := decodeSteamConfigVDF(wrapped); err != nil || string(got) != validVDF {
		t.Fatalf("base64 VDF = %q, %v", got, err)
	}
	if _, err := decodeSteamConfigVDF("/nonexistent/config.vdf"); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("missing .vdf path = %v", err)
	}
	if _, err := decodeSteamConfigVDF("not-valid-base64!!!"); err == nil {
		t.Fatal("invalid base64 should fail")
	}
	if _, err := decodeSteamConfigVDF(base64.StdEncoding.EncodeToString([]byte("plain text without braces"))); err == nil {
		t.Fatal("non-VDF decoded content should fail")
	}
}

func TestStageSteamConfigForAllOS(t *testing.T) {
	payload := []byte("\"InstallConfigStore\" { \"k\" \"v\" }\n")

	// macOS
	env, cleanup, err := stageSteamConfigForOS("darwin", "/usr/local/bin/steamcmd", payload)
	if err != nil {
		t.Fatal(err)
	}
	var macHome string
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "HOME="); ok {
			macHome = v
		}
	}
	macCfg := filepath.Join(macHome, "Library", "Application Support", "Steam", "config", "config.vdf")
	if data, err := os.ReadFile(macCfg); err != nil || string(data) != string(payload) {
		t.Fatalf("darwin config.vdf = %q, %v", data, err)
	}
	cleanup()
	if _, err := os.Stat(macHome); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("darwin temp home not removed: %v", err)
	}

	// Linux
	env, cleanup, err = stageSteamConfigForOS("linux", "/usr/bin/steamcmd", payload)
	if err != nil {
		t.Fatal(err)
	}
	var linuxHome string
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "HOME="); ok {
			linuxHome = v
		}
	}
	for _, relPath := range []string{
		".local/share/Steam/config/config.vdf",
		".steam/steam/config/config.vdf",
		"Steam/config/config.vdf",
	} {
		if data, err := os.ReadFile(filepath.Join(linuxHome, filepath.FromSlash(relPath))); err != nil || string(data) != string(payload) {
			t.Errorf("linux %s = %q, %v", relPath, data, err)
		}
	}
	cleanup()
	if _, err := os.Stat(linuxHome); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("linux temp home not removed: %v", err)
	}

	// Windows: restores existing config.vdf and removes newly created one.
	winDir := t.TempDir()
	winExe := filepath.Join(winDir, "steamcmd.exe")
	winCfg := filepath.Join(winDir, "config", "config.vdf")
	_, cleanup, err = stageSteamConfigForOS("windows", winExe, payload)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(winCfg); err != nil || string(data) != string(payload) {
		t.Fatalf("windows config.vdf = %q, %v", data, err)
	}
	cleanup()
	if _, err := os.Stat(winCfg); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("windows newly staged config.vdf was not removed: %v", err)
	}

	prior := []byte("\"InstallConfigStore\" { \"old\" \"1\" }\n")
	if err := os.WriteFile(winCfg, prior, 0o600); err != nil {
		t.Fatal(err)
	}
	_, cleanup, err = stageSteamConfigForOS("windows", winExe, payload)
	if err != nil {
		t.Fatal(err)
	}
	cleanup()
	if data, err := os.ReadFile(winCfg); err != nil || string(data) != string(prior) {
		t.Errorf("windows prior config.vdf was not restored: %q, %v", data, err)
	}
}

func TestFetchSteamCMDDownloadsAndUnpacks(t *testing.T) {
	// Build a tar.gz fixture resembling steamcmd_osx.tar.gz (with ./ prefix and framework symlink).
	var tgzBuf bytes.Buffer
	gz := gzip.NewWriter(&tgzBuf)
	tw := tar.NewWriter(gz)
	addTarFile := func(name, content string, mode int64) {
		hdr := &tar.Header{Name: name, Mode: mode, Size: int64(len(content)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	addTarFile("./steamcmd.sh", "#!/bin/sh\necho ok\n", 0o755)
	addTarFile("./Frameworks/Breakpad.framework/Versions/A/Breakpad", "bin", 0o644)
	if runtime.GOOS != "windows" {
		if err := tw.WriteHeader(&tar.Header{
			Name:     "./Frameworks/Breakpad.framework/Versions/Current",
			Typeflag: tar.TypeSymlink,
			Linkname: "A",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	tgzBytes := tgzBuf.Bytes()

	// Build a zip fixture resembling steamcmd.zip.
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	w, err := zw.Create("steamcmd.exe")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("MZ-stub")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	zipBytes := zipBuf.Bytes()

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/osx":
			_, _ = w.Write(tgzBytes)
		case "/win":
			_, _ = w.Write(zipBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	origDarwin, origWin := steamCMDPins["darwin"], steamCMDPins["windows"]
	steamCMDPins["darwin"] = pinned{
		name:   "steamcmd_osx.tar.gz",
		url:    srv.URL + "/osx",
		sha256: fmt.Sprintf("%x", sha256.Sum256(tgzBytes)),
	}
	steamCMDPins["windows"] = pinned{
		name:   "steamcmd.zip",
		url:    srv.URL + "/win",
		sha256: fmt.Sprintf("%x", sha256.Sum256(zipBytes)),
	}
	t.Cleanup(func() {
		steamCMDPins["darwin"] = origDarwin
		steamCMDPins["windows"] = origWin
	})

	t.Setenv(downloadsDirEnv, t.TempDir())

	// Tar.gz fetch & cache hit.
	macPath, err := fetchSteamCMDFor(t.Context(), "darwin", "arm64")
	if err != nil {
		t.Fatalf("fetchSteamCMDFor darwin: %v", err)
	}
	if filepath.Base(macPath) != "steamcmd.sh" {
		t.Errorf("darwin steamcmd path = %q", macPath)
	}
	if _, err := os.Stat(macPath); err != nil {
		t.Fatalf("missing unpacked steamcmd.sh: %v", err)
	}
	// Second call reuses cached install with no extra HTTP requests.
	macPath2, err := fetchSteamCMDFor(t.Context(), "darwin", "arm64")
	if err != nil || macPath2 != macPath {
		t.Fatalf("second fetchSteamCMDFor = %q, %v", macPath2, err)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("HTTP calls after cached darwin fetch = %d, want 1", got)
	}

	// Zip fetch.
	winPath, err := fetchSteamCMDFor(t.Context(), "windows", "amd64")
	if err != nil {
		t.Fatalf("fetchSteamCMDFor windows: %v", err)
	}
	if filepath.Base(winPath) != "steamcmd.exe" {
		t.Errorf("windows steamcmd path = %q", winPath)
	}

	// Unsupported OS/arch.
	if _, err := fetchSteamCMDFor(t.Context(), "linux", "arm64"); err == nil || !strings.Contains(err.Error(), "no bundled steamcmd") {
		t.Fatalf("linux/arm64 error = %v, want unsupported message", err)
	}
}

func TestUnpackSteamCMDRejectsTraversal(t *testing.T) {
	// Malicious tar.gz with symlink escaping archive root.
	tgz := filepath.Join(t.TempDir(), "bad.tar.gz")
	f, err := os.Create(tgz)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{
		Name:     "escape",
		Typeflag: tar.TypeSymlink,
		Linkname: "../../etc/passwd",
	}); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gz.Close()
	_ = f.Close()
	if err := unpackSteamCMDTarGz(tgz, t.TempDir()); err == nil || !strings.Contains(err.Error(), "escapes archive root") {
		t.Fatalf("symlink escape error = %v", err)
	}

	// Malicious zip with ../ traversal.
	zf := filepath.Join(t.TempDir(), "bad.zip")
	zOut, err := os.Create(zf)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zOut)
	w, err := zw.Create("../evil.exe")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("bad"))
	_ = zw.Close()
	_ = zOut.Close()
	if err := unpackSteamCMDZip(zf, t.TempDir()); err == nil || !strings.Contains(err.Error(), "invalid archive path") {
		t.Fatalf("zip traversal error = %v", err)
	}
}

func TestPublishWithContextSteamRoutingAndFlagGuards(t *testing.T) {
	dir := writeSteamFixtureApp(t, "Game", "1.0.0")
	t.Setenv("STEAM_USERNAME", "")

	// Dry-run via publishWithContext routes -store steam cleanly.
	if err := publishWithContext(t.Context(), publishOptions{
		store:  "steam",
		dryRun: true,
		steam:  steamPublishFlags{branch: "beta", live: true},
	}, dir); err != nil {
		t.Fatalf("publishWithContext -store steam -dry-run: %v", err)
	}

	// Steam-only flags without -store steam are rejected.
	if err := publishWithContext(t.Context(), publishOptions{
		store: "appstore",
		steam: steamPublishFlags{branch: "beta"},
	}, dir); err == nil || !strings.Contains(err.Error(), "require -store steam") {
		t.Fatalf("error = %v, want require -store steam", err)
	}

	// Store-listing-only flags with -store steam are rejected.
	if err := publishWithContext(t.Context(), publishOptions{
		store:    "steam",
		listings: "store",
	}, dir); err == nil || !strings.Contains(err.Error(), "-store steam takes") {
		t.Fatalf("error = %v, want -store steam flag guard", err)
	}

	// Mixing steam with appstore/play in -store is rejected.
	if err := publishWithContext(t.Context(), publishOptions{
		store: "appstore,steam",
	}, dir); err == nil || !strings.Contains(err.Error(), "separately") {
		t.Fatalf("error = %v, want separate -store steam error", err)
	}
}

func makeSteamCMDTarGz(t *testing.T, script string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{
		Name: "steamcmd.sh",
		Mode: 0o755,
		Size: int64(len(script)),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(script)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestFetchSteamCMDForVersionBumpAndCorruptRecovery(t *testing.T) {
	v1Tgz := makeSteamCMDTarGz(t, "#!/bin/sh\necho v1\n")
	v2Tgz := makeSteamCMDTarGz(t, "#!/bin/sh\necho v2\n")
	v3Tgz := makeSteamCMDTarGz(t, "#!/bin/sh\necho v3\n")
	v1SHA := fmt.Sprintf("%x", sha256.Sum256(v1Tgz))
	v2SHA := fmt.Sprintf("%x", sha256.Sum256(v2Tgz))
	v3SHA := fmt.Sprintf("%x", sha256.Sum256(v3Tgz))

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/v1":
			_, _ = w.Write(v1Tgz)
		case "/v2":
			_, _ = w.Write(v2Tgz)
		case "/v3":
			_, _ = w.Write(v3Tgz)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	origDarwin := steamCMDPins["darwin"]
	t.Cleanup(func() { steamCMDPins["darwin"] = origDarwin })

	cacheDir := t.TempDir()
	t.Setenv(downloadsDirEnv, cacheDir)

	// Fetch v1.
	steamCMDPins["darwin"] = pinned{name: "steamcmd_osx.tar.gz", url: srv.URL + "/v1", sha256: v1SHA, maxBytes: 1 << 20}
	p1, err := fetchSteamCMDFor(t.Context(), "darwin", "arm64")
	if err != nil {
		t.Fatalf("fetchSteamCMDFor v1: %v", err)
	}
	if !strings.Contains(p1, "darwin-"+v1SHA[:16]) {
		t.Errorf("p1 = %q; want digest-keyed dir darwin-%s", p1, v1SHA[:16])
	}
	if data, err := os.ReadFile(p1); err != nil || !strings.Contains(string(data), "echo v1") {
		t.Fatalf("v1 steamcmd.sh = %q, %v", data, err)
	}

	// Bump SHA-256 with the same archive name: must resolve to a new cache directory automatically.
	steamCMDPins["darwin"] = pinned{name: "steamcmd_osx.tar.gz", url: srv.URL + "/v2", sha256: v2SHA, maxBytes: 1 << 20}
	p2, err := fetchSteamCMDFor(t.Context(), "darwin", "arm64")
	if err != nil {
		t.Fatalf("fetchSteamCMDFor v2: %v", err)
	}
	if p2 == p1 || !strings.Contains(p2, "darwin-"+v2SHA[:16]) {
		t.Fatalf("p2 = %q (p1=%q); want new dir darwin-%s", p2, p1, v2SHA[:16])
	}
	if data, err := os.ReadFile(p2); err != nil || !strings.Contains(string(data), "echo v2") {
		t.Fatalf("v2 steamcmd.sh = %q, %v", data, err)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("HTTP calls after v1+v2 = %d; want 2", got)
	}

	// Partial/corrupt cache recovery: pre-seed directory with stale steamcmd.sh but missing/bad marker.
	steamCMDPins["darwin"] = pinned{name: "steamcmd_osx.tar.gz", url: srv.URL + "/v3", sha256: v3SHA, maxBytes: 1 << 20}
	corruptDir := filepath.Join(cacheDir, "steamcmd", "darwin-"+v3SHA[:16])
	if err := os.MkdirAll(corruptDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDir, "steamcmd.sh"), []byte("corrupt"), 0o755); err != nil {
		t.Fatal(err)
	}
	p3, err := fetchSteamCMDFor(t.Context(), "darwin", "arm64")
	if err != nil {
		t.Fatalf("fetchSteamCMDFor v3 recovery: %v", err)
	}
	if data, err := os.ReadFile(p3); err != nil || !strings.Contains(string(data), "echo v3") {
		t.Fatalf("recovered steamcmd.sh = %q, %v", data, err)
	}
}

func TestHelperSteamCMDFetch(t *testing.T) {
	if os.Getenv("NSGO_TEST_HELPER_STEAMCMD") != "1" {
		return
	}
	orig := steamCMDPins["darwin"]
	steamCMDPins["darwin"] = pinned{
		name:     "steamcmd_osx.tar.gz",
		url:      os.Getenv("NSGO_TEST_STEAM_URL"),
		sha256:   os.Getenv("NSGO_TEST_STEAM_SHA"),
		maxBytes: 1 << 20,
	}
	defer func() { steamCMDPins["darwin"] = orig }()

	exePath, err := fetchSteamCMDFor(t.Context(), "darwin", "arm64")
	if err != nil {
		t.Fatalf("helper fetchSteamCMDFor: %v", err)
	}
	data, err := os.ReadFile(exePath)
	if err != nil || !strings.Contains(string(data), "echo concurrent") {
		t.Fatalf("helper steamcmd.sh = %q, %v", data, err)
	}
	fmt.Printf("STEAMCMD_PATH=%s\n", exePath)
}

func TestFetchSteamCMDForMultiProcessConcurrency(t *testing.T) {
	tgz := makeSteamCMDTarGz(t, "#!/bin/sh\necho concurrent\n")
	sum := fmt.Sprintf("%x", sha256.Sum256(tgz))
	cacheDir := t.TempDir()

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(60 * time.Millisecond)
		_, _ = w.Write(tgz)
	}))
	defer srv.Close()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	const workers = 4
	var wg sync.WaitGroup
	errs := make([]error, workers)
	outs := make([]string, workers)
	for i := range workers {
		wg.Go(func() {
			cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestHelperSteamCMDFetch$", "-test.v")
			cmd.Env = append(os.Environ(),
				"NSGO_TEST_HELPER_STEAMCMD=1",
				downloadsDirEnv+"="+cacheDir,
				"NSGO_TEST_STEAM_URL="+srv.URL,
				"NSGO_TEST_STEAM_SHA="+sum,
			)
			out, err := cmd.CombinedOutput()
			outs[i] = string(out)
			errs[i] = err
		})
	}
	wg.Wait()

	wantPath := filepath.Join(cacheDir, "steamcmd", "darwin-"+sum[:16], "steamcmd.sh")
	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v\n%s", i, errs[i], outs[i])
		}
		if !strings.Contains(outs[i], "STEAMCMD_PATH="+wantPath) {
			t.Fatalf("worker %d missing %q:\n%s", i, wantPath, outs[i])
		}
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("HTTP calls = %d; want 1", got)
	}
	entries, err := os.ReadDir(filepath.Join(cacheDir, "steamcmd"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "darwin-"+sum[:16] && e.Name() != "darwin-"+sum[:16]+".lock" {
			t.Errorf("leftover temp/unexpected steamcmd entry %q", e.Name())
		}
	}
}
