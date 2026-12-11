package main

// Post-release store vitals, watch mode and threshold gating follow:
//   - GPC (https://github.com/yasserstudio/gpc), Copyright (c) 2026 GPC Contributors, MIT License
//   - App Store Connect CLI (https://github.com/rorkai/App-Store-Connect-CLI), Copyright (c) 2026 Rudrank Riyam, MIT License

import (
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
	"strconv"
	"strings"
	"time"
)

// publishExitThresholdBreached is the documented CI gate exit code (#2622)
// returned when a post-release metric exceeds its configured threshold.
const publishExitThresholdBreached = 7

const (
	ascPerfPowerMetricsAccept = "application/vnd.apple.xcode-metrics+json"
	defaultVitalsDays         = 7
	defaultVitalsWatchEvery   = 5 * time.Minute
)

// exitCodeError attaches a specific process exit status to an error.
type exitCodeError struct {
	code int
	err  error
}

func (e *exitCodeError) Error() string { return e.err.Error() }
func (e *exitCodeError) Unwrap() error { return e.err }

type vitalsOptions struct {
	store                   string
	track                   string
	versionCode             int64
	days                    int
	crashThreshold          *float64
	anrThreshold            *float64
	platform                string
	version                 string
	build                   string
	appID                   string
	maxCrashes              *int
	maxRegressions          *int
	watch                   bool
	interval                time.Duration
	maxRounds               int
	onBreach                string
	changesNotSentForReview bool
	jsonOutput              bool

	// Injectable dependencies for testing without real network or clock delays.
	playClient          *googlePlayClient
	playReportingClient *googlePlayClient
	appStoreClient      *appStoreClient
	stdout              io.Writer
	sleep               func(context.Context, time.Duration) error
	now                 func() time.Time
}

type vitalsReport struct {
	Version  int                `json:"version"`
	Stores   []string           `json:"stores"`
	Round    int                `json:"round,omitempty"`
	Play     *playVitalsReport  `json:"play,omitempty"`
	AppStore *appleVitalsReport `json:"app_store,omitempty"`
	Breaches []vitalsBreach     `json:"breaches,omitempty"`
	Actions  []vitalsAction     `json:"actions,omitempty"`
	Breached bool               `json:"breached"`
}

type playVitalsReport struct {
	Package                string             `json:"package"`
	Track                  string             `json:"track"`
	VersionCode            int64              `json:"version_code,omitempty"`
	RolloutStatus          string             `json:"rollout_status,omitempty"`
	UserFraction           *float64           `json:"user_fraction,omitempty"`
	CrashRate              *float64           `json:"crash_rate,omitempty"`
	UserPerceivedCrashRate *float64           `json:"user_perceived_crash_rate,omitempty"`
	CrashDistinctUsers     *int64             `json:"crash_distinct_users,omitempty"`
	ANRRate                *float64           `json:"anr_rate,omitempty"`
	UserPerceivedANRRate   *float64           `json:"user_perceived_anr_rate,omitempty"`
	ANRDistinctUsers       *int64             `json:"anr_distinct_users,omitempty"`
	ErrorClusters          []playErrorCluster `json:"error_clusters,omitempty"`
}

type playErrorCluster struct {
	ID               string `json:"id,omitempty"`
	Type             string `json:"type,omitempty"`
	Cause            string `json:"cause,omitempty"`
	Location         string `json:"location,omitempty"`
	ErrorReportCount int64  `json:"error_report_count,omitempty"`
	DistinctUsers    int64  `json:"distinct_users,omitempty"`
}

type appleVitalsReport struct {
	AppID                string                     `json:"app_id"`
	BundleID             string                     `json:"bundle_id,omitempty"`
	Platform             string                     `json:"platform"`
	Version              string                     `json:"version,omitempty"`
	VersionID            string                     `json:"version_id,omitempty"`
	BuildID              string                     `json:"build_id,omitempty"`
	BuildNumber          string                     `json:"build_number,omitempty"`
	PhasedReleaseID      string                     `json:"phased_release_id,omitempty"`
	PhasedReleaseState   string                     `json:"phased_release_state,omitempty"`
	PhasedReleaseDay     int                        `json:"phased_release_day,omitempty"`
	MetricsVersion       string                     `json:"metrics_version,omitempty"`
	TrendingUpCount      int                        `json:"trending_up_count"`
	RegressionCount      int                        `json:"regression_count"`
	Metrics              []applePerfMetric          `json:"metrics,omitempty"`
	DiagnosticSignatures []appleDiagnosticSignature `json:"diagnostic_signatures,omitempty"`
	HangSignatures       int                        `json:"hang_signatures"`
	LaunchSignatures     int                        `json:"launch_signatures"`
	DiskWriteSignatures  int                        `json:"disk_write_signatures"`
	DiagRegressions      int                        `json:"diagnostic_regressions"`
	TestFlightCrashes    int                        `json:"testflight_crashes"`
	TestFlightFeedback   int                        `json:"testflight_feedback"`
}

type applePerfMetric struct {
	Category string   `json:"category"`
	Name     string   `json:"name"`
	Value    *float64 `json:"value,omitempty"`
	Unit     string   `json:"unit,omitempty"`
}

type appleDiagnosticSignature struct {
	ID        string  `json:"id"`
	Type      string  `json:"type"`
	Weight    float64 `json:"weight,omitempty"`
	Signature string  `json:"signature,omitempty"`
	Direction string  `json:"direction,omitempty"`
}

type vitalsBreach struct {
	Store     string  `json:"store"`
	Metric    string  `json:"metric"`
	Value     float64 `json:"value"`
	Threshold float64 `json:"threshold"`
	Message   string  `json:"message"`
}

type vitalsAction struct {
	Store   string `json:"store"`
	Action  string `json:"action"`
	Target  string `json:"target,omitempty"`
	Applied bool   `json:"applied"`
	Detail  string `json:"detail,omitempty"`
}

func publishVitalsCommand(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("publish vitals", flag.ExitOnError)
	var o vitalsOptions
	fs.StringVar(&o.store, "store", "", "read post-release vitals from comma-separated `stores`: play, appstore or all")
	fs.StringVar(&o.track, "track", "", "Google Play `track` to inspect or halt (default: listing.yaml's google_play.track, else production)")
	fs.Func("version-code", "Google Play `version code` to query (default: the active release on -track)", func(s string) error {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n <= 0 {
			return errors.New("version code must be a positive integer")
		}
		o.versionCode = n
		return nil
	})
	fs.IntVar(&o.days, "days", defaultVitalsDays, "number of `days` to query from Google Play Developer Reporting (1–90)")
	fs.Func("crash-threshold", "Google Play crash rate `threshold` as a fraction in [0, 1) (e.g. 0.02 for 2%)", func(s string) error {
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return err
		}
		o.crashThreshold = &f
		return nil
	})
	fs.Func("anr-threshold", "Google Play ANR rate `threshold` as a fraction in [0, 1) (e.g. 0.01 for 1%)", func(s string) error {
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return err
		}
		o.anrThreshold = &f
		return nil
	})
	fs.StringVar(&o.platform, "platform", "", "App Store Connect `platform`: ios, macos, tvos or visionos (default: listing.yaml's app_store.platform, else ios)")
	fs.StringVar(&o.version, "version", "", "App Store Connect app `version` string (default: listing.yaml's app_store.version, else nsgo.yaml's version)")
	fs.StringVar(&o.build, "build", "", "App Store Connect `build` number or ID to inspect")
	fs.StringVar(&o.appID, "app-id", "", "App Store Connect `app ID` (default: listing.yaml's app_store.app_id or lookup by bundle ID)")
	fs.Func("max-crashes", "App Store TestFlight crash submission `count` threshold", func(s string) error {
		n, err := strconv.Atoi(s)
		if err != nil {
			return err
		}
		o.maxCrashes = &n
		return nil
	})
	fs.Func("max-regressions", "App Store performance and diagnostic regression `count` threshold", func(s string) error {
		n, err := strconv.Atoi(s)
		if err != nil {
			return err
		}
		o.maxRegressions = &n
		return nil
	})
	fs.BoolVar(&o.watch, "watch", false, "poll vitals continuously until stopped or a breach action completes")
	fs.DurationVar(&o.interval, "interval", defaultVitalsWatchEvery, "polling `interval` in -watch mode (e.g. 5m)")
	fs.IntVar(&o.maxRounds, "max-rounds", 0, "maximum polling `rounds` in -watch mode (0 for unlimited)")
	fs.StringVar(&o.onBreach, "on-breach", "", "action on threshold breach in -watch mode: `halt` (Google Play rollout) or `pause` (App Store phased release)")
	fs.BoolVar(&o.changesNotSentForReview, "changes-not-sent-for-review", false, "commit a Google Play halt without submitting it for review")
	fs.BoolVar(&o.jsonOutput, "json", false, "write the vitals report as JSON to standard output")
	if err := parseCommand(fs, args, 1); err != nil {
		return err
	}
	return publishVitals(ctx, o, fs.Arg(0))
}

func (o *vitalsOptions) validate() ([]string, error) {
	if strings.TrimSpace(o.store) == "" {
		return nil, errors.New("publish vitals: -store is required (play, appstore or all)")
	}
	stores, err := parseStatusStoreTargets(o.store)
	if err != nil {
		return nil, fmt.Errorf("publish vitals: %w", err)
	}
	if o.days == 0 {
		o.days = defaultVitalsDays
	}
	if o.days < 1 || o.days > 90 {
		return nil, errors.New("publish vitals: -days must be between 1 and 90")
	}
	if err := validateRateThreshold("crash", o.crashThreshold); err != nil {
		return nil, err
	}
	if err := validateRateThreshold("anr", o.anrThreshold); err != nil {
		return nil, err
	}
	if o.maxCrashes != nil && *o.maxCrashes < 0 {
		return nil, errors.New("publish vitals: -max-crashes must be zero or positive")
	}
	if o.maxRegressions != nil && *o.maxRegressions < 0 {
		return nil, errors.New("publish vitals: -max-regressions must be zero or positive")
	}
	o.onBreach = strings.ToLower(strings.TrimSpace(o.onBreach))
	switch o.onBreach {
	case "":
	case "halt":
		if !o.watch {
			return nil, fmt.Errorf("publish vitals: -on-breach %s requires -watch", o.onBreach)
		}
		if !slices.Contains(stores, storeTargetPlay) {
			return nil, errors.New("publish vitals: -on-breach halt requires -store play or all")
		}
		if o.crashThreshold == nil && o.anrThreshold == nil && o.maxCrashes == nil && o.maxRegressions == nil {
			return nil, fmt.Errorf("publish vitals: -on-breach %s requires at least one threshold (flag or nsgo.yaml store.vitals)", o.onBreach)
		}
	case "pause":
		if !o.watch {
			return nil, fmt.Errorf("publish vitals: -on-breach %s requires -watch", o.onBreach)
		}
		if !slices.Contains(stores, storeTargetAppStore) {
			return nil, errors.New("publish vitals: -on-breach pause requires -store appstore or all")
		}
		if o.crashThreshold == nil && o.anrThreshold == nil && o.maxCrashes == nil && o.maxRegressions == nil {
			return nil, fmt.Errorf("publish vitals: -on-breach %s requires at least one threshold (flag or nsgo.yaml store.vitals)", o.onBreach)
		}
	default:
		return nil, fmt.Errorf("publish vitals: unknown -on-breach %q; use halt or pause", o.onBreach)
	}
	if o.maxRounds < 0 {
		return nil, errors.New("publish vitals: -max-rounds must be zero or positive")
	}
	if o.maxRounds > 0 && !o.watch {
		return nil, errors.New("publish vitals: -max-rounds requires -watch")
	}
	if o.watch {
		if o.interval == 0 {
			o.interval = defaultVitalsWatchEvery
		}
		if o.interval < 0 {
			return nil, errors.New("publish vitals: -interval must be positive")
		}
	}
	if o.changesNotSentForReview && !slices.Contains(stores, storeTargetPlay) {
		return nil, errors.New("publish vitals: -changes-not-sent-for-review requires -store play or all")
	}
	if o.platform != "" {
		if _, ok := normalizeAppStorePlatform(o.platform); !ok {
			return nil, fmt.Errorf("publish vitals: unsupported App Store platform %q", o.platform)
		}
	}
	return stores, nil
}

func validateRateThreshold(label string, v *float64) error {
	if v == nil {
		return nil
	}
	f := *v
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return fmt.Errorf("publish vitals: invalid %s threshold %g: expected a fraction in [0, 1) (e.g. 0.02 for 2%%)", label, f)
	}
	if f >= 1 {
		return fmt.Errorf("publish vitals: %s threshold %g can never be reached; write rates as fractions in [0, 1) (e.g. %g for %g%%)", label, f, f/100, f)
	}
	return nil
}

type vitalsResolvedProject struct {
	pkg          string
	bundleID     string
	appID        string
	track        string
	platform     string
	version      string
	hasProject   bool
	storeVitals  bool
	crashRate    *float64
	anrRate      *float64
	maxCrashes   *int
	maxRegress   *int
	playListings bool
}

func resolveVitalsProject(o *vitalsOptions, path string) (vitalsResolvedProject, error) {
	baseDir := path
	if baseDir == "" {
		baseDir = "."
	}
	var out vitalsResolvedProject
	p, err := load(baseDir)
	if err == nil {
		out.hasProject = true
		out.pkg = p.ID
		out.bundleID = p.ID
		out.version = p.Version
		if p.Store.Vitals.CrashRate != nil {
			v := *p.Store.Vitals.CrashRate
			out.crashRate = &v
		}
		if p.Store.Vitals.ANRRate != nil {
			v := *p.Store.Vitals.ANRRate
			out.anrRate = &v
		}
		if p.Store.Vitals.MaxCrashes != nil {
			v := *p.Store.Vitals.MaxCrashes
			out.maxCrashes = &v
		}
		if p.Store.Vitals.MaxRegressions != nil {
			v := *p.Store.Vitals.MaxRegressions
			out.maxRegress = &v
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return vitalsResolvedProject{}, err
	}

	// Best-effort read of store/listing.yaml for store-specific IDs, track and platform.
	listingsDir := resolveStoreListingsDir("", baseDir, p)
	manifestPath := filepath.Join(listingsDir, "listing.yaml")
	if data, readErr := os.ReadFile(manifestPath); readErr == nil {
		var m storeManifest
		if decodeStrictYAML(data, &m) == nil {
			if id := strings.TrimSpace(m.GooglePlay.PackageName); id != "" {
				out.pkg = id
			}
			if tr := strings.TrimSpace(m.GooglePlay.Track); tr != "" {
				out.track = tr
			}
			if bid := strings.TrimSpace(m.AppStore.BundleID); bid != "" {
				out.bundleID = bid
			}
			if aid := strings.TrimSpace(m.AppStore.AppID); aid != "" {
				out.appID = aid
			}
			if plat := strings.TrimSpace(m.AppStore.Platform); plat != "" {
				out.platform = plat
			}
			if ver := strings.TrimSpace(m.AppStore.Version); ver != "" {
				out.version = ver
			}
		}
	}

	if o.crashThreshold == nil && out.crashRate != nil {
		o.crashThreshold = out.crashRate
	}
	if o.anrThreshold == nil && out.anrRate != nil {
		o.anrThreshold = out.anrRate
	}
	if o.maxCrashes == nil && out.maxCrashes != nil {
		o.maxCrashes = out.maxCrashes
	}
	if o.maxRegressions == nil && out.maxRegress != nil {
		o.maxRegressions = out.maxRegress
	}
	if o.track != "" {
		out.track = strings.TrimSpace(o.track)
	}
	if out.track == "" {
		out.track = "production"
	}
	if o.platform != "" {
		out.platform = strings.TrimSpace(o.platform)
	}
	if out.platform == "" {
		out.platform = "ios"
	}
	if o.version != "" {
		out.version = strings.TrimSpace(o.version)
	}
	if o.appID != "" {
		out.appID = strings.TrimSpace(o.appID)
	}
	return out, nil
}

func publishVitals(ctx context.Context, o vitalsOptions, path string) error {
	resolved, err := resolveVitalsProject(&o, path)
	if err != nil {
		return err
	}
	stores, err := o.validate()
	if err != nil {
		return err
	}

	wantPlay := slices.Contains(stores, storeTargetPlay)
	wantApple := slices.Contains(stores, storeTargetAppStore)

	if wantPlay && resolved.pkg == "" {
		return errors.New("publish vitals: Google Play package name missing; run in a directory with nsgo.yaml or store/listing.yaml")
	}
	if wantApple && resolved.appID == "" && resolved.bundleID == "" {
		return errors.New("publish vitals: App Store app ID or bundle ID missing; pass -app-id or run in a directory with nsgo.yaml")
	}

	var playPub, playRep *googlePlayClient
	if wantPlay {
		playPub, err = playPublishClient(ctx, o.playClient)
		if err != nil {
			return err
		}
		if o.playReportingClient != nil {
			playRep = o.playReportingClient
		} else {
			playRep, err = googlePlayReportingClientFromEnv(ctx, nil)
			if err != nil {
				return err
			}
		}
	}

	var asc *appStoreClient
	if wantApple {
		if o.appStoreClient != nil {
			asc = o.appStoreClient
		} else {
			asc, err = newAppStoreClientFromEnv()
			if err != nil {
				return err
			}
		}
	}

	stdout := o.stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	sleepFn := o.sleep
	if sleepFn == nil {
		sleepFn = sleepWithContext
	}
	nowFn := o.now
	if nowFn == nil {
		nowFn = time.Now
	}

	runRound := func(round int) (vitalsReport, error) {
		rep := vitalsReport{
			Version: 1,
			Stores:  stores,
		}
		if o.watch {
			rep.Round = round
		}
		if wantPlay {
			pr, err := fetchPlayVitals(ctx, playPub, playRep, resolved.pkg, resolved.track, o.versionCode, o.days, nowFn())
			if err != nil {
				return rep, err
			}
			rep.Play = pr
			rep.Breaches = append(rep.Breaches, evaluatePlayThresholds(pr, o.crashThreshold, o.anrThreshold)...)
		}
		if wantApple {
			ar, err := fetchAppStoreVitals(ctx, asc, resolved.appID, resolved.bundleID, resolved.platform, resolved.version, o.build)
			if err != nil {
				return rep, err
			}
			rep.AppStore = ar
			rep.Breaches = append(rep.Breaches, evaluateAppleThresholds(ar, o.maxCrashes, o.maxRegressions)...)
		}
		rep.Breached = len(rep.Breaches) > 0
		return rep, nil
	}

	if !o.watch {
		rep, err := runRound(1)
		if err != nil {
			return err
		}
		if err := emitVitalsReport(stdout, rep, o.jsonOutput); err != nil {
			return err
		}
		if rep.Breached {
			return breachExitError(rep.Breaches)
		}
		return nil
	}

	// Watch loop.
	var anyBreaches []vitalsBreach
	playHalted := false
	applePaused := false
	for round := 1; ; round++ {
		rep, err := runRound(round)
		if err != nil {
			return err
		}
		acted := false
		if rep.Breached {
			anyBreaches = rep.Breaches
			if o.onBreach != "" {
				if o.onBreach == "halt" && wantPlay && !playHalted && hasStoreBreach(rep.Breaches, storeTargetPlay) {
					haltOpts := playPublishOptions{
						track:                   resolved.track,
						action:                  "halt",
						changesNotSentForReview: o.changesNotSentForReview,
					}
					if err := updateGooglePlayRollout(ctx, playPub, resolved.pkg, haltOpts); err != nil {
						return fmt.Errorf("halt Google Play rollout on breach: %w", err)
					}
					playHalted = true
					acted = true
					rep.Actions = append(rep.Actions, vitalsAction{
						Store:   storeTargetPlay,
						Action:  "halt",
						Target:  resolved.track,
						Applied: true,
						Detail:  fmt.Sprintf("halted Google Play staged rollout on track %s", resolved.track),
					})
				}
				if o.onBreach == "pause" && wantApple && !applePaused && hasStoreBreach(rep.Breaches, storeTargetAppStore) {
					action, err := pauseAppStorePhasedRelease(ctx, asc, rep.AppStore)
					if err != nil {
						return fmt.Errorf("pause App Store phased release on breach: %w", err)
					}
					applePaused = true
					acted = true
					rep.Actions = append(rep.Actions, action)
				}
			}
		}
		if err := emitVitalsReport(stdout, rep, o.jsonOutput); err != nil {
			return err
		}
		if acted {
			return breachExitError(rep.Breaches)
		}
		if o.maxRounds > 0 && round >= o.maxRounds {
			break
		}
		if err := sleepFn(ctx, o.interval); err != nil {
			if ctx.Err() != nil {
				break
			}
			return err
		}
	}
	if len(anyBreaches) > 0 {
		return breachExitError(anyBreaches)
	}
	return nil
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func hasStoreBreach(breaches []vitalsBreach, store string) bool {
	for _, b := range breaches {
		if b.Store == store {
			return true
		}
	}
	return false
}

func breachExitError(breaches []vitalsBreach) error {
	msgs := make([]string, 0, len(breaches))
	for _, b := range breaches {
		msgs = append(msgs, b.Message)
	}
	return &exitCodeError{
		code: publishExitThresholdBreached,
		err:  fmt.Errorf("vitals threshold breached: %s", strings.Join(msgs, "; ")),
	}
}

func emitVitalsReport(stdout io.Writer, rep vitalsReport, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(rep); err != nil {
			return err
		}
	}
	if rep.Round > 0 {
		event("vitals round %d", rep.Round)
	}
	if p := rep.Play; p != nil {
		ver := "all versions"
		if p.VersionCode > 0 {
			ver = fmt.Sprintf("version code %d", p.VersionCode)
		}
		rollout := ""
		if p.RolloutStatus != "" {
			if p.UserFraction != nil {
				rollout = fmt.Sprintf(" (%s, %.0f%%)", p.RolloutStatus, *p.UserFraction*100)
			} else {
				rollout = fmt.Sprintf(" (%s)", p.RolloutStatus)
			}
		}
		done("Google Play %s on %s · %s%s", p.Package, p.Track, ver, rollout)
		detail("crash rate: %s (user-perceived: %s) · ANR rate: %s (user-perceived: %s)",
			formatRate(p.CrashRate), formatRate(p.UserPerceivedCrashRate),
			formatRate(p.ANRRate), formatRate(p.UserPerceivedANRRate))
		for _, cl := range p.ErrorClusters {
			loc := cl.Location
			if loc == "" {
				loc = cl.Cause
			}
			detail("cluster %s (%s): %d reports, %d users · %s", cl.ID, cl.Type, cl.ErrorReportCount, cl.DistinctUsers, loc)
		}
	}
	if a := rep.AppStore; a != nil {
		label := a.AppID
		if a.BundleID != "" {
			label = a.BundleID
		}
		buildStr := ""
		if a.BuildNumber != "" {
			buildStr = fmt.Sprintf(" build %s", a.BuildNumber)
		} else if a.BuildID != "" {
			buildStr = fmt.Sprintf(" build %s", a.BuildID)
		}
		phased := ""
		if a.PhasedReleaseState != "" {
			phased = fmt.Sprintf(" (phased release: %s day %d/7)", a.PhasedReleaseState, a.PhasedReleaseDay)
		}
		done("App Store %s %s %s%s%s", label, a.Platform, a.Version, buildStr, phased)
		detail("performance regressions: %d · trending up: %d · diagnostics: %d hangs, %d launches, %d disk writes (%d regressions)",
			a.RegressionCount, a.TrendingUpCount, a.HangSignatures, a.LaunchSignatures, a.DiskWriteSignatures, a.DiagRegressions)
		for _, m := range a.Metrics {
			if m.Value != nil {
				detail("metric %s/%s: %g %s", m.Category, m.Name, *m.Value, m.Unit)
			}
		}
		detail("TestFlight: %d crash submissions · %d feedback submissions", a.TestFlightCrashes, a.TestFlightFeedback)
	}
	for _, b := range rep.Breaches {
		warn("%s", b.Message)
	}
	for _, act := range rep.Actions {
		if act.Applied {
			done("%s", act.Detail)
		} else if act.Detail != "" {
			note("%s", act.Detail)
		}
	}
	return nil
}

func formatRate(v *float64) string {
	if v == nil {
		return "n/a"
	}
	return fmt.Sprintf("%.2f%%", *v*100)
}

// --- Google Play Developer Reporting API ---

type playDateTime struct {
	Year  int `json:"year"`
	Month int `json:"month"`
	Day   int `json:"day"`
	Hours int `json:"hours,omitempty"`
}

func toPlayDateTime(t time.Time) playDateTime {
	u := t.UTC()
	return playDateTime{Year: u.Year(), Month: int(u.Month()), Day: u.Day()}
}

func (d playDateTime) key() string {
	return fmt.Sprintf("%04d-%02d-%02dT%02d", d.Year, d.Month, d.Day, d.Hours)
}

type playFreshnessResponse struct {
	Name          string `json:"name"`
	FreshnessInfo struct {
		Freshnesses []struct {
			AggregationPeriod string       `json:"aggregationPeriod"`
			LatestEndTime     playDateTime `json:"latestEndTime"`
		} `json:"freshnesses"`
	} `json:"freshnessInfo"`
}

type playMetricSetQuery struct {
	Metrics      []string `json:"metrics"`
	Dimensions   []string `json:"dimensions,omitempty"`
	TimelineSpec struct {
		AggregationPeriod string       `json:"aggregationPeriod"`
		StartTime         playDateTime `json:"startTime"`
		EndTime           playDateTime `json:"endTime"`
	} `json:"timelineSpec"`
	Filter   string `json:"filter,omitempty"`
	PageSize int    `json:"pageSize,omitempty"`
}

type playMetricRow struct {
	StartTime  playDateTime    `json:"startTime"`
	Dimensions json.RawMessage `json:"dimensions"`
	Metrics    json.RawMessage `json:"metrics"`
}

type playMetricSetResponse struct {
	Rows []playMetricRow `json:"rows"`
}

type playMetricValue struct {
	Metric       string `json:"metric"`
	DecimalValue *struct {
		Value string `json:"value"`
	} `json:"decimalValue"`
}

func fetchPlayVitals(ctx context.Context, pub, rep *googlePlayClient, pkg, track string, versionCode int64, days int, now time.Time) (*playVitalsReport, error) {
	out := &playVitalsReport{
		Package:     pkg,
		Track:       track,
		VersionCode: versionCode,
	}

	// Read track state from Android Publisher to resolve the active version code
	// and rollout metadata (always discarding the read-only edit).
	if pub != nil {
		if active, err := readPlayActiveRelease(ctx, pub, pkg, track); err != nil {
			// If versionCode was not supplied, track lookup failure must fail the command.
			if versionCode == 0 {
				return nil, err
			}
		} else if active != nil {
			out.RolloutStatus = active.Status
			out.UserFraction = active.UserFraction
			if out.VersionCode == 0 {
				out.VersionCode = highestReleaseVersionCode(*active)
			}
		}
	}

	crashRows, err := queryPlayMetricSet(ctx, rep, pkg, "crashRateMetricSet",
		[]string{"crashRate", "userPerceivedCrashRate", "distinctUsers"}, out.VersionCode, days, now)
	if err != nil {
		return nil, fmt.Errorf("query Google Play crash rate: %w", err)
	}
	out.CrashRate = latestWorstReportingMetric(crashRows, "crashRate")
	out.UserPerceivedCrashRate = latestWorstReportingMetric(crashRows, "userPerceivedCrashRate")
	out.CrashDistinctUsers = latestIntReportingMetric(crashRows, "distinctUsers")

	anrRows, err := queryPlayMetricSet(ctx, rep, pkg, "anrRateMetricSet",
		[]string{"anrRate", "userPerceivedAnrRate", "distinctUsers"}, out.VersionCode, days, now)
	if err != nil {
		return nil, fmt.Errorf("query Google Play ANR rate: %w", err)
	}
	out.ANRRate = latestWorstReportingMetric(anrRows, "anrRate")
	out.UserPerceivedANRRate = latestWorstReportingMetric(anrRows, "userPerceivedAnrRate")
	out.ANRDistinctUsers = latestIntReportingMetric(anrRows, "distinctUsers")

	// Best-effort error clusters lookup (never mask crash/ANR query failures,
	// and do not fail vitals if errorIssues:search returns 404 or is empty).
	clusters, err := searchPlayErrorClusters(ctx, rep, pkg, out.VersionCode)
	if err == nil {
		out.ErrorClusters = clusters
	}

	return out, nil
}

func readPlayActiveRelease(ctx context.Context, c *googlePlayClient, pkg, track string) (*playRelease, error) {
	_, editPath, err := c.openEdit(ctx, pkg)
	if err != nil {
		return nil, err
	}
	// Read-only inspection: always discard the edit when done.
	alwaysDiscard := errors.New("read-only edit")
	defer c.discardFailedEdit(ctx, editPath, &alwaysDiscard)

	current, err := readGooglePlayTrack(ctx, c, editPath, track)
	if err != nil {
		return nil, err
	}
	// Prefer an active staged rollout, then a halted staged rollout, then a completed release.
	for _, want := range []string{"inProgress", "halted", "completed"} {
		for i := range current.Releases {
			r := current.Releases[i]
			if r.Status == want && len(r.VersionCodes) > 0 {
				return &r, nil
			}
		}
	}
	return nil, nil
}

func highestReleaseVersionCode(r playRelease) int64 {
	var best int64
	for _, code := range r.VersionCodes {
		if n, err := strconv.ParseInt(code, 10, 64); err == nil && n > best {
			best = n
		}
	}
	return best
}

func playFreshnessEndDate(ctx context.Context, c *googlePlayClient, pkg, metricSet string, now time.Time) time.Time {
	fallback := now.UTC().Add(-48 * time.Hour)
	var resp playFreshnessResponse
	path := fmt.Sprintf("/v1beta1/apps/%s/%s", url.PathEscape(pkg), url.PathEscape(metricSet))
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return fallback
	}
	for _, f := range resp.FreshnessInfo.Freshnesses {
		if f.AggregationPeriod == "DAILY" && f.LatestEndTime.Year > 0 {
			return time.Date(f.LatestEndTime.Year, time.Month(f.LatestEndTime.Month), f.LatestEndTime.Day, 0, 0, 0, 0, time.UTC)
		}
	}
	return fallback
}

func queryPlayMetricSet(ctx context.Context, c *googlePlayClient, pkg, metricSet string, metrics []string, versionCode int64, days int, now time.Time) ([]playMetricRow, error) {
	end := playFreshnessEndDate(ctx, c, pkg, metricSet, now)
	start := end.AddDate(0, 0, -days)

	var req playMetricSetQuery
	req.Metrics = metrics
	req.TimelineSpec.AggregationPeriod = "DAILY"
	req.TimelineSpec.StartTime = toPlayDateTime(start)
	req.TimelineSpec.EndTime = toPlayDateTime(end)
	if versionCode > 0 {
		req.Dimensions = []string{"versionCode"}
		req.Filter = fmt.Sprintf("versionCode = %d", versionCode)
	}

	path := fmt.Sprintf("/v1beta1/apps/%s/%s:query", url.PathEscape(pkg), url.PathEscape(metricSet))
	var resp playMetricSetResponse
	if err := c.doJSON(ctx, http.MethodPost, path, req, &resp); err != nil {
		return nil, err
	}
	return resp.Rows, nil
}

func searchPlayErrorClusters(ctx context.Context, c *googlePlayClient, pkg string, versionCode int64) ([]playErrorCluster, error) {
	q := url.Values{"pageSize": {"5"}}
	if versionCode > 0 {
		q.Set("filter", fmt.Sprintf("versionCode = %d", versionCode))
	}
	path := fmt.Sprintf("/v1beta1/apps/%s/errorIssues:search?%s", url.PathEscape(pkg), q.Encode())
	var resp struct {
		ErrorIssues []struct {
			Name             string `json:"name"`
			Type             string `json:"type"`
			Cause            string `json:"cause"`
			Location         string `json:"location"`
			ErrorReportCount string `json:"errorReportCount"`
			DistinctUsers    string `json:"distinctUsers"`
		} `json:"errorIssues"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	out := make([]playErrorCluster, 0, len(resp.ErrorIssues))
	for _, issue := range resp.ErrorIssues {
		id := issue.Name
		if _, after, ok := strings.CutLast(id, "/"); ok {
			id = after
		}
		reports, _ := strconv.ParseInt(issue.ErrorReportCount, 10, 64)
		users, _ := strconv.ParseInt(issue.DistinctUsers, 10, 64)
		out = append(out, playErrorCluster{
			ID:               id,
			Type:             issue.Type,
			Cause:            issue.Cause,
			Location:         issue.Location,
			ErrorReportCount: reports,
			DistinctUsers:    users,
		})
	}
	return out, nil
}

// readReportingMetricValue reads a metric's decimal value from a Reporting API
// row, accepting both Google's REST array form ([{metric, decimalValue}]) and
// name-keyed map form ({crashRate: {decimalValue}}).
func readReportingMetricValue(row playMetricRow, name string) (float64, bool) {
	raw := strings.TrimSpace(string(row.Metrics))
	if raw == "" || raw == "null" {
		return 0, false
	}
	if strings.HasPrefix(raw, "[") {
		var list []playMetricValue
		if err := json.Unmarshal(row.Metrics, &list); err != nil {
			return 0, false
		}
		for _, item := range list {
			if item.Metric == name && item.DecimalValue != nil {
				v, err := strconv.ParseFloat(item.DecimalValue.Value, 64)
				if err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) {
					return v, true
				}
			}
		}
		return 0, false
	}
	var m map[string]playMetricValue
	if err := json.Unmarshal(row.Metrics, &m); err != nil {
		return 0, false
	}
	if item, ok := m[name]; ok && item.DecimalValue != nil {
		v, err := strconv.ParseFloat(item.DecimalValue.Value, 64)
		if err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) {
			return v, true
		}
	}
	return 0, false
}

// latestWorstReportingMetric returns the worst (highest) value of metric on
// the most recent day present in rows.
func latestWorstReportingMetric(rows []playMetricRow, metric string) *float64 {
	if len(rows) == 0 {
		return nil
	}
	latest := rows[0].StartTime.key()
	for _, r := range rows[1:] {
		if k := r.StartTime.key(); k > latest {
			latest = k
		}
	}
	var worst *float64
	for _, r := range rows {
		if r.StartTime.key() != latest {
			continue
		}
		v, ok := readReportingMetricValue(r, metric)
		if !ok {
			continue
		}
		if worst == nil || v > *worst {
			val := v
			worst = &val
		}
	}
	return worst
}

func latestIntReportingMetric(rows []playMetricRow, metric string) *int64 {
	v := latestWorstReportingMetric(rows, metric)
	if v == nil {
		return nil
	}
	return new(int64(math.Round(*v)))
}

func evaluatePlayThresholds(r *playVitalsReport, crashThreshold, anrThreshold *float64) []vitalsBreach {
	var breaches []vitalsBreach
	if crashThreshold != nil {
		val := r.CrashRate
		label := "crash rate"
		if val == nil {
			val = r.UserPerceivedCrashRate
			label = "user-perceived crash rate"
		}
		if val != nil && *val > *crashThreshold {
			breaches = append(breaches, vitalsBreach{
				Store:     storeTargetPlay,
				Metric:    "crash_rate",
				Value:     *val,
				Threshold: *crashThreshold,
				Message:   fmt.Sprintf("Google Play %s %.2f%% exceeds threshold %.2f%%", label, *val*100, *crashThreshold*100),
			})
		}
	}
	if anrThreshold != nil {
		val := r.ANRRate
		label := "ANR rate"
		if val == nil {
			val = r.UserPerceivedANRRate
			label = "user-perceived ANR rate"
		}
		if val != nil && *val > *anrThreshold {
			breaches = append(breaches, vitalsBreach{
				Store:     storeTargetPlay,
				Metric:    "anr_rate",
				Value:     *val,
				Threshold: *anrThreshold,
				Message:   fmt.Sprintf("Google Play %s %.2f%% exceeds threshold %.2f%%", label, *val*100, *anrThreshold*100),
			})
		}
	}
	return breaches
}

// --- App Store Connect Performance, Diagnostics, TestFlight & Phased Release ---

func fetchAppStoreVitals(ctx context.Context, c *appStoreClient, appID, bundleID, platform, version, buildFilter string) (*appleVitalsReport, error) {
	normPlatform, ok := normalizeAppStorePlatform(platform)
	if !ok {
		return nil, fmt.Errorf("unsupported App Store platform %q", platform)
	}
	appID = strings.TrimSpace(appID)
	if appID == "" {
		var apps ascListResponse
		q := "/v1/apps?filter[bundleId]=" + url.QueryEscape(bundleID) + "&fields[apps]=bundleId&limit=2"
		if err := c.doJSON(ctx, http.MethodGet, q, nil, &apps); err != nil {
			return nil, err
		}
		if len(apps.Data) == 0 || apps.Data[0].ID == "" {
			return nil, fmt.Errorf("App Store Connect: no app found for bundle ID %q", bundleID)
		}
		appID = apps.Data[0].ID
	}

	out := &appleVitalsReport{
		AppID:    appID,
		BundleID: bundleID,
		Platform: normPlatform,
		Version:  version,
	}

	// 1. Resolve the App Store version and any attached build + phased release.
	versionID, resolvedVersion, versionBuildID, versionBuildNum, err := resolveAppleVitalsVersion(ctx, c, appID, normPlatform, version)
	if err != nil {
		return nil, err
	}
	out.VersionID = versionID
	if out.Version == "" && resolvedVersion != "" {
		out.Version = resolvedVersion
	}
	out.BuildID = versionBuildID
	out.BuildNumber = versionBuildNum

	if versionID != "" {
		prID, prState, prDay, err := readAppStorePhasedRelease(ctx, c, versionID)
		if err != nil {
			return nil, err
		}
		out.PhasedReleaseID = prID
		out.PhasedReleaseState = prState
		out.PhasedReleaseDay = prDay
	}

	// 2. Override or fall back to a build (explicit -build, or latest valid build).
	if buildFilter != "" {
		bid, bnum, err := resolveAppleVitalsBuild(ctx, c, appID, normPlatform, buildFilter)
		if err != nil {
			return nil, err
		}
		out.BuildID = bid
		out.BuildNumber = bnum
	} else if out.BuildID == "" {
		bid, bnum, err := latestAppleValidBuild(ctx, c, appID, normPlatform)
		if err != nil {
			return nil, err
		}
		out.BuildID = bid
		out.BuildNumber = bnum
	}

	// 3. Power and performance metrics (perfPowerMetrics).
	if err := fetchApplePerfPowerMetrics(ctx, c, out); err != nil {
		return nil, err
	}

	// 4. Diagnostic signatures for the build (404 when none exist yet).
	if out.BuildID != "" {
		if err := fetchAppleDiagnosticSignatures(ctx, c, out); err != nil {
			return nil, err
		}
	}

	// 5. TestFlight crash reports and feedback counts.
	if err := fetchAppleTestFlightCounts(ctx, c, out); err != nil {
		return nil, err
	}

	return out, nil
}

func resolveAppleVitalsVersion(ctx context.Context, c *appStoreClient, appID, platform, version string) (versionID, versionString, buildID, buildNum string, err error) {
	q := url.Values{
		"filter[platform]": {platform},
		"include":          {"build"},
		"limit":            {"5"},
	}
	if version != "" {
		q.Set("filter[versionString]", version)
	}
	path := fmt.Sprintf("/v1/apps/%s/appStoreVersions?%s", url.PathEscape(appID), q.Encode())
	var resp struct {
		Data []struct {
			ID            string         `json:"id"`
			Attributes    map[string]any `json:"attributes"`
			Relationships struct {
				Build struct {
					Data *struct {
						ID string `json:"id"`
					} `json:"data"`
				} `json:"build"`
			} `json:"relationships"`
		} `json:"data"`
		Included []ascResource `json:"included"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return "", "", "", "", err
	}
	if len(resp.Data) == 0 {
		return "", "", "", "", nil
	}
	picked := resp.Data[0]
	for _, item := range resp.Data {
		if state, _ := item.Attributes["appStoreState"].(string); state == "READY_FOR_SALE" || state == "PENDING_DEVELOPER_RELEASE" {
			picked = item
			break
		}
	}
	versionID = picked.ID
	versionString, _ = picked.Attributes["versionString"].(string)
	if picked.Relationships.Build.Data != nil {
		buildID = picked.Relationships.Build.Data.ID
		for _, inc := range resp.Included {
			if inc.Type == "builds" && inc.ID == buildID {
				buildNum, _ = inc.Attributes["version"].(string)
				break
			}
		}
	}
	return versionID, versionString, buildID, buildNum, nil
}

func resolveAppleVitalsBuild(ctx context.Context, c *appStoreClient, appID, platform, filter string) (string, string, error) {
	q := url.Values{
		"filter[app]":                        {appID},
		"filter[version]":                    {filter},
		"filter[preReleaseVersion.platform]": {platform},
		"fields[builds]":                     {"version"},
		"limit":                              {"1"},
	}
	var resp ascListResponse
	if err := c.doJSON(ctx, http.MethodGet, "/v1/builds?"+q.Encode(), nil, &resp); err != nil {
		return "", "", err
	}
	if len(resp.Data) > 0 {
		num, _ := resp.Data[0].Attributes["version"].(string)
		return resp.Data[0].ID, num, nil
	}
	// Fall back to treating filter directly as a build ID.
	var single ascSingleResponse
	if err := c.doJSON(ctx, http.MethodGet, "/v1/builds/"+url.PathEscape(filter)+"?fields[builds]=version", nil, &single); err != nil {
		return "", "", fmt.Errorf("App Store Connect build %q not found: %w", filter, err)
	}
	num, _ := single.Data.Attributes["version"].(string)
	return single.Data.ID, num, nil
}

func latestAppleValidBuild(ctx context.Context, c *appStoreClient, appID, platform string) (string, string, error) {
	q := url.Values{
		"filter[app]":                        {appID},
		"filter[preReleaseVersion.platform]": {platform},
		"filter[processingState]":            {"VALID"},
		"sort":                               {"-uploadedDate"},
		"fields[builds]":                     {"version"},
		"limit":                              {"1"},
	}
	var resp ascListResponse
	if err := c.doJSON(ctx, http.MethodGet, "/v1/builds?"+q.Encode(), nil, &resp); err != nil {
		return "", "", err
	}
	if len(resp.Data) == 0 {
		return "", "", nil
	}
	num, _ := resp.Data[0].Attributes["version"].(string)
	return resp.Data[0].ID, num, nil
}

func readAppStorePhasedRelease(ctx context.Context, c *appStoreClient, versionID string) (id, state string, day int, err error) {
	var resp struct {
		Data *struct {
			ID         string `json:"id"`
			Attributes struct {
				PhasedReleaseState string `json:"phasedReleaseState"`
				CurrentDayNumber   int    `json:"currentDayNumber"`
			} `json:"attributes"`
		} `json:"data"`
	}
	path := fmt.Sprintf("/v1/appStoreVersions/%s/appStoreVersionPhasedRelease", url.PathEscape(versionID))
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		if ascErr, ok := errors.AsType[*appStoreError](err); ok && ascErr.StatusCode == http.StatusNotFound {
			return "", "", 0, nil
		}
		return "", "", 0, err
	}
	if resp.Data == nil {
		return "", "", 0, nil
	}
	return resp.Data.ID, resp.Data.Attributes.PhasedReleaseState, resp.Data.Attributes.CurrentDayNumber, nil
}

func pauseAppStorePhasedRelease(ctx context.Context, c *appStoreClient, report *appleVitalsReport) (vitalsAction, error) {
	if report == nil {
		return vitalsAction{}, errors.New("no App Store report available")
	}
	prID := report.PhasedReleaseID
	prState := report.PhasedReleaseState
	if prID == "" && report.VersionID != "" {
		var err error
		prID, prState, _, err = readAppStorePhasedRelease(ctx, c, report.VersionID)
		if err != nil {
			return vitalsAction{}, err
		}
	}
	if prID == "" {
		return vitalsAction{}, errors.New("App Store version has no active phased release to pause")
	}
	if prState == "PAUSED" {
		return vitalsAction{
			Store:   storeTargetAppStore,
			Action:  "pause",
			Target:  prID,
			Applied: false,
			Detail:  fmt.Sprintf("App Store phased release %s is already paused", prID),
		}, nil
	}
	if prState != "" && prState != "ACTIVE" {
		return vitalsAction{}, fmt.Errorf("App Store phased release %s is %s; only an ACTIVE phased release can be paused", prID, prState)
	}
	body := map[string]any{
		"data": map[string]any{
			"type": "appStoreVersionPhasedReleases",
			"id":   prID,
			"attributes": map[string]any{
				"phasedReleaseState": "PAUSED",
			},
		},
	}
	if err := c.doJSON(ctx, http.MethodPatch, "/v1/appStoreVersionPhasedReleases/"+url.PathEscape(prID), body, nil); err != nil {
		return vitalsAction{}, err
	}
	return vitalsAction{
		Store:   storeTargetAppStore,
		Action:  "pause",
		Target:  prID,
		Applied: true,
		Detail:  fmt.Sprintf("paused App Store phased release %s", prID),
	}, nil
}

type ascPerfPowerPayload struct {
	Version  string `json:"version"`
	Insights struct {
		TrendingUp  []json.RawMessage `json:"trendingUp"`
		Regressions []json.RawMessage `json:"regressions"`
	} `json:"insights"`
	ProductData []struct {
		MetricCategories []struct {
			Identifier string `json:"identifier"`
			Metrics    []struct {
				Identifier string `json:"identifier"`
				Unit       struct {
					Identifier  string `json:"identifier"`
					DisplayName string `json:"displayName"`
				} `json:"unit"`
				Datasets []struct {
					Points []struct {
						Version string   `json:"version"`
						Value   *float64 `json:"value"`
					} `json:"points"`
				} `json:"datasets"`
			} `json:"metrics"`
		} `json:"metricCategories"`
	} `json:"productData"`
}

func fetchApplePerfPowerMetrics(ctx context.Context, c *appStoreClient, out *appleVitalsReport) error {
	q := url.Values{
		"filter[metricType]": {"LAUNCH,MEMORY,HANG,TERMINATION"},
	}
	var path string
	if out.BuildID != "" {
		path = fmt.Sprintf("/v1/builds/%s/perfPowerMetrics?%s", url.PathEscape(out.BuildID), q.Encode())
	} else {
		path = fmt.Sprintf("/v1/apps/%s/perfPowerMetrics?%s", url.PathEscape(out.AppID), q.Encode())
	}

	var payload ascPerfPowerPayload
	err := c.doAccept(ctx, http.MethodGet, path, ascPerfPowerMetricsAccept, nil, &payload)
	if err != nil {
		if ascErr, ok := errors.AsType[*appStoreError](err); ok && ascErr.StatusCode == http.StatusNotFound {
			if out.BuildID != "" {
				// Fall back to app-level metrics when a fresh build has no build-level metrics yet.
				appPath := fmt.Sprintf("/v1/apps/%s/perfPowerMetrics?%s", url.PathEscape(out.AppID), q.Encode())
				err = c.doAccept(ctx, http.MethodGet, appPath, ascPerfPowerMetricsAccept, nil, &payload)
				if ascErr2, ok := errors.AsType[*appStoreError](err); ok && ascErr2.StatusCode == http.StatusNotFound {
					return nil
				}
			} else {
				return nil
			}
		}
		if err != nil {
			return fmt.Errorf("fetch App Store perfPowerMetrics: %w", err)
		}
	}

	out.MetricsVersion = payload.Version
	out.TrendingUpCount = len(payload.Insights.TrendingUp)
	out.RegressionCount = len(payload.Insights.Regressions)
	for _, prod := range payload.ProductData {
		for _, cat := range prod.MetricCategories {
			for _, m := range cat.Metrics {
				var latest *float64
				for _, ds := range m.Datasets {
					for _, pt := range ds.Points {
						if pt.Value != nil {
							v := *pt.Value
							latest = &v
						}
					}
				}
				unit := m.Unit.DisplayName
				if unit == "" {
					unit = m.Unit.Identifier
				}
				out.Metrics = append(out.Metrics, applePerfMetric{
					Category: cat.Identifier,
					Name:     m.Identifier,
					Value:    latest,
					Unit:     unit,
				})
			}
		}
	}
	return nil
}

func fetchAppleDiagnosticSignatures(ctx context.Context, c *appStoreClient, out *appleVitalsReport) error {
	path := fmt.Sprintf("/v1/builds/%s/diagnosticSignatures?limit=50", url.PathEscape(out.BuildID))
	var resp struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				DiagnosticType string  `json:"diagnosticType"`
				Signature      string  `json:"signature"`
				Weight         float64 `json:"weight"`
				Insight        *struct {
					Direction string `json:"direction"`
				} `json:"insight"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		if ascErr, ok := errors.AsType[*appStoreError](err); ok && ascErr.StatusCode == http.StatusNotFound {
			return nil
		}
		return fmt.Errorf("fetch App Store diagnosticSignatures: %w", err)
	}
	for _, item := range resp.Data {
		dir := ""
		if item.Attributes.Insight != nil {
			dir = item.Attributes.Insight.Direction
		}
		switch item.Attributes.DiagnosticType {
		case "HANGS":
			out.HangSignatures++
		case "LAUNCHES":
			out.LaunchSignatures++
		case "DISK_WRITES":
			out.DiskWriteSignatures++
		}
		if dir == "REGRESSION" {
			out.DiagRegressions++
		}
		out.DiagnosticSignatures = append(out.DiagnosticSignatures, appleDiagnosticSignature{
			ID:        item.ID,
			Type:      item.Attributes.DiagnosticType,
			Weight:    item.Attributes.Weight,
			Signature: item.Attributes.Signature,
			Direction: dir,
		})
	}
	return nil
}

func fetchAppleTestFlightCounts(ctx context.Context, c *appStoreClient, out *appleVitalsReport) error {
	countList := func(endpoint string) (int, error) {
		q := url.Values{"limit": {"200"}}
		if out.BuildID != "" {
			q.Set("filter[build]", out.BuildID)
		}
		path := fmt.Sprintf("/v1/apps/%s/%s?%s", url.PathEscape(out.AppID), endpoint, q.Encode())
		var resp struct {
			Data []json.RawMessage `json:"data"`
			Meta *struct {
				Paging *struct {
					Total int `json:"total"`
				} `json:"paging"`
			} `json:"meta"`
		}
		if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
			if ascErr, ok := errors.AsType[*appStoreError](err); ok && ascErr.StatusCode == http.StatusNotFound {
				return 0, nil
			}
			return 0, err
		}
		if resp.Meta != nil && resp.Meta.Paging != nil && resp.Meta.Paging.Total > len(resp.Data) {
			return resp.Meta.Paging.Total, nil
		}
		return len(resp.Data), nil
	}
	crashes, err := countList("betaFeedbackCrashSubmissions")
	if err != nil {
		return fmt.Errorf("fetch TestFlight crash submissions: %w", err)
	}
	feedback, err := countList("betaFeedbackScreenshotSubmissions")
	if err != nil {
		return fmt.Errorf("fetch TestFlight feedback submissions: %w", err)
	}
	out.TestFlightCrashes = crashes
	out.TestFlightFeedback = feedback
	return nil
}

func evaluateAppleThresholds(r *appleVitalsReport, maxCrashes, maxRegressions *int) []vitalsBreach {
	var breaches []vitalsBreach
	if maxCrashes != nil && r.TestFlightCrashes > *maxCrashes {
		breaches = append(breaches, vitalsBreach{
			Store:     storeTargetAppStore,
			Metric:    "testflight_crashes",
			Value:     float64(r.TestFlightCrashes),
			Threshold: float64(*maxCrashes),
			Message:   fmt.Sprintf("App Store TestFlight crashes %d exceeds threshold %d", r.TestFlightCrashes, *maxCrashes),
		})
	}
	if maxRegressions != nil {
		total := r.RegressionCount + r.DiagRegressions
		if total > *maxRegressions {
			breaches = append(breaches, vitalsBreach{
				Store:     storeTargetAppStore,
				Metric:    "regressions",
				Value:     float64(total),
				Threshold: float64(*maxRegressions),
				Message:   fmt.Sprintf("App Store performance/diagnostic regressions %d exceeds threshold %d", total, *maxRegressions),
			})
		}
	}
	return breaches
}
