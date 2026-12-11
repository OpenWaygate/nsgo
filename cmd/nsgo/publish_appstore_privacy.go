// App Store App Privacy ("nutrition label") publishing via App Store Connect's
// private Iris web endpoints, reading fastlane's app_privacy_details.json format.
//
// The Iris data-usage endpoints, tuple normalization, live-catalog verification
// and idempotent plan/apply/publish workflow follow App Store Connect CLI
// (https://github.com/rorkai/App-Store-Connect-CLI), Copyright (c) 2026 Rudrank Riyam,
// licensed under the MIT License (see NOTICE).

package main

import (
	"bytes"
	"cmp"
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
)

const (
	appPrivacyYAMLFileName    = "app_privacy.yaml"
	appPrivacyDetailsFileName = "app_privacy_details.json"

	privacyProtectionNotCollected = "DATA_NOT_COLLECTED"
	privacyProtectionLinked       = "DATA_LINKED_TO_YOU"
	privacyProtectionNotLinked    = "DATA_NOT_LINKED_TO_YOU"
	privacyProtectionTracking     = "DATA_USED_TO_TRACK_YOU"
	privacyProtectionUnknown      = "UNKNOWN_OR_MISSING"
)

var validAppPrivacyCategories = map[string]bool{
	// Contact Info
	"NAME":               true,
	"EMAIL_ADDRESS":      true,
	"PHONE_NUMBER":       true,
	"PHYSICAL_ADDRESS":   true,
	"OTHER_CONTACT_INFO": true,
	// Health & Fitness
	"HEALTH":  true,
	"FITNESS": true,
	// Financial Info
	"PAYMENT_INFORMATION":  true,
	"CREDIT_AND_FRAUD":     true,
	"OTHER_FINANCIAL_INFO": true,
	// Location
	"PRECISE_LOCATION": true,
	"COARSE_LOCATION":  true,
	// Sensitive Info
	"SENSITIVE_INFO": true,
	// Contacts
	"CONTACTS": true,
	// User Content
	"EMAILS_OR_TEXT_MESSAGES": true,
	"PHOTOS_OR_VIDEOS":        true,
	"AUDIO":                   true,
	"GAMEPLAY_CONTENT":        true,
	"CUSTOMER_SUPPORT":        true,
	"OTHER_USER_CONTENT":      true,
	// Browsing & Search History
	"BROWSING_HISTORY": true,
	"SEARCH_HISTORY":   true,
	// Identifiers
	"USER_ID":   true,
	"DEVICE_ID": true,
	// Purchases
	"PURCHASE_HISTORY": true,
	// Usage Data
	"PRODUCT_INTERACTION": true,
	"ADVERTISING_DATA":    true,
	"OTHER_USAGE_DATA":    true,
	// Diagnostics
	"CRASH_DATA":            true,
	"PERFORMANCE_DATA":      true,
	"OTHER_DIAGNOSTIC_DATA": true,
	// Other Data
	"OTHER_DATA": true,
}

var validAppPrivacyPurposes = map[string]bool{
	"THIRD_PARTY_ADVERTISING": true,
	"DEVELOPERS_ADVERTISING":  true,
	"ANALYTICS":               true,
	"PRODUCT_PERSONALIZATION": true,
	"APP_FUNCTIONALITY":       true,
	"OTHER_PURPOSES":          true,
}

var validAppPrivacyDataProtections = map[string]bool{
	privacyProtectionNotCollected: true,
	privacyProtectionLinked:       true,
	privacyProtectionNotLinked:    true,
	privacyProtectionTracking:     true,
}

// appPrivacyEntry matches one entry in app_privacy.yaml or fastlane's app_privacy_details.json.
type appPrivacyEntry struct {
	Category        string   `json:"category,omitempty" yaml:"category,omitempty"`
	Purposes        []string `json:"purposes,omitempty" yaml:"purposes,omitempty"`
	DataProtections []string `json:"data_protections" yaml:"data_protections"`
}

// appPrivacyTuple is one canonical App Store Connect appDataUsages tuple.
type appPrivacyTuple struct {
	Category       string
	Purpose        string
	DataProtection string
}

func (t appPrivacyTuple) key() string {
	return strings.Join([]string{
		normalizePrivacyToken(t.Category),
		normalizePrivacyToken(t.Purpose),
		normalizePrivacyToken(t.DataProtection),
	}, "|")
}

func (t appPrivacyTuple) label() string {
	if t.DataProtection == privacyProtectionNotCollected {
		return privacyProtectionNotCollected
	}
	if t.Purpose != "" {
		return fmt.Sprintf("%s / %s (%s)", t.Category, t.Purpose, t.DataProtection)
	}
	return fmt.Sprintf("%s (%s)", t.Category, t.DataProtection)
}

func normalizePrivacyToken(s string) string {
	return strings.ToUpper(strings.TrimSpace(s))
}

func normalizePrivacyTokenList(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		t := normalizePrivacyToken(v)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	slices.Sort(out)
	return out
}

// appPrivacyDeclaration holds the parsed and validated tuples from app_privacy_details.json.
type appPrivacyDeclaration struct {
	Path   string
	Tuples map[string]appPrivacyTuple
}

// loadAppPrivacyDetailsFromDir loads and validates app_privacy.yaml (preferred)
// or fastlane's app_privacy_details.json from dir.
func loadAppPrivacyDetailsFromDir(dir string) (*appPrivacyDeclaration, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	yamlPath := filepath.Join(absDir, appPrivacyYAMLFileName)
	jsonPath := filepath.Join(absDir, appPrivacyDetailsFileName)
	_, yamlErr := os.Stat(yamlPath)
	_, jsonErr := os.Stat(jsonPath)
	hasYAML := yamlErr == nil
	hasJSON := jsonErr == nil
	if hasYAML && hasJSON {
		return nil, fmt.Errorf("both %s and %s exist; keep one App Privacy declaration file", rel(yamlPath), rel(jsonPath))
	}
	if hasYAML {
		return loadAppPrivacyDetails(yamlPath)
	}
	if hasJSON {
		return loadAppPrivacyDetails(jsonPath)
	}
	return nil, fmt.Errorf("App Privacy declaration not found at %s (or %s)", rel(yamlPath), rel(jsonPath))
}

// loadAppPrivacyDetails parses and validates app_privacy.yaml or fastlane's
// app_privacy_details.json against Apple's App Privacy catalog values and rules.
func loadAppPrivacyDetails(path string) (*appPrivacyDeclaration, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("App Privacy declaration not found at %s", rel(path))
		}
		return nil, fmt.Errorf("%s: %w", rel(path), err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("%s: file is empty", rel(path))
	}
	var entries []appPrivacyEntry
	ext := strings.ToLower(filepath.Ext(path))
	if ext == ".yaml" || ext == ".yml" {
		if err := decodeStrictYAML(raw, &entries); err != nil {
			return nil, fmt.Errorf("%s: invalid %s (expected a YAML list of {category, purposes, data_protections}): %w", rel(path), filepath.Base(path), err)
		}
	} else {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&entries); err != nil {
			return nil, fmt.Errorf("%s: invalid app_privacy_details.json (expected a JSON array of {category, purposes, data_protections}): %w", rel(path), err)
		}
		var trailing any
		if err := dec.Decode(&trailing); err != io.EOF {
			return nil, fmt.Errorf("%s: unexpected trailing data after JSON array", rel(path))
		}
	}

	tuples, err := validateAppPrivacyEntries(entries)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", rel(path), err)
	}
	return &appPrivacyDeclaration{
		Path:   path,
		Tuples: tuples,
	}, nil
}

func validateAppPrivacyEntries(entries []appPrivacyEntry) (map[string]appPrivacyTuple, error) {
	if len(entries) == 0 {
		return nil, errors.New("declaration must contain at least one entry")
	}

	tuples := make(map[string]appPrivacyTuple)
	identityByScope := make(map[string]string) // category|purpose -> DATA_LINKED_TO_YOU or DATA_NOT_LINKED_TO_YOU
	sawNotCollected := false
	sawCollected := false

	for i, entry := range entries {
		category := normalizePrivacyToken(entry.Category)
		purposes := normalizePrivacyTokenList(entry.Purposes)
		protections := normalizePrivacyTokenList(entry.DataProtections)

		if len(protections) == 0 {
			return nil, fmt.Errorf("entry[%d]: data_protections is required", i)
		}
		for _, p := range protections {
			if !validAppPrivacyDataProtections[p] {
				return nil, fmt.Errorf("entry[%d]: unknown data_protection %q", i, p)
			}
		}

		if slices.Contains(protections, privacyProtectionNotCollected) {
			if sawCollected {
				return nil, fmt.Errorf("entry[%d]: %s cannot be combined with collected data entries", i, privacyProtectionNotCollected)
			}
			if len(protections) != 1 {
				return nil, fmt.Errorf("entry[%d]: %s cannot be combined with other data_protections", i, privacyProtectionNotCollected)
			}
			if category != "" {
				return nil, fmt.Errorf("entry[%d]: %s must not set category", i, privacyProtectionNotCollected)
			}
			if len(purposes) != 0 {
				return nil, fmt.Errorf("entry[%d]: %s must not set purposes", i, privacyProtectionNotCollected)
			}
			t := appPrivacyTuple{DataProtection: privacyProtectionNotCollected}
			tuples[t.key()] = t
			sawNotCollected = true
			continue
		}

		if sawNotCollected {
			return nil, fmt.Errorf("entry[%d]: collected data cannot be combined with %s", i, privacyProtectionNotCollected)
		}
		sawCollected = true

		if category == "" {
			return nil, fmt.Errorf("entry[%d]: category is required when data is collected", i)
		}
		if !validAppPrivacyCategories[category] {
			return nil, fmt.Errorf("entry[%d]: unknown category %q", i, category)
		}
		for _, purpose := range purposes {
			if !validAppPrivacyPurposes[purpose] {
				return nil, fmt.Errorf("entry[%d]: unknown purpose %q", i, purpose)
			}
		}

		hasLinked := slices.Contains(protections, privacyProtectionLinked)
		hasNotLinked := slices.Contains(protections, privacyProtectionNotLinked)
		if hasLinked && hasNotLinked {
			return nil, fmt.Errorf("entry[%d]: %s and %s are mutually exclusive", i, privacyProtectionLinked, privacyProtectionNotLinked)
		}
		hasIdentity := hasLinked || hasNotLinked
		if hasIdentity && len(purposes) == 0 {
			return nil, fmt.Errorf("entry[%d]: purposes is required for %s", i, category)
		}

		for _, protection := range protections {
			if protection == privacyProtectionTracking {
				// Tracking is category-wide in App Store Connect Iris responses;
				// canonicalize purpose away to keep planning idempotent.
				t := appPrivacyTuple{
					Category:       category,
					Purpose:        "",
					DataProtection: protection,
				}
				tuples[t.key()] = t
				continue
			}
			for _, purpose := range purposes {
				scope := category + "|" + purpose
				if prev, exists := identityByScope[scope]; exists && prev != protection {
					return nil, fmt.Errorf("entry[%d]: conflicting protections %s and %s for %s / %s", i, prev, protection, category, purpose)
				}
				identityByScope[scope] = protection
				t := appPrivacyTuple{
					Category:       category,
					Purpose:        purpose,
					DataProtection: protection,
				}
				tuples[t.key()] = t
			}
		}
	}

	if len(tuples) == 0 {
		return nil, errors.New("declaration produced no data usage tuples")
	}
	return tuples, nil
}

// --- Iris v1 App Privacy API methods on appleWebClient ---

type appDataUsage struct {
	ID             string
	Category       string
	Purpose        string
	DataProtection string
}

type appDataUsagesPublishState struct {
	ID        string
	Published bool
}

type appDataUsageCatalog struct {
	Categories      map[string]bool // id -> deleted
	Purposes        map[string]bool
	DataProtections map[string]bool
}

func (c *appleWebClient) findAppIDByBundleID(ctx context.Context, bundleID string) (string, error) {
	bundleID = strings.TrimSpace(bundleID)
	if bundleID == "" {
		return "", errors.New("App Store bundle ID or app ID is required")
	}
	q := url.Values{}
	q.Set("filter[bundleId]", bundleID)
	resources, err := c.listIrisResources(ctx, "/apps?"+q.Encode())
	if err != nil {
		return "", err
	}
	for _, r := range resources {
		if id := strings.TrimSpace(r.ID); id != "" {
			if attr, _ := r.Attributes["bundleId"].(string); attr == "" || strings.EqualFold(attr, bundleID) {
				return id, nil
			}
		}
	}
	return "", fmt.Errorf("App Store Connect (web session): no app found for bundle ID %q", bundleID)
}

func (c *appleWebClient) listAppDataUsages(ctx context.Context, appID string) ([]appDataUsage, error) {
	q := url.Values{}
	q.Set("include", "category,purpose,dataProtection")
	q.Set("limit", "500")
	resources, err := c.listIrisResources(ctx, "/apps/"+url.PathEscape(appID)+"/dataUsages?"+q.Encode())
	if err != nil {
		return nil, err
	}
	out := make([]appDataUsage, 0, len(resources))
	for _, r := range resources {
		out = append(out, decodeAppDataUsage(r))
	}
	return out, nil
}

func decodeAppDataUsage(r irisResource) appDataUsage {
	u := appDataUsage{
		ID:             strings.TrimSpace(r.ID),
		Category:       r.relationshipID("category"),
		Purpose:        r.relationshipID("purpose"),
		DataProtection: r.relationshipID("dataProtection"),
	}
	if u.DataProtection == "" {
		for _, key := range []string{"appDataUsageDataProtection", "appDataUsageDataProtectionId"} {
			if s, _ := r.Attributes[key].(string); strings.TrimSpace(s) != "" {
				u.DataProtection = strings.TrimSpace(s)
				break
			}
		}
	}
	return u
}

func (c *appleWebClient) fetchAppPrivacyCatalog(ctx context.Context) (appDataUsageCatalog, error) {
	cat := appDataUsageCatalog{
		Categories:      make(map[string]bool),
		Purposes:        make(map[string]bool),
		DataProtections: make(map[string]bool),
	}

	cats, err := c.listIrisResources(ctx, "/appDataUsageCategories?include=grouping&limit=200")
	if err != nil {
		return appDataUsageCatalog{}, err
	}
	for _, r := range cats {
		if id := normalizePrivacyToken(r.ID); id != "" {
			deleted, _ := r.Attributes["deleted"].(bool)
			cat.Categories[id] = deleted
		}
	}

	purposes, err := c.listIrisResources(ctx, "/appDataUsagePurposes?limit=200")
	if err != nil {
		return appDataUsageCatalog{}, err
	}
	for _, r := range purposes {
		if id := normalizePrivacyToken(r.ID); id != "" {
			deleted, _ := r.Attributes["deleted"].(bool)
			cat.Purposes[id] = deleted
		}
	}

	protections, err := c.listIrisResources(ctx, "/appDataUsageDataProtections?limit=200")
	if err != nil {
		return appDataUsageCatalog{}, err
	}
	for _, r := range protections {
		if id := normalizePrivacyToken(r.ID); id != "" {
			deleted, _ := r.Attributes["deleted"].(bool)
			cat.DataProtections[id] = deleted
		}
	}
	return cat, nil
}

func dataUsageRelationships(appID string, tuple appPrivacyTuple, includeApp bool) map[string]any {
	rels := map[string]any{
		"dataProtection": map[string]any{
			"data": map[string]string{
				"type": "appDataUsageDataProtections",
				"id":   tuple.DataProtection,
			},
		},
	}
	if includeApp {
		rels["app"] = map[string]any{
			"data": map[string]string{
				"type": "apps",
				"id":   appID,
			},
		}
	}
	if tuple.Category != "" {
		rels["category"] = map[string]any{
			"data": map[string]string{
				"type": "appDataUsageCategories",
				"id":   tuple.Category,
			},
		}
	}
	if tuple.Purpose != "" {
		rels["purpose"] = map[string]any{
			"data": map[string]string{
				"type": "appDataUsagePurposes",
				"id":   tuple.Purpose,
			},
		}
	}
	return rels
}

func (c *appleWebClient) createAppDataUsage(ctx context.Context, appID string, tuple appPrivacyTuple) (*appDataUsage, error) {
	body := map[string]any{
		"data": map[string]any{
			"type":          "appDataUsages",
			"relationships": dataUsageRelationships(appID, tuple, true),
		},
	}
	raw, err := c.doIrisRequest(ctx, http.MethodPost, "/appDataUsages", body)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Data irisResource `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("decode created appDataUsage: %w", err)
	}
	return new(decodeAppDataUsage(payload.Data)), nil
}

func (c *appleWebClient) updateAppDataUsage(ctx context.Context, usageID string, tuple appPrivacyTuple) (*appDataUsage, error) {
	body := map[string]any{
		"data": map[string]any{
			"type":          "appDataUsages",
			"id":            usageID,
			"relationships": dataUsageRelationships("", tuple, false),
		},
	}
	raw, err := c.doIrisRequest(ctx, http.MethodPatch, "/appDataUsages/"+url.PathEscape(usageID), body)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Data irisResource `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("decode updated appDataUsage: %w", err)
	}
	return new(decodeAppDataUsage(payload.Data)), nil
}

func (c *appleWebClient) deleteAppDataUsage(ctx context.Context, usageID string) error {
	_, err := c.doIrisRequest(ctx, http.MethodDelete, "/appDataUsages/"+url.PathEscape(usageID), nil)
	return err
}

func (c *appleWebClient) getAppDataUsagesPublishState(ctx context.Context, appID string) (*appDataUsagesPublishState, error) {
	raw, err := c.doIrisRequest(ctx, http.MethodGet, "/apps/"+url.PathEscape(appID)+"/dataUsagePublishState", nil)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Data irisResource `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("decode dataUsagePublishState: %w", err)
	}
	published, _ := payload.Data.Attributes["published"].(bool)
	return &appDataUsagesPublishState{
		ID:        strings.TrimSpace(payload.Data.ID),
		Published: published,
	}, nil
}

func (c *appleWebClient) setAppDataUsagesPublished(ctx context.Context, publishStateID string, published bool) (*appDataUsagesPublishState, error) {
	body := map[string]any{
		"data": map[string]any{
			"type": "appDataUsagesPublishState",
			"id":   publishStateID,
			"attributes": map[string]bool{
				"published": published,
			},
		},
	}
	raw, err := c.doIrisRequest(ctx, http.MethodPatch, "/appDataUsagesPublishState/"+url.PathEscape(publishStateID), body)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Data irisResource `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("decode publish state update: %w", err)
	}
	pub, _ := payload.Data.Attributes["published"].(bool)
	return &appDataUsagesPublishState{
		ID:        strings.TrimSpace(payload.Data.ID),
		Published: pub,
	}, nil
}

// --- Live catalog validation, planning, applying & publishing ---

func validatePrivacyLiveCatalog(desired map[string]appPrivacyTuple, catalog appDataUsageCatalog) error {
	check := func(kind, token string, known map[string]bool) string {
		if token == "" || len(known) == 0 {
			return ""
		}
		deleted, exists := known[token]
		if !exists {
			return fmt.Sprintf("%s %s (not in live Apple catalog)", kind, token)
		}
		if deleted {
			return fmt.Sprintf("%s %s (deleted in live Apple catalog)", kind, token)
		}
		return ""
	}
	seen := make(map[string]bool)
	var problems []string
	for _, t := range desired {
		for _, msg := range []string{
			check("category", t.Category, catalog.Categories),
			check("purpose", t.Purpose, catalog.Purposes),
			check("data_protection", t.DataProtection, catalog.DataProtections),
		} {
			if msg != "" && !seen[msg] {
				seen[msg] = true
				problems = append(problems, msg)
			}
		}
	}
	if len(problems) > 0 {
		slices.Sort(problems)
		return fmt.Errorf("App Privacy declaration references unsupported Apple catalog tokens: %s", strings.Join(problems, ", "))
	}
	return nil
}

type appPrivacyChange struct {
	Key                string
	Tuple              appPrivacyTuple
	PreviousProtection string // set for in-place updates
	UsageID            string
}

type appPrivacyPlan struct {
	AppID          string
	PublishStateID string
	WasPublished   bool
	NeedsPublish   bool
	Updates        []appPrivacyChange
	Adds           []appPrivacyChange
	Deletes        []appPrivacyChange
	SkippedDeletes []appPrivacyTuple
}

func (p appPrivacyPlan) hasChanges() bool {
	return len(p.Updates) > 0 || len(p.Adds) > 0 || len(p.Deletes) > 0 || p.NeedsPublish
}

type appPrivacyRemoteBucket struct {
	Tuple       appPrivacyTuple
	UsageIDs    []string
	IDLessCount int
}

func planAppPrivacy(appID string, desired map[string]appPrivacyTuple, remoteUsages []appDataUsage, pubState *appDataUsagesPublishState) appPrivacyPlan {
	remote := make(map[string]appPrivacyRemoteBucket)
	for _, u := range remoteUsages {
		t := appPrivacyTuple{
			Category:       normalizePrivacyToken(u.Category),
			Purpose:        normalizePrivacyToken(u.Purpose),
			DataProtection: normalizePrivacyToken(u.DataProtection),
		}
		if t.DataProtection == "" {
			t.DataProtection = privacyProtectionUnknown
		}
		key := t.key()
		bucket := remote[key]
		bucket.Tuple = t
		if id := strings.TrimSpace(u.ID); id != "" {
			bucket.UsageIDs = append(bucket.UsageIDs, id)
		} else {
			bucket.IDLessCount++
		}
		remote[key] = bucket
	}
	for k, b := range remote {
		slices.Sort(b.UsageIDs)
		remote[k] = b
	}

	var adds []appPrivacyChange
	var deletes []appPrivacyChange
	var skipped []appPrivacyTuple

	for key, tuple := range desired {
		if _, exists := remote[key]; !exists {
			adds = append(adds, appPrivacyChange{Key: key, Tuple: tuple})
		}
	}

	for key, bucket := range remote {
		if _, exists := desired[key]; !exists {
			for _, id := range bucket.UsageIDs {
				deletes = append(deletes, appPrivacyChange{Key: key, Tuple: bucket.Tuple, UsageID: id})
			}
			if bucket.IDLessCount > 0 {
				skipped = append(skipped, bucket.Tuple)
			}
			continue
		}
		// Keep one matching usage; delete extra duplicates.
		if len(bucket.UsageIDs) > 1 {
			for _, id := range bucket.UsageIDs[1:] {
				deletes = append(deletes, appPrivacyChange{Key: key, Tuple: bucket.Tuple, UsageID: id})
			}
		}
		keepIDLess := 0
		if len(bucket.UsageIDs) == 0 {
			keepIDLess = 1
		}
		if bucket.IDLessCount > keepIDLess {
			skipped = append(skipped, bucket.Tuple)
		}
	}

	slices.SortFunc(adds, func(a, b appPrivacyChange) int { return cmp.Compare(a.Key, b.Key) })
	slices.SortFunc(deletes, func(a, b appPrivacyChange) int {
		return cmp.Or(cmp.Compare(a.Key, b.Key), cmp.Compare(a.UsageID, b.UsageID))
	})

	updates, adds, deletes := pairPrivacyUpdates(adds, deletes)

	wasPublished := false
	pubStateID := ""
	if pubState != nil {
		wasPublished = pubState.Published
		pubStateID = pubState.ID
	}
	needsPublish := !wasPublished || len(updates) > 0 || len(adds) > 0 || len(deletes) > 0

	return appPrivacyPlan{
		AppID:          appID,
		PublishStateID: pubStateID,
		WasPublished:   wasPublished,
		NeedsPublish:   needsPublish,
		Updates:        updates,
		Adds:           adds,
		Deletes:        deletes,
		SkippedDeletes: skipped,
	}
}

func isIdentityPrivacyProtection(p string) bool {
	return p == privacyProtectionLinked || p == privacyProtectionNotLinked
}

func pairPrivacyUpdates(adds, deletes []appPrivacyChange) ([]appPrivacyChange, []appPrivacyChange, []appPrivacyChange) {
	if len(adds) == 0 || len(deletes) == 0 {
		return nil, adds, deletes
	}
	usedAdd := make([]bool, len(adds))
	usedDel := make([]bool, len(deletes))
	var updates []appPrivacyChange

	for ai, add := range adds {
		if add.Tuple.Category == "" || add.Tuple.Purpose == "" || !isIdentityPrivacyProtection(add.Tuple.DataProtection) {
			continue
		}
		for di, del := range deletes {
			if usedDel[di] || del.UsageID == "" {
				continue
			}
			if del.Tuple.Category == add.Tuple.Category &&
				del.Tuple.Purpose == add.Tuple.Purpose &&
				isIdentityPrivacyProtection(del.Tuple.DataProtection) &&
				del.Tuple.DataProtection != add.Tuple.DataProtection {
				usedAdd[ai] = true
				usedDel[di] = true
				updates = append(updates, appPrivacyChange{
					Key:                add.Key,
					Tuple:              add.Tuple,
					PreviousProtection: del.Tuple.DataProtection,
					UsageID:            del.UsageID,
				})
				break
			}
		}
	}

	remAdds := make([]appPrivacyChange, 0, len(adds))
	for i, a := range adds {
		if !usedAdd[i] {
			remAdds = append(remAdds, a)
		}
	}
	remDeletes := make([]appPrivacyChange, 0, len(deletes))
	for i, d := range deletes {
		if !usedDel[i] {
			remDeletes = append(remDeletes, d)
		}
	}
	return updates, remAdds, remDeletes
}

func printAppPrivacyPlan(plan appPrivacyPlan, filePath string) {
	if !plan.hasChanges() && len(plan.SkippedDeletes) == 0 {
		done("App Store App Privacy is up to date and published (app %s, %s)", plan.AppID, rel(filePath))
		return
	}
	event("App Store App Privacy plan for app %s (%s):", plan.AppID, rel(filePath))
	for _, u := range plan.Updates {
		detail("~ %s / %s (%s -> %s)", u.Tuple.Category, u.Tuple.Purpose, u.PreviousProtection, u.Tuple.DataProtection)
	}
	for _, a := range plan.Adds {
		detail("+ %s", a.Tuple.label())
	}
	for _, d := range plan.Deletes {
		detail("- %s", d.Tuple.label())
	}
	for _, s := range plan.SkippedDeletes {
		warn("remote App Privacy usage %s has no ID and cannot be deleted automatically", s.label())
	}
	if plan.NeedsPublish {
		detail("publish: yes")
	}
	done("planned App Store App Privacy: %d add(s), %d update(s), %d delete(s) (dry run, no changes sent)",
		len(plan.Adds), len(plan.Updates), len(plan.Deletes))
}

func applyAndPublishAppPrivacy(ctx context.Context, client *appleWebClient, plan appPrivacyPlan) (changed bool, err error) {
	if len(plan.SkippedDeletes) > 0 {
		return false, fmt.Errorf("cannot converge App Store App Privacy: %d remote usage(s) have no ID and cannot be deleted", len(plan.SkippedDeletes))
	}
	if !plan.hasChanges() {
		return false, nil
	}

	desiredNotCollected := false
	for _, a := range plan.Adds {
		if a.Tuple.DataProtection == privacyProtectionNotCollected {
			desiredNotCollected = true
			break
		}
	}

	var prereqDeletes, trailingDeletes []appPrivacyChange
	for _, d := range plan.Deletes {
		if desiredNotCollected || d.Tuple.DataProtection == privacyProtectionNotCollected {
			prereqDeletes = append(prereqDeletes, d)
		} else {
			trailingDeletes = append(trailingDeletes, d)
		}
	}

	for _, d := range prereqDeletes {
		if err := client.deleteAppDataUsage(ctx, d.UsageID); err != nil {
			return true, fmt.Errorf("delete App Privacy usage %s: %w", d.Tuple.label(), err)
		}
	}
	for _, u := range plan.Updates {
		if _, err := client.updateAppDataUsage(ctx, u.UsageID, u.Tuple); err != nil {
			return true, fmt.Errorf("update App Privacy usage %s: %w", u.Tuple.label(), err)
		}
	}
	for _, a := range plan.Adds {
		if _, err := client.createAppDataUsage(ctx, plan.AppID, a.Tuple); err != nil {
			return true, fmt.Errorf("create App Privacy usage %s: %w", a.Tuple.label(), err)
		}
	}
	for _, d := range trailingDeletes {
		if err := client.deleteAppDataUsage(ctx, d.UsageID); err != nil {
			return true, fmt.Errorf("delete App Privacy usage %s: %w", d.Tuple.label(), err)
		}
	}

	if plan.NeedsPublish {
		pubStateID := strings.TrimSpace(plan.PublishStateID)
		if pubStateID == "" {
			state, err := client.getAppDataUsagesPublishState(ctx, plan.AppID)
			if err != nil {
				return true, fmt.Errorf("read App Privacy publish state: %w", err)
			}
			pubStateID = strings.TrimSpace(state.ID)
		}
		if pubStateID == "" {
			return true, errors.New("App Store Connect returned an empty publish state ID for App Privacy")
		}
		if _, err := client.setAppDataUsagesPublished(ctx, pubStateID, true); err != nil {
			return true, fmt.Errorf("publish App Privacy declaration: %w", err)
		}
	}
	return true, nil
}

type appPrivacyPublishOptions struct {
	declaration   *appPrivacyDeclaration
	appID         string
	bundleID      string
	appleID       string
	appleProvider string
	dryRun        bool

	// Injectable client / options for tests.
	webClient  *appleWebClient
	webOptions appleWebClientOptions
}

func publishAppStorePrivacy(ctx context.Context, opts appPrivacyPublishOptions) error {
	if opts.declaration == nil {
		return errors.New("App Privacy declaration is required")
	}

	refuseSwitchUnder := ""
	if opts.dryRun {
		refuseSwitchUnder = "-dry-run"
	}
	client, loadedSession, err := openAppleWebClient(ctx, opts.webClient, appleWebClientRequest{
		AppleID:           opts.appleID,
		Provider:          opts.appleProvider,
		RefuseSwitchUnder: refuseSwitchUnder,
		Options:           opts.webOptions,
	})
	if err != nil {
		return err
	}

	appID := strings.TrimSpace(opts.appID)
	if appID == "" {
		var err error
		appID, err = client.findAppIDByBundleID(ctx, opts.bundleID)
		if err != nil {
			return err
		}
	}

	catalog, err := client.fetchAppPrivacyCatalog(ctx)
	if err != nil {
		return fmt.Errorf("fetch App Store App Privacy catalog: %w", err)
	}
	if err := validatePrivacyLiveCatalog(opts.declaration.Tuples, catalog); err != nil {
		return err
	}

	remoteUsages, err := client.listAppDataUsages(ctx, appID)
	if err != nil {
		return fmt.Errorf("list live App Store App Privacy usages: %w", err)
	}
	pubState, err := client.getAppDataUsagesPublishState(ctx, appID)
	if err != nil {
		return fmt.Errorf("fetch App Store App Privacy publish state: %w", err)
	}

	plan := planAppPrivacy(appID, opts.declaration.Tuples, remoteUsages, pubState)
	if opts.dryRun {
		printAppPrivacyPlan(plan, opts.declaration.Path)
		return nil
	}

	changed, err := applyAndPublishAppPrivacy(ctx, client, plan)
	if err != nil {
		return err
	}
	if loadedSession != nil {
		_ = saveAppleWebAuthSession(ctx, loadedSession)
	}
	if !changed {
		done("App Store App Privacy is already up to date and published (app %s)", appID)
		return nil
	}
	done("published App Store App Privacy for app %s (%d added, %d updated, %d deleted)",
		appID, len(plan.Adds), len(plan.Updates), len(plan.Deletes))
	return nil
}
