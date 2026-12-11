// App Store Connect sandbox tester management for purchase testing.
//
// Listing, updating (territory, interrupted purchases, subscription renewal
// rate) and clearing purchase history use Apple's public App Store Connect
// v2 API with an API key. Creating and deleting sandbox testers use App Store
// Connect's private web session endpoints (opt-in via -web) backed by the
// shared Apple web session in apple_web_session.go.
//
// The public sandbox v2 commands and private web sandbox create/delete flows
// follow App Store Connect CLI (https://github.com/rorkai/App-Store-Connect-CLI),
// Copyright (c) 2026 Rudrank Riyam, licensed under the MIT License (see NOTICE).

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"unicode/utf8"

	"golang.org/x/text/language"
)

const (
	ascResourceTypeSandboxTesters             = "sandboxTesters"
	ascResourceTypeSandboxTestersClearHistory = "sandboxTestersClearPurchaseHistoryRequest"

	sandboxPasswordEnv           = "NSGO_SANDBOX_PASSWORD"
	sandboxAccountListLimit      = 50
	sandboxTestersDefaultPageMax = 200
)

// sandboxRenewalRate represents an App Store Connect sandbox subscription renewal rate.
type sandboxRenewalRate string

const (
	sandboxRenewalEveryOneHour        sandboxRenewalRate = "MONTHLY_RENEWAL_EVERY_ONE_HOUR"
	sandboxRenewalEveryThirtyMinutes  sandboxRenewalRate = "MONTHLY_RENEWAL_EVERY_THIRTY_MINUTES"
	sandboxRenewalEveryFifteenMinutes sandboxRenewalRate = "MONTHLY_RENEWAL_EVERY_FIFTEEN_MINUTES"
	sandboxRenewalEveryFiveMinutes    sandboxRenewalRate = "MONTHLY_RENEWAL_EVERY_FIVE_MINUTES"
	sandboxRenewalEveryThreeMinutes   sandboxRenewalRate = "MONTHLY_RENEWAL_EVERY_THREE_MINUTES"
)

var validSandboxRenewalRates = map[string]sandboxRenewalRate{
	string(sandboxRenewalEveryOneHour):        sandboxRenewalEveryOneHour,
	string(sandboxRenewalEveryThirtyMinutes):  sandboxRenewalEveryThirtyMinutes,
	string(sandboxRenewalEveryFifteenMinutes): sandboxRenewalEveryFifteenMinutes,
	string(sandboxRenewalEveryFiveMinutes):    sandboxRenewalEveryFiveMinutes,
	string(sandboxRenewalEveryThreeMinutes):   sandboxRenewalEveryThreeMinutes,
}

// --- Public App Store Connect v2 API types & methods ---

// ascSandboxTesterAttributes describes an App Store Connect v2 sandboxTester resource.
type ascSandboxTesterAttributes struct {
	FirstName               string `json:"firstName,omitempty"`
	LastName                string `json:"lastName,omitempty"`
	Email                   string `json:"email,omitempty"`
	AccountName             string `json:"acAccountName,omitempty"`
	AppStoreTerritory       string `json:"appStoreTerritory,omitempty"`
	Territory               string `json:"territory,omitempty"`
	ApplePayCompatible      *bool  `json:"applePayCompatible,omitempty"`
	InterruptPurchases      *bool  `json:"interruptPurchases,omitempty"`
	SubscriptionRenewalRate string `json:"subscriptionRenewalRate,omitempty"`
}

func (a ascSandboxTesterAttributes) emailAddress() string {
	if s := strings.TrimSpace(a.Email); s != "" {
		return s
	}
	return strings.TrimSpace(a.AccountName)
}

func (a ascSandboxTesterAttributes) territoryCode() string {
	if s := strings.TrimSpace(a.AppStoreTerritory); s != "" {
		return strings.ToUpper(s)
	}
	return strings.ToUpper(strings.TrimSpace(a.Territory))
}

type ascSandboxTester struct {
	Type       string                     `json:"type"`
	ID         string                     `json:"id"`
	Attributes ascSandboxTesterAttributes `json:"attributes"`
}

type ascSandboxTestersListResponse struct {
	Data  []ascSandboxTester `json:"data"`
	Links struct {
		Next string `json:"next"`
	} `json:"links"`
}

type ascSandboxTesterSingleResponse struct {
	Data ascSandboxTester `json:"data"`
}

type ascSandboxTesterUpdateAttributes struct {
	Territory               *string             `json:"territory,omitempty"`
	InterruptPurchases      *bool               `json:"interruptPurchases,omitempty"`
	SubscriptionRenewalRate *sandboxRenewalRate `json:"subscriptionRenewalRate,omitempty"`
}

type ascSandboxTesterUpdateRequest struct {
	Data struct {
		Type       string                           `json:"type"`
		ID         string                           `json:"id"`
		Attributes ascSandboxTesterUpdateAttributes `json:"attributes"`
	} `json:"data"`
}

type ascSandboxClearHistoryRequest struct {
	Data struct {
		Type          string `json:"type"`
		Relationships struct {
			SandboxTesters struct {
				Data []struct {
					Type string `json:"type"`
					ID   string `json:"id"`
				} `json:"data"`
			} `json:"sandboxTesters"`
		} `json:"relationships"`
	} `json:"data"`
}

type ascSandboxClearHistoryResponse struct {
	Data struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	} `json:"data"`
}

type sandboxListOptions struct {
	Email     string
	Territory string
	Limit     int // 0 fetches all pages; 1..200 caps returned items.
}

// listSandboxTesters lists sandbox testers via App Store Connect API v2 and
// applies client-side email/territory filtering, following pagination links.
func (c *appStoreClient) listSandboxTesters(ctx context.Context, opts sandboxListOptions) ([]ascSandboxTester, error) {
	emailFilter := strings.TrimSpace(opts.Email)
	territoryFilter := strings.ToUpper(strings.TrimSpace(opts.Territory))
	hasFilter := emailFilter != "" || territoryFilter != ""

	pageLimit := sandboxTestersDefaultPageMax
	if opts.Limit > 0 && opts.Limit < pageLimit && !hasFilter {
		pageLimit = opts.Limit
	}

	nextPath := fmt.Sprintf("/v2/sandboxTesters?limit=%d", pageLimit)
	seenPaths := make(map[string]bool)
	seenIDs := make(map[string]bool)
	base := c.base()
	var results []ascSandboxTester

	for nextPath != "" {
		if seenPaths[nextPath] {
			return nil, fmt.Errorf("App Store Connect sandboxTesters pagination loop detected at %s", nextPath)
		}
		seenPaths[nextPath] = true

		var page ascSandboxTestersListResponse
		if err := c.doJSON(ctx, http.MethodGet, nextPath, nil, &page); err != nil {
			return nil, err
		}
		for _, item := range page.Data {
			id := strings.TrimSpace(item.ID)
			if id != "" {
				if seenIDs[id] {
					continue
				}
				seenIDs[id] = true
				item.ID = id
			}
			if emailFilter != "" && !strings.EqualFold(item.Attributes.emailAddress(), emailFilter) {
				continue
			}
			if territoryFilter != "" && item.Attributes.territoryCode() != territoryFilter {
				continue
			}
			results = append(results, item)
			if opts.Limit > 0 && len(results) >= opts.Limit {
				return results[:opts.Limit], nil
			}
		}

		if opts.Limit > 0 && !hasFilter {
			break
		}
		rawNext := strings.TrimSpace(page.Links.Next)
		if rawNext == "" {
			break
		}
		var err error
		nextPath, err = normalizeASCNextPath(rawNext, base)
		if err != nil {
			return nil, err
		}
	}
	return results, nil
}

// normalizeASCNextPath validates a pagination link against baseURL so an
// unexpected host or scheme cannot leak API credentials.
func normalizeASCNextPath(nextLink, baseURL string) (string, error) {
	baseParsed, err := url.Parse(baseURL)
	if err != nil {
		return "", err
	}
	nextParsed, err := url.Parse(nextLink)
	if err != nil {
		return "", err
	}
	if nextParsed.Fragment != "" || nextParsed.User != nil {
		return "", errors.New("invalid App Store Connect pagination next link")
	}
	var nextPath string
	if nextParsed.IsAbs() {
		if !strings.EqualFold(nextParsed.Scheme, baseParsed.Scheme) || !strings.EqualFold(nextParsed.Host, baseParsed.Host) {
			return "", fmt.Errorf("App Store Connect pagination next link host %q does not match %q", nextParsed.Host, baseParsed.Host)
		}
		nextPath = nextParsed.EscapedPath()
	} else {
		if nextParsed.Host != "" {
			return "", errors.New("App Store Connect pagination next link must not set host without scheme")
		}
		nextPath = nextParsed.EscapedPath()
	}
	if nextPath == "" {
		nextPath = "/"
	}
	if !strings.HasPrefix(nextPath, "/") {
		nextPath = "/" + nextPath
	}
	if nextParsed.RawQuery != "" {
		nextPath += "?" + nextParsed.RawQuery
	}
	return nextPath, nil
}

func (c *appStoreClient) findSandboxTesterIDByEmail(ctx context.Context, email string) (string, error) {
	testers, err := c.listSandboxTesters(ctx, sandboxListOptions{Email: email})
	if err != nil {
		return "", err
	}
	switch len(testers) {
	case 0:
		return "", fmt.Errorf("no sandbox tester found for %q", strings.TrimSpace(email))
	case 1:
		id := strings.TrimSpace(testers[0].ID)
		if id == "" {
			return "", fmt.Errorf("sandbox tester %q has an empty ID", strings.TrimSpace(email))
		}
		return id, nil
	default:
		ids := make([]string, 0, len(testers))
		for _, t := range testers {
			ids = append(ids, t.ID)
		}
		slices.Sort(ids)
		return "", fmt.Errorf("multiple sandbox testers match %q (%s); pass -id to select one", strings.TrimSpace(email), strings.Join(ids, ", "))
	}
}

func (c *appStoreClient) updateSandboxTester(ctx context.Context, testerID string, attrs ascSandboxTesterUpdateAttributes) (ascSandboxTester, error) {
	testerID = strings.TrimSpace(testerID)
	if testerID == "" {
		return ascSandboxTester{}, errors.New("sandbox tester ID is required")
	}
	var req ascSandboxTesterUpdateRequest
	req.Data.Type = ascResourceTypeSandboxTesters
	req.Data.ID = testerID
	req.Data.Attributes = attrs

	var resp ascSandboxTesterSingleResponse
	if err := c.doJSON(ctx, http.MethodPatch, "/v2/sandboxTesters/"+url.PathEscape(testerID), req, &resp); err != nil {
		if isAppStoreStatus(err, http.StatusNotFound) {
			return ascSandboxTester{}, fmt.Errorf("sandbox tester %q was not found or sandbox tester update is not available via the App Store Connect API for this account", testerID)
		}
		return ascSandboxTester{}, err
	}
	return resp.Data, nil
}

func (c *appStoreClient) clearSandboxTesterPurchaseHistory(ctx context.Context, testerID string) (string, error) {
	testerID = strings.TrimSpace(testerID)
	if testerID == "" {
		return "", errors.New("sandbox tester ID is required")
	}
	var req ascSandboxClearHistoryRequest
	req.Data.Type = ascResourceTypeSandboxTestersClearHistory
	req.Data.Relationships.SandboxTesters.Data = []struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	}{{
		Type: ascResourceTypeSandboxTesters,
		ID:   testerID,
	}}

	var resp ascSandboxClearHistoryResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v2/sandboxTestersClearPurchaseHistoryRequest", req, &resp); err != nil {
		if isAppStoreStatus(err, http.StatusNotFound) {
			return "", fmt.Errorf("sandbox tester %q was not found or clearing purchase history is not available via the App Store Connect API for this account", testerID)
		}
		return "", err
	}
	return strings.TrimSpace(resp.Data.ID), nil
}

// --- Private Apple web session sandbox API methods on appleWebClient ---

type appleWebSandboxCreateAttributes struct {
	FirstName       string `json:"firstName"`
	LastName        string `json:"lastName"`
	AccountName     string `json:"acAccountName"`
	AccountPassword string `json:"acAccountPassword"`
	StoreFront      string `json:"storeFront"`
}

// appleWebSandboxAccount models one account from Apple's private sandbox list.
// IsInFamily is a pointer so a missing field cannot be mistaken for false.
type appleWebSandboxAccount struct {
	ID          string `json:"id"`
	IsInFamily  *bool  `json:"isInFamily"`
	FirstName   string `json:"firstName,omitempty"`
	LastName    string `json:"lastName,omitempty"`
	AccountName string `json:"acAccountName,omitempty"`
	StoreFront  string `json:"storeFront,omitempty"`
}

type appleWebSandboxAccountList struct {
	TotalAccounts         int                      `json:"totalAccounts"`
	TotalInactiveAccounts int                      `json:"totalInactiveAccounts"`
	Accounts              []appleWebSandboxAccount `json:"accounts"`
}

func (c *appleWebClient) doSandboxRequest(ctx context.Context, method, path string, body any) ([]byte, error) {
	if err := c.checkAdapterEnabled(path); err != nil {
		return nil, err
	}
	if err := c.waitRateLimit(ctx); err != nil {
		return nil, err
	}
	origin := strings.TrimRight(c.appStoreOrigin, "/")
	if origin == "" {
		origin = defaultAppleAppStoreBaseURL
	}
	fullURL := origin + path
	var reqBody io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reqBody = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, reqBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Origin", origin)
	req.Header.Set("Referer", origin+"/access/users/sandbox")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	rawResp, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, newAppleWebSessionExpiredError(path, resp.StatusCode, "App Store Connect sandbox endpoint rejected session cookies", newAppleWebAPIError(resp, rawResp))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, newAppleWebAPIError(resp, rawResp)
	}
	if isAppleWebHTMLResponse(resp, rawResp) {
		return nil, newAppleWebSchemaDriftError(path, resp.StatusCode, "received HTML page instead of sandbox JSON (possible login wall or endpoint change)", nil)
	}
	return rawResp, nil
}

// createSandboxAccount mirrors App Store Connect's web flow: validate identity
// fields, validate with password, then submit the create request.
func (c *appleWebClient) createSandboxAccount(ctx context.Context, attrs appleWebSandboxCreateAttributes) error {
	normalized, err := normalizeSandboxCreateAttributes(attrs)
	if err != nil {
		return err
	}
	validateIdentity := map[string]string{
		"firstName":     normalized.FirstName,
		"lastName":      normalized.LastName,
		"acAccountName": normalized.AccountName,
	}
	if _, err := c.doSandboxRequest(ctx, http.MethodPost, "/sandbox/v2/account/validateFields", validateIdentity); err != nil {
		return err
	}
	validateWithPassword := map[string]string{
		"firstName":         normalized.FirstName,
		"lastName":          normalized.LastName,
		"acAccountName":     normalized.AccountName,
		"acAccountPassword": normalized.AccountPassword,
	}
	if _, err := c.doSandboxRequest(ctx, http.MethodPost, "/sandbox/v2/account/validateFields", validateWithPassword); err != nil {
		return err
	}
	createBody := map[string]string{
		"firstName":         normalized.FirstName,
		"lastName":          normalized.LastName,
		"acAccountName":     normalized.AccountName,
		"acAccountPassword": normalized.AccountPassword,
		"storeFront":        normalized.StoreFront,
	}
	_, err = c.doSandboxRequest(ctx, http.MethodPost, "/sandbox/v2/account/create", createBody)
	return err
}

func (c *appleWebClient) listSandboxAccounts(ctx context.Context) (*appleWebSandboxAccountList, error) {
	path := fmt.Sprintf("/sandbox/v2/provider/account/list?limit=%d", sandboxAccountListLimit)
	raw, err := c.doSandboxRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		TotalAccounts         *int                     `json:"totalAccounts"`
		TotalInactiveAccounts *int                     `json:"totalInactiveAccounts"`
		Accounts              []appleWebSandboxAccount `json:"accounts"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode sandbox account list: %w", err)
	}
	if parsed.TotalAccounts == nil || parsed.TotalInactiveAccounts == nil || parsed.Accounts == nil {
		return nil, errors.New("decode sandbox account list: response omitted totals or accounts")
	}
	return &appleWebSandboxAccountList{
		TotalAccounts:         *parsed.TotalAccounts,
		TotalInactiveAccounts: *parsed.TotalInactiveAccounts,
		Accounts:              parsed.Accounts,
	}, nil
}

func (c *appleWebClient) deleteSandboxAccounts(ctx context.Context, ids []string) error {
	normalized, err := normalizeSandboxAccountIDs(ids)
	if err != nil {
		return err
	}
	body := struct {
		IDs []string `json:"ids"`
	}{IDs: normalized}
	_, err = c.doSandboxRequest(ctx, http.MethodPost, "/sandbox/v2/account/delete", body)
	return err
}

// --- Validation & normalization helpers ---

func validateSandboxEmail(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", errors.New("-email is required")
	}
	parsed, err := mail.ParseAddress(trimmed)
	if err != nil || parsed == nil || strings.TrimSpace(parsed.Address) != trimmed {
		return "", fmt.Errorf("-email must be a valid email address (got %q)", value)
	}
	return trimmed, nil
}

func validateSandboxPassword(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", fmt.Errorf("-password is required (or set %s)", sandboxPasswordEnv)
	}
	var hasUpper, hasLower, hasDigit bool
	for _, r := range trimmed {
		switch {
		case r >= 'A' && r <= 'Z':
			hasUpper = true
		case r >= 'a' && r <= 'z':
			hasLower = true
		case r >= '0' && r <= '9':
			hasDigit = true
		}
	}
	if utf8.RuneCountInString(trimmed) < 8 || !hasUpper || !hasLower || !hasDigit {
		return "", errors.New("-password must be at least 8 characters and include uppercase, lowercase and numeric characters")
	}
	return trimmed, nil
}

// normalizeSandboxTerritoryCode validates and normalizes an App Store territory
// code (accepting ISO 3166-1 alpha-2 like US or alpha-3 like USA) to a 3-letter
// uppercase App Store storefront code.
func normalizeSandboxTerritoryCode(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("-territory is required")
	}
	upper := strings.ToUpper(trimmed)
	// Apple uses XKS for Kosovo, which CLDR treats as private-use XK.
	if upper == "XKS" || upper == "XK" {
		return "XKS", nil
	}
	if upper == "UK" {
		return "GBR", nil
	}
	if (len(upper) != 2 && len(upper) != 3) || !isASCIIAlpha(upper) {
		return "", fmt.Errorf("-territory must be a valid 2- or 3-letter App Store territory code such as USA or US (got %q)", raw)
	}
	region, err := language.ParseRegion(upper)
	if err != nil || !region.IsCountry() || region.IsPrivateUse() {
		return "", fmt.Errorf("-territory %q is not a valid App Store territory code", raw)
	}
	iso3 := strings.ToUpper(strings.TrimSpace(region.ISO3()))
	if len(iso3) != 3 || iso3 == "ZZZ" {
		return "", fmt.Errorf("-territory %q is not a valid App Store territory code", raw)
	}
	return iso3, nil
}

func isASCIIAlpha(s string) bool {
	for i := range len(s) {
		if s[i] < 'A' || s[i] > 'Z' {
			return false
		}
	}
	return len(s) > 0
}

func normalizeSandboxRenewalRate(raw string) (sandboxRenewalRate, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	key := strings.ToUpper(trimmed)
	key = strings.ReplaceAll(key, "-", "_")
	key = strings.ReplaceAll(key, " ", "_")
	if rate, ok := validSandboxRenewalRates[key]; ok {
		return rate, nil
	}
	allowed := make([]string, 0, len(validSandboxRenewalRates))
	for k := range validSandboxRenewalRates {
		allowed = append(allowed, k)
	}
	slices.Sort(allowed)
	return "", fmt.Errorf("-subscription-renewal-rate must be one of: %s", strings.Join(allowed, ", "))
}

func normalizeSandboxCreateAttributes(attrs appleWebSandboxCreateAttributes) (appleWebSandboxCreateAttributes, error) {
	attrs.FirstName = strings.TrimSpace(attrs.FirstName)
	attrs.LastName = strings.TrimSpace(attrs.LastName)
	attrs.AccountName = strings.TrimSpace(attrs.AccountName)
	attrs.AccountPassword = strings.TrimSpace(attrs.AccountPassword)

	if attrs.FirstName == "" {
		return attrs, errors.New("-first-name is required")
	}
	if attrs.LastName == "" {
		return attrs, errors.New("-last-name is required")
	}
	email, err := validateSandboxEmail(attrs.AccountName)
	if err != nil {
		return attrs, err
	}
	attrs.AccountName = email
	pass, err := validateSandboxPassword(attrs.AccountPassword)
	if err != nil {
		return attrs, err
	}
	attrs.AccountPassword = pass
	territory, err := normalizeSandboxTerritoryCode(attrs.StoreFront)
	if err != nil {
		return attrs, err
	}
	attrs.StoreFront = territory
	return attrs, nil
}

func splitUniqueCSV(raw string) []string {
	var out []string
	seen := make(map[string]bool)
	for part := range strings.SplitSeq(raw, ",") {
		v := strings.TrimSpace(part)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

func normalizeSandboxAccountIDs(ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, errors.New("at least one sandbox account ID is required")
	}
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			return nil, errors.New("sandbox account ID must not be empty")
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

func validateSandboxAccountListSnapshot(snapshot *appleWebSandboxAccountList) error {
	if snapshot == nil {
		return errors.New("no sandbox account list returned")
	}
	if snapshot.TotalAccounts < 0 || snapshot.TotalInactiveAccounts < 0 {
		return errors.New("invalid sandbox account totals returned")
	}
	if snapshot.TotalAccounts < len(snapshot.Accounts) {
		return fmt.Errorf("sandbox account list reported %d accounts but only %d total accounts", len(snapshot.Accounts), snapshot.TotalAccounts)
	}
	if snapshot.TotalAccounts > len(snapshot.Accounts) {
		return fmt.Errorf("sandbox account list returned only %d of %d accounts; refusing to proceed with an incomplete snapshot", len(snapshot.Accounts), snapshot.TotalAccounts)
	}
	return nil
}

func validateSandboxDeletePreflight(snapshot *appleWebSandboxAccountList, requestedIDs []string) error {
	if err := validateSandboxAccountListSnapshot(snapshot); err != nil {
		return fmt.Errorf("publish sandbox delete: %w", err)
	}
	requested := make(map[string]bool, len(requestedIDs))
	for _, id := range requestedIDs {
		requested[id] = true
	}
	matches := make(map[string][]appleWebSandboxAccount, len(requestedIDs))
	for _, acc := range snapshot.Accounts {
		id := strings.TrimSpace(acc.ID)
		if requested[id] {
			matches[id] = append(matches[id], acc)
		}
	}
	for _, id := range requestedIDs {
		accs := matches[id]
		switch len(accs) {
		case 0:
			return fmt.Errorf("publish sandbox delete: sandbox account %q was not found in Apple's private account list", id)
		case 1:
			if accs[0].IsInFamily == nil {
				return fmt.Errorf("publish sandbox delete: Apple omitted isInFamily for sandbox account %q; refusing deletion", id)
			}
			if *accs[0].IsInFamily {
				return fmt.Errorf("publish sandbox delete: sandbox account %q is a family member; refusing deletion", id)
			}
		default:
			return fmt.Errorf("publish sandbox delete: sandbox account %q appeared %d times in Apple's private account list; refusing ambiguous deletion", id, len(accs))
		}
	}
	return nil
}

func validateSandboxDeletePostcondition(snapshot *appleWebSandboxAccountList, requestedIDs []string) error {
	if err := validateSandboxAccountListSnapshot(snapshot); err != nil {
		return sandboxDeleteUnknownOutcome("verification", err)
	}
	requested := make(map[string]bool, len(requestedIDs))
	for _, id := range requestedIDs {
		requested[id] = true
	}
	for _, acc := range snapshot.Accounts {
		id := strings.TrimSpace(acc.ID)
		if requested[id] {
			return sandboxDeleteUnknownOutcome("verification", fmt.Errorf("server still returned sandbox account %q after deletion", id))
		}
	}
	return nil
}

func sandboxDeleteMutationError(err error) error {
	if err == nil {
		return nil
	}
	if apiErr, ok := errors.AsType[*appleWebAPIError](err); ok {
		if apiErr.Status == http.StatusRequestTimeout || (apiErr.Status >= 500 && apiErr.Status < 600) {
			return sandboxDeleteUnknownOutcome("delete request", err)
		}
		return formatAppleWebSessionRequiredError(err)
	}
	return sandboxDeleteUnknownOutcome("delete request", err)
}

func sandboxDeleteUnknownOutcome(stage string, err error) error {
	return fmt.Errorf("publish sandbox delete: outcome unknown after %s; Apple may have processed the request, so do not retry until a fresh list confirms state: %w", stage, err)
}

// --- CLI: nsgo publish sandbox list|update|clear-history|create|delete ---

type sandboxCommandDeps struct {
	stdout       io.Writer
	flagHandling flag.ErrorHandling
	newASC       func() (*appStoreClient, error)
	webOptions   appleWebClientOptions
	webClient    *appleWebClient
}

func publishSandbox(ctx context.Context, args []string) error {
	return publishSandboxWithDeps(ctx, args, sandboxCommandDeps{
		stdout:       os.Stdout,
		flagHandling: flag.ExitOnError,
		newASC:       newAppStoreClientFromEnv,
	})
}

func publishSandboxWithDeps(ctx context.Context, args []string, deps sandboxCommandDeps) error {
	if deps.stdout == nil {
		deps.stdout = os.Stdout
	}
	if deps.newASC == nil {
		deps.newASC = newAppStoreClientFromEnv
	}
	if len(args) == 0 {
		return errors.New("publish sandbox: use list, update, clear-history, create or delete")
	}
	switch sub, rest := args[0], args[1:]; sub {
	case "list":
		return publishSandboxList(ctx, rest, deps)
	case "update":
		return publishSandboxUpdate(ctx, rest, deps)
	case "clear-history":
		return publishSandboxClearHistory(ctx, rest, deps)
	case "create":
		return publishSandboxCreate(ctx, rest, deps)
	case "delete":
		return publishSandboxDelete(ctx, rest, deps)
	default:
		return fmt.Errorf("publish sandbox: unknown subcommand %q (use list, update, clear-history, create or delete)", sub)
	}
}

func publishSandboxList(ctx context.Context, args []string, deps sandboxCommandDeps) error {
	fs := flag.NewFlagSet("publish sandbox list", deps.flagHandling)
	email := fs.String("email", "", "filter by sandbox tester `email`")
	territory := fs.String("territory", "", "filter by App Store `territory` code (e.g. USA or US)")
	limit := fs.Int("limit", 0, "maximum number of testers to return (1-200; default: all pages)")
	asJSON := fs.Bool("json", false, "write JSON to standard output")
	if err := parseCommand(fs, args, 0); err != nil {
		return err
	}

	if *limit < 0 || *limit > sandboxTestersDefaultPageMax {
		return fmt.Errorf("publish sandbox list: -limit must be between 1 and %d", sandboxTestersDefaultPageMax)
	}
	var emailFilter string
	if strings.TrimSpace(*email) != "" {
		var err error
		emailFilter, err = validateSandboxEmail(*email)
		if err != nil {
			return fmt.Errorf("publish sandbox list: %w", err)
		}
	}
	var territoryFilter string
	if strings.TrimSpace(*territory) != "" {
		var err error
		territoryFilter, err = normalizeSandboxTerritoryCode(*territory)
		if err != nil {
			return fmt.Errorf("publish sandbox list: %w", err)
		}
	}

	client, err := deps.newASC()
	if err != nil {
		return err
	}
	testers, err := client.listSandboxTesters(ctx, sandboxListOptions{
		Email:     emailFilter,
		Territory: territoryFilter,
		Limit:     *limit,
	})
	if err != nil {
		return fmt.Errorf("publish sandbox list: %w", err)
	}

	if *asJSON {
		if testers == nil {
			testers = []ascSandboxTester{}
		}
		return writeSandboxJSON(deps.stdout, map[string]any{"data": testers})
	}
	if len(testers) == 0 {
		done("no App Store sandbox testers found")
		return nil
	}
	tw := tabwriter.NewWriter(deps.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tEMAIL\tNAME\tTERRITORY\tRENEWAL RATE\tINTERRUPT")
	for _, t := range testers {
		name := strings.TrimSpace(strings.TrimSpace(t.Attributes.FirstName) + " " + strings.TrimSpace(t.Attributes.LastName))
		interrupt := ""
		if t.Attributes.InterruptPurchases != nil {
			interrupt = fmt.Sprintf("%t", *t.Attributes.InterruptPurchases)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			t.ID,
			t.Attributes.emailAddress(),
			name,
			t.Attributes.territoryCode(),
			t.Attributes.SubscriptionRenewalRate,
			interrupt,
		)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	done("listed %d App Store sandbox tester(s)", len(testers))
	return nil
}

func publishSandboxUpdate(ctx context.Context, args []string, deps sandboxCommandDeps) error {
	fs := flag.NewFlagSet("publish sandbox update", deps.flagHandling)
	testerID := fs.String("id", "", "sandbox tester `ID`")
	email := fs.String("email", "", "sandbox tester `email` (resolved via sandboxTesters list)")
	territory := fs.String("territory", "", "new App Store `territory` code (e.g. USA or US)")
	renewalRate := fs.String("subscription-renewal-rate", "", "subscription renewal `rate` (e.g. MONTHLY_RENEWAL_EVERY_FIVE_MINUTES)")
	interrupt := boolFlag(fs, "interrupt-purchases", "enable or disable interrupted purchases (`true` or `false`)")
	asJSON := fs.Bool("json", false, "write JSON to standard output")
	if err := parseCommand(fs, args, 0); err != nil {
		return err
	}

	idVal := strings.TrimSpace(*testerID)
	emailVal := strings.TrimSpace(*email)
	if idVal == "" && emailVal == "" {
		return errors.New("publish sandbox update: pass -id or -email")
	}
	if idVal != "" && emailVal != "" {
		return errors.New("publish sandbox update: pass -id or -email, not both")
	}
	if emailVal != "" {
		var err error
		emailVal, err = validateSandboxEmail(emailVal)
		if err != nil {
			return fmt.Errorf("publish sandbox update: %w", err)
		}
	}

	var attrs ascSandboxTesterUpdateAttributes
	if strings.TrimSpace(*territory) != "" {
		t, err := normalizeSandboxTerritoryCode(*territory)
		if err != nil {
			return fmt.Errorf("publish sandbox update: %w", err)
		}
		attrs.Territory = &t
	}
	if strings.TrimSpace(*renewalRate) != "" {
		r, err := normalizeSandboxRenewalRate(*renewalRate)
		if err != nil {
			return fmt.Errorf("publish sandbox update: %w", err)
		}
		attrs.SubscriptionRenewalRate = &r
	}
	if interrupt.set {
		v := interrupt.value
		attrs.InterruptPurchases = &v
	}
	if attrs.Territory == nil && attrs.SubscriptionRenewalRate == nil && attrs.InterruptPurchases == nil {
		return errors.New("publish sandbox update: pass at least one of -territory, -subscription-renewal-rate or -interrupt-purchases")
	}

	client, err := deps.newASC()
	if err != nil {
		return err
	}
	if idVal == "" {
		idVal, err = client.findSandboxTesterIDByEmail(ctx, emailVal)
		if err != nil {
			return fmt.Errorf("publish sandbox update: %w", err)
		}
	}

	updated, err := client.updateSandboxTester(ctx, idVal, attrs)
	if err != nil {
		return fmt.Errorf("publish sandbox update: %w", err)
	}

	if *asJSON {
		return writeSandboxJSON(deps.stdout, map[string]any{"data": updated})
	}
	var summary []string
	if t := updated.Attributes.territoryCode(); t != "" {
		summary = append(summary, "territory="+t)
	}
	if r := updated.Attributes.SubscriptionRenewalRate; r != "" {
		summary = append(summary, "renewal_rate="+r)
	}
	if updated.Attributes.InterruptPurchases != nil {
		summary = append(summary, fmt.Sprintf("interrupt_purchases=%t", *updated.Attributes.InterruptPurchases))
	}
	if len(summary) > 0 {
		done("updated sandbox tester %s (%s)", updated.ID, strings.Join(summary, ", "))
	} else {
		done("updated sandbox tester %s", updated.ID)
	}
	return nil
}

type sandboxClearHistoryResult struct {
	RequestID string `json:"requestId"`
	TesterID  string `json:"testerId"`
	Cleared   bool   `json:"cleared"`
}

func publishSandboxClearHistory(ctx context.Context, args []string, deps sandboxCommandDeps) error {
	fs := flag.NewFlagSet("publish sandbox clear-history", deps.flagHandling)
	testerID := fs.String("id", "", "sandbox tester `ID`")
	email := fs.String("email", "", "sandbox tester `email` (resolved via sandboxTesters list)")
	confirm := fs.Bool("confirm", false, "confirm clearing the tester's purchase history")
	asJSON := fs.Bool("json", false, "write JSON to standard output")
	if err := parseCommand(fs, args, 0); err != nil {
		return err
	}

	idVal := strings.TrimSpace(*testerID)
	emailVal := strings.TrimSpace(*email)
	if idVal == "" && emailVal == "" {
		return errors.New("publish sandbox clear-history: pass -id or -email")
	}
	if idVal != "" && emailVal != "" {
		return errors.New("publish sandbox clear-history: pass -id or -email, not both")
	}
	if !*confirm {
		return errors.New("publish sandbox clear-history: pass -confirm to clear the tester's purchase history")
	}
	if emailVal != "" {
		var err error
		emailVal, err = validateSandboxEmail(emailVal)
		if err != nil {
			return fmt.Errorf("publish sandbox clear-history: %w", err)
		}
	}

	client, err := deps.newASC()
	if err != nil {
		return err
	}
	if idVal == "" {
		idVal, err = client.findSandboxTesterIDByEmail(ctx, emailVal)
		if err != nil {
			return fmt.Errorf("publish sandbox clear-history: %w", err)
		}
	}

	requestID, err := client.clearSandboxTesterPurchaseHistory(ctx, idVal)
	if err != nil {
		return fmt.Errorf("publish sandbox clear-history: %w", err)
	}

	res := sandboxClearHistoryResult{
		RequestID: requestID,
		TesterID:  idVal,
		Cleared:   true,
	}
	if *asJSON {
		return writeSandboxJSON(deps.stdout, res)
	}
	if requestID != "" {
		done("cleared purchase history for sandbox tester %s (request %s)", idVal, requestID)
	} else {
		done("cleared purchase history for sandbox tester %s", idVal)
	}
	return nil
}

type sandboxCreateResult struct {
	FirstName string `json:"firstName"`
	LastName  string `json:"lastName"`
	Email     string `json:"email"`
	Territory string `json:"territory"`
	Submitted bool   `json:"submitted"`
}

func publishSandboxCreate(ctx context.Context, args []string, deps sandboxCommandDeps) error {
	fs := flag.NewFlagSet("publish sandbox create", deps.flagHandling)
	webOptIn := fs.Bool("web", false, "opt-in: use App Store Connect's private web session endpoints (required; public API cannot create sandbox testers)")
	firstName := fs.String("first-name", "", "sandbox tester first `name`")
	lastName := fs.String("last-name", "", "sandbox tester last `name`")
	email := fs.String("email", "", "sandbox tester `email` address")
	password := fs.String("password", "", "sandbox tester `password` (default: "+sandboxPasswordEnv+" or terminal prompt)")
	territory := fs.String("territory", "", "App Store `territory` code (e.g. USA or US)")
	appleID := fs.String("apple-id", "", "Apple ID `email` whose cached web session to use (default: NSGO_APPLE_ID or last signed-in session)")
	provider := fs.String("provider", "", "App Store Connect `provider` ID or public provider ID (default: NSGO_APPLE_PROVIDER)")
	asJSON := fs.Bool("json", false, "write JSON to standard output")
	if err := parseCommand(fs, args, 0); err != nil {
		return err
	}

	if !*webOptIn {
		return errors.New("publish sandbox create: App Store Connect's public API cannot create sandbox testers; sign in with `nsgo publish apple login` and pass -web to opt into private web endpoints")
	}

	passVal := strings.TrimSpace(*password)
	if passVal == "" {
		passVal = strings.TrimSpace(os.Getenv(sandboxPasswordEnv))
	}
	if passVal == "" && stdinIsTerminal() {
		var err error
		passVal, err = readSecretFromTerminal("Sandbox tester password: ")
		if err != nil {
			return fmt.Errorf("publish sandbox create: %w", err)
		}
	}

	attrs, err := normalizeSandboxCreateAttributes(appleWebSandboxCreateAttributes{
		FirstName:       *firstName,
		LastName:        *lastName,
		AccountName:     *email,
		AccountPassword: passVal,
		StoreFront:      *territory,
	})
	if err != nil {
		return fmt.Errorf("publish sandbox create: %w", err)
	}

	client, session, err := resolveSandboxWebClient(ctx, *appleID, *provider, deps)
	if err != nil {
		return err
	}
	if err := client.createSandboxAccount(ctx, attrs); err != nil {
		return formatAppleWebSessionRequiredError(err)
	}
	if session != nil {
		_ = saveAppleWebAuthSession(ctx, session)
	}

	res := sandboxCreateResult{
		FirstName: attrs.FirstName,
		LastName:  attrs.LastName,
		Email:     attrs.AccountName,
		Territory: attrs.StoreFront,
		Submitted: true,
	}
	if *asJSON {
		return writeSandboxJSON(deps.stdout, res)
	}
	done("created sandbox tester %s (%s)", attrs.AccountName, attrs.StoreFront)
	detail("Apple may require email verification before the tester can sign in")
	return nil
}

type sandboxDeleteResult struct {
	IDs     []string `json:"ids"`
	Deleted bool     `json:"deleted"`
}

func publishSandboxDelete(ctx context.Context, args []string, deps sandboxCommandDeps) error {
	fs := flag.NewFlagSet("publish sandbox delete", deps.flagHandling)
	webOptIn := fs.Bool("web", false, "opt-in: use App Store Connect's private web session endpoints (required; public API cannot delete sandbox testers)")
	idsFlag := fs.String("id", "", "sandbox tester account `ID`(s), comma-separated")
	confirm := fs.Bool("confirm", false, "confirm deleting the selected sandbox tester(s)")
	appleID := fs.String("apple-id", "", "Apple ID `email` whose cached web session to use (default: NSGO_APPLE_ID or last signed-in session)")
	provider := fs.String("provider", "", "App Store Connect `provider` ID or public provider ID (default: NSGO_APPLE_PROVIDER)")
	asJSON := fs.Bool("json", false, "write JSON to standard output")
	if err := parseCommand(fs, args, 0); err != nil {
		return err
	}

	if !*webOptIn {
		return errors.New("publish sandbox delete: App Store Connect's public API cannot delete sandbox testers; sign in with `nsgo publish apple login` and pass -web to opt into private web endpoints")
	}
	requestedIDs := splitUniqueCSV(*idsFlag)
	if len(requestedIDs) == 0 {
		return errors.New("publish sandbox delete: -id is required")
	}
	if !*confirm {
		return errors.New("publish sandbox delete: pass -confirm to delete the selected sandbox tester(s)")
	}

	client, session, err := resolveSandboxWebClient(ctx, *appleID, *provider, deps)
	if err != nil {
		return err
	}

	preflight, err := client.listSandboxAccounts(ctx)
	if err != nil {
		return formatAppleWebSessionRequiredError(err)
	}
	if err := validateSandboxDeletePreflight(preflight, requestedIDs); err != nil {
		return err
	}

	if err := client.deleteSandboxAccounts(ctx, requestedIDs); err != nil {
		return sandboxDeleteMutationError(err)
	}

	verified, err := client.listSandboxAccounts(ctx)
	if err != nil {
		return sandboxDeleteUnknownOutcome("verification", err)
	}
	if err := validateSandboxDeletePostcondition(verified, requestedIDs); err != nil {
		return err
	}
	if session != nil {
		_ = saveAppleWebAuthSession(ctx, session)
	}

	res := sandboxDeleteResult{
		IDs:     requestedIDs,
		Deleted: true,
	}
	if *asJSON {
		return writeSandboxJSON(deps.stdout, res)
	}
	done("deleted %d sandbox tester(s): %s", len(requestedIDs), strings.Join(requestedIDs, ", "))
	return nil
}

func resolveSandboxWebClient(ctx context.Context, appleID, provider string, deps sandboxCommandDeps) (*appleWebClient, *appleWebAuthSession, error) {
	return openAppleWebClient(ctx, deps.webClient, appleWebClientRequest{
		AppleID:  appleID,
		Provider: provider,
		Options:  deps.webOptions,
	})
}

func writeSandboxJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
