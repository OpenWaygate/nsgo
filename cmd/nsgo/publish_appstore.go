// The App Store Connect version release and phased release workflows follow
// App-Store-Connect-CLI (https://github.com/rorkai/App-Store-Connect-CLI),
// Copyright (c) 2026 Rudrank Riyam, under the MIT License; see NOTICE.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type appStorePhasedReleaseState string

const (
	phasedReleaseInactive appStorePhasedReleaseState = "INACTIVE"
	phasedReleaseActive   appStorePhasedReleaseState = "ACTIVE"
	phasedReleasePaused   appStorePhasedReleaseState = "PAUSED"
	phasedReleaseComplete appStorePhasedReleaseState = "COMPLETE"
)

type appStorePhasedReleaseAction string

const (
	phasedActionStatus   appStorePhasedReleaseAction = "status"
	phasedActionEnable   appStorePhasedReleaseAction = "enable"
	phasedActionPause    appStorePhasedReleaseAction = "pause"
	phasedActionResume   appStorePhasedReleaseAction = "resume"
	phasedActionComplete appStorePhasedReleaseAction = "complete"
	phasedActionDisable  appStorePhasedReleaseAction = "disable"
)

// appStorePhasedReleaseSchedule maps Apple's 7-day phased release rollout day
// numbers (1–7) to the percentage of eligible users offered the update.
var appStorePhasedReleaseSchedule = [8]int{0, 1, 2, 5, 10, 20, 50, 100}

type appStoreVersion struct {
	ID              string
	Platform        string
	VersionString   string
	AppStoreState   string
	AppVersionState string
	ReleaseType     string
	Copyright       string
}

// state returns the resolved App Store version state, preferring the modern
// appVersionState over the legacy appStoreState.
func (v appStoreVersion) state() string {
	if s := strings.ToUpper(strings.TrimSpace(v.AppVersionState)); s != "" {
		return s
	}
	return strings.ToUpper(strings.TrimSpace(v.AppStoreState))
}

func (v appStoreVersion) displayState() string {
	if s := v.state(); s != "" {
		return s
	}
	return "unknown"
}

type appStorePhasedRelease struct {
	ID                 string
	State              appStorePhasedReleaseState
	StartDate          string
	TotalPauseDuration int
	CurrentDayNumber   int
}

func (p *appStorePhasedRelease) displayState() string {
	if p == nil || p.State == "" {
		return "unknown"
	}
	return string(p.State)
}

type appStoreTarget struct {
	AppID    string
	BundleID string
	Platform string // normalized ASC platform: IOS, MAC_OS, TV_OS, VISION_OS
	Version  string
}

type appStoreReleaseOptions struct {
	appID    string
	bundleID string
	platform string
	version  string
	listings string
	client   *appStoreClient
}

type appStoreVersionStatus struct {
	Version          appStoreVersion
	VersionState     string
	PhasedRelease    *appStorePhasedRelease
	PhasedPercent    int
	HasPhasedPercent bool
	ReleaseRequestID string
	Reconciled       bool
}

type ascVersionResource struct {
	Type       string `json:"type"`
	ID         string `json:"id"`
	Attributes struct {
		Platform        string `json:"platform"`
		VersionString   string `json:"versionString"`
		AppStoreState   string `json:"appStoreState"`
		AppVersionState string `json:"appVersionState"`
		ReleaseType     string `json:"releaseType"`
		Copyright       string `json:"copyright"`
	} `json:"attributes"`
}

func (r ascVersionResource) toVersion(fallbackPlatform, fallbackVersion string) appStoreVersion {
	platform := strings.ToUpper(strings.TrimSpace(r.Attributes.Platform))
	if platform == "" {
		platform = fallbackPlatform
	}
	version := strings.TrimSpace(r.Attributes.VersionString)
	if version == "" {
		version = fallbackVersion
	}
	return appStoreVersion{
		ID:              r.ID,
		Platform:        platform,
		VersionString:   version,
		AppStoreState:   strings.ToUpper(strings.TrimSpace(r.Attributes.AppStoreState)),
		AppVersionState: strings.ToUpper(strings.TrimSpace(r.Attributes.AppVersionState)),
		ReleaseType:     strings.ToUpper(strings.TrimSpace(r.Attributes.ReleaseType)),
		Copyright:       strings.TrimSpace(r.Attributes.Copyright),
	}
}

type ascVersionListResponse struct {
	Data []ascVersionResource `json:"data"`
}

type ascVersionSingleResponse struct {
	Data ascVersionResource `json:"data"`
}

type ascPhasedReleaseResource struct {
	Type       string `json:"type"`
	ID         string `json:"id"`
	Attributes struct {
		PhasedReleaseState string `json:"phasedReleaseState"`
		StartDate          string `json:"startDate"`
		TotalPauseDuration int    `json:"totalPauseDuration"`
		CurrentDayNumber   int    `json:"currentDayNumber"`
	} `json:"attributes"`
}

func (r *ascPhasedReleaseResource) toPhasedRelease() *appStorePhasedRelease {
	if r == nil {
		return nil
	}
	return &appStorePhasedRelease{
		ID:                 r.ID,
		State:              appStorePhasedReleaseState(strings.ToUpper(strings.TrimSpace(r.Attributes.PhasedReleaseState))),
		StartDate:          strings.TrimSpace(r.Attributes.StartDate),
		TotalPauseDuration: r.Attributes.TotalPauseDuration,
		CurrentDayNumber:   r.Attributes.CurrentDayNumber,
	}
}

type ascPhasedReleaseResponse struct {
	Data *ascPhasedReleaseResource `json:"data"`
}

// isLiveAppStoreVersionState reports whether a resolved version state means
// the version is live on the App Store.
func isLiveAppStoreVersionState(state string) bool {
	switch strings.ToUpper(strings.TrimSpace(state)) {
	case "READY_FOR_DISTRIBUTION", "READY_FOR_SALE":
		return true
	default:
		return false
	}
}

// isReleasedAppStoreVersionState reports whether a resolved version state means
// the app has been approved/released on the App Store at least once for this
// platform (so subsequent versions are updates and accept whatsNew).
func isReleasedAppStoreVersionState(state string) bool {
	switch strings.ToUpper(strings.TrimSpace(state)) {
	case "READY_FOR_SALE",
		"READY_FOR_DISTRIBUTION",
		"REPLACED_WITH_NEW_VERSION",
		"DEVELOPER_REMOVED_FROM_SALE",
		"REMOVED_FROM_SALE",
		"PENDING_DEVELOPER_RELEASE",
		"PENDING_APPLE_RELEASE",
		"PROCESSING_FOR_APP_STORE",
		"PROCESSING_FOR_DISTRIBUTION":
		return true
	default:
		return false
	}
}

// isAcceptedAppStoreReleaseState reports whether a version has moved past
// PENDING_DEVELOPER_RELEASE into distribution.
func isAcceptedAppStoreReleaseState(state string) bool {
	switch strings.ToUpper(strings.TrimSpace(state)) {
	case "PROCESSING_FOR_DISTRIBUTION", "READY_FOR_DISTRIBUTION",
		"PROCESSING_FOR_APP_STORE", "READY_FOR_SALE":
		return true
	default:
		return false
	}
}

// canConfigureAppStorePhasedRelease reports whether App Store Connect allows
// enabling or disabling phased release for a version in state.
func canConfigureAppStorePhasedRelease(state string) bool {
	switch strings.ToUpper(strings.TrimSpace(state)) {
	case "PREPARE_FOR_SUBMISSION",
		"WAITING_FOR_EXPORT_COMPLIANCE",
		"WAITING_FOR_REVIEW",
		"IN_REVIEW",
		"PENDING_CONTRACT",
		"PENDING_APPLE_RELEASE",
		"PENDING_DEVELOPER_RELEASE",
		"DEVELOPER_REJECTED",
		"REJECTED",
		"METADATA_REJECTED",
		"INVALID_BINARY",
		"ACCEPTED":
		return true
	default:
		return false
	}
}

// phasedReleasePercent returns the App Store rollout percentage for a phased
// release state and 1-based rollout day.
func phasedReleasePercent(state appStorePhasedReleaseState, day int) (int, bool) {
	switch state {
	case phasedReleaseComplete:
		return 100, true
	case phasedReleaseInactive:
		return 0, true
	case phasedReleaseActive, phasedReleasePaused:
		if day >= 1 && day < len(appStorePhasedReleaseSchedule) {
			return appStorePhasedReleaseSchedule[day], true
		}
		if day == 0 {
			return 0, true
		}
		return 0, false
	default:
		return 0, false
	}
}

func formatPhasedReleaseSummary(pr *appStorePhasedRelease) string {
	if pr == nil {
		return "phased release disabled"
	}
	state := pr.State
	if state == "" {
		state = "unknown"
	}
	pct, hasPct := phasedReleasePercent(pr.State, pr.CurrentDayNumber)
	switch {
	case pr.CurrentDayNumber >= 1 && pr.CurrentDayNumber <= 7 && hasPct:
		return fmt.Sprintf("phased release %s (day %d/7, %d%%)", state, pr.CurrentDayNumber, pct)
	case pr.CurrentDayNumber >= 1 && pr.CurrentDayNumber <= 7:
		return fmt.Sprintf("phased release %s (day %d/7)", state, pr.CurrentDayNumber)
	case hasPct:
		return fmt.Sprintf("phased release %s (%d%%)", state, pct)
	default:
		return fmt.Sprintf("phased release %s", state)
	}
}

func publishAppStore(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("publish appstore: choose release or phased-release <status|enable|pause|resume|complete|disable>")
	}
	switch args[0] {
	case "-h", "--help", "help":
		fmt.Fprintln(os.Stderr, `usage:
  nsgo publish appstore release [-platform P] [-version V] [-bundle-id ID] [-app-id ID] [-listings DIR] [dir]
  nsgo publish appstore phased-release status|enable|pause|resume|complete|disable [-platform P] [-version V] [-bundle-id ID] [-app-id ID] [-listings DIR] [dir]`)
		return nil
	case "release":
		return publishAppStoreReleaseCmd(ctx, args[1:], nil)
	case "phased-release":
		return publishAppStorePhasedReleaseCmd(ctx, args[1:], nil)
	default:
		return fmt.Errorf("publish appstore: unknown subcommand %q; use release or phased-release", args[0])
	}
}

func bindAppStoreReleaseFlags(fs *flag.FlagSet, o *appStoreReleaseOptions) {
	fs.StringVar(&o.platform, "platform", "", "the App Store Connect `platform`: ios, macos, tvos or visionos (default: listing.yaml's app_store.platform, else ios)")
	fs.StringVar(&o.version, "version", "", "the App Store Connect app `version` string (default: listing.yaml's app_store.version, else nsgo.yaml's version)")
	fs.StringVar(&o.bundleID, "bundle-id", "", "the App Store Connect `bundle ID` (default: listing.yaml's app_store.bundle_id, else nsgo.yaml's id)")
	fs.StringVar(&o.appID, "app-id", "", "the App Store Connect numeric `app ID` (default: listing.yaml's app_store.app_id)")
	fs.StringVar(&o.listings, "listings", "", "the store listings `directory` holding listing.yaml (default: nsgo.yaml's store.dir, else store)")
}

func publishAppStoreReleaseCmd(ctx context.Context, args []string, client *appStoreClient) error {
	fs := flag.NewFlagSet("publish appstore release", flag.ContinueOnError)
	var o appStoreReleaseOptions
	o.client = client
	bindAppStoreReleaseFlags(fs, &o)
	if err := parseCommand(fs, args, 1); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	target, err := resolveAppStoreTarget(o, fs.Arg(0))
	if err != nil {
		return err
	}
	if o.client == nil {
		o.client, err = newAppStoreClientFromEnv()
		if err != nil {
			return err
		}
	}
	status, err := releaseAppStoreVersion(ctx, o.client, target)
	if err != nil {
		return err
	}
	if status.Reconciled {
		note("App Store Connect returned an error, but version %s (%s) is now %s, so the release was accepted", status.Version.VersionString, status.Version.Platform, status.VersionState)
	}
	done("released App Store version %s (%s): %s", status.Version.VersionString, status.Version.Platform, status.VersionState)
	return nil
}

func publishAppStorePhasedReleaseCmd(ctx context.Context, args []string, client *appStoreClient) error {
	if len(args) == 0 {
		return errors.New("publish appstore phased-release: choose status, enable, pause, resume, complete or disable")
	}
	switch args[0] {
	case "-h", "--help", "help":
		fmt.Fprintln(os.Stderr, `usage:
  nsgo publish appstore phased-release status|enable|pause|resume|complete|disable [-platform P] [-version V] [-bundle-id ID] [-app-id ID] [-listings DIR] [dir]`)
		return nil
	}
	action, err := parsePhasedReleaseAction(args[0])
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("publish appstore phased-release "+string(action), flag.ContinueOnError)
	var o appStoreReleaseOptions
	o.client = client
	bindAppStoreReleaseFlags(fs, &o)
	if err := parseCommand(fs, args[1:], 1); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	target, err := resolveAppStoreTarget(o, fs.Arg(0))
	if err != nil {
		return err
	}
	if o.client == nil {
		o.client, err = newAppStoreClientFromEnv()
		if err != nil {
			return err
		}
	}
	status, err := runAppStorePhasedRelease(ctx, o.client, target, action)
	if err != nil {
		return err
	}
	summary := formatPhasedReleaseSummary(status.PhasedRelease)
	switch action {
	case phasedActionStatus:
		done("App Store version %s (%s): %s; %s", status.Version.VersionString, status.Version.Platform, status.VersionState, summary)
	case phasedActionEnable:
		done("enabled App Store phased release for %s (%s): version %s; %s", status.Version.VersionString, status.Version.Platform, status.VersionState, summary)
	case phasedActionPause:
		done("paused App Store phased release for %s (%s): version %s; %s", status.Version.VersionString, status.Version.Platform, status.VersionState, summary)
	case phasedActionResume:
		done("resumed App Store phased release for %s (%s): version %s; %s", status.Version.VersionString, status.Version.Platform, status.VersionState, summary)
	case phasedActionComplete:
		done("completed App Store phased release for %s (%s): version %s; %s", status.Version.VersionString, status.Version.Platform, status.VersionState, summary)
	case phasedActionDisable:
		done("disabled App Store phased release for %s (%s): version %s", status.Version.VersionString, status.Version.Platform, status.VersionState)
	}
	return nil
}

func parsePhasedReleaseAction(raw string) (appStorePhasedReleaseAction, error) {
	switch appStorePhasedReleaseAction(strings.ToLower(strings.TrimSpace(raw))) {
	case phasedActionStatus:
		return phasedActionStatus, nil
	case phasedActionEnable:
		return phasedActionEnable, nil
	case phasedActionPause:
		return phasedActionPause, nil
	case phasedActionResume:
		return phasedActionResume, nil
	case phasedActionComplete:
		return phasedActionComplete, nil
	case phasedActionDisable:
		return phasedActionDisable, nil
	default:
		return "", fmt.Errorf("publish appstore phased-release: unknown action %q; use status, enable, pause, resume, complete or disable", raw)
	}
}

// resolveAppStoreTarget resolves app_id/bundle_id, platform and version from
// explicit flags, optional store/listing.yaml and optional nsgo.yaml.
func resolveAppStoreTarget(o appStoreReleaseOptions, path string) (appStoreTarget, error) {
	var p *project
	baseDir := path
	if baseDir == "" {
		baseDir = "."
	}
	loaded, err := load(baseDir)
	if err == nil {
		p = loaded
	} else if !errors.Is(err, os.ErrNotExist) {
		return appStoreTarget{}, err
	}

	var manifest appStoreManifestConfig
	optionalListings := o.listings == "" && (p == nil || p.Store.Dir == "")
	listingsDir := resolveStoreListingsDir(o.listings, baseDir, p)
	manifestPath := filepath.Join(listingsDir, "listing.yaml")
	if data, err := os.ReadFile(manifestPath); err == nil {
		var m storeManifest
		if err := decodeStrictYAML(data, &m); err != nil {
			return appStoreTarget{}, fmt.Errorf("%s: %w", rel(manifestPath), err)
		}
		if m.Version != storeListingSchemaVersion {
			return appStoreTarget{}, fmt.Errorf("%s: version must be %d (got %d)", rel(manifestPath), storeListingSchemaVersion, m.Version)
		}
		manifest = m.AppStore
	} else if !optionalListings || !errors.Is(err, os.ErrNotExist) {
		return appStoreTarget{}, fmt.Errorf("store listings: %w", err)
	}

	appID := strings.TrimSpace(firstNonEmpty(o.appID, manifest.AppID))
	bundleID := strings.TrimSpace(manifest.BundleID)
	if bundleID == "" && p != nil {
		bundleID = strings.TrimSpace(p.ID)
	}
	bundleID = strings.TrimSpace(firstNonEmpty(o.bundleID, bundleID))

	rawPlatform := strings.TrimSpace(firstNonEmpty(o.platform, manifest.Platform, "ios"))
	platform, ok := normalizeAppStorePlatform(rawPlatform)
	if !ok {
		return appStoreTarget{}, fmt.Errorf("unsupported App Store platform %q; use ios, macos, tvos or visionos", rawPlatform)
	}

	version := strings.TrimSpace(manifest.Version)
	if version == "" && p != nil {
		version = strings.TrimSpace(p.Version)
	}
	version = strings.TrimSpace(firstNonEmpty(o.version, version))

	if appID == "" && bundleID == "" {
		return appStoreTarget{}, errors.New("App Store bundle ID or app ID is required (from nsgo.yaml, listing.yaml, -bundle-id or -app-id)")
	}
	if version == "" {
		return appStoreTarget{}, errors.New("App Store version is required (from nsgo.yaml, listing.yaml or -version)")
	}
	return appStoreTarget{
		AppID:    appID,
		BundleID: bundleID,
		Platform: platform,
		Version:  version,
	}, nil
}

func (c *appStoreClient) resolveAppID(ctx context.Context, appID, bundleID string) (string, error) {
	if id := strings.TrimSpace(appID); id != "" {
		return id, nil
	}
	var apps ascListResponse
	q := "/v1/apps?filter[bundleId]=" + url.QueryEscape(bundleID)
	if err := c.doJSON(ctx, http.MethodGet, q, nil, &apps); err != nil {
		return "", err
	}
	if len(apps.Data) == 0 || apps.Data[0].ID == "" {
		return "", fmt.Errorf("App Store Connect: no app found for bundle ID %q", bundleID)
	}
	return apps.Data[0].ID, nil
}

func (c *appStoreClient) lookupAppStoreVersion(ctx context.Context, appID, platform, version string) (*appStoreVersion, error) {
	q := fmt.Sprintf("/v1/apps/%s/appStoreVersions?filter[platform]=%s&filter[versionString]=%s",
		url.PathEscape(appID), url.QueryEscape(platform), url.QueryEscape(version))
	var resp ascVersionListResponse
	if err := c.doJSON(ctx, http.MethodGet, q, nil, &resp); err != nil {
		return nil, err
	}
	if len(resp.Data) == 0 {
		return nil, nil
	}
	return new(resp.Data[0].toVersion(platform, version)), nil
}

func (c *appStoreClient) findAppStoreVersion(ctx context.Context, target appStoreTarget) (appStoreVersion, error) {
	appID, err := c.resolveAppID(ctx, target.AppID, target.BundleID)
	if err != nil {
		return appStoreVersion{}, err
	}
	v, err := c.lookupAppStoreVersion(ctx, appID, target.Platform, target.Version)
	if err != nil {
		return appStoreVersion{}, err
	}
	if v == nil {
		return appStoreVersion{}, fmt.Errorf("App Store Connect: no %s version %s found", target.Platform, target.Version)
	}
	return *v, nil
}

func (c *appStoreClient) getAppStoreVersion(ctx context.Context, versionID, fallbackPlatform, fallbackVersion string) (appStoreVersion, error) {
	var resp ascVersionSingleResponse
	if err := c.doJSON(ctx, http.MethodGet, "/v1/appStoreVersions/"+url.PathEscape(versionID), nil, &resp); err != nil {
		return appStoreVersion{}, err
	}
	return resp.Data.toVersion(fallbackPlatform, fallbackVersion), nil
}

func (c *appStoreClient) getPhasedRelease(ctx context.Context, versionID string) (*appStorePhasedRelease, error) {
	var resp ascPhasedReleaseResponse
	err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/appStoreVersions/%s/appStoreVersionPhasedRelease", url.PathEscape(versionID)), nil, &resp)
	if err != nil {
		if ascErr, ok := errors.AsType[*appStoreError](err); ok && ascErr.StatusCode == http.StatusNotFound {
			return nil, nil
		}
		return nil, err
	}
	return resp.Data.toPhasedRelease(), nil
}

func (c *appStoreClient) createPhasedRelease(ctx context.Context, versionID string, state appStorePhasedReleaseState) (*appStorePhasedRelease, error) {
	if state == "" {
		state = phasedReleaseActive
	}
	body := map[string]any{
		"data": map[string]any{
			"type": "appStoreVersionPhasedReleases",
			"attributes": map[string]any{
				"phasedReleaseState": string(state),
			},
			"relationships": map[string]any{
				"appStoreVersion": map[string]any{
					"data": map[string]string{
						"type": "appStoreVersions",
						"id":   versionID,
					},
				},
			},
		},
	}
	var resp ascPhasedReleaseResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/appStoreVersionPhasedReleases", body, &resp); err != nil {
		return nil, err
	}
	pr := resp.Data.toPhasedRelease()
	if pr == nil {
		return &appStorePhasedRelease{State: state}, nil
	}
	return pr, nil
}

func (c *appStoreClient) updatePhasedRelease(ctx context.Context, phasedReleaseID string, state appStorePhasedReleaseState) (*appStorePhasedRelease, error) {
	body := map[string]any{
		"data": map[string]any{
			"type": "appStoreVersionPhasedReleases",
			"id":   phasedReleaseID,
			"attributes": map[string]any{
				"phasedReleaseState": string(state),
			},
		},
	}
	var resp ascPhasedReleaseResponse
	if err := c.doJSON(ctx, http.MethodPatch, "/v1/appStoreVersionPhasedReleases/"+url.PathEscape(phasedReleaseID), body, &resp); err != nil {
		return nil, err
	}
	pr := resp.Data.toPhasedRelease()
	if pr == nil {
		return &appStorePhasedRelease{ID: phasedReleaseID, State: state}, nil
	}
	return pr, nil
}

func (c *appStoreClient) deletePhasedRelease(ctx context.Context, phasedReleaseID string) error {
	return c.doJSON(ctx, http.MethodDelete, "/v1/appStoreVersionPhasedReleases/"+url.PathEscape(phasedReleaseID), nil, nil)
}

func (c *appStoreClient) createVersionReleaseRequest(ctx context.Context, versionID string) (string, error) {
	body := map[string]any{
		"data": map[string]any{
			"type": "appStoreVersionReleaseRequests",
			"relationships": map[string]any{
				"appStoreVersion": map[string]any{
					"data": map[string]string{
						"type": "appStoreVersions",
						"id":   versionID,
					},
				},
			},
		},
	}
	var resp ascSingleResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/appStoreVersionReleaseRequests", body, &resp); err != nil {
		return "", err
	}
	return resp.Data.ID, nil
}

// shouldReconcileAppStoreWrite reports whether a failed mutation might have
// been accepted by App Store Connect (5xx server error or transport failure)
// and should be checked via readback rather than blindly replayed.
func shouldReconcileAppStoreWrite(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if ascErr, ok := errors.AsType[*appStoreError](err); ok {
		return ascErr.StatusCode >= 500
	}
	return true
}

// releaseAppStoreVersion manually releases an approved version in
// PENDING_DEVELOPER_RELEASE via POST /v1/appStoreVersionReleaseRequests.
func releaseAppStoreVersion(ctx context.Context, client *appStoreClient, target appStoreTarget) (appStoreVersionStatus, error) {
	v, err := client.findAppStoreVersion(ctx, target)
	if err != nil {
		return appStoreVersionStatus{}, err
	}
	state := v.state()
	if state != "PENDING_DEVELOPER_RELEASE" {
		return appStoreVersionStatus{}, fmt.Errorf("cannot release App Store version %s (%s): version state is %s (must be PENDING_DEVELOPER_RELEASE)",
			v.VersionString, v.Platform, v.displayState())
	}
	reqID, err := client.createVersionReleaseRequest(ctx, v.ID)
	if err != nil {
		if shouldReconcileAppStoreWrite(ctx, err) {
			if current, readErr := client.getAppStoreVersion(ctx, v.ID, v.Platform, v.VersionString); readErr == nil && isAcceptedAppStoreReleaseState(current.state()) {
				return appStoreVersionStatus{
					Version:      current,
					VersionState: current.displayState(),
					Reconciled:   true,
				}, nil
			}
		}
		return appStoreVersionStatus{}, err
	}
	return appStoreVersionStatus{
		Version:          v,
		VersionState:     v.displayState(),
		ReleaseRequestID: reqID,
	}, nil
}

func makePhasedReleaseStatus(v appStoreVersion, pr *appStorePhasedRelease) appStoreVersionStatus {
	st := appStoreVersionStatus{
		Version:       v,
		VersionState:  v.displayState(),
		PhasedRelease: pr,
	}
	if pr != nil {
		st.PhasedPercent, st.HasPhasedPercent = phasedReleasePercent(pr.State, pr.CurrentDayNumber)
	}
	return st
}

// runAppStorePhasedRelease inspects or updates the phased release of target.
// Any action that App Store Connect would reject in the current version or
// phased release state fails before any write request is sent.
func runAppStorePhasedRelease(ctx context.Context, client *appStoreClient, target appStoreTarget, action appStorePhasedReleaseAction) (appStoreVersionStatus, error) {
	v, err := client.findAppStoreVersion(ctx, target)
	if err != nil {
		return appStoreVersionStatus{}, err
	}
	pr, err := client.getPhasedRelease(ctx, v.ID)
	if err != nil {
		return appStoreVersionStatus{}, err
	}

	vState := v.state()
	switch action {
	case phasedActionStatus:
		return makePhasedReleaseStatus(v, pr), nil

	case phasedActionEnable:
		if !canConfigureAppStorePhasedRelease(vState) {
			return appStoreVersionStatus{}, fmt.Errorf("cannot enable phased release for App Store version %s (%s): version state is %s",
				v.VersionString, v.Platform, v.displayState())
		}
		if pr != nil {
			return appStoreVersionStatus{}, fmt.Errorf("cannot enable phased release for App Store version %s (%s): phased release is already %s",
				v.VersionString, v.Platform, pr.displayState())
		}
		created, err := client.createPhasedRelease(ctx, v.ID, phasedReleaseInactive)
		if err != nil {
			return appStoreVersionStatus{}, err
		}
		return makePhasedReleaseStatus(v, created), nil

	case phasedActionDisable:
		if !canConfigureAppStorePhasedRelease(vState) {
			return appStoreVersionStatus{}, fmt.Errorf("cannot disable phased release for App Store version %s (%s): version state is %s",
				v.VersionString, v.Platform, v.displayState())
		}
		if pr == nil {
			return appStoreVersionStatus{}, fmt.Errorf("cannot disable phased release for App Store version %s (%s): phased release is not enabled (version state is %s)",
				v.VersionString, v.Platform, v.displayState())
		}
		if pr.State != phasedReleaseInactive && pr.State != phasedReleaseActive {
			return appStoreVersionStatus{}, fmt.Errorf("cannot disable phased release for App Store version %s (%s): phased release state is %s",
				v.VersionString, v.Platform, pr.displayState())
		}
		if err := client.deletePhasedRelease(ctx, pr.ID); err != nil {
			return appStoreVersionStatus{}, err
		}
		return makePhasedReleaseStatus(v, nil), nil

	case phasedActionPause:
		if err := validateLivePhasedReleaseUpdate(v, pr, action, phasedReleaseActive); err != nil {
			return appStoreVersionStatus{}, err
		}
		updated, err := client.updatePhasedRelease(ctx, pr.ID, phasedReleasePaused)
		if err != nil {
			return appStoreVersionStatus{}, err
		}
		return makePhasedReleaseStatus(v, updated), nil

	case phasedActionResume:
		if err := validateLivePhasedReleaseUpdate(v, pr, action, phasedReleasePaused); err != nil {
			return appStoreVersionStatus{}, err
		}
		updated, err := client.updatePhasedRelease(ctx, pr.ID, phasedReleaseActive)
		if err != nil {
			return appStoreVersionStatus{}, err
		}
		return makePhasedReleaseStatus(v, updated), nil

	case phasedActionComplete:
		if err := validateLivePhasedReleaseUpdate(v, pr, action, phasedReleaseActive, phasedReleasePaused); err != nil {
			return appStoreVersionStatus{}, err
		}
		updated, err := client.updatePhasedRelease(ctx, pr.ID, phasedReleaseComplete)
		if err != nil {
			return appStoreVersionStatus{}, err
		}
		return makePhasedReleaseStatus(v, updated), nil

	default:
		return appStoreVersionStatus{}, fmt.Errorf("unknown phased release action %q", action)
	}
}

func validateLivePhasedReleaseUpdate(v appStoreVersion, pr *appStorePhasedRelease, action appStorePhasedReleaseAction, allowed ...appStorePhasedReleaseState) error {
	if pr == nil {
		return fmt.Errorf("cannot %s phased release for App Store version %s (%s): phased release is not enabled (version state is %s)",
			action, v.VersionString, v.Platform, v.displayState())
	}
	if !isLiveAppStoreVersionState(v.state()) {
		return fmt.Errorf("cannot %s phased release for App Store version %s (%s): version state is %s, phased release state is %s (version must be READY_FOR_DISTRIBUTION or READY_FOR_SALE)",
			action, v.VersionString, v.Platform, v.displayState(), pr.displayState())
	}
	if slices.Contains(allowed, pr.State) {
		return nil
	}
	names := make([]string, len(allowed))
	for i, s := range allowed {
		names[i] = string(s)
	}
	return fmt.Errorf("cannot %s phased release for App Store version %s (%s): phased release state is %s (must be %s)",
		action, v.VersionString, v.Platform, pr.displayState(), strings.Join(names, " or "))
}

type phasedReleaseSyncOp int

const (
	phasedSyncNone phasedReleaseSyncOp = iota
	phasedSyncCreate
	phasedSyncDelete
)

// planAppStorePhasedReleaseSync checks whether declarative listing config
// (phased_release: true/false) can be applied to an existing version without
// failing on App Store Connect, and returns the write operation needed.
func planAppStorePhasedReleaseSync(v appStoreVersion, pr *appStorePhasedRelease, enable bool) (phasedReleaseSyncOp, error) {
	vState := v.state()
	if enable {
		if pr != nil {
			if pr.State == phasedReleaseInactive || pr.State == phasedReleaseActive {
				return phasedSyncNone, nil
			}
			return phasedSyncNone, fmt.Errorf("cannot enable phased release for App Store version %s (%s): phased release state is %s",
				v.VersionString, v.Platform, pr.displayState())
		}
		if !canConfigureAppStorePhasedRelease(vState) {
			return phasedSyncNone, fmt.Errorf("cannot enable phased release for App Store version %s (%s): version state is %s",
				v.VersionString, v.Platform, v.displayState())
		}
		return phasedSyncCreate, nil
	}
	if pr == nil {
		return phasedSyncNone, nil
	}
	if !canConfigureAppStorePhasedRelease(vState) {
		return phasedSyncNone, fmt.Errorf("cannot disable phased release for App Store version %s (%s): version state is %s",
			v.VersionString, v.Platform, v.displayState())
	}
	if pr.State != phasedReleaseInactive && pr.State != phasedReleaseActive {
		return phasedSyncNone, fmt.Errorf("cannot disable phased release for App Store version %s (%s): phased release state is %s",
			v.VersionString, v.Platform, pr.displayState())
	}
	return phasedSyncDelete, nil
}
