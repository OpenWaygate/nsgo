package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/nsgo-dev/nsgo/cmd/nsgo/apk"
)

// signFlags are nsgo build's flags that replace nsgo.yaml's sign values.
type signFlags struct {
	identity, profile, watchProfile, widgetsProfile, shareProfile, clipProfile, quickLookProfile, quickLookThumbnailProfile, keyboardProfile, macOSProfile *override[string]
	installer                                                                                                                                              *override[string]
	keystore, alias, notarize                                                                                                                              *override[string]
	certificate, signCommand, timestamp                                                                                                                    *override[string]
}

func (f *signFlags) bind(fs *flag.FlagSet) {
	f.identity = stringFlag(fs, "sign", "the macOS and iOS codesign `identity` (default: nsgo.yaml's sign.identity, else ad hoc on macOS and the profile's in the keychain on iOS)")
	f.profile = stringFlag(fs, "profile", "the iOS, tvOS or watchOS provisioning `profile` (default: nsgo.yaml's sign.profile)")
	f.watchProfile = stringFlag(fs, "watch-profile", "the watchOS app's provisioning `profile` inside a watch-only IPA (default: nsgo.yaml's sign.watch_profile)")
	f.widgetsProfile = stringFlag(fs, "widgets-profile", "the iOS or Mac App Store widget extension's provisioning `profile` (default: nsgo.yaml's sign.widgets_profile)")
	f.shareProfile = stringFlag(fs, "share-profile", "the iOS share extension's provisioning `profile` (default: nsgo.yaml's sign.share_profile)")
	f.clipProfile = stringFlag(fs, "clip-profile", "the iOS App Clip's provisioning `profile` (default: nsgo.yaml's sign.clip_profile)")
	f.quickLookProfile = stringFlag(fs, "quicklook-profile", "the Mac App Store QuickLook extension's provisioning `profile` (default: nsgo.yaml's sign.quicklook_profile)")
	f.quickLookThumbnailProfile = stringFlag(fs, "quicklook-thumbnail-profile", "the Mac App Store QuickLook thumbnail extension's provisioning `profile` (default: nsgo.yaml's sign.quicklook_thumbnail_profile)")
	f.keyboardProfile = stringFlag(fs, "keyboard-profile", "the iOS keyboard extension's provisioning `profile` (default: nsgo.yaml's sign.keyboard_profile)")
	f.macOSProfile = stringFlag(fs, "macos-profile", "the Mac App Store provisioning `profile` (default: nsgo.yaml's sign.macos_profile)")
	f.installer = stringFlag(fs, "installer", "the Mac Installer Distribution `identity` (default: nsgo.yaml's sign.installer)")
	f.keystore = stringFlag(fs, "keystore", "the Android `keystore`, PKCS#12 or JKS; NSGO_KEYSTORE_PASSWORD and NSGO_KEY_PASSWORD give its passwords (default: nsgo.yaml's sign.keystore)")
	f.alias = stringFlag(fs, "key-alias", "the `alias` of the keystore's key (default: nsgo.yaml's sign.key_alias, else its only key)")
	f.notarize = stringFlag(fs, "notarize", "the notarytool keychain `profile` the macOS package is notarized with (default: nsgo.yaml's sign.notarize)")
	f.certificate = stringFlag(fs, "certificate", "the Windows code signing `certificate`, a .pfx; NSGO_CERTIFICATE_PASSWORD gives its password (default: nsgo.yaml's sign.certificate)")
	f.signCommand = stringFlag(fs, "sign-command", "the `command` that signs a Windows file in place of -certificate, %1 standing for its path (default: nsgo.yaml's sign.sign_command)")
	f.timestamp = stringFlag(fs, "timestamp-url", "the RFC 3161 `server` that timestamps Windows signatures (default: nsgo.yaml's sign.timestamp_url, else http://timestamp.digicert.com)")
}

func (f *signFlags) apply(p *project) {
	f.identity.replace(&p.Sign.Identity)
	if f.profile.set {
		p.Sign.Profile = p.resolve(f.profile.value)
	}
	if f.watchProfile.set {
		p.Sign.WatchProfile = p.resolve(f.watchProfile.value)
	}
	if f.widgetsProfile.set {
		p.Sign.WidgetsProfile = p.resolve(f.widgetsProfile.value)
	}
	if f.shareProfile.set {
		p.Sign.ShareProfile = p.resolve(f.shareProfile.value)
	}
	if f.clipProfile.set {
		p.Sign.ClipProfile = p.resolve(f.clipProfile.value)
	}
	if f.quickLookProfile.set {
		p.Sign.QuickLookProfile = p.resolve(f.quickLookProfile.value)
	}
	if f.quickLookThumbnailProfile.set {
		p.Sign.QuickLookThumbnailProfile = p.resolve(f.quickLookThumbnailProfile.value)
	}
	if f.keyboardProfile.set {
		p.Sign.KeyboardProfile = p.resolve(f.keyboardProfile.value)
	}
	if f.macOSProfile.set {
		p.Sign.MacOSProfile = p.resolve(f.macOSProfile.value)
	}
	f.installer.replace(&p.Sign.Installer)
	if f.keystore.set {
		p.Sign.Keystore = p.resolve(f.keystore.value)
	}
	if f.certificate.set {
		p.Sign.Certificate = p.resolve(f.certificate.value)
	}
	f.alias.replace(&p.Sign.KeyAlias)
	f.notarize.replace(&p.Sign.Notarize)
	f.signCommand.replace(&p.Sign.SignCommand)
	f.timestamp.replace(&p.Sign.TimestampURL)
}

// releaseKey is the key release APKs are signed with: the keystore's, or
// the project's debug key without one.
func releaseKey(ctx context.Context, p *project) (*apk.Key, error) {
	if p.Sign.Keystore == "" || !p.Release {
		if p.Release {
			detailIn(ctx, "signed with the debug key: set sign.keystore for store releases")
		}
		return debugKey(p)
	}
	data, err := os.ReadFile(p.Sign.Keystore)
	if err != nil {
		return nil, err
	}
	key, err := apk.ReadKeystore(data, os.Getenv("NSGO_KEYSTORE_PASSWORD"), p.Sign.KeyAlias, os.Getenv("NSGO_KEY_PASSWORD"))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", rel(p.Sign.Keystore), err)
	}
	return key, nil
}

// signMacApp signs a macOS package with sign.identity, its libraries,
// Sparkle, widgets and commands first so the app's signature seals them.
// macOS keeps the permissions it grants a program signed by an identity
// across builds, and loses them with each new ad hoc signature, which
// stays without an identity.
func signMacApp(ctx context.Context, p *project, app string) error {
	if p.Apple.SignInWithApple {
		warnIn(ctx, "Sign in with Apple is left out: macOS grants it only with a provisioning profile, which only store builds (sign.macos_profile) embed")
	}
	if p.Apple.AppAttest != "" {
		warnIn(ctx, "App Attest is left out: macOS grants it only with a provisioning profile, which only store builds (sign.macos_profile) embed")
	}
	if p.cloudEnabled() {
		warnIn(ctx, "iCloud is left out: macOS grants it only with a provisioning profile, which only store builds (sign.macos_profile) embed")
	}
	if p.Sign.Identity == "" {
		return nil
	}
	detailIn(ctx, "sign with %s", p.Sign.Identity)
	stage(ctx, "signing")
	libs, _ := filepath.Glob(filepath.Join(app, "Contents", "Frameworks", "*.dylib"))
	for _, lib := range libs {
		if err := run(ctx, "codesign", p.macSignArgs(lib)...); err != nil {
			return err
		}
	}
	if err := signSparkle(ctx, app, p.macSignArgs); err != nil {
		return err
	}
	if appex := macWidgetsAppex(app); len(p.Widgets) > 0 {
		if err := signMacWidgets(ctx, p, appex, p.Sign.Identity); err != nil {
			return err
		}
	}
	if err := signMacQuickLooks(ctx, p, app, p.Sign.Identity); err != nil {
		return err
	}
	if err := signMacKeyboard(ctx, p, app, p.Sign.Identity); err != nil {
		return err
	}
	if err := p.signMacCommands(ctx, app, p.macSignArgs); err != nil {
		return err
	}
	args := p.macSignArgs(app)
	if ents := p.macSignEntitlements(); len(ents) > 0 {
		path, err := writeEntitlements(ents)
		if err != nil {
			return err
		}
		defer os.Remove(path)
		args = append(args[:len(args)-1], "--entitlements", path, app)
	}
	return run(ctx, "codesign", args...)
}

// keychainAccessGroupsEntitlement is the entitlement that moves macOS secrets
// to the data protection keychain for the listed access groups.
const keychainAccessGroupsEntitlement = "keychain-access-groups"

// macSignEntitlements are the entitlements signMacApp signs a macOS app with:
// the hardened runtime's when notarizing, and keychain-access-groups from
// macos.entitlements when signed with an identity (such as a Developer ID), as
// a Mac App Store build claims it from macos.entitlements.
func (p *project) macSignEntitlements() map[string]any {
	ents := map[string]any{}
	if p.notarizing() {
		maps.Copy(ents, p.hardenedEntitlements())
	}
	if p.Sign.Identity != "" && p.Sign.Identity != "-" {
		if groups := keychainAccessGroups(p.MacOS.Entitlements[keychainAccessGroupsEntitlement]); len(groups) > 0 {
			ents[keychainAccessGroupsEntitlement] = groups
		}
	}
	return ents
}

// keychainAccessGroups normalizes macos.entitlements' keychain-access-groups
// into the []any of non-empty strings that encodePlist writes.
func keychainAccessGroups(v any) []any {
	var groups []any
	switch v := v.(type) {
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				groups = append(groups, s)
			}
		}
	case []string:
		for _, s := range v {
			if s != "" {
				groups = append(groups, s)
			}
		}
	}
	return groups
}

// hasAppleTeamPrefix reports whether s starts with a 10-character Apple Team ID
// followed by a dot, as in "ABCDE12345.dev.example.app".
func hasAppleTeamPrefix(s string) bool {
	if len(s) < 12 || s[10] != '.' {
		return false
	}
	for i := range 10 {
		c := s[i]
		if !(c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// resolvedKeychainAccessGroups expands declared apple.keychain_access_groups
// for bundleID using team ("$(AppIdentifierPrefix)" when team is empty, for
// Xcode's automatic signing). The bundle's own <team>.<bundleID> is placed
// first unless declared already lists it, so the default group matches Xcode.
func resolvedKeychainAccessGroups(declared []string, team, bundleID string) []any {
	prefix := "$(AppIdentifierPrefix)"
	if team != "" {
		prefix = team + "."
	}
	self := prefix + bundleID
	var out []any
	hasSelf := false
	add := func(g string) {
		if slices.Contains(out, any(g)) {
			return
		}
		if g == self || (team == "" && hasAppleTeamPrefix(g) && g[11:] == bundleID) {
			hasSelf = true
		}
		out = append(out, g)
	}
	for _, raw := range declared {
		switch {
		case strings.HasPrefix(raw, "$(AppIdentifierPrefix)"):
			add(prefix + strings.TrimPrefix(raw, "$(AppIdentifierPrefix)"))
		case hasAppleTeamPrefix(raw) || (team != "" && strings.HasPrefix(raw, team+".")):
			add(raw)
		default:
			add(prefix + raw)
		}
	}
	if !hasSelf {
		out = append([]any{self}, out...)
	}
	return out
}

// xcodeKeychainAccessGroups returns the keychain-access-groups entitlement
// Xcode expands with $(AppIdentifierPrefix) for bundleID.
func (p *project) xcodeKeychainAccessGroups(bundleID string) []any {
	return resolvedKeychainAccessGroups(p.Apple.KeychainAccessGroups, "", bundleID)
}

// simulatorKeychainAccessGroups returns the teamless keychain-access-groups
// list embedded in a simulator executable when apple.keychain_access_groups is
// declared.
func (p *project) simulatorKeychainAccessGroups(bundleID string) []any {
	out := []any{bundleID}
	for _, raw := range p.Apple.KeychainAccessGroups {
		s := strings.TrimPrefix(raw, "$(AppIdentifierPrefix)")
		if hasAppleTeamPrefix(s) {
			s = s[11:]
		}
		if s == "" || s == "*" || slices.Contains(out, any(s)) {
			continue
		}
		out = append(out, s)
	}
	return out
}

// keychainGroupAllowed reports whether a provisioning profile's
// keychain-access-groups entries permit group, honoring trailing '*' wildcards
// such as "TEAM.*".
func keychainGroupAllowed(group string, granted []any) bool {
	for _, item := range granted {
		allowed, ok := item.(string)
		if !ok || allowed == "" {
			continue
		}
		if allowed == group {
			return true
		}
		if prefix, wild := strings.CutSuffix(allowed, "*"); wild && strings.HasPrefix(group, prefix) {
			return true
		}
	}
	return false
}

// claimKeychainAccessGroups replaces any profile-copied keychain-access-groups
// in ents with the explicit list the app declares (defaulting to
// ["<TEAM>.<bundleID>"], matching Xcode) after checking that granted permits
// every entry.
func (p *project) claimKeychainAccessGroups(ents, granted map[string]any, bundleID, profile string) error {
	team := teamIDFromEntitlements(granted)
	if team == "" {
		team = teamIDFromEntitlements(ents)
	}
	want := resolvedKeychainAccessGroups(p.Apple.KeychainAccessGroups, team, bundleID)
	self := team + "." + bundleID
	if team == "" {
		if appID, _ := ents["application-identifier"].(string); appID != "" {
			self = appID
			want = []any{self}
		}
	}
	allowedRaw, hasAllowed := granted[keychainAccessGroupsEntitlement]
	allowed, _ := allowedRaw.([]any)
	for _, item := range want {
		g := item.(string)
		if hasAllowed {
			if !keychainGroupAllowed(g, allowed) {
				return fmt.Errorf("%s does not grant keychain access group %s", profile, g)
			}
		} else if g != self {
			return fmt.Errorf("%s does not grant keychain access group %s", profile, g)
		}
	}
	ents[keychainAccessGroupsEntitlement] = want
	return nil
}

// macSignArgs are codesign's arguments signing path with sign.identity:
// for notarization with the hardened runtime and a secure timestamp, which
// the notary service requires of every executable.
func (p *project) macSignArgs(path string) []string {
	args := []string{"--force", "--sign", p.Sign.Identity}
	if p.notarizing() && p.Sign.Identity != "-" {
		args = append(args, "--options", "runtime", "--timestamp")
	}
	return append(args, path)
}

// hardenedEntitlements are what the hardened runtime denies unless the app claims it, as the Info.plist entries apple.info gives ask for: the microphone, the camera, contacts, the calendars (whose entitlement reminders share), the photo library, location and Apple Events.
func (p *project) hardenedEntitlements() map[string]any {
	ents := map[string]any{}
	described := p.appleInfoDescribes
	if described("NSMicrophoneUsageDescription") {
		ents["com.apple.security.device.audio-input"] = true
	}
	if described("NSCameraUsageDescription") {
		ents["com.apple.security.device.camera"] = true
	}
	if described("NSContactsUsageDescription") {
		ents["com.apple.security.personal-information.addressbook"] = true
	}
	if described("NSCalendarsFullAccessUsageDescription", "NSCalendarsUsageDescription", "NSRemindersFullAccessUsageDescription", "NSRemindersUsageDescription") {
		ents["com.apple.security.personal-information.calendars"] = true
	}
	if described("NSPhotoLibraryUsageDescription") {
		ents["com.apple.security.personal-information.photos-library"] = true
	}
	if described("NSLocationUsageDescription", "NSLocationWhenInUseUsageDescription", "NSLocationAlwaysAndWhenInUseUsageDescription") {
		ents["com.apple.security.personal-information.location"] = true
	}
	if described("NSAppleEventsUsageDescription") {
		ents["com.apple.security.automation.apple-events"] = true
	}
	return ents
}

// signForStore signs an iOS or tvOS device build with the project's provisioning
// profile, which it embeds and takes the entitlements from. Without a
// profile the package stays unsigned, for the developer to sign.
func signForStore(ctx context.Context, p *project, sys *appleOS, app string) error {
	p = p.withCachedAppleProfiles(sys.target)
	if p.Sign.Profile == "" {
		detailIn(ctx, "unsigned: set sign.profile to install it on devices or upload it")
		return nil
	}
	data, err := os.ReadFile(p.Sign.Profile)
	if err != nil {
		return err
	}
	profile, err := readProfile(ctx, data)
	if err != nil {
		return fmt.Errorf("%s: %w", rel(p.Sign.Profile), err)
	}
	entitlements, ok := profile["Entitlements"].(map[string]any)
	if !ok {
		return fmt.Errorf("%s has no entitlements", rel(p.Sign.Profile))
	}
	appID, _ := entitlements["application-identifier"].(string)
	if !profileAllows(appID, p.ID) {
		return fmt.Errorf("the provisioning profile is for %s, not %s", appID, p.ID)
	}
	// Devices refuse an app signed with the wildcard itself, as Xcode
	// knows: a wildcard profile signs the app's own ID.
	entitlements["application-identifier"] = signedAppID(appID, p.ID)
	if sys == iOS {
		if err := p.checkIOSAppGroup(entitlements, "the provisioning profile"); err != nil {
			return err
		}
		if _, err := os.Stat(assetDownloaderAppex(app)); err == nil {
			groups, _ := entitlements["com.apple.security.application-groups"].([]any)
			if !slices.Contains(groups, any(p.appGroup())) {
				return fmt.Errorf("sign.profile does not grant %s, which the app shares with its Background Assets downloader", p.appGroup())
			}
		}
		if _, ok := entitlements["com.apple.developer.associated-appclip-app-identifiers"]; p.AppClip != nil && !ok {
			return fmt.Errorf("the provisioning profile does not tie %s to its App Clip: add the clip's target to the App ID's App Clip capability", p.ID)
		}
	}
	if err := p.claimSignInWithApple(entitlements, entitlements); err != nil {
		return err
	}
	if sys == iOS {
		if err := p.claimDeclaredAgeRange(entitlements, entitlements); err != nil {
			return err
		}
	} else {
		delete(entitlements, declaredAgeRangeEntitlement)
	}
	if err := p.claimAppAttest(entitlements, entitlements); err != nil {
		return err
	}
	if err := p.claimAppLinks(entitlements, entitlements); err != nil {
		return err
	}
	if err := p.claimCloudEntitlements(entitlements, entitlements, teamIDFromEntitlements(entitlements)); err != nil {
		return err
	}
	if err := p.claimKeychainAccessGroups(entitlements, entitlements, p.ID, "the provisioning profile"); err != nil {
		return err
	}
	identity := p.Sign.Identity
	if identity == "" {
		if identity, err = profileIdentity(ctx, profile); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(app, "embedded.mobileprovision"), data, 0o644); err != nil {
		return err
	}
	ents := filepath.Join(filepath.Dir(app), p.Name+".entitlements")
	if err := os.WriteFile(ents, encodePlist(entitlements), 0o644); err != nil {
		return err
	}
	defer os.Remove(ents)
	detailIn(ctx, "sign with %s", identity)
	stage(ctx, "signing")
	if err := signFrameworks(ctx, app, identity); err != nil {
		return err
	}
	if sys == iOS {
		if err := signIOSWidgets(ctx, p, app, identity); err != nil {
			return err
		}
		if err := signIOSShare(ctx, p, app, identity); err != nil {
			return err
		}
		if err := signIOSKeyboard(ctx, p, app, identity); err != nil {
			return err
		}
		if err := signIOSClip(ctx, p, app, identity); err != nil {
			return err
		}
	}
	if err := signIOSAssetDownloader(ctx, p, app, identity); err != nil {
		return err
	}
	return run(ctx, "codesign", "--force", "--sign", identity, "--entitlements", ents, "--generate-entitlement-der", app)
}

// signInWithAppleEntitlement is the entitlement Sign in with Apple needs, and its one value.
const signInWithAppleEntitlement = "com.apple.developer.applesignin"

// signInWithApple is the value an app signed for Sign in with Apple claims.
func signInWithApple() []any { return []any{"Default"} }

// claimSignInWithApple puts Sign in with Apple into ents when apple.sign_in_with_apple asks for it, which granted, a provisioning profile's entitlements, must grant, and takes it out otherwise, so a profile granting it claims it only for an app that asks.
func (p *project) claimSignInWithApple(ents, granted map[string]any) error {
	if !p.Apple.SignInWithApple {
		delete(ents, signInWithAppleEntitlement)
		return nil
	}
	if _, ok := granted[signInWithAppleEntitlement]; !ok {
		return fmt.Errorf("the provisioning profile does not grant Sign in with Apple, which apple.sign_in_with_apple needs: add the capability to the App ID %s and download the profile again", p.ID)
	}
	ents[signInWithAppleEntitlement] = signInWithApple()
	return nil
}

// appAttestEntitlement is the Apple App Attest environment entitlement.
const appAttestEntitlement = "com.apple.developer.devicecheck.appattest-environment"

// claimAppAttest puts App Attest's environment ("development" or "production")
// into ents when apple.app_attest asks for it and granted (a provisioning
// profile's entitlements) allows that environment, and removes it otherwise so
// a profile granting it claims it only for an app that asks.
func (p *project) claimAppAttest(ents, granted map[string]any) error {
	env := p.Apple.AppAttest
	if env == "" {
		delete(ents, appAttestEntitlement)
		return nil
	}
	allowed := false
	switch v := granted[appAttestEntitlement].(type) {
	case string:
		allowed = v == env || v == "*"
	case []any:
		allowed = slices.Contains(v, any(env)) || slices.Contains(v, any("*"))
	}
	if !allowed {
		return fmt.Errorf("the provisioning profile does not grant App Attest (%s=%s) for %s: enable App Attest on the App ID and download the profile again", appAttestEntitlement, env, p.ID)
	}
	ents[appAttestEntitlement] = env
	return nil
}

// readProfile decodes a provisioning profile: CMS-signed XML, which
// security verifies and opens. A plain plist reads as it is.
func readProfile(ctx context.Context, data []byte) (map[string]any, error) {
	if !bytes.HasPrefix(bytes.TrimSpace(data), []byte("<?xml")) {
		out, err := execute(ctx, processCommand{
			name: "security", args: []string{"cms", "-D"}, stdin: bytes.NewReader(data),
		})
		if err != nil {
			return nil, fmt.Errorf("security cms cannot read the provisioning profile: %w", err)
		}
		data = out
	}
	v, err := decodePlist(data)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("the provisioning profile is not a dictionary")
	}
	return m, nil
}

// profileIdentity finds the keychain's codesign identity for one of the
// profile's certificates, by its SHA-1.
func profileIdentity(ctx context.Context, profile map[string]any) (string, error) {
	return profileSharedIdentity(ctx, profile)
}

// profileSharedIdentity finds a keychain codesign identity whose certificate is
// listed in every profile given, by its SHA-1.
func profileSharedIdentity(ctx context.Context, profiles ...map[string]any) (string, error) {
	if len(profiles) == 0 {
		return "", errors.New("no provisioning profile to resolve a signing identity from")
	}
	want := profileCertSHA1s(profiles[0])
	for _, profile := range profiles[1:] {
		other := profileCertSHA1s(profile)
		var common []string
		for _, sha := range want {
			if slices.Contains(other, sha) {
				common = append(common, sha)
			}
		}
		want = common
	}
	if len(profiles) > 1 && len(want) == 0 {
		return "", errors.New("the provisioning profiles share no signing certificate: use profiles signed for the same certificate, or pass -sign")
	}
	out, err := output(ctx, "security", "find-identity", "-v", "-p", "codesigning")
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(out, "\n") {
		for _, sha := range want {
			if strings.Contains(line, sha) {
				return sha, nil
			}
		}
	}
	if len(profiles) > 1 {
		return "", errors.New("the keychain has no identity shared by the provisioning profiles' certificates: install the certificate, or pass -sign")
	}
	return "", errors.New("the keychain has no identity for the provisioning profile's certificates: install the certificate, or pass -sign")
}

func profileCertSHA1s(profile map[string]any) []string {
	certs, _ := profile["DeveloperCertificates"].([]any)
	var shas []string
	for _, c := range certs {
		if der, ok := c.([]byte); ok {
			sum := sha1.Sum(der)
			sha := strings.ToUpper(hex.EncodeToString(sum[:]))
			if !slices.Contains(shas, sha) {
				shas = append(shas, sha)
			}
		}
	}
	return shas
}

// profileAllows reports whether a profile's application-identifier
// (TEAMID.com.example.app, or a wildcard such as TEAMID.* or
// TEAMID.com.example.*) covers the bundle ID id.
func profileAllows(appID, id string) bool {
	_, pattern, ok := strings.Cut(appID, ".")
	if !ok {
		return false
	}
	if prefix, wild := strings.CutSuffix(pattern, "*"); wild {
		return strings.HasPrefix(id, prefix)
	}
	return pattern == id
}

// signedAppID is the application-identifier an app signed with a profile
// for appID carries: its team and the app's own ID.
func signedAppID(appID, id string) string {
	if team, pattern, ok := strings.Cut(appID, "."); ok && strings.HasSuffix(pattern, "*") {
		return team + "." + id
	}
	return appID
}

// decodePlist reads an XML property list into Go values: maps, slices,
// strings, bools, int64s, float64s and []byte for data.
func decodePlist(data []byte) (any, error) {
	d := xml.NewDecoder(bytes.NewReader(data))
	d.Strict = false
	var value func(start xml.StartElement) (any, error)
	text := func() (string, error) {
		var b strings.Builder
		for {
			t, err := d.Token()
			if err != nil {
				return "", err
			}
			switch t := t.(type) {
			case xml.CharData:
				b.Write(t)
			case xml.EndElement:
				return b.String(), nil
			}
		}
	}
	next := func() (xml.StartElement, bool, error) {
		for {
			t, err := d.Token()
			if err != nil {
				return xml.StartElement{}, false, err
			}
			switch t := t.(type) {
			case xml.StartElement:
				return t, true, nil
			case xml.EndElement:
				return xml.StartElement{}, false, nil
			}
		}
	}
	value = func(start xml.StartElement) (any, error) {
		switch start.Name.Local {
		case "dict":
			m := map[string]any{}
			for {
				_, ok, err := next()
				if err != nil || !ok {
					return m, err
				}
				key, err := text()
				if err != nil {
					return nil, err
				}
				v, _, err := next()
				if err != nil {
					return nil, err
				}
				if m[key], err = value(v); err != nil {
					return nil, err
				}
			}
		case "array":
			var a []any
			for {
				e, ok, err := next()
				if err != nil || !ok {
					return a, err
				}
				v, err := value(e)
				if err != nil {
					return nil, err
				}
				a = append(a, v)
			}
		case "true", "false":
			_, err := text()
			return start.Name.Local == "true", err
		case "integer":
			s, err := text()
			if err != nil {
				return nil, err
			}
			return strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		case "real":
			s, err := text()
			if err != nil {
				return nil, err
			}
			return strconv.ParseFloat(strings.TrimSpace(s), 64)
		case "data":
			s, err := text()
			if err != nil {
				return nil, err
			}
			return base64.StdEncoding.DecodeString(strings.Join(strings.Fields(s), ""))
		default: // string, date
			return text()
		}
	}
	for {
		start, ok, err := next()
		if err != nil {
			if err == io.EOF {
				return nil, errors.New("an empty property list")
			}
			return nil, err
		}
		if ok && start.Name.Local != "plist" {
			return value(start)
		}
	}
}

// encodePlist writes v, as decodePlist reads it, as an XML property list.
func encodePlist(v any) []byte {
	var b bytes.Buffer
	b.WriteString(xml.Header + `<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n<plist version=\"1.0\">\n")
	esc := func(s string) string {
		var e bytes.Buffer
		xml.EscapeText(&e, []byte(s))
		return e.String()
	}
	var write func(v any, indent string)
	write = func(v any, indent string) {
		switch v := v.(type) {
		case map[string]any:
			keys := slices.Sorted(maps.Keys(v))
			b.WriteString(indent + "<dict>\n")
			for _, k := range keys {
				b.WriteString(indent + "\t<key>" + esc(k) + "</key>\n")
				write(v[k], indent+"\t")
			}
			b.WriteString(indent + "</dict>\n")
		case []any:
			b.WriteString(indent + "<array>\n")
			for _, e := range v {
				write(e, indent+"\t")
			}
			b.WriteString(indent + "</array>\n")
		case bool:
			if v {
				b.WriteString(indent + "<true/>\n")
			} else {
				b.WriteString(indent + "<false/>\n")
			}
		case int64:
			fmt.Fprintf(&b, "%s<integer>%d</integer>\n", indent, v)
		case float64:
			fmt.Fprintf(&b, "%s<real>%v</real>\n", indent, v)
		case []byte:
			fmt.Fprintf(&b, "%s<data>%s</data>\n", indent, base64.StdEncoding.EncodeToString(v))
		case string:
			b.WriteString(indent + "<string>" + esc(v) + "</string>\n")
		}
	}
	write(v, "")
	b.WriteString("</plist>\n")
	return b.Bytes()
}

// appleInfoDescribes reports whether apple.info gives any of keys a nonempty string, as a usage description is.
func (p *project) appleInfoDescribes(keys ...string) bool {
	for _, key := range keys {
		if s, _ := p.Apple.Info[key].(string); s != "" {
			return true
		}
	}
	return false
}
