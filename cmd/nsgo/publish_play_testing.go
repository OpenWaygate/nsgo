// Google Play testers, custom closed track creation, and Internal App Sharing
// workflows adapted from yasserstudio/gpc (MIT License, Copyright (c) 2026 GPC Contributors).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nsgo-dev/nsgo/cmd/nsgo/apk"
)

// playTrackTesters is the declared Google Groups tester configuration for a single track.
type playTrackTesters struct {
	declared bool
	groups   []string
}

type playBundleConfig struct {
	notes       []playReleaseNote
	testers     playTrackTesters
	listingsDir string
	dataSafety  string
}

type playBundleUploadResult struct {
	trackID        string
	trackCreated   bool
	testersApplied bool
	testersUpdated bool
	testerCount    int
}

type playTrackConfig struct {
	Track      string `json:"track"`
	Type       string `json:"type"`
	FormFactor string `json:"formFactor"`
}

type playTesters struct {
	// Keep GoogleGroups without omitempty so clearing a track's testers sends {"googleGroups":[]}.
	GoogleGroups []string `json:"googleGroups"`
}

type playInternalSharingArtifact struct {
	DownloadURL            string `json:"downloadUrl"`
	SHA256                 string `json:"sha256"`
	CertificateFingerprint string `json:"certificateFingerprint"`
}

type playInternalSharingResult struct {
	PackageName            string `json:"packageName"`
	VersionCode            int64  `json:"versionCode"`
	Bundle                 string `json:"bundle,omitempty"`
	DryRun                 bool   `json:"dryRun,omitempty"`
	DownloadURL            string `json:"downloadUrl,omitempty"`
	SHA256                 string `json:"sha256,omitempty"`
	CertificateFingerprint string `json:"certificateFingerprint,omitempty"`
}

func playTrackParts(track string) (prefix, base string, hasPrefix bool) {
	if p, b, ok := strings.Cut(track, ":"); ok {
		return p, b, true
	}
	return "", track, false
}

func isProductionTrack(track string) bool {
	_, base, _ := playTrackParts(track)
	return base == "production"
}

func isCustomClosedTrack(track string) bool {
	_, base, _ := playTrackParts(track)
	switch base {
	case "", "internal", "qa", "alpha", "beta", "production":
		return false
	default:
		return true
	}
}

func playTrackFormFactor(track string) (string, error) {
	prefix, base, hasPrefix := playTrackParts(track)
	if !hasPrefix {
		if base == "" {
			return "", fmt.Errorf("invalid Google Play track %q", track)
		}
		return "DEFAULT", nil
	}
	if base == "" {
		return "", fmt.Errorf("invalid Google Play track %q", track)
	}
	switch prefix {
	case "wear":
		return "WEAR", nil
	case "automotive":
		return "AUTOMOTIVE", nil
	case "android_xr":
		return "ANDROID_XR", nil
	case "google_play_games_pc":
		return "GOOGLE_PLAY_GAMES_PC", nil
	default:
		return "", fmt.Errorf("unsupported Google Play form factor prefix %q in track %q", prefix, track)
	}
}

func isValidGoogleGroupEmail(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, " \t\r\n") {
		return false
	}
	local, domain, ok := strings.Cut(raw, "@")
	if !ok || local == "" || domain == "" || strings.Contains(domain, "@") {
		return false
	}
	if !strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") || strings.Contains(domain, "..") {
		return false
	}
	return true
}

func validatePlayTesters(errs *[]string, prefix string, testers map[string][]string) {
	for _, track := range sortedMapKeys(testers) {
		if track == "" || strings.TrimSpace(track) != track || strings.ContainsAny(track, "/ \t\n\r") {
			*errs = append(*errs, fmt.Sprintf("%s: google_play.testers track %q contains invalid characters", prefix, track))
			continue
		}
		if _, err := playTrackFormFactor(track); err != nil {
			*errs = append(*errs, fmt.Sprintf("%s: google_play.testers[%s]: %v", prefix, track, err))
			continue
		}
		if isProductionTrack(track) {
			*errs = append(*errs, fmt.Sprintf("%s: google_play.testers[%s]: production tracks cannot have testers", prefix, track))
			continue
		}
		seen := map[string]bool{}
		for i, raw := range testers[track] {
			group := strings.TrimSpace(raw)
			if !isValidGoogleGroupEmail(group) {
				*errs = append(*errs, fmt.Sprintf("%s: google_play.testers[%s][%d]: %q must be a Google Group email address", prefix, track, i, raw))
				continue
			}
			key := strings.ToLower(group)
			if seen[key] {
				*errs = append(*errs, fmt.Sprintf("%s: google_play.testers[%s]: duplicate Google Group %q", prefix, track, group))
				continue
			}
			seen[key] = true
		}
	}
}

func normalizeGoogleGroups(groups []string) []string {
	if len(groups) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(groups))
	for _, g := range groups {
		g = strings.ToLower(strings.TrimSpace(g))
		if g != "" {
			out = append(out, g)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func openPlayBundle(path string) (resolved string, proj *project, identity apk.BundleIdentity, bundle *os.File, size int64, err error) {
	resolved, proj, err = playBundlePath(path)
	if err != nil {
		return "", nil, apk.BundleIdentity{}, nil, 0, err
	}
	bundle, err = os.Open(resolved)
	if err != nil {
		return "", nil, apk.BundleIdentity{}, nil, 0, fmt.Errorf("open the App Bundle from nsgo build -target android -channel store: %w", err)
	}
	info, err := bundle.Stat()
	if err != nil {
		bundle.Close()
		return "", nil, apk.BundleIdentity{}, nil, 0, err
	}
	if !info.Mode().IsRegular() {
		bundle.Close()
		return "", nil, apk.BundleIdentity{}, nil, 0, fmt.Errorf("expected an App Bundle file at %s", rel(resolved))
	}
	identity, err = apk.ReadBundleIdentity(bundle, info.Size())
	if err != nil {
		bundle.Close()
		return "", nil, apk.BundleIdentity{}, nil, 0, fmt.Errorf("read App Bundle %s: %w", rel(resolved), err)
	}
	if proj != nil && identity.Package != proj.ID {
		bundle.Close()
		return "", nil, apk.BundleIdentity{}, nil, 0, fmt.Errorf("App Bundle package %q differs from the project's ID %q", identity.Package, proj.ID)
	}
	return resolved, proj, identity, bundle, info.Size(), nil
}

func loadPlayBundleConfig(dir string, p *project, pkg, track string) (playBundleConfig, error) {
	if dir == "" && p == nil {
		return playBundleConfig{}, nil // An explicit AAB has no associated project or listings directory.
	}
	optional := dir == "" && p.Store.Dir == ""
	dir = resolveStoreListingsDir(dir, ".", p)
	listings, err := loadStoreListings(dir, p)
	if err != nil {
		if optional && errors.Is(err, os.ErrNotExist) {
			if pathErr, ok := errors.AsType[*os.PathError](err); ok && pathErr.Path == filepath.Join(dir, "listing.yaml") {
				return playBundleConfig{listingsDir: dir}, nil
			}
		}
		return playBundleConfig{}, err
	}
	if id := listings.Manifest.GooglePlay.PackageName; id != "" && id != pkg {
		return playBundleConfig{}, fmt.Errorf("Google Play listings package %q differs from the App Bundle package %q", id, pkg)
	}
	var errs []string
	validatePlayTesters(&errs, "listing.yaml", listings.Manifest.GooglePlay.Testers)
	notes := listings.playReleaseNotes()
	seen := make(map[string]bool, len(notes))
	for _, note := range notes {
		if !validGooglePlayLocales[note.Language] {
			return playBundleConfig{}, fmt.Errorf("unsupported Google Play release notes locale %q", note.Language)
		}
		if seen[note.Language] {
			return playBundleConfig{}, fmt.Errorf("duplicate Google Play release notes locale %q", note.Language)
		}
		seen[note.Language] = true
		validateOptionalLen(&errs, note.Language+"/listing.yaml", "google_play release_notes", note.Text, googlePlayReleaseNotesMax)
	}
	if len(errs) > 0 {
		return playBundleConfig{}, errors.New(strings.Join(errs, "\n"))
	}
	cfg := playBundleConfig{
		notes:       notes,
		listingsDir: listings.Dir,
		dataSafety:  listings.DataSafety,
	}
	if groups, ok := listings.Manifest.GooglePlay.Testers[track]; ok {
		cfg.testers = playTrackTesters{
			declared: true,
			groups:   normalizeGoogleGroups(groups),
		}
	}
	return cfg, nil
}

// ensureGooglePlayTrack reads track, creating a custom closed testing track
// when createClosed is true and Google Play reports the track does not exist.
func ensureGooglePlayTrack(ctx context.Context, c *googlePlayClient, editPath, track string, createClosed bool) (playTrack, bool, error) {
	current, err := readGooglePlayTrack(ctx, c, editPath, track)
	if err == nil {
		return current, false, nil
	}
	if !createClosed || !isCustomClosedTrack(track) {
		return playTrack{}, false, err
	}
	if response, ok := errors.AsType[*googlePlayError](err); !ok || response.StatusCode != http.StatusNotFound {
		return playTrack{}, false, err
	}
	created, err := c.createClosedTrack(ctx, editPath, track)
	if err != nil {
		return playTrack{}, false, err
	}
	return created, true, nil
}

func (c *googlePlayClient) createClosedTrack(ctx context.Context, editPath, track string) (playTrack, error) {
	formFactor, err := playTrackFormFactor(track)
	if err != nil {
		return playTrack{}, err
	}
	reqBody := playTrackConfig{
		Track:      track,
		Type:       "CLOSED_TESTING",
		FormFactor: formFactor,
	}
	var created playTrack
	if err := c.doJSON(ctx, http.MethodPost, editPath+"/tracks", reqBody, &created); err != nil {
		return playTrack{}, fmt.Errorf("create Google Play closed track %q: %w", track, err)
	}
	if created.ID == "" {
		created.ID = track
	}
	if created.ID != track {
		return playTrack{}, fmt.Errorf("Google Play created a different track %q", created.ID)
	}
	return created, nil
}

func (c *googlePlayClient) readTesters(ctx context.Context, editPath, track string) (playTesters, error) {
	var current playTesters
	err := c.doJSON(ctx, http.MethodGet, editPath+"/testers/"+url.PathEscape(track), nil, &current)
	if response, ok := errors.AsType[*googlePlayError](err); ok && response.StatusCode == http.StatusNotFound {
		return playTesters{GoogleGroups: []string{}}, nil
	}
	if err != nil {
		return playTesters{}, fmt.Errorf("read Google Play testers for track %q: %w", track, err)
	}
	return current, nil
}

func (c *googlePlayClient) writeTesters(ctx context.Context, editPath, track string, groups []string) error {
	if groups == nil {
		groups = []string{}
	}
	body := playTesters{GoogleGroups: groups}
	if err := c.doJSON(ctx, http.MethodPut, editPath+"/testers/"+url.PathEscape(track), body, nil); err != nil {
		return fmt.Errorf("update Google Play testers for track %q: %w", track, err)
	}
	return nil
}

// syncGooglePlayTesters updates a track's Google Groups only when they differ
// from the current remote list, making repeated runs idempotent.
func syncGooglePlayTesters(ctx context.Context, c *googlePlayClient, editPath, track string, desiredGroups []string) (bool, error) {
	current, err := c.readTesters(ctx, editPath, track)
	if err != nil {
		return false, err
	}
	desired := normalizeGoogleGroups(desiredGroups)
	remote := normalizeGoogleGroups(current.GoogleGroups)
	if slices.Equal(remote, desired) {
		return false, nil
	}
	if err := c.writeTesters(ctx, editPath, track, desired); err != nil {
		return false, err
	}
	return true, nil
}

// uploadInternalSharingBundle streams an App Bundle directly to Google Play
// Internal App Sharing without creating an edit or checking version codes.
func (c *googlePlayClient) uploadInternalSharingBundle(ctx context.Context, packageName string, bundle io.ReaderAt, size int64) (playInternalSharingArtifact, error) {
	path := fmt.Sprintf("/upload/androidpublisher/v3/applications/internalappsharing/%s/artifacts/bundle?uploadType=media", url.PathEscape(packageName))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.uploadBase()+path, io.NewSectionReader(bundle, 0, size))
	if err != nil {
		return playInternalSharingArtifact{}, err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Accept", "application/json")
	if auth, err := c.authorizationHeader(ctx); err != nil {
		return playInternalSharingArtifact{}, err
	} else if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return playInternalSharingArtifact{}, fmt.Errorf("Google Play Internal App Sharing upload: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return playInternalSharingArtifact{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return playInternalSharingArtifact{}, c.parseError(http.MethodPost, path, resp.StatusCode, raw)
	}
	var artifact playInternalSharingArtifact
	if err := json.Unmarshal(raw, &artifact); err != nil {
		return playInternalSharingArtifact{}, fmt.Errorf("Google Play Internal App Sharing upload: decode response: %w", err)
	}
	if strings.TrimSpace(artifact.DownloadURL) == "" {
		return playInternalSharingArtifact{}, errors.New("Google Play Internal App Sharing returned no download URL")
	}
	return artifact, nil
}

func publishPlayInternalSharing(ctx context.Context, o playPublishOptions, path string) error {
	resolved, _, identity, bundle, size, err := openPlayBundle(path)
	if err != nil {
		return err
	}
	defer bundle.Close()

	stdout := o.stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	if o.dryRun {
		if o.jsonOut {
			return writePlayJSON(stdout, playInternalSharingResult{
				PackageName: identity.Package,
				VersionCode: identity.VersionCode,
				Bundle:      rel(resolved),
				DryRun:      true,
			})
		}
		done("dry run: would upload %s version code %d to Google Play Internal App Sharing (%s)", identity.Package, identity.VersionCode, rel(resolved))
		return nil
	}

	client, err := playPublishClient(ctx, o.client)
	if err != nil {
		return err
	}
	artifact, err := client.uploadInternalSharingBundle(ctx, identity.Package, bundle, size)
	if err != nil {
		return err
	}
	if o.jsonOut {
		return writePlayJSON(stdout, playInternalSharingResult{
			PackageName:            identity.Package,
			VersionCode:            identity.VersionCode,
			DownloadURL:            artifact.DownloadURL,
			SHA256:                 artifact.SHA256,
			CertificateFingerprint: artifact.CertificateFingerprint,
		})
	}
	done("uploaded %s version code %d to Google Play Internal App Sharing", identity.Package, identity.VersionCode)
	note("download URL: %s", artifact.DownloadURL)
	if artifact.SHA256 != "" {
		detail("sha256: %s", artifact.SHA256)
	}
	_, err = fmt.Fprintln(stdout, artifact.DownloadURL)
	return err
}

func writePlayJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func reportPlayBundleDryRun(identity apk.BundleIdentity, path string, o playPublishOptions, cfg playBundleConfig) {
	rollout := ""
	switch {
	case o.fraction != nil:
		rollout = fmt.Sprintf(" (staged rollout at %g)", *o.fraction)
	case isProductionTrack(o.track):
		rollout = " (full rollout, 100%)"
	}
	done("dry run: would commit %s version code %d to Google Play track %s%s (%s)", identity.Package, identity.VersionCode, o.track, rollout, rel(path))
	if len(cfg.notes) > 0 {
		note("release notes: %d locale(s)", len(cfg.notes))
	}
	if cfg.testers.declared {
		if isCustomClosedTrack(o.track) {
			note("closed track %s: would create if absent", o.track)
		}
		if len(cfg.testers.groups) > 0 {
			note("testers (%s): %s", o.track, strings.Join(cfg.testers.groups, ", "))
		} else {
			note("testers (%s): none (would clear Google Groups)", o.track)
		}
	}
}

func reportPlayRolloutDryRun(pkg string, o playPublishOptions) {
	if o.fraction != nil {
		done("dry run: would %s Google Play rollout on track %s to %g for %s", o.action, o.track, *o.fraction, pkg)
		return
	}
	done("dry run: would %s Google Play rollout on track %s for %s", o.action, o.track, pkg)
}

func reportPlayTestingChanges(res playBundleUploadResult) {
	if res.trackCreated {
		note("created Google Play closed testing track %s", res.trackID)
	}
	if res.testersApplied {
		if res.testersUpdated {
			note("updated Google Play testers on track %s (%d Google Group(s))", res.trackID, res.testerCount)
		} else {
			note("Google Play testers on track %s already up to date (%d Google Group(s))", res.trackID, res.testerCount)
		}
	}
}
