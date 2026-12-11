package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	projectcfg "github.com/nsgo-dev/nsgo/project"
	"go.yaml.in/yaml/v3"
)

const (
	testFlightFileSchemaVersion  = 1
	betaDemoPasswordEnv          = "NSGO_BETA_DEMO_PASSWORD"
	defaultBuildPollInterval     = 5 * time.Second
	defaultBuildWaitTimeout      = 5 * time.Minute
	testFlightDiagnosticTimeout  = 2 * time.Second
	maxTestFlightPublicLinkLimit = 10000
)

// applePublishOptions holds CLI flags for nsgo publish ios|macos.
type applePublishOptions struct {
	groups                  string
	testers                 string
	testFlightFile          string
	listings                string
	usesNonExemptEncryption *bool
	submitForReview         *bool
	notify                  *bool
	dryRun                  bool
}

// testFlightFile is the strict declarative YAML file for TestFlight groups and testers.
type testFlightFile struct {
	Version int                     `yaml:"version"`
	Groups  []testFlightGroupSpec   `yaml:"groups"`
	Testers []testFlightTesterEntry `yaml:"testers"`
}

type testFlightGroupSpec struct {
	Name              string                  `yaml:"name"`
	Internal          bool                    `yaml:"internal"`
	AccessToAllBuilds *bool                   `yaml:"access_to_all_builds"`
	PublicLink        *bool                   `yaml:"public_link"`
	PublicLinkLimit   *int                    `yaml:"public_link_limit"`
	FeedbackEnabled   *bool                   `yaml:"feedback_enabled"`
	Testers           []testFlightTesterEntry `yaml:"testers"`
}

// testFlightTesterEntry accepts either an email string or a structured tester object in YAML.
type testFlightTesterEntry struct {
	Email     string   `yaml:"email"`
	FirstName string   `yaml:"first_name"`
	LastName  string   `yaml:"last_name"`
	Groups    []string `yaml:"groups"`
}

func (e *testFlightTesterEntry) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		var s string
		if err := node.Decode(&s); err != nil {
			return err
		}
		e.Email = strings.TrimSpace(s)
		return nil
	case yaml.MappingNode:
		type rawEntry struct {
			Email     string   `yaml:"email"`
			FirstName string   `yaml:"first_name"`
			LastName  string   `yaml:"last_name"`
			Groups    []string `yaml:"groups"`
		}
		rawBytes, err := yaml.Marshal(node)
		if err != nil {
			return err
		}
		var raw rawEntry
		if err := decodeStrictYAML(rawBytes, &raw); err != nil {
			return err
		}
		e.Email = strings.TrimSpace(raw.Email)
		e.FirstName = strings.TrimSpace(raw.FirstName)
		e.LastName = strings.TrimSpace(raw.LastName)
		e.Groups = raw.Groups
		return nil
	default:
		return errors.New("tester entry must be an email string or a mapping")
	}
}

type testFlightLocaleNotes struct {
	Locale              string
	WhatToTest          string
	BetaDescription     string
	FallbackDescription string
	FeedbackEmail       string
	MarketingURL        string
	PrivacyPolicyURL    string
}

type testFlightReviewDetails struct {
	ContactFirstName    string
	ContactLastName     string
	ContactEmail        string
	ContactPhone        string
	Notes               string
	DemoAccountRequired *bool
	DemoAccountName     string
	DemoAccountPassword string
}

func (r testFlightReviewDetails) hasAny() bool {
	return r.ContactFirstName != "" || r.ContactLastName != "" ||
		r.ContactEmail != "" || r.ContactPhone != "" ||
		r.Notes != "" || r.DemoAccountRequired != nil ||
		r.DemoAccountName != "" || r.DemoAccountPassword != ""
}

// testFlightPlan is the validated, locally resolved TestFlight distribution plan
// constructed before any App Store Connect API calls or upload.
type testFlightPlan struct {
	groups                  []string
	testers                 []string
	filePath                string
	file                    *testFlightFile
	usesNonExemptEncryption *bool
	submitForReview         *bool
	notify                  *bool
	feedbackEmail           string
	locales                 []testFlightLocaleNotes
	review                  testFlightReviewDetails
	dryRun                  bool
}

func (p testFlightPlan) active() bool {
	return p.dryRun || len(p.groups) > 0 || len(p.testers) > 0 ||
		p.file != nil || p.usesNonExemptEncryption != nil ||
		p.notify != nil || p.submitForReview != nil ||
		p.feedbackEmail != "" || len(p.locales) > 0 || p.review.hasAny()
}

func (p testFlightPlan) shouldSubmitForReview() bool {
	return p.submitForReview == nil || *p.submitForReview
}

type ascBetaGroup struct {
	ID                   string
	Name                 string
	IsInternalGroup      bool
	HasAccessToAllBuilds bool
}

type ascBetaTester struct {
	ID        string
	Email     string
	FirstName string
	LastName  string
}

// testFlightPreflightState holds App Store Connect resources discovered before upload.
type testFlightPreflightState struct {
	appID            string
	existingGroups   []ascBetaGroup
	existingTesters  []ascBetaTester
	groupTesters     map[string]map[string]bool // groupID -> testerID -> true
	groupsToCreate   []testFlightGroupSpec
	testersToCreate  []testFlightDesiredTester
	testersToAdd     map[string][]string // groupName -> []testerEmail (existing testers missing from existing groups)
	hasExternalGroup bool
}

type testFlightDesiredTester struct {
	Email     string
	FirstName string
	LastName  string
	Groups    []string // canonical group names from file
}

// buildTestFlightPlan loads and validates all local TestFlight configuration
// (nsgo.yaml, CLI flags, declarative TestFlight file, store listings, and env vars).
func buildTestFlightPlan(o applePublishOptions, p *project, build appleUpload) (testFlightPlan, error) {
	var plan testFlightPlan
	plan.dryRun = o.dryRun

	var cfg projectcfg.TestFlightConfig
	if p != nil {
		cfg = p.Apple.TestFlight
	}

	// Merge flags over nsgo.yaml.
	if strings.TrimSpace(o.groups) != "" {
		groups, err := parseCleanList(o.groups, "-group")
		if err != nil {
			return testFlightPlan{}, err
		}
		plan.groups = groups
	} else {
		plan.groups = slices.Clone(cfg.Groups)
	}

	if strings.TrimSpace(o.testers) != "" {
		testers, err := parseCleanEmailList(o.testers, "-tester")
		if err != nil {
			return testFlightPlan{}, err
		}
		plan.testers = testers
	} else {
		plan.testers = slices.Clone(cfg.Testers)
	}

	filePath := strings.TrimSpace(o.testFlightFile)
	if filePath != "" {
		if !filepath.IsAbs(filePath) && p != nil {
			candidate := p.resolve(filePath)
			if _, err := os.Stat(candidate); err == nil {
				filePath = candidate
			}
		}
	} else {
		filePath = cfg.File
	}
	if filePath != "" {
		tf, err := loadTestFlightFile(filePath)
		if err != nil {
			return testFlightPlan{}, err
		}
		plan.filePath = filePath
		plan.file = tf
		// When no explicit groups are selected, distribute to the groups declared in the file.
		if len(plan.groups) == 0 && len(tf.Groups) > 0 {
			for _, g := range tf.Groups {
				plan.groups = append(plan.groups, g.Name)
			}
		}
		// Top-level testers in the file with no groups are individual build testers when -tester / apple.testflight.testers are unset.
		if len(plan.testers) == 0 {
			for _, t := range tf.Testers {
				if len(t.Groups) == 0 {
					plan.testers = append(plan.testers, t.Email)
				}
			}
		}
	}

	if o.usesNonExemptEncryption != nil {
		plan.usesNonExemptEncryption = o.usesNonExemptEncryption
	} else {
		plan.usesNonExemptEncryption = cfg.UsesNonExemptEncryption
	}
	if o.submitForReview != nil {
		plan.submitForReview = o.submitForReview
	} else {
		plan.submitForReview = cfg.SubmitForReview
	}
	if o.notify != nil {
		plan.notify = o.notify
	} else {
		plan.notify = cfg.Notify
	}

	// Load localized What to Test notes, beta descriptions, feedback email and beta review details from listings.
	listingFeedback, listingReview, locales, err := loadTestFlightListings(o.listings, p, build.bundle)
	if err != nil {
		return testFlightPlan{}, err
	}
	plan.locales = locales
	plan.feedbackEmail = firstNonEmpty(cfg.FeedbackEmail, listingFeedback)
	if plan.feedbackEmail != "" && !validTestFlightEmail(plan.feedbackEmail) {
		return testFlightPlan{}, fmt.Errorf("TestFlight feedback_email %q is not a valid email address", plan.feedbackEmail)
	}

	plan.review = mergeTestFlightReview(listingReview, cfg.Review)
	if plan.review.ContactEmail != "" && !validTestFlightEmail(plan.review.ContactEmail) {
		return testFlightPlan{}, fmt.Errorf("TestFlight beta review contact_email %q is not a valid email address", plan.review.ContactEmail)
	}
	if plan.review.DemoAccountName != "" && plan.review.DemoAccountRequired == nil {
		req := true
		plan.review.DemoAccountRequired = &req
	}
	if plan.review.DemoAccountRequired != nil && *plan.review.DemoAccountRequired {
		if plan.review.DemoAccountName == "" {
			return testFlightPlan{}, errors.New("TestFlight beta review demo_account_required is true but demo_account_name is empty")
		}
		pw := os.Getenv(betaDemoPasswordEnv)
		if pw == "" {
			return testFlightPlan{}, fmt.Errorf("TestFlight beta review demo account requires %s in the environment", betaDemoPasswordEnv)
		}
		plan.review.DemoAccountPassword = pw
	}

	return plan, nil
}

func mergeTestFlightReview(listing appStoreBetaReviewConfig, cfg projectcfg.TestFlightReviewConfig) testFlightReviewDetails {
	req := listing.DemoAccountRequired
	if cfg.DemoAccountRequired != nil {
		req = cfg.DemoAccountRequired
	}
	return testFlightReviewDetails{
		ContactFirstName:    strings.TrimSpace(firstNonEmpty(cfg.ContactFirstName, listing.ContactFirstName)),
		ContactLastName:     strings.TrimSpace(firstNonEmpty(cfg.ContactLastName, listing.ContactLastName)),
		ContactEmail:        strings.TrimSpace(firstNonEmpty(cfg.ContactEmail, listing.ContactEmail)),
		ContactPhone:        strings.TrimSpace(firstNonEmpty(cfg.ContactPhone, listing.ContactPhone)),
		Notes:               normalizeListingText(firstNonEmpty(cfg.Notes, listing.Notes)),
		DemoAccountRequired: req,
		DemoAccountName:     strings.TrimSpace(firstNonEmpty(cfg.DemoAccountName, listing.DemoAccountName)),
	}
}

func loadTestFlightFile(path string) (*testFlightFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("testflight file %s: %w", rel(path), err)
	}
	var tf testFlightFile
	if err := decodeStrictYAML(data, &tf); err != nil {
		return nil, fmt.Errorf("%s: %w", rel(path), err)
	}
	if tf.Version != testFlightFileSchemaVersion {
		return nil, fmt.Errorf("%s: version must be %d (got %d)", rel(path), testFlightFileSchemaVersion, tf.Version)
	}
	if err := tf.validate(rel(path)); err != nil {
		return nil, err
	}
	return &tf, nil
}

func (f *testFlightFile) validate(label string) error {
	groupNames := make(map[string]string, len(f.Groups))
	for i := range f.Groups {
		g := &f.Groups[i]
		g.Name = strings.TrimSpace(g.Name)
		if g.Name == "" {
			return fmt.Errorf("%s: groups[%d].name is required", label, i)
		}
		key := strings.ToLower(g.Name)
		if prev, dup := groupNames[key]; dup {
			return fmt.Errorf("%s: groups[%d]: duplicate group %q (conflicts with %q)", label, i, g.Name, prev)
		}
		groupNames[key] = g.Name
		if g.Internal {
			if g.PublicLink != nil && *g.PublicLink {
				return fmt.Errorf("%s: group %q: internal groups cannot enable public_link", label, g.Name)
			}
			if g.PublicLinkLimit != nil {
				return fmt.Errorf("%s: group %q: internal groups cannot set public_link_limit", label, g.Name)
			}
		} else {
			if g.AccessToAllBuilds != nil && *g.AccessToAllBuilds {
				return fmt.Errorf("%s: group %q: access_to_all_builds applies only to internal groups", label, g.Name)
			}
			if g.PublicLinkLimit != nil {
				if *g.PublicLinkLimit < 1 || *g.PublicLinkLimit > maxTestFlightPublicLinkLimit {
					return fmt.Errorf("%s: group %q: public_link_limit must be between 1 and %d", label, g.Name, maxTestFlightPublicLinkLimit)
				}
				if g.PublicLink != nil && !*g.PublicLink {
					return fmt.Errorf("%s: group %q: public_link_limit requires public_link to be true", label, g.Name)
				}
			}
		}
		seenGroupTesters := map[string]bool{}
		for j := range g.Testers {
			t := &g.Testers[j]
			if !validTestFlightEmail(t.Email) {
				return fmt.Errorf("%s: group %q testers[%d]: %q is not a valid email address", label, g.Name, j, t.Email)
			}
			if len(t.Groups) > 0 {
				return fmt.Errorf("%s: group %q testers[%d]: nested tester cannot specify groups", label, g.Name, j)
			}
			tKey := strings.ToLower(t.Email)
			if seenGroupTesters[tKey] {
				return fmt.Errorf("%s: group %q lists tester %q twice", label, g.Name, t.Email)
			}
			seenGroupTesters[tKey] = true
		}
	}
	seenTopTesters := map[string]bool{}
	for i := range f.Testers {
		t := &f.Testers[i]
		if !validTestFlightEmail(t.Email) {
			return fmt.Errorf("%s: testers[%d]: %q is not a valid email address", label, i, t.Email)
		}
		tKey := strings.ToLower(t.Email)
		if seenTopTesters[tKey] {
			return fmt.Errorf("%s: testers lists %q twice", label, t.Email)
		}
		seenTopTesters[tKey] = true
		for j, rawGroup := range t.Groups {
			gn := strings.TrimSpace(rawGroup)
			if gn == "" {
				return fmt.Errorf("%s: tester %q groups[%d] must not be empty", label, t.Email, j)
			}
			canonical, ok := groupNames[strings.ToLower(gn)]
			if !ok {
				return fmt.Errorf("%s: tester %q references unknown group %q", label, t.Email, gn)
			}
			t.Groups[j] = canonical
		}
	}
	return nil
}

// desiredTesters merges testers declared under groups and at the top level into
// a deterministic, deduplicated list preserving first/last names and group sets.
func (f *testFlightFile) desiredTesters() []testFlightDesiredTester {
	if f == nil {
		return nil
	}
	byEmail := map[string]*testFlightDesiredTester{}
	var order []string
	upsert := func(entry testFlightTesterEntry, groups ...string) {
		key := strings.ToLower(entry.Email)
		dst, ok := byEmail[key]
		if !ok {
			dst = &testFlightDesiredTester{
				Email:     entry.Email,
				FirstName: entry.FirstName,
				LastName:  entry.LastName,
			}
			byEmail[key] = dst
			order = append(order, key)
		} else {
			if dst.FirstName == "" {
				dst.FirstName = entry.FirstName
			}
			if dst.LastName == "" {
				dst.LastName = entry.LastName
			}
		}
		for _, g := range groups {
			if !slices.Contains(dst.Groups, g) {
				dst.Groups = append(dst.Groups, g)
			}
		}
	}
	for _, g := range f.Groups {
		for _, t := range g.Testers {
			upsert(t, g.Name)
		}
	}
	for _, t := range f.Testers {
		upsert(t, t.Groups...)
	}
	out := make([]testFlightDesiredTester, 0, len(order))
	for _, k := range order {
		out = append(out, *byEmail[k])
	}
	return out
}

func (f *testFlightFile) declaresGroup(name string) bool {
	if f == nil {
		return false
	}
	for _, g := range f.Groups {
		if strings.EqualFold(g.Name, name) {
			return true
		}
	}
	return false
}

func (f *testFlightFile) declaresTester(email string) bool {
	if f == nil {
		return false
	}
	for _, t := range f.desiredTesters() {
		if strings.EqualFold(t.Email, email) {
			return true
		}
	}
	return false
}

// loadTestFlightListings reads localized What to Test notes, beta descriptions,
// feedback email and beta review details from the store listings directory.
// Supports both full store/ directories with listing.yaml and lightweight
// <listings>/<locale>/what_to_test.md layouts.
func loadTestFlightListings(dir string, p *project, bundleID string) (string, appStoreBetaReviewConfig, []testFlightLocaleNotes, error) {
	explicit := dir != "" || (p != nil && p.Store.Dir != "")
	resolvedDir := resolveStoreListingsDir(dir, ".", p)

	manifestPath := filepath.Join(resolvedDir, "listing.yaml")
	if _, err := os.Stat(manifestPath); err == nil {
		listings, err := loadStoreListings(resolvedDir, p)
		if err != nil {
			return "", appStoreBetaReviewConfig{}, nil, err
		}
		if id := strings.TrimSpace(listings.Manifest.AppStore.BundleID); id != "" && bundleID != "" && id != bundleID {
			return "", appStoreBetaReviewConfig{}, nil, fmt.Errorf("App Store listings bundle_id %q differs from package bundle ID %q", id, bundleID)
		}
		var out []testFlightLocaleNotes
		seen := map[string]string{}
		var errs []string
		for _, loc := range listings.Locales {
			a := loc.AppStore
			hasBetaFields := a.WhatToTest != "" || a.BetaDescription != "" || a.FeedbackEmail != "" || (listings.Manifest.AppStore.FeedbackEmail != "" && a.Description != "")
			if !hasBetaFields {
				continue
			}
			prefix := loc.Locale + "/listing.yaml"
			if !validAppStoreLocales[a.Locale] {
				errs = append(errs, fmt.Sprintf("%s: unsupported App Store locale %q", prefix, a.Locale))
				continue
			}
			if prev, dup := seen[a.Locale]; dup {
				errs = append(errs, fmt.Sprintf("%s: App Store locale %q duplicates %s", prefix, a.Locale, prev))
				continue
			}
			seen[a.Locale] = loc.Locale
			validateOptionalLen(&errs, prefix, "app_store what_to_test", a.WhatToTest, appStoreWhatToTestMax)
			validateOptionalLen(&errs, prefix, "app_store beta_description", a.BetaDescription, appStoreBetaDescriptionMax)
			if a.FeedbackEmail != "" && !validTestFlightEmail(a.FeedbackEmail) {
				errs = append(errs, fmt.Sprintf("%s: app_store feedback_email %q is not a valid email address", prefix, a.FeedbackEmail))
			}
			if a.MarketingURL != "" {
				if err := validateHTTPURL(a.MarketingURL); err != nil {
					errs = append(errs, fmt.Sprintf("%s: app_store marketing_url: %v", prefix, err))
				}
			}
			if a.PrivacyPolicyURL != "" {
				if err := validateHTTPURL(a.PrivacyPolicyURL); err != nil {
					errs = append(errs, fmt.Sprintf("%s: app_store privacy_policy_url: %v", prefix, err))
				}
			}
			out = append(out, testFlightLocaleNotes{
				Locale:              a.Locale,
				WhatToTest:          a.WhatToTest,
				BetaDescription:     a.BetaDescription,
				FallbackDescription: a.Description,
				FeedbackEmail:       a.FeedbackEmail,
				MarketingURL:        a.MarketingURL,
				PrivacyPolicyURL:    a.PrivacyPolicyURL,
			})
		}
		if len(errs) > 0 {
			return "", appStoreBetaReviewConfig{}, nil, fmt.Errorf("TestFlight listings validation failed:\n  %s", strings.Join(errs, "\n  "))
		}
		return strings.TrimSpace(listings.Manifest.AppStore.FeedbackEmail), listings.Manifest.AppStore.BetaReview, out, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", appStoreBetaReviewConfig{}, nil, err
	}

	// No listing.yaml: check for lightweight <dir>/<locale>/what_to_test.md or beta_description.md.
	entries, err := os.ReadDir(resolvedDir)
	if err != nil {
		if !explicit && errors.Is(err, os.ErrNotExist) {
			return "", appStoreBetaReviewConfig{}, nil, nil
		}
		return "", appStoreBetaReviewConfig{}, nil, fmt.Errorf("TestFlight listings %s: %w", rel(resolvedDir), err)
	}
	var out []testFlightLocaleNotes
	seen := map[string]string{}
	var errs []string
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		localeDir := filepath.Join(resolvedDir, entry.Name())
		wtt, err := readOptionalMarkdown(filepath.Join(localeDir, "what_to_test.md"))
		if err != nil {
			return "", appStoreBetaReviewConfig{}, nil, err
		}
		betaDesc, err := readOptionalMarkdown(filepath.Join(localeDir, "beta_description.md"))
		if err != nil {
			return "", appStoreBetaReviewConfig{}, nil, err
		}
		if wtt == "" && betaDesc == "" {
			continue
		}
		ascLocale := mapToAppStoreLocale(entry.Name())
		if !validAppStoreLocales[ascLocale] {
			errs = append(errs, fmt.Sprintf("%s: unsupported App Store locale %q", entry.Name(), ascLocale))
			continue
		}
		if prev, dup := seen[ascLocale]; dup {
			errs = append(errs, fmt.Sprintf("%s: App Store locale %q duplicates %s", entry.Name(), ascLocale, prev))
			continue
		}
		seen[ascLocale] = entry.Name()
		validateOptionalLen(&errs, entry.Name(), "what_to_test.md", wtt, appStoreWhatToTestMax)
		validateOptionalLen(&errs, entry.Name(), "beta_description.md", betaDesc, appStoreBetaDescriptionMax)
		out = append(out, testFlightLocaleNotes{
			Locale:          ascLocale,
			WhatToTest:      wtt,
			BetaDescription: betaDesc,
		})
	}
	if len(errs) > 0 {
		return "", appStoreBetaReviewConfig{}, nil, fmt.Errorf("TestFlight listings validation failed:\n  %s", strings.Join(errs, "\n  "))
	}
	slices.SortFunc(out, func(a, b testFlightLocaleNotes) int { return cmp.Compare(a.Locale, b.Locale) })
	return "", appStoreBetaReviewConfig{}, out, nil
}

func readOptionalMarkdown(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("%s: %w", rel(path), err)
	}
	return normalizeListingText(string(data)), nil
}

func parseCleanList(raw, flagName string) ([]string, error) {
	parts := splitList(raw)
	seen := make(map[string]bool, len(parts))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		v := strings.TrimSpace(p)
		if v == "" {
			continue
		}
		key := strings.ToLower(v)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("publish: %s must not be empty", flagName)
	}
	return out, nil
}

func parseCleanEmailList(raw, flagName string) ([]string, error) {
	items, err := parseCleanList(raw, flagName)
	if err != nil {
		return nil, err
	}
	for _, email := range items {
		if !validTestFlightEmail(email) {
			return nil, fmt.Errorf("publish: %s: %q is not a valid email address", flagName, email)
		}
	}
	return items, nil
}

func validTestFlightEmail(s string) bool {
	if s == "" || strings.ContainsAny(s, " \t\r\n") {
		return false
	}
	local, domain, ok := strings.Cut(s, "@")
	return ok && local != "" && domain != "" && strings.Contains(domain, ".") && !strings.Contains(domain, "@")
}

// publishWithPlan runs App Store Connect preflight, optional TestFlight group/tester
// sync, build upload with altool, and post-processing TestFlight distribution.
func (u appleUploader) publishWithPlan(ctx context.Context, file string, build appleUpload, plan testFlightPlan) error {
	_, _, err := u.publishWithPlanResult(ctx, file, build, plan)
	return err
}

func (u appleUploader) publishWithPlanResult(ctx context.Context, file string, build appleUpload, plan testFlightPlan) (applePublishResult, []string, error) {
	if u.roleCheck != nil {
		if err := u.roleCheck(ctx); err != nil {
			return applePublishResult{}, nil, err
		}
	}
	if err := checkAppleAgreementsPreflight(ctx, u.webAgreements, u.paidApp, u.webAgreementsStrict); err != nil {
		return applePublishResult{}, nil, err
	}
	appID, err := u.preflightBuild(ctx, build)
	if err != nil {
		return applePublishResult{}, nil, err
	}
	res := applePublishResult{
		AppID:       appID,
		BundleID:    build.bundle,
		Platform:    build.platform,
		Version:     build.version,
		BuildNumber: build.build,
	}
	if !plan.active() {
		if err := u.uploadPackage(ctx, file, build); err != nil {
			return applePublishResult{}, nil, err
		}
		var warnings []string
		buildID, state, lookupErr := u.lookupBuild(ctx, appID, build)
		if lookupErr != nil {
			warnings = append(warnings, fmt.Sprintf("App Store Connect build lookup after upload failed: %v", lookupErr))
		} else {
			res.BuildID = buildID
			res.ProcessingState = state
		}
		return res, warnings, nil
	}

	state, err := u.preflightTestFlight(ctx, appID, plan)
	if err != nil {
		return applePublishResult{}, nil, err
	}
	if plan.dryRun {
		reportTestFlightDryRun(build, plan, state)
		return res, nil, nil
	}

	if plan.file != nil {
		if err := u.syncTestFlightSetup(ctx, plan, state); err != nil {
			return applePublishResult{}, nil, err
		}
	}

	if err := u.uploadPackage(ctx, file, build); err != nil {
		return applePublishResult{}, nil, err
	}

	processed, err := u.waitForProcessedBuild(ctx, appID, build)
	if err != nil {
		return applePublishResult{}, nil, err
	}
	if err := u.distributeTestFlightBuild(ctx, appID, processed, build, plan, state); err != nil {
		return applePublishResult{}, nil, err
	}
	res.BuildID = processed.ID
	if ps, _ := processed.Attributes["processingState"].(string); ps != "" {
		res.ProcessingState = ps
	}
	return res, nil, nil
}

func (u appleUploader) preflightTestFlight(ctx context.Context, appID string, plan testFlightPlan) (*testFlightPreflightState, error) {
	state := &testFlightPreflightState{
		appID:        appID,
		groupTesters: map[string]map[string]bool{},
		testersToAdd: map[string][]string{},
	}

	needGroups := len(plan.groups) > 0 || (plan.file != nil && len(plan.file.Groups) > 0)
	if needGroups {
		groups, err := u.store.listBetaGroups(ctx, appID)
		if err != nil {
			return nil, fmt.Errorf("TestFlight preflight: %w", err)
		}
		state.existingGroups = groups
	}

	needTesters := len(plan.testers) > 0 || (plan.file != nil && len(plan.file.desiredTesters()) > 0)
	if needTesters {
		testers, err := u.store.listBetaTesters(ctx, appID)
		if err != nil {
			return nil, fmt.Errorf("TestFlight preflight: %w", err)
		}
		state.existingTesters = testers
	}

	// Plan declarative TestFlight file sync before upload.
	if plan.file != nil {
		existingByName := map[string]ascBetaGroup{}
		for _, g := range state.existingGroups {
			existingByName[strings.ToLower(g.Name)] = g
		}
		for _, spec := range plan.file.Groups {
			if existing, ok := existingByName[strings.ToLower(spec.Name)]; ok {
				if existing.IsInternalGroup != spec.Internal {
					return nil, fmt.Errorf("TestFlight group %q exists as internal=%t in App Store Connect, but %s declares internal=%t",
						spec.Name, existing.IsInternalGroup, rel(plan.filePath), spec.Internal)
				}
				continue
			}
			state.groupsToCreate = append(state.groupsToCreate, spec)
		}

		// Read existing group tester memberships so re-runs do not re-add testers.
		desiredTesters := plan.file.desiredTesters()
		if len(desiredTesters) > 0 {
			for _, spec := range plan.file.Groups {
				existing, ok := existingByName[strings.ToLower(spec.Name)]
				if !ok {
					continue
				}
				members, err := u.store.listRelationshipIDs(ctx, fmt.Sprintf("/v1/betaGroups/%s/relationships/betaTesters?limit=200", url.PathEscape(existing.ID)))
				if err != nil {
					return nil, fmt.Errorf("TestFlight preflight: read testers for group %q: %w", existing.Name, err)
				}
				state.groupTesters[existing.ID] = members
			}
			existingByEmail := map[string]ascBetaTester{}
			for _, t := range state.existingTesters {
				existingByEmail[strings.ToLower(t.Email)] = t
			}
			for _, dt := range desiredTesters {
				existing, ok := existingByEmail[strings.ToLower(dt.Email)]
				if !ok {
					state.testersToCreate = append(state.testersToCreate, dt)
					continue
				}
				for _, gn := range dt.Groups {
					eg, groupExists := existingByName[strings.ToLower(gn)]
					if !groupExists {
						// Group will be created during sync, so tester will need to be added to it.
						state.testersToAdd[gn] = append(state.testersToAdd[gn], existing.Email)
						continue
					}
					if !state.groupTesters[eg.ID][existing.ID] {
						state.testersToAdd[eg.Name] = append(state.testersToAdd[eg.Name], existing.Email)
					}
				}
			}
		}
	}

	// Verify every requested target group exists or will be created by the file.
	for _, nameOrID := range plan.groups {
		g, found, err := matchBetaGroup(state.existingGroups, nameOrID)
		if err != nil {
			return nil, fmt.Errorf("TestFlight preflight: %w", err)
		}
		if found {
			if !g.IsInternalGroup {
				state.hasExternalGroup = true
			}
			continue
		}
		if plan.file != nil && plan.file.declaresGroup(nameOrID) {
			for _, spec := range plan.file.Groups {
				if strings.EqualFold(spec.Name, nameOrID) && !spec.Internal {
					state.hasExternalGroup = true
				}
			}
			continue
		}
		return nil, fmt.Errorf("TestFlight beta group %q does not exist in App Store Connect; create it or declare it in apple.testflight.file", nameOrID)
	}

	// Verify every requested individual tester exists or is declared in the file.
	for _, email := range plan.testers {
		if _, ok := matchBetaTesterByEmail(state.existingTesters, email); ok {
			continue
		}
		if plan.file != nil && plan.file.declaresTester(email) {
			continue
		}
		return nil, fmt.Errorf("TestFlight tester %q does not exist in App Store Connect; add them or declare them in apple.testflight.file", email)
	}

	return state, nil
}

func reportTestFlightDryRun(build appleUpload, plan testFlightPlan, state *testFlightPreflightState) {
	note("dry-run: %s %s (%s, %s)", build.bundle, build.version, build.build, build.platform)
	if len(state.groupsToCreate) > 0 {
		names := make([]string, len(state.groupsToCreate))
		for i, g := range state.groupsToCreate {
			names[i] = g.Name
		}
		note("would create %d TestFlight group(s): %s", len(names), strings.Join(names, ", "))
	}
	if len(state.testersToCreate) > 0 {
		note("would create %d TestFlight tester(s)", len(state.testersToCreate))
	}
	if len(state.testersToAdd) > 0 {
		count := 0
		for _, list := range state.testersToAdd {
			count += len(list)
		}
		note("would add %d existing tester membership(s) to groups", count)
	}
	if !build.hasExportCompliance && plan.usesNonExemptEncryption != nil {
		note("would set usesNonExemptEncryption=%t", *plan.usesNonExemptEncryption)
	}
	if len(plan.locales) > 0 {
		locs := make([]string, len(plan.locales))
		for i, l := range plan.locales {
			locs[i] = l.Locale
		}
		note("would apply TestFlight localization(s): %s", strings.Join(locs, ", "))
	}
	if len(plan.groups) > 0 {
		note("would distribute to beta group(s): %s", strings.Join(plan.groups, ", "))
	}
	if len(plan.testers) > 0 {
		note("would assign %d individual tester(s)", len(plan.testers))
	}
	if state.hasExternalGroup && plan.shouldSubmitForReview() {
		note("would submit for Beta App Review")
	}
	done("TestFlight dry-run passed for %s %s (%s)", build.bundle, build.version, build.build)
}

// syncTestFlightSetup idempotently creates missing groups and testers declared
// in the TestFlight YAML file and ensures every declared tester belongs to its groups.
func (u appleUploader) syncTestFlightSetup(ctx context.Context, plan testFlightPlan, state *testFlightPreflightState) error {
	if plan.file == nil {
		return nil
	}
	groupsByName := map[string]ascBetaGroup{}
	for _, g := range state.existingGroups {
		groupsByName[strings.ToLower(g.Name)] = g
	}

	for _, spec := range state.groupsToCreate {
		created, err := u.store.createBetaGroup(ctx, state.appID, spec)
		if err != nil {
			return fmt.Errorf("create TestFlight group %q: %w", spec.Name, err)
		}
		state.existingGroups = append(state.existingGroups, created)
		groupsByName[strings.ToLower(created.Name)] = created
		state.groupTesters[created.ID] = map[string]bool{}
		done("created TestFlight group %q (%s)", created.Name, created.ID)
	}

	testersByEmail := map[string]ascBetaTester{}
	for _, t := range state.existingTesters {
		testersByEmail[strings.ToLower(t.Email)] = t
	}

	// Create missing testers that belong to at least one group.
	// Testers with no groups are created during build assignment (App Store Connect
	// requires at least one betaGroup or build when creating a betaTester).
	for _, dt := range state.testersToCreate {
		if len(dt.Groups) == 0 {
			continue
		}
		groupIDs := make([]string, 0, len(dt.Groups))
		for _, gn := range dt.Groups {
			g, ok := groupsByName[strings.ToLower(gn)]
			if !ok {
				return fmt.Errorf("TestFlight sync: group %q missing after creation", gn)
			}
			groupIDs = append(groupIDs, g.ID)
		}
		created, err := u.store.createBetaTester(ctx, dt.Email, dt.FirstName, dt.LastName, groupIDs, nil)
		if err != nil {
			return fmt.Errorf("create TestFlight tester %q: %w", dt.Email, err)
		}
		state.existingTesters = append(state.existingTesters, created)
		testersByEmail[strings.ToLower(created.Email)] = created
		for _, gid := range groupIDs {
			if state.groupTesters[gid] == nil {
				state.groupTesters[gid] = map[string]bool{}
			}
			state.groupTesters[gid][created.ID] = true
		}
		done("added TestFlight tester %s", created.Email)
	}

	// Add existing testers to any missing groups.
	groupNames := sortedMapKeys(state.testersToAdd)
	for _, gn := range groupNames {
		g, ok := groupsByName[strings.ToLower(gn)]
		if !ok {
			return fmt.Errorf("TestFlight sync: group %q not found", gn)
		}
		var missingIDs []string
		for _, email := range state.testersToAdd[gn] {
			t, ok := testersByEmail[strings.ToLower(email)]
			if !ok {
				continue
			}
			if state.groupTesters[g.ID][t.ID] {
				continue
			}
			missingIDs = append(missingIDs, t.ID)
		}
		if len(missingIDs) == 0 {
			continue
		}
		if err := u.store.addBetaTestersToGroup(ctx, g.ID, missingIDs); err != nil {
			return fmt.Errorf("add testers to TestFlight group %q: %w", g.Name, err)
		}
		if state.groupTesters[g.ID] == nil {
			state.groupTesters[g.ID] = map[string]bool{}
		}
		for _, id := range missingIDs {
			state.groupTesters[g.ID][id] = true
		}
		done("added %d tester(s) to TestFlight group %q", len(missingIDs), g.Name)
	}
	return nil
}

func (u appleUploader) waitForProcessedBuild(ctx context.Context, appID string, build appleUpload) (ascResource, error) {
	interval := u.pollInterval
	if interval <= 0 {
		interval = defaultBuildPollInterval
	}
	timeout := u.waitTimeout
	if timeout <= 0 {
		timeout = defaultBuildWaitTimeout
	}
	deadline := time.Now().Add(timeout)

	query := url.Values{
		"filter[app]":                        {appID},
		"filter[version]":                    {build.build},
		"filter[preReleaseVersion.platform]": {build.platform},
		"sort":                               {"-uploadedDate"},
		"limit":                              {"5"},
	}
	if build.platform == "IOS" {
		query.Set("filter[preReleaseVersion.version]", build.version)
	}

	for {
		builds, err := u.list(ctx, "builds", query)
		if err != nil {
			return ascResource{}, err
		}
		if len(builds) > 0 {
			var failed *ascResource
			var failedState string
			hasActive := false
			for i := range builds {
				res := builds[i]
				state, _ := res.Attributes["processingState"].(string)
				switch strings.ToUpper(strings.TrimSpace(state)) {
				case "VALID":
					return res, nil
				case "FAILED", "INVALID":
					if failed == nil {
						failed = &builds[i]
						failedState = state
					}
				default:
					hasActive = true
				}
			}
			if !hasActive && failed != nil {
				return ascResource{}, fmt.Errorf("App Store Connect build %s (%s) processing ended in state %s", build.build, failed.ID, failedState)
			}
		}
		if time.Now().After(deadline) {
			return ascResource{}, fmt.Errorf("timed out waiting for App Store Connect build %s (%s) to become VALID", build.build, build.platform)
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ascResource{}, ctx.Err()
		case <-timer.C:
		}
	}
}

// distributeTestFlightBuild applies export compliance, beta localizations,
// What to Test notes, beta review details, group/tester assignments and
// Beta App Review submission idempotently to a processed build.
func (u appleUploader) distributeTestFlightBuild(ctx context.Context, appID string, buildRes ascResource, build appleUpload, plan testFlightPlan, state *testFlightPreflightState) error {
	buildID := buildRes.ID
	if buildID == "" {
		return errors.New("App Store Connect returned a build without an ID")
	}

	// Resolve target beta groups against current ASC groups.
	var targetGroups []ascBetaGroup
	hasExternal := false
	for _, nameOrID := range plan.groups {
		g, found, err := matchBetaGroup(state.existingGroups, nameOrID)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("TestFlight beta group %q not found in App Store Connect", nameOrID)
		}
		targetGroups = append(targetGroups, g)
		if !g.IsInternalGroup {
			hasExternal = true
		}
	}

	// Validate build eligibility before mutating anything.
	if expired, _ := buildRes.Attributes["expired"].(bool); expired {
		return fmt.Errorf("App Store Connect build %s has expired and cannot be distributed to TestFlight", buildID)
	}
	if audience, _ := buildRes.Attributes["buildAudienceType"].(string); hasExternal && strings.EqualFold(audience, "INTERNAL_ONLY") {
		return fmt.Errorf("App Store Connect build %s is INTERNAL_ONLY and cannot be distributed to external beta groups", buildID)
	}

	// 1. Answer export compliance when Info.plist omitted ITSAppUsesNonExemptEncryption.
	if !build.hasExportCompliance && plan.usesNonExemptEncryption != nil {
		want := *plan.usesNonExemptEncryption
		cur, hasCur := buildRes.Attributes["usesNonExemptEncryption"].(bool)
		if !hasCur || cur != want {
			body := map[string]any{
				"data": map[string]any{
					"type": "builds",
					"id":   buildID,
					"attributes": map[string]any{
						"usesNonExemptEncryption": want,
					},
				},
			}
			if err := u.store.doJSON(ctx, http.MethodPatch, "/v1/builds/"+url.PathEscape(buildID), body, nil); err != nil {
				return fmt.Errorf("set export compliance on build %s: %w", buildID, err)
			}
			done("set export compliance usesNonExemptEncryption=%t on build %s", want, build.build)
		}
	}

	// 2. Configure TestFlight automatic notifications when explicitly requested.
	if plan.notify != nil {
		if err := u.store.setBuildAutoNotify(ctx, buildID, *plan.notify); err != nil {
			return fmt.Errorf("set TestFlight notification preference on build %s: %w", buildID, err)
		}
	}

	// 3. Upsert betaAppLocalizations (beta description, feedback email, URLs).
	if err := u.upsertBetaAppLocalizations(ctx, appID, plan); err != nil {
		return err
	}

	// 4. Upsert per-locale What to Test notes (betaBuildLocalizations).
	if err := u.upsertBetaBuildLocalizations(ctx, buildID, plan.locales); err != nil {
		return err
	}

	// 5. Update Beta App Review details (contact, notes, demo account).
	if plan.review.hasAny() {
		if err := u.updateBetaAppReviewDetail(ctx, appID, plan.review); err != nil {
			return err
		}
	}

	// 6. Add build to target beta groups (skipping internal all-builds groups and already-assigned groups).
	if len(targetGroups) > 0 {
		if err := u.assignBuildBetaGroups(ctx, buildID, targetGroups); err != nil {
			return err
		}
	}

	// 7. Assign individual testers.
	if len(plan.testers) > 0 {
		if err := u.assignBuildIndividualTesters(ctx, buildID, plan, state); err != nil {
			return err
		}
	}

	// 8. Submit for Beta App Review when distributing to external groups.
	if hasExternal && plan.shouldSubmitForReview() {
		if err := u.submitBuildBetaReview(ctx, buildID); err != nil {
			return err
		}
	}

	return nil
}

func (u appleUploader) upsertBetaAppLocalizations(ctx context.Context, appID string, plan testFlightPlan) error {
	type desiredLoc struct {
		locale string
		attrs  map[string]any
	}
	var wanted []desiredLoc
	for _, loc := range plan.locales {
		attrs := map[string]any{}
		fe := firstNonEmpty(loc.FeedbackEmail, plan.feedbackEmail)
		desc := loc.BetaDescription
		if desc == "" && fe != "" {
			desc = loc.FallbackDescription
		}
		if desc != "" {
			attrs["description"] = desc
		}
		if fe != "" {
			attrs["feedbackEmail"] = fe
		}
		if len(attrs) > 0 {
			if loc.MarketingURL != "" {
				attrs["marketingUrl"] = loc.MarketingURL
			}
			if loc.PrivacyPolicyURL != "" {
				attrs["privacyPolicyUrl"] = loc.PrivacyPolicyURL
			}
			wanted = append(wanted, desiredLoc{locale: loc.Locale, attrs: attrs})
		}
	}
	if len(wanted) == 0 && plan.feedbackEmail == "" {
		return nil
	}

	existingList, err := u.store.listAll(ctx, fmt.Sprintf("/v1/apps/%s/betaAppLocalizations?limit=200", url.PathEscape(appID)))
	if err != nil {
		return fmt.Errorf("list betaAppLocalizations: %w", err)
	}
	existingByLocale := map[string]ascResource{}
	for _, item := range existingList {
		if locale, _ := item.Attributes["locale"].(string); locale != "" {
			existingByLocale[locale] = item
		}
	}

	// If only a global feedback_email was configured without locale listings, update existing localizations.
	if len(wanted) == 0 && plan.feedbackEmail != "" {
		for _, item := range existingList {
			cur, _ := item.Attributes["feedbackEmail"].(string)
			if cur == plan.feedbackEmail {
				continue
			}
			body := map[string]any{
				"data": map[string]any{
					"type":       "betaAppLocalizations",
					"id":         item.ID,
					"attributes": map[string]any{"feedbackEmail": plan.feedbackEmail},
				},
			}
			if err := u.store.doJSON(ctx, http.MethodPatch, "/v1/betaAppLocalizations/"+url.PathEscape(item.ID), body, nil); err != nil {
				return fmt.Errorf("update betaAppLocalization %s: %w", item.ID, err)
			}
		}
		return nil
	}

	for _, w := range wanted {
		if existing, ok := existingByLocale[w.locale]; ok {
			diff := diffAttributes(existing.Attributes, w.attrs)
			if len(diff) == 0 {
				continue
			}
			body := map[string]any{
				"data": map[string]any{
					"type":       "betaAppLocalizations",
					"id":         existing.ID,
					"attributes": diff,
				},
			}
			if err := u.store.doJSON(ctx, http.MethodPatch, "/v1/betaAppLocalizations/"+url.PathEscape(existing.ID), body, nil); err != nil {
				return fmt.Errorf("update betaAppLocalization (%s): %w", w.locale, err)
			}
		} else {
			attrs := map[string]any{"locale": w.locale}
			maps.Copy(attrs, w.attrs)
			body := map[string]any{
				"data": map[string]any{
					"type":       "betaAppLocalizations",
					"attributes": attrs,
					"relationships": map[string]any{
						"app": map[string]any{
							"data": map[string]string{"type": "apps", "id": appID},
						},
					},
				},
			}
			if err := u.store.doJSON(ctx, http.MethodPost, "/v1/betaAppLocalizations", body, nil); err != nil {
				return fmt.Errorf("create betaAppLocalization (%s): %w", w.locale, err)
			}
		}
	}
	return nil
}

func (u appleUploader) upsertBetaBuildLocalizations(ctx context.Context, buildID string, locales []testFlightLocaleNotes) error {
	var withNotes []testFlightLocaleNotes
	for _, loc := range locales {
		if loc.WhatToTest != "" {
			withNotes = append(withNotes, loc)
		}
	}
	if len(withNotes) == 0 {
		return nil
	}
	existingList, err := u.store.listAll(ctx, fmt.Sprintf("/v1/builds/%s/betaBuildLocalizations?limit=200", url.PathEscape(buildID)))
	if err != nil {
		return fmt.Errorf("list betaBuildLocalizations: %w", err)
	}
	existingByLocale := map[string]ascResource{}
	for _, item := range existingList {
		if locale, _ := item.Attributes["locale"].(string); locale != "" {
			existingByLocale[locale] = item
		}
	}
	updated := 0
	for _, loc := range withNotes {
		if existing, ok := existingByLocale[loc.Locale]; ok {
			if cur, _ := existing.Attributes["whatsNew"].(string); cur == loc.WhatToTest {
				continue
			}
			body := map[string]any{
				"data": map[string]any{
					"type":       "betaBuildLocalizations",
					"id":         existing.ID,
					"attributes": map[string]any{"whatsNew": loc.WhatToTest},
				},
			}
			if err := u.store.doJSON(ctx, http.MethodPatch, "/v1/betaBuildLocalizations/"+url.PathEscape(existing.ID), body, nil); err != nil {
				return fmt.Errorf("update What to Test (%s): %w", loc.Locale, err)
			}
			updated++
		} else {
			body := map[string]any{
				"data": map[string]any{
					"type": "betaBuildLocalizations",
					"attributes": map[string]any{
						"locale":   loc.Locale,
						"whatsNew": loc.WhatToTest,
					},
					"relationships": map[string]any{
						"build": map[string]any{
							"data": map[string]string{"type": "builds", "id": buildID},
						},
					},
				},
			}
			if err := u.store.doJSON(ctx, http.MethodPost, "/v1/betaBuildLocalizations", body, nil); err != nil {
				return fmt.Errorf("create What to Test (%s): %w", loc.Locale, err)
			}
			updated++
		}
	}
	if updated > 0 {
		done("set What to Test notes in %d locale(s)", updated)
	}
	return nil
}

func (u appleUploader) updateBetaAppReviewDetail(ctx context.Context, appID string, review testFlightReviewDetails) error {
	var resp ascSingleResponse
	if err := u.store.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/apps/%s/betaAppReviewDetail", url.PathEscape(appID)), nil, &resp); err != nil {
		return fmt.Errorf("read betaAppReviewDetail: %w", err)
	}
	if resp.Data.ID == "" {
		return fmt.Errorf("App Store Connect returned no betaAppReviewDetail for app %s", appID)
	}
	desired := map[string]any{}
	if review.ContactFirstName != "" {
		desired["contactFirstName"] = review.ContactFirstName
	}
	if review.ContactLastName != "" {
		desired["contactLastName"] = review.ContactLastName
	}
	if review.ContactEmail != "" {
		desired["contactEmail"] = review.ContactEmail
	}
	if review.ContactPhone != "" {
		desired["contactPhone"] = review.ContactPhone
	}
	if review.Notes != "" {
		desired["notes"] = review.Notes
	}
	if review.DemoAccountRequired != nil {
		desired["demoAccountRequired"] = *review.DemoAccountRequired
	}
	if review.DemoAccountName != "" {
		desired["demoAccountName"] = review.DemoAccountName
	}
	diff := diffAttributes(resp.Data.Attributes, desired)
	if review.DemoAccountPassword != "" {
		diff["demoAccountPassword"] = review.DemoAccountPassword
	}
	if len(diff) == 0 {
		return nil
	}
	body := map[string]any{
		"data": map[string]any{
			"type":       "betaAppReviewDetails",
			"id":         resp.Data.ID,
			"attributes": diff,
		},
	}
	if err := u.store.doJSON(ctx, http.MethodPatch, "/v1/betaAppReviewDetails/"+url.PathEscape(resp.Data.ID), body, nil); err != nil {
		return fmt.Errorf("update betaAppReviewDetail: %w", err)
	}
	done("updated Beta App Review details")
	return nil
}

func (u appleUploader) assignBuildBetaGroups(ctx context.Context, buildID string, groups []ascBetaGroup) error {
	var toAdd []ascBetaGroup
	for _, g := range groups {
		if g.IsInternalGroup && g.HasAccessToAllBuilds {
			note("skipped internal group %q (already receives all builds)", g.Name)
			continue
		}
		existingBuilds, err := u.store.listRelationshipIDs(ctx, fmt.Sprintf("/v1/betaGroups/%s/relationships/builds?limit=200", url.PathEscape(g.ID)))
		if err != nil {
			return fmt.Errorf("read builds for TestFlight group %q: %w", g.Name, err)
		}
		if existingBuilds[buildID] {
			continue
		}
		toAdd = append(toAdd, g)
	}
	if len(toAdd) == 0 {
		return nil
	}
	relData := make([]map[string]string, len(toAdd))
	names := make([]string, len(toAdd))
	includesExternal := false
	for i, g := range toAdd {
		relData[i] = map[string]string{"type": "betaGroups", "id": g.ID}
		names[i] = g.Name
		if !g.IsInternalGroup {
			includesExternal = true
		}
	}
	body := map[string]any{"data": relData}
	if err := u.store.doJSON(ctx, http.MethodPost, fmt.Sprintf("/v1/builds/%s/relationships/betaGroups", url.PathEscape(buildID)), body, nil); err != nil {
		return u.diagnoseBetaGroupAddFailure(ctx, buildID, includesExternal, err)
	}
	done("distributed build to TestFlight group(s): %s", strings.Join(names, ", "))
	return nil
}

// diagnoseBetaGroupAddFailure enriches HTTP 422 responses from adding beta
// groups with current build processing, expiry and export compliance state.
func (u appleUploader) diagnoseBetaGroupAddFailure(ctx context.Context, buildID string, includesExternal bool, origErr error) error {
	if apiErr, ok := errors.AsType[*appStoreError](origErr); !ok || apiErr.StatusCode != http.StatusUnprocessableEntity {
		return fmt.Errorf("add TestFlight beta groups: %w", origErr)
	}
	diagCtx, cancel := context.WithTimeout(ctx, testFlightDiagnosticTimeout)
	defer cancel()

	var hints []string
	var buildResp ascSingleResponse
	if err := u.store.doJSON(diagCtx, http.MethodGet, "/v1/builds/"+url.PathEscape(buildID), nil, &buildResp); err == nil {
		attrs := buildResp.Data.Attributes
		if state, _ := attrs["processingState"].(string); state != "" && !strings.EqualFold(state, "VALID") {
			hints = append(hints, fmt.Sprintf("build processingState=%s", state))
		}
		if expired, _ := attrs["expired"].(bool); expired {
			hints = append(hints, "build is expired")
		}
		if _, ok := attrs["usesNonExemptEncryption"].(bool); !ok {
			hints = append(hints, "export compliance is missing (set apple.testflight.uses_non_exempt_encryption or apple.info.ITSAppUsesNonExemptEncryption)")
		}
		if audience, _ := attrs["buildAudienceType"].(string); includesExternal && strings.EqualFold(audience, "INTERNAL_ONLY") {
			hints = append(hints, "buildAudienceType=INTERNAL_ONLY cannot be distributed to external groups")
		}
	}
	if includesExternal {
		var detail ascSingleResponse
		if err := u.store.doJSON(diagCtx, http.MethodGet, fmt.Sprintf("/v1/builds/%s/buildBetaDetail", url.PathEscape(buildID)), nil, &detail); err == nil {
			if extState, _ := detail.Data.Attributes["externalBuildState"].(string); extState != "" {
				hints = append(hints, fmt.Sprintf("externalBuildState=%s", extState))
				if strings.EqualFold(extState, "MISSING_EXPORT_COMPLIANCE") {
					hints = append(hints, "set apple.testflight.uses_non_exempt_encryption or -uses-non-exempt-encryption=false")
				}
			}
		}
	}
	if len(hints) == 0 {
		return fmt.Errorf("add TestFlight beta groups: %w", origErr)
	}
	return fmt.Errorf("add TestFlight beta groups: %w (%s)", origErr, strings.Join(hints, "; "))
}

func (u appleUploader) assignBuildIndividualTesters(ctx context.Context, buildID string, plan testFlightPlan, state *testFlightPreflightState) error {
	existingAttached, err := u.store.listRelationshipIDs(ctx, fmt.Sprintf("/v1/builds/%s/relationships/individualTesters?limit=200", url.PathEscape(buildID)))
	if err != nil {
		return fmt.Errorf("read individual testers for build %s: %w", buildID, err)
	}

	var toAttachIDs []string
	createdCount := 0
	for _, email := range plan.testers {
		if existing, ok := matchBetaTesterByEmail(state.existingTesters, email); ok {
			if !existingAttached[existing.ID] {
				toAttachIDs = append(toAttachIDs, existing.ID)
			}
			continue
		}
		// Tester declared in file without groups: create directly against this build.
		var firstName, lastName string
		if plan.file != nil {
			for _, dt := range plan.file.desiredTesters() {
				if strings.EqualFold(dt.Email, email) {
					firstName, lastName = dt.FirstName, dt.LastName
					break
				}
			}
		}
		created, err := u.store.createBetaTester(ctx, email, firstName, lastName, nil, []string{buildID})
		if err != nil {
			return fmt.Errorf("create individual TestFlight tester %q: %w", email, err)
		}
		state.existingTesters = append(state.existingTesters, created)
		existingAttached[created.ID] = true
		createdCount++
	}

	if len(toAttachIDs) > 0 {
		relData := make([]map[string]string, len(toAttachIDs))
		for i, id := range toAttachIDs {
			relData[i] = map[string]string{"type": "betaTesters", "id": id}
		}
		body := map[string]any{"data": relData}
		if err := u.store.doJSON(ctx, http.MethodPost, fmt.Sprintf("/v1/builds/%s/relationships/individualTesters", url.PathEscape(buildID)), body, nil); err != nil {
			return fmt.Errorf("assign individual TestFlight testers: %w", err)
		}
	}
	if total := len(toAttachIDs) + createdCount; total > 0 {
		done("assigned %d individual TestFlight tester(s)", total)
	}
	return nil
}

func (u appleUploader) submitBuildBetaReview(ctx context.Context, buildID string) error {
	var existing ascSingleResponse
	err := u.store.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/builds/%s/betaAppReviewSubmission", url.PathEscape(buildID)), nil, &existing)
	if err != nil {
		if apiErr, ok := errors.AsType[*appStoreError](err); !ok || apiErr.StatusCode != http.StatusNotFound {
			return fmt.Errorf("check Beta App Review submission: %w", err)
		}
	} else if existing.Data.ID != "" {
		state, _ := existing.Data.Attributes["betaReviewState"].(string)
		switch strings.ToUpper(strings.TrimSpace(state)) {
		case "WAITING_FOR_REVIEW", "IN_REVIEW", "APPROVED":
			note("build %s is already submitted for Beta App Review (%s)", buildID, state)
			return nil
		}
	}

	body := map[string]any{
		"data": map[string]any{
			"type": "betaAppReviewSubmissions",
			"relationships": map[string]any{
				"build": map[string]any{
					"data": map[string]string{"type": "builds", "id": buildID},
				},
			},
		},
	}
	if err := u.store.doJSON(ctx, http.MethodPost, "/v1/betaAppReviewSubmissions", body, nil); err != nil {
		return fmt.Errorf("submit build %s for Beta App Review: %w", buildID, err)
	}
	done("submitted build %s for Beta App Review", buildID)
	return nil
}

func (c *appStoreClient) listBetaGroups(ctx context.Context, appID string) ([]ascBetaGroup, error) {
	items, err := c.listAll(ctx, fmt.Sprintf("/v1/apps/%s/betaGroups?limit=200", url.PathEscape(appID)))
	if err != nil {
		return nil, err
	}
	out := make([]ascBetaGroup, 0, len(items))
	for _, item := range items {
		name, _ := item.Attributes["name"].(string)
		internal, _ := item.Attributes["isInternalGroup"].(bool)
		allBuilds, _ := item.Attributes["hasAccessToAllBuilds"].(bool)
		out = append(out, ascBetaGroup{
			ID:                   item.ID,
			Name:                 name,
			IsInternalGroup:      internal,
			HasAccessToAllBuilds: allBuilds,
		})
	}
	return out, nil
}

func (c *appStoreClient) createBetaGroup(ctx context.Context, appID string, spec testFlightGroupSpec) (ascBetaGroup, error) {
	attrs := map[string]any{
		"name":            spec.Name,
		"isInternalGroup": spec.Internal,
	}
	if spec.Internal && spec.AccessToAllBuilds != nil {
		attrs["hasAccessToAllBuilds"] = *spec.AccessToAllBuilds
	}
	if !spec.Internal {
		if spec.PublicLink != nil {
			attrs["publicLinkEnabled"] = *spec.PublicLink
		}
		if spec.PublicLinkLimit != nil {
			attrs["publicLinkEnabled"] = true
			attrs["publicLinkLimitEnabled"] = true
			attrs["publicLinkLimit"] = *spec.PublicLinkLimit
		}
	}
	if spec.FeedbackEnabled != nil {
		attrs["feedbackEnabled"] = *spec.FeedbackEnabled
	}
	body := map[string]any{
		"data": map[string]any{
			"type":       "betaGroups",
			"attributes": attrs,
			"relationships": map[string]any{
				"app": map[string]any{
					"data": map[string]string{"type": "apps", "id": appID},
				},
			},
		},
	}
	var created ascSingleResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/betaGroups", body, &created); err != nil {
		return ascBetaGroup{}, err
	}
	allBuilds, _ := created.Data.Attributes["hasAccessToAllBuilds"].(bool)
	if spec.Internal && spec.AccessToAllBuilds != nil {
		allBuilds = *spec.AccessToAllBuilds
	}
	return ascBetaGroup{
		ID:                   created.Data.ID,
		Name:                 spec.Name,
		IsInternalGroup:      spec.Internal,
		HasAccessToAllBuilds: allBuilds,
	}, nil
}

func (c *appStoreClient) listBetaTesters(ctx context.Context, appID string) ([]ascBetaTester, error) {
	items, err := c.listAll(ctx, fmt.Sprintf("/v1/betaTesters?filter[apps]=%s&limit=200", url.QueryEscape(appID)))
	if err != nil {
		return nil, err
	}
	out := make([]ascBetaTester, 0, len(items))
	for _, item := range items {
		email, _ := item.Attributes["email"].(string)
		first, _ := item.Attributes["firstName"].(string)
		last, _ := item.Attributes["lastName"].(string)
		out = append(out, ascBetaTester{
			ID:        item.ID,
			Email:     email,
			FirstName: first,
			LastName:  last,
		})
	}
	return out, nil
}

func (c *appStoreClient) createBetaTester(ctx context.Context, email, firstName, lastName string, groupIDs, buildIDs []string) (ascBetaTester, error) {
	attrs := map[string]any{
		"email": email,
	}
	if firstName != "" {
		attrs["firstName"] = firstName
	}
	if lastName != "" {
		attrs["lastName"] = lastName
	}
	rels := map[string]any{}
	if len(groupIDs) > 0 {
		relData := make([]map[string]string, len(groupIDs))
		for i, id := range groupIDs {
			relData[i] = map[string]string{"type": "betaGroups", "id": id}
		}
		rels["betaGroups"] = map[string]any{"data": relData}
	}
	if len(buildIDs) > 0 {
		relData := make([]map[string]string, len(buildIDs))
		for i, id := range buildIDs {
			relData[i] = map[string]string{"type": "builds", "id": id}
		}
		rels["builds"] = map[string]any{"data": relData}
	}
	dataObj := map[string]any{
		"type":       "betaTesters",
		"attributes": attrs,
	}
	if len(rels) > 0 {
		dataObj["relationships"] = rels
	}
	var created ascSingleResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/betaTesters", map[string]any{"data": dataObj}, &created); err != nil {
		return ascBetaTester{}, err
	}
	return ascBetaTester{
		ID:        created.Data.ID,
		Email:     email,
		FirstName: firstName,
		LastName:  lastName,
	}, nil
}

func (c *appStoreClient) addBetaTestersToGroup(ctx context.Context, groupID string, testerIDs []string) error {
	relData := make([]map[string]string, len(testerIDs))
	for i, id := range testerIDs {
		relData[i] = map[string]string{"type": "betaTesters", "id": id}
	}
	return c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/v1/betaGroups/%s/relationships/betaTesters", url.PathEscape(groupID)), map[string]any{"data": relData}, nil)
}

func (c *appStoreClient) listRelationshipIDs(ctx context.Context, path string) (map[string]bool, error) {
	items, err := c.listAll(ctx, path)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(items))
	for _, item := range items {
		if item.ID != "" {
			out[item.ID] = true
		}
	}
	return out, nil
}

func (c *appStoreClient) setBuildAutoNotify(ctx context.Context, buildID string, notify bool) error {
	var detail ascSingleResponse
	if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/builds/%s/buildBetaDetail", url.PathEscape(buildID)), nil, &detail); err != nil {
		return err
	}
	if detail.Data.ID == "" {
		return fmt.Errorf("App Store Connect returned no buildBetaDetail for build %s", buildID)
	}
	if cur, ok := detail.Data.Attributes["autoNotifyEnabled"].(bool); ok && cur == notify {
		return nil
	}
	body := map[string]any{
		"data": map[string]any{
			"type": "buildBetaDetails",
			"id":   detail.Data.ID,
			"attributes": map[string]any{
				"autoNotifyEnabled": notify,
			},
		},
	}
	return c.doJSON(ctx, http.MethodPatch, "/v1/buildBetaDetails/"+url.PathEscape(detail.Data.ID), body, nil)
}

func matchBetaGroup(groups []ascBetaGroup, nameOrID string) (ascBetaGroup, bool, error) {
	// 1. Exact ID match.
	for _, g := range groups {
		if g.ID == nameOrID {
			return g, true, nil
		}
	}
	// 2. Exact name match.
	var exact []ascBetaGroup
	for _, g := range groups {
		if g.Name == nameOrID {
			exact = append(exact, g)
		}
	}
	if len(exact) == 1 {
		return exact[0], true, nil
	}
	if len(exact) > 1 {
		return ascBetaGroup{}, false, fmt.Errorf("TestFlight beta group %q matches %d groups; specify the group ID", nameOrID, len(exact))
	}
	// 3. Case-insensitive name match.
	var ci []ascBetaGroup
	for _, g := range groups {
		if strings.EqualFold(g.Name, nameOrID) {
			ci = append(ci, g)
		}
	}
	if len(ci) == 1 {
		return ci[0], true, nil
	}
	if len(ci) > 1 {
		return ascBetaGroup{}, false, fmt.Errorf("TestFlight beta group %q matches %d groups; specify the group ID", nameOrID, len(ci))
	}
	return ascBetaGroup{}, false, nil
}

func matchBetaTesterByEmail(testers []ascBetaTester, email string) (ascBetaTester, bool) {
	for _, t := range testers {
		if strings.EqualFold(t.Email, email) {
			return t, true
		}
	}
	return ascBetaTester{}, false
}

func diffAttributes(existing, desired map[string]any) map[string]any {
	diff := map[string]any{}
	for k, want := range desired {
		if cur, ok := existing[k]; ok && cur == want {
			continue
		}
		diff[k] = want
	}
	return diff
}
