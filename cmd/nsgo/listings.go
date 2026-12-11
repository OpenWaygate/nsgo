package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

const (
	storeListingSchemaVersion = 1
	defaultStoreListingsDir   = "store"

	storeTargetAppStore   = "appstore"
	storeTargetPlay       = "play"
	storeTargetMicrosoft  = "microsoft"
	storeTargetSteam      = "steam"
	storeTargetAppGallery = "appgallery"
	storeTargetXiaomi     = "xiaomi"
	storeTargetOPPO       = "oppo"
	storeTargetVivo       = "vivo"
	storeTargetTapTap     = "taptap"

	// Official App Store Connect character and media limits.
	appStoreTitleMax           = 30
	appStoreSubtitleMax        = 30
	appStoreDescriptionMax     = 4000
	appStoreKeywordsMax        = 100
	appStoreReleaseNotesMax    = 4000
	appStoreWhatToTestMax      = 4000
	appStoreBetaDescriptionMax = 4000
	appStorePromotionalTextMax = 170
	appStoreMaxScreenshots     = 10
	appStoreMaxPreviews        = 3

	// Official Google Play character and media limits.
	googlePlayTitleMax            = 30
	googlePlayShortDescriptionMax = 80
	googlePlayDescriptionMax      = 4000
	googlePlayReleaseNotesMax     = 500
	googlePlayMaxScreenshots      = 8

	// Official Microsoft Store character and media limits.
	microsoftStoreTitleMax            = 200
	microsoftStoreShortTitleMax       = 40
	microsoftStoreShortDescriptionMax = 1000
	microsoftStoreDescriptionMax      = 10000
	microsoftStoreReleaseNotesMax     = 1500
	microsoftStoreMaxKeywords         = 7
	microsoftStoreKeywordMax          = 30
	microsoftStoreMaxFeatures         = 20
	microsoftStoreFeatureMax          = 200
	microsoftStoreMaxScreenshots      = 10
)

// storeManifest is the top-level store/listing.yaml file.
type storeManifest struct {
	Version        int                          `yaml:"version"`
	DefaultLocale  string                       `yaml:"default_locale"`
	AppStore       appStoreManifestConfig       `yaml:"app_store"`
	GooglePlay     googlePlayManifestConfig     `yaml:"google_play"`
	MicrosoftStore microsoftStoreManifestConfig `yaml:"microsoft_store"`
}

type microsoftStoreManifestConfig struct {
	AppID string `yaml:"app_id"`
}

type appStoreManifestConfig struct {
	BundleID            string                   `yaml:"bundle_id"`
	AppID               string                   `yaml:"app_id"`
	Platform            string                   `yaml:"platform"`
	Platforms           []string                 `yaml:"platforms"`
	Version             string                   `yaml:"version"`
	SKU                 string                   `yaml:"sku"`
	CompanyName         string                   `yaml:"company_name"`
	UserAccess          string                   `yaml:"user_access"`
	Users               []string                 `yaml:"users"`
	Copyright           string                   `yaml:"copyright"`
	PrimaryCategory     string                   `yaml:"primary_category"`
	SecondaryCategory   string                   `yaml:"secondary_category"`
	PhasedRelease       *bool                    `yaml:"phased_release"`
	ReleaseType         string                   `yaml:"release_type"`
	EarliestReleaseDate string                   `yaml:"earliest_release_date"`
	AppClip             appStoreAppClipConfig    `yaml:"app_clip"`
	FeedbackEmail       string                   `yaml:"feedback_email"`
	BetaReview          appStoreBetaReviewConfig `yaml:"beta_review"`
}

type appStoreBetaReviewConfig struct {
	ContactFirstName    string `yaml:"contact_first_name"`
	ContactLastName     string `yaml:"contact_last_name"`
	ContactEmail        string `yaml:"contact_email"`
	ContactPhone        string `yaml:"contact_phone"`
	Notes               string `yaml:"notes"`
	DemoAccountRequired *bool  `yaml:"demo_account_required"`
	DemoAccountName     string `yaml:"demo_account_name"`
}

type googlePlayManifestConfig struct {
	PackageName     string              `yaml:"package_name"`
	DefaultLanguage string              `yaml:"default_language"`
	ContactEmail    string              `yaml:"contact_email"`
	ContactWebsite  string              `yaml:"contact_website"`
	ContactPhone    string              `yaml:"contact_phone"`
	Track           string              `yaml:"track"`
	DataSafety      string              `yaml:"data_safety"`
	Testers         map[string][]string `yaml:"testers"`
	Price           rejectedYAMLField   `yaml:"price"`
	Pricing         rejectedYAMLField   `yaml:"pricing"`
	Countries       rejectedYAMLField   `yaml:"countries"`
	Territories     rejectedYAMLField   `yaml:"territories"`
}

// storeKeywords accepts either a comma-separated string or a YAML list of keywords.
type storeKeywords struct {
	Value string
	Set   bool
}

func (k *storeKeywords) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		var s string
		if err := node.Decode(&s); err != nil {
			return err
		}
		k.Value = strings.TrimSpace(s)
		k.Set = true
		return nil
	case yaml.SequenceNode:
		var list []string
		if err := node.Decode(&list); err != nil {
			return err
		}
		cleaned := make([]string, 0, len(list))
		for i, item := range list {
			item = strings.TrimSpace(item)
			if item == "" {
				return fmt.Errorf("keywords[%d]: keyword must not be empty", i)
			}
			cleaned = append(cleaned, item)
		}
		k.Value = strings.Join(cleaned, ",")
		k.Set = true
		return nil
	default:
		return errors.New("keywords must be a string or list of strings")
	}
}

// localeListingFile is a per-language store/<locale>/listing.yaml file.
type localeListingFile struct {
	Version          int                          `yaml:"version"`
	Title            string                       `yaml:"title"`
	Subtitle         string                       `yaml:"subtitle"`
	ShortDescription string                       `yaml:"short_description"`
	Description      string                       `yaml:"description"`
	Keywords         storeKeywords                `yaml:"keywords"`
	ReleaseNotes     string                       `yaml:"release_notes"`
	WhatToTest       string                       `yaml:"what_to_test"`
	BetaDescription  string                       `yaml:"beta_description"`
	PromotionalText  string                       `yaml:"promotional_text"`
	SupportURL       string                       `yaml:"support_url"`
	MarketingURL     string                       `yaml:"marketing_url"`
	PrivacyPolicyURL string                       `yaml:"privacy_policy_url"`
	VideoURL         string                       `yaml:"video_url"`
	AppStore         appStoreLocaleOverride       `yaml:"app_store"`
	GooglePlay       googlePlayLocaleOverride     `yaml:"google_play"`
	MicrosoftStore   microsoftStoreLocaleOverride `yaml:"microsoft_store"`
}

type microsoftStoreLocaleOverride struct {
	Locale           string              `yaml:"locale"`
	Title            string              `yaml:"title"`
	ShortTitle       string              `yaml:"short_title"`
	ShortDescription string              `yaml:"short_description"`
	Description      string              `yaml:"description"`
	ReleaseNotes     string              `yaml:"release_notes"`
	Keywords         storeKeywords       `yaml:"keywords"`
	Features         []string            `yaml:"features"`
	Copyright        string              `yaml:"copyright"`
	LicenseTerms     string              `yaml:"license_terms"`
	SupportContact   string              `yaml:"support_contact"`
	Screenshots      map[string][]string `yaml:"screenshots"`
}

type appStoreLocaleOverride struct {
	Locale           string                        `yaml:"locale"`
	Title            string                        `yaml:"title"`
	Subtitle         string                        `yaml:"subtitle"`
	Description      string                        `yaml:"description"`
	Keywords         storeKeywords                 `yaml:"keywords"`
	ReleaseNotes     string                        `yaml:"release_notes"`
	WhatToTest       string                        `yaml:"what_to_test"`
	BetaDescription  string                        `yaml:"beta_description"`
	FeedbackEmail    string                        `yaml:"feedback_email"`
	PromotionalText  string                        `yaml:"promotional_text"`
	SupportURL       string                        `yaml:"support_url"`
	MarketingURL     string                        `yaml:"marketing_url"`
	PrivacyPolicyURL string                        `yaml:"privacy_policy_url"`
	Screenshots      map[string][]string           `yaml:"screenshots"`
	Previews         map[string][]string           `yaml:"previews"`
	AppClip          appStoreAppClipLocaleOverride `yaml:"app_clip"`
}

type googlePlayLocaleOverride struct {
	Locale           string              `yaml:"locale"`
	Title            string              `yaml:"title"`
	ShortDescription string              `yaml:"short_description"`
	Description      string              `yaml:"description"`
	ReleaseNotes     string              `yaml:"release_notes"`
	VideoURL         string              `yaml:"video_url"`
	Screenshots      map[string][]string `yaml:"screenshots"`
	FeatureGraphic   string              `yaml:"feature_graphic"`
	Icon             string              `yaml:"icon"`
}

// storeListings holds the parsed, resolved store metadata ready for validation and upload.
type storeListings struct {
	Dir                   string
	HasListings           bool
	Manifest              storeManifest
	DataSafety            string
	Locales               []resolvedLocaleListing
	AppClipAdvanced       []resolvedAppClipAdvancedExperience
	Declarations          *appStoreDeclarations
	AppStorePricing       *appStorePricingConfig
	GooglePlayPricingFile string
}

type resolvedLocaleListing struct {
	Locale         string // Directory name (e.g. "en-US", "zh-Hans")
	Dir            string
	AppStore       appStoreLocaleData
	GooglePlay     googlePlayLocaleData
	MicrosoftStore microsoftStoreLocaleData
}

type microsoftStoreLocaleData struct {
	Locale           string
	Title            string
	ShortTitle       string
	ShortDescription string
	Description      string
	ReleaseNotes     string
	Keywords         []string
	Features         []string
	Copyright        string
	LicenseTerms     string
	SupportContact   string
	Screenshots      map[string][]string // imageType -> absolute file paths
}

type appStoreLocaleData struct {
	Locale           string
	Title            string
	Subtitle         string
	Description      string
	Keywords         string
	ReleaseNotes     string
	WhatToTest       string
	BetaDescription  string
	FeedbackEmail    string
	PromotionalText  string
	SupportURL       string
	MarketingURL     string
	PrivacyPolicyURL string
	Screenshots      map[string][]string // display type -> absolute file paths
	Previews         map[string][]string // preview type -> absolute file paths
	AppClip          appStoreAppClipLocaleData
}

type googlePlayLocaleData struct {
	Locale           string
	Title            string
	ShortDescription string
	Description      string
	ReleaseNotes     string
	VideoURL         string
	Screenshots      map[string][]string // image type -> absolute file paths
	FeatureGraphic   string              // absolute file path
	Icon             string              // absolute file path
}

// androidStoreClientSet holds injectable per-store publishers for tests while
// keeping publishOptions comparable.
type androidStoreClientSet struct {
	byStore map[string]androidStorePublisher
}

// publishOptions are nsgo publish's store listing, Microsoft Store, Android channel store and Steam flags.
type publishOptions struct {
	store          string
	listings       string
	products       string
	storeKit       string
	dryRun         bool
	platform       string
	version        string
	phasedRelease  *bool
	track          string
	target         string
	flight         string
	rollout        *float64
	androidChannel string
	releaseNotes   string
	dataSafety     string
	appPrivacy     bool
	checkRole      bool
	appleID        string
	appleProvider  string
	playRelease    playListingReleaseOptions
	steam          steamPublishFlags

	// Injectable API clients and output writer for testing store uploads.
	appStoreClient   *appStoreClient
	googlePlayClient *googlePlayClient
	microsoftClient  *microsoftStoreClient
	androidClients   *androidStoreClientSet
	appleWebClient   *appleWebClient
	appleWebOptions  appleWebClientOptions
	output           io.Writer
}

// publishWithContext validates and uploads store listings, Microsoft Store
// packages, Android channel APKs, Google Play Data safety CSVs, or Steam depots.
func publishWithContext(ctx context.Context, o publishOptions, path string) error {
	_, err := publishWithContextResult(ctx, o, path)
	return err
}

func publishWithContextResult(ctx context.Context, o publishOptions, path string) (*publishOutput, error) {
	if strings.EqualFold(strings.TrimSpace(o.store), storeTargetSteam) {
		if o.listings != "" || o.products != "" || o.storeKit != "" || o.appPrivacy || o.checkRole || o.appleID != "" || o.appleProvider != "" || o.platform != "" || o.phasedRelease != nil || o.track != "" || o.flight != "" || o.rollout != nil || o.androidChannel != "" || o.releaseNotes != "" || o.dataSafety != "" || o.playRelease != (playListingReleaseOptions{}) {
			return nil, usageError(errors.New("publish: -store steam takes -target, -output, -version, -desc, -branch, -live, -preview and -dry-run"))
		}
		return nil, publishSteam(ctx, steamPublishOptions{
			targets:           splitList(o.target),
			version:           o.version,
			dryRun:            o.dryRun,
			steamPublishFlags: o.steam,
		}, path)
	}
	if o.steam != (steamPublishFlags{}) {
		return nil, usageError(errors.New("publish: -branch, -live, -preview, -output and -desc require -store steam"))
	}
	if o.store == "" && o.listings == "" && o.products == "" && o.storeKit == "" && !o.appPrivacy && !o.checkRole && o.appleID == "" && o.appleProvider == "" && !o.dryRun && o.platform == "" && o.version == "" && o.phasedRelease == nil && o.track == "" && o.flight == "" && o.rollout == nil && o.androidChannel == "" && o.releaseNotes == "" && o.dataSafety == "" && o.playRelease == (playListingReleaseOptions{}) {
		return nil, usageError(errors.New("publish: name what to publish: -store, -listings, -products, -storekit, -app-privacy or -dry-run for store listings, products, Microsoft Store or Android channel stores, -data-safety for Google Play Data safety, -store steam for Steam depots, -target android for an App Bundle, or apple, appstore, games, ios, macos, release, reports, review, reviews, status, vitals, itch or miniprogram"))
	}
	if (o.appleID != "" || o.appleProvider != "") && !o.appPrivacy && !o.checkRole {
		return nil, usageError(errors.New("publish: -apple-id and -apple-provider require -app-privacy or -check-role"))
	}
	if o.appPrivacy && strings.TrimSpace(o.store) == "" && strings.TrimSpace(o.products) == "" && strings.TrimSpace(o.storeKit) == "" && o.dataSafety == "" && !o.checkRole {
		if o.track != "" || o.playRelease != (playListingReleaseOptions{}) {
			return nil, usageError(errors.New("publish: -track, -version-code and -changes-not-sent-for-review require Google Play"))
		}
		if o.flight != "" || o.rollout != nil || o.androidChannel != "" || o.releaseNotes != "" {
			return nil, usageError(errors.New("publish: -app-privacy standalone takes -listings, -dry-run, -apple-id and -apple-provider"))
		}
		return nil, publishStandaloneAppPrivacy(ctx, storePublishOptions{
			listingsDir:     o.listings,
			dryRun:          o.dryRun,
			appPrivacy:      true,
			appleID:         o.appleID,
			appleProvider:   o.appleProvider,
			appleWebClient:  o.appleWebClient,
			appleWebOptions: o.appleWebOptions,
		}, path)
	}
	if o.dataSafety != "" && o.store == "" && o.listings == "" && o.products == "" && o.storeKit == "" && !o.appPrivacy && o.appleID == "" && o.appleProvider == "" && o.platform == "" && o.version == "" && o.phasedRelease == nil && o.track == "" && o.flight == "" && o.rollout == nil && o.androidChannel == "" && o.releaseNotes == "" && o.playRelease == (playListingReleaseOptions{}) {
		return nil, publishPlayDataSafety(ctx, o, path)
	}
	var targets []string
	var err error
	storeKitOnly := strings.TrimSpace(o.storeKit) != "" && strings.TrimSpace(o.store) == "" && strings.TrimSpace(o.listings) == "" && strings.TrimSpace(o.track) == "" && o.playRelease == (playListingReleaseOptions{}) && o.dataSafety == "" && !o.appPrivacy && o.flight == "" && o.rollout == nil && o.androidChannel == "" && o.releaseNotes == ""
	switch {
	case storeKitOnly:
		targets = []string{storeTargetAppStore}
	case strings.TrimSpace(o.products) != "" && strings.TrimSpace(o.store) == "":
		targets = inferProductsStores(o.products, path, o.appStoreClient != nil, o.googlePlayClient != nil)
	default:
		targets, err = parseStoreTargets(o.store)
		if err != nil {
			return nil, err
		}
	}
	if o.appPrivacy && !slices.Contains(targets, storeTargetAppStore) {
		return nil, usageError(errors.New("publish: -app-privacy requires App Store (omit -store or include appstore in -store)"))
	}
	if o.checkRole && !slices.Contains(targets, storeTargetAppStore) {
		return nil, usageError(errors.New("publish: -check-role requires App Store (omit -store or include appstore in -store)"))
	}
	if strings.TrimSpace(o.storeKit) != "" && !slices.Contains(targets, storeTargetAppStore) {
		return nil, usageError(errors.New("publish: -storekit requires App Store Connect (-store appstore)"))
	}
	if strings.TrimSpace(o.products) != "" && !slices.Contains(targets, storeTargetAppStore) && !slices.Contains(targets, storeTargetPlay) {
		return nil, usageError(errors.New("publish: -products requires App Store Connect (-store appstore) or Google Play (-store play)"))
	}
	var listingTargets, channelTargets []string
	var wantMicrosoft bool
	for _, t := range targets {
		switch {
		case t == storeTargetMicrosoft:
			wantMicrosoft = true
		case isAndroidChannelStore(t):
			channelTargets = append(channelTargets, t)
		default:
			listingTargets = append(listingTargets, t)
		}
	}
	if !wantMicrosoft {
		if o.flight != "" {
			return nil, usageError(errors.New("publish: -flight requires -store microsoft"))
		}
		if o.rollout != nil {
			return nil, usageError(errors.New("publish: -rollout requires -target android or -store microsoft"))
		}
	}
	if (o.androidChannel != "" || o.releaseNotes != "") && len(channelTargets) == 0 {
		return nil, usageError(errors.New("publish: -android-channel and -release-notes require an Android channel store (appgallery, xiaomi, oppo, vivo or taptap)"))
	}
	if len(listingTargets) == 0 {
		if wantMicrosoft && len(channelTargets) == 0 {
			if o.playRelease != (playListingReleaseOptions{}) {
				return nil, usageError(errors.New("publish: -version-code and -changes-not-sent-for-review require Google Play"))
			}
			if o.platform != "" || o.version != "" || o.phasedRelease != nil || o.track != "" || o.dataSafety != "" {
				return nil, usageError(errors.New("publish: -platform, -version and -track do not apply to -store microsoft"))
			}
		} else {
			if o.platform != "" || o.version != "" || o.phasedRelease != nil || o.track != "" || o.dataSafety != "" || o.playRelease.versionCode != "" {
				return nil, usageError(errors.New("publish: -platform, -version, -track and -version-code apply only to appstore and play store listings"))
			}
		}
	}
	if len(listingTargets) > 0 && len(channelTargets) > 0 && strings.EqualFold(filepath.Ext(path), ".apk") {
		return nil, usageError(errors.New("publish: cannot pass an .apk file when also publishing appstore or play listings"))
	}
	var out *publishOutput
	if len(listingTargets) > 0 {
		var err error
		out, err = publishStoreListingsResult(ctx, storePublishOptions{
			stores:           listingTargets,
			listingsDir:      o.listings,
			productsFile:     o.products,
			storeKitOut:      o.storeKit,
			storeKitOnly:     storeKitOnly,
			dryRun:           o.dryRun,
			platform:         o.platform,
			version:          o.version,
			phasedRelease:    o.phasedRelease,
			track:            o.track,
			dataSafety:       o.dataSafety,
			appPrivacy:       o.appPrivacy,
			checkRole:        o.checkRole,
			appleID:          o.appleID,
			appleProvider:    o.appleProvider,
			playRelease:      o.playRelease,
			appStoreClient:   o.appStoreClient,
			googlePlayClient: o.googlePlayClient,
			appleWebClient:   o.appleWebClient,
			appleWebOptions:  o.appleWebOptions,
			out:              o.output,
		}, path)
		if err != nil {
			return out, err
		}
	}
	if wantMicrosoft {
		if err := publishMicrosoftStore(ctx, microsoftPublishOptions{
			listingsDir: o.listings,
			flight:      o.flight,
			rollout:     o.rollout,
			dryRun:      o.dryRun,
			client:      o.microsoftClient,
			output:      o.output,
		}, path); err != nil {
			return out, err
		}
	}
	if len(channelTargets) > 0 {
		var clients map[string]androidStorePublisher
		if o.androidClients != nil {
			clients = o.androidClients.byStore
		}
		if err := publishAndroidChannelStores(ctx, androidStorePublishOptions{
			stores:       channelTargets,
			channel:      o.androidChannel,
			listingsDir:  o.listings,
			releaseNotes: o.releaseNotes,
			dryRun:       o.dryRun,
			skipSubmit:   o.playRelease.changesNotSentForReview,
			clients:      clients,
		}, path); err != nil {
			return out, err
		}
	}
	return out, nil
}

// storePublishOptions configures a store listing and products publish run.
type storePublishOptions struct {
	stores        []string
	listingsDir   string
	productsFile  string
	storeKitOut   string
	storeKitOnly  bool
	dryRun        bool
	platform      string
	version       string
	phasedRelease *bool
	track         string
	dataSafety    string
	appPrivacy    bool
	checkRole     bool
	appleID       string
	appleProvider string
	playRelease   playListingReleaseOptions

	// Injectable API clients for testing.
	appStoreClient      *appStoreClient
	googlePlayClient    *googlePlayClient
	webAgreements       *appleWebAgreementsClient
	webAgreementsStrict bool
	appleWebClient      *appleWebClient
	appleWebOptions     appleWebClientOptions
	out                 io.Writer
}

func publishStandaloneAppPrivacy(ctx context.Context, o storePublishOptions, path string) error {
	var p *project
	baseDir := path
	if baseDir == "" {
		baseDir = "."
	}
	loaded, err := load(baseDir)
	if err == nil {
		p = loaded
	} else if !errors.Is(err, os.ErrNotExist) {
		return validationError(err)
	}

	listingsDir := resolveStoreListingsDir(o.listingsDir, baseDir, p)
	decl, err := loadAppPrivacyDetailsFromDir(listingsDir)
	if err != nil {
		return validationError(err)
	}

	var appID, bundleID string
	if p != nil {
		bundleID = strings.TrimSpace(p.ID)
	}
	manifestPath := filepath.Join(listingsDir, "listing.yaml")
	if data, err := os.ReadFile(manifestPath); err == nil {
		var manifest storeManifest
		if err := decodeStrictYAML(data, &manifest); err != nil {
			return validationError(fmt.Errorf("%s: %w", rel(manifestPath), err))
		}
		if id := strings.TrimSpace(manifest.AppStore.AppID); id != "" {
			appID = id
		}
		if bid := strings.TrimSpace(manifest.AppStore.BundleID); bid != "" {
			bundleID = bid
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return validationError(fmt.Errorf("%s: %w", rel(manifestPath), err))
	}
	if appID == "" && bundleID == "" {
		return validationError(errors.New("publish: -app-privacy needs app_store.app_id or app_store.bundle_id in listing.yaml, or id in nsgo.yaml"))
	}

	return publishAppStorePrivacy(ctx, appPrivacyPublishOptions{
		declaration:   decl,
		appID:         appID,
		bundleID:      bundleID,
		appleID:       o.appleID,
		appleProvider: o.appleProvider,
		dryRun:        o.dryRun,
		webClient:     o.appleWebClient,
		webOptions:    o.appleWebOptions,
	})
}

// inferProductsStores inspects a standalone products.yaml file (when -products
// is passed without -store) to decide whether it targets App Store Connect,
// Google Play, or both.
func inferProductsStores(productsFlag, path string, hasAppStoreClient, hasPlayClient bool) []string {
	baseDir := path
	if baseDir == "" {
		baseDir = "."
	}
	candidate := strings.TrimSpace(productsFlag)
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(baseDir, candidate)
	}
	hasASC, hasPlay := inspectProductsCatalogStores(candidate)
	switch {
	case hasASC && hasPlay:
		return []string{storeTargetAppStore, storeTargetPlay}
	case hasASC:
		return []string{storeTargetAppStore}
	case hasPlay:
		return []string{storeTargetPlay}
	case hasPlayClient && !hasAppStoreClient:
		return []string{storeTargetPlay}
	default:
		return []string{storeTargetAppStore}
	}
}

func inspectProductsCatalogStores(path string) (hasAppStore, hasPlay bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, false
	}
	var doc map[string]yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return false, false
	}
	nonEmpty := func(key string) bool {
		n, ok := doc[key]
		if !ok || n.Kind == 0 || n.Tag == "!!null" {
			return false
		}
		if n.Kind == yaml.SequenceNode || n.Kind == yaml.MappingNode {
			return len(n.Content) > 0
		}
		return strings.TrimSpace(n.Value) != ""
	}
	hasAppStore = nonEmpty("app_store") || nonEmpty("products") || nonEmpty("subscription_groups")
	hasPlay = nonEmpty("google_play") || nonEmpty("one_time_products") || nonEmpty("subscriptions")
	// Note: an App Store catalog may carry google_play.package_name for shared
	// compatibility without declaring any Play products or subscriptions; only
	// treat it as targeting Play when Play products/subscriptions exist or no
	// App Store products exist.
	if hasAppStore && !nonEmpty("one_time_products") && !nonEmpty("subscriptions") {
		hasPlay = false
	}
	if hasPlay && !nonEmpty("products") && !nonEmpty("subscription_groups") {
		hasAppStore = false
	}
	return hasAppStore, hasPlay
}

// publishStoreListings loads, validates, and uploads text-based store listings
// to App Store Connect and/or Google Play. Validation always completes before
// credentials are read or any upload HTTP request is sent.
func publishStoreListings(ctx context.Context, o storePublishOptions, path string) error {
	_, err := publishStoreListingsResult(ctx, o, path)
	return err
}

func publishStoreListingsResult(ctx context.Context, o storePublishOptions, path string) (*publishOutput, error) {
	if o.phasedRelease != nil && !slices.Contains(o.stores, storeTargetAppStore) {
		return nil, usageError(errors.New("publish: -phased-release requires App Store Connect"))
	}
	if o.playRelease != (playListingReleaseOptions{}) && !slices.Contains(o.stores, storeTargetPlay) {
		return nil, usageError(errors.New("publish: -version-code and -changes-not-sent-for-review require Google Play"))
	}
	if o.dataSafety != "" && !slices.Contains(o.stores, storeTargetPlay) {
		return nil, usageError(errors.New("publish: -data-safety requires Google Play"))
	}
	var p *project
	baseDir := path
	if baseDir == "" {
		baseDir = "."
	}
	loaded, err := load(baseDir)
	if err == nil {
		p = loaded
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, validationError(err)
	}

	listingsDir := resolveStoreListingsDir(o.listingsDir, baseDir, p)
	wantAppStore := slices.Contains(o.stores, storeTargetAppStore)
	wantPlay := slices.Contains(o.stores, storeTargetPlay)
	explicitProducts := strings.TrimSpace(o.productsFile) != ""
	productsPath := resolveStoreProductsPath(o.productsFile, listingsDir, baseDir, p)

	listingFlagsSet := o.listingsDir != "" || o.platform != "" || o.version != "" || o.phasedRelease != nil || o.track != "" || o.dataSafety != "" || o.playRelease != (playListingReleaseOptions{})
	onlyPlay := len(o.stores) == 1 && o.stores[0] == storeTargetPlay
	if onlyPlay && explicitProducts && !listingFlagsSet {
		_, err := publishPlayProducts(ctx, productsPath, p, peekPlayListingPackage(listingsDir), o.dryRun, o.googlePlayClient)
		return nil, err
	}
	if onlyPlay && !explicitProducts && !listingFlagsSet {
		if _, err := os.Stat(filepath.Join(listingsDir, "listing.yaml")); errors.Is(err, os.ErrNotExist) {
			if info, perr := os.Stat(productsPath); perr == nil && !info.IsDir() {
				_, err := publishPlayProducts(ctx, productsPath, p, "", o.dryRun, o.googlePlayClient)
				return nil, err
			}
		}
	}

	var decl *appStoreDeclarations
	if wantAppStore && !o.storeKitOnly {
		decl, err = loadOptionalAppStoreDeclarations(listingsDir)
		if err != nil {
			return nil, validationError(err)
		}
	}

	var ascProductsPath string
	var hasASCProducts bool
	if wantAppStore || o.storeKitOut != "" {
		ascProductsPath, hasASCProducts, err = resolveProductsFilePath(o.productsFile, listingsDir, p)
		if err != nil {
			return nil, validationError(err)
		}
		if hasASCProducts && !explicitProducts && o.storeKitOut == "" {
			hasASC, hasPlay := inspectProductsCatalogStores(ascProductsPath)
			if !hasASC && hasPlay {
				hasASCProducts = false
			}
		}
	}

	var listings *storeListings
	if o.storeKitOnly {
		absDir, absErr := filepath.Abs(listingsDir)
		if absErr != nil {
			return nil, absErr
		}
		listings = &storeListings{Dir: absDir, HasListings: false}
		if p != nil {
			listings.Manifest.AppStore.BundleID = p.ID
			listings.Manifest.AppStore.Version = p.Version
		}
		if listings.Manifest.AppStore.Platform == "" {
			listings.Manifest.AppStore.Platform = "ios"
		}
	} else {
		listings, err = loadStoreListings(listingsDir, p)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) && len(o.stores) == 1 && o.stores[0] == storeTargetAppStore && (decl != nil || hasASCProducts) {
				absDir, absErr := filepath.Abs(listingsDir)
				if absErr != nil {
					return nil, absErr
				}
				listings = &storeListings{
					Dir:          absDir,
					HasListings:  false,
					Declarations: decl,
				}
				if p != nil {
					listings.Manifest.AppStore.BundleID = p.ID
					listings.Manifest.AppStore.Version = p.Version
				}
				if listings.Manifest.AppStore.Platform == "" {
					listings.Manifest.AppStore.Platform = "ios"
				}
			} else {
				return nil, err
			}
		} else {
			listings.HasListings = true
			listings.Declarations = decl
		}
	}
	if o.platform != "" {
		listings.Manifest.AppStore.Platform = o.platform
	}
	if o.version != "" {
		listings.Manifest.AppStore.Version = o.version
	}
	if o.phasedRelease != nil {
		listings.Manifest.AppStore.PhasedRelease = o.phasedRelease
	}
	if o.track != "" {
		listings.Manifest.GooglePlay.Track = o.track
	}
	if o.playRelease.versionCode != "" {
		hasNotes := slices.ContainsFunc(listings.Locales, func(loc resolvedLocaleListing) bool {
			return loc.GooglePlay.ReleaseNotes != ""
		})
		if strings.TrimSpace(listings.Manifest.GooglePlay.Track) == "" || !hasNotes {
			return nil, validationError(errors.New("publish: -version-code requires a Google Play track and localized release notes"))
		}
	}

	if listings.HasListings {
		if err := listings.validate(o.stores); err != nil {
			return nil, err
		}
	} else if decl != nil && strings.TrimSpace(listings.Manifest.AppStore.BundleID) == "" && strings.TrimSpace(listings.Manifest.AppStore.AppID) == "" {
		return nil, validationError(fmt.Errorf("%s: app bundle ID is required (set id in nsgo.yaml or app_store.bundle_id in store/listing.yaml)", rel(decl.Path)))
	}

	var ascProducts *resolvedProductsCatalog
	if hasASCProducts {
		appDir := baseDir
		if p != nil && p.Dir != "" {
			appDir = p.Dir
		}
		var manifest *storeManifest
		if listings.HasListings {
			manifest = &listings.Manifest
		}
		storeRoot := listingsDir
		if explicitProducts {
			storeRoot = filepath.Dir(ascProductsPath)
		}
		ascProducts, err = loadProductsCatalog(ascProductsPath, storeRoot, appDir, p, manifest)
		if err != nil {
			return nil, validationError(err)
		}
		if o.platform != "" {
			ascProducts.Platform = o.platform
		}
		if o.version != "" {
			ascProducts.Version = o.version
		}
		if err := ascProducts.validate(); err != nil {
			return nil, validationError(err)
		}
	} else if o.storeKitOut != "" {
		return nil, validationError(fmt.Errorf("publish: -storekit requires %s (or -products FILE)", defaultProductsFileName))
	}

	if o.storeKitOut != "" && ascProducts != nil {
		if o.dryRun {
			detail("+ storekit: would write %s", rel(o.storeKitOut))
		} else {
			if err := writeStoreKitConfiguration(ascProducts, o.storeKitOut); err != nil {
				return nil, err
			}
			done("wrote StoreKit configuration %s", rel(o.storeKitOut))
		}
		if o.storeKitOnly {
			return nil, nil
		}
	}

	dirLocales := make([]string, len(listings.Locales))
	for i, loc := range listings.Locales {
		dirLocales[i] = loc.Locale
	}
	result := &listingsResult{
		Dir:     rel(listings.Dir),
		Stores:  slices.Clone(o.stores),
		Locales: dirLocales,
	}
	out := &publishOutput{
		SchemaVersion: publishJSONSchemaVersion,
		OK:            true,
		Command:       "publish listings",
		Action:        "upload",
		DryRun:        o.dryRun,
		Listings:      result,
	}

	var dataSafety *playDataSafety
	var playProductsCatalog *storeProductsCatalog
	if wantPlay {
		dataSafety, err = resolveAndLoadPlayDataSafety(o.dataSafety, listings.DataSafety, listings.Dir, baseDir, p)
		if err != nil {
			return nil, validationError(err)
		}
		haveProducts := explicitProducts
		if !haveProducts {
			if info, statErr := os.Stat(productsPath); statErr == nil && !info.IsDir() {
				haveProducts = true
			}
		}
		if haveProducts {
			hasASC, hasPlay := inspectProductsCatalogStores(productsPath)
			if explicitProducts || hasPlay || !hasASC {
				cat, catErr := loadStoreProducts(productsPath, p, listings.Manifest.GooglePlay.PackageName)
				if catErr != nil {
					return nil, validationError(catErr)
				}
				if valErr := validatePlayProducts(cat); valErr != nil {
					return nil, validationError(valErr)
				}
				playProductsCatalog = cat
			}
		}
	}

	var privacyDecl *appPrivacyDeclaration
	if o.appPrivacy {
		privacyDecl, err = loadAppPrivacyDetailsFromDir(listings.Dir)
		if err != nil {
			return nil, validationError(err)
		}
	}

	if o.checkRole && slices.Contains(o.stores, storeTargetAppStore) {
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
		out.Action = "validate"
		if slices.Contains(o.stores, storeTargetAppStore) && listings.HasListings {
			platform, _ := normalizeAppStorePlatform(listings.Manifest.AppStore.Platform)
			ascLocales := make([]string, len(listings.Locales))
			for i, loc := range listings.Locales {
				ascLocales[i] = loc.AppStore.Locale
			}
			result.AppStore = &appStoreListingsResult{
				AppID:    strings.TrimSpace(listings.Manifest.AppStore.AppID),
				BundleID: listings.Manifest.AppStore.BundleID,
				Platform: platform,
				Version:  listings.Manifest.AppStore.Version,
				Locales:  ascLocales,
				Planned:  planAppStoreListings(listings),
			}
		}
		if slices.Contains(o.stores, storeTargetPlay) {
			playLocales := make([]string, len(listings.Locales))
			for i, loc := range listings.Locales {
				playLocales[i] = loc.GooglePlay.Locale
			}
			var versionCodes []string
			if o.playRelease.versionCode != "" {
				versionCodes = []string{o.playRelease.versionCode}
			}
			result.GooglePlay = &googlePlayListingsResult{
				Package:                 listings.Manifest.GooglePlay.PackageName,
				Committed:               false,
				Track:                   strings.TrimSpace(listings.Manifest.GooglePlay.Track),
				VersionCodes:            versionCodes,
				ChangesNotSentForReview: o.playRelease.changesNotSentForReview,
				Locales:                 playLocales,
				Planned:                 planGooglePlayListings(listings),
			}
		}
		if listings.HasListings {
			ascVerRes, plans, err := planStoreListingsDryRun(ctx, listings, o)
			if err != nil {
				return out, err
			}
			if ascVerRes != nil {
				platform, _ := normalizeAppStorePlatform(listings.Manifest.AppStore.Platform)
				if result.AppStore != nil && ascVerRes.Version != nil {
					result.AppStore.VersionID = ascVerRes.Version.ID
				}
				if ascVerRes.Version != nil && ascVerRes.RenameFrom != "" {
					writeDryRunNote(o.out, "dry-run: would reuse existing App Store %s version %s (%s) and update version string to %s",
						platform, ascVerRes.RenameFrom, ascVerRes.Version.ID, listings.Manifest.AppStore.Version)
				}
				if ascVerRes.IsInitialRelease && hasAppStoreReleaseNotes(listings) {
					writeDryRunNote(o.out, "dry-run: initial App Store %s release has no prior released version; would omit whatsNew (release_notes)", platform)
					if result.AppStore != nil {
						for i := range result.AppStore.Planned {
							result.AppStore.Planned[i].HasReleaseNotes = false
							result.AppStore.Planned[i].Fields = slices.DeleteFunc(result.AppStore.Planned[i].Fields, func(f string) bool {
								return f == "release_notes"
							})
						}
					}
				}
			}
			printMediaPlans(o.out, plans)
			done("validated %d store listing locale(s) for %s (%s)", len(listings.Locales), strings.Join(o.stores, ", "), rel(listings.Dir))
		}
		if dataSafety != nil {
			done("validated Google Play Data safety declaration (%s, %d row(s))", rel(dataSafety.Path), dataSafety.Rows)
		}
		if playProductsCatalog != nil {
			if _, err := publishPlayProducts(ctx, productsPath, p, listings.Manifest.GooglePlay.PackageName, true, o.googlePlayClient); err != nil {
				return out, err
			}
		}
		if listings.AppStorePricing != nil && wantAppStore {
			if err := dryRunAppStorePricing(ctx, listings, o.appStoreClient); err != nil {
				return out, err
			}
		}
		if wantAppStore && listings.Declarations != nil {
			client := o.appStoreClient
			if client == nil {
				if _, _, _, err := appStoreCredentialsFromEnv(); err == nil {
					client, err = newAppStoreClientFromEnv()
					if err != nil {
						return out, err
					}
				}
			}
			if client != nil {
				changes, err := syncAppStoreDeclarations(ctx, client, listings.Manifest.AppStore.AppID, listings.Manifest.AppStore.BundleID, "", listings.Declarations, true)
				if err != nil {
					return out, err
				}
				reportAppStoreDeclarationsSync(listings.Declarations.Path, changes, true)
			} else {
				done("validated App Store declarations (%s)", rel(listings.Declarations.Path))
			}
		}
		if ascProducts != nil && wantAppStore {
			rep, err := syncAppStoreProducts(ctx, ascProducts, o.appStoreClient, true)
			if err != nil {
				return out, err
			}
			printProductsSyncReport(ascProducts, rep)
		}
		if o.appPrivacy {
			if err := publishAppStorePrivacy(ctx, appPrivacyPublishOptions{
				declaration:   privacyDecl,
				appID:         listings.Manifest.AppStore.AppID,
				bundleID:      listings.Manifest.AppStore.BundleID,
				appleID:       o.appleID,
				appleProvider: o.appleProvider,
				dryRun:        true,
				webClient:     o.appleWebClient,
				webOptions:    o.appleWebOptions,
			}); err != nil {
				return out, err
			}
		}
		return out, nil
	}

	var resolvedAppID string
	for _, store := range o.stores {
		switch store {
		case storeTargetAppStore:
			webClient := o.webAgreements
			strict := o.webAgreementsStrict
			if webClient == nil && o.appStoreClient == nil {
				var webErr error
				webClient, strict, webErr = loadOptionalAppleWebAgreementsClient("")
				if webErr != nil {
					return out, webErr
				}
			}
			requirePaid := p != nil && p.Apple.Purchases
			if err := checkAppleAgreementsPreflight(ctx, webClient, requirePaid, strict); err != nil {
				return out, err
			}
			var appID, appInfoID string
			if listings.HasListings {
				ascRes, err := uploadAppStoreListingsResult(ctx, listings, o.appStoreClient)
				if err != nil {
					return out, err
				}
				appID, appInfoID = ascRes.AppID, ascRes.AppInfoID
				resolvedAppID = appID
				result.AppStore = &ascRes
				done("uploaded %d locale(s) to App Store Connect (%s %s)", len(listings.Locales), listings.Manifest.AppStore.BundleID, listings.Manifest.AppStore.Version)
			}
			if listings.Declarations != nil {
				if appID == "" {
					appID = listings.Manifest.AppStore.AppID
				}
				changes, err := syncAppStoreDeclarations(ctx, o.appStoreClient, appID, listings.Manifest.AppStore.BundleID, appInfoID, listings.Declarations, false)
				if err != nil {
					return out, err
				}
				reportAppStoreDeclarationsSync(listings.Declarations.Path, changes, false)
			}
			if ascProducts != nil {
				rep, err := syncAppStoreProducts(ctx, ascProducts, o.appStoreClient, false)
				if err != nil {
					return out, err
				}
				printProductsSyncReport(ascProducts, rep)
			}
		case storeTargetPlay:
			client := o.googlePlayClient
			if client == nil {
				var err error
				client, err = newGooglePlayClientFromEnv(ctx)
				if err != nil {
					return out, err
				}
			}
			playRes, err := uploadGooglePlayListingsResult(ctx, listings, client, o.playRelease)
			if err != nil {
				return out, err
			}
			result.GooglePlay = &playRes
			done("uploaded %d locale(s) to Google Play (%s)", len(listings.Locales), listings.Manifest.GooglePlay.PackageName)
			if dataSafety != nil {
				if _, err := syncGooglePlayDataSafety(ctx, client, listings.Manifest.GooglePlay.PackageName, dataSafety, p); err != nil {
					return out, err
				}
			}
			reportPlayReview(o.playRelease.changesNotSentForReview)
			if playProductsCatalog != nil {
				if _, err := publishPlayProducts(ctx, productsPath, p, listings.Manifest.GooglePlay.PackageName, false, o.googlePlayClient); err != nil {
					return out, err
				}
			}
		}
	}
	if o.appPrivacy {
		if err := publishAppStorePrivacy(ctx, appPrivacyPublishOptions{
			declaration:   privacyDecl,
			appID:         firstNonEmpty(listings.Manifest.AppStore.AppID, resolvedAppID),
			bundleID:      listings.Manifest.AppStore.BundleID,
			appleID:       o.appleID,
			appleProvider: o.appleProvider,
			dryRun:        false,
			webClient:     o.appleWebClient,
			webOptions:    o.appleWebOptions,
		}); err != nil {
			return out, err
		}
	}
	return out, nil
}

func peekPlayListingPackage(listingsDir string) string {
	data, err := os.ReadFile(filepath.Join(listingsDir, "listing.yaml"))
	if err != nil {
		return ""
	}
	var m storeManifest
	if err := decodeStrictYAML(data, &m); err != nil {
		return ""
	}
	return strings.TrimSpace(m.GooglePlay.PackageName)
}

func writeDryRunNote(out io.Writer, format string, args ...any) {
	if out != nil {
		_, _ = fmt.Fprintf(out, format+"\n", args...)
		return
	}
	note(format, args...)
}

// planStoreListingsDryRun inspects remote App Store version state and builds
// the per-set media plan for -dry-run. When a store client or explicit
// credentials are available, it reads remote state without mutating it;
// otherwise it returns the validated offline plan.
func planStoreListingsDryRun(ctx context.Context, listings *storeListings, o storePublishOptions) (*appStoreVersionResolution, []mediaSetPlan, error) {
	var (
		ascVerRes *appStoreVersionResolution
		plans     []mediaSetPlan
	)
	for _, store := range o.stores {
		switch store {
		case storeTargetAppStore:
			client := o.appStoreClient
			if client == nil && hasAppStoreCredentialsEnv() {
				var err error
				client, err = newAppStoreClientFromEnv()
				if err != nil {
					return nil, nil, err
				}
			}
			if client != nil {
				verRes, storePlans, err := planAppStoreListingsDryRun(ctx, listings, client)
				if err != nil {
					return nil, nil, err
				}
				ascVerRes = &verRes
				plans = append(plans, storePlans...)
			} else {
				plans = append(plans, buildOfflineMediaPlans(listings, []string{storeTargetAppStore})...)
			}
		case storeTargetPlay:
			client := o.googlePlayClient
			if client == nil && hasExplicitGooglePlayCredentialsEnv() {
				var err error
				client, err = newGooglePlayClientFromEnv(ctx)
				if err != nil {
					return nil, nil, err
				}
			}
			if client != nil {
				storePlans, err := planGooglePlayListingsMedia(ctx, listings, client)
				if err != nil {
					return nil, nil, err
				}
				plans = append(plans, storePlans...)
			} else {
				plans = append(plans, buildOfflineMediaPlans(listings, []string{storeTargetPlay})...)
			}
		}
	}
	return ascVerRes, plans, nil
}

func resolveStoreListingsDir(dir, baseDir string, p *project) string {
	if dir != "" {
		if !filepath.IsAbs(dir) && p != nil {
			candidate := p.resolve(dir)
			if _, err := os.Stat(candidate); err == nil {
				return candidate
			}
			if _, err := os.Stat(dir); err != nil {
				return candidate
			}
		}
		return dir
	}
	if p != nil {
		if p.Store.Dir != "" {
			return p.Store.Dir
		}
		return p.resolve(defaultStoreListingsDir)
	}
	if _, err := os.Stat(filepath.Join(baseDir, "listing.yaml")); err == nil {
		return baseDir
	}
	if _, err := os.Stat(appStoreDeclarationsPath(baseDir)); err == nil {
		return baseDir
	}
	return filepath.Join(baseDir, defaultStoreListingsDir)
}

// parseStoreTargets parses -store ("appstore", "play", "microsoft", "appgallery",
// "xiaomi", "oppo", "vivo", "taptap", "all", or comma-separated).
func parseStoreTargets(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return []string{storeTargetAppStore, storeTargetPlay}, nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(t string) {
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	for _, part := range splitList(raw) {
		name := strings.ToLower(part)
		switch name {
		case "all":
			add(storeTargetAppStore)
			add(storeTargetPlay)
		case storeTargetAppStore, "apple", "ios", "macos":
			add(storeTargetAppStore)
		case storeTargetPlay, "googleplay", "google-play", "android":
			add(storeTargetPlay)
		case storeTargetSteam:
			return nil, errors.New("publish: -store steam uploads Steam depots separately from App Store, Google Play and Microsoft Store")
		case storeTargetMicrosoft, "msstore", "microsoft-store", "windows":
			add(storeTargetMicrosoft)
		case storeTargetAppGallery, "huawei":
			add(storeTargetAppGallery)
		case storeTargetXiaomi, "mi":
			add(storeTargetXiaomi)
		case storeTargetOPPO:
			add(storeTargetOPPO)
		case storeTargetVivo:
			add(storeTargetVivo)
		case storeTargetTapTap:
			add(storeTargetTapTap)
		default:
			return nil, usageError(fmt.Errorf("publish: unknown -store %q; use appstore, play, microsoft, appgallery, xiaomi, oppo, vivo, taptap, all or steam", part))
		}
	}
	if len(out) == 0 {
		return nil, usageError(errors.New("publish: -store must name appstore, play, microsoft, appgallery, xiaomi, oppo, vivo, taptap, all or steam"))
	}
	return out, nil
}

// loadStoreListings parses store/listing.yaml and every <locale>/listing.yaml
// (plus optional description.md, release_notes.md and promotional_text.md).
func loadStoreListings(dir string, p *project) (*storeListings, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	manifestPath := filepath.Join(absDir, "listing.yaml")
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, validationError(fmt.Errorf("store listings: %w", err))
	}
	var manifest storeManifest
	if err := decodeStrictYAML(data, &manifest); err != nil {
		return nil, validationError(fmt.Errorf("%s: %w", rel(manifestPath), err))
	}
	if manifest.Version != storeListingSchemaVersion {
		return nil, validationError(fmt.Errorf("%s: version must be %d (got %d)", rel(manifestPath), storeListingSchemaVersion, manifest.Version))
	}
	manifestDataSafety, err := resolveSafeListingFile(absDir, manifest.GooglePlay.DataSafety, "google_play.data_safety")
	if err != nil {
		return nil, fmt.Errorf("%s: %w", rel(manifestPath), err)
	}
	var reviewAttachmentPaths []string
	if reviewRaw, err := os.ReadFile(filepath.Join(absDir, appStoreReviewFileName)); err == nil {
		var rm reviewManifest
		if decodeStrictYAML(reviewRaw, &rm) == nil {
			for _, att := range rm.Attachments {
				if resolved, err := resolveSafeListingFile(absDir, att, "attachments"); err == nil && resolved != "" {
					reviewAttachmentPaths = append(reviewAttachmentPaths, resolved)
				}
			}
		}
	}
	// Apply defaults from nsgo.yaml when present.
	if p != nil {
		if manifest.AppStore.BundleID == "" {
			manifest.AppStore.BundleID = p.ID
		}
		if manifest.AppStore.Version == "" {
			manifest.AppStore.Version = p.Version
		}
		if manifest.AppStore.Copyright == "" {
			manifest.AppStore.Copyright = p.Copyright
		}
		if p.AppClip != nil && strings.TrimSpace(manifest.AppStore.AppClip.BundleID) == "" {
			manifest.AppStore.AppClip.BundleID = p.AppClip.ID
		}
		if manifest.GooglePlay.PackageName == "" {
			manifest.GooglePlay.PackageName = p.ID
		}
		if manifest.MicrosoftStore.AppID == "" {
			manifest.MicrosoftStore.AppID = p.Windows.Store.AppID
		}
	}
	manifest.AppStore.AppClip.BundleID = strings.TrimSpace(manifest.AppStore.AppClip.BundleID)
	manifest.AppStore.AppClip.Action = strings.ToUpper(strings.TrimSpace(manifest.AppStore.AppClip.Action))
	manifest.AppStore.AppClip.AdvancedExperiences = strings.TrimSpace(manifest.AppStore.AppClip.AdvancedExperiences)
	if manifest.AppStore.Platform == "" {
		for _, candidate := range manifest.AppStore.Platforms {
			if c := strings.TrimSpace(candidate); c != "" && !strings.EqualFold(c, "universal") {
				manifest.AppStore.Platform = c
				break
			}
		}
	}
	if manifest.AppStore.Platform == "" {
		manifest.AppStore.Platform = "ios"
	}

	var appClipAdvanced []resolvedAppClipAdvancedExperience
	if manifest.AppStore.AppClip.AdvancedExperiences != "" {
		var err error
		appClipAdvanced, err = loadAppClipAdvancedExperiences(absDir, manifest.AppStore.AppClip.AdvancedExperiences)
		if err != nil {
			return nil, fmt.Errorf("%s: app_store.app_clip.advanced_experiences: %w", rel(manifestPath), err)
		}
	}

	nonLocaleDirs := appClipNonLocaleDirs(absDir, manifest.AppStore.AppClip.AdvancedExperiences, appClipAdvanced)
	entries, err := os.ReadDir(absDir)
	if err != nil {
		return nil, fmt.Errorf("store listings: %w", err)
	}
	var locales []resolvedLocaleListing
	var appStorePricing *appStorePricingConfig
	var googlePlayPricingFile string
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		switch entry.Name() {
		case "app_store":
			pricingPath := filepath.Join(absDir, "app_store", "pricing.yaml")
			if _, err := os.Stat(pricingPath); err == nil {
				appStorePricing, err = loadAppStorePricing(pricingPath)
				if err != nil {
					return nil, err
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("%s: %w", rel(pricingPath), err)
			}
			continue
		case "google_play":
			pricingPath := filepath.Join(absDir, "google_play", "pricing.yaml")
			if _, err := os.Stat(pricingPath); err == nil {
				googlePlayPricingFile = pricingPath
			} else if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("%s: %w", rel(pricingPath), err)
			}
			continue
		}
		locale := entry.Name()
		localeDir := filepath.Join(absDir, locale)
		localeYAMLPath := filepath.Join(localeDir, "listing.yaml")
		raw, err := os.ReadFile(localeYAMLPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if manifestDataSafety != "" && strings.HasPrefix(manifestDataSafety, localeDir+string(filepath.Separator)) {
					continue
				}
				if slices.ContainsFunc(reviewAttachmentPaths, func(att string) bool {
					return strings.HasPrefix(att, localeDir+string(filepath.Separator))
				}) {
					continue
				}
				if nonLocaleDirs[locale] {
					continue
				}
				return nil, validationError(fmt.Errorf("%s: missing listing.yaml in locale directory %q", rel(localeDir), locale))
			}
			return nil, validationError(fmt.Errorf("%s: %w", rel(localeYAMLPath), err))
		}
		var lf localeListingFile
		if err := decodeStrictYAML(raw, &lf); err != nil {
			return nil, validationError(fmt.Errorf("%s: %w", rel(localeYAMLPath), err))
		}
		if lf.Version != storeListingSchemaVersion {
			return nil, validationError(fmt.Errorf("%s: version must be %d (got %d)", rel(localeYAMLPath), storeListingSchemaVersion, lf.Version))
		}
		desc, err := loadMarkdownOrYAML(localeDir, "description.md", "description", lf.Description)
		if err != nil {
			return nil, validationError(fmt.Errorf("%s: %w", locale, err))
		}
		notes, err := loadMarkdownOrYAML(localeDir, "release_notes.md", "release_notes", lf.ReleaseNotes)
		if err != nil {
			return nil, validationError(fmt.Errorf("%s: %w", locale, err))
		}
		whatToTest, err := loadMarkdownOrYAML(localeDir, "what_to_test.md", "what_to_test", lf.WhatToTest)
		if err != nil {
			return nil, validationError(fmt.Errorf("%s: %w", locale, err))
		}
		betaDesc, err := loadMarkdownOrYAML(localeDir, "beta_description.md", "beta_description", lf.BetaDescription)
		if err != nil {
			return nil, validationError(fmt.Errorf("%s: %w", locale, err))
		}
		promo, err := loadMarkdownOrYAML(localeDir, "promotional_text.md", "promotional_text", lf.PromotionalText)
		if err != nil {
			return nil, validationError(fmt.Errorf("%s: %w", locale, err))
		}

		ascLocale := strings.TrimSpace(firstNonEmpty(lf.AppStore.Locale, mapToAppStoreLocale(locale)))
		playLocale := strings.TrimSpace(firstNonEmpty(lf.GooglePlay.Locale, mapToGooglePlayLocale(locale)))
		msLocale := strings.ToLower(strings.TrimSpace(firstNonEmpty(lf.MicrosoftStore.Locale, mapToMicrosoftStoreLocale(locale))))

		ascKeywords := lf.Keywords.Value
		if lf.AppStore.Keywords.Set {
			ascKeywords = lf.AppStore.Keywords.Value
		}
		msKeywordsRaw := lf.Keywords.Value
		if lf.MicrosoftStore.Keywords.Set {
			msKeywordsRaw = lf.MicrosoftStore.Keywords.Value
		}
		msKeywords := splitMicrosoftKeywords(msKeywordsRaw)
		var msFeatures []string
		if len(lf.MicrosoftStore.Features) > 0 {
			msFeatures = make([]string, len(lf.MicrosoftStore.Features))
			for i, f := range lf.MicrosoftStore.Features {
				msFeatures[i] = normalizeListingText(f)
			}
		}

		ascScreenshots, err := resolveMediaMap(absDir, localeDir, lf.AppStore.Screenshots)
		if err != nil {
			return nil, validationError(fmt.Errorf("%s/listing.yaml: app_store.screenshots: %w", locale, err))
		}
		ascPreviews, err := resolveMediaMap(absDir, localeDir, lf.AppStore.Previews)
		if err != nil {
			return nil, validationError(fmt.Errorf("%s/listing.yaml: app_store.previews: %w", locale, err))
		}
		ascClipHeader, err := resolveOptionalMediaPath(absDir, localeDir, lf.AppStore.AppClip.HeaderImage)
		if err != nil {
			return nil, fmt.Errorf("%s/listing.yaml: app_store.app_clip.header_image: %w", locale, err)
		}
		playScreenshots, err := resolveMediaMap(absDir, localeDir, lf.GooglePlay.Screenshots)
		if err != nil {
			return nil, validationError(fmt.Errorf("%s/listing.yaml: google_play.screenshots: %w", locale, err))
		}
		featureGraphic, err := resolveOptionalMediaPath(absDir, localeDir, lf.GooglePlay.FeatureGraphic)
		if err != nil {
			return nil, validationError(fmt.Errorf("%s/listing.yaml: google_play.feature_graphic: %w", locale, err))
		}
		playIcon, err := resolveOptionalMediaPath(absDir, localeDir, lf.GooglePlay.Icon)
		if err != nil {
			return nil, validationError(fmt.Errorf("%s/listing.yaml: google_play.icon: %w", locale, err))
		}
		msScreenshots, err := resolveMediaMap(absDir, localeDir, lf.MicrosoftStore.Screenshots)
		if err != nil {
			return nil, fmt.Errorf("%s/listing.yaml: microsoft_store.screenshots: %w", locale, err)
		}

		locales = append(locales, resolvedLocaleListing{
			Locale: locale,
			Dir:    localeDir,
			AppStore: appStoreLocaleData{
				Locale:           ascLocale,
				Title:            normalizeListingText(firstNonEmpty(lf.AppStore.Title, lf.Title)),
				Subtitle:         normalizeListingText(firstNonEmpty(lf.AppStore.Subtitle, lf.Subtitle)),
				Description:      normalizeListingText(firstNonEmpty(lf.AppStore.Description, desc)),
				Keywords:         strings.TrimSpace(ascKeywords),
				ReleaseNotes:     normalizeListingText(firstNonEmpty(lf.AppStore.ReleaseNotes, notes)),
				WhatToTest:       normalizeListingText(firstNonEmpty(lf.AppStore.WhatToTest, whatToTest)),
				BetaDescription:  normalizeListingText(firstNonEmpty(lf.AppStore.BetaDescription, betaDesc)),
				FeedbackEmail:    strings.TrimSpace(lf.AppStore.FeedbackEmail),
				PromotionalText:  normalizeListingText(firstNonEmpty(lf.AppStore.PromotionalText, promo)),
				SupportURL:       strings.TrimSpace(firstNonEmpty(lf.AppStore.SupportURL, lf.SupportURL)),
				MarketingURL:     strings.TrimSpace(firstNonEmpty(lf.AppStore.MarketingURL, lf.MarketingURL)),
				PrivacyPolicyURL: strings.TrimSpace(firstNonEmpty(lf.AppStore.PrivacyPolicyURL, lf.PrivacyPolicyURL)),
				Screenshots:      ascScreenshots,
				Previews:         ascPreviews,
				AppClip: appStoreAppClipLocaleData{
					Subtitle:    normalizeListingText(lf.AppStore.AppClip.Subtitle),
					HeaderImage: ascClipHeader,
				},
			},
			GooglePlay: googlePlayLocaleData{
				Locale:           playLocale,
				Title:            normalizeListingText(firstNonEmpty(lf.GooglePlay.Title, lf.Title)),
				ShortDescription: normalizeListingText(firstNonEmpty(lf.GooglePlay.ShortDescription, lf.ShortDescription)),
				Description:      normalizeListingText(firstNonEmpty(lf.GooglePlay.Description, desc)),
				ReleaseNotes:     normalizeListingText(firstNonEmpty(lf.GooglePlay.ReleaseNotes, notes)),
				VideoURL:         strings.TrimSpace(firstNonEmpty(lf.GooglePlay.VideoURL, lf.VideoURL)),
				Screenshots:      playScreenshots,
				FeatureGraphic:   featureGraphic,
				Icon:             playIcon,
			},
			MicrosoftStore: microsoftStoreLocaleData{
				Locale:           msLocale,
				Title:            normalizeListingText(firstNonEmpty(lf.MicrosoftStore.Title, lf.Title)),
				ShortTitle:       normalizeListingText(lf.MicrosoftStore.ShortTitle),
				ShortDescription: normalizeListingText(firstNonEmpty(lf.MicrosoftStore.ShortDescription, lf.ShortDescription)),
				Description:      normalizeListingText(firstNonEmpty(lf.MicrosoftStore.Description, desc)),
				ReleaseNotes:     normalizeListingText(firstNonEmpty(lf.MicrosoftStore.ReleaseNotes, notes)),
				Keywords:         msKeywords,
				Features:         msFeatures,
				Copyright:        normalizeListingText(lf.MicrosoftStore.Copyright),
				LicenseTerms:     normalizeListingText(lf.MicrosoftStore.LicenseTerms),
				SupportContact:   strings.TrimSpace(firstNonEmpty(lf.MicrosoftStore.SupportContact, lf.SupportURL)),
				Screenshots:      msScreenshots,
			},
		})
	}
	slices.SortFunc(locales, func(a, b resolvedLocaleListing) int { return cmp.Compare(a.Locale, b.Locale) })
	return &storeListings{
		Dir:                   absDir,
		Manifest:              manifest,
		DataSafety:            manifestDataSafety,
		Locales:               locales,
		AppClipAdvanced:       appClipAdvanced,
		AppStorePricing:       appStorePricing,
		GooglePlayPricingFile: googlePlayPricingFile,
	}, nil
}

// validate checks every store listing rule (schema, locales, required fields,
// character limits, URLs, and media files) before any upload request is sent.
func (l *storeListings) validate(targets []string) error {
	var errs []string
	addErr := func(format string, args ...any) {
		errs = append(errs, fmt.Sprintf(format, args...))
	}

	if len(l.Locales) == 0 {
		addErr("listing.yaml: no locale directories found in %s", rel(l.Dir))
	}
	if l.Manifest.DefaultLocale != "" {
		found := false
		for _, loc := range l.Locales {
			if loc.Locale == l.Manifest.DefaultLocale {
				found = true
				break
			}
		}
		if !found {
			addErr("listing.yaml: default_locale %q has no matching locale directory", l.Manifest.DefaultLocale)
		}
	}

	wantAppStore := slices.Contains(targets, storeTargetAppStore)
	wantPlay := slices.Contains(targets, storeTargetPlay)

	if l.GooglePlayPricingFile != "" {
		addErr("google_play/pricing.yaml: %s", googlePlayPricingRejectMsg)
	}
	for _, bad := range []struct {
		name string
		set  bool
	}{
		{"price", l.Manifest.GooglePlay.Price.Set},
		{"pricing", l.Manifest.GooglePlay.Pricing.Set},
		{"countries", l.Manifest.GooglePlay.Countries.Set},
		{"territories", l.Manifest.GooglePlay.Territories.Set},
	} {
		if bad.set {
			addErr("listing.yaml: google_play.%s: %s", bad.name, googlePlayPricingRejectMsg)
		}
	}
	if l.AppStorePricing != nil && !wantAppStore && l.AppStorePricing.GooglePlay.Set {
		addErr("app_store/pricing.yaml: google_play: %s", googlePlayPricingRejectMsg)
	}

	if wantAppStore {
		if l.AppStorePricing != nil {
			l.AppStorePricing.validate(&errs)
		}
		if strings.TrimSpace(l.Manifest.AppStore.BundleID) == "" && strings.TrimSpace(l.Manifest.AppStore.AppID) == "" {
			addErr("listing.yaml: app_store.bundle_id (or app_store.app_id) is required")
		}
		if _, ok := normalizeAppStorePlatform(l.Manifest.AppStore.Platform); !ok {
			addErr("listing.yaml: app_store.platform %q is invalid; use ios, macos, tvos or visionos", l.Manifest.AppStore.Platform)
		}
		if strings.TrimSpace(l.Manifest.AppStore.Version) == "" {
			addErr("listing.yaml: app_store.version is required")
		}
		if err := validateAppStoreReleaseSchedule(l.Manifest.AppStore.ReleaseType, l.Manifest.AppStore.EarliestReleaseDate); err != nil {
			addErr("listing.yaml: %v", err)
		}

		seenASCLocales := map[string]string{}
		for _, loc := range l.Locales {
			a := loc.AppStore
			prefix := loc.Locale + "/listing.yaml"
			if !validAppStoreLocales[a.Locale] {
				addErr("%s: unsupported App Store locale %q", prefix, a.Locale)
			} else if prev, dup := seenASCLocales[a.Locale]; dup {
				addErr("%s: App Store locale %q duplicates %s", prefix, a.Locale, prev)
			} else {
				seenASCLocales[a.Locale] = loc.Locale
			}

			validateRequiredLen(&errs, prefix, "app_store title", a.Title, appStoreTitleMax)
			validateOptionalLen(&errs, prefix, "app_store subtitle", a.Subtitle, appStoreSubtitleMax)
			validateRequiredLen(&errs, prefix, "app_store description", a.Description, appStoreDescriptionMax)
			validateOptionalLen(&errs, prefix, "app_store keywords", a.Keywords, appStoreKeywordsMax)
			validateOptionalLen(&errs, prefix, "app_store release_notes", a.ReleaseNotes, appStoreReleaseNotesMax)
			validateOptionalLen(&errs, prefix, "app_store what_to_test", a.WhatToTest, appStoreWhatToTestMax)
			validateOptionalLen(&errs, prefix, "app_store beta_description", a.BetaDescription, appStoreBetaDescriptionMax)
			validateOptionalLen(&errs, prefix, "app_store promotional_text", a.PromotionalText, appStorePromotionalTextMax)

			if a.SupportURL == "" {
				addErr("%s: app_store support_url is required", prefix)
			} else if err := validateHTTPURL(a.SupportURL); err != nil {
				addErr("%s: app_store support_url: %v", prefix, err)
			}
			if a.MarketingURL != "" {
				if err := validateHTTPURL(a.MarketingURL); err != nil {
					addErr("%s: app_store marketing_url: %v", prefix, err)
				}
			}
			if a.PrivacyPolicyURL != "" {
				if err := validateHTTPURL(a.PrivacyPolicyURL); err != nil {
					addErr("%s: app_store privacy_policy_url: %v", prefix, err)
				}
			}

			for _, displayType := range sortedMapKeys(a.Screenshots) {
				files := a.Screenshots[displayType]
				if !validAppStoreScreenshotTypes[displayType] {
					addErr("%s: unsupported App Store screenshot display type %q", prefix, displayType)
				}
				if len(files) > appStoreMaxScreenshots {
					addErr("%s: app_store screenshots[%s] has %d files (max %d)", prefix, displayType, len(files), appStoreMaxScreenshots)
				}
				for _, f := range files {
					if err := validateAppStoreScreenshot(f, displayType); err != nil {
						addErr("%s: app_store screenshots[%s]: %v", prefix, displayType, err)
					}
				}
			}
			for _, previewType := range sortedMapKeys(a.Previews) {
				files := a.Previews[previewType]
				if !validAppStorePreviewTypes[previewType] {
					addErr("%s: unsupported App Store preview type %q", prefix, previewType)
				}
				if len(files) > appStoreMaxPreviews {
					addErr("%s: app_store previews[%s] has %d files (max %d)", prefix, previewType, len(files), appStoreMaxPreviews)
				}
				for _, f := range files {
					if err := validateAppStorePreview(f, previewType); err != nil {
						addErr("%s: app_store previews[%s]: %v", prefix, previewType, err)
					}
				}
			}
		}
		l.validateAppClip(&errs)
	}

	if wantPlay {
		if strings.TrimSpace(l.Manifest.GooglePlay.PackageName) == "" {
			addErr("listing.yaml: google_play.package_name is required")
		}
		if l.Manifest.GooglePlay.ContactWebsite != "" {
			if err := validateHTTPURL(l.Manifest.GooglePlay.ContactWebsite); err != nil {
				addErr("listing.yaml: google_play.contact_website: %v", err)
			}
		}
		if l.Manifest.GooglePlay.DefaultLanguage != "" {
			mapped := mapToGooglePlayLocale(l.Manifest.GooglePlay.DefaultLanguage)
			if !validGooglePlayLocales[mapped] {
				addErr("listing.yaml: unsupported Google Play default_language %q", l.Manifest.GooglePlay.DefaultLanguage)
			}
		}
		if l.Manifest.GooglePlay.Track != "" {
			if strings.ContainsAny(l.Manifest.GooglePlay.Track, "/ \t\n\r") {
				addErr("listing.yaml: google_play.track %q contains invalid characters", l.Manifest.GooglePlay.Track)
			}
		}
		validatePlayTesters(&errs, "listing.yaml", l.Manifest.GooglePlay.Testers)

		seenPlayLocales := map[string]string{}
		for _, loc := range l.Locales {
			g := loc.GooglePlay
			prefix := loc.Locale + "/listing.yaml"
			if !validGooglePlayLocales[g.Locale] {
				addErr("%s: unsupported Google Play locale %q", prefix, g.Locale)
			} else if prev, dup := seenPlayLocales[g.Locale]; dup {
				addErr("%s: Google Play locale %q duplicates %s", prefix, g.Locale, prev)
			} else {
				seenPlayLocales[g.Locale] = loc.Locale
			}

			validateRequiredLen(&errs, prefix, "google_play title", g.Title, googlePlayTitleMax)
			validateRequiredLen(&errs, prefix, "google_play short_description", g.ShortDescription, googlePlayShortDescriptionMax)
			validateRequiredLen(&errs, prefix, "google_play description", g.Description, googlePlayDescriptionMax)
			validateOptionalLen(&errs, prefix, "google_play release_notes", g.ReleaseNotes, googlePlayReleaseNotesMax)

			if g.VideoURL != "" {
				if err := validateHTTPURL(g.VideoURL); err != nil {
					addErr("%s: google_play video_url: %v", prefix, err)
				}
			}
			for _, imgType := range sortedMapKeys(g.Screenshots) {
				files := g.Screenshots[imgType]
				if !validGooglePlayScreenshotTypes[imgType] {
					addErr("%s: unsupported Google Play screenshot type %q", prefix, imgType)
				}
				if len(files) > googlePlayMaxScreenshots {
					addErr("%s: google_play screenshots[%s] has %d files (max %d)", prefix, imgType, len(files), googlePlayMaxScreenshots)
				}
				for _, f := range files {
					if err := validateGooglePlayImage(f, imgType); err != nil {
						addErr("%s: google_play screenshots[%s]: %v", prefix, imgType, err)
					}
				}
			}
			if g.FeatureGraphic != "" {
				if err := validateGooglePlayImage(g.FeatureGraphic, "featureGraphic"); err != nil {
					addErr("%s: google_play feature_graphic: %v", prefix, err)
				}
			}
			if g.Icon != "" {
				if err := validateGooglePlayImage(g.Icon, "icon"); err != nil {
					addErr("%s: google_play icon: %v", prefix, err)
				}
			}
		}
	}

	if slices.Contains(targets, storeTargetMicrosoft) {
		seenMSLocales := map[string]string{}
		for _, loc := range l.Locales {
			m := loc.MicrosoftStore
			prefix := loc.Locale + "/listing.yaml"
			if !validMicrosoftStoreLocale(m.Locale) {
				addErr("%s: invalid Microsoft Store locale %q", prefix, m.Locale)
			} else if prev, dup := seenMSLocales[m.Locale]; dup {
				addErr("%s: Microsoft Store locale %q duplicates %s", prefix, m.Locale, prev)
			} else {
				seenMSLocales[m.Locale] = loc.Locale
			}

			validateOptionalLen(&errs, prefix, "microsoft_store title", m.Title, microsoftStoreTitleMax)
			validateOptionalLen(&errs, prefix, "microsoft_store short_title", m.ShortTitle, microsoftStoreShortTitleMax)
			validateOptionalLen(&errs, prefix, "microsoft_store short_description", m.ShortDescription, microsoftStoreShortDescriptionMax)
			validateRequiredLen(&errs, prefix, "microsoft_store description", m.Description, microsoftStoreDescriptionMax)
			validateOptionalLen(&errs, prefix, "microsoft_store release_notes", m.ReleaseNotes, microsoftStoreReleaseNotesMax)

			if len(m.Keywords) > microsoftStoreMaxKeywords {
				addErr("%s: microsoft_store keywords has %d terms (max %d)", prefix, len(m.Keywords), microsoftStoreMaxKeywords)
			}
			for i, kw := range m.Keywords {
				if n := utf8.RuneCountInString(kw); n > microsoftStoreKeywordMax {
					addErr("%s: microsoft_store keywords[%d] is %d characters (max %d)", prefix, i, n, microsoftStoreKeywordMax)
				}
			}
			if len(m.Features) > microsoftStoreMaxFeatures {
				addErr("%s: microsoft_store features has %d items (max %d)", prefix, len(m.Features), microsoftStoreMaxFeatures)
			}
			for i, feat := range m.Features {
				if feat == "" {
					addErr("%s: microsoft_store features[%d] must not be empty", prefix, i)
				} else if n := utf8.RuneCountInString(feat); n > microsoftStoreFeatureMax {
					addErr("%s: microsoft_store features[%d] is %d characters (max %d)", prefix, i, n, microsoftStoreFeatureMax)
				}
			}
			for _, imgType := range sortedMapKeys(m.Screenshots) {
				files := m.Screenshots[imgType]
				if !validMicrosoftStoreImageTypes[imgType] {
					addErr("%s: unsupported Microsoft Store image type %q", prefix, imgType)
				}
				if len(files) > microsoftStoreMaxScreenshots {
					addErr("%s: microsoft_store screenshots[%s] has %d files (max %d)", prefix, imgType, len(files), microsoftStoreMaxScreenshots)
				}
				for _, f := range files {
					if err := validateMediaFile(f, []string{".png", ".jpg", ".jpeg"}); err != nil {
						addErr("%s: microsoft_store screenshots[%s]: %v", prefix, imgType, err)
					}
				}
			}
		}
	}

	if len(errs) > 0 {
		return validationError(fmt.Errorf("store listings validation failed:\n  %s", strings.Join(errs, "\n  ")), errs...)
	}
	return nil
}

func validateRequiredLen(errs *[]string, prefix, field, value string, max int) {
	if value == "" {
		*errs = append(*errs, fmt.Sprintf("%s: %s is required", prefix, field))
		return
	}
	if n := utf8.RuneCountInString(value); n > max {
		*errs = append(*errs, fmt.Sprintf("%s: %s is %d characters (max %d)", prefix, field, n, max))
	}
}

func validateOptionalLen(errs *[]string, prefix, field, value string, max int) {
	if n := utf8.RuneCountInString(value); n > max {
		*errs = append(*errs, fmt.Sprintf("%s: %s is %d characters (max %d)", prefix, field, n, max))
	}
}

func validateHTTPURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL %q: %w", raw, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("URL %q must use http or https with a host", raw)
	}
	return nil
}

func validateMediaFile(absPath string, allowedExts []string) error {
	info, err := os.Stat(absPath)
	if err != nil {
		return fmt.Errorf("%s: %w", rel(absPath), err)
	}
	if info.IsDir() {
		return fmt.Errorf("%s is a directory, expected a file", rel(absPath))
	}
	if info.Size() == 0 {
		return fmt.Errorf("%s is empty", rel(absPath))
	}
	ext := strings.ToLower(filepath.Ext(absPath))
	if !slices.Contains(allowedExts, ext) {
		return fmt.Errorf("%s has unsupported extension %q (allowed: %s)", rel(absPath), ext, strings.Join(allowedExts, ", "))
	}
	return nil
}

func decodeStrictYAML(data []byte, dst any) error {
	if len(bytes.TrimSpace(data)) == 0 {
		return errors.New("empty YAML file")
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("multiple YAML documents are not allowed")
		}
		return err
	}
	return nil
}

func loadMarkdownOrYAML(localeDir, mdFile, fieldName, yamlValue string) (string, error) {
	yamlTrimmed := normalizeListingText(yamlValue)
	mdPath := filepath.Join(localeDir, mdFile)
	mdBytes, err := os.ReadFile(mdPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return yamlTrimmed, nil
		}
		return "", fmt.Errorf("%s: %w", mdFile, err)
	}
	mdTrimmed := normalizeListingText(string(mdBytes))
	if yamlTrimmed != "" && mdTrimmed != "" {
		return "", fmt.Errorf("cannot specify both %s in listing.yaml and %s", fieldName, mdFile)
	}
	if mdTrimmed != "" {
		return mdTrimmed, nil
	}
	return yamlTrimmed, nil
}

func normalizeListingText(s string) string {
	s = strings.TrimPrefix(s, "\uFEFF")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.TrimSpace(s)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func resolveMediaMap(rootDir, localeDir string, raw map[string][]string) (map[string][]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string][]string, len(raw))
	for _, k := range sortedMapKeys(raw) {
		paths := raw[k]
		resolved := make([]string, 0, len(paths))
		for _, p := range paths {
			abs, err := resolveSafeMediaPath(rootDir, localeDir, p)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", k, err)
			}
			resolved = append(resolved, abs)
		}
		out[k] = resolved
	}
	return out, nil
}

func resolveOptionalMediaPath(rootDir, localeDir, raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	return resolveSafeMediaPath(rootDir, localeDir, raw)
}

func resolveSafeMediaPath(rootDir, localeDir, p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", errors.New("media path must not be empty")
	}
	if filepath.IsAbs(p) {
		return "", fmt.Errorf("media path %q must be relative to the locale directory", p)
	}
	joined := filepath.Clean(filepath.Join(localeDir, filepath.FromSlash(p)))
	relToRoot, err := filepath.Rel(rootDir, joined)
	if err != nil || relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("media path %q escapes the listings directory", p)
	}
	return joined, nil
}

func sortedMapKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}

func normalizeAppStorePlatform(p string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "", "ios":
		return "IOS", true
	case "macos", "mac_os", "osx":
		return "MAC_OS", true
	case "tvos", "tv_os":
		return "TV_OS", true
	case "visionos", "vision_os":
		return "VISION_OS", true
	default:
		return "", false
	}
}

// mapToAppStoreLocale maps common BCP-47 / Google Play locale codes to App Store Connect locale codes.
func mapToAppStoreLocale(locale string) string {
	switch locale {
	case "zh-CN", "zh-Hans-CN":
		return "zh-Hans"
	case "zh-TW", "zh-HK", "zh-Hant-TW", "zh-Hant-HK":
		return "zh-Hant"
	case "ja-JP":
		return "ja"
	case "ko-KR":
		return "ko"
	case "it-IT":
		return "it"
	case "ar":
		return "ar-SA"
	case "hi-IN":
		return "hi"
	case "iw-IL", "he-IL":
		return "he"
	case "da-DK":
		return "da"
	case "fi-FI":
		return "fi"
	case "nb-NO", "no-NO":
		return "no"
	case "cs-CZ":
		return "cs"
	case "el-GR":
		return "el"
	case "hu-HU":
		return "hu"
	case "ro-RO":
		return "ro"
	case "sk-SK":
		return "sk"
	case "hr-HR":
		return "hr"
	case "ca-ES":
		return "ca"
	case "pl-PL":
		return "pl"
	case "ru-RU":
		return "ru"
	case "sv-SE":
		return "sv"
	case "tr-TR":
		return "tr"
	case "uk-UA":
		return "uk"
	case "vi-VN":
		return "vi"
	case "th-TH":
		return "th"
	case "id-ID":
		return "id"
	case "ms-MY":
		return "ms"
	default:
		return locale
	}
}

// mapToGooglePlayLocale maps common BCP-47 / App Store locale codes to Google Play locale codes.
func mapToGooglePlayLocale(locale string) string {
	switch locale {
	case "zh-Hans", "zh-Hans-CN":
		return "zh-CN"
	case "zh-Hant", "zh-Hant-TW":
		return "zh-TW"
	case "zh-Hant-HK":
		return "zh-HK"
	case "ja":
		return "ja-JP"
	case "ko":
		return "ko-KR"
	case "it":
		return "it-IT"
	case "ar-SA":
		return "ar"
	case "hi":
		return "hi-IN"
	case "he", "he-IL":
		return "iw-IL"
	case "da":
		return "da-DK"
	case "fi":
		return "fi-FI"
	case "no":
		return "no-NO"
	case "cs":
		return "cs-CZ"
	case "el":
		return "el-GR"
	case "hu":
		return "hu-HU"
	case "pl":
		return "pl-PL"
	case "ru":
		return "ru-RU"
	case "sv":
		return "sv-SE"
	case "tr":
		return "tr-TR"
	case "es-MX":
		return "es-419"
	default:
		return locale
	}
}

// Official App Store Connect localization locale codes.
var validAppStoreLocales = map[string]bool{
	"ar-SA": true, "ca": true, "cs": true, "da": true, "de-DE": true,
	"el": true, "en-AU": true, "en-CA": true, "en-GB": true, "en-US": true,
	"es-ES": true, "es-MX": true, "fi": true, "fr-CA": true, "fr-FR": true,
	"he": true, "hi": true, "hr": true, "hu": true, "id": true,
	"it": true, "ja": true, "ko": true, "ms": true, "nl-NL": true,
	"no": true, "pl": true, "pt-BR": true, "pt-PT": true, "ro": true,
	"ru": true, "sk": true, "sv": true, "th": true, "tr": true,
	"uk": true, "vi": true, "zh-Hans": true, "zh-Hant": true,
}

// Official Google Play Console store listing locale codes.
var validGooglePlayLocales = map[string]bool{
	"af": true, "am": true, "ar": true, "az-AZ": true, "be": true,
	"bg": true, "bn-BD": true, "ca": true, "cs-CZ": true, "da-DK": true,
	"de-DE": true, "el-GR": true, "en-AU": true, "en-CA": true, "en-GB": true,
	"en-IN": true, "en-SG": true, "en-US": true, "en-ZA": true, "es-419": true,
	"es-ES": true, "es-US": true, "et": true, "eu-ES": true, "fa": true,
	"fa-AE": true, "fa-AF": true, "fa-IR": true, "fi-FI": true, "fil": true,
	"fr-CA": true, "fr-FR": true, "gl-ES": true, "gu": true, "hi-IN": true,
	"hr": true, "hu-HU": true, "hy-AM": true, "id": true, "is-IS": true,
	"it-IT": true, "iw-IL": true, "ja-JP": true, "ka-GE": true, "kk": true,
	"km-KH": true, "kn-IN": true, "ko-KR": true, "ky-KG": true, "lo-LA": true,
	"lt": true, "lv": true, "mk-MK": true, "ml-IN": true, "mn-MN": true,
	"mr-IN": true, "ms": true, "ms-MY": true, "my-MM": true, "ne-NP": true,
	"nl-NL": true, "no-NO": true, "pa": true, "pl-PL": true, "pt-BR": true,
	"pt-PT": true, "rm": true, "ro": true, "ru-RU": true, "si-LK": true,
	"sk": true, "sl": true, "sq": true, "sr": true, "sv-SE": true,
	"sw": true, "ta-IN": true, "te-IN": true, "th": true, "tr-TR": true,
	"uk": true, "ur": true, "vi": true, "zh-CN": true, "zh-HK": true,
	"zh-TW": true, "zu": true,
}

// Official App Store Connect screenshotDisplayType values.
var validAppStoreScreenshotTypes = map[string]bool{
	"APP_IPHONE_67": true, "APP_IPHONE_65": true, "APP_IPHONE_61": true,
	"APP_IPHONE_58": true, "APP_IPHONE_55": true, "APP_IPHONE_47": true,
	"APP_IPHONE_40": true, "APP_IPHONE_35": true,
	"APP_IPAD_PRO_3GEN_129": true, "APP_IPAD_PRO_3GEN_11": true,
	"APP_IPAD_PRO_129": true, "APP_IPAD_105": true, "APP_IPAD_97": true,
	"APP_DESKTOP": true, "APP_WATCH_ULTRA": true, "APP_WATCH_SERIES_10": true,
	"APP_WATCH_SERIES_7": true, "APP_WATCH_SERIES_4": true, "APP_WATCH_SERIES_3": true,
	"APP_APPLE_TV": true, "APP_APPLE_VISION_PRO": true,
	"IMESSAGE_APP_IPHONE_67": true, "IMESSAGE_APP_IPHONE_65": true,
	"IMESSAGE_APP_IPHONE_61": true, "IMESSAGE_APP_IPHONE_58": true,
	"IMESSAGE_APP_IPHONE_55": true, "IMESSAGE_APP_IPAD_PRO_3GEN_129": true,
	"IMESSAGE_APP_IPAD_PRO_3GEN_11": true, "IMESSAGE_APP_IPAD_PRO_129": true,
}

// Official App Store Connect previewType values.
var validAppStorePreviewTypes = map[string]bool{
	"IPHONE_67": true, "IPHONE_65": true, "IPHONE_61": true,
	"IPHONE_58": true, "IPHONE_55": true, "IPHONE_47": true,
	"IPHONE_40": true, "IPHONE_35": true,
	"IPAD_PRO_3GEN_129": true, "IPAD_PRO_3GEN_11": true,
	"IPAD_PRO_129": true, "IPAD_105": true, "IPAD_97": true,
	"DESKTOP": true, "APPLE_TV": true, "APPLE_VISION_PRO": true,
}

// Official Google Play Android Publisher API screenshot imageType values.
var validGooglePlayScreenshotTypes = map[string]bool{
	"phoneScreenshots":     true,
	"sevenInchScreenshots": true,
	"tenInchScreenshots":   true,
	"tvScreenshots":        true,
	"wearScreenshots":      true,
}

// mapToMicrosoftStoreLocale maps common BCP-47 / App Store / Google Play locale
// codes to lowercase Partner Center listing locale codes.
func mapToMicrosoftStoreLocale(locale string) string {
	switch locale {
	case "zh-Hans", "zh-Hans-CN", "zh-CN":
		return "zh-cn"
	case "zh-Hant", "zh-Hant-TW", "zh-TW":
		return "zh-tw"
	case "zh-Hant-HK", "zh-HK":
		return "zh-hk"
	case "iw-IL", "he", "he-IL":
		return "he-il"
	case "ja":
		return "ja-jp"
	case "ko":
		return "ko-kr"
	case "it":
		return "it-it"
	case "da":
		return "da-dk"
	case "fi":
		return "fi-fi"
	case "no":
		return "nb-no"
	case "cs":
		return "cs-cz"
	case "el":
		return "el-gr"
	case "hu":
		return "hu-hu"
	case "pl":
		return "pl-pl"
	case "ru":
		return "ru-ru"
	case "sv":
		return "sv-se"
	case "tr":
		return "tr-tr"
	case "uk":
		return "uk-ua"
	case "vi":
		return "vi-vn"
	case "th":
		return "th-th"
	case "id":
		return "id-id"
	case "ms":
		return "ms-my"
	default:
		return strings.ToLower(locale)
	}
}

func validMicrosoftStoreLocale(locale string) bool {
	if locale == "" || strings.HasPrefix(locale, "-") || strings.HasSuffix(locale, "-") || strings.Contains(locale, "--") {
		return false
	}
	parts := strings.Split(locale, "-")
	if len(parts) > 3 || len(parts[0]) < 2 || len(parts[0]) > 3 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		for i := range len(part) {
			c := part[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
				return false
			}
		}
	}
	return true
}

func splitMicrosoftKeywords(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Official Microsoft Store Submission API listing imageType values.
var validMicrosoftStoreImageTypes = map[string]bool{
	"DesktopScreenshot":         true,
	"MobileScreenshot":          true,
	"XboxScreenshot":            true,
	"HoloLensScreenshot":        true,
	"SurfaceHubScreenshot":      true,
	"StoreLogo9x16":             true,
	"StoreLogo300x300":          true,
	"PosterArt":                 true,
	"BoxArt":                    true,
	"TitledHeroArt":             true,
	"FeaturedPromotionalArt":    true,
	"SquareIcon358X358":         true,
	"BackgroundImage1000X800":   true,
	"PromotionalArtwork414X180": true,
}
