package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	neturl "net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"text/template"
)

// appleOS is iOS, tvOS or watchOS: what their builds, bundles,
// simulators and devices differ in. All build GOOS=ios; tvOS links with
// its own SDK, and the UIKit backend finds out at run time which it runs
// on; watchOS's apps are SwiftUI hosts of their own (watchos.go).
type appleOS struct {
	name    string // "iOS"
	target  string // the devices' target; the simulator's adds _simulator
	sdk     string // the devices' SDK; the simulator's ends in simulator
	minimum string // MinimumOSVersion
	device  string // what names its devices and simulators, "iPhone"
	// families are TARGETED_DEVICE_FAMILY and UIDeviceFamily; idioms are
	// actool's target devices.
	families []int
	idioms   []string
	// platform is CFBundleSupportedPlatforms' devices' name; the
	// simulator's ends in Simulator.
	platform string
	// deployment is the Xcode setting holding minimum.
	deployment string
	plist      *template.Template
}

var (
	iOS = &appleOS{name: "iOS", target: "ios", sdk: "iphoneos", minimum: "15.0", device: "iPhone",
		families: []int{1, 2}, idioms: []string{"iphone", "ipad"}, platform: "iPhone",
		deployment: "IPHONEOS_DEPLOYMENT_TARGET", plist: iosPlist}
	tvOS = &appleOS{name: "tvOS", target: "tvos", sdk: "appletvos", minimum: "17.0", device: "Apple TV",
		families: []int{3}, idioms: []string{"tv"}, platform: "AppleTV",
		deployment: "TVOS_DEPLOYMENT_TARGET", plist: tvosPlist}
)

// appleOSOf is the OS of a target, an Apple TV's or an iPhone's, and
// whether it is the simulator's.
func appleOSOf(target string) (sys *appleOS, simulator, ok bool) {
	name, sim := strings.CutSuffix(target, "_simulator")
	for _, sys := range []*appleOS{iOS, tvOS, watchOS} {
		if sys.target == name {
			return sys, sim, true
		}
	}
	return nil, false, false
}

// sdkName is the SDK the devices or the simulator build with.
func (sys *appleOS) sdkName(simulator bool) string {
	if simulator {
		return strings.TrimSuffix(sys.sdk, "os") + "simulator"
	}
	return sys.sdk
}

// appleArch names the Go and clang architectures an Apple build uses: arm64 on
// devices, and for simulators the host's, as an Intel Mac's simulator runs x86_64.
func appleArch(hostArch string, simulator bool) (goarch, clang string) {
	if simulator && hostArch == "amd64" {
		return "amd64", "x86_64"
	}
	return "arm64", "arm64"
}

// triple is clang's target.
func (sys *appleOS) triple(simulator bool) string {
	_, arch := appleArch(runtime.GOARCH, simulator)
	t := arch + "-apple-" + sys.target + sys.minimum
	if simulator {
		t += "-simulator"
	}
	return t
}

// platformName is CFBundleSupportedPlatforms' entry.
func (sys *appleOS) platformName(simulator bool) string {
	if simulator {
		return sys.platform + "Simulator"
	}
	return sys.platform + "OS"
}

// familyList is TARGETED_DEVICE_FAMILY's value, "1,2".
func (sys *appleOS) familyList() string {
	parts := make([]string, len(sys.families))
	for i, f := range sys.families {
		parts[i] = strconv.Itoa(f)
	}
	return strings.Join(parts, ",")
}

// iosEnv is the environment go builds for sys's devices or simulator in:
// Go links iOS and tvOS only through Xcode's linker; NSGo itself has no C.
func iosEnv(ctx context.Context, sys *appleOS, simulator bool) ([]string, error) {
	sdkName := sys.sdkName(simulator)
	sdk, err := output(ctx, "xcrun", "--sdk", sdkName, "--show-sdk-path")
	if err != nil {
		return nil, fmt.Errorf("the %s SDK needs Xcode: %w", sys.name, err)
	}
	clang, err := output(ctx, "xcrun", "--sdk", sdkName, "-f", "clang")
	if err != nil {
		return nil, err
	}
	flags := "-isysroot " + sdk + " -target " + sys.triple(simulator)
	goarch, _ := appleArch(runtime.GOARCH, simulator)
	return []string{"GOOS=ios", "GOARCH=" + goarch, "CGO_ENABLED=1",
		"CC=" + clang + " " + flags, "CGO_CFLAGS=" + flags, "CGO_LDFLAGS=" + flags}, nil
}

// appleBuildInfo returns the toolchain metadata Xcode writes into a device bundle's Info.plist, which App Store Connect reads to tell the SDK and Xcode an upload was built with (#889), and the arm64 requirement it asks of an app. Simulator bundles go to no store and leave it out.
func appleBuildInfo(ctx context.Context, sys *appleOS, simulator bool) (map[string]any, error) {
	if simulator {
		return nil, nil
	}
	sdk := sys.sdkName(false)
	version, err := output(ctx, "xcrun", "--sdk", sdk, "--show-sdk-version")
	if err != nil {
		return nil, err
	}
	build, err := output(ctx, "xcrun", "--sdk", sdk, "--show-sdk-build-version")
	if err != nil {
		return nil, err
	}
	xcode, err := output(ctx, "xcodebuild", "-version")
	if err != nil {
		return nil, err
	}
	xcodeVersion, xcodeBuild, ok := strings.Cut(xcode, "\n")
	if !ok {
		return nil, fmt.Errorf("xcodebuild -version returned no build version")
	}
	xcodeVersion = strings.TrimSpace(strings.TrimPrefix(xcodeVersion, "Xcode "))
	// DTXcode is the version's major number, two digits, then its minor and patch numbers, a digit each: 1640 for 16.4, 2601 for 26.0.1.
	var parts [3]int
	for i, part := range strings.SplitN(xcodeVersion, ".", 3) {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 || i > 0 && n > 9 {
			return nil, fmt.Errorf("xcodebuild -version returned invalid version %q", xcodeVersion)
		}
		parts[i] = n
	}
	xcodeBuild = strings.TrimSpace(strings.TrimPrefix(xcodeBuild, "Build version "))
	return map[string]any{
		"DTPlatformName":               sdk,
		"DTPlatformVersion":            version,
		"DTPlatformBuild":              build,
		"DTSDKName":                    sdk + version,
		"DTSDKBuild":                   build,
		"DTXcode":                      fmt.Sprintf("%02d%d%d", parts[0], parts[1], parts[2]),
		"DTXcodeBuild":                 xcodeBuild,
		"DTCompiler":                   "com.apple.compilers.llvm.clang.1_0",
		"UIRequiredDeviceCapabilities": []any{"arm64"},
	}, nil
}

// appleBuildPlist returns appleBuildInfo's entries for an app's Info.plist, less the keys apple.info sets, whose values writePlist writes.
func appleBuildPlist(ctx context.Context, p *project, sys *appleOS, simulator bool) (string, error) {
	info, err := appleBuildInfo(ctx, sys, simulator)
	if err != nil {
		return "", err
	}
	for key := range p.Apple.Info {
		delete(info, key)
	}
	if len(info) == 0 {
		return "", nil
	}
	return plistEntries(string(encodePlist(info))), nil
}

// buildIOSApp writes <dir>/<name>.app for sys's simulator or devices.
// Device builds are left unsigned for the developer's own identity.
func buildIOSApp(ctx context.Context, p *project, sys *appleOS, dir string, simulator bool) (string, error) {
	if sys == watchOS {
		return buildWatchApp(ctx, p, dir, simulator)
	}
	if _, err := p.appleMinimum(sys); err != nil {
		return "", err
	}
	env, err := iosProjectEnv(ctx, p, sys, simulator)
	if err != nil {
		return "", err
	}
	app := filepath.Join(dir, p.Name+".app")
	target := sys.target
	if simulator {
		target += "_simulator"
	}
	link, done, err := appleLinkFlags(p, simulator, "-Wl,-w")
	if err != nil {
		return "", err
	}
	defer done()
	if err := goBuildWith(ctx, p, filepath.Join(app, p.Name), env, buildExtra{target: target}, link); err != nil {
		return "", err
	}
	stage(ctx, "bundling the app")
	// An iOS bundle's root is its resource directory; a resources
	// directory there would read as a macOS bundle's and fail signing.
	if err := copyMobileResources(p, app); err != nil {
		return "", err
	}
	icon, err := writeIOSAssets(ctx, p, sys, app, simulator)
	if err != nil {
		return "", err
	}
	names, err := writeAppleNames(p, app)
	if err != nil {
		return "", err
	}
	// An Apple TV has no widgets.
	widgets := sys == iOS && p.iosExtension()
	assetPacks := sys == iOS && p.iosAssetPacks()
	if sys != iOS && p.iosExtension() {
		detailIn(ctx, "no widgets or Live Activities on %s: they are left out", sys.name)
	}
	extra := icon + "\n" + names + "\n\t<key>CFBundleSupportedPlatforms</key><array><string>" + sys.platformName(simulator) + "</string></array>"
	buildInfo, err := appleBuildPlist(ctx, p, sys, simulator)
	if err != nil {
		return "", err
	}
	extra += "\n" + buildInfo
	if game := p.gamePlist(sys == iOS, sys == tvOS); game != "" {
		extra += "\n" + game
	}
	if widgets {
		extra += "\n" + p.widgetPlist(true)
	}
	if sys == iOS && p.iosShares() {
		extra += "\n" + p.sharePlist()
	}
	if sys == iOS {
		extra += "\n" + p.clipStoragePlist()
	}
	if assetPacks {
		extra += "\n" + p.assetPacksPlist()
	}
	if clip := p.clipPlist(); clip != "" {
		extra += "\n" + clip
	}
	if schemes := p.iosURLSchemesPlist(sys); schemes != "" {
		extra += "\n" + schemes
	}
	if shortcuts := p.iosShortcutsPlist(sys); shortcuts != "" {
		extra += "\n" + shortcuts
	}
	if documents := p.iosFileTypesPlist(sys); documents != "" {
		extra += "\n" + documents
	}
	if err := writePlist(filepath.Join(app, "Info.plist"), p, sys.plist, extra); err != nil {
		return "", err
	}
	if err := p.writePrivacyManifest(app); err != nil {
		return "", err
	}
	if err := addIOSFrameworks(ctx, p, sys, app, env, simulator); err != nil {
		return "", err
	}
	if err := addIOSStoreKit(ctx, p, sys, app, simulator); err != nil {
		return "", err
	}
	if err := addIOSAgeRange(ctx, p, sys, app, simulator); err != nil {
		return "", err
	}
	if widgets {
		if err := addIOSWidgets(ctx, p, app, simulator); err != nil {
			return "", err
		}
	}
	if sys == iOS {
		if err := addIOSShare(ctx, p, app, env, simulator); err != nil {
			return "", err
		}
		if err := addIOSKeyboard(ctx, p, app, env, simulator); err != nil {
			return "", err
		}
	}
	if assetPacks {
		if err := addIOSAssetDownloader(ctx, p, app, simulator); err != nil {
			return "", err
		}
	}
	if sys == iOS {
		if err := addIOSAppClip(ctx, p, app, simulator); err != nil {
			return "", err
		}
	} else if p.AppClip != nil {
		detailIn(ctx, "no App Clip on %s: it is left out", sys.name)
	}
	// Last, so that a package's framework cannot take the place of one of NSGo's.
	if err := addPackageFrameworks(ctx, p, sys, app, simulator); err != nil {
		return "", err
	}
	if !simulator {
		return app, nil
	}
	return app, signIOSSimulatorBundle(ctx, p, sys, app, assetPacks)
}

// simulatedEntitlements are what the simulator grants an app from its
// executable's __TEXT,__entitlements section, as Xcode's
// Simulated.xcent: the application identifier, without which the
// Keychain refuses every read and write (errSecMissingEntitlement). The
// simulator refuses to launch an app whose ad hoc signature claims it, so
// it goes in the executable, not the signature (signIOSSimulatorBundle).
// It has no team prefix, as the simulator needs none, so that items stay
// readable whichever team, if any, builds the app.
func (p *project) simulatedEntitlements() map[string]any {
	ents := map[string]any{"application-identifier": p.ID}
	if len(p.Apple.KeychainAccessGroups) > 0 {
		if groups := p.simulatorKeychainAccessGroups(p.ID); len(groups) > 0 {
			ents[keychainAccessGroupsEntitlement] = groups
		}
	}
	return ents
}

// appleLinkFlags is the -extldflags of an Apple app's executable with
// flags, the linker's arguments: Go's runtime objects target a newer OS
// than the minimum, so callers pass -Wl,-w to silence the linker's
// warning about it. A simulator build also embeds simulatedEntitlements
// in the file done removes.
func appleLinkFlags(p *project, simulator bool, flags ...string) (link string, done func(), err error) {
	done = func() {}
	if simulator {
		path, err := writeEntitlements(p.simulatedEntitlements())
		if err != nil {
			return "", nil, err
		}
		done = func() { os.Remove(path) }
		flags = append(flags, "-Wl,-sectcreate,__TEXT,__entitlements,"+path)
	}
	return "-extldflags '" + strings.Join(flags, " ") + "'", done, nil
}

// signIOSSimulatorBundle signs a simulator .app bundle ad hoc with any
// entitlements its app group or asset packs require.
func signIOSSimulatorBundle(ctx context.Context, p *project, sys *appleOS, app string, assetPacks bool) error {
	stage(ctx, "signing")
	var ents map[string]any
	if sys == iOS {
		ents = p.simulatorEntitlements()
	}
	if assetPacks {
		ents = p.groupEntitlements()
	}
	if len(ents) == 0 {
		return run(ctx, "codesign", "--force", "--sign", "-", app)
	}
	// The simulator grants the app group, and ties an app to its clip,
	// from an ad hoc signature's entitlements.
	path, err := writeEntitlements(ents)
	if err != nil {
		return err
	}
	defer os.Remove(path)
	return run(ctx, "codesign", "--force", "--sign", "-", "--entitlements", path, app)
}

// The SDK requires the scene life cycle; platform/ios registers
// NsgoSceneDelegate. An iPhone grants display links more than 60 Hz only
// to apps that set CADisableMinimumFrameDurationOnPhone.
var iosPlist = template.Must(template.New("ios").Parse(iosPlistHead + `	<key>MinimumOSVersion</key><string>{{.IOSMinimum}}</string>
	<key>CADisableMinimumFrameDurationOnPhone</key><true/>
{{- if not (.SetsInfo "UILaunchScreen")}}
	<key>UILaunchScreen</key>
	<dict>{{with .LaunchScreen}}
		{{- if .Background}}
		<key>UIColorName</key><string>NSGoLaunchBackground</string>
		{{- end}}
		{{- if .Image}}
		<key>UIImageName</key><string>NSGoLaunchImage</string>
		<key>UIImageRespectsSafeAreaInsets</key><false/>
		{{- end}}
	{{- end}}</dict>
{{- end}}
	<key>UIRequiresFullScreen</key>{{if .IOSRequiresFullScreen}}<true/>{{else}}<false/>{{end}}
{{- if .IOSHasIPadOrientations}}
	<key>UISupportedInterfaceOrientations~ipad</key>{{.IOSIPadOrientationsPlist}}
{{- end}}
	<key>UIDeviceFamily</key><array><integer>1</integer><integer>2</integer></array>
{{- if eq .Appearance "light"}}
	<key>UIUserInterfaceStyle</key><string>Light</string>
{{- else if eq .Appearance "dark"}}
	<key>UIUserInterfaceStyle</key><string>Dark</string>
{{- end}}
	<key>UIApplicationSceneManifest</key>
	<dict>
		<key>UIApplicationSupportsMultipleScenes</key>{{if .IOSSupportsMultipleScenes}}<true/>{{else}}<false/>{{end}}
		<key>UISceneConfigurations</key>
		<dict>
			<key>UIWindowSceneSessionRoleApplication</key>
			<array><dict>
				<key>UISceneConfigurationName</key><string>Default</string>
				<key>UISceneDelegateClassName</key><string>NsgoSceneDelegate</string>
			</dict></array>
		</dict>
	</dict>
</dict>
</plist>
`))

// tvosPlist is iosPlist for an Apple TV, which keeps an app light unless
// it says it follows the system's appearance.
var tvosPlist = template.Must(template.New("tvos").Parse(iosPlistHead + `	<key>MinimumOSVersion</key><string>{{.TVOSMinimum}}</string>
	<key>UILaunchScreen</key><dict/>
	<key>UIDeviceFamily</key><array><integer>3</integer></array>
	<key>UIUserInterfaceStyle</key><string>{{if eq .Appearance "light"}}Light{{else if eq .Appearance "dark"}}Dark{{else}}Automatic{{end}}</string>
	<key>UIApplicationSceneManifest</key>
	<dict>
		<key>UIApplicationSupportsMultipleScenes</key><false/>
		<key>UISceneConfigurations</key>
		<dict>
			<key>UIWindowSceneSessionRoleApplication</key>
			<array><dict>
				<key>UISceneConfigurationName</key><string>Default</string>
				<key>UISceneDelegateClassName</key><string>NsgoSceneDelegate</string>
			</dict></array>
		</dict>
	</dict>
</dict>
</plist>
`))

// iosSession installs the app on sys's simulator -device names, or the
// booted one, booting one when none is, and streams its output here.
func iosSession(sys *appleOS, opts devOptions) session {
	cache := sys.target + "_simulator"
	var installation iosSimulatorInstall
	var inputs string
	s := session{
		build: func(ctx context.Context, p *project) error {
			dir := p.cache("dev", cache)
			if sys == iOS && opts.clip == "" {
				inputs = iosSimulatorInputs(p)
				return installation.build(ctx, p, dir, inputs)
			}
			if err := os.RemoveAll(dir); err != nil {
				return err
			}
			_, err := buildIOSApp(ctx, p, sys, dir, true)
			return err
		},
		start: func(ctx context.Context, p *project) (app, error) {
			udid, err := bootSimulator(ctx, sys, opts.device)
			if err != nil {
				return app{}, err
			}
			bundle := filepath.Join(p.cache("dev", cache), p.Name+".app")
			if opts.clip != "" {
				stop, wait, err := startIOSClip(ctx, p, udid, bundle, opts.clip, simulatorEnv(opts))
				if err != nil {
					return app{}, err
				}
				return app{
					stop: func() {
						stop()
						exec.Command("xcrun", "simctl", "terminate", udid, p.AppClip.ID).Run()
					},
					wait: wait,
				}, nil
			}
			if sys == iOS {
				if err := installation.update(ctx, p, udid, bundle, inputs); err != nil {
					return app{}, err
				}
			} else if err := run(ctx, "xcrun", "simctl", "install", udid, bundle); err != nil {
				return app{}, err
			}
			// The simulator shares this Mac's network.
			args := append([]string{"simctl", "launch", "--console-pty", "--terminate-running-process", udid, p.ID}, opts.appFlags()...)
			stop, wait, err := startProcessEnv(simulatorEnv(opts), "xcrun", args...)
			if err != nil {
				return app{}, err
			}
			return app{
				stop: func() {
					stop()
					exec.Command("xcrun", "simctl", "terminate", udid, p.ID).Run()
				},
				wait: wait,
			}, nil
		},
	}
	if sys == iOS && opts.clip == "" {
		s.watch = iosSimulatorInputs
	}
	return s
}

// configureAppleDeviceDev sets p's dev server address (injected via -ldflags -X)
// and run token (injected via the main-package overlay file devTokenFile so it
// stays off every command line) for a connected iPhone, Apple TV or Apple Watch.
func configureAppleDeviceDev(p *project, sys *appleOS, opts devOptions) error {
	if opts.server == nil {
		return nil
	}
	// The device reaches the dev server over the LAN, and dev.env's addresses on this machine at the same address.
	if lan := opts.server.lanURLs(); len(lan) > 0 {
		p.devURL, p.devToken = lan[0], opts.server.token
		host := ""
		if u, err := neturl.Parse(lan[0]); err == nil {
			host = u.Hostname()
		}
		p.devEnv = devEnvQuery(opts.server.appEnvironment(), host)
		return nil
	}
	if opts.automation {
		return fmt.Errorf("no LAN address found for %s to reach nsgo dev -automation's server", sys.name)
	}
	return nil
}

// appleDeviceLaunchArgs returns the xcrun arguments that launch bundleID on a
// connected Apple device through devicectl.
func appleDeviceLaunchArgs(udid, bundleID string, appFlags []string) []string {
	return append([]string{"devicectl", "device", "process", "launch",
		"--console", "--terminate-existing", "--device", udid, bundleID}, appFlags...)
}

// iosDeviceSession builds, signs and installs the app on a connected
// iPhone, Apple TV or Apple Watch, and streams its output here until it exits.
func iosDeviceSession(sys *appleOS, opts devOptions) session {
	return session{
		build: func(ctx context.Context, p *project) error {
			dir := p.cache("dev", sys.target)
			os.RemoveAll(dir)
			if err := configureAppleDeviceDev(p, sys, opts); err != nil {
				return err
			}
			_, err := buildIOSApp(ctx, p, sys, filepath.Join(dir, "app"), false)
			return err
		},
		start: func(ctx context.Context, p *project) (app, error) {
			device, err := selectIOSDevice(ctx, sys, opts.device)
			if err != nil {
				return app{}, err
			}
			team, err := iosTeam(ctx, opts.team)
			if err != nil {
				return app{}, err
			}
			dir := p.cache("dev", sys.target)
			if opts.clip != "" {
				return startIOSDeviceClip(ctx, p, filepath.Join(dir, "app", p.Name+".app"), filepath.Join(dir, "sign-clip"), team, device, opts.clip)
			}
			if err := installOnIOSDevice(ctx, p, sys, filepath.Join(dir, "app", p.Name+".app"), filepath.Join(dir, "sign"), team, device); err != nil {
				return app{}, err
			}
			event("launch %s on %s", p.ID, device.Name)
			stop, wait, err := startProcess("xcrun", appleDeviceLaunchArgs(device.UDID, p.ID, opts.appFlags())...)
			if err != nil {
				return app{}, err
			}
			return app{stop: stop, wait: wait}, nil
		},
	}
}

// installOnIOSDevice signs app for device with Xcode, working in work,
// and installs it there.
func installOnIOSDevice(ctx context.Context, p *project, sys *appleOS, app, work, team string, device iosDevice) error {
	signed, err := signIOSApp(ctx, p, sys, app, work, team, device)
	if err != nil {
		return err
	}
	event("install on %s", device.Name)
	return run(ctx, "xcrun", "devicectl", "device", "install", "app", "--device", device.UDID, signed)
}

// signIOSApp signs a device build by handing it to Xcode, whose automatic
// signing makes the App ID, certificate and provisioning profile the app
// needs from the developer account in Xcode. The generated project holds
// a script that copies the app's build product into Xcode's, which Xcode
// then signs; work is Xcode's intermediate and output directory.
func signIOSApp(ctx context.Context, p *project, sys *appleOS, app, work, team string, device iosDevice) (string, error) {
	project, err := writeIOSSigningProject(p, sys, app, work, team)
	if err != nil {
		return "", err
	}
	products := filepath.Join(work, "products")
	productsArg := "CONFIGURATION_BUILD_DIR=" + products
	if sys == iOS && p.AppClip != nil {
		productsArg = "NSGO_SIGNED_PRODUCTS_DIR=" + products
	}
	event("sign for %s with Xcode", device.Name)
	if err := runXcodebuild(ctx,
		"-project", project,
		"-target", "Nsgo",
		"-configuration", "Release",
		"-destination", "platform="+sys.name+",id="+device.UDID,
		"-allowProvisioningUpdates",
		"-allowProvisioningDeviceRegistration",
		productsArg,
		"SYMROOT="+filepath.Join(work, "build"),
		"OBJROOT="+filepath.Join(work, "obj"),
		"build"); err != nil {
		return "", err
	}
	signed := filepath.Join(products, p.Name+".app")
	if _, err := os.Stat(signed); err != nil {
		return "", fmt.Errorf("Xcode did not sign the app: %w", err)
	}
	return signed, nil
}

// writeIOSSigningProject gives each embedded product its own signing target,
// while the build phases copy the binaries Go and the widget compiler made.
func writeIOSSigningProject(p *project, sys *appleOS, app, work, team string) (string, error) {
	project := filepath.Join(work, "Nsgo.xcodeproj")
	if err := os.RemoveAll(work); err != nil {
		return "", err
	}
	if err := os.MkdirAll(project, 0o755); err != nil {
		return "", err
	}
	plist, err := os.ReadFile(filepath.Join(app, "Info.plist"))
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(work, "Info.plist"), plist, 0o644); err != nil {
		return "", err
	}
	if err := os.Symlink(app, filepath.Join(work, "unsigned")); err != nil {
		return "", err
	}
	data := iosProjectData(p, sys, team)
	extensions := iosSigningExtensions(p, sys)
	if p.clipParent != "" {
		// Xcode registers an App Clip's App ID under its parent's from
		// these entitlements, and fills in the team's prefix.
		if err := os.WriteFile(filepath.Join(work, "Clip.entitlements"), encodePlist(p.xcodeClipEntitlements()), 0o644); err != nil {
			return "", err
		}
		data["Entitlements"] = "Clip.entitlements"
	}
	if p.clipParent == "" {
		if ents := p.xcodeEntitlements(len(extensions) > 0, data["Clip"] != ""); len(ents) > 0 {
			if sys != iOS {
				delete(ents, declaredAgeRangeEntitlement)
			}
			if len(ents) > 0 {
				if err := os.WriteFile(filepath.Join(work, "App.entitlements"), encodePlist(ents), 0o644); err != nil {
					return "", err
				}
				data["Entitlements"] = "App.entitlements"
			}
		}
	}
	if data["Clip"] != "" {
		info, err := os.ReadFile(filepath.Join(iosClipApp(p, app), "Info.plist"))
		if err != nil {
			return "", err
		}
		for name, content := range map[string][]byte{"Clip-Info.plist": info, "Clip.entitlements": encodePlist(p.clipProject().xcodeClipEntitlements())} {
			if err := os.WriteFile(filepath.Join(work, name), content, 0o644); err != nil {
				return "", err
			}
		}
	}
	for _, extension := range extensions {
		// Each extension signs as a target of its own, shares the app group with the app, and claims its explicit keychain access groups.
		info, err := os.ReadFile(filepath.Join(app, "PlugIns", extension.Name+".appex", "Info.plist"))
		if err != nil {
			return "", err
		}
		extEnts := p.groupEntitlements()
		extEnts[keychainAccessGroupsEntitlement] = p.xcodeKeychainAccessGroups(extension.ID)
		for name, content := range map[string][]byte{extension.Name + "-Info.plist": info, extension.Name + ".entitlements": encodePlist(extEnts)} {
			if err := os.WriteFile(filepath.Join(work, name), content, 0o644); err != nil {
				return "", err
			}
		}
	}
	f, err := os.Create(filepath.Join(project, "project.pbxproj"))
	if err != nil {
		return "", err
	}
	err = iosProject.Execute(f, data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	return project, nil
}

// iosProjectData fills iosProject in for p on sys, signed by team: an
// app's, or an App Clip's, whose product type Xcode signs as one.
func iosProjectData(p *project, sys *appleOS, team string) map[string]any {
	data := map[string]any{
		"Extensions":  iosSigningExtensions(p, sys),
		"Clip":        "",
		"Name":        p.Name,
		"App":         p.Name + ".app",
		"ID":          p.ID,
		"Team":        team,
		"Script":      iosSignScript,
		"SDK":         sys.sdk,
		"Deployment":  sys.deployment,
		"Minimum":     sys.minimum,
		"Families":    sys.familyList(),
		"ProductType": "com.apple.product-type.application",
	}
	if minimum, err := p.appleMinimum(sys); err == nil {
		data["Minimum"] = minimum
	}
	if p.clipParent != "" {
		data["Minimum"] = p.IOSMinimum()
		data["ProductType"] = "com.apple.product-type.application.on-demand-install-capable"
	}
	if sys == iOS && p.AppClip != nil && p.clipParent == "" {
		data["Clip"] = "1"
		data["ClipName"], data["ClipID"] = p.AppClip.Name, p.AppClip.ID
		data["ClipApp"] = p.AppClip.Name + ".app"
		data["ClipMinimum"] = p.clipProject().IOSMinimum()
		data["ClipScript"] = iosClipSignScript
	}
	return data
}

// xcodeEntitlements are the claims Xcode's automatic signing registers: explicit keychain access groups matching store builds, widget or App Clip groups, clip association, Associated Domains, Sign in with Apple and iCloud when cloud/icloud asks for it.
func (p *project) xcodeEntitlements(widgets, clip bool) map[string]any {
	ents := map[string]any{
		keychainAccessGroupsEntitlement: p.xcodeKeychainAccessGroups(p.ID),
	}
	if widgets || clip && p.clipStorageGroup() != "" {
		maps.Copy(ents, p.groupEntitlements())
	}
	if domains := p.appLinkDomains(); len(domains) > 0 {
		ents[associatedDomainsEntitlement] = domains
	}
	if p.Apple.SignInWithApple {
		ents[signInWithAppleEntitlement] = signInWithApple()
	}
	if p.IOS.DeclaredAgeRange {
		ents[declaredAgeRangeEntitlement] = true
	}
	if p.Apple.AppAttest != "" && !clip {
		ents[appAttestEntitlement] = p.Apple.AppAttest
	}
	if clip {
		ents["com.apple.developer.associated-appclip-app-identifiers"] = []any{"$(AppIdentifierPrefix)" + p.AppClip.ID}
	}
	maps.Copy(ents, p.cloudEntitlements(""))
	return ents
}

// iosWidgetsScript replaces Xcode's empty widget extension with the Go
// build's, except its Info.plist, which Xcode processes itself.
const iosWidgetsScript = `set -e
appex="$CODESIGNING_FOLDER_PATH"
mkdir -p "$appex"
for file in "$SRCROOT/unsigned/PlugIns/` + widgetsAppex + `"/*; do
	name=$(basename "$file")
	case "$name" in
		Info.plist|_CodeSignature|embedded.mobileprovision) continue ;;
	esac
	cp -R "$file" "$appex/"
done
chmod +x "$appex/$EXECUTABLE_NAME"
`

// iosSignScript replaces Xcode's empty app with the Go build's contents,
// except its Info.plist, which Xcode processes itself, the widget
// extension and the App Clip, which their own targets sign and embed.
const iosSignScript = `set -e
app="$CODESIGNING_FOLDER_PATH"
mkdir -p "$app"
for file in "$SRCROOT/unsigned"/*; do
	name=$(basename "$file")
	case "$name" in
		Info.plist|PkgInfo|_CodeSignature|embedded.mobileprovision|PlugIns|AppClips) continue ;;
	esac
	cp -R "$file" "$app/"
done
chmod +x "$app/$EXECUTABLE_NAME"
for fw in "$app"/Frameworks/*.framework; do
	[ -d "$fw" ] && codesign --force --sign "$EXPANDED_CODE_SIGN_IDENTITY" "$fw"
done
true
`

// iosTeam returns the Apple developer team to sign with: the -team flag,
// or the team Xcode last used.
func iosTeam(ctx context.Context, flag string) (string, error) {
	if flag != "" {
		return flag, nil
	}
	team, _ := output(ctx, "defaults", "read", "com.apple.dt.Xcode", "IDEProvisioningTeamManagerLastSelectedTeamID")
	if team != "" {
		return team, nil
	}
	return "", errors.New("no Apple developer team: pass -team with your team ID, or select one in Xcode's Settings > Accounts")
}

// iosDevice is a physical iPhone or Apple TV this Mac knows.
type iosDevice struct {
	Name          string
	Platform      string // "iOS", "tvOS"
	UDID          string
	Serial        string
	ECID          uint64
	Paired        bool
	Connected     bool
	DeveloperMode bool
}

// devicectlList is the part of `xcrun devicectl list devices --json-output`
// this tool reads. Xcode marks the top-level device fields deprecated in
// favour of properties, which newer releases fill in, so both are read.
type devicectlList struct {
	Result struct {
		Devices []devicectlDevice `json:"devices"`
	} `json:"result"`
}

type devicectlDevice struct {
	DeviceProperties struct {
		Name                string `json:"name"`
		DeveloperModeStatus string `json:"developerModeStatus"`
	} `json:"deviceProperties"`
	HardwareProperties struct {
		Reality      string `json:"reality"`
		Platform     string `json:"platform"`
		UDID         string `json:"udid"`
		SerialNumber string `json:"serialNumber"`
		ECID         uint64 `json:"ecid"`
	} `json:"hardwareProperties"`
	ConnectionProperties struct {
		PairingState string `json:"pairingState"`
		TunnelState  string `json:"tunnelState"`
	} `json:"connectionProperties"`
	Properties struct {
		Hardware struct {
			Reality      string `json:"reality"`
			Platform     string `json:"platform"`
			UDID         string `json:"udid"`
			SerialNumber string `json:"serialNumber"`
			ECID         uint64 `json:"ecid"`
		} `json:"hardware"`
		State struct {
			Name                string          `json:"name"`
			DeveloperModeStatus json.RawMessage `json:"developerModeStatus"`
		} `json:"state"`
		Connection struct {
			PairingState string `json:"pairingState"`
			State        string `json:"state"`
		} `json:"connection"`
	} `json:"properties"`
}

func (d devicectlDevice) name() string {
	if d.DeviceProperties.Name != "" {
		return d.DeviceProperties.Name
	}
	return d.Properties.State.Name
}

func (d devicectlDevice) reality() string {
	if d.HardwareProperties.Reality != "" {
		return d.HardwareProperties.Reality
	}
	return d.Properties.Hardware.Reality
}

// platform is the device's OS; older Xcodes say none, only of iPhones.
func (d devicectlDevice) platform() string {
	if d.HardwareProperties.Platform != "" {
		return d.HardwareProperties.Platform
	}
	if d.Properties.Hardware.Platform != "" {
		return d.Properties.Hardware.Platform
	}
	return "iOS"
}

func (d devicectlDevice) udid() string {
	if d.HardwareProperties.UDID != "" {
		return d.HardwareProperties.UDID
	}
	return d.Properties.Hardware.UDID
}

func (d devicectlDevice) serial() string {
	if d.HardwareProperties.SerialNumber != "" {
		return d.HardwareProperties.SerialNumber
	}
	return d.Properties.Hardware.SerialNumber
}

func (d devicectlDevice) ecid() uint64 {
	if d.HardwareProperties.ECID != 0 {
		return d.HardwareProperties.ECID
	}
	return d.Properties.Hardware.ECID
}

func (d devicectlDevice) paired() bool {
	state := d.ConnectionProperties.PairingState
	if state == "" {
		state = d.Properties.Connection.PairingState
	}
	return state == "paired"
}

func (d devicectlDevice) connected() bool {
	if d.ConnectionProperties.TunnelState != "" {
		return d.ConnectionProperties.TunnelState == "connected"
	}
	return d.Properties.Connection.State == "connected"
}

func (d devicectlDevice) developerMode() bool {
	if d.DeviceProperties.DeveloperModeStatus != "" {
		return d.DeviceProperties.DeveloperModeStatus == "enabled"
	}
	return strings.Contains(string(d.Properties.State.DeveloperModeStatus), "enabled")
}

// iosDevices lists the physical iPhones this Mac knows.
func iosDevices(ctx context.Context) ([]iosDevice, error) {
	out, err := output(ctx, "xcrun", "devicectl", "list", "devices", "--json-output", "-")
	if err != nil {
		return nil, fmt.Errorf("listing iOS devices needs Xcode: %w", err)
	}
	return parseIOSDevices([]byte(out))
}

// parseIOSDevices reads the physical devices from devicectl's JSON.
func parseIOSDevices(data []byte) ([]iosDevice, error) {
	var list devicectlList
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("xcrun devicectl list devices: %w", err)
	}
	var devices []iosDevice
	for _, d := range list.Result.Devices {
		if d.reality() != "physical" {
			continue
		}
		devices = append(devices, iosDevice{
			Name:          d.name(),
			Platform:      d.platform(),
			UDID:          d.udid(),
			Serial:        d.serial(),
			ECID:          d.ecid(),
			Paired:        d.paired(),
			Connected:     d.connected(),
			DeveloperMode: d.developerMode(),
		})
	}
	return devices, nil
}

// selectIOSDevice picks sys's device named by -device, or the only one
// connected.
func selectIOSDevice(ctx context.Context, sys *appleOS, wanted string) (iosDevice, error) {
	devices, err := iosDevices(ctx)
	if err != nil {
		return iosDevice{}, err
	}
	return pickIOSDevice(sys, devices, wanted)
}

// pickIOSDevice chooses from sys's devices this Mac knows.
func pickIOSDevice(sys *appleOS, devices []iosDevice, wanted string) (iosDevice, error) {
	var paired, connected []iosDevice
	for _, d := range devices {
		if d.Platform == sys.name && d.Paired {
			paired = append(paired, d)
			if d.Connected {
				connected = append(connected, d)
			}
		}
	}
	if wanted != "" {
		for _, d := range paired {
			if strings.EqualFold(d.Name, wanted) || strings.EqualFold(d.UDID, wanted) ||
				strings.EqualFold(d.Serial, wanted) || fmt.Sprint(d.ECID) == wanted {
				return withDeveloperMode(d)
			}
		}
		return iosDevice{}, fmt.Errorf("no %s device %q is paired with this Mac; it lists %s", sys.name, wanted, iosDeviceNames(paired))
	}
	switch {
	case len(paired) == 0 && sys == tvOS:
		return iosDevice{}, errors.New("no Apple TV is paired with this Mac: pair one in Xcode's Devices window from the Apple TV's Settings > Remotes and Devices > Remote App and Devices")
	case len(paired) == 0 && sys == watchOS:
		return iosDevice{}, errors.New("no Apple Watch is paired with this Mac: pair one with an iPhone, trust it, and turn on Developer Mode in Settings > Privacy & Security")
	case len(paired) == 0:
		return iosDevice{}, errors.New("no iPhone is paired with this Mac: connect one, trust it, and turn on Developer Mode in Settings > Privacy & Security")
	case len(connected) == 1:
		return withDeveloperMode(connected[0])
	case len(connected) > 1:
		return iosDevice{}, fmt.Errorf("several %ss are connected: pass -device with one of %s", sys.device, iosDeviceNames(connected))
	case len(paired) == 1:
		return withDeveloperMode(paired[0])
	}
	return iosDevice{}, fmt.Errorf("several %ss are paired with this Mac: pass -device with one of %s", sys.device, iosDeviceNames(paired))
}

// withDeveloperMode rejects a device that cannot run development builds.
func withDeveloperMode(d iosDevice) (iosDevice, error) {
	// devicectl reports Developer Mode only for a connected device, so a paired one that has dropped off says nothing about it.
	if !d.DeveloperMode && !d.Connected {
		return iosDevice{}, fmt.Errorf("%s is paired but not connected: unlock it and connect it by cable or to this Mac's network", d.Name)
	}
	if !d.DeveloperMode {
		return iosDevice{}, fmt.Errorf("developer mode is off on %s: turn it on in Settings > Privacy & Security > Developer Mode", d.Name)
	}
	return d, nil
}

// iosDeviceNames lists devices for a message, each with its UDID.
func iosDeviceNames(devices []iosDevice) string {
	if len(devices) == 0 {
		return "none"
	}
	names := make([]string, len(devices))
	for i, d := range devices {
		names[i] = d.Name + " (" + d.UDID + ")"
	}
	return strings.Join(names, ", ")
}

// runXcodebuild runs xcodebuild, reporting only the end of its output when
// it fails, since a successful build's log buries the error.
func runXcodebuild(ctx context.Context, args ...string) error {
	out, err := exec.CommandContext(ctx, "xcodebuild", args...).CombinedOutput()
	if err == nil {
		return nil
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) > 30 {
		lines = lines[len(lines)-30:]
	}
	return fmt.Errorf("xcodebuild %s: %w\n%s", strings.Join(args, " "), err, strings.Join(lines, "\n"))
}

// simulator is an iOS or tvOS simulator this Mac has.
type simulator struct {
	UDID, Name, State, Runtime string
}

// simulators lists sys's available simulators, newest runtime first.
func simulators(ctx context.Context, sys *appleOS) ([]simulator, error) {
	out, err := output(ctx, "xcrun", "simctl", "list", "devices", "available", "-j")
	if err != nil {
		return nil, fmt.Errorf("the %s simulator needs Xcode: %w", sys.name, err)
	}
	return parseSimulators(sys, []byte(out))
}

func parseSimulators(sys *appleOS, data []byte) ([]simulator, error) {
	var list struct {
		Devices map[string][]struct {
			UDID, Name, State string
		} `json:"devices"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("xcrun simctl list devices: %w", err)
	}
	var out []simulator
	for rt, ds := range list.Devices {
		if !strings.Contains(rt, ".SimRuntime."+sys.name+"-") {
			continue
		}
		for _, d := range ds {
			out = append(out, simulator{UDID: d.UDID, Name: d.Name, State: d.State, Runtime: rt})
		}
	}
	slices.SortStableFunc(out, func(a, b simulator) int {
		if c := cmp.Compare(runtimeVersion(b.Runtime), runtimeVersion(a.Runtime)); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return out, nil
}

// runtimeVersion orders runtimes such as ...SimRuntime.iOS-18-2.
func runtimeVersion(rt string) int {
	_, v, _ := strings.Cut(rt, "OS-")
	major, rest, _ := strings.Cut(v, "-")
	minor, _, _ := strings.Cut(rest, "-")
	a, _ := strconv.Atoi(major)
	b, _ := strconv.Atoi(minor)
	return a*100 + b
}

// pickSimulator chooses the simulator wanted names, by name or UDID (a
// booted one of that name first, then the newest runtime's), or without a
// name the booted one, else the newest of sys's device, an iPhone or an
// Apple TV.
func pickSimulator(sys *appleOS, sims []simulator, wanted string) (simulator, error) {
	var match []simulator
	for _, s := range sims {
		if wanted == "" || s.UDID == wanted || strings.EqualFold(s.Name, wanted) {
			match = append(match, s)
		}
	}
	for _, s := range match {
		if s.State == "Booted" {
			return s, nil
		}
	}
	for _, s := range match {
		if wanted != "" || strings.Contains(s.Name, sys.device) {
			return s, nil
		}
	}
	if wanted != "" {
		var names []string
		for _, s := range sims {
			if !slices.Contains(names, s.Name) {
				names = append(names, s.Name)
			}
		}
		return simulator{}, fmt.Errorf("no simulator named %q; Xcode has %s", wanted, strings.Join(names, ", "))
	}
	return simulator{}, fmt.Errorf("no %s simulator is installed; add one in Xcode", sys.device)
}

// bootSimulator boots the simulator wanted names (or picks one) unless it runs, shows its window (showSimulators) and returns its UDID.
func bootSimulator(ctx context.Context, sys *appleOS, wanted string) (string, error) {
	sims, err := simulators(ctx, sys)
	if err != nil {
		return "", err
	}
	sim, err := pickSimulator(sys, sims, wanted)
	if err != nil {
		return "", err
	}
	if sim.State != "Booted" {
		event("boot simulator %s", sim.Name)
		if err := run(ctx, "xcrun", "simctl", "boot", sim.UDID); err != nil {
			return "", err
		}
	}
	// Booted precedes SpringBoard becoming ready, even for a simulator another process has just booted. Wait before installing or launching.
	if err := run(ctx, "xcrun", "simctl", "bootstatus", sim.UDID, "-b"); err != nil {
		return "", err
	}
	// Show the simulator's window; the app runs without it.
	if err := showSimulators(ctx); err != nil {
		warnIn(ctx, "no simulator window: %v", err)
	}
	return sim.UDID, nil
}

// simulatorApps are the bundle IDs of the apps that show simulators' windows, newest first: Xcode 27 replaced Simulator with DeviceHub.
var simulatorApps = []string{"com.apple.dt.Devices", "com.apple.iphonesimulator"}

// showSimulators opens the first of simulatorApps that Launch Services finds, which shows the booted simulators' windows.
func showSimulators(ctx context.Context) error {
	var errs []error
	for _, id := range simulatorApps {
		err := run(ctx, "open", "-b", id)
		if err == nil {
			return nil
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// iosProject is an Xcode project whose app target signs the build product
// this tool copies into it. It has no sources: Xcode makes the bundle,
// runs the script and signs the result.
var iosProject = template.Must(template.New("ios").Funcs(template.FuncMap{"pbx": pbxString}).Parse(`// !$*UTF8*$!
{
	archiveVersion = 1;
	classes = {
	};
	objectVersion = 56;
	objects = {

/* Begin PBXFileReference section */
		AA0000000000000000000001 /* Nsgo.app */ = {isa = PBXFileReference; explicitFileType = wrapper.application; includeInIndex = 0; path = {{pbx .App}}; sourceTree = BUILT_PRODUCTS_DIR; };
{{- range .Extensions}}
		{{.Prefix}}0000000000000000000010 /* {{.Name}}.appex */ = {isa = PBXFileReference; explicitFileType = "wrapper.app-extension"; includeInIndex = 0; path = {{.Name}}.appex; sourceTree = BUILT_PRODUCTS_DIR; };
{{- end}}
{{- if .Clip}}
		AA0000000000000000000020 /* App Clip */ = {isa = PBXFileReference; explicitFileType = wrapper.application; includeInIndex = 0; path = {{pbx .ClipApp}}; sourceTree = BUILT_PRODUCTS_DIR; };
{{- end}}
/* End PBXFileReference section */
{{- if or .Extensions .Clip}}

/* Begin PBXBuildFile section */
{{- range .Extensions}}
		{{.Prefix}}0000000000000000000011 /* {{.Name}}.appex in Embed Foundation Extensions */ = {isa = PBXBuildFile; fileRef = {{.Prefix}}0000000000000000000010 /* {{.Name}}.appex */; settings = {ATTRIBUTES = (RemoveHeadersOnCopy, ); }; };
{{- end}}
{{- if .Clip}}
		AA0000000000000000000021 /* App Clip in Embed App Clips */ = {isa = PBXBuildFile; fileRef = AA0000000000000000000020 /* App Clip */; settings = {ATTRIBUTES = (RemoveHeadersOnCopy, ); }; };
{{- end}}
/* End PBXBuildFile section */

/* Begin PBXContainerItemProxy section */
{{- range .Extensions}}
		{{.Prefix}}000000000000000000001A /* PBXContainerItemProxy */ = {
			isa = PBXContainerItemProxy;
			containerPortal = AA0000000000000000000007 /* Project object */;
			proxyType = 1;
			remoteGlobalIDString = {{.Prefix}}0000000000000000000013;
			remoteInfo = {{.Name}};
		};
{{- end}}
{{- if .Clip}}
		AA000000000000000000002A /* PBXContainerItemProxy */ = {
			isa = PBXContainerItemProxy;
			containerPortal = AA0000000000000000000007 /* Project object */;
			proxyType = 1;
			remoteGlobalIDString = AA0000000000000000000023;
			remoteInfo = Clip;
		};
{{- end}}
/* End PBXContainerItemProxy section */

/* Begin PBXCopyFilesBuildPhase section */
{{- range .Extensions}}
		{{.Prefix}}0000000000000000000012 /* Embed Foundation Extensions */ = {
			isa = PBXCopyFilesBuildPhase;
			buildActionMask = 2147483647;
			dstPath = "";
			dstSubfolderSpec = 13;
			files = (
				{{.Prefix}}0000000000000000000011 /* {{.Name}}.appex in Embed Foundation Extensions */,
			);
			name = "Embed Foundation Extensions";
			runOnlyForDeploymentPostprocessing = 0;
		};
{{- end}}
{{- if .Clip}}
		AA0000000000000000000022 /* Embed App Clips */ = {
			isa = PBXCopyFilesBuildPhase;
			buildActionMask = 2147483647;
			dstPath = "$(CONTENTS_FOLDER_PATH)/AppClips";
			dstSubfolderSpec = 16;
			files = (
				AA0000000000000000000021 /* App Clip in Embed App Clips */,
			);
			name = "Embed App Clips";
			runOnlyForDeploymentPostprocessing = 0;
		};
{{- end}}
/* End PBXCopyFilesBuildPhase section */
{{- end}}

/* Begin PBXFrameworksBuildPhase section */
		AA0000000000000000000002 /* Frameworks */ = {
			isa = PBXFrameworksBuildPhase;
			buildActionMask = 2147483647;
			files = (
			);
			runOnlyForDeploymentPostprocessing = 0;
		};
{{- range .Extensions}}
		{{.Prefix}}0000000000000000000015 /* Frameworks */ = {
			isa = PBXFrameworksBuildPhase;
			buildActionMask = 2147483647;
			files = (
			);
			runOnlyForDeploymentPostprocessing = 0;
		};
{{- end}}
{{- if .Clip}}
		AA0000000000000000000025 /* Frameworks */ = {
			isa = PBXFrameworksBuildPhase;
			buildActionMask = 2147483647;
			files = ();
			runOnlyForDeploymentPostprocessing = 0;
		};
{{- end}}
/* End PBXFrameworksBuildPhase section */

/* Begin PBXGroup section */
		AA0000000000000000000003 = {
			isa = PBXGroup;
			children = (
				AA0000000000000000000001 /* Nsgo.app */,
{{- range .Extensions}}
				{{.Prefix}}0000000000000000000010 /* {{.Name}}.appex */,
{{- end}}
{{- if .Clip}}
				AA0000000000000000000020 /* App Clip */,
{{- end}}
			);
			sourceTree = "<group>";
		};
/* End PBXGroup section */

/* Begin PBXNativeTarget section */
		AA0000000000000000000004 /* Nsgo */ = {
			isa = PBXNativeTarget;
			buildConfigurationList = AA0000000000000000000005 /* Build configuration list for PBXNativeTarget "Nsgo" */;
			buildPhases = (
				AA0000000000000000000006 /* Copy the app */,
				AA0000000000000000000002 /* Frameworks */,
{{- range .Extensions}}
				{{.Prefix}}0000000000000000000012 /* Embed Foundation Extensions */,
{{- end}}
{{- if .Clip}}
				AA0000000000000000000022 /* Embed App Clips */,
{{- end}}
			);
			buildRules = (
			);
			dependencies = (
{{- range .Extensions}}
				{{.Prefix}}0000000000000000000019 /* PBXTargetDependency */,
{{- end}}
{{- if .Clip}}
				AA0000000000000000000029 /* PBXTargetDependency */,
{{- end}}
			);
			name = Nsgo;
			productName = Nsgo;
			productReference = AA0000000000000000000001 /* Nsgo.app */;
			productType = {{pbx .ProductType}};
		};
{{- range .Extensions}}
		{{.Prefix}}0000000000000000000013 /* {{.Name}} */ = {
			isa = PBXNativeTarget;
			buildConfigurationList = {{.Prefix}}0000000000000000000016 /* Build configuration list for PBXNativeTarget "{{.Name}}" */;
			buildPhases = (
				{{.Prefix}}0000000000000000000014 /* Copy the extension */,
				{{.Prefix}}0000000000000000000015 /* Frameworks */,
			);
			buildRules = (
			);
			dependencies = (
			);
			name = {{.Name}};
			productName = {{.Name}};
			productReference = {{.Prefix}}0000000000000000000010 /* {{.Name}}.appex */;
			productType = "com.apple.product-type.app-extension";
		};
{{- end}}
{{- if .Clip}}
		AA0000000000000000000023 /* Clip */ = {
			isa = PBXNativeTarget;
			buildConfigurationList = AA0000000000000000000026 /* Build configuration list for Clip */;
			buildPhases = (
				AA0000000000000000000024 /* Copy the App Clip */,
				AA0000000000000000000025 /* Frameworks */,
			);
			buildRules = ();
			dependencies = ();
			name = Clip;
			productName = Clip;
			productReference = AA0000000000000000000020 /* App Clip */;
			productType = "com.apple.product-type.application.on-demand-install-capable";
		};
{{- end}}
/* End PBXNativeTarget section */

/* Begin PBXProject section */
		AA0000000000000000000007 /* Project object */ = {
			isa = PBXProject;
			attributes = {
				BuildIndependentTargetsInParallel = 1;
				LastUpgradeCheck = 1500;
				TargetAttributes = {
					AA0000000000000000000004 = {
						CreatedOnToolsVersion = 15.0;
					};
				};
			};
			buildConfigurationList = AA0000000000000000000008 /* Build configuration list for PBXProject "Nsgo" */;
			compatibilityVersion = "Xcode 14.0";
			developmentRegion = en;
			hasScannedForEncodings = 0;
			knownRegions = (
				en,
				Base,
			);
			mainGroup = AA0000000000000000000003;
			productRefGroup = AA0000000000000000000003 /* Products */;
			projectDirPath = "";
			projectRoot = "";
			targets = (
				AA0000000000000000000004 /* Nsgo */,
{{- range .Extensions}}
				{{.Prefix}}0000000000000000000013 /* {{.Name}} */,
{{- end}}
{{- if .Clip}}
				AA0000000000000000000023 /* Clip */,
{{- end}}
			);
		};
/* End PBXProject section */

/* Begin PBXShellScriptBuildPhase section */
		AA0000000000000000000006 /* Copy the app */ = {
			isa = PBXShellScriptBuildPhase;
			alwaysOutOfDate = 1;
			buildActionMask = 2147483647;
			files = (
			);
			inputPaths = (
			);
			name = "Copy the app";
			outputPaths = (
			);
			runOnlyForDeploymentPostprocessing = 0;
			shellPath = /bin/sh;
			shellScript = {{pbx .Script}};
		};
{{- range .Extensions}}
		{{.Prefix}}0000000000000000000014 /* Copy the extension */ = {
			isa = PBXShellScriptBuildPhase;
			alwaysOutOfDate = 1;
			buildActionMask = 2147483647;
			files = (
			);
			inputPaths = (
			);
			name = "Copy the extension";
			outputPaths = (
			);
			runOnlyForDeploymentPostprocessing = 0;
			shellPath = /bin/sh;
			shellScript = {{pbx .Script}};
		};
{{- end}}
{{- if .Clip}}
		AA0000000000000000000024 /* Copy the App Clip */ = {
			isa = PBXShellScriptBuildPhase;
			alwaysOutOfDate = 1;
			buildActionMask = 2147483647;
			files = ();
			inputPaths = ();
			name = "Copy the App Clip";
			outputPaths = ();
			runOnlyForDeploymentPostprocessing = 0;
			shellPath = /bin/sh;
			shellScript = {{pbx .ClipScript}};
		};
{{- end}}
/* End PBXShellScriptBuildPhase section */
{{- if or .Extensions .Clip}}

/* Begin PBXTargetDependency section */
{{- range .Extensions}}
		{{.Prefix}}0000000000000000000019 /* PBXTargetDependency */ = {
			isa = PBXTargetDependency;
			target = {{.Prefix}}0000000000000000000013 /* {{.Name}} */;
			targetProxy = {{.Prefix}}000000000000000000001A /* PBXContainerItemProxy */;
		};
{{- end}}
{{- if .Clip}}
		AA0000000000000000000029 /* PBXTargetDependency */ = {
			isa = PBXTargetDependency;
			target = AA0000000000000000000023 /* Clip */;
			targetProxy = AA000000000000000000002A /* PBXContainerItemProxy */;
		};
{{- end}}
/* End PBXTargetDependency section */
{{- end}}

/* Begin XCBuildConfiguration section */
		AA0000000000000000000009 /* Debug */ = {
			isa = XCBuildConfiguration;
			buildSettings = {
				ALWAYS_SEARCH_USER_PATHS = NO;
				CLANG_ENABLE_MODULES = YES;
				NSGO_SIGNED_PRODUCTS_DIR = "$(SYMROOT)/products";
				CONFIGURATION_BUILD_DIR = "$(NSGO_SIGNED_PRODUCTS_DIR)";
				ENABLE_USER_SCRIPT_SANDBOXING = NO;
				{{.Deployment}} = {{.Minimum}};
				SDKROOT = {{.SDK}};
			};
			name = Debug;
		};
		AA000000000000000000000A /* Release */ = {
			isa = XCBuildConfiguration;
			buildSettings = {
				ALWAYS_SEARCH_USER_PATHS = NO;
				CLANG_ENABLE_MODULES = YES;
				NSGO_SIGNED_PRODUCTS_DIR = "$(SYMROOT)/products";
				CONFIGURATION_BUILD_DIR = "$(NSGO_SIGNED_PRODUCTS_DIR)";
				ENABLE_USER_SCRIPT_SANDBOXING = NO;
				{{.Deployment}} = {{.Minimum}};
				SDKROOT = {{.SDK}};
			};
			name = Release;
		};
		AA000000000000000000000B /* Debug */ = {
			isa = XCBuildConfiguration;
			buildSettings = {
{{- with .Entitlements}}
				CODE_SIGN_ENTITLEMENTS = {{pbx .}};
{{- end}}
				CODE_SIGN_STYLE = Automatic;
				DEVELOPMENT_TEAM = {{pbx .Team}};
				ENABLE_USER_SCRIPT_SANDBOXING = NO;
				INFOPLIST_FILE = Info.plist;
				{{.Deployment}} = {{.Minimum}};
				PRODUCT_BUNDLE_IDENTIFIER = {{pbx .ID}};
				PRODUCT_NAME = {{pbx .Name}};
				SDKROOT = {{.SDK}};
				TARGETED_DEVICE_FAMILY = {{pbx .Families}};
			};
			name = Debug;
		};
		AA000000000000000000000C /* Release */ = {
			isa = XCBuildConfiguration;
			buildSettings = {
{{- with .Entitlements}}
				CODE_SIGN_ENTITLEMENTS = {{pbx .}};
{{- end}}
				CODE_SIGN_STYLE = Automatic;
				DEVELOPMENT_TEAM = {{pbx .Team}};
				ENABLE_USER_SCRIPT_SANDBOXING = NO;
				INFOPLIST_FILE = Info.plist;
				{{.Deployment}} = {{.Minimum}};
				PRODUCT_BUNDLE_IDENTIFIER = {{pbx .ID}};
				PRODUCT_NAME = {{pbx .Name}};
				SDKROOT = {{.SDK}};
				TARGETED_DEVICE_FAMILY = {{pbx .Families}};
			};
			name = Release;
		};
{{- range .Extensions}}
		{{.Prefix}}0000000000000000000017 /* Debug */ = {
			isa = XCBuildConfiguration;
			buildSettings = {
				CODE_SIGN_ENTITLEMENTS = {{.Name}}.entitlements;
				CODE_SIGN_STYLE = Automatic;
				DEVELOPMENT_TEAM = {{pbx $.Team}};
				ENABLE_USER_SCRIPT_SANDBOXING = NO;
				INFOPLIST_FILE = "{{.Name}}-Info.plist";
				{{$.Deployment}} = 15.0;
				PRODUCT_BUNDLE_IDENTIFIER = {{pbx .ID}};
				PRODUCT_NAME = {{.Name}};
				SDKROOT = {{$.SDK}};
				SKIP_INSTALL = YES;
				TARGETED_DEVICE_FAMILY = {{pbx $.Families}};
			};
			name = Debug;
		};
		{{.Prefix}}0000000000000000000018 /* Release */ = {
			isa = XCBuildConfiguration;
			buildSettings = {
				CODE_SIGN_ENTITLEMENTS = {{.Name}}.entitlements;
				CODE_SIGN_STYLE = Automatic;
				DEVELOPMENT_TEAM = {{pbx $.Team}};
				ENABLE_USER_SCRIPT_SANDBOXING = NO;
				INFOPLIST_FILE = "{{.Name}}-Info.plist";
				{{$.Deployment}} = 15.0;
				PRODUCT_BUNDLE_IDENTIFIER = {{pbx .ID}};
				PRODUCT_NAME = {{.Name}};
				SDKROOT = {{$.SDK}};
				SKIP_INSTALL = YES;
				TARGETED_DEVICE_FAMILY = {{pbx $.Families}};
			};
			name = Release;
		};
{{- end}}
{{- if .Clip}}
		AA0000000000000000000027 /* Debug */ = {
			isa = XCBuildConfiguration;
			buildSettings = {
				CODE_SIGN_ENTITLEMENTS = Clip.entitlements;
				CONFIGURATION_BUILD_DIR = "$(NSGO_SIGNED_PRODUCTS_DIR)/AppClipProducts";
				CODE_SIGN_STYLE = Automatic;
				DEVELOPMENT_TEAM = {{pbx .Team}};
				ENABLE_USER_SCRIPT_SANDBOXING = NO;
				INFOPLIST_FILE = "Clip-Info.plist";
				{{.Deployment}} = {{.ClipMinimum}};
				PRODUCT_BUNDLE_IDENTIFIER = {{pbx .ClipID}};
				PRODUCT_NAME = {{pbx .ClipName}};
				SDKROOT = {{.SDK}};
				SKIP_INSTALL = YES;
				TARGETED_DEVICE_FAMILY = {{pbx .Families}};
			};
			name = Debug;
		};
		AA0000000000000000000028 /* Release */ = {
			isa = XCBuildConfiguration;
			buildSettings = {
				CODE_SIGN_ENTITLEMENTS = Clip.entitlements;
				CONFIGURATION_BUILD_DIR = "$(NSGO_SIGNED_PRODUCTS_DIR)/AppClipProducts";
				CODE_SIGN_STYLE = Automatic;
				DEVELOPMENT_TEAM = {{pbx .Team}};
				ENABLE_USER_SCRIPT_SANDBOXING = NO;
				INFOPLIST_FILE = "Clip-Info.plist";
				{{.Deployment}} = {{.ClipMinimum}};
				PRODUCT_BUNDLE_IDENTIFIER = {{pbx .ClipID}};
				PRODUCT_NAME = {{pbx .ClipName}};
				SDKROOT = {{.SDK}};
				SKIP_INSTALL = YES;
				TARGETED_DEVICE_FAMILY = {{pbx .Families}};
			};
			name = Release;
		};
{{- end}}
/* End XCBuildConfiguration section */

/* Begin XCConfigurationList section */
		AA0000000000000000000005 /* Build configuration list for PBXNativeTarget "Nsgo" */ = {
			isa = XCConfigurationList;
			buildConfigurations = (
				AA000000000000000000000B /* Debug */,
				AA000000000000000000000C /* Release */,
			);
			defaultConfigurationIsVisible = 0;
			defaultConfigurationName = Release;
		};
		AA0000000000000000000008 /* Build configuration list for PBXProject "Nsgo" */ = {
			isa = XCConfigurationList;
			buildConfigurations = (
				AA0000000000000000000009 /* Debug */,
				AA000000000000000000000A /* Release */,
			);
			defaultConfigurationIsVisible = 0;
			defaultConfigurationName = Release;
		};
{{- range .Extensions}}
		{{.Prefix}}0000000000000000000016 /* Build configuration list for PBXNativeTarget "{{.Name}}" */ = {
			isa = XCConfigurationList;
			buildConfigurations = (
				{{.Prefix}}0000000000000000000017 /* Debug */,
				{{.Prefix}}0000000000000000000018 /* Release */,
			);
			defaultConfigurationIsVisible = 0;
			defaultConfigurationName = Release;
		};
{{- end}}
{{- if .Clip}}
		AA0000000000000000000026 /* Build configuration list for Clip */ = {
			isa = XCConfigurationList;
			buildConfigurations = (
				AA0000000000000000000027 /* Debug */,
				AA0000000000000000000028 /* Release */,
			);
			defaultConfigurationIsVisible = 0;
			defaultConfigurationName = Release;
		};
{{- end}}
/* End XCConfigurationList section */
	};
	rootObject = AA0000000000000000000007 /* Project object */;
}
`))

// pbxString quotes a value for an Xcode project.
func pbxString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\t", `\t`).Replace(s) + `"`
}
