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
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	gameServicesSchemaVersion       = 1
	defaultGameServicesFile         = "games.yaml"
	defaultGoogleGamesConfigBaseURL = "https://gamesconfiguration.googleapis.com"
	playGameIDEnvVar                = "NSGO_PLAY_GAME_ID"

	// Official Apple Game Center limits.
	appStoreAchievementVendorIDMax    = 100
	appStoreAchievementPointsMin      = 1
	appStoreAchievementPointsMax      = 100
	appStoreAchievementTotalPointsMax = 1000
	appStoreAchievementsMaxCount      = 100
	appStoreAchievementDescMax        = 200

	// Official Google Play Games Services limits.
	googlePlayAchievementPointsMin      = 5
	googlePlayAchievementPointsMax      = 200
	googlePlayAchievementPointsStep     = 5
	googlePlayAchievementTotalPointsMax = 2000
	googlePlayAchievementStepsMin       = 2
	googlePlayAchievementStepsMax       = 10000
	googlePlayAchievementNameMax        = 100
	googlePlayAchievementDescMax        = 500
	googlePlayLeaderboardNameMax        = 100
)

var validAppStoreLeaderboardFormatters = map[string]bool{
	"INTEGER":                  true,
	"DECIMAL_POINT_1_PLACE":    true,
	"DECIMAL_POINT_2_PLACE":    true,
	"DECIMAL_POINT_3_PLACE":    true,
	"ELAPSED_TIME_CENTISECOND": true,
	"ELAPSED_TIME_MINUTE":      true,
	"ELAPSED_TIME_SECOND":      true,
	"MONEY_POUND_DECIMAL":      true,
	"MONEY_POUND":              true,
	"MONEY_DOLLAR_DECIMAL":     true,
	"MONEY_DOLLAR":             true,
	"MONEY_EURO_DECIMAL":       true,
	"MONEY_EURO":               true,
	"MONEY_FRANC_DECIMAL":      true,
	"MONEY_FRANC":              true,
	"MONEY_KRONER_DECIMAL":     true,
	"MONEY_KRONER":             true,
	"MONEY_YEN":                true,
}

// gameServicesFile is the declarative YAML configuration for Game Center and
// Google Play Games Services achievements, leaderboards and leaderboard sets.
type gameServicesFile struct {
	Version         int                          `yaml:"version"`
	DefaultLocale   string                       `yaml:"default_locale"`
	AppStore        gameServicesAppStoreConfig   `yaml:"app_store"`
	GooglePlay      gameServicesGooglePlayConfig `yaml:"google_play"`
	Achievements    []gameAchievementConfig      `yaml:"achievements"`
	Leaderboards    []gameLeaderboardConfig      `yaml:"leaderboards"`
	LeaderboardSets []gameLeaderboardSetConfig   `yaml:"leaderboard_sets"`
}

type gameServicesAppStoreConfig struct {
	BundleID      string `yaml:"bundle_id"`
	AppID         string `yaml:"app_id"`
	StageReleases *bool  `yaml:"stage_releases"`
}

type gameServicesGooglePlayConfig struct {
	GameID string `yaml:"game_id"`
}

type gameAchievementConfig struct {
	ID            string                                 `yaml:"id"`
	ReferenceName string                                 `yaml:"reference_name"`
	Points        int                                    `yaml:"points"`
	Hidden        bool                                   `yaml:"hidden"`
	Repeatable    bool                                   `yaml:"repeatable"`
	Incremental   bool                                   `yaml:"incremental"`
	Steps         int                                    `yaml:"steps"`
	SortOrder     int                                    `yaml:"sort_order"`
	Image         string                                 `yaml:"image"`
	AppStore      gameAchievementAppStoreOverride        `yaml:"app_store"`
	GooglePlay    gameAchievementPlayOverride            `yaml:"google_play"`
	Locales       map[string]gameAchievementLocaleConfig `yaml:"locales"`
}

type gameAchievementAppStoreOverride struct {
	ID               string `yaml:"id"`
	ReferenceName    string `yaml:"reference_name"`
	Points           *int   `yaml:"points"`
	ShowBeforeEarned *bool  `yaml:"show_before_earned"`
	Archived         bool   `yaml:"archived"`
}

type gameAchievementPlayOverride struct {
	ID     string `yaml:"id"`
	Points *int   `yaml:"points"`
}

type gameAchievementLocaleConfig struct {
	Name             string `yaml:"name"`
	BeforeEarned     string `yaml:"before_earned"`
	AfterEarned      string `yaml:"after_earned"`
	Description      string `yaml:"description"`
	Image            string `yaml:"image"`
	AppStoreLocale   string `yaml:"app_store_locale"`
	GooglePlayLocale string `yaml:"google_play_locale"`
}

type gameLeaderboardConfig struct {
	ID             string                                 `yaml:"id"`
	ReferenceName  string                                 `yaml:"reference_name"`
	SortOrder      string                                 `yaml:"sort_order"`
	ScoreFormat    string                                 `yaml:"score_format"`
	DecimalPlaces  *int                                   `yaml:"decimal_places"`
	Currency       string                                 `yaml:"currency"`
	SubmissionType string                                 `yaml:"submission_type"`
	MinScore       *int64                                 `yaml:"min_score"`
	MaxScore       *int64                                 `yaml:"max_score"`
	SortRank       int                                    `yaml:"sort_rank"`
	Visibility     string                                 `yaml:"visibility"`
	Image          string                                 `yaml:"image"`
	AppStore       gameLeaderboardAppStoreOverride        `yaml:"app_store"`
	GooglePlay     gameLeaderboardPlayOverride            `yaml:"google_play"`
	Locales        map[string]gameLeaderboardLocaleConfig `yaml:"locales"`
}

type gameLeaderboardAppStoreOverride struct {
	ID                  string `yaml:"id"`
	ReferenceName       string `yaml:"reference_name"`
	Formatter           string `yaml:"formatter"`
	Archived            bool   `yaml:"archived"`
	RecurrenceStartDate string `yaml:"recurrence_start_date"`
	RecurrenceDuration  string `yaml:"recurrence_duration"`
	RecurrenceRule      string `yaml:"recurrence_rule"`
}

type gameLeaderboardPlayOverride struct {
	ID string `yaml:"id"`
}

type gameLeaderboardLocaleConfig struct {
	Name             string `yaml:"name"`
	Description      string `yaml:"description"`
	Suffix           string `yaml:"suffix"`
	SuffixSingular   string `yaml:"suffix_singular"`
	Image            string `yaml:"image"`
	AppStoreLocale   string `yaml:"app_store_locale"`
	GooglePlayLocale string `yaml:"google_play_locale"`
}

type gameLeaderboardSetConfig struct {
	ID            string                                    `yaml:"id"`
	ReferenceName string                                    `yaml:"reference_name"`
	Leaderboards  []string                                  `yaml:"leaderboards"`
	Image         string                                    `yaml:"image"`
	AppStore      gameLeaderboardSetAppStoreOverride        `yaml:"app_store"`
	Locales       map[string]gameLeaderboardSetLocaleConfig `yaml:"locales"`
}

type gameLeaderboardSetAppStoreOverride struct {
	ID            string `yaml:"id"`
	ReferenceName string `yaml:"reference_name"`
}

type gameLeaderboardSetLocaleConfig struct {
	Name           string `yaml:"name"`
	Image          string `yaml:"image"`
	AppStoreLocale string `yaml:"app_store_locale"`
}

// resolvedGameServices holds the parsed, normalized game services config ready
// for validation and idempotent store sync.
type resolvedGameServices struct {
	File            string
	Dir             string
	DefaultLocale   string
	AppStore        resolvedGameServicesAppStore
	GooglePlay      resolvedGameServicesPlay
	Achievements    []resolvedGameAchievement
	Leaderboards    []resolvedGameLeaderboard
	LeaderboardSets []resolvedGameLeaderboardSet
}

type resolvedGameServicesAppStore struct {
	BundleID      string
	AppID         string
	StageReleases bool
}

type resolvedGameServicesPlay struct {
	GameID string
}

type resolvedGameAchievement struct {
	ID                 string
	AppStoreVendorID   string
	AppStoreRefName    string
	AppStorePoints     int
	ShowBeforeEarned   bool
	Repeatable         bool
	Archived           bool
	PlayID             string
	PlayPoints         int
	PlayType           string // STANDARD or INCREMENTAL
	PlayInitialState   string // REVEALED or HIDDEN
	StepsToUnlock      int
	SortRank           int
	Locales            []resolvedGameAchievementLocale
	HasAnyImage        bool
	incrementalInvalid bool
}

type resolvedGameAchievementLocale struct {
	Key              string
	AppStoreLocale   string
	GooglePlayLocale string
	Name             string
	BeforeEarned     string
	AfterEarned      string
	PlayDescription  string
	Image            string // absolute path or empty
}

type resolvedGameLeaderboard struct {
	ID                  string
	AppStoreVendorID    string
	AppStoreRefName     string
	AppStoreFormatter   string
	AppStoreSortType    string // ASC or DESC
	AppStoreSubmission  string // BEST_SCORE or MOST_RECENT_SCORE
	AppStoreVisibility  string // "", SHOW_FOR_ALL, HIDE_FOR_ALL
	Archived            bool
	RecurrenceStartDate string
	RecurrenceDuration  string
	RecurrenceRule      string
	PlayID              string
	PlayScoreOrder      string // LARGER_IS_BETTER or SMALLER_IS_BETTER
	PlayFormatType      string // NUMERIC, TIME_DURATION, CURRENCY
	PlayDecimalPlaces   int
	PlayCurrencyCode    string
	MinScore            *int64
	MaxScore            *int64
	SortRank            int
	ScoreFormatRaw      string
	DecimalPlacesSet    bool
	DecimalPlacesRaw    int
	CurrencyRaw         string
	SortOrderRaw        string
	SubmissionTypeRaw   string
	VisibilityRaw       string
	AppStoreFmtOverride string
	Locales             []resolvedGameLeaderboardLocale
	HasAnyImage         bool
}

type resolvedGameLeaderboardLocale struct {
	Key              string
	AppStoreLocale   string
	GooglePlayLocale string
	Name             string
	Description      string
	Suffix           string
	SuffixSingular   string
	Image            string // absolute path or empty
}

type resolvedGameLeaderboardSet struct {
	ID               string
	AppStoreVendorID string
	AppStoreRefName  string
	Leaderboards     []string
	Locales          []resolvedGameLeaderboardSetLocale
}

type resolvedGameLeaderboardSetLocale struct {
	Key            string
	AppStoreLocale string
	Name           string
	Image          string
}

type gameServicesPublishOptions struct {
	store         string
	file          string
	dryRun        bool
	gameID        string
	appID         string
	checkRole     bool
	appleID       string
	appleProvider string

	// Injectable API clients for testing.
	appStoreClient   *appStoreClient
	googlePlayClient *googlePlayClient
	appleWebClient   *appleWebClient
	appleWebOptions  appleWebClientOptions
}

type gameServicesSyncResult struct {
	AchievementsCreated    int
	AchievementsUpdated    int
	AchievementsUnchanged  int
	LeaderboardsCreated    int
	LeaderboardsUpdated    int
	LeaderboardsUnchanged  int
	SetsCreated            int
	SetsUpdated            int
	SetsUnchanged          int
	LocalizationsCreated   int
	LocalizationsUpdated   int
	LocalizationsUnchanged int
	ImagesUploaded         int
	ImagesUnchanged        int
	ReleasesCreated        int
	ReleasesUnchanged      int
	PlayIconNotice         bool
}

func (r gameServicesSyncResult) mutations() int {
	return r.AchievementsCreated + r.AchievementsUpdated +
		r.LeaderboardsCreated + r.LeaderboardsUpdated +
		r.SetsCreated + r.SetsUpdated +
		r.LocalizationsCreated + r.LocalizationsUpdated +
		r.ImagesUploaded + r.ReleasesCreated
}

func publishGamesCommand(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("publish games", flag.ExitOnError)
	var o gameServicesPublishOptions
	fs.StringVar(&o.store, "store", "", "sync achievements and leaderboards to comma-separated `stores`: appstore, play or all (default: all)")
	fs.StringVar(&o.file, "file", "", "the game services YAML `file` (default: <store.dir>/games.yaml, else store/games.yaml)")
	fs.BoolVar(&o.dryRun, "dry-run", false, "parse and validate the game services file without calling store APIs")
	fs.StringVar(&o.gameID, "game-id", "", "Google Play Games numeric application `ID` (overrides google_play.game_id and "+playGameIDEnvVar+")")
	fs.StringVar(&o.appID, "app-id", "", "App Store Connect app `ID` (overrides app_store.app_id)")
	fs.BoolVar(&o.checkRole, "check-role", false, "verify the configured App Store Connect API key's role via a cached Apple web session before syncing")
	fs.StringVar(&o.appleID, "apple-id", "", "Apple ID `email` whose cached web session -check-role uses (default: NSGO_APPLE_ID or last signed-in session)")
	fs.StringVar(&o.appleProvider, "apple-provider", "", "App Store Connect `provider` ID or public provider ID to select for -check-role (default: NSGO_APPLE_PROVIDER)")
	if err := parseCommand(fs, args, 1); err != nil {
		return err
	}
	if (o.appleID != "" || o.appleProvider != "") && !o.checkRole {
		return errors.New("publish games: -apple-id and -apple-provider require -check-role")
	}
	_, err := publishGameServices(ctx, o, fs.Arg(0))
	return err
}

// publishGameServices loads, validates and idempotently syncs Game Center and
// Google Play Games Services achievements and leaderboards from a YAML file.
// Validation always completes before reading credentials or sending requests.
func publishGameServices(ctx context.Context, o gameServicesPublishOptions, path string) (map[string]gameServicesSyncResult, error) {
	stores, err := parseStoreTargets(o.store)
	if err != nil {
		return nil, err
	}
	if o.checkRole && !slices.Contains(stores, storeTargetAppStore) {
		return nil, errors.New("publish games: -check-role requires App Store (omit -store or include appstore in -store)")
	}

	var p *project
	baseDir := path
	explicitFile := o.file
	if explicitFile == "" && isYAMLFilePath(path) {
		explicitFile = path
		baseDir = filepath.Dir(path)
	}
	if baseDir == "" {
		baseDir = "."
	}
	loaded, err := load(baseDir)
	if err == nil {
		p = loaded
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	} else if explicitFile != "" && baseDir != "." {
		if parentLoaded, parentErr := load(filepath.Dir(baseDir)); parentErr == nil {
			p = parentLoaded
		}
	}

	cfgPath := resolveGameServicesFile(explicitFile, baseDir, p)
	cfg, err := loadGameServices(cfgPath, p, o)
	if err != nil {
		return nil, err
	}
	if err := cfg.validate(stores); err != nil {
		return nil, err
	}

	if o.checkRole && slices.Contains(stores, storeTargetAppStore) {
		refuseSwitch := ""
		if o.dryRun {
			refuseSwitch = "-dry-run"
		}
		if _, err := verifyConfiguredAppleAPIKeyRole(ctx, appleAPIKeyRoleCheckOptions{
			steps:             []applePublishStep{applePublishStepMetadata},
			appleID:           o.appleID,
			appleProvider:     o.appleProvider,
			refuseSwitchUnder: refuseSwitch,
			webClient:         o.appleWebClient,
			webOptions:        o.appleWebOptions,
		}); err != nil {
			return nil, err
		}
	}

	if o.dryRun {
		done("validated %d achievement(s) and %d leaderboard(s) for %s (%s)",
			len(cfg.Achievements), len(cfg.Leaderboards), strings.Join(stores, ", "), rel(cfg.File))
		if slices.Contains(stores, storeTargetPlay) && cfg.hasAnyPlayImage() {
			note("Google Play Games icon uploads are not supported by the published Games Configuration API; upload achievement and leaderboard icons in Play Console")
		}
		return nil, nil
	}

	results := make(map[string]gameServicesSyncResult, len(stores))
	for _, store := range stores {
		switch store {
		case storeTargetAppStore:
			res, err := syncAppStoreGameCenter(ctx, cfg, o.appStoreClient)
			if err != nil {
				return results, err
			}
			results[storeTargetAppStore] = res
			done("synced Game Center (%s): %s", cfg.appStoreSummaryName(), formatGameServicesSummary(res, true))
		case storeTargetPlay:
			res, err := syncGooglePlayGameServices(ctx, cfg, o.googlePlayClient)
			if err != nil {
				return results, err
			}
			results[storeTargetPlay] = res
			done("synced Google Play Games (%s): %s", cfg.GooglePlay.GameID, formatGameServicesSummary(res, false))
			if res.PlayIconNotice {
				note("Google Play Games icon uploads are not supported by the published Games Configuration API; upload achievement and leaderboard icons in Play Console")
			}
		}
	}
	return results, nil
}

func (c *resolvedGameServices) appStoreSummaryName() string {
	if c.AppStore.BundleID != "" {
		return c.AppStore.BundleID
	}
	return c.AppStore.AppID
}

func (c *resolvedGameServices) hasAnyPlayImage() bool {
	for _, a := range c.Achievements {
		if a.HasAnyImage {
			return true
		}
	}
	for _, lb := range c.Leaderboards {
		if lb.HasAnyImage {
			return true
		}
	}
	return false
}

func formatGameServicesSummary(r gameServicesSyncResult, includeReleases bool) string {
	parts := []string{
		fmt.Sprintf("%d achievement(s) (+%d ~%d =%d)", r.AchievementsCreated+r.AchievementsUpdated+r.AchievementsUnchanged, r.AchievementsCreated, r.AchievementsUpdated, r.AchievementsUnchanged),
		fmt.Sprintf("%d leaderboard(s) (+%d ~%d =%d)", r.LeaderboardsCreated+r.LeaderboardsUpdated+r.LeaderboardsUnchanged, r.LeaderboardsCreated, r.LeaderboardsUpdated, r.LeaderboardsUnchanged),
	}
	if totalSets := r.SetsCreated + r.SetsUpdated + r.SetsUnchanged; totalSets > 0 {
		parts = append(parts, fmt.Sprintf("%d set(s) (+%d ~%d =%d)", totalSets, r.SetsCreated, r.SetsUpdated, r.SetsUnchanged))
	}
	if r.ImagesUploaded > 0 {
		parts = append(parts, fmt.Sprintf("%d image(s) uploaded", r.ImagesUploaded))
	}
	if includeReleases && r.ReleasesCreated > 0 {
		parts = append(parts, fmt.Sprintf("%d release(s) staged for review", r.ReleasesCreated))
	}
	return strings.Join(parts, ", ")
}

func isYAMLFilePath(path string) bool {
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(path)))
	return ext == ".yaml" || ext == ".yml"
}

func resolveGameServicesFile(explicitFile, baseDir string, p *project) string {
	if explicitFile != "" {
		if !filepath.IsAbs(explicitFile) && p != nil {
			candidate := p.resolve(explicitFile)
			if _, err := os.Stat(candidate); err == nil {
				return candidate
			}
			if _, err := os.Stat(explicitFile); err != nil {
				return candidate
			}
		}
		return explicitFile
	}
	listingsDir := resolveStoreListingsDir("", baseDir, p)
	return filepath.Join(listingsDir, defaultGameServicesFile)
}

func loadGameServices(filePath string, p *project, o gameServicesPublishOptions) (*resolvedGameServices, error) {
	absFile, err := filepath.Abs(filePath)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(absFile)
	if err != nil {
		return nil, fmt.Errorf("game services: %w", err)
	}
	var f gameServicesFile
	if err := decodeStrictYAML(raw, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", rel(absFile), err)
	}
	if f.Version != gameServicesSchemaVersion {
		return nil, fmt.Errorf("%s: version must be %d (got %d)", rel(absFile), gameServicesSchemaVersion, f.Version)
	}

	dir := filepath.Dir(absFile)
	// Inherit optional store metadata from a sibling listing.yaml when present.
	var listingManifest storeManifest
	if listingBytes, err := os.ReadFile(filepath.Join(dir, "listing.yaml")); err == nil {
		_ = decodeStrictYAML(listingBytes, &listingManifest)
	}

	bundleID := strings.TrimSpace(firstNonEmpty(f.AppStore.BundleID, listingManifest.AppStore.BundleID))
	if bundleID == "" && p != nil {
		bundleID = strings.TrimSpace(p.ID)
	}
	appID := strings.TrimSpace(firstNonEmpty(o.appID, f.AppStore.AppID, listingManifest.AppStore.AppID))
	stageReleases := true
	if f.AppStore.StageReleases != nil {
		stageReleases = *f.AppStore.StageReleases
	}
	gameID := strings.TrimSpace(firstNonEmpty(o.gameID, f.GooglePlay.GameID, os.Getenv(playGameIDEnvVar)))
	defaultLocale := strings.TrimSpace(firstNonEmpty(f.DefaultLocale, listingManifest.DefaultLocale))

	out := &resolvedGameServices{
		File:          absFile,
		Dir:           dir,
		DefaultLocale: defaultLocale,
		AppStore: resolvedGameServicesAppStore{
			BundleID:      bundleID,
			AppID:         appID,
			StageReleases: stageReleases,
		},
		GooglePlay: resolvedGameServicesPlay{
			GameID: gameID,
		},
	}

	for i, a := range f.Achievements {
		resolved, err := resolveGameAchievement(dir, defaultLocale, i, a)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rel(absFile), err)
		}
		out.Achievements = append(out.Achievements, resolved)
	}
	for i, lb := range f.Leaderboards {
		resolved, err := resolveGameLeaderboard(dir, defaultLocale, i, lb)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rel(absFile), err)
		}
		out.Leaderboards = append(out.Leaderboards, resolved)
	}
	for i, s := range f.LeaderboardSets {
		resolved, err := resolveGameLeaderboardSet(dir, defaultLocale, i, s)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rel(absFile), err)
		}
		out.LeaderboardSets = append(out.LeaderboardSets, resolved)
	}
	return out, nil
}

func resolveGameAchievement(rootDir, defaultLocale string, index int, a gameAchievementConfig) (resolvedGameAchievement, error) {
	id := strings.TrimSpace(a.ID)
	prefix := fmt.Sprintf("achievements[%d]", index)
	if id != "" {
		prefix = fmt.Sprintf("achievements[%q]", id)
	}

	defaultImg, err := resolveOptionalMediaPath(rootDir, rootDir, a.Image)
	if err != nil {
		return resolvedGameAchievement{}, fmt.Errorf("%s.image: %w", prefix, err)
	}

	localeKeys := sortedMapKeys(a.Locales)
	locales := make([]resolvedGameAchievementLocale, 0, len(localeKeys))
	hasAnyImage := defaultImg != ""
	var defaultName string
	for _, key := range localeKeys {
		loc := a.Locales[key]
		img := defaultImg
		if strings.TrimSpace(loc.Image) != "" {
			img, err = resolveSafeMediaPath(rootDir, rootDir, loc.Image)
			if err != nil {
				return resolvedGameAchievement{}, fmt.Errorf("%s.locales[%q].image: %w", prefix, key, err)
			}
			hasAnyImage = true
		}
		name := normalizeListingText(loc.Name)
		before := normalizeListingText(loc.BeforeEarned)
		after := normalizeListingText(loc.AfterEarned)
		playDesc := normalizeListingText(firstNonEmpty(loc.Description, before, after))
		if key == defaultLocale || defaultName == "" {
			if key == defaultLocale || defaultLocale == "" {
				defaultName = name
			}
		}
		locales = append(locales, resolvedGameAchievementLocale{
			Key:              key,
			AppStoreLocale:   strings.TrimSpace(firstNonEmpty(loc.AppStoreLocale, mapToAppStoreLocale(key))),
			GooglePlayLocale: strings.TrimSpace(firstNonEmpty(loc.GooglePlayLocale, mapToGooglePlayLocale(key))),
			Name:             name,
			BeforeEarned:     before,
			AfterEarned:      after,
			PlayDescription:  playDesc,
			Image:            img,
		})
	}
	if defaultName == "" && len(locales) > 0 {
		defaultName = locales[0].Name
	}

	ascPoints := a.Points
	if a.AppStore.Points != nil {
		ascPoints = *a.AppStore.Points
	}
	playPoints := a.Points
	if a.GooglePlay.Points != nil {
		playPoints = *a.GooglePlay.Points
	}
	showBeforeEarned := !a.Hidden
	if a.AppStore.ShowBeforeEarned != nil {
		showBeforeEarned = *a.AppStore.ShowBeforeEarned
	}
	playInitialState := "REVEALED"
	if a.Hidden {
		playInitialState = "HIDDEN"
	}
	playType := "STANDARD"
	if a.Incremental || a.Steps > 0 {
		playType = "INCREMENTAL"
	}

	return resolvedGameAchievement{
		ID:                 id,
		AppStoreVendorID:   strings.TrimSpace(firstNonEmpty(a.AppStore.ID, id)),
		AppStoreRefName:    normalizeListingText(firstNonEmpty(a.AppStore.ReferenceName, a.ReferenceName, defaultName)),
		AppStorePoints:     ascPoints,
		ShowBeforeEarned:   showBeforeEarned,
		Repeatable:         a.Repeatable,
		Archived:           a.AppStore.Archived,
		PlayID:             strings.TrimSpace(a.GooglePlay.ID),
		PlayPoints:         playPoints,
		PlayType:           playType,
		PlayInitialState:   playInitialState,
		StepsToUnlock:      a.Steps,
		SortRank:           a.SortOrder,
		Locales:            locales,
		HasAnyImage:        hasAnyImage,
		incrementalInvalid: !a.Incremental && a.Steps < 0,
	}, nil
}

func resolveGameLeaderboard(rootDir, defaultLocale string, index int, lb gameLeaderboardConfig) (resolvedGameLeaderboard, error) {
	id := strings.TrimSpace(lb.ID)
	prefix := fmt.Sprintf("leaderboards[%d]", index)
	if id != "" {
		prefix = fmt.Sprintf("leaderboards[%q]", id)
	}

	defaultImg, err := resolveOptionalMediaPath(rootDir, rootDir, lb.Image)
	if err != nil {
		return resolvedGameLeaderboard{}, fmt.Errorf("%s.image: %w", prefix, err)
	}

	localeKeys := sortedMapKeys(lb.Locales)
	locales := make([]resolvedGameLeaderboardLocale, 0, len(localeKeys))
	hasAnyImage := defaultImg != ""
	var defaultName string
	for _, key := range localeKeys {
		loc := lb.Locales[key]
		img := defaultImg
		if strings.TrimSpace(loc.Image) != "" {
			img, err = resolveSafeMediaPath(rootDir, rootDir, loc.Image)
			if err != nil {
				return resolvedGameLeaderboard{}, fmt.Errorf("%s.locales[%q].image: %w", prefix, key, err)
			}
			hasAnyImage = true
		}
		name := normalizeListingText(loc.Name)
		if key == defaultLocale || defaultName == "" {
			if key == defaultLocale || defaultLocale == "" {
				defaultName = name
			}
		}
		locales = append(locales, resolvedGameLeaderboardLocale{
			Key:              key,
			AppStoreLocale:   strings.TrimSpace(firstNonEmpty(loc.AppStoreLocale, mapToAppStoreLocale(key))),
			GooglePlayLocale: strings.TrimSpace(firstNonEmpty(loc.GooglePlayLocale, mapToGooglePlayLocale(key))),
			Name:             name,
			Description:      normalizeListingText(loc.Description),
			Suffix:           normalizeListingText(loc.Suffix),
			SuffixSingular:   normalizeListingText(loc.SuffixSingular),
			Image:            img,
		})
	}
	if defaultName == "" && len(locales) > 0 {
		defaultName = locales[0].Name
	}

	decSet := lb.DecimalPlaces != nil
	decVal := 0
	if lb.DecimalPlaces != nil {
		decVal = *lb.DecimalPlaces
	}

	r := resolvedGameLeaderboard{
		ID:                  id,
		AppStoreVendorID:    strings.TrimSpace(firstNonEmpty(lb.AppStore.ID, id)),
		AppStoreRefName:     normalizeListingText(firstNonEmpty(lb.AppStore.ReferenceName, lb.ReferenceName, defaultName)),
		Archived:            lb.AppStore.Archived,
		RecurrenceStartDate: strings.TrimSpace(lb.AppStore.RecurrenceStartDate),
		RecurrenceDuration:  strings.TrimSpace(lb.AppStore.RecurrenceDuration),
		RecurrenceRule:      strings.TrimSpace(lb.AppStore.RecurrenceRule),
		PlayID:              strings.TrimSpace(lb.GooglePlay.ID),
		MinScore:            lb.MinScore,
		MaxScore:            lb.MaxScore,
		SortRank:            lb.SortRank,
		ScoreFormatRaw:      strings.ToLower(strings.TrimSpace(lb.ScoreFormat)),
		DecimalPlacesSet:    decSet,
		DecimalPlacesRaw:    decVal,
		CurrencyRaw:         strings.ToUpper(strings.TrimSpace(lb.Currency)),
		SortOrderRaw:        strings.ToLower(strings.TrimSpace(lb.SortOrder)),
		SubmissionTypeRaw:   strings.ToLower(strings.TrimSpace(lb.SubmissionType)),
		VisibilityRaw:       strings.ToLower(strings.TrimSpace(lb.Visibility)),
		AppStoreFmtOverride: strings.ToUpper(strings.TrimSpace(lb.AppStore.Formatter)),
		Locales:             locales,
		HasAnyImage:         hasAnyImage,
	}

	// Normalize sort order (default: desc).
	switch r.SortOrderRaw {
	case "", "desc":
		r.AppStoreSortType = "DESC"
		r.PlayScoreOrder = "LARGER_IS_BETTER"
	case "asc":
		r.AppStoreSortType = "ASC"
		r.PlayScoreOrder = "SMALLER_IS_BETTER"
	}

	// Normalize submission type (default: best).
	switch r.SubmissionTypeRaw {
	case "", "best", "best_score":
		r.AppStoreSubmission = "BEST_SCORE"
	case "most_recent", "most_recent_score":
		r.AppStoreSubmission = "MOST_RECENT_SCORE"
	}

	// Normalize visibility (optional).
	switch r.VisibilityRaw {
	case "":
	case "show_for_all":
		r.AppStoreVisibility = "SHOW_FOR_ALL"
	case "hide_for_all":
		r.AppStoreVisibility = "HIDE_FOR_ALL"
	}

	// Map score format for both stores.
	switch r.ScoreFormatRaw {
	case "", "integer":
		r.AppStoreFormatter = "INTEGER"
		r.PlayFormatType = "NUMERIC"
		r.PlayDecimalPlaces = 0
	case "decimal":
		places := decVal
		if !decSet {
			places = 1
		}
		r.PlayFormatType = "NUMERIC"
		r.PlayDecimalPlaces = places
		switch places {
		case 1:
			r.AppStoreFormatter = "DECIMAL_POINT_1_PLACE"
		case 2:
			r.AppStoreFormatter = "DECIMAL_POINT_2_PLACE"
		case 3:
			r.AppStoreFormatter = "DECIMAL_POINT_3_PLACE"
		}
	case "elapsed_time_centisecond":
		r.AppStoreFormatter = "ELAPSED_TIME_CENTISECOND"
		r.PlayFormatType = "TIME_DURATION"
	case "elapsed_time_second":
		r.AppStoreFormatter = "ELAPSED_TIME_SECOND"
		r.PlayFormatType = "TIME_DURATION"
	case "elapsed_time_minute":
		r.AppStoreFormatter = "ELAPSED_TIME_MINUTE"
		r.PlayFormatType = "TIME_DURATION"
	case "currency":
		r.PlayFormatType = "CURRENCY"
		r.PlayCurrencyCode = r.CurrencyRaw
		r.AppStoreFormatter = mapCurrencyToAppStoreFormatter(r.CurrencyRaw, decSet, decVal)
	}
	if r.AppStoreFmtOverride != "" {
		r.AppStoreFormatter = r.AppStoreFmtOverride
	}

	return r, nil
}

func mapCurrencyToAppStoreFormatter(currency string, decSet bool, decVal int) string {
	decimal := true
	if decSet {
		decimal = decVal > 0
	}
	switch currency {
	case "USD":
		if decimal {
			return "MONEY_DOLLAR_DECIMAL"
		}
		return "MONEY_DOLLAR"
	case "EUR":
		if decimal {
			return "MONEY_EURO_DECIMAL"
		}
		return "MONEY_EURO"
	case "GBP":
		if decimal {
			return "MONEY_POUND_DECIMAL"
		}
		return "MONEY_POUND"
	case "CHF":
		if decimal {
			return "MONEY_FRANC_DECIMAL"
		}
		return "MONEY_FRANC"
	case "SEK", "NOK", "DKK":
		if decimal {
			return "MONEY_KRONER_DECIMAL"
		}
		return "MONEY_KRONER"
	case "JPY":
		if decSet && decVal > 0 {
			return ""
		}
		return "MONEY_YEN"
	default:
		return ""
	}
}

func resolveGameLeaderboardSet(rootDir, defaultLocale string, index int, s gameLeaderboardSetConfig) (resolvedGameLeaderboardSet, error) {
	id := strings.TrimSpace(s.ID)
	prefix := fmt.Sprintf("leaderboard_sets[%d]", index)
	if id != "" {
		prefix = fmt.Sprintf("leaderboard_sets[%q]", id)
	}
	defaultImg, err := resolveOptionalMediaPath(rootDir, rootDir, s.Image)
	if err != nil {
		return resolvedGameLeaderboardSet{}, fmt.Errorf("%s.image: %w", prefix, err)
	}
	localeKeys := sortedMapKeys(s.Locales)
	locales := make([]resolvedGameLeaderboardSetLocale, 0, len(localeKeys))
	var defaultName string
	for _, key := range localeKeys {
		loc := s.Locales[key]
		img := defaultImg
		if strings.TrimSpace(loc.Image) != "" {
			img, err = resolveSafeMediaPath(rootDir, rootDir, loc.Image)
			if err != nil {
				return resolvedGameLeaderboardSet{}, fmt.Errorf("%s.locales[%q].image: %w", prefix, key, err)
			}
		}
		name := normalizeListingText(loc.Name)
		if key == defaultLocale || defaultName == "" {
			if key == defaultLocale || defaultLocale == "" {
				defaultName = name
			}
		}
		locales = append(locales, resolvedGameLeaderboardSetLocale{
			Key:            key,
			AppStoreLocale: strings.TrimSpace(firstNonEmpty(loc.AppStoreLocale, mapToAppStoreLocale(key))),
			Name:           name,
			Image:          img,
		})
	}
	if defaultName == "" && len(locales) > 0 {
		defaultName = locales[0].Name
	}
	members := make([]string, 0, len(s.Leaderboards))
	for _, m := range s.Leaderboards {
		members = append(members, strings.TrimSpace(m))
	}
	return resolvedGameLeaderboardSet{
		ID:               id,
		AppStoreVendorID: strings.TrimSpace(firstNonEmpty(s.AppStore.ID, id)),
		AppStoreRefName:  normalizeListingText(firstNonEmpty(s.AppStore.ReferenceName, s.ReferenceName, defaultName)),
		Leaderboards:     members,
		Locales:          locales,
	}, nil
}

// validate checks every Game Center and Play Games rule before credentials are
// read or any HTTP request is sent.
func (c *resolvedGameServices) validate(stores []string) error {
	var errs []string
	addErr := func(format string, args ...any) {
		errs = append(errs, fmt.Sprintf(format, args...))
	}

	wantAppStore := slices.Contains(stores, storeTargetAppStore)
	wantPlay := slices.Contains(stores, storeTargetPlay)

	if len(c.Achievements) == 0 && len(c.Leaderboards) == 0 && (!wantAppStore || len(c.LeaderboardSets) == 0) {
		addErr("%s: declare at least one achievement or leaderboard", rel(c.File))
	}

	if wantAppStore {
		if c.AppStore.BundleID == "" && c.AppStore.AppID == "" {
			addErr("app_store.bundle_id (or app_store.app_id) is required for App Store Connect")
		}
		if len(c.Achievements) > appStoreAchievementsMaxCount {
			addErr("app_store: %d achievements exceed Game Center's maximum of %d", len(c.Achievements), appStoreAchievementsMaxCount)
		}
	}
	if wantPlay {
		if c.GooglePlay.GameID == "" {
			addErr("google_play.game_id (or -game-id / %s) is required for Google Play Games", playGameIDEnvVar)
		} else if !isAllASCII(c.GooglePlay.GameID, isASCIIDigit) {
			addErr("google_play.game_id %q must be a numeric Play Games application ID", c.GooglePlay.GameID)
		}
	}

	// Achievements validation.
	seenAchID := map[string]bool{}
	seenASCAchVendor := map[string]bool{}
	seenPlayAchID := map[string]bool{}
	ascTotalPoints := 0
	playTotalPoints := 0

	for i, a := range c.Achievements {
		prefix := fmt.Sprintf("achievements[%d]", i)
		if a.ID == "" {
			addErr("%s: id is required", prefix)
		} else {
			prefix = fmt.Sprintf("achievements[%q]", a.ID)
			if seenAchID[a.ID] {
				addErr("%s: duplicate achievement id", prefix)
			}
			seenAchID[a.ID] = true
		}

		if a.SortRank < 0 {
			addErr("%s: sort_order must not be negative", prefix)
		}
		if len(a.Locales) == 0 {
			addErr("%s: at least one locale is required", prefix)
		}

		if wantAppStore {
			if a.AppStoreVendorID == "" {
				addErr("%s: app_store vendor id is required", prefix)
			} else {
				if err := validateGameCenterVendorID(a.AppStoreVendorID); err != nil {
					addErr("%s: app_store id: %v", prefix, err)
				}
				if seenASCAchVendor[a.AppStoreVendorID] {
					addErr("%s: duplicate App Store vendor id %q", prefix, a.AppStoreVendorID)
				}
				seenASCAchVendor[a.AppStoreVendorID] = true
			}
			if a.AppStoreRefName == "" {
				addErr("%s: app_store reference_name (or a localized name) is required", prefix)
			}
			if a.AppStorePoints < appStoreAchievementPointsMin || a.AppStorePoints > appStoreAchievementPointsMax {
				addErr("%s: app_store points must be between %d and %d (got %d)", prefix, appStoreAchievementPointsMin, appStoreAchievementPointsMax, a.AppStorePoints)
			} else if !a.Archived {
				ascTotalPoints += a.AppStorePoints
			}
		}

		if wantPlay {
			if a.PlayID != "" {
				if seenPlayAchID[a.PlayID] {
					addErr("%s: duplicate google_play.id %q", prefix, a.PlayID)
				}
				seenPlayAchID[a.PlayID] = true
			}
			if a.PlayPoints < googlePlayAchievementPointsMin || a.PlayPoints > googlePlayAchievementPointsMax || a.PlayPoints%googlePlayAchievementPointsStep != 0 {
				addErr("%s: google_play points must be a multiple of %d between %d and %d (got %d)", prefix, googlePlayAchievementPointsStep, googlePlayAchievementPointsMin, googlePlayAchievementPointsMax, a.PlayPoints)
			} else {
				playTotalPoints += a.PlayPoints
			}
			if a.incrementalInvalid {
				addErr("%s: steps must not be negative", prefix)
			} else if a.PlayType == "INCREMENTAL" {
				if a.StepsToUnlock < googlePlayAchievementStepsMin || a.StepsToUnlock > googlePlayAchievementStepsMax {
					addErr("%s: incremental achievement steps must be between %d and %d (got %d)", prefix, googlePlayAchievementStepsMin, googlePlayAchievementStepsMax, a.StepsToUnlock)
				}
			}
		}

		seenASCLocales := map[string]string{}
		seenPlayLocales := map[string]string{}
		for _, loc := range a.Locales {
			locPrefix := fmt.Sprintf("%s.locales[%q]", prefix, loc.Key)
			if loc.Image != "" {
				if err := validateMediaFile(loc.Image, []string{".png", ".jpg", ".jpeg"}); err != nil {
					addErr("%s.image: %v", locPrefix, err)
				}
			}
			if wantAppStore {
				if !validAppStoreLocales[loc.AppStoreLocale] {
					addErr("%s: unsupported App Store locale %q", locPrefix, loc.AppStoreLocale)
				} else if prev, dup := seenASCLocales[loc.AppStoreLocale]; dup {
					addErr("%s: App Store locale %q duplicates %s", locPrefix, loc.AppStoreLocale, prev)
				} else {
					seenASCLocales[loc.AppStoreLocale] = loc.Key
				}
				if loc.Name == "" {
					addErr("%s: name is required", locPrefix)
				}
				validateRequiredLen(&errs, locPrefix, "before_earned", loc.BeforeEarned, appStoreAchievementDescMax)
				validateRequiredLen(&errs, locPrefix, "after_earned", loc.AfterEarned, appStoreAchievementDescMax)
			}
			if wantPlay {
				if !validGooglePlayLocales[loc.GooglePlayLocale] {
					addErr("%s: unsupported Google Play locale %q", locPrefix, loc.GooglePlayLocale)
				} else if prev, dup := seenPlayLocales[loc.GooglePlayLocale]; dup {
					addErr("%s: Google Play locale %q duplicates %s", locPrefix, loc.GooglePlayLocale, prev)
				} else {
					seenPlayLocales[loc.GooglePlayLocale] = loc.Key
				}
				validateRequiredLen(&errs, locPrefix, "google_play name", loc.Name, googlePlayAchievementNameMax)
				validateRequiredLen(&errs, locPrefix, "google_play description", loc.PlayDescription, googlePlayAchievementDescMax)
			}
		}
	}

	if wantAppStore && ascTotalPoints > appStoreAchievementTotalPointsMax {
		addErr("app_store: total achievement points %d exceeds Game Center's maximum of %d", ascTotalPoints, appStoreAchievementTotalPointsMax)
	}
	if wantPlay && playTotalPoints > googlePlayAchievementTotalPointsMax {
		addErr("google_play: total achievement points %d exceeds Play Games' maximum of %d", playTotalPoints, googlePlayAchievementTotalPointsMax)
	}

	// Leaderboards validation.
	seenLBID := map[string]bool{}
	seenASCLBVendor := map[string]bool{}
	seenPlayLBID := map[string]bool{}

	for i, lb := range c.Leaderboards {
		prefix := fmt.Sprintf("leaderboards[%d]", i)
		if lb.ID == "" {
			addErr("%s: id is required", prefix)
		} else {
			prefix = fmt.Sprintf("leaderboards[%q]", lb.ID)
			if seenLBID[lb.ID] {
				addErr("%s: duplicate leaderboard id", prefix)
			}
			seenLBID[lb.ID] = true
		}

		if lb.AppStoreSortType == "" {
			addErr("%s: sort_order %q is invalid; use asc or desc", prefix, lb.SortOrderRaw)
		}
		if lb.AppStoreSubmission == "" {
			addErr("%s: submission_type %q is invalid; use best or most_recent", prefix, lb.SubmissionTypeRaw)
		}
		if lb.VisibilityRaw != "" && lb.AppStoreVisibility == "" {
			addErr("%s: visibility %q is invalid; use show_for_all or hide_for_all", prefix, lb.VisibilityRaw)
		}
		if lb.SortRank < 0 {
			addErr("%s: sort_rank must not be negative", prefix)
		}
		if lb.MinScore != nil && lb.MaxScore != nil && *lb.MinScore > *lb.MaxScore {
			addErr("%s: min_score (%d) must not exceed max_score (%d)", prefix, *lb.MinScore, *lb.MaxScore)
		}
		if len(lb.Locales) == 0 {
			addErr("%s: at least one locale is required", prefix)
		}

		// Validate score format.
		switch lb.ScoreFormatRaw {
		case "", "integer":
			if lb.DecimalPlacesSet && lb.DecimalPlacesRaw != 0 {
				addErr("%s: decimal_places requires score_format decimal or currency", prefix)
			}
			if lb.CurrencyRaw != "" {
				addErr("%s: currency requires score_format currency", prefix)
			}
		case "decimal":
			if lb.CurrencyRaw != "" {
				addErr("%s: currency requires score_format currency", prefix)
			}
			if wantAppStore && lb.AppStoreFmtOverride == "" && (lb.PlayDecimalPlaces < 1 || lb.PlayDecimalPlaces > 3) {
				addErr("%s: App Store decimal score_format supports decimal_places 1, 2 or 3 (got %d)", prefix, lb.PlayDecimalPlaces)
			}
			if wantPlay && (lb.PlayDecimalPlaces < 0 || lb.PlayDecimalPlaces > 6) {
				addErr("%s: Google Play decimal_places must be between 0 and 6 (got %d)", prefix, lb.PlayDecimalPlaces)
			}
		case "elapsed_time_centisecond", "elapsed_time_second", "elapsed_time_minute":
			if lb.DecimalPlacesSet {
				addErr("%s: decimal_places does not apply to %s", prefix, lb.ScoreFormatRaw)
			}
			if lb.CurrencyRaw != "" {
				addErr("%s: currency does not apply to %s", prefix, lb.ScoreFormatRaw)
			}
		case "currency":
			if len(lb.CurrencyRaw) != 3 || !isAllASCII(lb.CurrencyRaw, isASCIIUpper) {
				addErr("%s: currency must be a 3-letter ISO 4217 code (such as USD, EUR, GBP, JPY)", prefix)
			}
			if lb.DecimalPlacesSet && lb.DecimalPlacesRaw != 0 && lb.DecimalPlacesRaw != 2 {
				addErr("%s: currency decimal_places must be 0 or 2 (got %d)", prefix, lb.DecimalPlacesRaw)
			}
			if wantAppStore && lb.AppStoreFormatter == "" {
				addErr("%s: currency %q has no automatic App Store formatter; set app_store.formatter explicitly or use USD, EUR, GBP, CHF, SEK, NOK, DKK or JPY", prefix, lb.CurrencyRaw)
			}
		default:
			addErr("%s: unsupported score_format %q; use integer, decimal, elapsed_time_centisecond, elapsed_time_second, elapsed_time_minute or currency", prefix, lb.ScoreFormatRaw)
		}

		if wantAppStore {
			if lb.AppStoreVendorID == "" {
				addErr("%s: app_store vendor id is required", prefix)
			} else {
				if err := validateGameCenterVendorID(lb.AppStoreVendorID); err != nil {
					addErr("%s: app_store id: %v", prefix, err)
				}
				if seenASCLBVendor[lb.AppStoreVendorID] {
					addErr("%s: duplicate App Store vendor id %q", prefix, lb.AppStoreVendorID)
				}
				seenASCLBVendor[lb.AppStoreVendorID] = true
			}
			if lb.AppStoreRefName == "" {
				addErr("%s: app_store reference_name (or a localized name) is required", prefix)
			}
			if lb.AppStoreFmtOverride != "" && !validAppStoreLeaderboardFormatters[lb.AppStoreFmtOverride] {
				addErr("%s: unsupported app_store.formatter %q", prefix, lb.AppStoreFmtOverride)
			}
			hasRecurrence := lb.RecurrenceStartDate != "" || lb.RecurrenceDuration != "" || lb.RecurrenceRule != ""
			if hasRecurrence {
				if lb.RecurrenceStartDate == "" || lb.RecurrenceDuration == "" || lb.RecurrenceRule == "" {
					addErr("%s: app_store recurrence_start_date, recurrence_duration and recurrence_rule must all be set together", prefix)
				} else if _, err := time.Parse(time.RFC3339, lb.RecurrenceStartDate); err != nil {
					addErr("%s: app_store.recurrence_start_date must be RFC3339: %v", prefix, err)
				}
			}
		}

		if wantPlay && lb.PlayID != "" {
			if seenPlayLBID[lb.PlayID] {
				addErr("%s: duplicate google_play.id %q", prefix, lb.PlayID)
			}
			seenPlayLBID[lb.PlayID] = true
		}

		seenASCLocales := map[string]string{}
		seenPlayLocales := map[string]string{}
		for _, loc := range lb.Locales {
			locPrefix := fmt.Sprintf("%s.locales[%q]", prefix, loc.Key)
			if loc.Image != "" {
				if err := validateMediaFile(loc.Image, []string{".png", ".jpg", ".jpeg"}); err != nil {
					addErr("%s.image: %v", locPrefix, err)
				}
			}
			if wantAppStore {
				if !validAppStoreLocales[loc.AppStoreLocale] {
					addErr("%s: unsupported App Store locale %q", locPrefix, loc.AppStoreLocale)
				} else if prev, dup := seenASCLocales[loc.AppStoreLocale]; dup {
					addErr("%s: App Store locale %q duplicates %s", locPrefix, loc.AppStoreLocale, prev)
				} else {
					seenASCLocales[loc.AppStoreLocale] = loc.Key
				}
				if loc.Name == "" {
					addErr("%s: name is required", locPrefix)
				}
			}
			if wantPlay {
				if !validGooglePlayLocales[loc.GooglePlayLocale] {
					addErr("%s: unsupported Google Play locale %q", locPrefix, loc.GooglePlayLocale)
				} else if prev, dup := seenPlayLocales[loc.GooglePlayLocale]; dup {
					addErr("%s: Google Play locale %q duplicates %s", locPrefix, loc.GooglePlayLocale, prev)
				} else {
					seenPlayLocales[loc.GooglePlayLocale] = loc.Key
				}
				validateRequiredLen(&errs, locPrefix, "google_play name", loc.Name, googlePlayLeaderboardNameMax)
				if (loc.Suffix != "" || loc.SuffixSingular != "") && lb.PlayFormatType != "NUMERIC" {
					addErr("%s: suffix and suffix_singular are only supported on numeric Google Play leaderboards", locPrefix)
				}
			}
		}
	}

	// Leaderboard sets validation (App Store Game Center).
	if wantAppStore {
		seenSetID := map[string]bool{}
		seenSetVendor := map[string]bool{}
		for i, s := range c.LeaderboardSets {
			prefix := fmt.Sprintf("leaderboard_sets[%d]", i)
			if s.ID == "" {
				addErr("%s: id is required", prefix)
			} else {
				prefix = fmt.Sprintf("leaderboard_sets[%q]", s.ID)
				if seenSetID[s.ID] {
					addErr("%s: duplicate leaderboard set id", prefix)
				}
				seenSetID[s.ID] = true
			}
			if s.AppStoreVendorID == "" {
				addErr("%s: app_store vendor id is required", prefix)
			} else {
				if err := validateGameCenterVendorID(s.AppStoreVendorID); err != nil {
					addErr("%s: app_store id: %v", prefix, err)
				}
				if seenSetVendor[s.AppStoreVendorID] {
					addErr("%s: duplicate App Store vendor id %q", prefix, s.AppStoreVendorID)
				}
				seenSetVendor[s.AppStoreVendorID] = true
			}
			if s.AppStoreRefName == "" {
				addErr("%s: app_store reference_name (or a localized name) is required", prefix)
			}
			seenMember := map[string]bool{}
			for _, m := range s.Leaderboards {
				if !seenLBID[m] {
					addErr("%s: leaderboard %q is not declared in leaderboards", prefix, m)
				} else if seenMember[m] {
					addErr("%s: duplicate leaderboard member %q", prefix, m)
				}
				seenMember[m] = true
			}
			if len(s.Locales) == 0 {
				addErr("%s: at least one locale is required", prefix)
			}
			seenASCLocales := map[string]string{}
			for _, loc := range s.Locales {
				locPrefix := fmt.Sprintf("%s.locales[%q]", prefix, loc.Key)
				if loc.Image != "" {
					if err := validateMediaFile(loc.Image, []string{".png", ".jpg", ".jpeg"}); err != nil {
						addErr("%s.image: %v", locPrefix, err)
					}
				}
				if !validAppStoreLocales[loc.AppStoreLocale] {
					addErr("%s: unsupported App Store locale %q", locPrefix, loc.AppStoreLocale)
				} else if prev, dup := seenASCLocales[loc.AppStoreLocale]; dup {
					addErr("%s: App Store locale %q duplicates %s", locPrefix, loc.AppStoreLocale, prev)
				} else {
					seenASCLocales[loc.AppStoreLocale] = loc.Key
				}
				if loc.Name == "" {
					addErr("%s: name is required", locPrefix)
				}
			}
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("game services validation failed:\n  %s", strings.Join(errs, "\n  "))
	}
	return nil
}

func validateGameCenterVendorID(id string) error {
	if utf8.RuneCountInString(id) > appStoreAchievementVendorIDMax {
		return fmt.Errorf("%q is %d characters (max %d)", id, utf8.RuneCountInString(id), appStoreAchievementVendorIDMax)
	}
	if !isAllASCII(id, isGameCenterVendorChar) {
		return fmt.Errorf("%q may contain only ASCII letters, digits, dots, underscores and hyphens", id)
	}
	return nil
}

func isAllASCII(s string, ok func(byte) bool) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if !ok(s[i]) {
			return false
		}
	}
	return true
}

func isASCIIDigit(b byte) bool { return b >= '0' && b <= '9' }
func isASCIIUpper(b byte) bool { return b >= 'A' && b <= 'Z' }
func isGameCenterVendorChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '.' || b == '_' || b == '-'
}

// --- App Store Connect Game Center sync ---
// Follows App Store Connect API v1 Game Center workflows from
// rorkai/App-Store-Connect-CLI (MIT).

type ascGameRelationshipData struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

type ascGameRelationship struct {
	Data *ascGameRelationshipData `json:"data,omitempty"`
}

type ascGameResource struct {
	Type          string                         `json:"type"`
	ID            string                         `json:"id,omitempty"`
	Attributes    map[string]any                 `json:"attributes,omitempty"`
	Relationships map[string]ascGameRelationship `json:"relationships,omitempty"`
}

type ascGameListResponse struct {
	Data  []ascGameResource `json:"data"`
	Links struct {
		Next string `json:"next"`
	} `json:"links"`
}

type ascGameSingleResponse struct {
	Data ascGameResource `json:"data"`
}

func isAppStoreStatus(err error, status int) bool {
	ascErr, ok := errors.AsType[*appStoreError](err)
	return ok && ascErr.StatusCode == status
}

func (c *appStoreClient) listAllGameResources(ctx context.Context, path string) ([]ascGameResource, error) {
	var all []ascGameResource
	nextPath := path
	base := c.base()
	for nextPath != "" {
		var page ascGameListResponse
		if err := c.doJSON(ctx, http.MethodGet, nextPath, nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Data...)
		next := strings.TrimSpace(page.Links.Next)
		if next == "" {
			break
		}
		if after, ok := strings.CutPrefix(next, base); ok {
			next = after
		} else if u, err := url.Parse(next); err == nil && u.Scheme != "" {
			next = u.RequestURI()
		}
		if next == nextPath {
			break
		}
		nextPath = next
	}
	return all, nil
}

func (c *appStoreClient) resolveAppIDForGameCenter(ctx context.Context, cfg resolvedGameServicesAppStore) (string, error) {
	if cfg.AppID != "" {
		return cfg.AppID, nil
	}
	var apps ascListResponse
	q := "/v1/apps?filter[bundleId]=" + url.QueryEscape(cfg.BundleID)
	if err := c.doJSON(ctx, http.MethodGet, q, nil, &apps); err != nil {
		return "", err
	}
	if len(apps.Data) == 0 || apps.Data[0].ID == "" {
		return "", fmt.Errorf("App Store Connect: no app found for bundle ID %q", cfg.BundleID)
	}
	return apps.Data[0].ID, nil
}

func (c *appStoreClient) resolveOrCreateGameCenterDetail(ctx context.Context, appID string) (string, error) {
	var resp ascGameSingleResponse
	err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/apps/%s/gameCenterDetail", url.PathEscape(appID)), nil, &resp)
	if err == nil && resp.Data.ID != "" {
		return resp.Data.ID, nil
	}
	if err != nil && !isAppStoreStatus(err, http.StatusNotFound) {
		return "", err
	}
	body := map[string]any{
		"data": map[string]any{
			"type": "gameCenterDetails",
			"relationships": map[string]any{
				"app": map[string]any{
					"data": map[string]string{"type": "apps", "id": appID},
				},
			},
		},
	}
	var created ascGameSingleResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/gameCenterDetails", body, &created); err != nil {
		return "", err
	}
	if created.Data.ID == "" {
		return "", errors.New("App Store Connect: gameCenterDetails creation returned no ID")
	}
	return created.Data.ID, nil
}

func syncAppStoreGameCenter(ctx context.Context, cfg *resolvedGameServices, client *appStoreClient) (gameServicesSyncResult, error) {
	var res gameServicesSyncResult
	if client == nil {
		var err error
		client, err = newAppStoreClientFromEnv()
		if err != nil {
			return res, err
		}
	}
	appID, err := client.resolveAppIDForGameCenter(ctx, cfg.AppStore)
	if err != nil {
		return res, err
	}
	detailID, err := client.resolveOrCreateGameCenterDetail(ctx, appID)
	if err != nil {
		return res, err
	}

	// 1. Sync achievements.
	existingAchList, err := client.listAllGameResources(ctx, fmt.Sprintf("/v1/gameCenterDetails/%s/gameCenterAchievements?limit=200", url.PathEscape(detailID)))
	if err != nil {
		return res, err
	}
	existingAchByVendor := make(map[string]ascGameResource, len(existingAchList))
	for _, item := range existingAchList {
		if vid := ascAttrString(item.Attributes, "vendorIdentifier"); vid != "" {
			existingAchByVendor[vid] = item
		}
	}

	syncedAchIDs := make([]string, 0, len(cfg.Achievements))
	for _, a := range cfg.Achievements {
		achID, err := syncASCAchievement(ctx, client, detailID, a, existingAchByVendor, &res)
		if err != nil {
			return res, fmt.Errorf("App Store achievement %q: %w", a.ID, err)
		}
		syncedAchIDs = append(syncedAchIDs, achID)
	}

	// 2. Sync leaderboards.
	existingLBList, err := client.listAllGameResources(ctx, fmt.Sprintf("/v1/gameCenterDetails/%s/gameCenterLeaderboards?limit=200", url.PathEscape(detailID)))
	if err != nil {
		return res, err
	}
	existingLBByVendor := make(map[string]ascGameResource, len(existingLBList))
	for _, item := range existingLBList {
		if vid := ascAttrString(item.Attributes, "vendorIdentifier"); vid != "" {
			existingLBByVendor[vid] = item
		}
	}

	lbIDByLogicalID := make(map[string]string, len(cfg.Leaderboards))
	syncedLBIDs := make([]string, 0, len(cfg.Leaderboards))
	for _, lb := range cfg.Leaderboards {
		lbID, err := syncASCLeaderboard(ctx, client, detailID, lb, existingLBByVendor, &res)
		if err != nil {
			return res, fmt.Errorf("App Store leaderboard %q: %w", lb.ID, err)
		}
		lbIDByLogicalID[lb.ID] = lbID
		syncedLBIDs = append(syncedLBIDs, lbID)
	}

	// 3. Sync leaderboard sets (optional).
	var syncedSetIDs []string
	if len(cfg.LeaderboardSets) > 0 {
		existingSetList, err := client.listAllGameResources(ctx, fmt.Sprintf("/v1/gameCenterDetails/%s/gameCenterLeaderboardSets?limit=200", url.PathEscape(detailID)))
		if err != nil {
			return res, err
		}
		existingSetByVendor := make(map[string]ascGameResource, len(existingSetList))
		for _, item := range existingSetList {
			if vid := ascAttrString(item.Attributes, "vendorIdentifier"); vid != "" {
				existingSetByVendor[vid] = item
			}
		}
		for _, s := range cfg.LeaderboardSets {
			setID, err := syncASCLeaderboardSet(ctx, client, detailID, s, existingSetByVendor, lbIDByLogicalID, &res)
			if err != nil {
				return res, fmt.Errorf("App Store leaderboard set %q: %w", s.ID, err)
			}
			syncedSetIDs = append(syncedSetIDs, setID)
		}
	}

	// 4. Stage unreleased Game Center items for the next App Store version review.
	if cfg.AppStore.StageReleases {
		if len(syncedAchIDs) > 0 {
			if err := syncASCGameCenterReleases(ctx, client, detailID, syncedAchIDs,
				"achievementReleases", "gameCenterAchievementReleases", "gameCenterAchievement", "gameCenterAchievements", &res); err != nil {
				return res, err
			}
		}
		if len(syncedLBIDs) > 0 {
			if err := syncASCGameCenterReleases(ctx, client, detailID, syncedLBIDs,
				"leaderboardReleases", "gameCenterLeaderboardReleases", "gameCenterLeaderboard", "gameCenterLeaderboards", &res); err != nil {
				return res, err
			}
		}
		if len(syncedSetIDs) > 0 {
			if err := syncASCGameCenterReleases(ctx, client, detailID, syncedSetIDs,
				"leaderboardSetReleases", "gameCenterLeaderboardSetReleases", "gameCenterLeaderboardSet", "gameCenterLeaderboardSets", &res); err != nil {
				return res, err
			}
		}
	}

	return res, nil
}

func syncASCAchievement(ctx context.Context, client *appStoreClient, detailID string, a resolvedGameAchievement, existing map[string]ascGameResource, res *gameServicesSyncResult) (string, error) {
	var achID string
	if cur, ok := existing[a.AppStoreVendorID]; ok {
		achID = cur.ID
		patchAttrs := map[string]any{}
		if ascAttrString(cur.Attributes, "referenceName") != a.AppStoreRefName {
			patchAttrs["referenceName"] = a.AppStoreRefName
		}
		if ascAttrInt(cur.Attributes, "points") != a.AppStorePoints {
			patchAttrs["points"] = a.AppStorePoints
		}
		if ascAttrBool(cur.Attributes, "showBeforeEarned") != a.ShowBeforeEarned {
			patchAttrs["showBeforeEarned"] = a.ShowBeforeEarned
		}
		if ascAttrBool(cur.Attributes, "repeatable") != a.Repeatable {
			patchAttrs["repeatable"] = a.Repeatable
		}
		if ascAttrBool(cur.Attributes, "archived") != a.Archived {
			patchAttrs["archived"] = a.Archived
		}
		if len(patchAttrs) > 0 {
			body := map[string]any{
				"data": map[string]any{
					"type":       "gameCenterAchievements",
					"id":         achID,
					"attributes": patchAttrs,
				},
			}
			if err := client.doJSON(ctx, http.MethodPatch, "/v1/gameCenterAchievements/"+url.PathEscape(achID), body, nil); err != nil {
				return "", err
			}
			res.AchievementsUpdated++
		} else {
			res.AchievementsUnchanged++
		}
	} else {
		body := map[string]any{
			"data": map[string]any{
				"type": "gameCenterAchievements",
				"attributes": map[string]any{
					"referenceName":    a.AppStoreRefName,
					"vendorIdentifier": a.AppStoreVendorID,
					"points":           a.AppStorePoints,
					"showBeforeEarned": a.ShowBeforeEarned,
					"repeatable":       a.Repeatable,
				},
				"relationships": map[string]any{
					"gameCenterDetail": map[string]any{
						"data": map[string]string{"type": "gameCenterDetails", "id": detailID},
					},
				},
			},
		}
		var created ascGameSingleResponse
		if err := client.doJSON(ctx, http.MethodPost, "/v1/gameCenterAchievements", body, &created); err != nil {
			return "", err
		}
		achID = created.Data.ID
		res.AchievementsCreated++
	}

	existingLocsList, err := client.listAllGameResources(ctx, fmt.Sprintf("/v1/gameCenterAchievements/%s/localizations?limit=200", url.PathEscape(achID)))
	if err != nil {
		return "", err
	}
	existingLocs := make(map[string]ascGameResource, len(existingLocsList))
	for _, loc := range existingLocsList {
		if code := ascAttrString(loc.Attributes, "locale"); code != "" {
			existingLocs[code] = loc
		}
	}

	for _, loc := range a.Locales {
		var locID string
		if cur, ok := existingLocs[loc.AppStoreLocale]; ok {
			locID = cur.ID
			patchAttrs := map[string]any{}
			if ascAttrString(cur.Attributes, "name") != loc.Name {
				patchAttrs["name"] = loc.Name
			}
			if ascAttrString(cur.Attributes, "beforeEarnedDescription") != loc.BeforeEarned {
				patchAttrs["beforeEarnedDescription"] = loc.BeforeEarned
			}
			if ascAttrString(cur.Attributes, "afterEarnedDescription") != loc.AfterEarned {
				patchAttrs["afterEarnedDescription"] = loc.AfterEarned
			}
			if len(patchAttrs) > 0 {
				body := map[string]any{
					"data": map[string]any{
						"type":       "gameCenterAchievementLocalizations",
						"id":         locID,
						"attributes": patchAttrs,
					},
				}
				if err := client.doJSON(ctx, http.MethodPatch, "/v1/gameCenterAchievementLocalizations/"+url.PathEscape(locID), body, nil); err != nil {
					return "", err
				}
				res.LocalizationsUpdated++
			} else {
				res.LocalizationsUnchanged++
			}
		} else {
			body := map[string]any{
				"data": map[string]any{
					"type": "gameCenterAchievementLocalizations",
					"attributes": map[string]any{
						"locale":                  loc.AppStoreLocale,
						"name":                    loc.Name,
						"beforeEarnedDescription": loc.BeforeEarned,
						"afterEarnedDescription":  loc.AfterEarned,
					},
					"relationships": map[string]any{
						"gameCenterAchievement": map[string]any{
							"data": map[string]string{"type": "gameCenterAchievements", "id": achID},
						},
					},
				},
			}
			var created ascGameSingleResponse
			if err := client.doJSON(ctx, http.MethodPost, "/v1/gameCenterAchievementLocalizations", body, &created); err != nil {
				return "", err
			}
			locID = created.Data.ID
			res.LocalizationsCreated++
		}

		if loc.Image != "" {
			if err := syncASCGameImage(ctx, client,
				fmt.Sprintf("/v1/gameCenterAchievementLocalizations/%s/gameCenterAchievementImage", url.PathEscape(locID)),
				"gameCenterAchievementImages", "/v1/gameCenterAchievementImages",
				"gameCenterAchievementLocalization", "gameCenterAchievementLocalizations",
				locID, loc.Image, res); err != nil {
				return "", fmt.Errorf("locale %s image: %w", loc.AppStoreLocale, err)
			}
		}
	}

	return achID, nil
}

func syncASCLeaderboard(ctx context.Context, client *appStoreClient, detailID string, lb resolvedGameLeaderboard, existing map[string]ascGameResource, res *gameServicesSyncResult) (string, error) {
	var lbID string
	scoreStart := ""
	if lb.MinScore != nil {
		scoreStart = strconv.FormatInt(*lb.MinScore, 10)
	}
	scoreEnd := ""
	if lb.MaxScore != nil {
		scoreEnd = strconv.FormatInt(*lb.MaxScore, 10)
	}

	if cur, ok := existing[lb.AppStoreVendorID]; ok {
		lbID = cur.ID
		patchAttrs := map[string]any{}
		if ascAttrString(cur.Attributes, "referenceName") != lb.AppStoreRefName {
			patchAttrs["referenceName"] = lb.AppStoreRefName
		}
		if ascAttrString(cur.Attributes, "defaultFormatter") != lb.AppStoreFormatter {
			patchAttrs["defaultFormatter"] = lb.AppStoreFormatter
		}
		if ascAttrString(cur.Attributes, "scoreSortType") != lb.AppStoreSortType {
			patchAttrs["scoreSortType"] = lb.AppStoreSortType
		}
		if ascAttrString(cur.Attributes, "submissionType") != lb.AppStoreSubmission {
			patchAttrs["submissionType"] = lb.AppStoreSubmission
		}
		if scoreStart != "" && ascAttrString(cur.Attributes, "scoreRangeStart") != scoreStart {
			patchAttrs["scoreRangeStart"] = scoreStart
		}
		if scoreEnd != "" && ascAttrString(cur.Attributes, "scoreRangeEnd") != scoreEnd {
			patchAttrs["scoreRangeEnd"] = scoreEnd
		}
		if lb.AppStoreVisibility != "" && ascAttrString(cur.Attributes, "visibility") != lb.AppStoreVisibility {
			patchAttrs["visibility"] = lb.AppStoreVisibility
		}
		if lb.RecurrenceStartDate != "" && ascAttrString(cur.Attributes, "recurrenceStartDate") != lb.RecurrenceStartDate {
			patchAttrs["recurrenceStartDate"] = lb.RecurrenceStartDate
		}
		if lb.RecurrenceDuration != "" && ascAttrString(cur.Attributes, "recurrenceDuration") != lb.RecurrenceDuration {
			patchAttrs["recurrenceDuration"] = lb.RecurrenceDuration
		}
		if lb.RecurrenceRule != "" && ascAttrString(cur.Attributes, "recurrenceRule") != lb.RecurrenceRule {
			patchAttrs["recurrenceRule"] = lb.RecurrenceRule
		}
		if ascAttrBool(cur.Attributes, "archived") != lb.Archived {
			patchAttrs["archived"] = lb.Archived
		}
		if len(patchAttrs) > 0 {
			body := map[string]any{
				"data": map[string]any{
					"type":       "gameCenterLeaderboards",
					"id":         lbID,
					"attributes": patchAttrs,
				},
			}
			if err := client.doJSON(ctx, http.MethodPatch, "/v1/gameCenterLeaderboards/"+url.PathEscape(lbID), body, nil); err != nil {
				return "", err
			}
			res.LeaderboardsUpdated++
		} else {
			res.LeaderboardsUnchanged++
		}
	} else {
		attrs := map[string]any{
			"referenceName":    lb.AppStoreRefName,
			"vendorIdentifier": lb.AppStoreVendorID,
			"defaultFormatter": lb.AppStoreFormatter,
			"scoreSortType":    lb.AppStoreSortType,
			"submissionType":   lb.AppStoreSubmission,
		}
		if scoreStart != "" {
			attrs["scoreRangeStart"] = scoreStart
		}
		if scoreEnd != "" {
			attrs["scoreRangeEnd"] = scoreEnd
		}
		if lb.AppStoreVisibility != "" {
			attrs["visibility"] = lb.AppStoreVisibility
		}
		if lb.RecurrenceStartDate != "" {
			attrs["recurrenceStartDate"] = lb.RecurrenceStartDate
			attrs["recurrenceDuration"] = lb.RecurrenceDuration
			attrs["recurrenceRule"] = lb.RecurrenceRule
		}
		body := map[string]any{
			"data": map[string]any{
				"type":       "gameCenterLeaderboards",
				"attributes": attrs,
				"relationships": map[string]any{
					"gameCenterDetail": map[string]any{
						"data": map[string]string{"type": "gameCenterDetails", "id": detailID},
					},
				},
			},
		}
		var created ascGameSingleResponse
		if err := client.doJSON(ctx, http.MethodPost, "/v1/gameCenterLeaderboards", body, &created); err != nil {
			return "", err
		}
		lbID = created.Data.ID
		res.LeaderboardsCreated++
	}

	existingLocsList, err := client.listAllGameResources(ctx, fmt.Sprintf("/v1/gameCenterLeaderboards/%s/localizations?limit=200", url.PathEscape(lbID)))
	if err != nil {
		return "", err
	}
	existingLocs := make(map[string]ascGameResource, len(existingLocsList))
	for _, loc := range existingLocsList {
		if code := ascAttrString(loc.Attributes, "locale"); code != "" {
			existingLocs[code] = loc
		}
	}

	for _, loc := range lb.Locales {
		var locID string
		if cur, ok := existingLocs[loc.AppStoreLocale]; ok {
			locID = cur.ID
			patchAttrs := map[string]any{}
			if ascAttrString(cur.Attributes, "name") != loc.Name {
				patchAttrs["name"] = loc.Name
			}
			if loc.Description != "" && ascAttrString(cur.Attributes, "description") != loc.Description {
				patchAttrs["description"] = loc.Description
			}
			if loc.Suffix != "" && ascAttrString(cur.Attributes, "formatterSuffix") != loc.Suffix {
				patchAttrs["formatterSuffix"] = loc.Suffix
			}
			if loc.SuffixSingular != "" && ascAttrString(cur.Attributes, "formatterSuffixSingular") != loc.SuffixSingular {
				patchAttrs["formatterSuffixSingular"] = loc.SuffixSingular
			}
			if len(patchAttrs) > 0 {
				body := map[string]any{
					"data": map[string]any{
						"type":       "gameCenterLeaderboardLocalizations",
						"id":         locID,
						"attributes": patchAttrs,
					},
				}
				if err := client.doJSON(ctx, http.MethodPatch, "/v1/gameCenterLeaderboardLocalizations/"+url.PathEscape(locID), body, nil); err != nil {
					return "", err
				}
				res.LocalizationsUpdated++
			} else {
				res.LocalizationsUnchanged++
			}
		} else {
			attrs := map[string]any{
				"locale": loc.AppStoreLocale,
				"name":   loc.Name,
			}
			if loc.Description != "" {
				attrs["description"] = loc.Description
			}
			if loc.Suffix != "" {
				attrs["formatterSuffix"] = loc.Suffix
			}
			if loc.SuffixSingular != "" {
				attrs["formatterSuffixSingular"] = loc.SuffixSingular
			}
			body := map[string]any{
				"data": map[string]any{
					"type":       "gameCenterLeaderboardLocalizations",
					"attributes": attrs,
					"relationships": map[string]any{
						"gameCenterLeaderboard": map[string]any{
							"data": map[string]string{"type": "gameCenterLeaderboards", "id": lbID},
						},
					},
				},
			}
			var created ascGameSingleResponse
			if err := client.doJSON(ctx, http.MethodPost, "/v1/gameCenterLeaderboardLocalizations", body, &created); err != nil {
				return "", err
			}
			locID = created.Data.ID
			res.LocalizationsCreated++
		}

		if loc.Image != "" {
			if err := syncASCGameImage(ctx, client,
				fmt.Sprintf("/v1/gameCenterLeaderboardLocalizations/%s/gameCenterLeaderboardImage", url.PathEscape(locID)),
				"gameCenterLeaderboardImages", "/v1/gameCenterLeaderboardImages",
				"gameCenterLeaderboardLocalization", "gameCenterLeaderboardLocalizations",
				locID, loc.Image, res); err != nil {
				return "", fmt.Errorf("locale %s image: %w", loc.AppStoreLocale, err)
			}
		}
	}

	return lbID, nil
}

func syncASCLeaderboardSet(ctx context.Context, client *appStoreClient, detailID string, s resolvedGameLeaderboardSet, existing map[string]ascGameResource, lbIDByLogicalID map[string]string, res *gameServicesSyncResult) (string, error) {
	desiredMembers := make([]string, 0, len(s.Leaderboards))
	for _, logicalID := range s.Leaderboards {
		if id := lbIDByLogicalID[logicalID]; id != "" {
			desiredMembers = append(desiredMembers, id)
		}
	}

	var setID string
	if cur, ok := existing[s.AppStoreVendorID]; ok {
		setID = cur.ID
		updated := false
		if ascAttrString(cur.Attributes, "referenceName") != s.AppStoreRefName {
			body := map[string]any{
				"data": map[string]any{
					"type":       "gameCenterLeaderboardSets",
					"id":         setID,
					"attributes": map[string]any{"referenceName": s.AppStoreRefName},
				},
			}
			if err := client.doJSON(ctx, http.MethodPatch, "/v1/gameCenterLeaderboardSets/"+url.PathEscape(setID), body, nil); err != nil {
				return "", err
			}
			updated = true
		}
		if len(desiredMembers) > 0 {
			existingMembers, err := client.listAllGameResources(ctx, fmt.Sprintf("/v1/gameCenterLeaderboardSets/%s/gameCenterLeaderboards?limit=200", url.PathEscape(setID)))
			if err != nil {
				return "", err
			}
			curIDs := make([]string, 0, len(existingMembers))
			for _, m := range existingMembers {
				curIDs = append(curIDs, m.ID)
			}
			if !slices.Equal(curIDs, desiredMembers) {
				relData := make([]map[string]string, 0, len(desiredMembers))
				for _, id := range desiredMembers {
					relData = append(relData, map[string]string{"type": "gameCenterLeaderboards", "id": id})
				}
				if err := client.doJSON(ctx, http.MethodPatch, fmt.Sprintf("/v1/gameCenterLeaderboardSets/%s/relationships/gameCenterLeaderboards", url.PathEscape(setID)), map[string]any{"data": relData}, nil); err != nil {
					return "", err
				}
				updated = true
			}
		}
		if updated {
			res.SetsUpdated++
		} else {
			res.SetsUnchanged++
		}
	} else {
		rels := map[string]any{
			"gameCenterDetail": map[string]any{
				"data": map[string]string{"type": "gameCenterDetails", "id": detailID},
			},
		}
		if len(desiredMembers) > 0 {
			relData := make([]map[string]string, 0, len(desiredMembers))
			for _, id := range desiredMembers {
				relData = append(relData, map[string]string{"type": "gameCenterLeaderboards", "id": id})
			}
			rels["gameCenterLeaderboards"] = map[string]any{"data": relData}
		}
		body := map[string]any{
			"data": map[string]any{
				"type": "gameCenterLeaderboardSets",
				"attributes": map[string]any{
					"referenceName":    s.AppStoreRefName,
					"vendorIdentifier": s.AppStoreVendorID,
				},
				"relationships": rels,
			},
		}
		var created ascGameSingleResponse
		if err := client.doJSON(ctx, http.MethodPost, "/v1/gameCenterLeaderboardSets", body, &created); err != nil {
			return "", err
		}
		setID = created.Data.ID
		res.SetsCreated++
	}

	existingLocsList, err := client.listAllGameResources(ctx, fmt.Sprintf("/v1/gameCenterLeaderboardSets/%s/localizations?limit=200", url.PathEscape(setID)))
	if err != nil {
		return "", err
	}
	existingLocs := make(map[string]ascGameResource, len(existingLocsList))
	for _, loc := range existingLocsList {
		if code := ascAttrString(loc.Attributes, "locale"); code != "" {
			existingLocs[code] = loc
		}
	}
	for _, loc := range s.Locales {
		var locID string
		if cur, ok := existingLocs[loc.AppStoreLocale]; ok {
			locID = cur.ID
			if ascAttrString(cur.Attributes, "name") != loc.Name {
				body := map[string]any{
					"data": map[string]any{
						"type":       "gameCenterLeaderboardSetLocalizations",
						"id":         locID,
						"attributes": map[string]any{"name": loc.Name},
					},
				}
				if err := client.doJSON(ctx, http.MethodPatch, "/v1/gameCenterLeaderboardSetLocalizations/"+url.PathEscape(locID), body, nil); err != nil {
					return "", err
				}
				res.LocalizationsUpdated++
			} else {
				res.LocalizationsUnchanged++
			}
		} else {
			body := map[string]any{
				"data": map[string]any{
					"type": "gameCenterLeaderboardSetLocalizations",
					"attributes": map[string]any{
						"locale": loc.AppStoreLocale,
						"name":   loc.Name,
					},
					"relationships": map[string]any{
						"gameCenterLeaderboardSet": map[string]any{
							"data": map[string]string{"type": "gameCenterLeaderboardSets", "id": setID},
						},
					},
				},
			}
			var created ascGameSingleResponse
			if err := client.doJSON(ctx, http.MethodPost, "/v1/gameCenterLeaderboardSetLocalizations", body, &created); err != nil {
				return "", err
			}
			locID = created.Data.ID
			res.LocalizationsCreated++
		}
		if loc.Image != "" {
			if err := syncASCGameImage(ctx, client,
				fmt.Sprintf("/v1/gameCenterLeaderboardSetLocalizations/%s/gameCenterLeaderboardSetImage", url.PathEscape(locID)),
				"gameCenterLeaderboardSetImages", "/v1/gameCenterLeaderboardSetImages",
				"gameCenterLeaderboardSetLocalization", "gameCenterLeaderboardSetLocalizations",
				locID, loc.Image, res); err != nil {
				return "", fmt.Errorf("locale %s image: %w", loc.AppStoreLocale, err)
			}
		}
	}
	return setID, nil
}

func syncASCGameImage(ctx context.Context, client *appStoreClient, getPath, resType, endpoint, relName, relType, locID, filePath string, res *gameServicesSyncResult) error {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return err
	}
	fileName := filepath.Base(filePath)
	fileSize := int64(len(data))

	var existing ascGameSingleResponse
	err = client.doJSON(ctx, http.MethodGet, getPath, nil, &existing)
	if err != nil && !isAppStoreStatus(err, http.StatusNotFound) {
		return err
	}
	if err == nil && existing.Data.ID != "" {
		state := ascAssetDeliveryState(existing.Data.Attributes)
		if state != "FAILED" && ascAttrString(existing.Data.Attributes, "fileName") == fileName && int64(ascAttrInt(existing.Data.Attributes, "fileSize")) == fileSize {
			res.ImagesUnchanged++
			return nil
		}
		if err := client.doJSON(ctx, http.MethodDelete, endpoint+"/"+url.PathEscape(existing.Data.ID), nil, nil); err != nil {
			return err
		}
	}

	reserveBody := map[string]any{
		"data": map[string]any{
			"type": resType,
			"attributes": map[string]any{
				"fileName": fileName,
				"fileSize": fileSize,
			},
			"relationships": map[string]any{
				relName: map[string]any{
					"data": map[string]string{"type": relType, "id": locID},
				},
			},
		},
	}
	var reserved struct {
		Data struct {
			ID         string `json:"id"`
			Attributes struct {
				UploadOperations []ascUploadOperation `json:"uploadOperations"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := client.doJSON(ctx, http.MethodPost, endpoint, reserveBody, &reserved); err != nil {
		return err
	}
	for _, op := range reserved.Data.Attributes.UploadOperations {
		method := op.Method
		if method == "" {
			method = http.MethodPut
		}
		end := op.Offset + op.Length
		if op.Offset < 0 || op.Length < 0 || end > fileSize {
			return fmt.Errorf("App Store Connect returned out-of-range upload chunk [%d:%d] for %s (%d bytes)", op.Offset, end, fileName, fileSize)
		}
		req, err := http.NewRequestWithContext(ctx, method, op.URL, bytes.NewReader(data[op.Offset:end]))
		if err != nil {
			return err
		}
		for _, h := range op.RequestHeaders {
			req.Header.Set(h.Name, h.Value)
		}
		resp, err := client.client().Do(req)
		if err != nil {
			return fmt.Errorf("upload %s: %w", fileName, err)
		}
		respBytes, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("upload %s failed with HTTP %d: %s", fileName, resp.StatusCode, strings.TrimSpace(string(respBytes)))
		}
	}

	// Game Center image updates commit with uploaded: true alone (no sourceFileChecksum).
	commitBody := map[string]any{
		"data": map[string]any{
			"type": resType,
			"id":   reserved.Data.ID,
			"attributes": map[string]any{
				"uploaded": true,
			},
		},
	}
	if err := client.doJSON(ctx, http.MethodPatch, endpoint+"/"+url.PathEscape(reserved.Data.ID), commitBody, nil); err != nil {
		return err
	}
	res.ImagesUploaded++
	return nil
}

func syncASCGameCenterReleases(ctx context.Context, client *appStoreClient, detailID string, itemIDs []string, listRel, releaseType, itemRelName, itemType string, res *gameServicesSyncResult) error {
	existing, err := client.listAllGameResources(ctx, fmt.Sprintf("/v1/gameCenterDetails/%s/%s?limit=200", url.PathEscape(detailID), listRel))
	if err != nil {
		return err
	}
	released := make(map[string]bool, len(existing))
	for _, r := range existing {
		if rel, ok := r.Relationships[itemRelName]; ok && rel.Data != nil && rel.Data.ID != "" {
			released[rel.Data.ID] = true
		}
	}
	for _, itemID := range itemIDs {
		if released[itemID] {
			res.ReleasesUnchanged++
			continue
		}
		body := map[string]any{
			"data": map[string]any{
				"type": releaseType,
				"relationships": map[string]any{
					"gameCenterDetail": map[string]any{
						"data": map[string]string{"type": "gameCenterDetails", "id": detailID},
					},
					itemRelName: map[string]any{
						"data": map[string]string{"type": itemType, "id": itemID},
					},
				},
			},
		}
		if err := client.doJSON(ctx, http.MethodPost, "/v1/"+releaseType, body, nil); err != nil {
			return err
		}
		res.ReleasesCreated++
	}
	return nil
}

func ascAttrString(attrs map[string]any, key string) string {
	v, _ := attrs[key].(string)
	return v
}

func ascAttrBool(attrs map[string]any, key string) bool {
	v, _ := attrs[key].(bool)
	return v
}

func ascAttrInt(attrs map[string]any, key string) int {
	switch v := attrs[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case json.Number:
		n, _ := v.Int64()
		return int(n)
	default:
		return 0
	}
}

func ascAssetDeliveryState(attrs map[string]any) string {
	m, _ := attrs["assetDeliveryState"].(map[string]any)
	state, _ := m["state"].(string)
	return state
}

// --- Google Play Games Configuration API v1configuration sync ---
// Follows Google Play Games Configuration API workflows from
// yasserstudio/gpc (MIT).

type playLocalizedString struct {
	Locale string `json:"locale"`
	Value  string `json:"value"`
}

type playLocalizedStringBundle struct {
	Translations []playLocalizedString `json:"translations,omitempty"`
}

type playAchievementConfigDetail struct {
	Kind        string                    `json:"kind,omitempty"`
	Name        playLocalizedStringBundle `json:"name"`
	Description playLocalizedStringBundle `json:"description"`
	PointValue  int                       `json:"pointValue"`
	IconURL     string                    `json:"iconUrl,omitempty"`
	SortRank    int                       `json:"sortRank,omitempty"`
}

type playAchievementConfig struct {
	Kind            string                       `json:"kind,omitempty"`
	Token           string                       `json:"token,omitempty"`
	ID              string                       `json:"id,omitempty"`
	AchievementType string                       `json:"achievementType"`
	InitialState    string                       `json:"initialState"`
	StepsToUnlock   int                          `json:"stepsToUnlock,omitempty"`
	Draft           playAchievementConfigDetail  `json:"draft"`
	Published       *playAchievementConfigDetail `json:"published,omitempty"`
}

type playAchievementConfigListResponse struct {
	Items         []playAchievementConfig `json:"items"`
	NextPageToken string                  `json:"nextPageToken"`
}

type playNumberAffixConfig struct {
	Zero  *playLocalizedStringBundle `json:"zero,omitempty"`
	One   *playLocalizedStringBundle `json:"one,omitempty"`
	Two   *playLocalizedStringBundle `json:"two,omitempty"`
	Few   *playLocalizedStringBundle `json:"few,omitempty"`
	Many  *playLocalizedStringBundle `json:"many,omitempty"`
	Other *playLocalizedStringBundle `json:"other,omitempty"`
}

type playNumberFormatConfig struct {
	NumberFormatType string                 `json:"numberFormatType"`
	NumDecimalPlaces *int                   `json:"numDecimalPlaces,omitempty"`
	CurrencyCode     string                 `json:"currencyCode,omitempty"`
	Suffix           *playNumberAffixConfig `json:"suffix,omitempty"`
}

type playLeaderboardConfigDetail struct {
	Kind        string                    `json:"kind,omitempty"`
	Name        playLocalizedStringBundle `json:"name"`
	IconURL     string                    `json:"iconUrl,omitempty"`
	SortRank    int                       `json:"sortRank,omitempty"`
	ScoreFormat playNumberFormatConfig    `json:"scoreFormat"`
}

type playLeaderboardConfig struct {
	Kind       string                       `json:"kind,omitempty"`
	Token      string                       `json:"token,omitempty"`
	ID         string                       `json:"id,omitempty"`
	ScoreOrder string                       `json:"scoreOrder"`
	ScoreMin   string                       `json:"scoreMin,omitempty"`
	ScoreMax   string                       `json:"scoreMax,omitempty"`
	Draft      playLeaderboardConfigDetail  `json:"draft"`
	Published  *playLeaderboardConfigDetail `json:"published,omitempty"`
}

type playLeaderboardConfigListResponse struct {
	Items         []playLeaderboardConfig `json:"items"`
	NextPageToken string                  `json:"nextPageToken"`
}

func newGoogleGamesConfigClientFromEnv(ctx context.Context) (*googlePlayClient, error) {
	c, err := googlePlayClientFromEnv(ctx, nil)
	if err != nil {
		return nil, err
	}
	c.baseURL = defaultGoogleGamesConfigBaseURL
	c.uploadBaseURL = defaultGoogleGamesConfigBaseURL
	return c, nil
}

func syncGooglePlayGameServices(ctx context.Context, cfg *resolvedGameServices, client *googlePlayClient) (gameServicesSyncResult, error) {
	var res gameServicesSyncResult
	if client == nil {
		var err error
		client, err = newGoogleGamesConfigClientFromEnv(ctx)
		if err != nil {
			return res, err
		}
	}
	if cred := client.credentialSummary(); cred != "" {
		note("Google Play auth: %s", cred)
	}
	res.PlayIconNotice = cfg.hasAnyPlayImage()
	gameID := cfg.GooglePlay.GameID

	// 1. Sync achievements.
	if len(cfg.Achievements) > 0 {
		remoteList, err := listPlayAchievementConfigs(ctx, client, gameID)
		if err != nil {
			return res, err
		}
		matched := map[string]bool{}
		for _, a := range cfg.Achievements {
			remote, err := matchPlayAchievement(a, remoteList, matched)
			if err != nil {
				return res, fmt.Errorf("Google Play achievement %q: %w", a.ID, err)
			}
			desired := buildPlayAchievementPayload(a, remote)
			if remote == nil {
				var created playAchievementConfig
				path := fmt.Sprintf("/games/v1configuration/applications/%s/achievements", url.PathEscape(gameID))
				if err := client.doJSON(ctx, http.MethodPost, path, desired, &created); err != nil {
					return res, fmt.Errorf("Google Play achievement %q: %w", a.ID, err)
				}
				if created.ID != "" {
					note("created Google Play achievement %q (%s)", a.ID, created.ID)
				}
				res.AchievementsCreated++
				continue
			}
			matched[remote.ID] = true
			if playAchievementEqual(desired, *remote, a.SortRank > 0) {
				res.AchievementsUnchanged++
				continue
			}
			path := fmt.Sprintf("/games/v1configuration/achievements/%s", url.PathEscape(remote.ID))
			if err := client.doJSON(ctx, http.MethodPut, path, desired, nil); err != nil {
				return res, fmt.Errorf("Google Play achievement %q (%s): %w", a.ID, remote.ID, err)
			}
			res.AchievementsUpdated++
		}
	}

	// 2. Sync leaderboards.
	if len(cfg.Leaderboards) > 0 {
		remoteList, err := listPlayLeaderboardConfigs(ctx, client, gameID)
		if err != nil {
			return res, err
		}
		matched := map[string]bool{}
		for _, lb := range cfg.Leaderboards {
			remote, err := matchPlayLeaderboard(lb, remoteList, matched)
			if err != nil {
				return res, fmt.Errorf("Google Play leaderboard %q: %w", lb.ID, err)
			}
			desired := buildPlayLeaderboardPayload(lb, remote)
			if remote == nil {
				var created playLeaderboardConfig
				path := fmt.Sprintf("/games/v1configuration/applications/%s/leaderboards", url.PathEscape(gameID))
				if err := client.doJSON(ctx, http.MethodPost, path, desired, &created); err != nil {
					return res, fmt.Errorf("Google Play leaderboard %q: %w", lb.ID, err)
				}
				if created.ID != "" {
					note("created Google Play leaderboard %q (%s)", lb.ID, created.ID)
				}
				res.LeaderboardsCreated++
				continue
			}
			matched[remote.ID] = true
			if playLeaderboardEqual(desired, *remote, lb.SortRank > 0) {
				res.LeaderboardsUnchanged++
				continue
			}
			path := fmt.Sprintf("/games/v1configuration/leaderboards/%s", url.PathEscape(remote.ID))
			if err := client.doJSON(ctx, http.MethodPut, path, desired, nil); err != nil {
				return res, fmt.Errorf("Google Play leaderboard %q (%s): %w", lb.ID, remote.ID, err)
			}
			res.LeaderboardsUpdated++
		}
	}

	return res, nil
}

func listPlayAchievementConfigs(ctx context.Context, client *googlePlayClient, gameID string) ([]playAchievementConfig, error) {
	var all []playAchievementConfig
	pageToken := ""
	for {
		q := url.Values{"maxResults": {"200"}}
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		path := fmt.Sprintf("/games/v1configuration/applications/%s/achievements?%s", url.PathEscape(gameID), q.Encode())
		var page playAchievementConfigListResponse
		if err := client.doJSON(ctx, http.MethodGet, path, nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if page.NextPageToken == "" || page.NextPageToken == pageToken {
			break
		}
		pageToken = page.NextPageToken
	}
	return all, nil
}

func listPlayLeaderboardConfigs(ctx context.Context, client *googlePlayClient, gameID string) ([]playLeaderboardConfig, error) {
	var all []playLeaderboardConfig
	pageToken := ""
	for {
		q := url.Values{"maxResults": {"200"}}
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		path := fmt.Sprintf("/games/v1configuration/applications/%s/leaderboards?%s", url.PathEscape(gameID), q.Encode())
		var page playLeaderboardConfigListResponse
		if err := client.doJSON(ctx, http.MethodGet, path, nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if page.NextPageToken == "" || page.NextPageToken == pageToken {
			break
		}
		pageToken = page.NextPageToken
	}
	return all, nil
}

func matchPlayAchievement(local resolvedGameAchievement, remoteList []playAchievementConfig, used map[string]bool) (*playAchievementConfig, error) {
	if local.PlayID != "" {
		for i := range remoteList {
			if remoteList[i].ID == local.PlayID {
				return &remoteList[i], nil
			}
		}
		return nil, fmt.Errorf("configured google_play.id %q was not found in Play Games", local.PlayID)
	}
	for i := range remoteList {
		if !used[remoteList[i].ID] && remoteList[i].ID == local.ID {
			return &remoteList[i], nil
		}
	}
	wantNames := make(map[string]string, len(local.Locales))
	for _, loc := range local.Locales {
		wantNames[loc.GooglePlayLocale] = loc.Name
	}
	var candidates []*playAchievementConfig
	for i := range remoteList {
		if used[remoteList[i].ID] {
			continue
		}
		if playLocalizedNamesMatch(wantNames, remoteList[i].Draft.Name) {
			candidates = append(candidates, &remoteList[i])
		}
	}
	if len(candidates) == 1 {
		return candidates[0], nil
	}
	if len(candidates) > 1 {
		return nil, errors.New("multiple remote Play Games achievements share this localized name; set google_play.id to disambiguate")
	}
	return nil, nil
}

func matchPlayLeaderboard(local resolvedGameLeaderboard, remoteList []playLeaderboardConfig, used map[string]bool) (*playLeaderboardConfig, error) {
	if local.PlayID != "" {
		for i := range remoteList {
			if remoteList[i].ID == local.PlayID {
				return &remoteList[i], nil
			}
		}
		return nil, fmt.Errorf("configured google_play.id %q was not found in Play Games", local.PlayID)
	}
	for i := range remoteList {
		if !used[remoteList[i].ID] && remoteList[i].ID == local.ID {
			return &remoteList[i], nil
		}
	}
	wantNames := make(map[string]string, len(local.Locales))
	for _, loc := range local.Locales {
		wantNames[loc.GooglePlayLocale] = loc.Name
	}
	var candidates []*playLeaderboardConfig
	for i := range remoteList {
		if used[remoteList[i].ID] {
			continue
		}
		if playLocalizedNamesMatch(wantNames, remoteList[i].Draft.Name) {
			candidates = append(candidates, &remoteList[i])
		}
	}
	if len(candidates) == 1 {
		return candidates[0], nil
	}
	if len(candidates) > 1 {
		return nil, errors.New("multiple remote Play Games leaderboards share this localized name; set google_play.id to disambiguate")
	}
	return nil, nil
}

func playLocalizedNamesMatch(want map[string]string, remote playLocalizedStringBundle) bool {
	if len(want) == 0 || len(remote.Translations) == 0 {
		return false
	}
	got := playBundleMap(remote)
	if reflect.DeepEqual(want, got) {
		return true
	}
	// Also match when every overlapping locale agrees on the name and at least one overlaps,
	// so adding a new locale to an existing item updates it rather than creating a duplicate.
	overlap := 0
	for locale, name := range want {
		if remoteName, ok := got[locale]; ok {
			if remoteName != name {
				return false
			}
			overlap++
		}
	}
	return overlap > 0
}

func buildPlayAchievementPayload(a resolvedGameAchievement, remote *playAchievementConfig) playAchievementConfig {
	names := make([]playLocalizedString, 0, len(a.Locales))
	descs := make([]playLocalizedString, 0, len(a.Locales))
	for _, loc := range a.Locales {
		names = append(names, playLocalizedString{Locale: loc.GooglePlayLocale, Value: loc.Name})
		descs = append(descs, playLocalizedString{Locale: loc.GooglePlayLocale, Value: loc.PlayDescription})
	}
	sortPlayTranslations(names)
	sortPlayTranslations(descs)

	cfg := playAchievementConfig{
		Kind:            "gamesConfiguration#achievementConfiguration",
		AchievementType: a.PlayType,
		InitialState:    a.PlayInitialState,
		Draft: playAchievementConfigDetail{
			Kind:        "gamesConfiguration#achievementConfigurationDetail",
			Name:        playLocalizedStringBundle{Translations: names},
			Description: playLocalizedStringBundle{Translations: descs},
			PointValue:  a.PlayPoints,
			SortRank:    a.SortRank,
		},
	}
	if a.PlayType == "INCREMENTAL" {
		cfg.StepsToUnlock = a.StepsToUnlock
	}
	if remote != nil {
		cfg.ID = remote.ID
		cfg.Token = remote.Token
		cfg.Draft.IconURL = remote.Draft.IconURL
		if cfg.Draft.SortRank == 0 {
			cfg.Draft.SortRank = remote.Draft.SortRank
		}
	}
	return cfg
}

func buildPlayLeaderboardPayload(lb resolvedGameLeaderboard, remote *playLeaderboardConfig) playLeaderboardConfig {
	names := make([]playLocalizedString, 0, len(lb.Locales))
	var suffixOne, suffixOther []playLocalizedString
	for _, loc := range lb.Locales {
		names = append(names, playLocalizedString{Locale: loc.GooglePlayLocale, Value: loc.Name})
		if loc.SuffixSingular != "" {
			suffixOne = append(suffixOne, playLocalizedString{Locale: loc.GooglePlayLocale, Value: loc.SuffixSingular})
		}
		if loc.Suffix != "" {
			suffixOther = append(suffixOther, playLocalizedString{Locale: loc.GooglePlayLocale, Value: loc.Suffix})
		}
	}
	sortPlayTranslations(names)
	sortPlayTranslations(suffixOne)
	sortPlayTranslations(suffixOther)

	format := playNumberFormatConfig{
		NumberFormatType: lb.PlayFormatType,
	}
	switch lb.PlayFormatType {
	case "NUMERIC":
		dec := lb.PlayDecimalPlaces
		format.NumDecimalPlaces = &dec
		if len(suffixOne) > 0 || len(suffixOther) > 0 {
			affix := &playNumberAffixConfig{}
			if len(suffixOne) > 0 {
				affix.One = &playLocalizedStringBundle{Translations: suffixOne}
			}
			if len(suffixOther) > 0 {
				affix.Other = &playLocalizedStringBundle{Translations: suffixOther}
			}
			format.Suffix = affix
		}
	case "CURRENCY":
		format.CurrencyCode = lb.PlayCurrencyCode
	}

	cfg := playLeaderboardConfig{
		Kind:       "gamesConfiguration#leaderboardConfiguration",
		ScoreOrder: lb.PlayScoreOrder,
		Draft: playLeaderboardConfigDetail{
			Kind:        "gamesConfiguration#leaderboardConfigurationDetail",
			Name:        playLocalizedStringBundle{Translations: names},
			SortRank:    lb.SortRank,
			ScoreFormat: format,
		},
	}
	if lb.MinScore != nil {
		cfg.ScoreMin = strconv.FormatInt(*lb.MinScore, 10)
	}
	if lb.MaxScore != nil {
		cfg.ScoreMax = strconv.FormatInt(*lb.MaxScore, 10)
	}
	if remote != nil {
		cfg.ID = remote.ID
		cfg.Token = remote.Token
		cfg.Draft.IconURL = remote.Draft.IconURL
		if cfg.Draft.SortRank == 0 {
			cfg.Draft.SortRank = remote.Draft.SortRank
		}
		if lb.MinScore == nil {
			cfg.ScoreMin = remote.ScoreMin
		}
		if lb.MaxScore == nil {
			cfg.ScoreMax = remote.ScoreMax
		}
	}
	return cfg
}

func playAchievementEqual(want, got playAchievementConfig, checkSortRank bool) bool {
	if want.AchievementType != got.AchievementType || want.InitialState != got.InitialState {
		return false
	}
	if want.AchievementType == "INCREMENTAL" && want.StepsToUnlock != got.StepsToUnlock {
		return false
	}
	if want.Draft.PointValue != got.Draft.PointValue {
		return false
	}
	if checkSortRank && want.Draft.SortRank != got.Draft.SortRank {
		return false
	}
	return reflect.DeepEqual(playBundleMap(want.Draft.Name), playBundleMap(got.Draft.Name)) &&
		reflect.DeepEqual(playBundleMap(want.Draft.Description), playBundleMap(got.Draft.Description))
}

func playLeaderboardEqual(want, got playLeaderboardConfig, checkSortRank bool) bool {
	if want.ScoreOrder != got.ScoreOrder || want.ScoreMin != got.ScoreMin || want.ScoreMax != got.ScoreMax {
		return false
	}
	if checkSortRank && want.Draft.SortRank != got.Draft.SortRank {
		return false
	}
	if !reflect.DeepEqual(playBundleMap(want.Draft.Name), playBundleMap(got.Draft.Name)) {
		return false
	}
	return playScoreFormatEqual(want.Draft.ScoreFormat, got.Draft.ScoreFormat)
}

func playScoreFormatEqual(a, b playNumberFormatConfig) bool {
	if a.NumberFormatType != b.NumberFormatType || a.CurrencyCode != b.CurrencyCode {
		return false
	}
	aDec := 0
	if a.NumDecimalPlaces != nil {
		aDec = *a.NumDecimalPlaces
	}
	bDec := 0
	if b.NumDecimalPlaces != nil {
		bDec = *b.NumDecimalPlaces
	}
	if a.NumberFormatType == "NUMERIC" && aDec != bDec {
		return false
	}
	return playAffixEqual(a.Suffix, b.Suffix)
}

func playAffixEqual(a, b *playNumberAffixConfig) bool {
	extract := func(c *playNumberAffixConfig) (one, other map[string]string) {
		if c == nil {
			return map[string]string{}, map[string]string{}
		}
		if c.One != nil {
			one = playBundleMap(*c.One)
		} else {
			one = map[string]string{}
		}
		if c.Other != nil {
			other = playBundleMap(*c.Other)
		} else {
			other = map[string]string{}
		}
		return one, other
	}
	aOne, aOther := extract(a)
	bOne, bOther := extract(b)
	return reflect.DeepEqual(aOne, bOne) && reflect.DeepEqual(aOther, bOther)
}

func playBundleMap(b playLocalizedStringBundle) map[string]string {
	m := make(map[string]string, len(b.Translations))
	for _, t := range b.Translations {
		m[t.Locale] = t.Value
	}
	return m
}

func sortPlayTranslations(list []playLocalizedString) {
	slices.SortFunc(list, func(a, b playLocalizedString) int { return cmp.Compare(a.Locale, b.Locale) })
}
