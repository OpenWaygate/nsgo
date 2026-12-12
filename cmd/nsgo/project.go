package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	projectcfg "github.com/nsgo-dev/nsgo/project"
	"github.com/nsgo-dev/nsgo/toolplugin"
)

// Type aliases for nsgo.yaml's nested config types, which live in package project.
type (
	licensePolicy    = projectcfg.LicensePolicy
	licenseNotice    = projectcfg.LicenseNotice
	launchScreen     = projectcfg.LaunchScreen
	launchAppearance = projectcfg.LaunchAppearance
	icons            = projectcfg.Icons
	androidIcon      = projectcfg.AndroidIcon
	androidChannel   = projectcfg.AndroidChannel
	cloudConfig      = projectcfg.CloudConfig
	fileType         = projectcfg.FileType
	command          = projectcfg.Command
	widgetKind       = projectcfg.WidgetKind
	widgetParameter  = projectcfg.WidgetParameter
	liveActivities   = projectcfg.LiveActivities
	appClip          = projectcfg.AppClip
	linuxDeps        = projectcfg.LinuxDeps
	updatesConfig    = projectcfg.UpdatesConfig
	assetPackConfig  = projectcfg.AssetPack
	signing          = projectcfg.Signing
	registryConfig   = projectcfg.Registry
	devServiceConfig = projectcfg.DevService
)

// project is an app's nsgo.yaml configuration beside the tool's run-time state.
type project struct {
	projectcfg.Config `yaml:",inline"`

	// resourceDir replaces Dir's resources directory for a generated preview host.
	resourceDir string
	// Release strips symbols and debug information for the smallest
	// binaries; nsgo build sets it, nsgo dev does not.
	Release bool `yaml:"-"`
	// keepSymbols preserves ELF symbol tables and DWARF on a Release build
	// when producing unstripped native debug symbols for Google Play.
	keepSymbols bool
	// coreFeatures is what the release build scanned the app's packages to
	// use, nil when it did not scan them, as when the app has plugins.
	coreFeatures *coreFeatureUsage
	// idDefault records that nsgo.yaml gave no id, so it follows the name.
	idDefault bool
	// devURL is the dev server's address for targets that pass the app no environment, and devToken the run's token for it, which the build gives the app in a file it adds (devTokenFile).
	devURL, devToken string
	// devEnv is dev.env as a URL query, built into the dev builds of the targets nsgo dev starts without an environment (devEnvQuery).
	devEnv string
	// devDebug retains DWARF and disables optimization for Delve.
	devDebug bool
	// devClient builds the dev client in, which connects to nsgo dev's server:
	// nsgo dev sets it. devTrace has the client send the server each commit:
	// nsgo dev -trace sets it.
	devClient bool
	devTrace  bool
	// devProfile enables a runtime profile capture from the dev server.
	devProfile bool
	// devHighlight has the client outline what each commit changed: nsgo dev -highlight sets it.
	devHighlight bool
	// devDevtools has the client serve DevTools: nsgo dev -devtools sets it.
	devDevtools bool
	// devLayout is what DevTools' layout audit starts showing, as bounds,grid=8: nsgo dev -layout sets it.
	devLayout string
	// devAutomation links the agent nsgo dev -automation drives the app through (package nsgotest), with the nsgoautomation tag.
	devAutomation bool
	// buildRun starts the package built for this machine afterwards (-run),
	// on buildDevice (-device), an iPhone signed for buildTeam (-team);
	// buildEmbed packages the app for host apps of their own (-embed).
	buildRun, buildEmbed bool
	// buildReleaseTags selects the release source variant, independently of Release's packaging settings.
	buildReleaseTags bool
	// buildPanel embeds the in-app DevTools debug panel into nsgo build packages (-panel).
	buildPanel bool
	// buildAll records that the targets were given as all.
	buildAll               bool
	buildDynamic           bool
	buildDevice, buildTeam string
	// androidChannel is build's -android-channel flag ("all", a single name, or comma-separated names).
	androidChannel string
	// androidExtraExcludes adds per-channel exclude_resources during channel APK packaging.
	androidExtraExcludes []string
	// updatesPublic is Updates.Key's decoded public key, and updatesRepo the
	// GitHub repository the feed is in without an explicit Updates.Feed.
	updatesPublic ed25519.PublicKey
	updatesRepo   string
	// updatesNotes is build's -release-notes file, and updatesNotesHTML its
	// Markdown as HTML for the appcasts.
	updatesNotes     string
	updatesNotesHTML string
	// releaseChannel is build's -release-channel, "" for the default stream, and phasedRollout its -phased-rollout, 0 for none.
	releaseChannel string
	phasedRollout  time.Duration
	// testBinary builds the package's tests with the nsgotest tag in
	// place of the app, for nsgo test -target.
	testBinary bool
	// bare records that the directory has no nsgo.yaml: a library, or a
	// module's root, that nsgo test and nsgo check take as a tree of
	// packages.
	bare bool
	// testEntry, when set, is what nsgo test <file> runs in place of the
	// package's tests: a plugin's entry, with the steps of standard input.
	testEntry *testEntry
	// pluginFlags are -plugin's name.setting=value flags, and pluginList the
	// plugins nsgo.yaml enables, once pluginsResolved (plugins).
	pluginFlags     []string
	pluginList      []*plugin
	pluginsResolved bool
	// pluginTestCache holds the plugins' test files for a test build and a
	// headless run (pluginTests).
	pluginTestCache map[bool]pluginTestFiles
	// site is set while a web release builds, and pluginWeb then holds the
	// files its plugins give its site.
	site      bool
	pluginWeb []toolplugin.Web
	// clipParent is the app's ID when this is its App Clip's project
	// (clipProject), and parentClip the app's app_clip.
	clipParent string
	parentClip *appClip
	// released lists the files nsgo build put in the release directory
	// for the target it builds.
	released []string
	// checkStorePrivacy validates the Apple manifests in a store package.
	checkStorePrivacy bool
	// buildParallel bounds Go's compile workers for one target while several
	// targets build together. Zero keeps Go's default.
	buildParallel int
	// packageLicenses is set by build for a standalone app package.
	packageLicenses bool
	// noticeArchitectures is set for a bundle with more than one Go binary.
	noticeArchitectures []string
	thirdPartyNotices   string
	// nativeLibraries are the declarations selected for each executable slice.
	nativeLibraries map[string][]nativeLibrary
	// nativeLinuxDeps are, for each Linux target, the linux entries of the selected packages, in the order go list gives the packages (linuxRequirements).
	nativeLinuxDeps map[string][]nativeLinuxDeps
	// devPackages holds the host package list from dev's loop so macNativeInputs
	// can reuse it instead of running another go list -deps.
	devPackages []goPackage
	// devListedPackages caches goBuildCommand's package metadata across dev
	// rebuilds when no Go imports, embeds or manifests changed.
	devListedPackages []licensePackage
	devListedKey      string
	// devGoFingerprint fingerprints Go sources, module files, catalogs, nsgo.yaml
	// and //go:embed inputs for the current dev build so asset-only changes can
	// update runtime resources without recompiling Go.
	devGoFingerprint string
	// devBuildMode records how the session built the current dev cycle:
	// "full", "go-inplace", "go-staged" or "assets-only".
	devBuildMode string
}

// openOutput reports whether nsgo build opens its output directory.
func (p *project) openOutput() bool { return p.Config.OpenOutput() }

// installers reports whether to make an installer for a desktop system
// or an expanded target of that system.
func (p *project) installers(target string) bool {
	if p.channel() == channelSteam || (p.Build.Installers != nil && !*p.Build.Installers) {
		return false
	}
	system, _, _ := strings.Cut(target, "_")
	_, desktop := desktopSystems[system]
	return desktop && !slices.Contains(p.Build.SkipInstallers, system)
}

func validateSkipInstallers(systems []string) error {
	return projectcfg.ValidateSkipInstallers(systems)
}

// hotReload reports whether nsgo dev rebuilds the app on changes, unless
// dev.hot_reload turns it off; without it, dev runs the app once and exits
// when the app does.
func (p *project) hotReload() bool { return p.Config.HotReload() }

// loadOrDir is load, or for a directory without nsgo.yaml a bare project
// named after it.
func loadOrDir(dir string) (*project, error) {
	p, err := load(dir)
	if !errors.Is(err, os.ErrNotExist) {
		return p, err
	}
	if dir == "" {
		dir = "."
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if fi, err := os.Stat(abs); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("no directory %s", dir)
	}
	name := filepath.Base(abs)
	return &project{
		Dir: abs, Name: name, ID: generatedID(name),
		idDefault: true,
		bare:      true,
	}, nil
}

func load(dir string) (*project, error) {
	cfg, err := projectcfg.Load(dir)
	if err != nil {
		return nil, err
	}
	p := &project{
		Config:    *cfg,
		idDefault: cfg.DefaultID(),
		buildAll:  cfg.AllTargets(),
	}
	if err := p.resolveUpdatesRuntime(context.Background()); err != nil {
		return nil, fmt.Errorf("nsgo.yaml: %w", err)
	}
	return p, nil
}

// generatedID is the bundle ID of a project whose nsgo.yaml gives none, or of a bare project, made from its name.
func generatedID(name string) string { return projectcfg.GeneratedID(name) }

// resolve makes a path from nsgo.yaml or a flag absolute against the app's
// directory.
func (p *project) resolve(path string) string { return p.Config.Resolve(path) }

// cache is the project's directory for development builds.
func (p *project) cache(parts ...string) string {
	return filepath.Join(append([]string{p.Dir, ".nsgo"}, parts...)...)
}

// xflag is the -X flag setting the string variable name to value, quoted as go build splits -ldflags: in single quotes, or double quotes for a value with a single quote, as an app named Bob's Notes has. Nothing escapes inside either, so load refuses a name with both.
func xflag(name, value string) string {
	if strings.Contains(value, "'") {
		return `-X "` + name + "=" + value + `"`
	}
	return "-X '" + name + "=" + value + "'"
}

// appLdflags joins the app's linker flags, nsgo.yaml's build.ldflags and those of -ldflags, into one -ldflags value.
func (p *project) appLdflags() string {
	return strings.Join(p.Build.LDFlags, " ")
}

// embedsDevPanel reports whether this build injects package devtools into the
// app's main package to mount the in-app debug panel.
func (p *project) embedsDevPanel() bool {
	if p.testBinary {
		return false
	}
	if p.devClient {
		return !p.Release && p.Dev.Panel
	}
	return p.buildPanel
}

// corePath is package core's, which holds the app's identity (core.App).
const corePath = "github.com/nsgo-dev/nsgo/core"

// identityLdflags are the -X flags building nsgo.yaml's name, ID, version, build number and url_schemes into core, which the app and its commands take.
func (p *project) identityLdflags() string {
	flags := []string{
		xflag(corePath+".appName", p.Name),
		xflag(corePath+".appID", p.ID),
		xflag(corePath+".appVersion", p.Version),
		xflag(corePath+".appBuild", p.BundleVersion()),
	}
	if len(p.URLSchemes) > 0 {
		flags = append(flags, xflag(corePath+".appURLSchemes", strings.Join(p.URLSchemes, ",")))
	}
	return strings.Join(flags, " ")
}

// ldflags builds nsgo.yaml's name, ID, version and build number into
// core.App, and passes the rest of what nsgo.Run takes from it.
func (p *project) ldflags(extra ...string) string {
	const pkg = "github.com/nsgo-dev/nsgo"
	// The dev client, which nsgo.Run starts in dev builds.
	const devPkg = pkg + "/internal/dev"
	flags := p.identityLdflags()
	// The linker keeps the last -X of a variable, so the app's flags go first and cannot replace the tool's.
	if app := p.appLdflags(); app != "" {
		flags = app + " " + flags
	}
	if p.Appearance != "" {
		flags += fmt.Sprintf(" -X %s.appearance=%s", pkg, p.Appearance)
	}
	if p.devURL != "" {
		flags += fmt.Sprintf(" -X '%s.devServer=%s'", devPkg, p.devURL)
	}
	if p.devClient && p.devEnv != "" {
		flags += fmt.Sprintf(" -X '%s.devEnv=%s'", devPkg, p.devEnv)
	}
	if p.devClient && p.devTrace {
		flags += fmt.Sprintf(" -X %s.devTrace=1", devPkg)
	}
	if p.devClient && p.devProfile {
		flags += fmt.Sprintf(" -X %s.devProfile=1", devPkg)
	}
	if p.devClient && p.devHighlight {
		flags += fmt.Sprintf(" -X %s.devHighlight=1", devPkg)
	}
	if p.devClient && p.devDevtools {
		flags += fmt.Sprintf(" -X %s.devDevtools=1", devPkg)
	}
	if p.devClient && p.devLayout != "" {
		flags += fmt.Sprintf(" -X %s.devLayout=%s", devPkg, p.devLayout)
	}
	if p.Release {
		if p.keepSymbols {
			flags += fmt.Sprintf(" -X %s.appRelease=1", corePath)
		} else {
			flags += fmt.Sprintf(" -X %s.appRelease=1 -s -w", corePath)
		}
	} else if p.devClient && !p.devDebug {
		// Omit DWARF in ordinary dev builds for faster linking; pclntab still
		// keeps Go stack traces, line numbers, DevTools sites and pprof intact.
		flags += " -w"
	}
	for _, e := range extra {
		flags += " " + e
	}
	return flags
}

// goArchName maps Go's amd64 to x64, the name packages use.
func goArchName(arch string) string {
	if arch == "amd64" {
		return "x64"
	}
	return arch
}

// iosOrientations are apple.orientations' names, in the order a default list declares them, with the UIKit orientations they stand for.
var iosOrientations = []struct{ name, plist string }{
	{"portrait", "UIInterfaceOrientationPortrait"},
	{"portrait_upside_down", "UIInterfaceOrientationPortraitUpsideDown"},
	{"landscape_left", "UIInterfaceOrientationLandscapeLeft"},
	{"landscape_right", "UIInterfaceOrientationLandscapeRight"},
}

// IOSIPadOrientationsPlist writes the iPad orientation array for Info.plist.
func (p *project) IOSIPadOrientationsPlist() string {
	var b strings.Builder
	b.WriteString("<array>")
	for _, o := range iosOrientations {
		if len(p.Apple.Orientations) == 0 || slices.Contains(p.Apple.Orientations, o.name) {
			b.WriteString("<string>" + o.plist + "</string>")
		}
	}
	b.WriteString("</array>")
	return b.String()
}
