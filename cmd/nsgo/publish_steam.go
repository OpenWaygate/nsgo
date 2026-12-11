package main

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// steamPublishFlags holds the Steam-specific flags on nsgo publish.
type steamPublishFlags struct {
	branch  string
	live    bool
	preview bool
	output  string
	desc    string
}

type steamPublishOptions struct {
	targets []string
	version string
	dryRun  bool
	steamPublishFlags

	// Injectable hooks for tests.
	stdout       io.Writer
	findSteamCMD func(context.Context) (string, error)
}

type steamDepotPlan struct {
	target      string
	depotID     uint32
	contentRoot string
	vdfName     string
	vdfPath     string
	vdfContent  string
}

type steamPublishPlan struct {
	appID       uint32
	desc        string
	branch      string
	setLive     string
	preview     bool
	vdfDir      string
	buildOutput string
	contentRoot string
	appVDFPath  string
	appVDF      string
	depots      []steamDepotPlan
}

var steamCMDPins = map[string]pinned{
	"darwin": {
		name:     "steamcmd_osx.tar.gz",
		url:      "https://client-update.steamstatic.com/installer/steamcmd_osx.tar.gz",
		sha256:   "8ecc17c8988e5acadcc78e631c48490f76150f2dfaa6cf8d7b4b67b097bd753b",
		maxBytes: 64 << 20,
	},
	"linux": {
		name:     "steamcmd_linux.tar.gz",
		url:      "https://client-update.steamstatic.com/installer/steamcmd_linux.tar.gz",
		sha256:   "cebf0046bfd08cf45da6bc094ae47aa39ebf4155e5ede41373b579b8f1071e7c",
		maxBytes: 64 << 20,
	},
	"windows": {
		name:     "steamcmd.zip",
		url:      "https://client-update.steamstatic.com/installer/steamcmd.zip",
		sha256:   "7669b170dee42db8ee2273775ed7dfb2d173bdba1b849f70d2c7b379290bce13",
		maxBytes: 64 << 20,
	},
}

// publishSteam validates built Steam depots, writes SteamPipe VDFs, and uploads
// them through steamcmd (or prints the command in -dry-run mode).
func publishSteam(ctx context.Context, o steamPublishOptions, path string) error {
	plan, err := prepareSteamPublish(o, path)
	if err != nil {
		return err
	}
	if err := writeSteamVDFs(plan); err != nil {
		return err
	}
	if o.branch != "" && !o.live {
		note("branch %q will not be set live without -live", o.branch)
	}
	if o.dryRun {
		out := o.stdout
		if out == nil {
			out = os.Stdout
		}
		cmdPath := "steamcmd"
		if found, err := exec.LookPath("steamcmd"); err == nil {
			cmdPath = found
		}
		user := strings.TrimSpace(os.Getenv("STEAM_USERNAME"))
		if user == "" {
			user = "<STEAM_USERNAME>"
		}
		done("wrote SteamPipe VDFs in %s", rel(plan.vdfDir))
		detail("→ %s", rel(plan.appVDFPath))
		for _, depot := range plan.depots {
			detail("→ %s (%s, depot %d)", rel(depot.vdfPath), depot.target, depot.depotID)
		}
		_, err := fmt.Fprintln(out, formatSteamCommand(cmdPath, user, plan.appVDFPath))
		return err
	}

	user := strings.TrimSpace(os.Getenv("STEAM_USERNAME"))
	if user == "" {
		return errors.New("publish steam: set STEAM_USERNAME to your Steam build account username")
	}
	if strings.ContainsAny(user, "\r\n\x00") {
		return errors.New("publish steam: STEAM_USERNAME contains invalid control characters")
	}
	rawConfig := os.Getenv("STEAM_CONFIG_VDF")
	configData, err := decodeSteamConfigVDF(rawConfig)
	if err != nil {
		return err
	}

	finder := o.findSteamCMD
	if finder == nil {
		finder = resolveSteamCMD
	}
	steamcmd, err := finder(ctx)
	if err != nil {
		return err
	}

	var env []string
	if len(configData) > 0 {
		var cleanup func()
		env, cleanup, err = stageSteamConfigForOS(runtime.GOOS, steamcmd, configData)
		if err != nil {
			return err
		}
		defer cleanup()
	}

	action := fmt.Sprintf("uploading %d Steam depot(s) for app %d", len(plan.depots), plan.appID)
	if plan.preview {
		action = fmt.Sprintf("previewing %d Steam depot(s) for app %d", len(plan.depots), plan.appID)
	}
	step := begin("%s", action)
	cmd := exec.CommandContext(ctx, steamcmd, "+login", user, "+run_app_build", plan.appVDFPath, "+quit")
	if len(env) > 0 {
		cmd.Env = env
	}
	cmd.Stdin = nil
	out, runErr := cmd.CombinedOutput()
	outText := redactSteamOutput(string(out), rawConfig, string(configData))
	if runErr != nil || steamCMDOutputError(outText) != "" {
		step.fail()
		return formatSteamRunError(runErr, outText, user, plan.buildOutput)
	}
	switch {
	case plan.preview:
		step.done(fmt.Sprintf("previewed %d Steam depot(s) for app %d", len(plan.depots), plan.appID), "")
	case plan.setLive != "":
		step.done(fmt.Sprintf("uploaded %d Steam depot(s) for app %d and set live on %s", len(plan.depots), plan.appID, plan.setLive), "")
	default:
		step.done(fmt.Sprintf("uploaded %d Steam depot(s) for app %d", len(plan.depots), plan.appID), "")
	}
	return nil
}

func prepareSteamPublish(o steamPublishOptions, dir string) (*steamPublishPlan, error) {
	branch, setLive, err := validateSteamBranch(o.branch, o.live)
	if err != nil {
		return nil, err
	}
	p, err := load(dir)
	if err != nil {
		return nil, err
	}
	if o.output != "" {
		p.Build.Output = p.resolve(o.output)
	}
	if o.version != "" {
		p.Version = o.version
	}
	if p.Steam.AppID == 0 {
		return nil, errors.New("publish steam: set steam.app_id in nsgo.yaml")
	}
	if len(p.Steam.Depots) == 0 {
		return nil, errors.New("publish steam: set steam.depots in nsgo.yaml (target to depot ID)")
	}
	selected, err := selectSteamTargets(p.Steam.Depots, o.targets)
	if err != nil {
		return nil, err
	}
	desc := strings.TrimSpace(o.desc)
	if desc == "" {
		desc = strings.TrimSpace(p.Name + " " + p.Version)
	}
	if strings.ContainsAny(desc, "\r\n\x00") {
		return nil, errors.New("publish steam: build description cannot contain line breaks")
	}

	absOutput, err := filepath.Abs(p.Build.Output)
	if err != nil {
		return nil, err
	}
	vdfDir := filepath.Join(absOutput, "steam")
	buildOutput := filepath.Join(vdfDir, "output")

	depots := make([]steamDepotPlan, 0, len(selected))
	for _, target := range selected {
		depotID := p.Steam.Depots[target]
		depotDir, err := filepath.Abs(p.packageDir(target))
		if err != nil {
			return nil, err
		}
		if err := validateSteamDepotDir(p, target, depotDir); err != nil {
			return nil, err
		}
		vdfName := fmt.Sprintf("depot_build_%d.vdf", depotID)
		depots = append(depots, steamDepotPlan{
			target:      target,
			depotID:     depotID,
			contentRoot: depotDir,
			vdfName:     vdfName,
			vdfPath:     filepath.Join(vdfDir, vdfName),
			vdfContent:  renderDepotBuildVDF(p, target, depotID, depotDir),
		})
	}

	plan := &steamPublishPlan{
		appID:       p.Steam.AppID,
		desc:        desc,
		branch:      branch,
		setLive:     setLive,
		preview:     o.preview,
		vdfDir:      vdfDir,
		buildOutput: buildOutput,
		contentRoot: absOutput,
		appVDFPath:  filepath.Join(vdfDir, fmt.Sprintf("app_build_%d.vdf", p.Steam.AppID)),
		depots:      depots,
	}
	plan.appVDF = renderAppBuildVDF(plan)
	return plan, nil
}

func validateSteamBranch(branch string, live bool) (clean, setLive string, err error) {
	clean = strings.TrimSpace(branch)
	for _, r := range clean {
		if r < 0x20 || r == 0x7f || r == ' ' || r == '\t' || r == '"' || r == '\\' {
			return "", "", fmt.Errorf("publish steam: invalid -branch %q", branch)
		}
	}
	if live {
		if clean == "" {
			return "", "", errors.New("publish steam: -live requires -branch (Steam does not allow setting the default branch live from steamcmd)")
		}
		if strings.EqualFold(clean, "default") {
			return "", "", errors.New("publish steam: Steam does not allow setting the default branch live from steamcmd; omit -live and promote it in Steamworks, or choose a non-default branch")
		}
		setLive = clean
	}
	return clean, setLive, nil
}

func selectSteamTargets(depots map[string]uint32, requested []string) ([]string, error) {
	var selected []string
	if len(requested) == 0 {
		for target := range depots {
			selected = append(selected, target)
		}
	} else {
		expanded, err := expandTargets(requested)
		if err != nil {
			return nil, fmt.Errorf("publish steam: %w", err)
		}
		for _, target := range expanded {
			if !desktopTarget(target) {
				return nil, fmt.Errorf("publish steam: %s is not a desktop target", target)
			}
			if _, ok := depots[target]; !ok {
				return nil, fmt.Errorf("publish steam: %s is not mapped in steam.depots", target)
			}
			selected = append(selected, target)
		}
	}
	slices.SortFunc(selected, func(a, b string) int {
		if c := cmp.Compare(depots[a], depots[b]); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	return selected, nil
}

// validateSteamDepotDir checks that dir holds the expected -channel steam layout
// for target before any VDF is written or steamcmd runs.
func validateSteamDepotDir(p *project, target, dir string) error {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("publish steam: %s needs a completed nsgo build -channel steam -target %s (missing %s)", target, target, rel(dir))
	}
	system, _, _ := strings.Cut(target, "_")
	switch system {
	case "macos":
		appDir := filepath.Join(dir, p.Name+".app")
		for _, required := range []string{
			filepath.Join(appDir, "Contents", "MacOS", p.Name),
			filepath.Join(appDir, "Contents", "Info.plist"),
		} {
			fi, err := os.Stat(required)
			if err != nil || !fi.Mode().IsRegular() {
				return fmt.Errorf("publish steam: %s needs a completed nsgo build -channel steam -target %s (missing %s)", target, target, rel(required))
			}
		}
		if _, err := os.Stat(filepath.Join(appDir, "Contents", "Frameworks", "Sparkle.framework")); err == nil {
			return fmt.Errorf("publish steam: %s includes Sparkle.framework (direct update channel); rebuild with nsgo build -channel steam -target %s", target, target)
		}
	case "windows":
		exe := filepath.Join(dir, p.Name+".exe")
		if fi, err := os.Stat(exe); err != nil || !fi.Mode().IsRegular() {
			return fmt.Errorf("publish steam: %s needs a completed nsgo build -channel steam -target %s (missing %s)", target, target, rel(exe))
		}
		if _, err := os.Stat(filepath.Join(dir, "WinSparkle.dll")); err == nil {
			return fmt.Errorf("publish steam: %s includes WinSparkle.dll (direct update channel); rebuild with nsgo build -channel steam -target %s", target, target)
		}
	case "linux":
		bin := filepath.Join(dir, p.Name)
		if fi, err := os.Stat(bin); err != nil || !fi.Mode().IsRegular() {
			return fmt.Errorf("publish steam: %s needs a completed nsgo build -channel steam -target %s (missing %s)", target, target, rel(bin))
		}
		if target == "linux_x64" {
			launcher := filepath.Join(dir, steamLinuxLauncher)
			if fi, err := os.Stat(launcher); err != nil || !fi.Mode().IsRegular() {
				return fmt.Errorf("publish steam: linux_x64 depot must include %s; rebuild with nsgo build -channel steam -target linux_x64 (missing %s)", steamLinuxLauncher, rel(launcher))
			}
			runtimeDir := filepath.Join(dir, steamLinuxRuntimeDir)
			entries, err := os.ReadDir(runtimeDir)
			if err != nil || len(entries) == 0 {
				return fmt.Errorf("publish steam: linux_x64 depot must include %s/ beside %s; rebuild with nsgo build -channel steam -target linux_x64", steamLinuxRuntimeDir, steamLinuxLauncher)
			}
		}
	default:
		return fmt.Errorf("publish steam: %s is not a desktop target", target)
	}
	return nil
}

func renderAppBuildVDF(plan *steamPublishPlan) string {
	preview := "0"
	if plan.preview {
		preview = "1"
	}
	var b strings.Builder
	b.WriteString("\"AppBuild\"\n{\n")
	writeVDFPair(&b, "\t", "AppID", strconv.FormatUint(uint64(plan.appID), 10))
	writeVDFPair(&b, "\t", "Desc", plan.desc)
	writeVDFPair(&b, "\t", "BuildOutput", filepath.ToSlash(plan.buildOutput))
	writeVDFPair(&b, "\t", "ContentRoot", filepath.ToSlash(plan.contentRoot))
	writeVDFPair(&b, "\t", "SetLive", plan.setLive)
	writeVDFPair(&b, "\t", "Preview", preview)
	b.WriteString("\t\"Depots\"\n\t{\n")
	for _, depot := range plan.depots {
		writeVDFPair(&b, "\t\t", strconv.FormatUint(uint64(depot.depotID), 10), depot.vdfName)
	}
	b.WriteString("\t}\n}\n")
	return b.String()
}

func renderDepotBuildVDF(p *project, target string, depotID uint32, contentRoot string) string {
	localPath, depotPath := depotFileMapping(p, target)
	var b strings.Builder
	b.WriteString("\"DepotBuild\"\n{\n")
	writeVDFPair(&b, "\t", "DepotID", strconv.FormatUint(uint64(depotID), 10))
	writeVDFPair(&b, "\t", "ContentRoot", filepath.ToSlash(contentRoot))
	b.WriteString("\t\"FileMapping\"\n\t{\n")
	writeVDFPair(&b, "\t\t", "LocalPath", localPath)
	writeVDFPair(&b, "\t\t", "DepotPath", depotPath)
	writeVDFPair(&b, "\t\t", "recursive", "1")
	b.WriteString("\t}\n")
	for _, pattern := range depotFileExclusions(target) {
		writeVDFPair(&b, "\t", "FileExclusion", pattern)
	}
	b.WriteString("}\n")
	return b.String()
}

func depotFileMapping(p *project, target string) (localPath, depotPath string) {
	if strings.HasPrefix(target, "macos_") {
		bundle := p.Name + ".app"
		return bundle + "/*", bundle
	}
	return "*", "."
}

func depotFileExclusions(target string) []string {
	system, _, _ := strings.Cut(target, "_")
	switch system {
	case "macos":
		return []string{"*.dSYM", "*.dSYM/*", "*.debug", ".DS_Store", steamAppIDFile, "*/" + steamAppIDFile}
	case "windows":
		return []string{"*.pdb", "*.debug", ".DS_Store", steamAppIDFile, "*/" + steamAppIDFile}
	default:
		return []string{"*.debug", "*.dwp", "*.dwo", ".DS_Store", steamAppIDFile, "*/" + steamAppIDFile}
	}
}

func writeVDFPair(b *strings.Builder, indent, key, value string) {
	b.WriteString(indent)
	b.WriteString(vdfQuote(key))
	b.WriteByte(' ')
	b.WriteString(vdfQuote(value))
	b.WriteByte('\n')
}

func vdfQuote(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\', '"':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\r', '\n':
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func writeSteamVDFs(plan *steamPublishPlan) error {
	if err := os.MkdirAll(plan.buildOutput, 0o755); err != nil {
		return fmt.Errorf("publish steam: create %s: %w", rel(plan.buildOutput), err)
	}
	for _, depot := range plan.depots {
		if err := os.WriteFile(depot.vdfPath, []byte(depot.vdfContent), 0o644); err != nil {
			return fmt.Errorf("publish steam: write %s: %w", rel(depot.vdfPath), err)
		}
	}
	if err := os.WriteFile(plan.appVDFPath, []byte(plan.appVDF), 0o644); err != nil {
		return fmt.Errorf("publish steam: write %s: %w", rel(plan.appVDFPath), err)
	}
	return nil
}

func formatSteamCommand(cmd, user, appVDF string) string {
	parts := []string{cmd, "+login", user, "+run_app_build", appVDF, "+quit"}
	for i, part := range parts {
		if strings.ContainsAny(part, " \t'\"\\") {
			parts[i] = strconv.Quote(part)
		}
	}
	return strings.Join(parts, " ")
}

// decodeSteamConfigVDF accepts a file path, raw VDF text, or base64-encoded VDF
// from STEAM_CONFIG_VDF. Empty input returns nil so steamcmd uses an existing
// local Steam Guard login.
func decodeSteamConfigVDF(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	if !strings.ContainsAny(trimmed, "\r\n") {
		if info, err := os.Stat(trimmed); err == nil && info.Mode().IsRegular() {
			data, err := os.ReadFile(trimmed)
			if err != nil {
				return nil, fmt.Errorf("publish steam: read STEAM_CONFIG_VDF %s: %w", trimmed, err)
			}
			if !looksLikeVDF(data) {
				return nil, fmt.Errorf("publish steam: %s does not look like a Steam config.vdf", trimmed)
			}
			return data, nil
		}
		if strings.HasSuffix(strings.ToLower(trimmed), ".vdf") {
			return nil, fmt.Errorf("publish steam: STEAM_CONFIG_VDF file %q does not exist", trimmed)
		}
	}
	if looksLikeVDF([]byte(trimmed)) {
		return []byte(raw), nil
	}
	compact := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, trimmed)
	decoded, err := base64.StdEncoding.DecodeString(compact)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(compact)
	}
	if err != nil || !looksLikeVDF(decoded) {
		return nil, errors.New("publish steam: STEAM_CONFIG_VDF must be a path to config.vdf, raw VDF text, or base64-encoded config.vdf")
	}
	return decoded, nil
}

func looksLikeVDF(data []byte) bool {
	s := strings.TrimSpace(string(data))
	if s == "" {
		return false
	}
	return strings.Contains(s, "\"") && strings.Contains(s, "{") && strings.Contains(s, "}")
}

// stageSteamConfigForOS writes config.vdf into an isolated temporary location
// for goos so STEAM_CONFIG_VDF never overwrites a developer's Steam session.
func stageSteamConfigForOS(goos, steamcmdPath string, configData []byte) (env []string, cleanup func(), err error) {
	if goos == "windows" {
		configPath := filepath.Join(filepath.Dir(steamcmdPath), "config", "config.vdf")
		if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
			return nil, nil, fmt.Errorf("publish steam: create steamcmd config directory: %w", err)
		}
		prev, readErr := os.ReadFile(configPath)
		hadPrev := readErr == nil
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			return nil, nil, fmt.Errorf("publish steam: inspect existing config.vdf: %w", readErr)
		}
		if err := os.WriteFile(configPath, configData, 0o600); err != nil {
			return nil, nil, fmt.Errorf("publish steam: write config.vdf: %w", err)
		}
		return nil, func() {
			if hadPrev {
				_ = os.WriteFile(configPath, prev, 0o600)
			} else {
				_ = os.Remove(configPath)
			}
		}, nil
	}

	home, err := os.MkdirTemp("", "nsgo-steam-home-")
	if err != nil {
		return nil, nil, fmt.Errorf("publish steam: create temporary HOME: %w", err)
	}
	cleanup = func() { _ = os.RemoveAll(home) }
	if err := os.Chmod(home, 0o700); err != nil {
		cleanup()
		return nil, nil, err
	}
	var targets []string
	switch goos {
	case "darwin":
		targets = []string{filepath.Join(home, "Library", "Application Support", "Steam", "config", "config.vdf")}
	default:
		targets = []string{
			filepath.Join(home, ".local", "share", "Steam", "config", "config.vdf"),
			filepath.Join(home, ".steam", "steam", "config", "config.vdf"),
			filepath.Join(home, "Steam", "config", "config.vdf"),
		}
	}
	for _, dst := range targets {
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("publish steam: create config directory: %w", err)
		}
		if err := os.WriteFile(dst, configData, 0o600); err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("publish steam: write config.vdf: %w", err)
		}
	}
	env = setEnvVars(os.Environ(), map[string]string{
		"HOME":          home,
		"XDG_DATA_HOME": filepath.Join(home, ".local", "share"),
	})
	return env, cleanup, nil
}

func setEnvVars(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok {
			if _, replaced := overrides[k]; replaced {
				continue
			}
		}
		out = append(out, entry)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}

func redactSteamOutput(out string, secrets ...string) string {
	for _, secret := range secrets {
		s := strings.TrimSpace(secret)
		if len(s) >= 8 {
			out = strings.ReplaceAll(out, s, "[redacted]")
		}
	}
	return out
}

func steamCMDOutputError(out string) string {
	scanner := bufio.NewScanner(strings.NewReader(out))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "ERROR!") || strings.Contains(line, "FAILED (") {
			return line
		}
	}
	return ""
}

func formatSteamRunError(runErr error, out, user, buildOutput string) error {
	lower := strings.ToLower(out)
	hint := ""
	switch {
	case strings.Contains(lower, "cached credentials") ||
		strings.Contains(lower, "account logon denied") ||
		strings.Contains(lower, "invalid password") ||
		strings.Contains(lower, "two-factor") ||
		strings.Contains(lower, "steam guard"):
		hint = fmt.Sprintf("\nhint: set STEAM_CONFIG_VDF or run `steamcmd +login %s +quit` once to cache Steam Guard credentials", user)
	case buildOutput != "":
		hint = fmt.Sprintf("\nsee SteamPipe logs in %s", rel(buildOutput))
	}
	trimmed := strings.TrimSpace(out)
	if runErr != nil {
		if trimmed != "" {
			return fmt.Errorf("publish steam: steamcmd failed: %w\n%s%s", runErr, trimmed, hint)
		}
		return fmt.Errorf("publish steam: steamcmd failed: %w%s", runErr, hint)
	}
	return fmt.Errorf("publish steam: steamcmd reported an error: %s\n%s%s", steamCMDOutputError(out), trimmed, hint)
}

func resolveSteamCMD(ctx context.Context) (string, error) {
	if path, err := exec.LookPath("steamcmd"); err == nil {
		return path, nil
	}
	if runtime.GOOS != "windows" {
		if path, err := exec.LookPath("steamcmd.sh"); err == nil {
			return path, nil
		}
	}
	return fetchSteamCMDFor(ctx, runtime.GOOS, runtime.GOARCH)
}

func fetchSteamCMDFor(ctx context.Context, goos, goarch string) (string, error) {
	pin, ok := steamCMDPins[goos]
	if !ok || (goos == "linux" && goarch != "amd64" && goarch != "386") {
		return "", fmt.Errorf("publish steam: no bundled steamcmd download for %s/%s; install steamcmd on PATH", goos, goarch)
	}
	installDir, err := steamCMDInstallDir(goos, pin.shortDigest())
	if err != nil {
		return "", err
	}
	exeName := "steamcmd.sh"
	if goos == "windows" {
		exeName = "steamcmd.exe"
	}
	exePath := filepath.Join(installDir, exeName)
	if isUnpackedCacheReady(installDir, pin.sha256, exeName) {
		return exePath, nil
	}
	archive, err := pin.fetch(ctx)
	if err != nil {
		return "", fmt.Errorf("publish steam: download steamcmd: %w", err)
	}
	if err := ensureUnpackedDir(ctx, installDir, pin.sha256, exeName, "steamcmd-unpack-*", func(tmpDir string) error {
		var unpackErr error
		if strings.HasSuffix(pin.name, ".zip") {
			unpackErr = unpackSteamCMDZip(archive, tmpDir)
		} else {
			unpackErr = unpackSteamCMDTarGz(archive, tmpDir)
		}
		if unpackErr != nil {
			return fmt.Errorf("publish steam: unpack %s: %w", pin.name, unpackErr)
		}
		if fi, err := os.Stat(filepath.Join(tmpDir, exeName)); err != nil || !fi.Mode().IsRegular() {
			return fmt.Errorf("publish steam: unpacked %s lacks %s", pin.name, exeName)
		}
		return nil
	}); err != nil {
		if strings.HasPrefix(err.Error(), "publish steam:") {
			return "", err
		}
		return "", fmt.Errorf("publish steam: install steamcmd: %w", err)
	}
	return exePath, nil
}

func steamCMDInstallDir(goos, digest string) (string, error) {
	key := goos + "-" + digest
	if dir := os.Getenv(downloadsDirEnv); dir != "" {
		return filepath.Join(dir, "steamcmd", key), nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cache, "nsgo", "steamcmd", key), nil
}

func unpackSteamCMDZip(archive, dst string) error {
	z, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer z.Close()
	root, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, f := range z.File {
		relName, err := cleanArchivePath(f.Name)
		if err != nil {
			return err
		}
		if relName == "" {
			continue
		}
		if f.FileInfo().IsDir() {
			if err := root.MkdirAll(relName, 0o755); err != nil {
				return err
			}
			continue
		}
		if parent := path.Dir(relName); parent != "." {
			if err := root.MkdirAll(parent, 0o755); err != nil {
				return err
			}
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		mode := f.Mode().Perm()
		if mode == 0 || strings.HasSuffix(strings.ToLower(relName), ".exe") {
			mode = 0o755
		}
		out, err := root.OpenFile(relName, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
		if err != nil {
			rc.Close()
			return err
		}
		_, copyErr := io.Copy(out, rc)
		if err := errors.Join(copyErr, out.Close(), rc.Close()); err != nil {
			return err
		}
	}
	return nil
}

func unpackSteamCMDTarGz(archive, dst string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	root, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer root.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		relName, err := cleanArchivePath(hdr.Name)
		if err != nil {
			return err
		}
		if relName == "" {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(relName, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if parent := path.Dir(relName); parent != "." {
				if err := root.MkdirAll(parent, 0o755); err != nil {
					return err
				}
			}
			mode := fs.FileMode(hdr.Mode).Perm()
			if mode == 0 {
				mode = 0o644
			}
			if relName == "steamcmd.sh" || relName == "steamcmd" || relName == "linux32/steamcmd" {
				mode |= 0o755
			}
			out, err := root.OpenFile(relName, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(out, tr)
			if err := errors.Join(copyErr, out.Close()); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := validateArchiveSymlink(relName, hdr.Linkname); err != nil {
				return err
			}
			if parent := path.Dir(relName); parent != "." {
				if err := root.MkdirAll(parent, 0o755); err != nil {
					return err
				}
			}
			if err := root.Symlink(hdr.Linkname, relName); err != nil {
				return err
			}
		case tar.TypeXHeader, tar.TypeXGlobalHeader:
			continue
		default:
			return fmt.Errorf("unexpected archive entry %q (type %d)", hdr.Name, hdr.Typeflag)
		}
	}
}

func cleanArchivePath(raw string) (string, error) {
	name := strings.ReplaceAll(raw, "\\", "/")
	name = strings.TrimPrefix(name, "./")
	name = strings.TrimSuffix(name, "/")
	if name == "" || name == "." {
		return "", nil
	}
	if !fs.ValidPath(name) || strings.HasPrefix(name, "/") {
		return "", fmt.Errorf("invalid archive path %q", raw)
	}
	return name, nil
}

func validateArchiveSymlink(entryPath, linkTarget string) error {
	if linkTarget == "" || strings.HasPrefix(linkTarget, "/") || strings.Contains(linkTarget, "\\") {
		return fmt.Errorf("invalid symlink %q -> %q", entryPath, linkTarget)
	}
	resolved := path.Clean(path.Join(path.Dir(entryPath), linkTarget))
	if resolved == ".." || strings.HasPrefix(resolved, "../") || strings.HasPrefix(resolved, "/") {
		return fmt.Errorf("symlink %q -> %q escapes archive root", entryPath, linkTarget)
	}
	return nil
}
