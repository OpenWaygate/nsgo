// Read-only release status and wait polling for App Store Connect and Google Play.
//
// Status aggregation and -until condition semantics follow
// rorkai/App-Store-Connect-CLI (https://github.com/rorkai/App-Store-Connect-CLI),
// Copyright (c) 2026 Rudrank Riyam, MIT License, and Google Play track listing
// follows yasserstudio/gpc (https://github.com/yasserstudio/gpc),
// Copyright (c) 2026 GPC Contributors, MIT License (see NOTICE).
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	publishStatusSchemaVersion = 1
	defaultStatusPollInterval  = 30 * time.Second

	statusUntilProcessed       = "processed"
	statusUntilTestFlightReady = "testflight-ready"
	statusUntilApproved        = "approved"
	statusUntilReadyForSale    = "ready-for-sale"
	statusUntilCompleted       = "completed"
	statusUntilChange          = "change"
)

var validStatusUntilConditions = []string{
	statusUntilProcessed,
	statusUntilTestFlightReady,
	statusUntilApproved,
	statusUntilReadyForSale,
	statusUntilCompleted,
	statusUntilChange,
}

type publishStatusOptions struct {
	store    string
	platform string
	track    string
	watch    bool
	until    string
	interval time.Duration
	timeout  time.Duration
	jsonOut  bool

	// Injectable dependencies for tests.
	appStoreClient   *appStoreClient
	googlePlayClient *googlePlayClient
	now              func() time.Time
	after            func(time.Duration) <-chan time.Time
	log              func(format string, args ...any)
}

type publishStatusReport struct {
	Version  int                   `json:"version"`
	Stores   []string              `json:"stores"`
	AppStore *appStoreStatusReport `json:"appStore,omitempty"`
	Play     *playStatusReport     `json:"play,omitempty"`
	Wait     *publishStatusWait    `json:"wait,omitempty"`
}

type publishStatusWait struct {
	Until   string `json:"until"`
	Reached bool   `json:"reached"`
	Outcome string `json:"outcome"`
	State   string `json:"state,omitempty"`
	Polls   int    `json:"polls"`
}

type appStoreStatusReport struct {
	App           appStoreAppSummary           `json:"app"`
	LatestBuild   *appStoreBuildStatus         `json:"latestBuild,omitempty"`
	Builds        []appStoreBuildStatus        `json:"builds,omitempty"`
	TestFlight    *appStoreTestFlightStatus    `json:"testFlight,omitempty"`
	Version       *appStoreStatusVersion       `json:"version,omitempty"`
	Review        *appStoreReviewStatus        `json:"review,omitempty"`
	PhasedRelease *appStoreStatusPhasedRelease `json:"phasedRelease,omitempty"`
}

type appStoreAppSummary struct {
	ID       string `json:"id"`
	BundleID string `json:"bundleId"`
	Name     string `json:"name,omitempty"`
}

type appStoreBuildStatus struct {
	ID              string `json:"id"`
	Version         string `json:"version,omitempty"`
	BuildNumber     string `json:"buildNumber"`
	ProcessingState string `json:"processingState,omitempty"`
	Expired         *bool  `json:"expired,omitempty"`
	UploadedDate    string `json:"uploadedDate,omitempty"`
	Platform        string `json:"platform,omitempty"`
}

type appStoreTestFlightStatus struct {
	InternalBuildState       string `json:"internalBuildState,omitempty"`
	ExternalBuildState       string `json:"externalBuildState,omitempty"`
	LatestDistributedBuildID string `json:"latestDistributedBuildId,omitempty"`
	BetaReviewState          string `json:"betaReviewState,omitempty"`
	BetaReviewBuildID        string `json:"betaReviewBuildId,omitempty"`
	SubmittedDate            string `json:"submittedDate,omitempty"`
}

type appStoreStatusVersion struct {
	ID          string `json:"id"`
	Version     string `json:"version"`
	State       string `json:"state,omitempty"`
	Platform    string `json:"platform,omitempty"`
	ReleaseType string `json:"releaseType,omitempty"`
	CreatedDate string `json:"createdDate,omitempty"`
}

type appStoreReviewStatus struct {
	LatestSubmissionID string   `json:"latestSubmissionId,omitempty"`
	State              string   `json:"state,omitempty"`
	SubmittedDate      string   `json:"submittedDate,omitempty"`
	Platform           string   `json:"platform,omitempty"`
	InFlight           bool     `json:"inFlight"`
	BlockingIssues     []string `json:"blockingIssues,omitempty"`
}

type appStoreStatusPhasedRelease struct {
	Configured         bool   `json:"configured"`
	ID                 string `json:"id,omitempty"`
	State              string `json:"state,omitempty"`
	StartDate          string `json:"startDate,omitempty"`
	CurrentDayNumber   int    `json:"currentDayNumber,omitempty"`
	TotalPauseDuration int    `json:"totalPauseDuration,omitempty"`
}

type playStatusReport struct {
	PackageName string                  `json:"packageName"`
	Tracks      []playTrackStatusReport `json:"tracks"`
}

type playTrackStatusReport struct {
	Track    string              `json:"track"`
	Releases []playReleaseStatus `json:"releases"`
}

type playReleaseStatus struct {
	VersionCodes        []string `json:"versionCodes,omitempty"`
	Status              string   `json:"status"`
	Name                string   `json:"name,omitempty"`
	UserFraction        *float64 `json:"userFraction,omitempty"`
	ReleaseNotesLocales []string `json:"releaseNotesLocales,omitempty"`
	InAppUpdatePriority *int     `json:"inAppUpdatePriority,omitempty"`
}

type publishStatusIdentity struct {
	appStoreAppID string
	bundleID      string
	packageName   string
}

func publishStatus(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("publish status", flag.ExitOnError)
	var o publishStatusOptions
	fs.StringVar(&o.store, "store", "all", "stores to inspect: appstore, play or all")
	fs.StringVar(&o.platform, "platform", "", "filter App Store Connect by `platform`: ios, macos, tvos or visionos")
	fs.StringVar(&o.track, "track", "", "filter Google Play to one `track`")
	fs.BoolVar(&o.watch, "watch", false, "poll until -until is reached or status changes")
	fs.StringVar(&o.until, "until", "", "wait until a `condition` is reached (implies -watch): "+strings.Join(validStatusUntilConditions, ", "))
	fs.DurationVar(&o.interval, "interval", defaultStatusPollInterval, "polling interval for -watch")
	fs.DurationVar(&o.timeout, "timeout", 0, "maximum time to wait in -watch mode (0 = no limit)")
	fs.BoolVar(&o.jsonOut, "json", false, "write status as JSON to standard output")
	if err := parseCommand(fs, args, 1); err != nil {
		return err
	}
	if o.interval <= 0 {
		return errors.New("publish status: -interval must be positive")
	}
	return runPublishStatus(ctx, o, fs.Arg(0), os.Stdout)
}

func runPublishStatus(ctx context.Context, o publishStatusOptions, dir string, stdout io.Writer) error {
	stores, platform, until, err := validatePublishStatusOptions(o)
	if err != nil {
		return err
	}
	if o.interval == 0 {
		o.interval = defaultStatusPollInterval
	}
	watch := o.watch || until != ""

	identity, err := resolveStatusIdentity(dir)
	if err != nil {
		return err
	}
	wantAppStore := slices.Contains(stores, storeTargetAppStore)
	wantPlay := slices.Contains(stores, storeTargetPlay)
	if wantAppStore && identity.appStoreAppID == "" && identity.bundleID == "" {
		return errors.New("publish status: App Store Connect requires an app ID in nsgo.yaml or app_store.bundle_id in store/listing.yaml")
	}
	if wantPlay && identity.packageName == "" {
		return errors.New("publish status: Google Play requires an app ID in nsgo.yaml or google_play.package_name in store/listing.yaml")
	}

	var ascClient *appStoreClient
	if wantAppStore {
		ascClient = o.appStoreClient
		if ascClient == nil {
			ascClient, err = newAppStoreClientFromEnv()
			if err != nil {
				return err
			}
		}
	}
	var playClient *googlePlayClient
	if wantPlay {
		playClient = o.googlePlayClient
		if playClient == nil {
			playClient, err = newGooglePlayClientFromEnv(ctx)
			if err != nil {
				return err
			}
			if !o.jsonOut {
				if cred := playClient.credentialSummary(); cred != "" {
					note("Google Play auth: %s", cred)
				}
			}
		}
	}

	nowFn := o.now
	if nowFn == nil {
		nowFn = time.Now
	}
	afterFn := o.after
	if afterFn == nil {
		afterFn = time.After
	}
	logFn := o.log
	if logFn == nil {
		logFn = event
	}

	fetch := func(pollCtx context.Context) (*publishStatusReport, error) {
		report := &publishStatusReport{
			Version: publishStatusSchemaVersion,
			Stores:  stores,
		}
		if wantAppStore {
			st, err := fetchAppStoreStatus(pollCtx, ascClient, identity.appStoreAppID, identity.bundleID, platform)
			if err != nil {
				return nil, err
			}
			report.AppStore = st
		}
		if wantPlay {
			st, err := fetchGooglePlayStatus(pollCtx, playClient, identity.packageName, strings.TrimSpace(o.track))
			if err != nil {
				return nil, err
			}
			report.Play = st
		}
		return report, nil
	}

	if !watch {
		report, err := fetch(ctx)
		if err != nil {
			return err
		}
		return writePublishStatus(stdout, report, o.jsonOut, false, false)
	}

	var deadline time.Time
	hasDeadline := o.timeout > 0
	if hasDeadline {
		deadline = nowFn().Add(o.timeout)
	}

	var (
		polls        int
		initialKey   string
		previousKey  string
		lastReport   *publishStatusReport
		lastCheck    statusUntilCheck
		printedCount int
	)

	for {
		pollCtx := ctx
		var cancelPoll context.CancelFunc
		if hasDeadline && o.now == nil {
			rem := time.Until(deadline)
			if rem <= 0 {
				if until == "" {
					return nil
				}
				return finishStatusTimeout(stdout, lastReport, until, lastCheck, polls, o.jsonOut)
			}
			pollCtx, cancelPoll = context.WithTimeout(ctx, rem)
		}

		report, err := fetch(pollCtx)
		if cancelPoll != nil {
			cancelPoll()
		}
		if err != nil {
			if hasDeadline && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				if until == "" {
					return nil
				}
				return finishStatusTimeout(stdout, lastReport, until, lastCheck, polls, o.jsonOut)
			}
			return err
		}

		polls++
		lastReport = report
		snapKey, err := snapshotComparisonKey(report)
		if err != nil {
			return err
		}
		if polls == 1 {
			initialKey = snapKey
		}
		changedFromInitial := polls > 1 && snapKey != initialKey
		changedFromPrev := polls == 1 || snapKey != previousKey
		previousKey = snapKey

		if until != "" {
			check := evaluateStatusUntil(until, report, strings.TrimSpace(o.track), changedFromInitial)
			lastCheck = check
			if check.outcome != "" {
				report.Wait = &publishStatusWait{
					Until:   until,
					Reached: true,
					Outcome: check.outcome,
					State:   check.state,
					Polls:   polls,
				}
				if err := writePublishStatus(stdout, report, o.jsonOut, false, printedCount > 0); err != nil {
					return err
				}
				if check.positive {
					return nil
				}
				return formatUntilFailure(until, check)
			}
			if !o.jsonOut && changedFromPrev {
				if err := writePublishStatus(stdout, report, false, false, printedCount > 0); err != nil {
					return err
				}
				printedCount++
			}
			if check.state != "" {
				logFn("waiting for %s (state %s, poll %d)", until, check.state, polls)
			} else {
				logFn("waiting for %s (poll %d)", until, polls)
			}
		} else if changedFromPrev {
			if err := writePublishStatus(stdout, report, o.jsonOut, o.jsonOut, printedCount > 0); err != nil {
				return err
			}
			printedCount++
		}

		waitDur := o.interval
		if hasDeadline {
			rem := deadline.Sub(nowFn())
			if rem <= 0 {
				if until == "" {
					return nil
				}
				return finishStatusTimeout(stdout, lastReport, until, lastCheck, polls, o.jsonOut)
			}
			waitDur = min(waitDur, rem)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-afterFn(waitDur):
		}

		if hasDeadline && !nowFn().Before(deadline) {
			if until == "" {
				return nil
			}
			return finishStatusTimeout(stdout, lastReport, until, lastCheck, polls, o.jsonOut)
		}
	}
}

func validatePublishStatusOptions(o publishStatusOptions) (stores []string, platform, until string, err error) {
	stores, err = parseStatusStoreTargets(o.store)
	if err != nil {
		return nil, "", "", err
	}
	if strings.TrimSpace(o.platform) != "" {
		var ok bool
		platform, ok = normalizeAppStorePlatform(o.platform)
		if !ok {
			return nil, "", "", fmt.Errorf("publish status: unsupported -platform %q; use ios, macos, tvos or visionos", o.platform)
		}
	}
	if o.interval < 0 {
		return nil, "", "", errors.New("publish status: -interval must be positive")
	}
	if o.timeout < 0 {
		return nil, "", "", errors.New("publish status: -timeout must not be negative")
	}
	until = strings.ToLower(strings.TrimSpace(o.until))
	if until != "" {
		switch until {
		case statusUntilProcessed, statusUntilTestFlightReady, statusUntilApproved, statusUntilReadyForSale:
			if !slices.Contains(stores, storeTargetAppStore) {
				return nil, "", "", fmt.Errorf("publish status: -until %s requires the appstore store", until)
			}
		case statusUntilCompleted:
			if !slices.Contains(stores, storeTargetPlay) {
				return nil, "", "", fmt.Errorf("publish status: -until %s requires the play store", until)
			}
		case statusUntilChange:
		default:
			return nil, "", "", fmt.Errorf("publish status: unknown -until %q; use %s", o.until, strings.Join(validStatusUntilConditions, ", "))
		}
	}
	if o.track != "" && strings.ContainsAny(o.track, "/ \t\n\r") {
		return nil, "", "", fmt.Errorf("publish status: invalid -track %q", o.track)
	}
	return stores, platform, until, nil
}

func parseStatusStoreTargets(spec string) ([]string, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return []string{storeTargetAppStore, storeTargetPlay}, nil
	}
	seen := make(map[string]bool)
	var out []string
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for part := range strings.SplitSeq(spec, ",") {
		switch strings.ToLower(strings.TrimSpace(part)) {
		case "":
			continue
		case storeTargetAppStore:
			add(storeTargetAppStore)
		case storeTargetPlay:
			add(storeTargetPlay)
		case "all":
			add(storeTargetAppStore)
			add(storeTargetPlay)
		default:
			return nil, fmt.Errorf("publish status: unknown -store %q; use appstore, play or all", strings.TrimSpace(part))
		}
	}
	if len(out) == 0 {
		return []string{storeTargetAppStore, storeTargetPlay}, nil
	}
	return out, nil
}

func resolveStatusIdentity(dir string) (publishStatusIdentity, error) {
	baseDir := dir
	if baseDir == "" {
		baseDir = "."
	}
	var (
		p       *project
		loadErr error
		id      publishStatusIdentity
	)
	if loaded, err := load(baseDir); err == nil {
		p = loaded
		id.bundleID = strings.TrimSpace(p.ID)
		id.packageName = strings.TrimSpace(p.ID)
	} else if !errors.Is(err, os.ErrNotExist) {
		return publishStatusIdentity{}, err
	} else {
		loadErr = err
	}

	listingsDir := resolveStoreListingsDir("", baseDir, p)
	manifestPath := filepath.Join(listingsDir, "listing.yaml")
	data, err := os.ReadFile(manifestPath)
	if err == nil {
		var manifest storeManifest
		if err := decodeStrictYAML(data, &manifest); err != nil {
			return publishStatusIdentity{}, fmt.Errorf("%s: %w", rel(manifestPath), err)
		}
		if v := strings.TrimSpace(manifest.AppStore.AppID); v != "" {
			id.appStoreAppID = v
		}
		if v := strings.TrimSpace(manifest.AppStore.BundleID); v != "" {
			id.bundleID = v
		}
		if v := strings.TrimSpace(manifest.GooglePlay.PackageName); v != "" {
			id.packageName = v
		}
		return id, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return publishStatusIdentity{}, fmt.Errorf("%s: %w", rel(manifestPath), err)
	}
	if p == nil {
		return publishStatusIdentity{}, loadErr
	}
	return id, nil
}

type statusUntilCheck struct {
	outcome  string
	state    string
	positive bool
}

func evaluateStatusUntil(until string, report *publishStatusReport, trackFilter string, changed bool) statusUntilCheck {
	switch until {
	case statusUntilChange:
		if changed {
			return statusUntilCheck{outcome: "changed", positive: true}
		}
		return statusUntilCheck{}
	case statusUntilProcessed:
		state := ""
		if report.AppStore != nil && report.AppStore.LatestBuild != nil {
			state = strings.ToUpper(strings.TrimSpace(report.AppStore.LatestBuild.ProcessingState))
		}
		switch state {
		case "VALID":
			return statusUntilCheck{outcome: statusUntilProcessed, state: state, positive: true}
		case "FAILED", "INVALID":
			return statusUntilCheck{outcome: "failed", state: state}
		}
		return statusUntilCheck{state: state}
	case statusUntilTestFlightReady:
		if report.AppStore != nil && report.AppStore.LatestBuild != nil {
			buildState := strings.ToUpper(strings.TrimSpace(report.AppStore.LatestBuild.ProcessingState))
			if buildState == "FAILED" || buildState == "INVALID" {
				return statusUntilCheck{outcome: "failed", state: buildState}
			}
		}
		state := ""
		if report.AppStore != nil && report.AppStore.TestFlight != nil {
			state = strings.ToUpper(strings.TrimSpace(report.AppStore.TestFlight.InternalBuildState))
		}
		switch state {
		case "READY_FOR_BETA_TESTING", "IN_BETA_TESTING":
			return statusUntilCheck{outcome: statusUntilTestFlightReady, state: state, positive: true}
		case "PROCESSING_EXCEPTION", "MISSING_EXPORT_COMPLIANCE", "EXPIRED":
			return statusUntilCheck{outcome: "blocked", state: state}
		}
		return statusUntilCheck{state: state}
	case statusUntilApproved, statusUntilReadyForSale:
		state := ""
		if report.AppStore != nil && report.AppStore.Version != nil {
			state = strings.ToUpper(strings.TrimSpace(report.AppStore.Version.State))
		}
		switch {
		case until == statusUntilReadyForSale && isLiveAppStoreState(state):
			return statusUntilCheck{outcome: statusUntilReadyForSale, state: state, positive: true}
		case until == statusUntilApproved && isApprovedAppStoreState(state):
			return statusUntilCheck{outcome: statusUntilApproved, state: state, positive: true}
		case state == "REJECTED" || state == "METADATA_REJECTED" || state == "INVALID_BINARY":
			return statusUntilCheck{outcome: "rejected", state: state}
		case state == "DEVELOPER_REJECTED":
			return statusUntilCheck{outcome: "developer-rejected", state: state}
		}
		if report.AppStore != nil && report.AppStore.Review != nil &&
			strings.EqualFold(strings.TrimSpace(report.AppStore.Review.State), "UNRESOLVED_ISSUES") {
			return statusUntilCheck{outcome: "unresolved-issues", state: "UNRESOLVED_ISSUES"}
		}
		return statusUntilCheck{state: state}
	case statusUntilCompleted:
		if report.Play == nil {
			return statusUntilCheck{}
		}
		track, ok := selectPlayTrackForUntil(report.Play.Tracks, trackFilter)
		if !ok {
			return statusUntilCheck{}
		}
		var (
			hasCompleted  bool
			hasInProgress bool
			hasDraft      bool
		)
		for _, r := range track.Releases {
			switch strings.TrimSpace(r.Status) {
			case "halted":
				return statusUntilCheck{outcome: "halted", state: "halted"}
			case "inProgress":
				hasInProgress = true
			case "draft":
				hasDraft = true
			case "completed":
				hasCompleted = true
			}
		}
		if hasInProgress {
			return statusUntilCheck{state: "inProgress"}
		}
		if hasDraft {
			return statusUntilCheck{state: "draft"}
		}
		if hasCompleted {
			return statusUntilCheck{outcome: statusUntilCompleted, state: "completed", positive: true}
		}
		return statusUntilCheck{}
	}
	return statusUntilCheck{}
}

func isLiveAppStoreState(state string) bool {
	return state == "READY_FOR_SALE" || state == "READY_FOR_DISTRIBUTION"
}

func isApprovedAppStoreState(state string) bool {
	switch state {
	case "ACCEPTED",
		"PENDING_DEVELOPER_RELEASE",
		"PENDING_APPLE_RELEASE",
		"PROCESSING_FOR_DISTRIBUTION",
		"PROCESSING_FOR_APP_STORE",
		"PREORDER_READY_FOR_SALE",
		"PENDING_CONTRACT":
		return true
	}
	return isLiveAppStoreState(state)
}

func selectPlayTrackForUntil(tracks []playTrackStatusReport, filter string) (playTrackStatusReport, bool) {
	if len(tracks) == 0 {
		return playTrackStatusReport{}, false
	}
	if filter != "" {
		for _, t := range tracks {
			if t.Track == filter || (filter == "internal" && t.Track == "qa") {
				return t, true
			}
		}
		return playTrackStatusReport{}, false
	}
	for _, t := range tracks {
		if t.Track == "production" {
			return t, true
		}
	}
	return tracks[0], true
}

func formatUntilFailure(until string, check statusUntilCheck) error {
	if check.state != "" {
		return fmt.Errorf("publish status: -until %s ended with %s (state %s)", until, check.outcome, check.state)
	}
	return fmt.Errorf("publish status: -until %s ended with %s", until, check.outcome)
}

func finishStatusTimeout(stdout io.Writer, lastReport *publishStatusReport, until string, lastCheck statusUntilCheck, polls int, jsonOut bool) error {
	if jsonOut && lastReport != nil {
		lastReport.Wait = &publishStatusWait{
			Until:   until,
			Reached: false,
			Outcome: "timeout",
			State:   lastCheck.state,
			Polls:   polls,
		}
		_ = writePublishStatus(stdout, lastReport, true, false, false)
	}
	if lastCheck.state != "" {
		return fmt.Errorf("publish status: timed out waiting for %s after %d poll(s) (last state %s)", until, polls, lastCheck.state)
	}
	return fmt.Errorf("publish status: timed out waiting for %s after %d poll(s)", until, polls)
}

func snapshotComparisonKey(report *publishStatusReport) (string, error) {
	cp := *report
	cp.Wait = nil
	data, err := json.Marshal(cp)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// --- App Store Connect read-only queries ---

type ascStatusResource struct {
	Type          string                                 `json:"type"`
	ID            string                                 `json:"id"`
	Attributes    map[string]any                         `json:"attributes,omitempty"`
	Relationships map[string]ascStatusRelationshipHolder `json:"relationships,omitempty"`
}

type ascStatusRelationshipHolder struct {
	Data json.RawMessage `json:"data"`
}

type ascStatusListEnvelope struct {
	Data     []ascStatusResource `json:"data"`
	Included []ascStatusResource `json:"included,omitempty"`
}

type ascStatusSingleEnvelope struct {
	Data     *ascStatusResource  `json:"data"`
	Included []ascStatusResource `json:"included,omitempty"`
}

func fetchAppStoreStatus(ctx context.Context, client *appStoreClient, appID, bundleID, platform string) (*appStoreStatusReport, error) {
	app, err := fetchAppStoreApp(ctx, client, appID, bundleID)
	if err != nil {
		return nil, err
	}
	report := &appStoreStatusReport{App: app}

	builds, testFlight, err := fetchAppStoreBuildsAndTestFlight(ctx, client, app.ID, platform)
	if err != nil {
		return nil, err
	}
	report.Builds = builds
	if len(builds) > 0 {
		latest := builds[0]
		report.LatestBuild = &latest
	}
	report.TestFlight = testFlight

	version, phased, err := fetchAppStoreVersionAndPhasedRelease(ctx, client, app.ID, platform)
	if err != nil {
		return nil, err
	}
	report.Version = version
	report.PhasedRelease = phased

	review, err := fetchAppStoreReviewStatus(ctx, client, app.ID, platform)
	if err != nil {
		return nil, err
	}
	report.Review = review

	return report, nil
}

func fetchAppStoreApp(ctx context.Context, client *appStoreClient, appID, bundleID string) (appStoreAppSummary, error) {
	if appID != "" {
		var resp ascStatusSingleEnvelope
		path := "/v1/apps/" + url.PathEscape(appID) + "?fields[apps]=bundleId,name"
		if err := client.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
			return appStoreAppSummary{}, err
		}
		if resp.Data == nil || resp.Data.ID == "" {
			return appStoreAppSummary{}, fmt.Errorf("App Store Connect: app %q not found", appID)
		}
		return appStoreAppSummary{
			ID:       resp.Data.ID,
			BundleID: ascStringAttr(resp.Data.Attributes, "bundleId"),
			Name:     ascStringAttr(resp.Data.Attributes, "name"),
		}, nil
	}
	q := url.Values{
		"filter[bundleId]": {bundleID},
		"fields[apps]":     {"bundleId,name"},
		"limit":            {"2"},
	}
	var resp ascStatusListEnvelope
	if err := client.doJSON(ctx, http.MethodGet, "/v1/apps?"+q.Encode(), nil, &resp); err != nil {
		return appStoreAppSummary{}, err
	}
	if len(resp.Data) == 0 || resp.Data[0].ID == "" {
		return appStoreAppSummary{}, fmt.Errorf("App Store Connect: no app found for bundle ID %q", bundleID)
	}
	item := resp.Data[0]
	return appStoreAppSummary{
		ID:       item.ID,
		BundleID: cmp.Or(ascStringAttr(item.Attributes, "bundleId"), bundleID),
		Name:     ascStringAttr(item.Attributes, "name"),
	}, nil
}

func fetchAppStoreBuildsAndTestFlight(ctx context.Context, client *appStoreClient, appID, platform string) ([]appStoreBuildStatus, *appStoreTestFlightStatus, error) {
	q := url.Values{
		"filter[app]": {appID},
		"sort":        {"-uploadedDate"},
		"limit":       {"10"},
		"include":     {"preReleaseVersion,buildBetaDetail"},
	}
	if platform != "" {
		q.Set("filter[preReleaseVersion.platform]", platform)
	}
	var resp ascStatusListEnvelope
	if err := client.doJSON(ctx, http.MethodGet, "/v1/builds?"+q.Encode(), nil, &resp); err != nil {
		return nil, nil, err
	}

	preReleases := map[string]ascStatusResource{}
	betaDetails := map[string]ascStatusResource{}
	for _, inc := range resp.Included {
		switch inc.Type {
		case "preReleaseVersions":
			preReleases[inc.ID] = inc
		case "buildBetaDetails":
			betaDetails[inc.ID] = inc
		}
	}

	builds := make([]appStoreBuildStatus, 0, len(resp.Data))
	buildIDs := make([]string, 0, len(resp.Data))
	tf := &appStoreTestFlightStatus{}

	for i, item := range resp.Data {
		b := appStoreBuildStatus{
			ID:              item.ID,
			BuildNumber:     ascStringAttr(item.Attributes, "version"),
			ProcessingState: ascStringAttr(item.Attributes, "processingState"),
			Expired:         ascBoolAttr(item.Attributes, "expired"),
			UploadedDate:    ascStringAttr(item.Attributes, "uploadedDate"),
		}
		if preID := ascRelationID(item.Relationships, "preReleaseVersion"); preID != "" {
			if pre, ok := preReleases[preID]; ok {
				b.Version = ascStringAttr(pre.Attributes, "version")
				b.Platform = ascStringAttr(pre.Attributes, "platform")
			}
		}
		if detailID := ascRelationID(item.Relationships, "buildBetaDetail"); detailID != "" {
			if detail, ok := betaDetails[detailID]; ok {
				internal := strings.ToUpper(strings.TrimSpace(ascStringAttr(detail.Attributes, "internalBuildState")))
				external := strings.ToUpper(strings.TrimSpace(ascStringAttr(detail.Attributes, "externalBuildState")))
				if i == 0 {
					tf.InternalBuildState = internal
				}
				if tf.LatestDistributedBuildID == "" && isTestFlightDistributedState(external) {
					tf.LatestDistributedBuildID = item.ID
					tf.ExternalBuildState = external
				}
			}
		}
		builds = append(builds, b)
		if item.ID != "" {
			buildIDs = append(buildIDs, item.ID)
		}
	}

	if len(buildIDs) > 0 {
		subQ := url.Values{
			"filter[build]": {strings.Join(buildIDs, ",")},
			"limit":         {"50"},
		}
		var subResp ascStatusListEnvelope
		err := client.doJSON(ctx, http.MethodGet, "/v1/betaAppReviewSubmissions?"+subQ.Encode(), nil, &subResp)
		if err != nil && !isAppStoreNotFound(err) {
			return nil, nil, err
		}
		if err == nil && len(subResp.Data) > 0 {
			latest := selectLatestResourceByDate(subResp.Data, "submittedDate")
			tf.BetaReviewState = ascStringAttr(latest.Attributes, "betaReviewState")
			tf.SubmittedDate = ascStringAttr(latest.Attributes, "submittedDate")
			tf.BetaReviewBuildID = ascRelationID(latest.Relationships, "build")
		}
	}

	return builds, tf, nil
}

func isTestFlightDistributedState(state string) bool {
	switch state {
	case "IN_BETA_TESTING", "READY_FOR_BETA_TESTING", "BETA_APPROVED":
		return true
	}
	return false
}

func fetchAppStoreVersionAndPhasedRelease(ctx context.Context, client *appStoreClient, appID, platform string) (*appStoreStatusVersion, *appStoreStatusPhasedRelease, error) {
	q := url.Values{"limit": {"50"}}
	if platform != "" {
		q.Set("filter[platform]", platform)
	}
	var resp ascStatusListEnvelope
	path := "/v1/apps/" + url.PathEscape(appID) + "/appStoreVersions?" + q.Encode()
	if err := client.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, nil, err
	}
	if len(resp.Data) == 0 {
		return nil, &appStoreStatusPhasedRelease{Configured: false}, nil
	}

	latest := selectLatestResourceByDate(resp.Data, "createdDate")
	version := &appStoreStatusVersion{
		ID:          latest.ID,
		Version:     ascStringAttr(latest.Attributes, "versionString"),
		State:       cmp.Or(ascStringAttr(latest.Attributes, "appStoreState"), ascStringAttr(latest.Attributes, "appVersionState")),
		Platform:    ascStringAttr(latest.Attributes, "platform"),
		ReleaseType: ascStringAttr(latest.Attributes, "releaseType"),
		CreatedDate: ascStringAttr(latest.Attributes, "createdDate"),
	}

	phased := &appStoreStatusPhasedRelease{Configured: false}
	var phaseResp ascStatusSingleEnvelope
	phasePath := "/v1/appStoreVersions/" + url.PathEscape(latest.ID) + "/appStoreVersionPhasedRelease"
	err := client.doJSON(ctx, http.MethodGet, phasePath, nil, &phaseResp)
	if err != nil {
		if !isAppStoreNotFound(err) {
			return nil, nil, err
		}
	} else if phaseResp.Data != nil && phaseResp.Data.ID != "" {
		phased.Configured = true
		phased.ID = phaseResp.Data.ID
		phased.State = ascStringAttr(phaseResp.Data.Attributes, "phasedReleaseState")
		phased.StartDate = ascStringAttr(phaseResp.Data.Attributes, "startDate")
		phased.CurrentDayNumber = ascIntAttr(phaseResp.Data.Attributes, "currentDayNumber")
		phased.TotalPauseDuration = ascIntAttr(phaseResp.Data.Attributes, "totalPauseDuration")
	}

	return version, phased, nil
}

func fetchAppStoreReviewStatus(ctx context.Context, client *appStoreClient, appID, platform string) (*appStoreReviewStatus, error) {
	q := url.Values{"limit": {"50"}}
	if platform != "" {
		q.Set("filter[platform]", platform)
	}
	var resp ascStatusListEnvelope
	path := "/v1/apps/" + url.PathEscape(appID) + "/reviewSubmissions?" + q.Encode()
	if err := client.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	status := &appStoreReviewStatus{}
	if len(resp.Data) == 0 {
		return status, nil
	}

	latest := selectLatestReviewSubmissionResource(resp.Data)
	status.LatestSubmissionID = latest.ID
	status.State = ascStringAttr(latest.Attributes, "state")
	status.SubmittedDate = ascStringAttr(latest.Attributes, "submittedDate")
	status.Platform = ascStringAttr(latest.Attributes, "platform")

	latestByPlatform := map[string]ascStatusResource{}
	for _, sub := range resp.Data {
		key := strings.ToUpper(strings.TrimSpace(ascStringAttr(sub.Attributes, "platform")))
		if prev, ok := latestByPlatform[key]; !ok || preferReviewSubmission(sub, prev) {
			latestByPlatform[key] = sub
		}
	}
	for _, sub := range latestByPlatform {
		st := strings.ToUpper(strings.TrimSpace(ascStringAttr(sub.Attributes, "state")))
		if isInFlightReviewSubmissionState(st) {
			status.InFlight = true
		}
		if st == "UNRESOLVED_ISSUES" {
			status.BlockingIssues = append(status.BlockingIssues, fmt.Sprintf("submission %s has unresolved issues", sub.ID))
		}
	}
	slices.Sort(status.BlockingIssues)
	return status, nil
}

func isInFlightReviewSubmissionState(state string) bool {
	switch state {
	case "READY_FOR_REVIEW", "WAITING_FOR_REVIEW", "IN_REVIEW", "UNRESOLVED_ISSUES", "CANCELING", "COMPLETING":
		return true
	}
	return false
}

func selectLatestResourceByDate(items []ascStatusResource, dateAttr string) ascStatusResource {
	return slices.MaxFunc(items, func(a, b ascStatusResource) int {
		return cmp.Or(
			cmpRFC3339(ascStringAttr(a.Attributes, dateAttr), ascStringAttr(b.Attributes, dateAttr)),
			cmp.Compare(a.ID, b.ID),
		)
	})
}

func selectLatestReviewSubmissionResource(items []ascStatusResource) ascStatusResource {
	best := items[0]
	for _, item := range items[1:] {
		if preferReviewSubmission(item, best) {
			best = item
		}
	}
	return best
}

func preferReviewSubmission(candidate, current ascStatusResource) bool {
	if c := cmpRFC3339(ascStringAttr(candidate.Attributes, "submittedDate"), ascStringAttr(current.Attributes, "submittedDate")); c != 0 {
		return c > 0
	}
	candInFlight := isInFlightReviewSubmissionState(strings.ToUpper(strings.TrimSpace(ascStringAttr(candidate.Attributes, "state"))))
	currInFlight := isInFlightReviewSubmissionState(strings.ToUpper(strings.TrimSpace(ascStringAttr(current.Attributes, "state"))))
	if candInFlight != currInFlight {
		return candInFlight
	}
	return candidate.ID > current.ID
}

func cmpRFC3339(a, b string) int {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == b {
		return 0
	}
	ta, errA := time.Parse(time.RFC3339Nano, a)
	tb, errB := time.Parse(time.RFC3339Nano, b)
	switch {
	case errA == nil && errB == nil:
		return ta.Compare(tb)
	case errA == nil:
		return 1
	case errB == nil:
		return -1
	default:
		return strings.Compare(a, b)
	}
}

func isAppStoreNotFound(err error) bool {
	ascErr, ok := errors.AsType[*appStoreError](err)
	return ok && ascErr.StatusCode == http.StatusNotFound
}

func ascStringAttr(attrs map[string]any, key string) string {
	v, _ := attrs[key].(string)
	return strings.TrimSpace(v)
}

func ascBoolAttr(attrs map[string]any, key string) *bool {
	v, ok := attrs[key].(bool)
	if !ok {
		return nil
	}
	return &v
}

func ascIntAttr(attrs map[string]any, key string) int {
	switch v := attrs[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	}
	return 0
}

func ascRelationID(rels map[string]ascStatusRelationshipHolder, key string) string {
	holder, ok := rels[key]
	if !ok || len(bytes.TrimSpace(holder.Data)) == 0 {
		return ""
	}
	var ref struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(holder.Data, &ref); err != nil {
		return ""
	}
	return strings.TrimSpace(ref.ID)
}

// --- Google Play read-only queries ---

func fetchGooglePlayStatus(ctx context.Context, client *googlePlayClient, pkg, trackFilter string) (*playStatusReport, error) {
	_, editPath, err := client.openEdit(ctx, pkg)
	if err != nil {
		return nil, err
	}
	// Always delete the read-only edit; never commit.
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = client.doJSON(cleanup, http.MethodDelete, editPath, nil, nil)
	}()

	var tracks []playTrack
	if trackFilter != "" {
		track, err := readGooglePlayTrack(ctx, client, editPath, trackFilter)
		if err != nil {
			return nil, err
		}
		tracks = []playTrack{track}
	} else {
		var list struct {
			Tracks []playTrack `json:"tracks"`
		}
		if err := client.doJSON(ctx, http.MethodGet, editPath+"/tracks", nil, &list); err != nil {
			return nil, fmt.Errorf("list Google Play tracks: %w", err)
		}
		tracks = list.Tracks
	}

	slices.SortFunc(tracks, func(a, b playTrack) int {
		return cmp.Or(cmp.Compare(playTrackRank(a.ID), playTrackRank(b.ID)), cmp.Compare(a.ID, b.ID))
	})

	report := &playStatusReport{
		PackageName: pkg,
		Tracks:      make([]playTrackStatusReport, 0, len(tracks)),
	}
	for _, t := range tracks {
		tr := playTrackStatusReport{
			Track:    t.ID,
			Releases: make([]playReleaseStatus, 0, len(t.Releases)),
		}
		for _, r := range t.Releases {
			tr.Releases = append(tr.Releases, playReleaseStatus{
				VersionCodes:        slices.Clone(r.VersionCodes),
				Status:              r.Status,
				Name:                r.Name,
				UserFraction:        r.UserFraction,
				ReleaseNotesLocales: uniqueReleaseNoteLocales(r.ReleaseNotes),
				InAppUpdatePriority: r.InAppUpdatePriority,
			})
		}
		report.Tracks = append(report.Tracks, tr)
	}
	return report, nil
}

func playTrackRank(track string) int {
	switch track {
	case "production":
		return 0
	case "beta":
		return 1
	case "alpha":
		return 2
	case "internal":
		return 3
	case "qa":
		return 4
	default:
		return 5
	}
}

func uniqueReleaseNoteLocales(notes []playReleaseNote) []string {
	if len(notes) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(notes))
	out := make([]string, 0, len(notes))
	for _, n := range notes {
		lang := strings.TrimSpace(n.Language)
		if lang == "" {
			continue
		}
		if _, ok := seen[lang]; ok {
			continue
		}
		seen[lang] = struct{}{}
		out = append(out, lang)
	}
	slices.Sort(out)
	return out
}

// --- Formatting ---

func writePublishStatus(w io.Writer, report *publishStatusReport, jsonOut, compactJSON, separator bool) error {
	if jsonOut {
		var (
			data []byte
			err  error
		)
		if compactJSON {
			data, err = json.Marshal(report)
		} else {
			data, err = json.MarshalIndent(report, "", "  ")
		}
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(w, string(data))
		return err
	}

	var b strings.Builder
	if separator {
		b.WriteString("\n")
	}
	if report.AppStore != nil {
		writeAppStoreStatusText(&b, report.AppStore)
	}
	if report.Play != nil {
		if report.AppStore != nil {
			b.WriteString("\n")
		}
		writePlayStatusText(&b, report.Play)
	}
	if report.Wait != nil {
		b.WriteString("\n")
		fmt.Fprintf(&b, "Wait  until %s  %s", report.Wait.Until, report.Wait.Outcome)
		if report.Wait.State != "" {
			fmt.Fprintf(&b, " (%s)", report.Wait.State)
		}
		fmt.Fprintf(&b, "  polls %d\n", report.Wait.Polls)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func writeAppStoreStatusText(b *strings.Builder, s *appStoreStatusReport) {
	fmt.Fprintf(b, "App Store Connect  %s (app %s)\n", cmp.Or(s.App.BundleID, s.App.Name), s.App.ID)
	if s.LatestBuild == nil {
		b.WriteString("  Build       none\n")
	} else {
		writeAppStoreBuildLine(b, "Build", *s.LatestBuild)
		for _, extra := range s.Builds[1:] {
			if strings.EqualFold(extra.ProcessingState, "PROCESSING") {
				writeAppStoreBuildLine(b, "", extra)
			}
		}
	}
	if s.TestFlight != nil {
		var parts []string
		if s.TestFlight.InternalBuildState != "" {
			parts = append(parts, "internal "+s.TestFlight.InternalBuildState)
		}
		if s.TestFlight.ExternalBuildState != "" {
			part := "external " + s.TestFlight.ExternalBuildState
			if s.TestFlight.LatestDistributedBuildID != "" {
				part += " (" + s.TestFlight.LatestDistributedBuildID + ")"
			}
			parts = append(parts, part)
		}
		if s.TestFlight.BetaReviewState != "" {
			parts = append(parts, "beta review "+s.TestFlight.BetaReviewState)
		}
		if len(parts) > 0 {
			fmt.Fprintf(b, "  %-11s %s\n", "TestFlight", strings.Join(parts, "  "))
		} else {
			fmt.Fprintf(b, "  %-11s none\n", "TestFlight")
		}
	}
	if s.Version == nil {
		fmt.Fprintf(b, "  %-11s none\n", "Version")
	} else {
		var parts []string
		if s.Version.Version != "" {
			parts = append(parts, s.Version.Version)
		}
		if s.Version.State != "" {
			parts = append(parts, s.Version.State)
		}
		if s.Version.Platform != "" {
			parts = append(parts, strings.ToLower(s.Version.Platform))
		}
		fmt.Fprintf(b, "  %-11s %s\n", "Version", strings.Join(parts, "  "))
	}
	if s.Review != nil && s.Review.LatestSubmissionID != "" {
		var parts []string
		parts = append(parts, s.Review.LatestSubmissionID)
		if s.Review.State != "" {
			parts = append(parts, s.Review.State)
		}
		if s.Review.SubmittedDate != "" {
			parts = append(parts, "submitted "+s.Review.SubmittedDate)
		}
		fmt.Fprintf(b, "  %-11s %s\n", "Review", strings.Join(parts, "  "))
		for _, issue := range s.Review.BlockingIssues {
			fmt.Fprintf(b, "  %-11s %s\n", "", issue)
		}
	}
	if s.PhasedRelease != nil {
		if !s.PhasedRelease.Configured {
			fmt.Fprintf(b, "  %-11s off\n", "Phased")
		} else {
			var parts []string
			if s.PhasedRelease.State != "" {
				parts = append(parts, s.PhasedRelease.State)
			}
			if s.PhasedRelease.CurrentDayNumber > 0 {
				parts = append(parts, fmt.Sprintf("day %d", s.PhasedRelease.CurrentDayNumber))
			}
			if s.PhasedRelease.TotalPauseDuration > 0 {
				parts = append(parts, fmt.Sprintf("paused %dd", s.PhasedRelease.TotalPauseDuration))
			}
			fmt.Fprintf(b, "  %-11s %s\n", "Phased", strings.Join(parts, "  "))
		}
	}
}

func writeAppStoreBuildLine(b *strings.Builder, label string, build appStoreBuildStatus) {
	var parts []string
	switch {
	case build.Version != "" && build.BuildNumber != "":
		parts = append(parts, fmt.Sprintf("%s (%s)", build.Version, build.BuildNumber))
	case build.BuildNumber != "":
		parts = append(parts, build.BuildNumber)
	case build.ID != "":
		parts = append(parts, build.ID)
	}
	if build.ProcessingState != "" {
		parts = append(parts, build.ProcessingState)
	}
	if build.Expired != nil && *build.Expired {
		parts = append(parts, "expired")
	}
	if build.Platform != "" {
		parts = append(parts, strings.ToLower(build.Platform))
	}
	if build.UploadedDate != "" {
		parts = append(parts, build.UploadedDate)
	}
	fmt.Fprintf(b, "  %-11s %s\n", label, strings.Join(parts, "  "))
}

func writePlayStatusText(b *strings.Builder, s *playStatusReport) {
	fmt.Fprintf(b, "Google Play  %s\n", s.PackageName)
	if len(s.Tracks) == 0 {
		b.WriteString("  no tracks\n")
		return
	}
	width := 11
	for _, t := range s.Tracks {
		width = max(width, len(t.Track))
	}
	for _, t := range s.Tracks {
		if len(t.Releases) == 0 {
			fmt.Fprintf(b, "  %-*s none\n", width, t.Track)
			continue
		}
		for i, r := range t.Releases {
			label := ""
			if i == 0 {
				label = t.Track
			}
			status := r.Status
			if r.UserFraction != nil {
				status = fmt.Sprintf("%s %s", status, formatPlayFractionPercent(*r.UserFraction))
			}
			var parts []string
			parts = append(parts, status)
			if len(r.VersionCodes) > 0 {
				parts = append(parts, "codes "+strings.Join(r.VersionCodes, ","))
			}
			if len(r.ReleaseNotesLocales) > 0 {
				parts = append(parts, "notes "+strings.Join(r.ReleaseNotesLocales, ", "))
			}
			if r.Name != "" {
				parts = append(parts, fmt.Sprintf("%q", r.Name))
			}
			fmt.Fprintf(b, "  %-*s %s\n", width, label, strings.Join(parts, "  "))
		}
	}
}

func formatPlayFractionPercent(f float64) string {
	pct := f * 100
	if math.Abs(pct-math.Round(pct)) < 1e-6 {
		return fmt.Sprintf("%d%%", int(math.Round(pct)))
	}
	return fmt.Sprintf("%g%%", math.Round(pct*100)/100)
}
