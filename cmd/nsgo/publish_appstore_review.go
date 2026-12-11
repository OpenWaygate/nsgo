package main

// App Store review submission, readiness checks, review details and
// cancellation follow App Store Connect CLI (https://github.com/rorkai/App-Store-Connect-CLI),
// Copyright (c) 2026 Rudrank Riyam, licensed under the MIT License (NOTICE).

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

const (
	appStoreReviewSchemaVersion = 1
	appStoreReviewFileName      = "review.yaml"

	appStoreReviewNotesMax        = 4000
	appStoreReviewDemoPasswordMax = 100

	appStoreDemoUserEnv     = "NSGO_APP_STORE_DEMO_USER"
	appStoreDemoPasswordEnv = "NSGO_APP_STORE_DEMO_PASSWORD"
)

// reviewManifest is the optional store/review.yaml file holding App Review
// contact details, notes, attachments and whether a demo account is required.
// Demo account credentials never come from this file.
type reviewManifest struct {
	Version             int                 `yaml:"version"`
	Contact             reviewContactConfig `yaml:"contact"`
	DemoAccountRequired bool                `yaml:"demo_account_required"`
	Notes               string              `yaml:"notes"`
	Attachments         []string            `yaml:"attachments"`
}

type reviewContactConfig struct {
	FirstName string `yaml:"first_name"`
	LastName  string `yaml:"last_name"`
	Email     string `yaml:"email"`
	Phone     string `yaml:"phone"`
}

type resolvedReviewConfig struct {
	Path                string
	Contact             reviewContactConfig
	DemoAccountRequired bool
	DemoAccountName     string
	DemoAccountPassword string
	Notes               string
	Attachments         []string
}

type appStoreReviewOptions struct {
	listings string
	platform string
	version  string
	build    string
	dryRun   bool
	cancel   bool

	// Injectable API client for testing.
	client *appStoreClient
}

func publishAppStoreReview(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("publish review", flag.ExitOnError)
	var o appStoreReviewOptions
	fs.StringVar(&o.listings, "listings", "", "the store listings `directory` holding listing.yaml and review.yaml (default: nsgo.yaml's store.dir, else store)")
	fs.StringVar(&o.platform, "platform", "", "the App Store Connect `platform`: ios, macos, tvos or visionos (default: listing.yaml's app_store.platform, else ios)")
	fs.StringVar(&o.version, "version", "", "the App Store Connect app `version` string (default: listing.yaml's app_store.version, else nsgo.yaml's version)")
	fs.StringVar(&o.build, "build", "", "the processed build `number` to attach (default: nsgo.yaml's build_number, else version)")
	fs.BoolVar(&o.dryRun, "dry-run", false, "check readiness and print what would be attached, set and submitted without writing")
	fs.BoolVar(&o.cancel, "cancel", false, "withdraw an App Store review submission that is still waiting for review")
	if err := parseCommand(fs, args, 1); err != nil {
		return err
	}
	return publishAppStoreReviewWithOptions(ctx, o, fs.Arg(0))
}

func publishAppStoreReviewWithOptions(ctx context.Context, o appStoreReviewOptions, path string) error {
	if o.cancel && strings.TrimSpace(o.build) != "" {
		return errors.New("publish review: -cancel cannot be combined with -build")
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
		return err
	}

	listingsDir := resolveStoreListingsDir(o.listings, baseDir, p)
	if o.listings != "" {
		info, statErr := os.Stat(listingsDir)
		if statErr != nil {
			return fmt.Errorf("publish review: %s: %w", rel(listingsDir), statErr)
		}
		if !info.IsDir() {
			return fmt.Errorf("publish review: %s is not a directory", rel(listingsDir))
		}
	}
	manifest, err := loadStoreManifestForReview(listingsDir, p)
	if err != nil {
		return err
	}
	if o.platform != "" {
		manifest.AppStore.Platform = o.platform
	}
	if o.version != "" {
		manifest.AppStore.Version = o.version
	}

	platform, ok := normalizeAppStorePlatform(manifest.AppStore.Platform)
	if !ok {
		return fmt.Errorf("publish review: app_store.platform %q is invalid; use ios, macos, tvos or visionos", manifest.AppStore.Platform)
	}
	if strings.TrimSpace(manifest.AppStore.BundleID) == "" && strings.TrimSpace(manifest.AppStore.AppID) == "" {
		return errors.New("publish review: app_store.bundle_id (or app_store.app_id, or nsgo.yaml id) is required")
	}
	version := strings.TrimSpace(manifest.AppStore.Version)
	if version == "" {
		return errors.New("publish review: app_store.version (or -version, or nsgo.yaml version) is required")
	}
	if err := validateAppStoreReleaseSchedule(manifest.AppStore.ReleaseType, manifest.AppStore.EarliestReleaseDate); err != nil {
		return fmt.Errorf("publish review: %w", err)
	}
	releaseType, _ := normalizeAppStoreReleaseType(manifest.AppStore.ReleaseType)
	earliestReleaseDate := strings.TrimSpace(manifest.AppStore.EarliestReleaseDate)

	var review *resolvedReviewConfig
	if !o.cancel {
		review, err = loadReviewConfig(listingsDir)
		if err != nil {
			return err
		}
	}

	targetBuildNumber := strings.TrimSpace(o.build)
	if targetBuildNumber == "" && p != nil {
		targetBuildNumber = strings.TrimSpace(p.BundleVersion())
	}

	client := o.client
	if client == nil {
		client, err = newAppStoreClientFromEnv()
		if err != nil {
			return err
		}
	}

	appID, label, err := client.resolveReviewAppID(ctx, manifest.AppStore.AppID, manifest.AppStore.BundleID)
	if err != nil {
		return err
	}

	ver, err := client.findReviewAppStoreVersion(ctx, appID, platform, version)
	if err != nil {
		return err
	}
	if ver == nil {
		return fmt.Errorf("publish review: App Store Connect has no %s version %s for %s; run nsgo publish -store appstore first", platform, version, label)
	}

	openSub, draftSub, err := client.findReviewSubmissionsForVersion(ctx, appID, platform, ver.ID)
	if err != nil {
		return err
	}

	if o.cancel {
		return cancelAppStoreReviewSubmission(ctx, client, openSub, draftSub, label, version, platform, o.dryRun)
	}

	// Report and change nothing if this version is already waiting for or in review.
	if openSub != nil && (openSub.State == "WAITING_FOR_REVIEW" || openSub.State == "IN_REVIEW") {
		done("App Store version %s %s (%s) is already %s (submission %s); nothing changed", label, version, platform, openSub.State, openSub.ID)
		return nil
	}
	verState := ver.effectiveState()
	if verState == "WAITING_FOR_REVIEW" || verState == "IN_REVIEW" {
		done("App Store version %s %s (%s) is already %s; nothing changed", label, version, platform, verState)
		return nil
	}
	if openSub != nil && openSub.State == "CANCELING" {
		return fmt.Errorf("publish review: submission %s for %s %s is currently canceling; wait until cancellation completes before resubmitting", openSub.ID, label, version)
	}
	if openSub != nil && openSub.State == "UNRESOLVED_ISSUES" {
		return fmt.Errorf("publish review: submission %s for %s %s has unresolved issues; resolve them in App Store Connect or run nsgo publish review -cancel first", openSub.ID, label, version)
	}

	// Phase 2: Read-only readiness inspection (zero writes).
	attachedBuild, err := client.getVersionBuild(ctx, ver.ID)
	if err != nil {
		return err
	}
	var targetBuild *ascBuild
	if targetBuildNumber != "" {
		if attachedBuild != nil && attachedBuild.Version == targetBuildNumber {
			targetBuild = attachedBuild
		} else {
			targetBuild, err = client.findBuild(ctx, appID, platform, version, targetBuildNumber)
			if err != nil {
				return err
			}
		}
	} else if attachedBuild != nil {
		targetBuild = attachedBuild
	}

	var encryptionDecl *ascEncryptionDeclaration
	if targetBuild != nil && targetBuild.UsesNonExemptEncryption != nil && *targetBuild.UsesNonExemptEncryption {
		encryptionDecl, err = client.getBuildEncryptionDeclaration(ctx, targetBuild.ID)
		if err != nil {
			return err
		}
	}

	existingDetail, err := client.getVersionReviewDetail(ctx, ver.ID)
	if err != nil {
		return err
	}
	effectiveDetail := mergeReviewDetails(existingDetail, review)

	localizations, err := client.listVersionLocalizationsFull(ctx, ver.ID)
	if err != nil {
		return err
	}
	screenshotCounts := make(map[string]int, len(localizations))
	for _, loc := range localizations {
		count, err := client.countLocalizationScreenshots(ctx, loc.ID)
		if err != nil {
			return err
		}
		screenshotCounts[loc.Locale] = count
	}

	isUpdate, err := client.isAppStoreUpdate(ctx, appID, platform, ver.ID)
	if err != nil {
		return err
	}

	ageRating, err := client.getAgeRatingDeclaration(ctx, appID, ver.ID)
	if err != nil {
		return err
	}

	missing := checkAppStoreReadiness(appStoreReadinessInput{
		version:           ver,
		targetBuildNumber: targetBuildNumber,
		build:             targetBuild,
		encryptionDecl:    encryptionDecl,
		reviewDetail:      effectiveDetail,
		localizations:     localizations,
		screenshotCounts:  screenshotCounts,
		isUpdate:          isUpdate,
		ageRating:         ageRating,
	})
	if len(missing) > 0 {
		return fmt.Errorf("App Store review readiness check failed for %s %s (%s):\n  - %s",
			label, version, platform, strings.Join(missing, "\n  - "))
	}

	needAttachBuild := attachedBuild == nil || attachedBuild.ID != targetBuild.ID
	needReleaseUpdate := releaseType != "" && (ver.ReleaseType != releaseType || (releaseType == "SCHEDULED" && ver.EarliestReleaseDate != earliestReleaseDate))
	needReviewWrite := review != nil

	// Phase 3: Dry run (zero writes; never prints demo account password).
	if o.dryRun {
		if needAttachBuild {
			note("dry-run: would attach build %s (%s) to version %s (%s)", targetBuild.Version, targetBuild.ID, version, ver.ID)
		} else {
			note("dry-run: build %s (%s) is already attached to version %s (%s)", targetBuild.Version, targetBuild.ID, version, ver.ID)
		}
		if needReleaseUpdate {
			if releaseType == "SCHEDULED" {
				note("dry-run: would set release type %s (earliest release date %s)", releaseType, earliestReleaseDate)
			} else {
				note("dry-run: would set release type %s", releaseType)
			}
		}
		if needReviewWrite {
			action := "create"
			if existingDetail != nil {
				action = "update"
			}
			demoDesc := "not required"
			if review.DemoAccountRequired {
				demoDesc = fmt.Sprintf("required (user %q, password from %s)", review.DemoAccountName, appStoreDemoPasswordEnv)
			}
			note("dry-run: would %s App Review details (contact: %s %s <%s>, demo account: %s)",
				action, effectiveDetail.ContactFirstName, effectiveDetail.ContactLastName, effectiveDetail.ContactEmail, demoDesc)
			if len(review.Attachments) > 0 {
				names := make([]string, len(review.Attachments))
				for i, a := range review.Attachments {
					names[i] = filepath.Base(a)
				}
				note("dry-run: would upload %d App Review attachment(s): %s", len(review.Attachments), strings.Join(names, ", "))
			}
		}
		if draftSub != nil {
			note("dry-run: would submit existing draft review submission %s for %s %s (%s)", draftSub.ID, label, version, platform)
		} else {
			note("dry-run: would create and submit review submission for %s %s (%s)", label, version, platform)
		}
		done("dry-run: App Store version %s %s (%s) is ready for review", label, version, platform)
		return nil
	}

	// Phase 4: Apply changes and submit for review.
	if needAttachBuild {
		if err := client.attachBuildToVersion(ctx, ver.ID, targetBuild.ID); err != nil {
			return err
		}
		event("attached build %s (%s) to version %s", targetBuild.Version, targetBuild.ID, version)
	}

	if needReleaseUpdate {
		if err := client.updateVersionReleaseType(ctx, ver.ID, releaseType, earliestReleaseDate); err != nil {
			return err
		}
		event("set release type %s on version %s", releaseType, version)
	}

	if needReviewWrite {
		detailID, err := client.upsertReviewDetail(ctx, ver.ID, existingDetail, effectiveDetail)
		if err != nil {
			return redactAppStoreSecret(err, review.DemoAccountPassword)
		}
		if len(review.Attachments) > 0 {
			if err := client.replaceReviewAttachments(ctx, detailID, review.Attachments); err != nil {
				return err
			}
		}
		event("wrote App Review details (%s)", detailID)
	}

	subID, err := client.submitVersionForReview(ctx, appID, platform, ver.ID, draftSub)
	if err != nil {
		return err
	}
	done("submitted %s %s (%s) for App Review (submission %s)", label, version, platform, subID)
	return nil
}

func cancelAppStoreReviewSubmission(ctx context.Context, client *appStoreClient, openSub, draftSub *ascReviewSubmission, label, version, platform string, dryRun bool) error {
	target := cmp.Or(openSub, draftSub)
	if target == nil {
		return fmt.Errorf("publish review: no active App Store review submission found for %s %s (%s)", label, version, platform)
	}
	if target.State == "CANCELING" {
		done("App Store review submission %s for %s %s (%s) is already canceling", target.ID, label, version, platform)
		return nil
	}
	switch target.State {
	case "WAITING_FOR_REVIEW", "READY_FOR_REVIEW", "UNRESOLVED_ISSUES":
	default:
		return fmt.Errorf("publish review: cannot cancel review submission %s in state %s", target.ID, target.State)
	}
	if dryRun {
		note("dry-run: would cancel App Store review submission %s (%s) for %s %s (%s)", target.ID, target.State, label, version, platform)
		return nil
	}
	if err := client.cancelReviewSubmission(ctx, target.ID); err != nil {
		return err
	}
	done("cancelled App Store review submission %s for %s %s (%s)", target.ID, label, version, platform)
	return nil
}

func loadStoreManifestForReview(listingsDir string, p *project) (storeManifest, error) {
	var manifest storeManifest
	absDir, err := filepath.Abs(listingsDir)
	if err != nil {
		return manifest, err
	}
	manifestPath := filepath.Join(absDir, "listing.yaml")
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return manifest, fmt.Errorf("%s: %w", rel(manifestPath), err)
		}
	} else {
		if err := decodeStrictYAML(data, &manifest); err != nil {
			return manifest, fmt.Errorf("%s: %w", rel(manifestPath), err)
		}
		if manifest.Version != storeListingSchemaVersion {
			return manifest, fmt.Errorf("%s: version must be %d (got %d)", rel(manifestPath), storeListingSchemaVersion, manifest.Version)
		}
	}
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
	}
	if manifest.AppStore.Platform == "" {
		manifest.AppStore.Platform = "ios"
	}
	return manifest, nil
}

// loadReviewConfig parses optional store/review.yaml and reads demo account
// credentials from the environment only.
func loadReviewConfig(listingsDir string) (*resolvedReviewConfig, error) {
	absDir, err := filepath.Abs(listingsDir)
	if err != nil {
		return nil, err
	}
	reviewPath := filepath.Join(absDir, appStoreReviewFileName)
	data, err := os.ReadFile(reviewPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("%s: %w", rel(reviewPath), err)
	}
	if err := rejectReviewSecretFields(data, rel(reviewPath)); err != nil {
		return nil, err
	}
	var raw reviewManifest
	if err := decodeStrictYAML(data, &raw); err != nil {
		return nil, fmt.Errorf("%s: %w", rel(reviewPath), err)
	}
	if raw.Version != appStoreReviewSchemaVersion {
		return nil, fmt.Errorf("%s: version must be %d (got %d)", rel(reviewPath), appStoreReviewSchemaVersion, raw.Version)
	}

	notes := normalizeListingText(raw.Notes)
	if n := utf8.RuneCountInString(notes); n > appStoreReviewNotesMax {
		return nil, fmt.Errorf("%s: notes is %d characters (max %d)", rel(reviewPath), n, appStoreReviewNotesMax)
	}
	contact := reviewContactConfig{
		FirstName: strings.TrimSpace(raw.Contact.FirstName),
		LastName:  strings.TrimSpace(raw.Contact.LastName),
		Email:     strings.TrimSpace(raw.Contact.Email),
		Phone:     strings.TrimSpace(raw.Contact.Phone),
	}
	if contact.Email != "" && !isBareEmailAddress(contact.Email) {
		return nil, fmt.Errorf("%s: contact.email %q is not a valid email address", rel(reviewPath), contact.Email)
	}

	attachments := make([]string, 0, len(raw.Attachments))
	for _, a := range raw.Attachments {
		abs, err := resolveSafeMediaPath(absDir, absDir, a)
		if err != nil {
			return nil, fmt.Errorf("%s: attachments: %w", rel(reviewPath), err)
		}
		info, err := os.Stat(abs)
		if err != nil {
			return nil, fmt.Errorf("%s: attachments: %s: %w", rel(reviewPath), rel(abs), err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s: attachments: %s must be a regular file", rel(reviewPath), rel(abs))
		}
		if info.Size() == 0 {
			return nil, fmt.Errorf("%s: attachments: %s is empty", rel(reviewPath), rel(abs))
		}
		attachments = append(attachments, abs)
	}

	out := &resolvedReviewConfig{
		Path:                reviewPath,
		Contact:             contact,
		DemoAccountRequired: raw.DemoAccountRequired,
		Notes:               notes,
		Attachments:         attachments,
	}
	if raw.DemoAccountRequired {
		out.DemoAccountName = strings.TrimSpace(os.Getenv(appStoreDemoUserEnv))
		out.DemoAccountPassword = os.Getenv(appStoreDemoPasswordEnv)
		if n := utf8.RuneCountInString(out.DemoAccountPassword); n > appStoreReviewDemoPasswordMax {
			return nil, fmt.Errorf("%s must be %d characters or fewer", appStoreDemoPasswordEnv, appStoreReviewDemoPasswordMax)
		}
	}
	return out, nil
}

// rejectReviewSecretFields refuses any credential keys in store/review.yaml so
// demo account names and passwords are only ever read from the environment.
func rejectReviewSecretFields(data []byte, path string) error {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil
	}
	var walk func(n *yaml.Node) error
	walk = func(n *yaml.Node) error {
		if n == nil {
			return nil
		}
		if n.Kind == yaml.MappingNode {
			for i := 0; i+1 < len(n.Content); i += 2 {
				key := strings.ToLower(strings.TrimSpace(n.Content[i].Value))
				switch key {
				case "demo_account_name", "demo_account_password", "demo_account", "demo_user", "demo_password", "username", "password":
					return fmt.Errorf("%s: %q is not allowed in review.yaml; set %s and %s in the environment instead",
						path, n.Content[i].Value, appStoreDemoUserEnv, appStoreDemoPasswordEnv)
				}
				if err := walk(n.Content[i+1]); err != nil {
					return err
				}
			}
			return nil
		}
		for _, child := range n.Content {
			if err := walk(child); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(&doc)
}

func normalizeAppStoreReleaseType(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "", true
	case "manual":
		return "MANUAL", true
	case "after_approval", "after-approval":
		return "AFTER_APPROVAL", true
	case "scheduled":
		return "SCHEDULED", true
	default:
		return "", false
	}
}

func validateAppStoreReleaseSchedule(releaseType, earliestDate string) error {
	norm, ok := normalizeAppStoreReleaseType(releaseType)
	if !ok {
		return fmt.Errorf("app_store.release_type %q is invalid; use manual, after_approval or scheduled", releaseType)
	}
	earliestDate = strings.TrimSpace(earliestDate)
	if earliestDate != "" && norm != "SCHEDULED" {
		return errors.New("app_store.earliest_release_date requires app_store.release_type: scheduled")
	}
	if norm == "SCHEDULED" && earliestDate == "" {
		return errors.New("app_store.release_type scheduled requires app_store.earliest_release_date")
	}
	if earliestDate != "" {
		if _, err := time.Parse(time.RFC3339, earliestDate); err != nil {
			return fmt.Errorf("app_store.earliest_release_date %q must be an RFC 3339 timestamp (e.g. 2026-12-20T09:00:00Z)", earliestDate)
		}
	}
	return nil
}

func isBareEmailAddress(value string) bool {
	parsed, err := mail.ParseAddress(value)
	return err == nil && parsed != nil && strings.TrimSpace(parsed.Address) == value
}

func redactAppStoreSecret(err error, secret string) error {
	if err == nil || secret == "" {
		return err
	}
	msg := err.Error()
	if !strings.Contains(msg, secret) {
		return err
	}
	return errors.New(strings.ReplaceAll(msg, secret, "[REDACTED]"))
}

// App Store Connect resource types for review submission and readiness checks.

type ascAppStoreVersion struct {
	ID                  string
	Platform            string
	VersionString       string
	AppStoreState       string
	AppVersionState     string
	Copyright           string
	ReleaseType         string
	EarliestReleaseDate string
}

func (v *ascAppStoreVersion) effectiveState() string {
	if s := strings.ToUpper(strings.TrimSpace(v.AppVersionState)); s != "" {
		return s
	}
	return strings.ToUpper(strings.TrimSpace(v.AppStoreState))
}

type ascBuild struct {
	ID                      string
	Version                 string
	ProcessingState         string
	Expired                 bool
	UsesNonExemptEncryption *bool
}

type ascEncryptionDeclaration struct {
	ID    string
	State string
}

type ascReviewDetail struct {
	ID                  string
	ContactFirstName    string
	ContactLastName     string
	ContactEmail        string
	ContactPhone        string
	DemoAccountRequired bool
	DemoAccountName     string
	DemoAccountPassword string
	Notes               string
}

type ascVersionLocalization struct {
	ID          string
	Locale      string
	Description string
	Keywords    string
	SupportURL  string
	WhatsNew    string
}

type ascReviewSubmission struct {
	ID            string
	State         string
	SubmittedDate string
	VersionID     string
	ItemVersionID string
}

type ascAgeRatingDeclaration struct {
	ID    string
	Attrs map[string]any
}

func (c *appStoreClient) resolveReviewAppID(ctx context.Context, explicitAppID, bundleID string) (id, label string, err error) {
	explicitAppID = strings.TrimSpace(explicitAppID)
	bundleID = strings.TrimSpace(bundleID)
	if explicitAppID != "" {
		if bundleID != "" {
			return explicitAppID, bundleID, nil
		}
		return explicitAppID, explicitAppID, nil
	}
	var apps ascListResponse
	q := "/v1/apps?filter[bundleId]=" + url.QueryEscape(bundleID)
	if err := c.doJSON(ctx, http.MethodGet, q, nil, &apps); err != nil {
		return "", "", err
	}
	if len(apps.Data) == 0 || apps.Data[0].ID == "" {
		return "", "", fmt.Errorf("App Store Connect: no app found for bundle ID %q", bundleID)
	}
	return apps.Data[0].ID, bundleID, nil
}

func (c *appStoreClient) findReviewAppStoreVersion(ctx context.Context, appID, platform, version string) (*ascAppStoreVersion, error) {
	q := fmt.Sprintf("/v1/apps/%s/appStoreVersions?filter[platform]=%s&filter[versionString]=%s",
		url.PathEscape(appID), url.QueryEscape(platform), url.QueryEscape(version))
	var resp struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				Platform            string `json:"platform"`
				VersionString       string `json:"versionString"`
				AppStoreState       string `json:"appStoreState"`
				AppVersionState     string `json:"appVersionState"`
				Copyright           string `json:"copyright"`
				ReleaseType         string `json:"releaseType"`
				EarliestReleaseDate string `json:"earliestReleaseDate"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := c.doJSON(ctx, http.MethodGet, q, nil, &resp); err != nil {
		return nil, err
	}
	if len(resp.Data) == 0 {
		return nil, nil
	}
	v := resp.Data[0]
	return &ascAppStoreVersion{
		ID:                  v.ID,
		Platform:            v.Attributes.Platform,
		VersionString:       v.Attributes.VersionString,
		AppStoreState:       v.Attributes.AppStoreState,
		AppVersionState:     v.Attributes.AppVersionState,
		Copyright:           v.Attributes.Copyright,
		ReleaseType:         v.Attributes.ReleaseType,
		EarliestReleaseDate: v.Attributes.EarliestReleaseDate,
	}, nil
}

func (c *appStoreClient) isAppStoreUpdate(ctx context.Context, appID, platform, currentVersionID string) (bool, error) {
	q := fmt.Sprintf("/v1/apps/%s/appStoreVersions?filter[platform]=%s&limit=200",
		url.PathEscape(appID), url.QueryEscape(platform))
	var resp struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				AppStoreState   string `json:"appStoreState"`
				AppVersionState string `json:"appVersionState"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := c.doJSON(ctx, http.MethodGet, q, nil, &resp); err != nil {
		return false, err
	}
	for _, item := range resp.Data {
		if item.ID == currentVersionID {
			continue
		}
		state := strings.ToUpper(strings.TrimSpace(firstNonEmpty(item.Attributes.AppVersionState, item.Attributes.AppStoreState)))
		if isReleasedAppStoreVersionState(state) {
			return true, nil
		}
	}
	return false, nil
}

func (c *appStoreClient) getVersionBuild(ctx context.Context, versionID string) (*ascBuild, error) {
	var resp struct {
		Data *struct {
			ID         string `json:"id"`
			Attributes struct {
				Version                 string `json:"version"`
				ProcessingState         string `json:"processingState"`
				Expired                 bool   `json:"expired"`
				UsesNonExemptEncryption *bool  `json:"usesNonExemptEncryption"`
			} `json:"attributes"`
		} `json:"data"`
	}
	err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/appStoreVersions/%s/build", url.PathEscape(versionID)), nil, &resp)
	if err != nil {
		if isAppStoreNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if resp.Data == nil || resp.Data.ID == "" {
		return nil, nil
	}
	return &ascBuild{
		ID:                      resp.Data.ID,
		Version:                 resp.Data.Attributes.Version,
		ProcessingState:         resp.Data.Attributes.ProcessingState,
		Expired:                 resp.Data.Attributes.Expired,
		UsesNonExemptEncryption: resp.Data.Attributes.UsesNonExemptEncryption,
	}, nil
}

func (c *appStoreClient) findBuild(ctx context.Context, appID, platform, version, buildNumber string) (*ascBuild, error) {
	query := url.Values{
		"filter[app]":                        {appID},
		"filter[version]":                    {buildNumber},
		"filter[preReleaseVersion.platform]": {platform},
		"fields[builds]":                     {"version,processingState,expired,usesNonExemptEncryption"},
		"limit":                              {"1"},
	}
	// macOS build numbers are shared across all versions of an app. iOS starts a new sequence for each app version.
	if platform == "IOS" {
		query.Set("filter[preReleaseVersion.version]", version)
	}
	var resp struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				Version                 string `json:"version"`
				ProcessingState         string `json:"processingState"`
				Expired                 bool   `json:"expired"`
				UsesNonExemptEncryption *bool  `json:"usesNonExemptEncryption"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/v1/builds?"+query.Encode(), nil, &resp); err != nil {
		return nil, err
	}
	if len(resp.Data) == 0 || resp.Data[0].ID == "" {
		return nil, nil
	}
	b := resp.Data[0]
	return &ascBuild{
		ID:                      b.ID,
		Version:                 b.Attributes.Version,
		ProcessingState:         b.Attributes.ProcessingState,
		Expired:                 b.Attributes.Expired,
		UsesNonExemptEncryption: b.Attributes.UsesNonExemptEncryption,
	}, nil
}

func (c *appStoreClient) getBuildEncryptionDeclaration(ctx context.Context, buildID string) (*ascEncryptionDeclaration, error) {
	var resp struct {
		Data *struct {
			ID         string `json:"id"`
			Attributes struct {
				AppEncryptionDeclarationState string `json:"appEncryptionDeclarationState"`
			} `json:"attributes"`
		} `json:"data"`
	}
	err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/builds/%s/appEncryptionDeclaration", url.PathEscape(buildID)), nil, &resp)
	if err != nil {
		if isAppStoreNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if resp.Data == nil || resp.Data.ID == "" {
		return nil, nil
	}
	return &ascEncryptionDeclaration{
		ID:    resp.Data.ID,
		State: strings.ToUpper(strings.TrimSpace(resp.Data.Attributes.AppEncryptionDeclarationState)),
	}, nil
}

func (c *appStoreClient) getVersionReviewDetail(ctx context.Context, versionID string) (*ascReviewDetail, error) {
	var resp struct {
		Data *struct {
			ID         string `json:"id"`
			Attributes struct {
				ContactFirstName    string `json:"contactFirstName"`
				ContactLastName     string `json:"contactLastName"`
				ContactEmail        string `json:"contactEmail"`
				ContactPhone        string `json:"contactPhone"`
				DemoAccountRequired bool   `json:"demoAccountRequired"`
				DemoAccountName     string `json:"demoAccountName"`
				DemoAccountPassword string `json:"demoAccountPassword"`
				Notes               string `json:"notes"`
			} `json:"attributes"`
		} `json:"data"`
	}
	err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/appStoreVersions/%s/appStoreReviewDetail", url.PathEscape(versionID)), nil, &resp)
	if err != nil {
		if isAppStoreNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if resp.Data == nil || resp.Data.ID == "" {
		return nil, nil
	}
	a := resp.Data.Attributes
	return &ascReviewDetail{
		ID:                  resp.Data.ID,
		ContactFirstName:    strings.TrimSpace(a.ContactFirstName),
		ContactLastName:     strings.TrimSpace(a.ContactLastName),
		ContactEmail:        strings.TrimSpace(a.ContactEmail),
		ContactPhone:        strings.TrimSpace(a.ContactPhone),
		DemoAccountRequired: a.DemoAccountRequired,
		DemoAccountName:     strings.TrimSpace(a.DemoAccountName),
		DemoAccountPassword: a.DemoAccountPassword,
		Notes:               strings.TrimSpace(a.Notes),
	}, nil
}

func (c *appStoreClient) listVersionLocalizationsFull(ctx context.Context, versionID string) ([]ascVersionLocalization, error) {
	var resp struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				Locale      string `json:"locale"`
				Description string `json:"description"`
				Keywords    string `json:"keywords"`
				SupportURL  string `json:"supportUrl"`
				WhatsNew    string `json:"whatsNew"`
			} `json:"attributes"`
		} `json:"data"`
	}
	q := fmt.Sprintf("/v1/appStoreVersions/%s/appStoreVersionLocalizations?limit=200", url.PathEscape(versionID))
	if err := c.doJSON(ctx, http.MethodGet, q, nil, &resp); err != nil {
		return nil, err
	}
	out := make([]ascVersionLocalization, 0, len(resp.Data))
	for _, item := range resp.Data {
		out = append(out, ascVersionLocalization{
			ID:          item.ID,
			Locale:      strings.TrimSpace(item.Attributes.Locale),
			Description: strings.TrimSpace(item.Attributes.Description),
			Keywords:    strings.TrimSpace(item.Attributes.Keywords),
			SupportURL:  strings.TrimSpace(item.Attributes.SupportURL),
			WhatsNew:    strings.TrimSpace(item.Attributes.WhatsNew),
		})
	}
	slices.SortFunc(out, func(a, b ascVersionLocalization) int { return cmp.Compare(a.Locale, b.Locale) })
	return out, nil
}

func (c *appStoreClient) countLocalizationScreenshots(ctx context.Context, verLocID string) (int, error) {
	var resp struct {
		Data []struct {
			ID            string `json:"id"`
			Relationships struct {
				AppScreenshots *struct {
					Data []struct {
						ID string `json:"id"`
					} `json:"data"`
				} `json:"appScreenshots"`
			} `json:"relationships"`
		} `json:"data"`
		Included []struct {
			Type string `json:"type"`
			ID   string `json:"id"`
		} `json:"included"`
	}
	q := fmt.Sprintf("/v1/appStoreVersionLocalizations/%s/appScreenshotSets?include=appScreenshots", url.PathEscape(verLocID))
	if err := c.doJSON(ctx, http.MethodGet, q, nil, &resp); err != nil {
		return 0, err
	}
	count := 0
	for _, inc := range resp.Included {
		if inc.Type == "appScreenshots" && inc.ID != "" {
			count++
		}
	}
	if count > 0 {
		return count, nil
	}
	for _, set := range resp.Data {
		if set.Relationships.AppScreenshots != nil {
			count += len(set.Relationships.AppScreenshots.Data)
			continue
		}
		var shots ascListResponse
		if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/appScreenshotSets/%s/appScreenshots", url.PathEscape(set.ID)), nil, &shots); err != nil {
			return 0, err
		}
		count += len(shots.Data)
	}
	return count, nil
}

func (c *appStoreClient) getAgeRatingDeclaration(ctx context.Context, appID, versionID string) (*ascAgeRatingDeclaration, error) {
	decode := func(path string) (*ascAgeRatingDeclaration, error) {
		var resp struct {
			Data *struct {
				ID         string         `json:"id"`
				Attributes map[string]any `json:"attributes"`
			} `json:"data"`
		}
		err := c.doJSON(ctx, http.MethodGet, path, nil, &resp)
		if err != nil {
			if isAppStoreNotFound(err) {
				return nil, nil
			}
			return nil, err
		}
		if resp.Data == nil || resp.Data.ID == "" {
			return nil, nil
		}
		return &ascAgeRatingDeclaration{ID: resp.Data.ID, Attrs: resp.Data.Attributes}, nil
	}

	appInfoID, err := c.resolveAppInfoID(ctx, appID)
	if err == nil && appInfoID != "" {
		decl, err := decode(fmt.Sprintf("/v1/appInfos/%s/ageRatingDeclaration", url.PathEscape(appInfoID)))
		if err != nil {
			return nil, err
		}
		if decl != nil {
			return decl, nil
		}
	}
	return decode(fmt.Sprintf("/v1/appStoreVersions/%s/ageRatingDeclaration", url.PathEscape(versionID)))
}

func (c *appStoreClient) findReviewSubmissionsForVersion(ctx context.Context, appID, platform, versionID string) (openSub, draftSub *ascReviewSubmission, err error) {
	query := url.Values{
		"filter[platform]": {platform},
		"filter[state]":    {"READY_FOR_REVIEW,WAITING_FOR_REVIEW,IN_REVIEW,UNRESOLVED_ISSUES,CANCELING"},
		"limit":            {"50"},
	}
	var resp struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				State         string `json:"state"`
				SubmittedDate string `json:"submittedDate"`
			} `json:"attributes"`
			Relationships struct {
				AppStoreVersionForReview *struct {
					Data *struct {
						ID string `json:"id"`
					} `json:"data"`
				} `json:"appStoreVersionForReview"`
			} `json:"relationships"`
		} `json:"data"`
	}
	if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/apps/%s/reviewSubmissions?%s", url.PathEscape(appID), query.Encode()), nil, &resp); err != nil {
		return nil, nil, err
	}
	for _, raw := range resp.Data {
		sub := &ascReviewSubmission{
			ID:            raw.ID,
			State:         strings.ToUpper(strings.TrimSpace(raw.Attributes.State)),
			SubmittedDate: raw.Attributes.SubmittedDate,
		}
		if raw.Relationships.AppStoreVersionForReview != nil && raw.Relationships.AppStoreVersionForReview.Data != nil {
			sub.VersionID = raw.Relationships.AppStoreVersionForReview.Data.ID
		}
		matches := sub.VersionID == versionID
		if !matches && sub.VersionID == "" {
			itemVerID, err := c.findSubmissionVersionItem(ctx, sub.ID, versionID)
			if err != nil {
				return nil, nil, err
			}
			sub.ItemVersionID = itemVerID
			matches = itemVerID == versionID
		}
		if sub.State == "READY_FOR_REVIEW" {
			if matches || (draftSub == nil && sub.VersionID == "") {
				draftSub = sub
			}
			continue
		}
		if matches && openSub == nil {
			openSub = sub
		}
	}
	return openSub, draftSub, nil
}

func (c *appStoreClient) findSubmissionVersionItem(ctx context.Context, submissionID, versionID string) (string, error) {
	var resp struct {
		Data []struct {
			ID            string `json:"id"`
			Relationships struct {
				AppStoreVersion *struct {
					Data *struct {
						ID string `json:"id"`
					} `json:"data"`
				} `json:"appStoreVersion"`
			} `json:"relationships"`
		} `json:"data"`
	}
	err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/reviewSubmissions/%s/items", url.PathEscape(submissionID)), nil, &resp)
	if err != nil {
		if isAppStoreNotFound(err) {
			return "", nil
		}
		return "", err
	}
	for _, item := range resp.Data {
		if item.Relationships.AppStoreVersion != nil && item.Relationships.AppStoreVersion.Data != nil {
			if item.Relationships.AppStoreVersion.Data.ID == versionID {
				return versionID, nil
			}
		}
	}
	return "", nil
}

func (c *appStoreClient) attachBuildToVersion(ctx context.Context, versionID, buildID string) error {
	body := map[string]any{
		"data": map[string]string{
			"type": "builds",
			"id":   buildID,
		},
	}
	return c.doJSON(ctx, http.MethodPatch, fmt.Sprintf("/v1/appStoreVersions/%s/relationships/build", url.PathEscape(versionID)), body, nil)
}

func (c *appStoreClient) updateVersionReleaseType(ctx context.Context, versionID, releaseType, earliestReleaseDate string) error {
	attrs := map[string]any{
		"releaseType": releaseType,
	}
	if releaseType == "SCHEDULED" && earliestReleaseDate != "" {
		attrs["earliestReleaseDate"] = earliestReleaseDate
	}
	body := map[string]any{
		"data": map[string]any{
			"type":       "appStoreVersions",
			"id":         versionID,
			"attributes": attrs,
		},
	}
	return c.doJSON(ctx, http.MethodPatch, "/v1/appStoreVersions/"+url.PathEscape(versionID), body, nil)
}

func (c *appStoreClient) upsertReviewDetail(ctx context.Context, versionID string, existing, desired *ascReviewDetail) (string, error) {
	attrs := map[string]any{
		"contactFirstName":    desired.ContactFirstName,
		"contactLastName":     desired.ContactLastName,
		"contactEmail":        desired.ContactEmail,
		"contactPhone":        desired.ContactPhone,
		"demoAccountRequired": desired.DemoAccountRequired,
	}
	if desired.Notes != "" {
		attrs["notes"] = desired.Notes
	}
	if desired.DemoAccountRequired {
		attrs["demoAccountName"] = desired.DemoAccountName
		attrs["demoAccountPassword"] = desired.DemoAccountPassword
	}
	if existing != nil && existing.ID != "" {
		body := map[string]any{
			"data": map[string]any{
				"type":       "appStoreReviewDetails",
				"id":         existing.ID,
				"attributes": attrs,
			},
		}
		if err := c.doJSON(ctx, http.MethodPatch, "/v1/appStoreReviewDetails/"+url.PathEscape(existing.ID), body, nil); err != nil {
			return "", err
		}
		return existing.ID, nil
	}
	body := map[string]any{
		"data": map[string]any{
			"type":       "appStoreReviewDetails",
			"attributes": attrs,
			"relationships": map[string]any{
				"appStoreVersion": map[string]any{
					"data": map[string]string{"type": "appStoreVersions", "id": versionID},
				},
			},
		},
	}
	var created ascSingleResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/appStoreReviewDetails", body, &created); err != nil {
		return "", err
	}
	return created.Data.ID, nil
}

func (c *appStoreClient) replaceReviewAttachments(ctx context.Context, reviewDetailID string, files []string) error {
	if err := c.deleteExistingMedia(ctx,
		fmt.Sprintf("/v1/appStoreReviewDetails/%s/appStoreReviewAttachments", url.PathEscape(reviewDetailID)),
		"/v1/appStoreReviewAttachments"); err != nil {
		return err
	}
	for _, f := range files {
		if _, err := c.uploadMediaAsset(ctx, "appStoreReviewAttachments", "/v1/appStoreReviewAttachments",
			"appStoreReviewDetail", "appStoreReviewDetails", reviewDetailID, f, ""); err != nil {
			return fmt.Errorf("review attachment %s: %w", filepath.Base(f), err)
		}
	}
	return nil
}

func (c *appStoreClient) submitVersionForReview(ctx context.Context, appID, platform, versionID string, draftSub *ascReviewSubmission) (string, error) {
	subID := ""
	hasItem := false
	if draftSub != nil && draftSub.ID != "" {
		subID = draftSub.ID
		hasItem = draftSub.VersionID == versionID || draftSub.ItemVersionID == versionID
	} else {
		createBody := map[string]any{
			"data": map[string]any{
				"type": "reviewSubmissions",
				"attributes": map[string]any{
					"platform": platform,
				},
				"relationships": map[string]any{
					"app": map[string]any{
						"data": map[string]string{"type": "apps", "id": appID},
					},
				},
			},
		}
		var created ascSingleResponse
		if err := c.doJSON(ctx, http.MethodPost, "/v1/reviewSubmissions", createBody, &created); err != nil {
			return "", err
		}
		subID = created.Data.ID
	}

	if !hasItem {
		itemBody := map[string]any{
			"data": map[string]any{
				"type": "reviewSubmissionItems",
				"relationships": map[string]any{
					"reviewSubmission": map[string]any{
						"data": map[string]string{"type": "reviewSubmissions", "id": subID},
					},
					"appStoreVersion": map[string]any{
						"data": map[string]string{"type": "appStoreVersions", "id": versionID},
					},
				},
			},
		}
		if err := c.doJSON(ctx, http.MethodPost, "/v1/reviewSubmissionItems", itemBody, nil); err != nil {
			return "", err
		}
	}

	submitBody := map[string]any{
		"data": map[string]any{
			"type": "reviewSubmissions",
			"id":   subID,
			"attributes": map[string]any{
				"submitted": true,
			},
		},
	}
	if err := c.doJSON(ctx, http.MethodPatch, "/v1/reviewSubmissions/"+url.PathEscape(subID), submitBody, nil); err != nil {
		return "", err
	}
	return subID, nil
}

func (c *appStoreClient) cancelReviewSubmission(ctx context.Context, submissionID string) error {
	body := map[string]any{
		"data": map[string]any{
			"type": "reviewSubmissions",
			"id":   submissionID,
			"attributes": map[string]any{
				"canceled": true,
			},
		},
	}
	return c.doJSON(ctx, http.MethodPatch, "/v1/reviewSubmissions/"+url.PathEscape(submissionID), body, nil)
}

func mergeReviewDetails(existing *ascReviewDetail, cfg *resolvedReviewConfig) *ascReviewDetail {
	if existing == nil && cfg == nil {
		return nil
	}
	out := &ascReviewDetail{}
	if existing != nil {
		*out = *existing
	}
	if cfg != nil {
		if cfg.Contact.FirstName != "" {
			out.ContactFirstName = cfg.Contact.FirstName
		}
		if cfg.Contact.LastName != "" {
			out.ContactLastName = cfg.Contact.LastName
		}
		if cfg.Contact.Email != "" {
			out.ContactEmail = cfg.Contact.Email
		}
		if cfg.Contact.Phone != "" {
			out.ContactPhone = cfg.Contact.Phone
		}
		out.DemoAccountRequired = cfg.DemoAccountRequired
		if cfg.DemoAccountRequired {
			out.DemoAccountName = cfg.DemoAccountName
			out.DemoAccountPassword = cfg.DemoAccountPassword
		} else {
			out.DemoAccountName = ""
			out.DemoAccountPassword = ""
		}
		if cfg.Notes != "" {
			out.Notes = cfg.Notes
		}
	}
	return out
}

type appStoreReadinessInput struct {
	version           *ascAppStoreVersion
	targetBuildNumber string
	build             *ascBuild
	encryptionDecl    *ascEncryptionDeclaration
	reviewDetail      *ascReviewDetail
	localizations     []ascVersionLocalization
	screenshotCounts  map[string]int
	isUpdate          bool
	ageRating         *ascAgeRatingDeclaration
}

var editableAppStoreVersionStates = []string{
	"PREPARE_FOR_SUBMISSION",
	"DEVELOPER_REJECTED",
	"REJECTED",
	"METADATA_REJECTED",
	"INVALID_BINARY",
	"WAITING_FOR_EXPORT_COMPLIANCE",
}

var requiredAgeRatingBools = []string{
	"advertising",
	"ageAssurance",
	"datingAndRelationships",
	"gambling",
	"healthOrWellnessTopics",
	"lootBox",
	"messagingAndChat",
	"parentalControls",
	"sharedLocation",
	"socialMedia",
	"socialMediaAgeRestricted",
	"unrestrictedWebAccess",
	"userGeneratedContent",
}

var requiredAgeRatingLevels = []string{
	"alcoholTobaccoOrDrugUseOrReferences",
	"contests",
	"gamblingSimulated",
	"gunsOrOtherWeapons",
	"horrorOrFearThemes",
	"matureOrSuggestiveThemes",
	"medicalOrTreatmentInformation",
	"profanityOrCrudeHumor",
	"sexualContentGraphicAndNudity",
	"sexualContentOrNudity",
	"violenceCartoonOrFantasy",
	"violenceRealistic",
	"violenceRealisticProlongedGraphicOrSadistic",
}

var validAgeRatingLevels = map[string]bool{
	"NONE":                true,
	"INFREQUENT_OR_MILD":  true,
	"FREQUENT_OR_INTENSE": true,
	"INFREQUENT":          true,
	"FREQUENT":            true,
}

func checkAppStoreReadiness(in appStoreReadinessInput) []string {
	var missing []string

	// 1. Version state must be editable.
	if state := in.version.effectiveState(); state != "" && !slices.Contains(editableAppStoreVersionStates, state) {
		missing = append(missing, fmt.Sprintf("version state: version %s is in non-editable state %s", in.version.VersionString, state))
	}

	// 2. Build & export compliance.
	if in.build == nil {
		if in.targetBuildNumber != "" {
			missing = append(missing, fmt.Sprintf("build: no processed build %s found in App Store Connect", in.targetBuildNumber))
		} else {
			missing = append(missing, "build: no build attached to this version (pass -build or set build_number in nsgo.yaml)")
		}
	} else {
		if in.build.Expired {
			missing = append(missing, fmt.Sprintf("build: build %s (%s) is expired", in.build.Version, in.build.ID))
		}
		if state := strings.ToUpper(strings.TrimSpace(in.build.ProcessingState)); state != "" && state != "VALID" {
			missing = append(missing, fmt.Sprintf("build: build %s (%s) processing state is %s (must be VALID)", in.build.Version, in.build.ID, state))
		}
		if in.build.UsesNonExemptEncryption == nil {
			missing = append(missing, fmt.Sprintf("export compliance: usesNonExemptEncryption is not set for build %s (%s)", in.build.Version, in.build.ID))
		} else if *in.build.UsesNonExemptEncryption {
			if in.encryptionDecl == nil {
				missing = append(missing, fmt.Sprintf("export compliance: build %s (%s) uses non-exempt encryption but has no app encryption declaration", in.build.Version, in.build.ID))
			} else if in.encryptionDecl.State != "APPROVED" {
				missing = append(missing, fmt.Sprintf("export compliance: app encryption declaration %s is %s (must be APPROVED)", in.encryptionDecl.ID, firstNonEmpty(in.encryptionDecl.State, "UNKNOWN")))
			}
		}
	}

	// 3. App Review details (contact + demo account).
	if in.reviewDetail == nil {
		missing = append(missing, "review contact: App Review details are missing (add store/review.yaml)")
	} else {
		if in.reviewDetail.ContactFirstName == "" {
			missing = append(missing, "review contact: missing contact first_name (contactFirstName)")
		}
		if in.reviewDetail.ContactLastName == "" {
			missing = append(missing, "review contact: missing contact last_name (contactLastName)")
		}
		if in.reviewDetail.ContactEmail == "" {
			missing = append(missing, "review contact: missing contact email (contactEmail)")
		} else if !isBareEmailAddress(in.reviewDetail.ContactEmail) {
			missing = append(missing, fmt.Sprintf("review contact: contact email %q is not a valid email address", in.reviewDetail.ContactEmail))
		}
		if in.reviewDetail.ContactPhone == "" {
			missing = append(missing, "review contact: missing contact phone (contactPhone)")
		}
		if in.reviewDetail.DemoAccountRequired {
			if in.reviewDetail.DemoAccountName == "" {
				missing = append(missing, fmt.Sprintf("review demo account: demo_account_required is true; set %s", appStoreDemoUserEnv))
			}
			if in.reviewDetail.DemoAccountPassword == "" {
				missing = append(missing, fmt.Sprintf("review demo account: demo_account_required is true; set %s", appStoreDemoPasswordEnv))
			} else if utf8.RuneCountInString(in.reviewDetail.DemoAccountPassword) > appStoreReviewDemoPasswordMax {
				missing = append(missing, fmt.Sprintf("review demo account: %s exceeds %d characters", appStoreDemoPasswordEnv, appStoreReviewDemoPasswordMax))
			}
		}
	}

	// 4. Localizations & screenshots.
	if len(in.localizations) == 0 {
		missing = append(missing, "localizations: no App Store version localizations found (run nsgo publish -store appstore)")
	} else {
		for _, loc := range in.localizations {
			var locMissing []string
			if loc.Description == "" {
				locMissing = append(locMissing, "description")
			}
			if loc.Keywords == "" {
				locMissing = append(locMissing, "keywords")
			}
			if loc.SupportURL == "" {
				locMissing = append(locMissing, "supportUrl")
			}
			if in.isUpdate && loc.WhatsNew == "" {
				locMissing = append(locMissing, "whatsNew")
			}
			if len(locMissing) > 0 {
				missing = append(missing, fmt.Sprintf("localizations (%s): missing %s", loc.Locale, strings.Join(locMissing, ", ")))
			}
			if in.screenshotCounts[loc.Locale] == 0 {
				missing = append(missing, fmt.Sprintf("screenshots (%s): no screenshots uploaded", loc.Locale))
			}
		}
	}

	// 5. Age rating declaration.
	if in.ageRating == nil {
		missing = append(missing, "age rating: age rating declaration is missing")
	} else {
		var missingAge []string
		var invalidAge []string
		for _, field := range requiredAgeRatingBools {
			v, ok := in.ageRating.Attrs[field]
			if !ok || v == nil {
				missingAge = append(missingAge, field)
				continue
			}
			if _, isBool := v.(bool); !isBool {
				invalidAge = append(invalidAge, field)
			}
		}
		for _, field := range requiredAgeRatingLevels {
			v, ok := in.ageRating.Attrs[field]
			if !ok || v == nil {
				missingAge = append(missingAge, field)
				continue
			}
			s, isStr := v.(string)
			s = strings.ToUpper(strings.TrimSpace(s))
			if !isStr || s == "" {
				missingAge = append(missingAge, field)
			} else if !validAgeRatingLevels[s] {
				invalidAge = append(invalidAge, fmt.Sprintf("%s=%s", field, s))
			}
		}
		totalRequired := len(requiredAgeRatingBools) + len(requiredAgeRatingLevels)
		if len(missingAge) == totalRequired {
			missing = append(missing, "age rating: age rating declaration is unanswered")
		} else if len(missingAge) > 0 {
			missing = append(missing, fmt.Sprintf("age rating: missing %s", strings.Join(missingAge, ", ")))
		}
		if len(invalidAge) > 0 {
			missing = append(missing, fmt.Sprintf("age rating: invalid value for %s", strings.Join(invalidAge, ", ")))
		}
	}

	return missing
}
