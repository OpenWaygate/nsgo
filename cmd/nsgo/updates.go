package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/yuin/goldmark"

	projectcfg "github.com/nsgo-dev/nsgo/project"
	"github.com/nsgo-dev/nsgo/updater/updatekey"
)

// nsgo.yaml's updates have the app update the way its platform and the
// channel it is handed out through do (package updater). On the direct
// channel, for each macOS, Windows, Linux and Android target it releases,
// nsgo build writes appcast-<target>.xml into the releases directory: an
// RSS feed in Sparkle's format whose one item is this version's
// installer, signed with the updates key. macOS packages carry
// Sparkle.framework and Windows ones WinSparkle.dll, which read that feed
// and install; Linux and Android read it themselves. iOS asks the App
// Store on the direct and store channels.

// The channels updates.channel names: the app's own downloads, which
// update themselves; a store, or a package manager, that updates them;
// Steam, which updates depot builds; and none, which checks nothing.
const (
	channelDirect = projectcfg.ChannelDirect
	channelStore  = projectcfg.ChannelStore
	channelSteam  = projectcfg.ChannelSteam
	channelNone   = projectcfg.ChannelNone
)

// keygen prints a key pair for updates on standard output and writes
// nothing: the public key for nsgo.yaml's updates.key, the secret one for
// the user to keep and set in NSGO_UPDATES_KEY.
func keygen() error {
	key, err := updatekey.Generate()
	if err != nil {
		return err
	}
	pub := key.Public().(ed25519.PublicKey)
	fmt.Printf("public: %s\nsecret: %s\n", updatekey.EncodePublic(pub), updatekey.EncodeSecret(key))
	done("made key %s: set updates.key to the public one, and keep the secret one out of the repository, in NSGO_UPDATES_KEY", updatekey.ID(pub))
	return nil
}

// readReleaseNotes renders -release-notes' Markdown, if any, into the HTML each appcast's item carries as its description, which Sparkle and WinSparkle show in their update dialogs and the other backends' updater shows as text.
func (p *project) readReleaseNotes() error {
	if p.updatesNotes == "" {
		return nil
	}
	data, err := os.ReadFile(p.updatesNotes)
	if err != nil {
		return fmt.Errorf("-release-notes: %w", err)
	}
	var b bytes.Buffer
	if err := goldmark.Convert(data, &b); err != nil {
		return fmt.Errorf("-release-notes: %w", err)
	}
	p.updatesNotesHTML = strings.TrimSpace(b.String())
	return nil
}

// resolveUpdatesRuntime decodes updates.key and resolves the GitHub repository
// fallback when updates.feed is unset. Keeping this in cmd/nsgo leaves
// project.Load free of Git and network calls.
func (p *project) resolveUpdatesRuntime(ctx context.Context) error {
	if p.Updates.Key == "" {
		return nil
	}
	key, err := updatekey.DecodePublic(p.Updates.Key)
	if err != nil {
		return fmt.Errorf("updates: key: %w; set it to the public key nsgo keygen prints", err)
	}
	p.updatesPublic = key
	if p.Updates.Feed == "" {
		p.updatesRepo = p.githubRepository(ctx)
	}
	return nil
}

// channel is the channel the builds are handed out through.
func (p *project) channel() string {
	return p.Config.Channel()
}

// updatesOn reports whether the app's release builds check for updates.
func (p *project) updatesOn() bool {
	channel := p.channel()
	return !p.devClient && (channel == channelDirect || channel == channelStore)
}

// updates reports whether the app's builds update themselves, on the
// direct channel: Sparkle and WinSparkle, and the appcasts.
func (p *project) updates() bool { return p.updatesOn() && p.channel() == channelDirect }

// updatesAutomatic reports whether the app checks on its own.
func (p *project) updatesAutomatic() bool { return p.Config.UpdatesAutomatic() }

// feedTarget reports whether target's releases have an appcast.
func feedTarget(target string) bool {
	for _, prefix := range []string{"macos_", "windows_", "linux_", "android_"} {
		if strings.HasPrefix(target, prefix) {
			return true
		}
	}
	return false
}

// appcastName is target's appcast's file name.
func appcastName(target string) string { return "appcast-" + target + ".xml" }

// releaseAppcastName is the file this release's appcast for target goes in: target's appcast, or on Windows, whose WinSparkle reads no sparkle:channel, the release channel's own beside it (updates.ChannelFeed).
func (p *project) releaseAppcastName(target string) string {
	if strings.HasPrefix(target, "windows_") && p.releaseChannel != "" {
		return "appcast-" + target + "-" + p.releaseChannel + ".xml"
	}
	return appcastName(target)
}

// releaseChannelName is what -release-channel may name: letters, digits, periods, hyphens and underscores, as it names a Windows appcast's file.
var releaseChannelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// checkRelease refuses a -release-channel or -phased-rollout an appcast cannot carry.
func (p *project) checkRelease() error {
	if p.releaseChannel != "" && !releaseChannelName.MatchString(p.releaseChannel) {
		return fmt.Errorf("-release-channel %q: use letters, digits, periods, hyphens and underscores", p.releaseChannel)
	}
	// GitHub's releases/latest/download/ names the latest release alone, so a channel's release published there would replace the default stream's appcasts, and one published as a prerelease would never be read.
	if p.releaseChannel != "" && p.Updates.Feed == "" {
		return fmt.Errorf("-release-channel %q: a channel needs a feed you maintain: set updates.feed", p.releaseChannel)
	}
	if p.phasedRollout < 0 || (p.phasedRollout > 0 && p.phasedRollout < time.Second) {
		return fmt.Errorf("-phased-rollout %v: give an interval of at least a second, such as 24h", p.phasedRollout)
	}
	return nil
}

// feedBase is the URL the release's files are under, "" when neither
// updates.feed nor a GitHub repository names one.
func (p *project) feedBase() string {
	if p.Updates.Feed != "" {
		return p.Updates.Feed
	}
	if p.updatesRepo != "" {
		return "https://github.com/" + p.updatesRepo + "/releases/latest/download/"
	}
	return ""
}

// appcastURL is target's appcast, which its builds read; "" for a target
// with none.
func (p *project) appcastURL(target string) string {
	if base := p.feedBase(); base != "" && feedTarget(target) {
		return base + appcastName(target)
	}
	return ""
}

// checkUpdateFeed refuses to build target's updating package without a
// channel nsgo knows, the key the direct one signs with, or a feed for it
// to read.
func (p *project) checkUpdateFeed(target string) error {
	if err := projectcfg.ValidateChannel(p.Updates.Channel); err != nil {
		return err
	}
	if err := p.checkRelease(); err != nil {
		return err
	}
	if p.updates() && p.updatesPublic == nil {
		return errors.New("updates: the direct channel signs its installers: set updates.key to the public key nsgo keygen prints")
	}
	if p.updates() && feedTarget(target) && p.feedBase() == "" {
		return errors.New("updates: no feed for the appcasts: set updates.feed, or release.github to the repository whose releases hold them")
	}
	return nil
}

// downloadURL is where a release file of this version is: under the feed,
// or in this version's GitHub release.
func (p *project) downloadURL(file string) string {
	if p.Updates.Feed != "" {
		return p.Updates.Feed + url.PathEscape(file)
	}
	return "https://github.com/" + p.updatesRepo + "/releases/download/" + url.PathEscape(p.tagPrefix()+p.Version) + "/" + url.PathEscape(file)
}

// releasePage is this version's GitHub release, "" with a feed of its own.
func (p *project) releasePage() string {
	if p.Updates.Feed != "" || p.updatesRepo == "" {
		return ""
	}
	return "https://github.com/" + p.updatesRepo + "/releases/tag/" + url.PathEscape(p.tagPrefix()+p.Version)
}

// envTarget names the target a go build's environment builds for.
func envTarget(env []string) string {
	goos, goarch := runtime.GOOS, runtime.GOARCH
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "GOOS="); ok {
			goos = v
		}
		if v, ok := strings.CutPrefix(e, "GOARCH="); ok {
			goarch = v
		}
	}
	if goos == "darwin" {
		goos = "macos"
	}
	return goos + "_" + goArchName(goarch)
}

// updateLdflags give nsgo.Run the updates of a build for env's target:
// on the direct channel its appcast and key, where the backend reads one
// rather than Sparkle, and whether it checks on its own.
func (p *project) updateLdflags(env []string) []string {
	if p.devClient {
		return nil
	}
	// The backend, which nsgo.Run runs the app with, reads them.
	const pkgPath = "github.com/nsgo-dev/nsgo/internal/backend"
	flags := []string{fmt.Sprintf("-X %s.updateChannel=%s", pkgPath, p.channel())}
	if !p.updatesOn() {
		return flags
	}
	if feed := p.appcastURL(envTarget(env)); feed != "" && p.updates() {
		flags = append(flags, fmt.Sprintf("-X '%s.updateFeed=%s'", pkgPath, feed),
			fmt.Sprintf("-X %s.updateKey=%s", pkgPath, updatekey.EncodePublic(p.updatesPublic)))
	}
	if p.updatesAutomatic() {
		flags = append(flags, fmt.Sprintf("-X %s.updateAutomatic=1", pkgPath))
	}
	if p.Updates.Interval != "" {
		flags = append(flags, fmt.Sprintf("-X %s.updateInterval=%d", pkgPath, int64(p.UpdatesInterval()/time.Second)))
	}
	return flags
}

// sparklePlist is what a macOS app's Info.plist tells Sparkle: its
// appcast, the key its downloads are signed with, whether it checks on
// its own and how often. A user's choice in Sparkle's settings wins.
func (p *project) sparklePlist(target string) string {
	if !p.updates() {
		return ""
	}
	automatic := "<false/>"
	if p.updatesAutomatic() {
		automatic = "<true/>"
	}
	downloads := "<false/>"
	if p.Updates.AutomaticDownloads {
		downloads = "<true/>"
	}
	plist := fmt.Sprintf("\t<key>SUAutomaticallyUpdate</key>%s\n\t<key>SUFeedURL</key><string>%s</string>\n\t<key>SUPublicEDKey</key><string>%s</string>\n\t<key>SUEnableAutomaticChecks</key>%s",
		downloads, xmlText(p.appcastURL(target)), updatekey.EncodePublic(p.updatesPublic), automatic)
	if p.Updates.Interval != "" {
		plist += fmt.Sprintf("\n\t<key>SUScheduledCheckInterval</key><integer>%d</integer>", int64(p.UpdatesInterval()/time.Second))
	}
	return plist
}

// The updaters nsgo bundles: Sparkle in macOS packages and WinSparkle in Windows ones, under their MIT licenses. Moving WinSparkle to another release means checking its translations against internal/platform/updates' WinSparkleLanguage.
var (
	sparkleRelease = pinned{
		name:     "Sparkle-2.10.1.tar.xz",
		url:      "https://github.com/sparkle-project/Sparkle/releases/download/2.10.1/Sparkle-2.10.1.tar.xz",
		sha256:   "1a856d2a9edb8e628de88121d7be04cf0e2167f8641650b78fca00b14244cf27",
		maxBytes: 64 << 20,
	}
	winSparkleRelease = pinned{
		name:     "WinSparkle-0.9.4.zip",
		url:      "https://github.com/vslavik/winsparkle/releases/download/v0.9.4/WinSparkle-0.9.4.zip",
		sha256:   "6037df37fc263bd1650a1c4949681a9d40ffe991d01f35892a406cb5d103c976",
		maxBytes: 64 << 20,
	}
)

// sparkleFramework returns Sparkle.framework, unpacked once from its
// release in the user's cache. Unpacking takes macOS's tar, as the
// framework's links and signatures must stay whole.
func sparkleFramework(ctx context.Context) (string, error) {
	downloadsDir, err := pinnedDownloadsDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(downloadsDir, "Sparkle-"+sparkleRelease.shortDigest())
	framework := filepath.Join(dir, "Sparkle.framework")
	required := filepath.Join("Sparkle.framework", "Sparkle")
	if isUnpackedCacheReady(dir, sparkleRelease.sha256, required) {
		return framework, nil
	}
	archive, err := sparkleRelease.fetch(ctx)
	if err != nil {
		return "", err
	}
	if err := ensureUnpackedDir(ctx, dir, sparkleRelease.sha256, required, "sparkle-unpack-*", func(tmp string) error {
		if err := run(ctx, "tar", "-xJf", archive, "-C", tmp, "./Sparkle.framework"); err != nil {
			return err
		}
		if fi, err := os.Stat(filepath.Join(tmp, required)); err != nil || !fi.Mode().IsRegular() {
			return fmt.Errorf("unpacked %s lacks %s", sparkleRelease.name, required)
		}
		return nil
	}); err != nil {
		return "", err
	}
	return framework, nil
}

// addSparkle puts Sparkle.framework into an updating macOS app's
// Frameworks, signed ad hoc until signMacApp signs it with the app's
// identity.
func addSparkle(ctx context.Context, p *project, app string) error {
	if !p.updates() {
		return nil
	}
	framework, err := sparkleFramework(ctx)
	if err != nil {
		return fmt.Errorf("updates: Sparkle: %w", err)
	}
	dst := filepath.Join(app, "Contents", "Frameworks", "Sparkle.framework")
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := run(ctx, "ditto", framework, dst); err != nil {
		return err
	}
	return signSparkle(ctx, app, func(path string) []string { return []string{"--force", "--sign", "-", path} })
}

// signSparkle signs the Sparkle.framework in app, if any, with args'
// codesign arguments for each path: its helpers inside out, then the
// framework, as Sparkle's documentation orders them, the downloader
// keeping its entitlements.
func signSparkle(ctx context.Context, app string, args func(path string) []string) error {
	framework := filepath.Join(app, "Contents", "Frameworks", "Sparkle.framework")
	if _, err := os.Stat(framework); err != nil {
		return nil
	}
	version, err := filepath.EvalSymlinks(filepath.Join(framework, "Versions", "Current"))
	if err != nil {
		return err
	}
	for _, part := range []string{"XPCServices/Installer.xpc", "XPCServices/Downloader.xpc", "Autoupdate", "Updater.app"} {
		path := filepath.Join(version, filepath.FromSlash(part))
		if _, err := os.Stat(path); err != nil {
			continue
		}
		a := args(path)
		if part == "XPCServices/Downloader.xpc" {
			a = append(a[:len(a)-1:len(a)-1], "--preserve-metadata=entitlements", path)
		}
		if err := run(ctx, "codesign", a...); err != nil {
			return err
		}
	}
	return run(ctx, "codesign", args(framework)...)
}

// addWinSparkle puts WinSparkle.dll for arch, Go's, beside an updating
// Windows app's executable, from its release in the user's cache.
func addWinSparkle(ctx context.Context, p *project, dir, arch string) error {
	if !p.updates() {
		return nil
	}
	archive, err := winSparkleRelease.fetch(ctx)
	if err != nil {
		return fmt.Errorf("updates: WinSparkle: %w", err)
	}
	name := strings.TrimSuffix(winSparkleRelease.name, ".zip") + "/" + map[string]string{"amd64": "x64", "arm64": "ARM64"}[arch] + "/Release/WinSparkle.dll"
	z, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer z.Close()
	f, err := z.Open(name)
	if err != nil {
		return fmt.Errorf("updates: %s holds no %s", winSparkleRelease.name, name)
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "WinSparkle.dll"), data, 0o644)
}

// updatesSecretKey is the secret key a release's installers are signed
// with, NSGO_UPDATES_KEY's; nil without one. One of another public key
// than updates.key is refused.
func (p *project) updatesSecretKey() (ed25519.PrivateKey, error) {
	text := os.Getenv("NSGO_UPDATES_KEY")
	if text == "" {
		return nil, nil
	}
	key, err := updatekey.DecodeSecret(text)
	if err != nil {
		return nil, fmt.Errorf("NSGO_UPDATES_KEY: %w", err)
	}
	if !key.Public().(ed25519.PublicKey).Equal(p.updatesPublic) {
		return nil, errors.New("NSGO_UPDATES_KEY: the secret key is not the one of updates.key")
	}
	return key, nil
}

// releaseInstaller moves target's installers, if any, into the releases
// directory with their checksums, and writes the appcast offering them.
func (p *project) releaseInstaller(target string, paths ...string) error {
	if err := p.releaseAssets(paths...); err != nil {
		return err
	}
	var released []string
	for _, path := range paths {
		// AppImage's delta control ships beside it, but is no installer.
		if path != "" && !strings.HasSuffix(path, ".AppImage.zsync") {
			released = append(released, filepath.Join(p.releaseDir(), filepath.Base(path)))
		}
	}
	if len(released) == 0 {
		return nil
	}
	return p.writeAppcast(target, released...)
}

// writeAppcast writes target's appcast into the releases directory, listing
// each installer in order. macOS and Windows install only a signed installer,
// so without the secret key their appcast is left out.
func (p *project) writeAppcast(target string, installers ...string) error {
	if !p.updates() || len(installers) == 0 || !feedTarget(target) {
		return nil
	}
	key, err := p.updatesSecretKey()
	if err != nil {
		return err
	}
	system, _, _ := strings.Cut(target, "_")
	if key == nil && (system == "macos" || system == "windows") {
		warn("no %s: sign the installers with updates.key's secret key, in NSGO_UPDATES_KEY", p.releaseAppcastName(target))
		return nil
	}
	name, err := p.displayName()
	if err != nil {
		return err
	}
	now := time.Now()
	items := make([]appcastItem, 0, len(installers))
	for _, installer := range installers {
		if installer == "" {
			continue
		}
		data, err := os.ReadFile(installer)
		if err != nil {
			return err
		}
		item := appcastItem{name: name, version: p.Version, build: p.BundleVersion(), page: p.releasePage(), notes: p.updatesNotesHTML,
			url: p.downloadURL(filepath.Base(installer)), os: system, length: len(data), sha256: fmt.Sprintf("%x", sha256.Sum256(data)), published: now,
			channel: p.releaseChannel, rollout: p.phasedRollout}
		if key != nil {
			item.signature = base64.StdEncoding.EncodeToString(ed25519.Sign(key, data))
		}
		if system == "windows" {
			// The installer quits the app, installs quietly and starts the new version (windowsinstaller/runtime_windows.go).
			item.arguments = "/S /RELAUNCH"
		}
		items = append(items, item)
	}
	if len(items) == 0 {
		return nil
	}
	path := filepath.Join(p.releaseDir(), p.releaseAppcastName(target))
	if err := writeFile(path, appcastFeed(name, items)); err != nil {
		return err
	}
	return p.releaseAssets(path)
}

// appcastItem is one release package an appcast lists.
type appcastItem struct {
	name, version, build string
	// page is the release's page, url its installer's download and os
	// Sparkle's name of its system.
	page, url, os string
	length        int
	sha256        string
	// signature is the installer's EdDSA signature, in base64; "" unsigned.
	signature string
	// arguments are what WinSparkle runs the installer with.
	arguments string
	// notes is the release's notes in HTML, "" without any.
	notes     string
	published time.Time
	// channel is the release channel it is offered on, "" for the default stream, and rollout its phased rollout's interval between groups, 0 for none.
	channel string
	rollout time.Duration
}

// appcastFeed writes the Sparkle RSS appcast listing items. Each item's
// versions are elements and the enclosure's attributes both, which Sparkle's
// older readers take.
func appcastFeed(title string, items []appcastItem) []byte {
	var b bytes.Buffer
	b.WriteString("<?xml version=\"1.0\" encoding=\"utf-8\"?>\n")
	b.WriteString("<rss version=\"2.0\" xmlns:sparkle=\"http://www.andymatuschak.org/xml-namespaces/sparkle\">\n  <channel>\n")
	fmt.Fprintf(&b, "    <title>%s</title>\n", xmlText(title))
	for _, it := range items {
		b.WriteString("    <item>\n")
		fmt.Fprintf(&b, "      <title>%s</title>\n", xmlText(it.name+" "+it.version))
		if it.page != "" {
			fmt.Fprintf(&b, "      <link>%s</link>\n", xmlText(it.page))
		}
		if it.notes != "" {
			// CDATA cannot hold its own end, so one in the notes ends a section and starts the next.
			fmt.Fprintf(&b, "      <description><![CDATA[%s]]></description>\n", strings.ReplaceAll(it.notes, "]]>", "]]]]><![CDATA[>"))
		}
		fmt.Fprintf(&b, "      <pubDate>%s</pubDate>\n", it.published.UTC().Format(time.RFC1123Z))
		fmt.Fprintf(&b, "      <sparkle:version>%s</sparkle:version>\n", xmlText(it.build))
		fmt.Fprintf(&b, "      <sparkle:shortVersionString>%s</sparkle:shortVersionString>\n", xmlText(it.version))
		if it.channel != "" {
			fmt.Fprintf(&b, "      <sparkle:channel>%s</sparkle:channel>\n", xmlText(it.channel))
		}
		if it.rollout > 0 {
			fmt.Fprintf(&b, "      <sparkle:phasedRolloutInterval>%d</sparkle:phasedRolloutInterval>\n", int64(it.rollout/time.Second))
		}
		fmt.Fprintf(&b, "      <enclosure url=\"%s\" length=\"%d\" type=\"application/octet-stream\" sparkle:os=\"%s\" sparkle:version=\"%s\" sparkle:shortVersionString=\"%s\" sparkle:sha256=\"%s\"",
			xmlText(it.url), it.length, xmlText(it.os), xmlText(it.build), xmlText(it.version), xmlText(it.sha256))
		if it.signature != "" {
			fmt.Fprintf(&b, " sparkle:edSignature=\"%s\"", it.signature)
		}
		if it.arguments != "" {
			fmt.Fprintf(&b, " sparkle:installerArguments=\"%s\"", xmlText(it.arguments))
		}
		b.WriteString("/>\n    </item>\n")
	}
	b.WriteString("  </channel>\n</rss>\n")
	return b.Bytes()
}
