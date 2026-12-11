package main

import (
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
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/language"
)

const (
	// Store reply length limits in Unicode characters (runes).
	// App Store Connect enforces 5,970 characters; Google Play enforces 350 characters.
	appStoreReviewReplyMax   = 5970
	googlePlayReviewReplyMax = 350

	appStoreReviewPageSize   = 200
	googlePlayReviewPageSize = 100
	maxReviewPages           = 500
)

type publishReviewsEnv struct {
	appStoreClient   *appStoreClient
	googlePlayClient *googlePlayClient
	stdout           io.Writer
}

func (e publishReviewsEnv) out() io.Writer {
	if e.stdout != nil {
		return e.stdout
	}
	return os.Stdout
}

// publishReviews handles `nsgo publish reviews` and its get/reply/delete-reply subcommands.
func publishReviews(ctx context.Context, args []string) error {
	err := runPublishReviews(ctx, args, publishReviewsEnv{})
	if errors.Is(err, flag.ErrHelp) {
		os.Exit(0)
	}
	return err
}

func runPublishReviews(ctx context.Context, args []string, env publishReviewsEnv) error {
	if len(args) > 0 {
		switch args[0] {
		case "get":
			return runPublishReviewsGet(ctx, args[1:], env)
		case "reply":
			return runPublishReviewsReply(ctx, args[1:], env)
		case "delete-reply":
			return runPublishReviewsDeleteReply(ctx, args[1:], env)
		}
	}
	return runPublishReviewsList(ctx, args, env)
}

type storeReview struct {
	Store       string               `json:"store"`
	ID          string               `json:"id"`
	Rating      int                  `json:"rating"`
	Title       string               `json:"title,omitempty"`
	Body        string               `json:"body"`
	Author      string               `json:"author,omitempty"`
	CreatedAt   time.Time            `json:"createdAt"`
	Version     string               `json:"version,omitempty"`
	VersionCode int64                `json:"versionCode,omitempty"`
	Platform    string               `json:"platform,omitempty"`
	Territory   string               `json:"territory,omitempty"`
	Language    string               `json:"language,omitempty"`
	Device      string               `json:"device,omitempty"`
	OSVersion   int                  `json:"osVersion,omitempty"`
	Response    *storeReviewResponse `json:"response,omitempty"`
}

type storeReviewResponse struct {
	ID           string     `json:"id,omitempty"`
	Body         string     `json:"body"`
	LastModified *time.Time `json:"lastModified,omitempty"`
	State        string     `json:"state,omitempty"`
}

type storeReviewsOutput struct {
	Stores  []string      `json:"stores"`
	Version string        `json:"version,omitempty"`
	Count   int           `json:"count"`
	Reviews []storeReview `json:"reviews"`
}

type storeReviewReplyResult struct {
	Store        string     `json:"store"`
	ReviewID     string     `json:"reviewId"`
	ResponseID   string     `json:"responseId,omitempty"`
	Body         string     `json:"body"`
	State        string     `json:"state,omitempty"`
	LastModified *time.Time `json:"lastModified,omitempty"`
	DryRun       bool       `json:"dryRun,omitempty"`
}

type storeReviewDeleteResult struct {
	Store      string `json:"store"`
	ReviewID   string `json:"reviewId,omitempty"`
	ResponseID string `json:"responseId,omitempty"`
	Deleted    bool   `json:"deleted"`
	DryRun     bool   `json:"dryRun,omitempty"`
}

type reviewAppIdentity struct {
	appStoreAppID    string
	appStoreBundleID string
	playPackageName  string
	currentVersion   string
}

func loadReviewAppIdentity(baseDir, listingsDir string) (reviewAppIdentity, error) {
	if baseDir == "" {
		baseDir = "."
	}
	var id reviewAppIdentity
	var p *project
	if loaded, err := load(baseDir); err == nil {
		p = loaded
		id.appStoreBundleID = p.ID
		id.playPackageName = p.ID
		id.currentVersion = p.Version
	} else if !errors.Is(err, os.ErrNotExist) {
		return reviewAppIdentity{}, err
	}

	resolvedDir := resolveStoreListingsDir(listingsDir, baseDir, p)
	manifestPath := filepath.Join(resolvedDir, "listing.yaml")
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		if listingsDir == "" && errors.Is(err, os.ErrNotExist) {
			return id, nil
		}
		return reviewAppIdentity{}, fmt.Errorf("store listings: %w", err)
	}
	var manifest storeManifest
	if err := decodeStrictYAML(data, &manifest); err != nil {
		return reviewAppIdentity{}, fmt.Errorf("%s: %w", rel(manifestPath), err)
	}
	if manifest.Version != storeListingSchemaVersion {
		return reviewAppIdentity{}, fmt.Errorf("%s: version must be %d (got %d)", rel(manifestPath), storeListingSchemaVersion, manifest.Version)
	}
	if v := strings.TrimSpace(manifest.AppStore.AppID); v != "" {
		id.appStoreAppID = v
	}
	if v := strings.TrimSpace(manifest.AppStore.BundleID); v != "" {
		id.appStoreBundleID = v
	}
	if v := strings.TrimSpace(manifest.GooglePlay.PackageName); v != "" {
		id.playPackageName = v
	}
	if id.currentVersion == "" {
		id.currentVersion = strings.TrimSpace(manifest.AppStore.Version)
	}
	return id, nil
}

type reviewsListOptions struct {
	store       string
	rating      string
	version     string
	platform    string
	territory   string
	language    string
	since       string
	until       string
	unreplied   bool
	sortBy      string
	limit       int
	translateTo string
	listings    string
	asJSON      bool
}

type parsedReviewsFilter struct {
	stores      []string
	ratings     []int
	version     string
	platform    string
	territories []string
	languages   []string
	since       *time.Time
	until       *time.Time
	unreplied   bool
	sortBy      string
	limit       int
	translateTo string
}

func runPublishReviewsList(ctx context.Context, args []string, env publishReviewsEnv) error {
	fs := flag.NewFlagSet("publish reviews", flag.ContinueOnError)
	var o reviewsListOptions
	fs.StringVar(&o.store, "store", "all", "stores to query: `appstore`, `play` or `all` (or comma-separated)")
	fs.StringVar(&o.rating, "rating", "", "filter by star `ratings` (1–5), comma-separated or ranges (e.g. 1,2 or 1-2)")
	fs.StringVar(&o.version, "version", "", "filter by app `version` string, or `current` for nsgo.yaml's version")
	fs.StringVar(&o.platform, "platform", "", "filter App Store Connect version by `platform`: ios, macos, tvos or visionos")
	fs.StringVar(&o.territory, "territory", "", "filter App Store Connect reviews by `territory` codes (e.g. US,GB or USA,GBR)")
	fs.StringVar(&o.language, "language", "", "filter Google Play reviews by reviewer `language` tags (e.g. en,ja)")
	fs.StringVar(&o.since, "since", "", "include reviews on or after this `date` (YYYY-MM-DD or RFC 3339)")
	fs.StringVar(&o.until, "until", "", "include reviews on or before this `date` (YYYY-MM-DD or RFC 3339)")
	fs.BoolVar(&o.unreplied, "unreplied", false, "include only reviews without a developer reply")
	fs.StringVar(&o.sortBy, "sort", "newest", "sort order: `newest`, `oldest`, `rating` or `-rating`")
	fs.IntVar(&o.limit, "limit", 0, "maximum number of reviews to return (0 for all)")
	fs.StringVar(&o.translateTo, "translate-to", "", "translate Google Play reviews to this `language` code")
	fs.StringVar(&o.listings, "listings", "", "the store listings `directory` holding listing.yaml (optional)")
	fs.BoolVar(&o.asJSON, "json", false, "write results as JSON to standard output")
	if err := parseCommand(fs, args, 1); err != nil {
		return err
	}

	filter, err := parseReviewsFilter(o)
	if err != nil {
		return err
	}
	identity, err := loadReviewAppIdentity(fs.Arg(0), o.listings)
	if err != nil {
		return err
	}
	if strings.EqualFold(filter.version, "current") {
		if identity.currentVersion == "" {
			return errors.New("publish reviews: -version current requires a version in nsgo.yaml or store/listing.yaml")
		}
		filter.version = identity.currentVersion
	}

	// Narrow queried stores when a store-specific filter (territory or language)
	// is supplied under -store all without the other store's filter.
	queryStores := filter.stores
	if len(queryStores) > 1 {
		if len(filter.territories) > 0 && len(filter.languages) == 0 {
			note("filtering by -territory applies only to App Store Connect; skipping Google Play")
			queryStores = []string{storeTargetAppStore}
		} else if len(filter.languages) > 0 && len(filter.territories) == 0 {
			note("filtering by -language applies only to Google Play; skipping App Store Connect")
			queryStores = []string{storeTargetPlay}
		}
	}

	for _, store := range queryStores {
		switch store {
		case storeTargetAppStore:
			if identity.appStoreAppID == "" && identity.appStoreBundleID == "" {
				return errors.New("publish reviews: App Store Connect requires an app ID in nsgo.yaml or store/listing.yaml")
			}
		case storeTargetPlay:
			if identity.playPackageName == "" {
				return errors.New("publish reviews: Google Play requires a package name in nsgo.yaml or store/listing.yaml")
			}
		}
	}

	reviews := []storeReview{}
	for _, store := range queryStores {
		switch store {
		case storeTargetAppStore:
			client, err := reviewsAppStoreClient(env.appStoreClient)
			if err != nil {
				return err
			}
			got, err := listAppStoreReviews(ctx, client, identity, filter)
			if err != nil {
				return err
			}
			reviews = append(reviews, got...)
		case storeTargetPlay:
			client, err := reviewsGooglePlayClient(ctx, env.googlePlayClient)
			if err != nil {
				return err
			}
			got, err := listGooglePlayReviews(ctx, client, identity.playPackageName, filter)
			if err != nil {
				return err
			}
			reviews = append(reviews, got...)
		}
	}

	sortStoreReviews(reviews, filter.sortBy)
	if filter.limit > 0 && len(reviews) > filter.limit {
		reviews = reviews[:filter.limit]
	}

	if o.asJSON {
		return writeReviewsJSON(env.out(), storeReviewsOutput{
			Stores:  queryStores,
			Version: filter.version,
			Count:   len(reviews),
			Reviews: reviews,
		})
	}
	if len(reviews) == 0 {
		done("no matching reviews found")
		return nil
	}
	for _, r := range reviews {
		writeStoreReviewText(env.out(), r)
	}
	done("listed %d review(s) from %s", len(reviews), strings.Join(queryStores, ", "))
	return nil
}

func runPublishReviewsGet(ctx context.Context, args []string, env publishReviewsEnv) error {
	fs := flag.NewFlagSet("publish reviews get", flag.ContinueOnError)
	storeRaw := fs.String("store", "", "store to query: `appstore` or `play`")
	reviewID := fs.String("id", "", "customer review `ID`")
	translateTo := fs.String("translate-to", "", "translate a Google Play review to this `language` code")
	listings := fs.String("listings", "", "the store listings `directory` holding listing.yaml (optional)")
	asJSON := fs.Bool("json", false, "write the review as JSON to standard output")
	if err := parseCommand(fs, args, 1); err != nil {
		return err
	}
	store, err := parseSingleStoreTarget("publish reviews get", *storeRaw)
	if err != nil {
		return err
	}
	id := strings.TrimSpace(*reviewID)
	if id == "" {
		return errors.New("publish reviews get: -id is required")
	}
	if store == storeTargetAppStore && strings.TrimSpace(*translateTo) != "" {
		return errors.New("publish reviews get: -translate-to is only supported for Google Play")
	}

	var review storeReview
	switch store {
	case storeTargetAppStore:
		client, err := reviewsAppStoreClient(env.appStoreClient)
		if err != nil {
			return err
		}
		review, err = getAppStoreReview(ctx, client, id)
		if err != nil {
			return err
		}
	case storeTargetPlay:
		identity, err := loadReviewAppIdentity(fs.Arg(0), *listings)
		if err != nil {
			return err
		}
		if identity.playPackageName == "" {
			return errors.New("publish reviews get: Google Play requires a package name in nsgo.yaml or store/listing.yaml")
		}
		client, err := reviewsGooglePlayClient(ctx, env.googlePlayClient)
		if err != nil {
			return err
		}
		review, err = getGooglePlayReview(ctx, client, identity.playPackageName, id, strings.TrimSpace(*translateTo))
		if err != nil {
			return err
		}
	}

	if *asJSON {
		return writeReviewsJSON(env.out(), review)
	}
	writeStoreReviewText(env.out(), review)
	return nil
}

func runPublishReviewsReply(ctx context.Context, args []string, env publishReviewsEnv) error {
	fs := flag.NewFlagSet("publish reviews reply", flag.ContinueOnError)
	storeRaw := fs.String("store", "", "store to reply on: `appstore` or `play`")
	reviewID := fs.String("id", "", "customer review `ID`")
	text := fs.String("text", "", "developer reply `text`")
	dryRun := fs.Bool("dry-run", false, "validate the reply without sending any request")
	listings := fs.String("listings", "", "the store listings `directory` holding listing.yaml (optional)")
	asJSON := fs.Bool("json", false, "write the result as JSON to standard output")
	if err := parseCommand(fs, args, 1); err != nil {
		return err
	}
	store, err := parseSingleStoreTarget("publish reviews reply", *storeRaw)
	if err != nil {
		return err
	}
	id := strings.TrimSpace(*reviewID)
	if id == "" {
		return errors.New("publish reviews reply: -id is required")
	}
	replyText, err := validateReviewReplyText(store, *text)
	if err != nil {
		return err
	}

	var pkgName string
	if store == storeTargetPlay {
		identity, err := loadReviewAppIdentity(fs.Arg(0), *listings)
		if err != nil {
			return err
		}
		pkgName = identity.playPackageName
		if pkgName == "" {
			return errors.New("publish reviews reply: Google Play requires a package name in nsgo.yaml or store/listing.yaml")
		}
	}

	if *dryRun {
		res := storeReviewReplyResult{
			Store:    store,
			ReviewID: id,
			Body:     replyText,
			DryRun:   true,
		}
		if *asJSON {
			return writeReviewsJSON(env.out(), res)
		}
		done("dry-run: validated %s reply (%d/%d characters) for review %s",
			storeDisplayName(store), utf8.RuneCountInString(replyText), reviewReplyLimit(store), id)
		return nil
	}

	var res storeReviewReplyResult
	switch store {
	case storeTargetAppStore:
		client, err := reviewsAppStoreClient(env.appStoreClient)
		if err != nil {
			return err
		}
		res, err = replyAppStoreReview(ctx, client, id, replyText)
		if err != nil {
			return err
		}
	case storeTargetPlay:
		client, err := reviewsGooglePlayClient(ctx, env.googlePlayClient)
		if err != nil {
			return err
		}
		res, err = replyGooglePlayReview(ctx, client, pkgName, id, replyText)
		if err != nil {
			return err
		}
	}

	if *asJSON {
		return writeReviewsJSON(env.out(), res)
	}
	if res.ResponseID != "" {
		done("posted %s reply %s for review %s", storeDisplayName(store), res.ResponseID, id)
	} else {
		done("posted %s reply for review %s", storeDisplayName(store), id)
	}
	return nil
}

func runPublishReviewsDeleteReply(ctx context.Context, args []string, env publishReviewsEnv) error {
	fs := flag.NewFlagSet("publish reviews delete-reply", flag.ContinueOnError)
	storeRaw := fs.String("store", storeTargetAppStore, "store to delete the reply from: `appstore`")
	reviewID := fs.String("id", "", "customer review `ID` whose developer reply to delete")
	responseID := fs.String("response", "", "App Store Connect customer review response `ID` to delete")
	dryRun := fs.Bool("dry-run", false, "validate the deletion without sending any request")
	asJSON := fs.Bool("json", false, "write the result as JSON to standard output")
	if err := parseCommand(fs, args, 1); err != nil {
		return err
	}
	targets, err := parseStatusStoreTargets(*storeRaw)
	if err != nil {
		return err
	}
	if len(targets) != 1 || targets[0] != storeTargetAppStore {
		return errors.New("publish reviews delete-reply: only App Store Connect supports deleting review replies; use nsgo publish reviews reply to replace a Google Play reply")
	}
	revID := strings.TrimSpace(*reviewID)
	respID := strings.TrimSpace(*responseID)
	if revID == "" && respID == "" {
		return errors.New("publish reviews delete-reply: provide -response or -id")
	}
	if revID != "" && respID != "" {
		return errors.New("publish reviews delete-reply: provide -response or -id, not both")
	}

	if *dryRun {
		res := storeReviewDeleteResult{
			Store:      storeTargetAppStore,
			ReviewID:   revID,
			ResponseID: respID,
			Deleted:    false,
			DryRun:     true,
		}
		if *asJSON {
			return writeReviewsJSON(env.out(), res)
		}
		if respID != "" {
			done("dry-run: would delete App Store Connect response %s", respID)
		} else {
			done("dry-run: would delete App Store Connect response for review %s", revID)
		}
		return nil
	}

	client, err := reviewsAppStoreClient(env.appStoreClient)
	if err != nil {
		return err
	}
	if respID == "" {
		respID, err = resolveAppStoreResponseID(ctx, client, revID)
		if err != nil {
			return err
		}
	}
	if err := deleteAppStoreReviewResponse(ctx, client, respID); err != nil {
		return err
	}

	res := storeReviewDeleteResult{
		Store:      storeTargetAppStore,
		ReviewID:   revID,
		ResponseID: respID,
		Deleted:    true,
	}
	if *asJSON {
		return writeReviewsJSON(env.out(), res)
	}
	done("deleted App Store Connect response %s", respID)
	return nil
}

func parseSingleStoreTarget(cmd, raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("%s: -store is required (use appstore or play)", cmd)
	}
	targets, err := parseStatusStoreTargets(raw)
	if err != nil {
		return "", err
	}
	if len(targets) != 1 {
		return "", fmt.Errorf("%s: -store must select one store: appstore or play", cmd)
	}
	return targets[0], nil
}

func reviewReplyLimit(store string) int {
	if store == storeTargetPlay {
		return googlePlayReviewReplyMax
	}
	return appStoreReviewReplyMax
}

func storeDisplayName(store string) string {
	if store == storeTargetPlay {
		return "Google Play"
	}
	return "App Store Connect"
}

func validateReviewReplyText(store, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("publish reviews reply: -text must not be empty")
	}
	limit := reviewReplyLimit(store)
	if n := utf8.RuneCountInString(trimmed); n > limit {
		return "", fmt.Errorf("publish reviews reply: %s reply is %d characters (max %d)", storeDisplayName(store), n, limit)
	}
	return trimmed, nil
}

func parseReviewsFilter(o reviewsListOptions) (parsedReviewsFilter, error) {
	stores, err := parseStatusStoreTargets(o.store)
	if err != nil {
		return parsedReviewsFilter{}, err
	}
	ratings, err := parseReviewRatings(o.rating)
	if err != nil {
		return parsedReviewsFilter{}, err
	}
	territories, err := parseReviewTerritories(o.territory)
	if err != nil {
		return parsedReviewsFilter{}, err
	}
	languages, err := parseReviewLanguages(o.language)
	if err != nil {
		return parsedReviewsFilter{}, err
	}
	if len(stores) == 1 {
		if stores[0] == storeTargetPlay && len(territories) > 0 {
			return parsedReviewsFilter{}, errors.New("publish reviews: -territory is only supported for App Store Connect; use -language for Google Play")
		}
		if stores[0] == storeTargetAppStore && len(languages) > 0 {
			return parsedReviewsFilter{}, errors.New("publish reviews: -language is only supported for Google Play; use -territory for App Store Connect")
		}
		if stores[0] == storeTargetAppStore && strings.TrimSpace(o.translateTo) != "" {
			return parsedReviewsFilter{}, errors.New("publish reviews: -translate-to is only supported for Google Play")
		}
		if stores[0] == storeTargetPlay && strings.TrimSpace(o.platform) != "" {
			return parsedReviewsFilter{}, errors.New("publish reviews: -platform is only supported for App Store Connect")
		}
	}

	var platform string
	if strings.TrimSpace(o.platform) != "" {
		p, ok := normalizeAppStorePlatform(o.platform)
		if !ok {
			return parsedReviewsFilter{}, fmt.Errorf("publish reviews: unsupported -platform %q; use ios, macos, tvos or visionos", o.platform)
		}
		platform = p
	}

	since, err := parseReviewDate(o.since, false)
	if err != nil {
		return parsedReviewsFilter{}, fmt.Errorf("publish reviews: invalid -since %q: %w", o.since, err)
	}
	until, err := parseReviewDate(o.until, true)
	if err != nil {
		return parsedReviewsFilter{}, fmt.Errorf("publish reviews: invalid -until %q: %w", o.until, err)
	}
	if since != nil && until != nil && since.After(*until) {
		return parsedReviewsFilter{}, errors.New("publish reviews: -since must not be after -until")
	}

	sortBy := strings.TrimSpace(o.sortBy)
	if sortBy == "" {
		sortBy = "newest"
	}
	switch sortBy {
	case "newest", "oldest", "rating", "-rating":
	default:
		return parsedReviewsFilter{}, fmt.Errorf("publish reviews: unsupported -sort %q; use newest, oldest, rating or -rating", o.sortBy)
	}
	if o.limit < 0 {
		return parsedReviewsFilter{}, errors.New("publish reviews: -limit must not be negative")
	}

	return parsedReviewsFilter{
		stores:      stores,
		ratings:     ratings,
		version:     strings.TrimSpace(o.version),
		platform:    platform,
		territories: territories,
		languages:   languages,
		since:       since,
		until:       until,
		unreplied:   o.unreplied,
		sortBy:      sortBy,
		limit:       o.limit,
		translateTo: strings.TrimSpace(o.translateTo),
	}, nil
}

func parseReviewRatings(raw string) ([]int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	seen := map[int]bool{}
	var out []int
	for _, part := range splitList(raw) {
		if loStr, hiStr, ok := strings.Cut(part, "-"); ok {
			lo, err1 := strconv.Atoi(strings.TrimSpace(loStr))
			hi, err2 := strconv.Atoi(strings.TrimSpace(hiStr))
			if err1 != nil || err2 != nil || lo < 1 || hi > 5 || lo > hi {
				return nil, fmt.Errorf("publish reviews: invalid -rating %q; use integers from 1 to 5 (e.g. 1,2 or 1-2)", part)
			}
			for r := lo; r <= hi; r++ {
				if !seen[r] {
					seen[r] = true
					out = append(out, r)
				}
			}
			continue
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 1 || n > 5 {
			return nil, fmt.Errorf("publish reviews: invalid -rating %q; use integers from 1 to 5 (e.g. 1,2 or 1-2)", part)
		}
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out, nil
}

func parseReviewTerritories(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	seen := map[string]bool{}
	var out []string
	for _, part := range splitList(raw) {
		code, err := normalizeReviewAppStoreTerritory(part)
		if err != nil {
			return nil, fmt.Errorf("publish reviews: %w", err)
		}
		if !seen[code] {
			seen[code] = true
			out = append(out, code)
		}
	}
	slices.Sort(out)
	return out, nil
}

// normalizeReviewAppStoreTerritory converts ISO 3166-1 alpha-2 or alpha-3 territory codes
// (e.g. US or USA) into App Store Connect's uppercase 3-letter territory code.
func normalizeReviewAppStoreTerritory(raw string) (string, error) {
	upper := strings.ToUpper(strings.TrimSpace(raw))
	if len(upper) != 2 && len(upper) != 3 {
		return "", fmt.Errorf("invalid -territory %q; use a 2- or 3-letter ISO country code such as US or USA", raw)
	}
	region, err := language.ParseRegion(upper)
	if err != nil || !region.IsCountry() {
		return "", fmt.Errorf("invalid -territory %q; use a 2- or 3-letter ISO country code such as US or USA", raw)
	}
	iso3 := strings.ToUpper(strings.TrimSpace(region.ISO3()))
	if len(iso3) != 3 || iso3 == "ZZZ" {
		return "", fmt.Errorf("invalid -territory %q; use a 2- or 3-letter ISO country code such as US or USA", raw)
	}
	return iso3, nil
}

func parseReviewLanguages(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	seen := map[string]bool{}
	var out []string
	for _, part := range splitList(raw) {
		norm := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(part), "_", "-"))
		if norm == "" {
			continue
		}
		if !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("publish reviews: -language must name at least one language tag")
	}
	slices.Sort(out)
	return out, nil
}

func parseReviewDate(raw string, endOfDay bool) (*time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if len(raw) == len(time.DateOnly) && !strings.ContainsAny(raw, "Tt ") {
		t, err := time.Parse(time.DateOnly, raw)
		if err != nil {
			return nil, errors.New("use YYYY-MM-DD or RFC 3339 (e.g. 2026-12-01 or 2026-12-01T00:00:00Z)")
		}
		if endOfDay {
			t = t.Add(24*time.Hour - time.Nanosecond)
		}
		return &t, nil
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return nil, errors.New("use YYYY-MM-DD or RFC 3339 (e.g. 2026-12-01 or 2026-12-01T00:00:00Z)")
	}
	return new(t.UTC()), nil
}

func (f parsedReviewsFilter) matches(r storeReview) bool {
	if len(f.ratings) > 0 && !slices.Contains(f.ratings, r.Rating) {
		return false
	}
	if f.version != "" && r.Version != f.version {
		return false
	}
	if len(f.territories) > 0 && r.Store == storeTargetAppStore {
		if !slices.Contains(f.territories, strings.ToUpper(r.Territory)) {
			return false
		}
	}
	if len(f.languages) > 0 && r.Store == storeTargetPlay {
		if !matchesReviewLanguage(r.Language, f.languages) {
			return false
		}
	}
	if f.since != nil && r.CreatedAt.Before(*f.since) {
		return false
	}
	if f.until != nil && r.CreatedAt.After(*f.until) {
		return false
	}
	if f.unreplied && r.Response != nil {
		return false
	}
	return true
}

func matchesReviewLanguage(reviewLang string, filters []string) bool {
	norm := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(reviewLang), "_", "-"))
	if norm == "" {
		return false
	}
	for _, want := range filters {
		if norm == want || strings.HasPrefix(norm, want+"-") {
			return true
		}
	}
	return false
}

func sortStoreReviews(reviews []storeReview, sortBy string) {
	slices.SortStableFunc(reviews, func(a, b storeReview) int {
		switch sortBy {
		case "oldest":
			if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
				return c
			}
		case "rating":
			if c := cmp.Compare(a.Rating, b.Rating); c != 0 {
				return c
			}
			if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
				return c
			}
		case "-rating":
			if c := cmp.Compare(b.Rating, a.Rating); c != 0 {
				return c
			}
			if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
				return c
			}
		default: // newest
			if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
				return c
			}
		}
		if c := cmp.Compare(a.Store, b.Store); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
}

func reviewsAppStoreClient(client *appStoreClient) (*appStoreClient, error) {
	if client != nil {
		return client, nil
	}
	return newAppStoreClientFromEnv()
}

func reviewsGooglePlayClient(ctx context.Context, client *googlePlayClient) (*googlePlayClient, error) {
	if client != nil {
		return client, nil
	}
	client, err := newGooglePlayClientFromEnv(ctx)
	if err != nil {
		return nil, err
	}
	if cred := client.credentialSummary(); cred != "" {
		note("Google Play auth: %s", cred)
	}
	return client, nil
}

// --- App Store Connect customerReviews and customerReviewResponses ---

type ascCustomerReviewResource struct {
	Type          string                      `json:"type"`
	ID            string                      `json:"id"`
	Attributes    ascCustomerReviewAttributes `json:"attributes"`
	Relationships struct {
		Response *struct {
			Data *struct {
				Type string `json:"type"`
				ID   string `json:"id"`
			} `json:"data"`
		} `json:"response"`
	} `json:"relationships"`
}

type ascCustomerReviewAttributes struct {
	Rating           int    `json:"rating"`
	Title            string `json:"title"`
	Body             string `json:"body"`
	ReviewerNickname string `json:"reviewerNickname"`
	CreatedDate      string `json:"createdDate"`
	Territory        string `json:"territory"`
}

type ascIncludedResource struct {
	Type       string          `json:"type"`
	ID         string          `json:"id"`
	Attributes json.RawMessage `json:"attributes"`
}

type ascCustomerReviewResponseAttrs struct {
	ResponseBody     string `json:"responseBody"`
	LastModifiedDate string `json:"lastModifiedDate"`
	State            string `json:"state"`
}

type ascCustomerReviewListResponse struct {
	Data     []ascCustomerReviewResource `json:"data"`
	Included []ascIncludedResource       `json:"included"`
	Links    struct {
		Next string `json:"next"`
	} `json:"links"`
}

type ascCustomerReviewSingleResponse struct {
	Data     ascCustomerReviewResource `json:"data"`
	Included []ascIncludedResource     `json:"included"`
}

type ascCustomerReviewResponseSingle struct {
	Data struct {
		Type       string                         `json:"type"`
		ID         string                         `json:"id"`
		Attributes ascCustomerReviewResponseAttrs `json:"attributes"`
	} `json:"data"`
}

type ascAppVersionRef struct {
	id       string
	version  string
	platform string
}

func (c *appStoreClient) resolveAppStoreVersionsForReviews(ctx context.Context, appID, version, platform string) ([]ascAppVersionRef, error) {
	q := url.Values{
		"filter[versionString]": {version},
		"limit":                 {strconv.Itoa(appStoreReviewPageSize)},
	}
	if platform != "" {
		q.Set("filter[platform]", platform)
	}
	path := "/v1/apps/" + url.PathEscape(appID) + "/appStoreVersions?" + q.Encode()
	seenNext := map[string]bool{}
	var versions []ascAppVersionRef
	for page := 0; page < maxReviewPages && path != ""; page++ {
		var resp struct {
			Data  []ascResource `json:"data"`
			Links struct {
				Next string `json:"next"`
			} `json:"links"`
		}
		if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
			return nil, err
		}
		for _, item := range resp.Data {
			if item.ID == "" {
				continue
			}
			verStr, _ := item.Attributes["versionString"].(string)
			if verStr == "" {
				verStr = version
			}
			plat, _ := item.Attributes["platform"].(string)
			versions = append(versions, ascAppVersionRef{
				id:       item.ID,
				version:  verStr,
				platform: plat,
			})
		}
		nextPath, err := appStoreNextPath(c.base(), resp.Links.Next)
		if err != nil {
			return nil, err
		}
		if nextPath == "" {
			break
		}
		if seenNext[nextPath] {
			return nil, errors.New("App Store Connect returned a cyclic pagination link for appStoreVersions")
		}
		seenNext[nextPath] = true
		path = nextPath
	}
	return versions, nil
}

func listAppStoreReviews(ctx context.Context, client *appStoreClient, identity reviewAppIdentity, filter parsedReviewsFilter) ([]storeReview, error) {
	appID, err := client.resolveAppID(ctx, identity.appStoreAppID, identity.appStoreBundleID)
	if err != nil {
		return nil, err
	}

	type reviewSource struct {
		basePath string
		version  string
		platform string
	}
	var sources []reviewSource
	if filter.version != "" {
		versions, err := client.resolveAppStoreVersionsForReviews(ctx, appID, filter.version, filter.platform)
		if err != nil {
			return nil, err
		}
		for _, v := range versions {
			sources = append(sources, reviewSource{
				basePath: "/v1/appStoreVersions/" + url.PathEscape(v.id) + "/customerReviews",
				version:  v.version,
				platform: v.platform,
			})
		}
	} else {
		sources = append(sources, reviewSource{
			basePath: "/v1/apps/" + url.PathEscape(appID) + "/customerReviews",
		})
	}

	query := buildAppStoreReviewsQuery(filter)
	seenReviews := map[string]bool{}
	var out []storeReview

	for _, src := range sources {
		path := src.basePath + "?" + query.Encode()
		seenNext := map[string]bool{}
		for page := 0; page < maxReviewPages && path != ""; page++ {
			var resp ascCustomerReviewListResponse
			if err := client.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
				return nil, err
			}
			responses := indexASCReviewResponses(resp.Included)
			stopEarly := false
			for _, item := range resp.Data {
				review, err := item.toStoreReview(responses, src.version, src.platform)
				if err != nil {
					return nil, err
				}
				if filter.sortBy == "newest" && filter.since != nil && review.CreatedAt.Before(*filter.since) {
					stopEarly = true
					continue
				}
				if seenReviews[review.ID] {
					continue
				}
				if !filter.matches(review) {
					continue
				}
				seenReviews[review.ID] = true
				out = append(out, review)
				if filter.limit > 0 && len(sources) == 1 && len(out) >= filter.limit {
					return out, nil
				}
			}
			if stopEarly {
				break
			}
			nextPath, err := appStoreNextPath(client.base(), resp.Links.Next)
			if err != nil {
				return nil, err
			}
			if nextPath == "" {
				break
			}
			if seenNext[nextPath] {
				return nil, errors.New("App Store Connect returned a cyclic pagination link for customerReviews")
			}
			seenNext[nextPath] = true
			path = nextPath
		}
	}
	return out, nil
}

func buildAppStoreReviewsQuery(filter parsedReviewsFilter) url.Values {
	q := url.Values{
		"include": {"response"},
	}
	pageSize := appStoreReviewPageSize
	if filter.limit > 0 && filter.limit < pageSize && filter.since == nil && filter.until == nil {
		pageSize = filter.limit
	}
	q.Set("limit", strconv.Itoa(pageSize))
	if len(filter.ratings) > 0 {
		parts := make([]string, len(filter.ratings))
		for i, r := range filter.ratings {
			parts[i] = strconv.Itoa(r)
		}
		q.Set("filter[rating]", strings.Join(parts, ","))
	}
	if len(filter.territories) > 0 {
		q.Set("filter[territory]", strings.Join(filter.territories, ","))
	}
	if filter.unreplied {
		q.Set("exists[publishedResponse]", "false")
	}
	switch filter.sortBy {
	case "oldest":
		q.Set("sort", "createdDate")
	case "rating":
		q.Set("sort", "rating")
	case "-rating":
		q.Set("sort", "-rating")
	default:
		q.Set("sort", "-createdDate")
	}
	return q
}

func getAppStoreReview(ctx context.Context, client *appStoreClient, reviewID string) (storeReview, error) {
	path := "/v1/customerReviews/" + url.PathEscape(reviewID) + "?include=response"
	var resp ascCustomerReviewSingleResponse
	if err := client.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return storeReview{}, err
	}
	if resp.Data.ID == "" {
		return storeReview{}, fmt.Errorf("App Store Connect: review %q not found", reviewID)
	}
	responses := indexASCReviewResponses(resp.Included)
	return resp.Data.toStoreReview(responses, "", "")
}

// replyAppStoreReview creates or replaces the developer response for reviewID.
// App Store Connect uses POST /v1/customerReviewResponses for both initial replies and updates.
func replyAppStoreReview(ctx context.Context, client *appStoreClient, reviewID, replyText string) (storeReviewReplyResult, error) {
	body := map[string]any{
		"data": map[string]any{
			"type": "customerReviewResponses",
			"attributes": map[string]any{
				"responseBody": replyText,
			},
			"relationships": map[string]any{
				"review": map[string]any{
					"data": map[string]string{
						"type": "customerReviews",
						"id":   reviewID,
					},
				},
			},
		},
	}
	var resp ascCustomerReviewResponseSingle
	if err := client.doJSON(ctx, http.MethodPost, "/v1/customerReviewResponses", body, &resp); err != nil {
		return storeReviewReplyResult{}, err
	}
	var modified *time.Time
	if resp.Data.Attributes.LastModifiedDate != "" {
		if t, err := time.Parse(time.RFC3339Nano, resp.Data.Attributes.LastModifiedDate); err == nil {
			u := t.UTC()
			modified = &u
		}
	}
	outBody := resp.Data.Attributes.ResponseBody
	if outBody == "" {
		outBody = replyText
	}
	return storeReviewReplyResult{
		Store:        storeTargetAppStore,
		ReviewID:     reviewID,
		ResponseID:   resp.Data.ID,
		Body:         outBody,
		State:        resp.Data.Attributes.State,
		LastModified: modified,
	}, nil
}

func resolveAppStoreResponseID(ctx context.Context, client *appStoreClient, reviewID string) (string, error) {
	path := "/v1/customerReviews/" + url.PathEscape(reviewID) + "/response"
	var resp ascCustomerReviewResponseSingle
	if err := client.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		if ascErr, ok := errors.AsType[*appStoreError](err); ok && ascErr.StatusCode == http.StatusNotFound {
			return "", fmt.Errorf("App Store Connect: review %q has no response to delete", reviewID)
		}
		return "", err
	}
	if strings.TrimSpace(resp.Data.ID) == "" {
		return "", fmt.Errorf("App Store Connect: review %q has no response to delete", reviewID)
	}
	return resp.Data.ID, nil
}

func deleteAppStoreReviewResponse(ctx context.Context, client *appStoreClient, responseID string) error {
	return client.doJSON(ctx, http.MethodDelete, "/v1/customerReviewResponses/"+url.PathEscape(responseID), nil, nil)
}

func indexASCReviewResponses(included []ascIncludedResource) map[string]storeReviewResponse {
	if len(included) == 0 {
		return nil
	}
	out := make(map[string]storeReviewResponse, len(included))
	for _, inc := range included {
		if inc.Type != "customerReviewResponses" || inc.ID == "" {
			continue
		}
		var attrs ascCustomerReviewResponseAttrs
		if err := json.Unmarshal(inc.Attributes, &attrs); err != nil {
			continue
		}
		var modified *time.Time
		if attrs.LastModifiedDate != "" {
			if t, err := time.Parse(time.RFC3339Nano, attrs.LastModifiedDate); err == nil {
				u := t.UTC()
				modified = &u
			}
		}
		out[inc.ID] = storeReviewResponse{
			ID:           inc.ID,
			Body:         strings.TrimSpace(attrs.ResponseBody),
			LastModified: modified,
			State:        attrs.State,
		}
	}
	return out
}

func (r ascCustomerReviewResource) toStoreReview(responses map[string]storeReviewResponse, version, platform string) (storeReview, error) {
	var createdAt time.Time
	if s := strings.TrimSpace(r.Attributes.CreatedDate); s != "" {
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return storeReview{}, fmt.Errorf("App Store Connect review %q: invalid createdDate %q: %w", r.ID, s, err)
		}
		createdAt = t.UTC()
	}
	review := storeReview{
		Store:     storeTargetAppStore,
		ID:        r.ID,
		Rating:    r.Attributes.Rating,
		Title:     strings.TrimSpace(r.Attributes.Title),
		Body:      strings.TrimSpace(r.Attributes.Body),
		Author:    strings.TrimSpace(r.Attributes.ReviewerNickname),
		CreatedAt: createdAt,
		Version:   version,
		Platform:  platform,
		Territory: strings.ToUpper(strings.TrimSpace(r.Attributes.Territory)),
	}
	if r.Relationships.Response != nil && r.Relationships.Response.Data != nil && r.Relationships.Response.Data.ID != "" {
		respID := r.Relationships.Response.Data.ID
		if inc, ok := responses[respID]; ok {
			cp := inc
			review.Response = &cp
		} else {
			review.Response = &storeReviewResponse{ID: respID}
		}
	}
	return review, nil
}

// appStoreNextPath converts an App Store Connect links.next URL into a path+query
// relative to baseURL, refusing cross-origin links so credentials are never leaked.
func appStoreNextPath(baseURL, nextURL string) (string, error) {
	nextURL = strings.TrimSpace(nextURL)
	if nextURL == "" {
		return "", nil
	}
	if strings.HasPrefix(nextURL, "/") {
		return nextURL, nil
	}
	base, err := url.Parse(baseURL)
	if err != nil {
		return "", err
	}
	next, err := url.Parse(nextURL)
	if err != nil {
		return "", fmt.Errorf("App Store Connect returned invalid pagination link %q: %w", nextURL, err)
	}
	if !strings.EqualFold(next.Scheme, base.Scheme) || !strings.EqualFold(next.Host, base.Host) {
		return "", fmt.Errorf("App Store Connect pagination link host %q differs from %q", next.Host, base.Host)
	}
	return next.RequestURI(), nil
}

// --- Google Play Android Publisher reviews.list, reviews.get and reviews.reply ---

type playTimestamp struct {
	Seconds int64
	Nanos   int32
}

func (ts *playTimestamp) UnmarshalJSON(data []byte) error {
	var raw struct {
		Seconds json.RawMessage `json:"seconds"`
		Nanos   int32           `json:"nanos"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	ts.Nanos = raw.Nanos
	s := strings.TrimSpace(string(raw.Seconds))
	if s == "" || s == "null" {
		return nil
	}
	if strings.HasPrefix(s, `"`) {
		var str string
		if err := json.Unmarshal(raw.Seconds, &str); err != nil {
			return err
		}
		if strings.TrimSpace(str) == "" {
			return nil
		}
		n, err := strconv.ParseInt(strings.TrimSpace(str), 10, 64)
		if err != nil {
			return err
		}
		ts.Seconds = n
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return err
	}
	ts.Seconds = n
	return nil
}

func (ts playTimestamp) time() time.Time {
	if ts.Seconds == 0 && ts.Nanos == 0 {
		return time.Time{}
	}
	return time.Unix(ts.Seconds, int64(ts.Nanos)).UTC()
}

type playReview struct {
	ReviewID   string              `json:"reviewId"`
	AuthorName string              `json:"authorName"`
	Comments   []playReviewComment `json:"comments"`
}

type playReviewComment struct {
	UserComment      *playUserComment      `json:"userComment,omitempty"`
	DeveloperComment *playDeveloperComment `json:"developerComment,omitempty"`
}

type playUserComment struct {
	Text             string        `json:"text"`
	LastModified     playTimestamp `json:"lastModified"`
	StarRating       int           `json:"starRating"`
	ReviewerLanguage string        `json:"reviewerLanguage"`
	Device           string        `json:"device"`
	AndroidOSVersion int           `json:"androidOsVersion"`
	AppVersionCode   int64         `json:"appVersionCode"`
	AppVersionName   string        `json:"appVersionName"`
}

type playDeveloperComment struct {
	Text         string        `json:"text"`
	LastModified playTimestamp `json:"lastModified"`
}

type playReviewsListResponse struct {
	Reviews         []playReview `json:"reviews"`
	TokenPagination struct {
		NextPageToken string `json:"nextPageToken"`
	} `json:"tokenPagination"`
}

type playReviewReplyResponse struct {
	Result struct {
		ReplyText  string        `json:"replyText"`
		LastEdited playTimestamp `json:"lastEdited"`
	} `json:"result"`
}

func (r playReview) toStoreReview() storeReview {
	var user *playUserComment
	var dev *playDeveloperComment
	for i := range r.Comments {
		if user == nil && r.Comments[i].UserComment != nil {
			user = r.Comments[i].UserComment
		}
		if dev == nil && r.Comments[i].DeveloperComment != nil {
			dev = r.Comments[i].DeveloperComment
		}
	}
	out := storeReview{
		Store:  storeTargetPlay,
		ID:     r.ReviewID,
		Author: strings.TrimSpace(r.AuthorName),
	}
	if user != nil {
		out.Rating = user.StarRating
		out.Body = strings.TrimSpace(user.Text)
		out.CreatedAt = user.LastModified.time()
		out.Version = strings.TrimSpace(user.AppVersionName)
		out.VersionCode = user.AppVersionCode
		out.Language = strings.TrimSpace(user.ReviewerLanguage)
		out.Device = strings.TrimSpace(user.Device)
		out.OSVersion = user.AndroidOSVersion
	}
	if dev != nil {
		resp := &storeReviewResponse{
			Body: strings.TrimSpace(dev.Text),
		}
		if t := dev.LastModified.time(); !t.IsZero() {
			resp.LastModified = &t
		}
		out.Response = resp
	}
	return out
}

func listGooglePlayReviews(ctx context.Context, client *googlePlayClient, pkg string, filter parsedReviewsFilter) ([]storeReview, error) {
	basePath := "/androidpublisher/v3/applications/" + url.PathEscape(pkg) + "/reviews"
	seenTokens := map[string]bool{}
	seenReviews := map[string]bool{}
	var token string
	var out []storeReview

	for range maxReviewPages {
		q := url.Values{
			"maxResults": {strconv.Itoa(googlePlayReviewPageSize)},
		}
		if filter.translateTo != "" {
			q.Set("translationLanguage", filter.translateTo)
		}
		if token != "" {
			q.Set("token", token)
		}
		var resp playReviewsListResponse
		if err := client.doJSON(ctx, http.MethodGet, basePath+"?"+q.Encode(), nil, &resp); err != nil {
			return nil, err
		}
		for _, item := range resp.Reviews {
			review := item.toStoreReview()
			if review.ID != "" && seenReviews[review.ID] {
				continue
			}
			if !filter.matches(review) {
				continue
			}
			if review.ID != "" {
				seenReviews[review.ID] = true
			}
			out = append(out, review)
		}
		nextToken := strings.TrimSpace(resp.TokenPagination.NextPageToken)
		if nextToken == "" {
			break
		}
		if seenTokens[nextToken] {
			return nil, errors.New("Google Play returned a cyclic pagination token for reviews")
		}
		seenTokens[nextToken] = true
		token = nextToken
	}
	return out, nil
}

func getGooglePlayReview(ctx context.Context, client *googlePlayClient, pkg, reviewID, translateTo string) (storeReview, error) {
	path := fmt.Sprintf("/androidpublisher/v3/applications/%s/reviews/%s", url.PathEscape(pkg), url.PathEscape(reviewID))
	if translateTo != "" {
		path += "?translationLanguage=" + url.QueryEscape(translateTo)
	}
	var resp playReview
	if err := client.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return storeReview{}, err
	}
	if resp.ReviewID == "" {
		return storeReview{}, fmt.Errorf("Google Play: review %q not found", reviewID)
	}
	return resp.toStoreReview(), nil
}

func replyGooglePlayReview(ctx context.Context, client *googlePlayClient, pkg, reviewID, replyText string) (storeReviewReplyResult, error) {
	path := fmt.Sprintf("/androidpublisher/v3/applications/%s/reviews/%s:reply", url.PathEscape(pkg), url.PathEscape(reviewID))
	var resp playReviewReplyResponse
	if err := client.doJSON(ctx, http.MethodPost, path, map[string]string{"replyText": replyText}, &resp); err != nil {
		return storeReviewReplyResult{}, err
	}
	var modified *time.Time
	if t := resp.Result.LastEdited.time(); !t.IsZero() {
		modified = &t
	}
	outBody := strings.TrimSpace(resp.Result.ReplyText)
	if outBody == "" {
		outBody = replyText
	}
	return storeReviewReplyResult{
		Store:        storeTargetPlay,
		ReviewID:     reviewID,
		Body:         outBody,
		LastModified: modified,
	}, nil
}

// --- Output formatting ---

func writeReviewsJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func writeStoreReviewText(w io.Writer, r storeReview) {
	var meta []string
	meta = append(meta, fmt.Sprintf("[%s]", r.Store))
	meta = append(meta, fmt.Sprintf("%d/5", r.Rating))
	if !r.CreatedAt.IsZero() {
		meta = append(meta, r.CreatedAt.UTC().Format(time.DateOnly))
	}
	if r.Version != "" {
		meta = append(meta, "v"+r.Version)
	}
	if r.Territory != "" {
		meta = append(meta, r.Territory)
	}
	if r.Language != "" {
		meta = append(meta, r.Language)
	}
	if r.Author != "" {
		meta = append(meta, r.Author)
	}
	meta = append(meta, "id:"+r.ID)
	fmt.Fprintln(w, strings.Join(meta, "  "))
	if r.Title != "" {
		fmt.Fprintf(w, "  %s\n", r.Title)
	}
	if r.Body != "" {
		fmt.Fprintf(w, "  %s\n", r.Body)
	}
	if r.Response != nil {
		var tag []string
		if r.Response.ID != "" {
			tag = append(tag, "id:"+r.Response.ID)
		}
		if r.Response.State != "" {
			tag = append(tag, r.Response.State)
		}
		if len(tag) > 0 {
			fmt.Fprintf(w, "  reply (%s): %s\n", strings.Join(tag, ", "), r.Response.Body)
		} else {
			fmt.Fprintf(w, "  reply: %s\n", r.Response.Body)
		}
	}
}
