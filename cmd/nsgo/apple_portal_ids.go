// Apple Developer Portal identifier provisioning (App Groups, iCloud
// containers, Services IDs and Bundle ID capability assignment) via Apple's
// private Developer Portal web-session endpoints.
//
// The Developer Portal session transport, App Groups legacy endpoints,
// iCloud container list/create endpoints, Services ID endpoints and fail-closed
// Bundle ID capability graph updates follow App Store Connect CLI
// (https://github.com/rorkai/App-Store-Connect-CLI), Copyright (c) 2026 Rudrank Riyam,
// licensed under the MIT License (see NOTICE).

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
	"maps"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

const (
	appleDeveloperPortalLegacyPath   = "/services-account/QH65B2"
	appleDeveloperPortalServicesPath = "/services-account/v1"

	appleDeveloperAppGroupsListPath   = "/account/ios/identifiers/listApplicationGroups.action"
	appleDeveloperAppGroupsCreatePath = "/account/ios/identifiers/addApplicationGroup.action"

	appleDeveloperAppGroupsPageSize                = 500
	appleDeveloperBundleIDsListPageSize            = 200
	appleDeveloperBundleIDsListMaxPages            = 100
	appleDeveloperBundleIDCapabilitiesIncludeLimit = 50
	appleDeveloperCapabilityPlaceholderLimit       = 2147483647

	appleDeveloperICloudContainersListQuery = "limit=1000&offset=0&sort=name"
	appleDeveloperServiceIDsListPlatform    = "SERVICES"
	appleDeveloperServiceIDsListLimit       = "1000"
	appleDeveloperServiceIDsListSort        = "name"
	appleDeveloperBundleIDsListPlatforms    = "IOS,MACOS"

	appleDeveloperCapabilityAppGroups = "APP_GROUPS"
	appleDeveloperCapabilityICloud    = "ICLOUD"

	appleDeveloperTeamEnv = "NSGO_APPLE_DEVELOPER_TEAM"
)

var appleDeveloperBundleIDIncludes = []string{
	"bundleIdCapabilities",
	"bundleIdCapabilities.capability",
	"bundleIdCapabilities.associatedBundleIds",
	"bundleIdCapabilities.appGroups",
	"bundleIdCapabilities.merchantIds",
	"bundleIdCapabilities.cloudContainers",
	"bundleIdCapabilities.certificates",
	"bundleIdCapabilities.appConsentBundleId",
	"bundleIdCapabilities.macBundleId",
	"bundleIdCapabilities.relatedAppConsentBundleIds",
	"bundleIdCapabilities.parentBundleId",
	"bundleIdCapabilities.mediaSharingProtocolIds",
}

var appleDeveloperServiceIDDetailIncludes = []string{
	"bundleIdCapabilities",
	"bundleIdCapabilities.capability",
	"bundleIdCapabilities.appConsentBundleId",
}

// --- Developer Portal transport helpers on shared appleWebClient ---

func (c *appleWebClient) setDeveloperTeamSelector(selector string) {
	if c == nil {
		return
	}
	c.developerMu.Lock()
	defer c.developerMu.Unlock()
	c.developerTeamSelector = strings.TrimSpace(selector)
}

func (c *appleWebClient) developerPortalTeamID() string {
	if c == nil {
		return ""
	}
	c.developerMu.Lock()
	defer c.developerMu.Unlock()
	return c.developerTeamID
}

func (c *appleWebClient) developerPortalCSRFTokens() (string, string) {
	if c == nil {
		return "", ""
	}
	c.developerMu.Lock()
	defer c.developerMu.Unlock()
	return c.developerCSRF, c.developerCSRFTS
}

func (c *appleWebClient) clearDeveloperPortalCSRFTokens() {
	if c == nil {
		return
	}
	c.developerMu.Lock()
	defer c.developerMu.Unlock()
	c.developerCSRF = ""
	c.developerCSRFTS = ""
}

func (c *appleWebClient) developerPortalOrigin() string {
	if c != nil && strings.TrimSpace(c.developerPortalURL) != "" {
		return strings.TrimRight(strings.TrimSpace(c.developerPortalURL), "/")
	}
	return defaultAppleWebDeveloperPortalURL
}

func (c *appleWebClient) developerPortalHeaders(bundleID string) http.Header {
	origin := c.developerPortalOrigin()
	h := make(http.Header)
	h.Set("Accept", "application/vnd.api+json, application/json")
	h.Set("Content-Type", "application/vnd.api+json")
	if strings.TrimSpace(bundleID) != "" {
		h.Set("Referer", origin+"/account/resources/identifiers/bundleId/edit/"+url.PathEscape(bundleID))
	} else {
		h.Set("Referer", origin+"/account/resources/identifiers/list")
	}
	h.Set("X-Requested-With", "XMLHttpRequest")
	return h
}

func (c *appleWebClient) applyDeveloperPortalCSRF(h http.Header, requireCSRF bool) error {
	csrf, csrfTS := c.developerPortalCSRFTokens()
	if csrf != "" {
		h.Set("csrf", csrf)
	}
	if csrfTS != "" {
		h.Set("csrf_ts", csrfTS)
	}
	if requireCSRF && (csrf == "" || csrfTS == "") {
		return fmt.Errorf("%w: missing Developer Portal CSRF headers", errAppleWebSessionExpired)
	}
	return nil
}

func (c *appleWebClient) doDeveloperPortalHTTP(ctx context.Context, method, requestURL string, body any, headers http.Header) ([]byte, error) {
	if c == nil || c.httpClient == nil {
		return nil, errors.New("Apple web client is not configured for Developer Portal")
	}
	if err := c.checkAdapterEnabled(requestURL); err != nil {
		return nil, err
	}
	if err := c.waitRateLimit(ctx); err != nil {
		return nil, err
	}
	var reqBody io.Reader
	if body != nil {
		switch v := body.(type) {
		case url.Values:
			reqBody = strings.NewReader(v.Encode())
		default:
			encoded, err := json.Marshal(body)
			if err != nil {
				return nil, fmt.Errorf("encode Developer Portal request: %w", err)
			}
			reqBody = bytes.NewReader(encoded)
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, requestURL, reqBody)
	if err != nil {
		return nil, err
	}
	if headers != nil {
		req.Header = headers.Clone()
	}

	httpClient := *c.httpClient
	prevCheck := httpClient.CheckRedirect
	httpClient.CheckRedirect = func(redirect *http.Request, via []*http.Request) error {
		if !sameApplePortalOrigin(req.URL, redirect.URL) {
			return fmt.Errorf("%w: Developer Portal redirected to %s", errAppleWebSessionExpired, redirect.URL.Host)
		}
		if prevCheck != nil {
			return prevCheck(redirect, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	c.captureDeveloperPortalCSRF(resp.Header)
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, newAppleWebSessionExpiredError(requestURL, resp.StatusCode, "Developer Portal rejected session cookies", newAppleWebAPIError(resp, raw))
	}
	if resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("Apple Developer Portal denied the request (%v); check account permissions or sign in again with: nsgo publish apple login", newAppleWebAPIError(resp, raw))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, newAppleWebAPIError(resp, raw)
	}
	if isAppleWebHTMLResponse(resp, raw) {
		return nil, newAppleWebSchemaDriftError(requestURL, resp.StatusCode, "received HTML page instead of Developer Portal JSON (possible login wall or endpoint change)", nil)
	}
	return raw, nil
}

type developerPortalProxyReadRequest struct {
	URLEncodedQueryParams string `json:"urlEncodedQueryParams"`
	TeamID                string `json:"teamId"`
}

type developerPortalTeamIDRequest struct {
	TeamID string `json:"teamId"`
}

func (c *appleWebClient) doDeveloperPortalRequest(ctx context.Context, method, path string, body any, headers http.Header, requireCSRF bool) ([]byte, error) {
	if headers == nil {
		headers = c.developerPortalHeaders("")
	} else {
		headers = headers.Clone()
	}
	if err := c.applyDeveloperPortalCSRF(headers, requireCSRF); err != nil {
		return nil, err
	}
	return c.doDeveloperPortalHTTP(ctx, method, c.developerPortalOrigin()+appleDeveloperPortalServicesPath+path, body, headers)
}

func (c *appleWebClient) doDeveloperPortalProxyRead(ctx context.Context, path string, query url.Values, headers http.Header) ([]byte, error) {
	teamID := c.developerPortalTeamID()
	if teamID == "" {
		return nil, errors.New("Developer Portal team is not selected")
	}
	if headers == nil {
		headers = c.developerPortalHeaders("")
	} else {
		headers = headers.Clone()
	}
	headers.Set("X-HTTP-Method-Override", http.MethodGet)
	return c.doDeveloperPortalRequest(ctx, http.MethodPost, path, developerPortalProxyReadRequest{
		URLEncodedQueryParams: query.Encode(),
		TeamID:                teamID,
	}, headers, false)
}

func (c *appleWebClient) doDeveloperPortalDetailRead(ctx context.Context, path, bundleID string, query url.Values) ([]byte, error) {
	teamID := c.developerPortalTeamID()
	if teamID == "" {
		return nil, errors.New("Developer Portal team is not selected")
	}
	if len(query) > 0 {
		path = path + "?" + query.Encode()
	}
	headers := c.developerPortalHeaders(bundleID)
	headers.Set("X-HTTP-Method-Override", http.MethodGet)
	return c.doDeveloperPortalRequest(ctx, http.MethodPost, path, developerPortalTeamIDRequest{
		TeamID: teamID,
	}, headers, false)
}

func (c *appleWebClient) doDeveloperPortalLegacyFormRequest(ctx context.Context, path string, values url.Values, requireCSRF bool) ([]byte, error) {
	headers := c.developerPortalHeaders("")
	headers.Set("Accept", "application/json, text/javascript, */*; q=0.01")
	headers.Set("Content-Type", "application/x-www-form-urlencoded")
	if err := c.applyDeveloperPortalCSRF(headers, requireCSRF); err != nil {
		return nil, err
	}
	return c.doDeveloperPortalHTTP(ctx, http.MethodPost, c.developerPortalOrigin()+appleDeveloperPortalLegacyPath+path, values, headers)
}

func (c *appleWebClient) ensureDeveloperPortalCSRF(ctx context.Context) error {
	csrf, csrfTS := c.developerPortalCSRFTokens()
	if csrf != "" && csrfTS != "" {
		return nil
	}
	return c.primeDeveloperPortalCSRF(ctx)
}

func (c *appleWebClient) primeDeveloperPortalCSRF(ctx context.Context) error {
	teamID := c.developerPortalTeamID()
	if teamID == "" {
		return errors.New("Developer Portal team is not selected")
	}
	c.clearDeveloperPortalCSRFTokens()
	body, err := c.doDeveloperPortalLegacyFormRequest(ctx, appleDeveloperAppGroupsListPath, url.Values{
		"teamId":     {teamID},
		"pageNumber": {"1"},
		"pageSize":   {strconv.Itoa(appleDeveloperAppGroupsPageSize)},
		"sort":       {"name=asc"},
	}, false)
	if err != nil {
		return err
	}
	var resp developerAppGroupsListResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return fmt.Errorf("parse Developer Portal App Groups response while priming CSRF: %w", err)
	}
	if err := validateDeveloperPortalLegacyResponse(resp.developerPortalLegacyResponse); err != nil {
		return err
	}
	csrf, csrfTS := c.developerPortalCSRFTokens()
	if csrf == "" || csrfTS == "" {
		return fmt.Errorf("%w: missing Developer Portal CSRF headers after priming", errAppleWebSessionExpired)
	}
	return nil
}

func sameApplePortalOrigin(expected, actual *url.URL) bool {
	if expected == nil || actual == nil || expected.Scheme == "" || actual.Scheme == "" || expected.Hostname() == "" || actual.Hostname() == "" {
		return false
	}
	return strings.EqualFold(expected.Scheme, actual.Scheme) &&
		strings.EqualFold(expected.Hostname(), actual.Hostname()) &&
		effectiveApplePortalPort(expected) == effectiveApplePortalPort(actual)
}

func effectiveApplePortalPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func isAmbiguousDeveloperPortalWriteError(err error) bool {
	if apiErr, ok := errors.AsType[*appleWebAPIError](err); ok {
		return apiErr.Status == http.StatusRequestTimeout || apiErr.Status >= http.StatusInternalServerError
	}
	if _, ok := errors.AsType[*url.Error](err); ok {
		return true
	}
	return errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled)
}

// --- Legacy response & error types ---

type developerPortalLegacyResponse struct {
	ResultCode   *int   `json:"resultCode"`
	ResultString string `json:"resultString"`
	UserString   string `json:"userString"`
	RequestID    string `json:"requestId"`
}

type developerPortalResultError struct {
	ResultCode int
	RequestID  string
	Message    string
}

func (e *developerPortalResultError) Error() string {
	msg := strings.TrimSpace(e.Message)
	if msg == "" {
		msg = "unknown Developer Portal error"
	}
	if reqID := strings.TrimSpace(e.RequestID); reqID != "" {
		return fmt.Sprintf("Developer Portal request failed (result code %d, request ID %s): %s", e.ResultCode, reqID, msg)
	}
	return fmt.Sprintf("Developer Portal request failed (result code %d): %s", e.ResultCode, msg)
}

func validateDeveloperPortalLegacyResponse(resp developerPortalLegacyResponse) error {
	if resp.ResultCode == nil {
		return errors.New("Developer Portal response is missing resultCode")
	}
	if *resp.ResultCode == 0 {
		return nil
	}
	msg := strings.TrimSpace(resp.UserString)
	if msg == "" {
		msg = strings.TrimSpace(resp.ResultString)
	}
	return &developerPortalResultError{
		ResultCode: *resp.ResultCode,
		RequestID:  strings.TrimSpace(resp.RequestID),
		Message:    msg,
	}
}

// --- Identifier validation ---

func validateDeveloperAppGroupIdentifier(identifier string) error {
	identifier = strings.TrimSpace(identifier)
	if identifier == "" {
		return errors.New("App Group identifier is required")
	}
	suffix, ok := strings.CutPrefix(identifier, "group.")
	if !ok {
		return fmt.Errorf("App Group identifier %q must start with \"group.\"", identifier)
	}
	if suffix == "" || strings.HasPrefix(suffix, ".") || strings.HasSuffix(suffix, ".") || strings.Contains(suffix, "..") {
		return fmt.Errorf("App Group identifier %q must include a reverse-DNS name after \"group.\"", identifier)
	}
	for _, r := range suffix {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '.' {
			continue
		}
		return fmt.Errorf("App Group identifier %q may contain only letters, digits, hyphens and dots", identifier)
	}
	return nil
}

func validateDeveloperICloudContainerIdentifier(identifier string) error {
	identifier = strings.TrimSpace(identifier)
	if identifier == "" {
		return errors.New("iCloud container identifier is required")
	}
	const prefix = "iCloud."
	if !strings.HasPrefix(identifier, prefix) {
		if len(identifier) >= len(prefix) && strings.EqualFold(identifier[:len(prefix)], prefix) {
			return fmt.Errorf("iCloud container identifier must start with %q exactly (got %q)", prefix, identifier)
		}
		return fmt.Errorf("iCloud container identifier %q must start with %q", identifier, prefix)
	}
	rest := identifier[len(prefix):]
	if rest == "" || strings.HasPrefix(rest, ".") || strings.HasSuffix(rest, ".") || strings.Contains(rest, "..") {
		return fmt.Errorf("iCloud container identifier %q must contain a reverse-DNS string after %q", identifier, prefix)
	}
	for _, r := range rest {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '.' {
			continue
		}
		return fmt.Errorf("iCloud container identifier %q may contain only letters, digits, hyphens and dots after %q", identifier, prefix)
	}
	return nil
}

func validateDeveloperServiceIDIdentifier(identifier string) error {
	identifier = strings.TrimSpace(identifier)
	if identifier == "" {
		return errors.New("Services ID identifier is required")
	}
	if strings.Contains(identifier, "*") {
		return fmt.Errorf("Services ID identifier %q must not contain wildcards", identifier)
	}
	if strings.HasPrefix(identifier, ".") || strings.HasSuffix(identifier, ".") || strings.Contains(identifier, "..") || !strings.Contains(identifier, ".") {
		return fmt.Errorf("Services ID identifier %q must be a reverse-DNS string", identifier)
	}
	for _, r := range identifier {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '.' {
			continue
		}
		return fmt.Errorf("Services ID identifier %q may contain only letters, digits, hyphens and dots", identifier)
	}
	return nil
}

// --- App Groups ---

type applePortalAppGroup struct {
	ID         string
	Name       string
	Identifier string
	Prefix     string
	Status     string
}

type developerAppGroupPayload struct {
	Name             string `json:"name"`
	Prefix           string `json:"prefix"`
	Identifier       string `json:"identifier"`
	Status           string `json:"status"`
	ApplicationGroup string `json:"applicationGroup"`
}

type developerAppGroupsListResponse struct {
	developerPortalLegacyResponse
	PageNumber           *int                       `json:"pageNumber"`
	PageSize             int                        `json:"pageSize"`
	TotalRecords         *int                       `json:"totalRecords"`
	ApplicationGroupList []developerAppGroupPayload `json:"applicationGroupList"`
}

type developerAppGroupCreateResponse struct {
	developerPortalLegacyResponse
	ApplicationGroup developerAppGroupPayload `json:"applicationGroup"`
}

func decodeDeveloperAppGroup(p developerAppGroupPayload) (applePortalAppGroup, error) {
	g := applePortalAppGroup{
		ID:         strings.TrimSpace(p.ApplicationGroup),
		Name:       strings.TrimSpace(p.Name),
		Identifier: strings.TrimSpace(p.Identifier),
		Prefix:     strings.TrimSpace(p.Prefix),
		Status:     strings.TrimSpace(p.Status),
	}
	if g.ID == "" || g.Identifier == "" {
		return applePortalAppGroup{}, errors.New("incomplete App Group resource returned by Developer Portal")
	}
	return g, nil
}

func (c *appleWebClient) listDeveloperAppGroups(ctx context.Context) ([]applePortalAppGroup, error) {
	teamID := c.developerPortalTeamID()
	if teamID == "" {
		return nil, errors.New("Developer Portal team is not selected")
	}
	var out []applePortalAppGroup
	seen := make(map[string]bool)
	firstTotal := 0
	for page := 1; ; page++ {
		body, err := c.doDeveloperPortalLegacyFormRequest(ctx, appleDeveloperAppGroupsListPath, url.Values{
			"teamId":     {teamID},
			"pageNumber": {strconv.Itoa(page)},
			"pageSize":   {strconv.Itoa(appleDeveloperAppGroupsPageSize)},
			"sort":       {"name=asc"},
		}, false)
		if err != nil {
			return nil, err
		}
		var resp developerAppGroupsListResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, fmt.Errorf("parse Developer Portal App Groups response: %w", err)
		}
		if err := validateDeveloperPortalLegacyResponse(resp.developerPortalLegacyResponse); err != nil {
			return nil, err
		}
		if resp.ApplicationGroupList == nil {
			return nil, errors.New("Developer Portal App Groups response has no applicationGroupList collection")
		}
		if resp.TotalRecords == nil {
			return nil, errors.New("Developer Portal App Groups response has no totalRecords count")
		}
		if resp.PageNumber == nil || *resp.PageNumber != page {
			return nil, fmt.Errorf("Developer Portal App Groups response did not return requested page %d", page)
		}
		for _, item := range resp.ApplicationGroupList {
			decoded, err := decodeDeveloperAppGroup(item)
			if err != nil {
				return nil, err
			}
			if seen[decoded.ID] {
				return nil, fmt.Errorf("Developer Portal App Groups response repeated App Group %q across pages", decoded.ID)
			}
			seen[decoded.ID] = true
			out = append(out, decoded)
		}
		total := *resp.TotalRecords
		if page == 1 {
			firstTotal = total
		} else if total != firstTotal {
			return nil, fmt.Errorf("Developer Portal App Groups response changed totalRecords from %d to %d between pages", firstTotal, total)
		}
		if total < len(out) {
			return nil, fmt.Errorf("Developer Portal App Groups response reported %d total records but returned %d", total, len(out))
		}
		if total <= len(out) {
			break
		}
		if len(resp.ApplicationGroupList) == 0 {
			return nil, fmt.Errorf("Developer Portal App Groups response reported %d total records but stopped after %d", total, len(out))
		}
	}
	return out, nil
}

func (c *appleWebClient) createDeveloperAppGroup(ctx context.Context, name, identifier string) (applePortalAppGroup, error) {
	name = strings.TrimSpace(name)
	identifier = strings.TrimSpace(identifier)
	if name == "" {
		return applePortalAppGroup{}, errors.New("App Group name is required")
	}
	if err := validateDeveloperAppGroupIdentifier(identifier); err != nil {
		return applePortalAppGroup{}, err
	}
	if err := c.ensureDeveloperPortalCSRF(ctx); err != nil {
		return applePortalAppGroup{}, err
	}
	teamID := c.developerPortalTeamID()
	if teamID == "" {
		return applePortalAppGroup{}, errors.New("Developer Portal team is not selected")
	}
	body, err := c.doDeveloperPortalLegacyFormRequest(ctx, appleDeveloperAppGroupsCreatePath, url.Values{
		"teamId":     {teamID},
		"name":       {name},
		"identifier": {identifier},
	}, true)
	if err != nil {
		return applePortalAppGroup{}, err
	}
	var resp developerAppGroupCreateResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return applePortalAppGroup{}, fmt.Errorf("Developer Portal accepted App Group create for %s, but its response could not be parsed (inspect existing App Groups before retrying): %w", identifier, err)
	}
	if err := validateDeveloperPortalLegacyResponse(resp.developerPortalLegacyResponse); err != nil {
		return applePortalAppGroup{}, err
	}
	group, err := decodeDeveloperAppGroup(resp.ApplicationGroup)
	if err != nil {
		return applePortalAppGroup{}, fmt.Errorf("Developer Portal accepted App Group create for %s, but its receipt could not be read: %w", identifier, err)
	}
	return group, nil
}

// --- iCloud Containers ---

type applePortalICloudContainer struct {
	ID         string
	Name       string
	Identifier string
	Prefix     string
	Hidden     bool
}

type developerICloudContainerResource struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Attributes struct {
		Identifier string `json:"identifier"`
		Hidden     bool   `json:"hidden"`
		Prefix     string `json:"prefix"`
		Name       string `json:"name"`
	} `json:"attributes"`
}

type developerICloudContainersListResponse struct {
	Data  []developerICloudContainerResource `json:"data"`
	Links map[string]any                     `json:"links"`
	Meta  struct {
		Paging struct {
			Total *int `json:"total"`
		} `json:"paging"`
	} `json:"meta"`
}

func (c *appleWebClient) listDeveloperICloudContainers(ctx context.Context, hidden, requireComplete bool) ([]applePortalICloudContainer, error) {
	teamID := c.developerPortalTeamID()
	if teamID == "" {
		return nil, errors.New("Developer Portal team is not selected")
	}
	query := url.Values{}
	query.Set("filter[AND][hidden]", strconv.FormatBool(hidden))
	headers := c.developerPortalHeaders("")
	headers.Set("X-HTTP-Method-Override", http.MethodGet)
	body, err := c.doDeveloperPortalRequest(ctx, http.MethodPost, "/cloudContainers?"+query.Encode(), developerPortalProxyReadRequest{
		URLEncodedQueryParams: appleDeveloperICloudContainersListQuery,
		TeamID:                teamID,
	}, headers, false)
	if err != nil {
		return nil, err
	}
	var resp developerICloudContainersListResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("parse Developer Portal iCloud containers response: %w", err)
	}
	if resp.Data == nil {
		return nil, errors.New("Developer Portal iCloud containers response has no data collection")
	}
	if requireComplete {
		label := "visible"
		if hidden {
			label = "hidden"
		}
		if next, err := extractIrisNextLink(resp.Links); err != nil {
			return nil, fmt.Errorf("parse %s iCloud containers links: %w", label, err)
		} else if next != "" {
			return nil, fmt.Errorf("the %s iCloud container collection has another page and cannot be preflighted completely", label)
		}
		if resp.Meta.Paging.Total != nil && *resp.Meta.Paging.Total > len(resp.Data) {
			return nil, fmt.Errorf("the %s iCloud container collection reports %d containers but returned %d", label, *resp.Meta.Paging.Total, len(resp.Data))
		}
	}
	out := make([]applePortalICloudContainer, 0, len(resp.Data))
	for _, r := range resp.Data {
		id := strings.TrimSpace(r.ID)
		if id == "" {
			return nil, errors.New("Developer Portal iCloud container resource is missing id")
		}
		if strings.TrimSpace(r.Type) != "cloudContainers" {
			return nil, fmt.Errorf("Developer Portal iCloud container resource %q has type %q, want cloudContainers", id, r.Type)
		}
		out = append(out, applePortalICloudContainer{
			ID:         id,
			Name:       strings.TrimSpace(r.Attributes.Name),
			Identifier: strings.TrimSpace(r.Attributes.Identifier),
			Prefix:     strings.TrimSpace(r.Attributes.Prefix),
			Hidden:     r.Attributes.Hidden,
		})
	}
	return out, nil
}

func (c *appleWebClient) findDeveloperICloudContainers(ctx context.Context, identifier string, requireComplete bool) ([]applePortalICloudContainer, error) {
	var matches []applePortalICloudContainer
	for _, hidden := range []bool{false, true} {
		items, err := c.listDeveloperICloudContainers(ctx, hidden, requireComplete)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if item.Identifier == identifier {
				matches = append(matches, item)
			}
		}
	}
	return matches, nil
}

func (c *appleWebClient) createDeveloperICloudContainer(ctx context.Context, name, identifier string) (applePortalICloudContainer, error) {
	name = strings.TrimSpace(name)
	identifier = strings.TrimSpace(identifier)
	if name == "" {
		return applePortalICloudContainer{}, errors.New("iCloud container name is required")
	}
	if err := validateDeveloperICloudContainerIdentifier(identifier); err != nil {
		return applePortalICloudContainer{}, err
	}
	teamID := c.developerPortalTeamID()
	if teamID == "" {
		return applePortalICloudContainer{}, errors.New("Developer Portal team is not selected")
	}

	// iCloud containers cannot be deleted, so fail closed before the write if
	// either visible or hidden listing is incomplete or already has identifier.
	existing, err := c.findDeveloperICloudContainers(ctx, identifier, true)
	if err != nil {
		return applePortalICloudContainer{}, fmt.Errorf("cannot safely preflight iCloud container %s creation: %w", identifier, err)
	}
	if len(existing) > 0 {
		return existing[0], nil
	}

	if err := c.ensureDeveloperPortalCSRF(ctx); err != nil {
		return applePortalICloudContainer{}, err
	}
	payload := struct {
		Data struct {
			Type       string            `json:"type"`
			Attributes map[string]string `json:"attributes"`
		} `json:"data"`
	}{}
	payload.Data.Type = "cloudContainers"
	payload.Data.Attributes = map[string]string{
		"identifier": identifier,
		"name":       name,
		"teamId":     teamID,
	}

	body, err := c.doDeveloperPortalRequest(ctx, http.MethodPost, "/cloudContainers", payload, c.developerPortalHeaders(""), true)
	if err != nil {
		if isAmbiguousDeveloperPortalWriteError(err) {
			return applePortalICloudContainer{}, fmt.Errorf("Developer Portal iCloud container %s create outcome is unknown (iCloud containers are permanent; re-run with -dry-run to inspect before retrying): %w", identifier, err)
		}
		return applePortalICloudContainer{}, err
	}

	createdID, parseErr := developerICloudContainerIDFromCreateResponse(body, identifier)
	created, verifyErr := c.findDeveloperICloudContainers(ctx, identifier, false)
	if verifyErr != nil {
		return applePortalICloudContainer{}, fmt.Errorf("Developer Portal accepted iCloud container %s create, but read-back verification failed: %w", identifier, verifyErr)
	}
	if len(created) != 1 {
		return applePortalICloudContainer{}, fmt.Errorf("Developer Portal accepted iCloud container %s create, but read-back found %d matching containers", identifier, len(created))
	}
	if parseErr != nil {
		return applePortalICloudContainer{}, fmt.Errorf("Developer Portal created iCloud container %s (id %s), but create response disagreed: %w", identifier, created[0].ID, parseErr)
	}
	if createdID != "" && created[0].ID != createdID {
		return applePortalICloudContainer{}, fmt.Errorf("Developer Portal created iCloud container %s with id %s, but read-back returned id %s", identifier, createdID, created[0].ID)
	}
	return created[0], nil
}

func developerICloudContainerIDFromCreateResponse(body []byte, identifier string) (string, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return "", nil
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return "", fmt.Errorf("parse create response: %w", err)
	}
	if missingDeveloperJSONValue(env.Data) {
		return "", nil
	}
	var res developerICloudContainerResource
	if err := json.Unmarshal(env.Data, &res); err != nil {
		return "", fmt.Errorf("parse created iCloud container: %w", err)
	}
	res.ID = strings.TrimSpace(res.ID)
	if res.ID == "" {
		return "", errors.New("created iCloud container is missing id")
	}
	if strings.TrimSpace(res.Type) != "cloudContainers" {
		return "", fmt.Errorf("created iCloud container has type %q, want cloudContainers", res.Type)
	}
	if got := strings.TrimSpace(res.Attributes.Identifier); got != "" && got != identifier {
		return "", fmt.Errorf("created iCloud container identifier is %q, want %q", got, identifier)
	}
	return res.ID, nil
}

// --- Services IDs ---

type applePortalServiceID struct {
	ID         string
	Name       string
	Identifier string
	Platform   string
}

func (c *appleWebClient) listDeveloperServiceIDs(ctx context.Context) ([]applePortalServiceID, error) {
	teamID := c.developerPortalTeamID()
	if teamID == "" {
		return nil, errors.New("Developer Portal team is not selected")
	}
	query := "limit=" + appleDeveloperServiceIDsListLimit + "&sort=" + appleDeveloperServiceIDsListSort + "&filter[platform]=" + appleDeveloperServiceIDsListPlatform
	headers := c.developerPortalHeaders("")
	headers.Set("X-HTTP-Method-Override", http.MethodGet)
	body, err := c.doDeveloperPortalRequest(ctx, http.MethodPost, "/bundleIds", developerPortalProxyReadRequest{
		URLEncodedQueryParams: query,
		TeamID:                teamID,
	}, headers, false)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Data []struct {
			ID         string `json:"id"`
			Type       string `json:"type"`
			Attributes struct {
				Identifier string `json:"identifier"`
				Name       string `json:"name"`
				Platform   string `json:"platform"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("parse Developer Portal Services IDs response: %w", err)
	}
	if resp.Data == nil {
		return nil, errors.New("Developer Portal Services IDs response has no data collection")
	}
	out := make([]applePortalServiceID, 0, len(resp.Data))
	for _, r := range resp.Data {
		id := strings.TrimSpace(r.ID)
		if id == "" || strings.TrimSpace(r.Type) != "bundleIds" {
			return nil, fmt.Errorf("invalid Services ID entry (type %q, id %q)", r.Type, r.ID)
		}
		platform := strings.TrimSpace(r.Attributes.Platform)
		if platform != "" && platform != appleDeveloperServiceIDsListPlatform {
			return nil, fmt.Errorf("Services ID %q has platform %q, want %s", id, platform, appleDeveloperServiceIDsListPlatform)
		}
		out = append(out, applePortalServiceID{
			ID:         id,
			Name:       strings.TrimSpace(r.Attributes.Name),
			Identifier: strings.TrimSpace(r.Attributes.Identifier),
			Platform:   appleDeveloperServiceIDsListPlatform,
		})
	}
	return out, nil
}

func (c *appleWebClient) getDeveloperServiceID(ctx context.Context, serviceID string) (applePortalServiceID, error) {
	serviceID = strings.TrimSpace(serviceID)
	query := url.Values{}
	query.Set("include", strings.Join(appleDeveloperServiceIDDetailIncludes, ","))
	body, err := c.doDeveloperPortalDetailRead(ctx, "/bundleIds/"+url.PathEscape(serviceID), serviceID, query)
	if err != nil {
		return applePortalServiceID{}, err
	}
	var resp struct {
		Data struct {
			ID         string `json:"id"`
			Type       string `json:"type"`
			Attributes struct {
				Identifier string `json:"identifier"`
				Name       string `json:"name"`
				Platform   string `json:"platform"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return applePortalServiceID{}, fmt.Errorf("parse Developer Portal Services ID response: %w", err)
	}
	if strings.TrimSpace(resp.Data.ID) != serviceID || strings.TrimSpace(resp.Data.Type) != "bundleIds" {
		return applePortalServiceID{}, fmt.Errorf("Developer Portal returned resource %q (type %q) instead of Services ID %q", resp.Data.ID, resp.Data.Type, serviceID)
	}
	if platform := strings.TrimSpace(resp.Data.Attributes.Platform); platform != appleDeveloperServiceIDsListPlatform {
		return applePortalServiceID{}, fmt.Errorf("Services ID %q has platform %q, want %s", serviceID, platform, appleDeveloperServiceIDsListPlatform)
	}
	return applePortalServiceID{
		ID:         serviceID,
		Name:       strings.TrimSpace(resp.Data.Attributes.Name),
		Identifier: strings.TrimSpace(resp.Data.Attributes.Identifier),
		Platform:   appleDeveloperServiceIDsListPlatform,
	}, nil
}

func (c *appleWebClient) createDeveloperServiceID(ctx context.Context, name, identifier string) (applePortalServiceID, error) {
	name = strings.TrimSpace(name)
	identifier = strings.TrimSpace(identifier)
	if name == "" {
		return applePortalServiceID{}, errors.New("Services ID name is required")
	}
	if err := validateDeveloperServiceIDIdentifier(identifier); err != nil {
		return applePortalServiceID{}, err
	}
	teamID := c.developerPortalTeamID()
	if teamID == "" {
		return applePortalServiceID{}, errors.New("Developer Portal team is not selected")
	}
	if err := c.ensureDeveloperPortalCSRF(ctx); err != nil {
		return applePortalServiceID{}, err
	}

	payload := struct {
		Data struct {
			Type          string            `json:"type"`
			Attributes    map[string]string `json:"attributes"`
			Relationships struct {
				BundleIDCapabilities struct {
					Data []any `json:"data"`
				} `json:"bundleIdCapabilities"`
			} `json:"relationships"`
		} `json:"data"`
	}{}
	payload.Data.Type = "bundleIds"
	payload.Data.Attributes = map[string]string{
		"identifier": identifier,
		"platform":   appleDeveloperServiceIDsListPlatform,
		"seedId":     teamID,
		"teamId":     teamID,
		"name":       name,
	}
	payload.Data.Relationships.BundleIDCapabilities.Data = []any{}

	body, err := c.doDeveloperPortalRequest(ctx, http.MethodPost, "/bundleIds", payload, c.developerPortalHeaders(""), true)
	if err != nil {
		if isAmbiguousDeveloperPortalWriteError(err) {
			return applePortalServiceID{}, fmt.Errorf("Developer Portal Services ID %s create outcome is unknown (re-run with -dry-run to inspect before retrying): %w", identifier, err)
		}
		return applePortalServiceID{}, err
	}

	serviceID, err := developerServiceIDFromCreateResponse(body)
	if err != nil {
		return applePortalServiceID{}, fmt.Errorf("Developer Portal accepted Services ID %s create, but response could not be verified: %w", identifier, err)
	}
	if serviceID == "" {
		list, err := c.listDeveloperServiceIDs(ctx)
		if err != nil {
			return applePortalServiceID{}, fmt.Errorf("Developer Portal accepted Services ID %s create, but convergence listing failed: %w", identifier, err)
		}
		for _, item := range list {
			if item.Identifier == identifier {
				if serviceID != "" {
					return applePortalServiceID{}, fmt.Errorf("Developer Portal returned multiple Services IDs with identifier %q", identifier)
				}
				serviceID = item.ID
			}
		}
		if serviceID == "" {
			return applePortalServiceID{}, fmt.Errorf("Developer Portal accepted Services ID %s create, but it did not appear in Services IDs list", identifier)
		}
	}

	verified, err := c.getDeveloperServiceID(ctx, serviceID)
	if err != nil {
		return applePortalServiceID{}, fmt.Errorf("Developer Portal accepted Services ID %s create, but detail verification failed: %w", identifier, err)
	}
	if verified.Identifier != identifier {
		return applePortalServiceID{}, fmt.Errorf("Developer Portal Services ID %q has identifier %q, want %q", serviceID, verified.Identifier, identifier)
	}
	return verified, nil
}

func developerServiceIDFromCreateResponse(body []byte) (string, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return "", nil
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return "", err
	}
	if missingDeveloperJSONValue(env.Data) {
		return "", nil
	}
	var data struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil {
		return "", err
	}
	data.ID = strings.TrimSpace(data.ID)
	if data.ID == "" || strings.TrimSpace(data.Type) != "bundleIds" {
		return "", fmt.Errorf("unexpected Services ID create resource (type %q, id %q)", data.Type, data.ID)
	}
	return data.ID, nil
}

// --- Bundle IDs & Capability Graph Updates (APP_GROUPS and ICLOUD) ---

type applePortalBundleSummary struct {
	ID         string
	Identifier string
	Name       string
	Platform   string
	Wildcard   bool
}

type developerPortalResource struct {
	ID            string                     `json:"id,omitempty"`
	Type          string                     `json:"type"`
	Attributes    json.RawMessage            `json:"attributes,omitempty"`
	Relationships map[string]json.RawMessage `json:"relationships,omitempty"`
}

type developerPortalResourceRelationship struct {
	Data []developerPortalResource `json:"data"`
}

type developerPortalRelationshipData struct {
	ID   string `json:"id"`
	Type string `json:"type"`
}

type developerBundleIDResponse struct {
	Data struct {
		ID            string                     `json:"id"`
		Type          string                     `json:"type"`
		Attributes    json.RawMessage            `json:"attributes"`
		Relationships map[string]json.RawMessage `json:"relationships"`
	} `json:"data"`
	Included []developerPortalResource `json:"included"`
}

type developerBundleIDPatchRequest struct {
	Data struct {
		ID            string                     `json:"id"`
		Type          string                     `json:"type"`
		Attributes    json.RawMessage            `json:"attributes"`
		Relationships map[string]json.RawMessage `json:"relationships"`
	} `json:"data"`
}

type developerCapabilityAssociationState struct {
	Enabled bool
	IDs     []string
}

func (s developerCapabilityAssociationState) hasAll(ids []string) bool {
	if !s.Enabled {
		return false
	}
	for _, id := range ids {
		if !slices.Contains(s.IDs, id) {
			return false
		}
	}
	return true
}

type developerBundleCapabilitiesState struct {
	AppGroups developerCapabilityAssociationState
	ICloud    developerCapabilityAssociationState
}

func (c *appleWebClient) listDeveloperBundleIDs(ctx context.Context) ([]applePortalBundleSummary, error) {
	query := url.Values{}
	query.Set("limit", strconv.Itoa(appleDeveloperBundleIDsListPageSize))
	query.Set("sort", "name")
	query.Set("filter[platform]", appleDeveloperBundleIDsListPlatforms)

	var out []applePortalBundleSummary
	seenNext := make(map[string]bool)
	seenIDs := make(map[string]bool)
	for page := 0; ; page++ {
		if page >= appleDeveloperBundleIDsListMaxPages {
			return nil, fmt.Errorf("Developer Portal Bundle ID listing exceeded %d pages", appleDeveloperBundleIDsListMaxPages)
		}
		body, err := c.doDeveloperPortalProxyRead(ctx, "/bundleIds", query, c.developerPortalHeaders(""))
		if err != nil {
			return nil, err
		}
		var resp struct {
			Data []struct {
				ID         string `json:"id"`
				Type       string `json:"type"`
				Attributes struct {
					Identifier string `json:"identifier"`
					Name       string `json:"name"`
					Platform   string `json:"platform"`
					Wildcard   bool   `json:"wildcard"`
				} `json:"attributes"`
			} `json:"data"`
			Links map[string]any `json:"links"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, fmt.Errorf("parse Developer Portal Bundle IDs response: %w", err)
		}
		if resp.Data == nil {
			return nil, errors.New("Developer Portal Bundle IDs response has no data collection")
		}
		for _, item := range resp.Data {
			id := strings.TrimSpace(item.ID)
			if id == "" || strings.TrimSpace(item.Type) != "bundleIds" {
				return nil, fmt.Errorf("Developer Portal Bundle IDs list contains invalid entry (type %q, id %q)", item.Type, item.ID)
			}
			if seenIDs[id] {
				continue
			}
			seenIDs[id] = true
			out = append(out, applePortalBundleSummary{
				ID:         id,
				Identifier: strings.TrimSpace(item.Attributes.Identifier),
				Name:       strings.TrimSpace(item.Attributes.Name),
				Platform:   strings.TrimSpace(item.Attributes.Platform),
				Wildcard:   item.Attributes.Wildcard || strings.Contains(item.Attributes.Identifier, "*"),
			})
		}
		next, err := extractIrisNextLink(resp.Links)
		if err != nil {
			return nil, fmt.Errorf("parse Developer Portal Bundle IDs pagination link: %w", err)
		}
		if next == "" {
			break
		}
		if seenNext[next] {
			return nil, errors.New("Developer Portal Bundle IDs pagination loop detected")
		}
		seenNext[next] = true
		nextURL, err := url.Parse(next)
		if err != nil {
			return nil, fmt.Errorf("invalid Developer Portal Bundle IDs next link: %w", err)
		}
		maps.Copy(query, nextURL.Query())
	}
	return out, nil
}

func (c *appleWebClient) loadDeveloperBundleID(ctx context.Context, bundleResourceID string) (developerBundleIDResponse, error) {
	query := url.Values{}
	query.Set("fields[bundleIds]", "name,identifier,platform,seedId,wildcard,bundleIdCapabilities,~permissions.delete,~permissions.edit")
	query.Set("include", strings.Join(appleDeveloperBundleIDIncludes, ","))
	query.Set("limit[bundleIdCapabilities]", strconv.Itoa(appleDeveloperBundleIDCapabilitiesIncludeLimit))
	path := "/bundleIds/" + url.PathEscape(bundleResourceID)
	body, err := c.doDeveloperPortalProxyRead(ctx, path, query, c.developerPortalHeaders(bundleResourceID))
	if err != nil {
		return developerBundleIDResponse{}, err
	}
	var resp developerBundleIDResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return developerBundleIDResponse{}, fmt.Errorf("parse Developer Portal Bundle ID %q response: %w", bundleResourceID, err)
	}
	if strings.TrimSpace(resp.Data.ID) == "" || resp.Data.Type != "bundleIds" || len(resp.Data.Attributes) == 0 {
		return developerBundleIDResponse{}, fmt.Errorf("incomplete Developer Portal Bundle ID %q response", bundleResourceID)
	}
	if resp.Data.ID != bundleResourceID {
		return developerBundleIDResponse{}, fmt.Errorf("Developer Portal returned Bundle ID %q when %q was requested", resp.Data.ID, bundleResourceID)
	}
	return resp, nil
}

func (c *appleWebClient) assignDeveloperBundleIDCapabilities(ctx context.Context, bundleResourceID string, desiredAppGroupIDs, desiredCloudContainerIDs []string) (bool, error) {
	desiredAppGroupIDs = dedupeTrimmedPortalStrings(desiredAppGroupIDs)
	desiredCloudContainerIDs = dedupeTrimmedPortalStrings(desiredCloudContainerIDs)
	if len(desiredAppGroupIDs) == 0 && len(desiredCloudContainerIDs) == 0 {
		return false, nil
	}

	current, err := c.loadDeveloperBundleID(ctx, bundleResourceID)
	if err != nil {
		return false, err
	}
	before, err := inspectDeveloperBundleCapabilitiesState(current)
	if err != nil {
		return false, err
	}

	needGroups := len(desiredAppGroupIDs) > 0 && !before.AppGroups.hasAll(desiredAppGroupIDs)
	needCloud := len(desiredCloudContainerIDs) > 0 && !before.ICloud.hasAll(desiredCloudContainerIDs)
	if !needGroups && !needCloud {
		return false, nil
	}

	var targetGroups []string
	if needGroups {
		targetGroups = unionPortalStrings(before.AppGroups.IDs, desiredAppGroupIDs)
	}
	var targetContainers []string
	if needCloud {
		targetContainers = unionPortalStrings(before.ICloud.IDs, desiredCloudContainerIDs)
	}

	payload, err := buildDeveloperBundleCapabilitiesPatch(current, needGroups, targetGroups, needCloud, targetContainers)
	if err != nil {
		return false, err
	}
	if err := c.ensureDeveloperPortalCSRF(ctx); err != nil {
		return false, err
	}
	teamID := c.developerPortalTeamID()
	if teamID == "" {
		return false, errors.New("Developer Portal team is not selected")
	}
	payload, err = addDeveloperPortalTeamID(payload, teamID)
	if err != nil {
		return false, err
	}

	_, writeErr := c.doDeveloperPortalRequest(ctx, http.MethodPatch, "/bundleIds/"+url.PathEscape(bundleResourceID), payload, c.developerPortalHeaders(bundleResourceID), true)
	if writeErr != nil && !isAmbiguousDeveloperPortalWriteError(writeErr) {
		return false, writeErr
	}

	afterResp, verifyErr := c.loadDeveloperBundleID(ctx, bundleResourceID)
	if verifyErr != nil {
		if writeErr != nil {
			return false, fmt.Errorf("Bundle ID %q capability update may have been applied (%v), and verification failed: %w", bundleResourceID, writeErr, verifyErr)
		}
		return false, fmt.Errorf("Developer Portal accepted Bundle ID %q update, but verification failed: %w", bundleResourceID, verifyErr)
	}
	after, stateErr := inspectDeveloperBundleCapabilitiesState(afterResp)
	if stateErr != nil {
		return false, fmt.Errorf("Developer Portal accepted Bundle ID %q update, but verification state could not be read: %w", bundleResourceID, stateErr)
	}
	groupsOK := !needGroups || after.AppGroups.hasAll(targetGroups)
	cloudOK := !needCloud || after.ICloud.hasAll(targetContainers)
	if groupsOK && cloudOK {
		return true, nil
	}
	if writeErr != nil {
		return false, writeErr
	}
	return false, fmt.Errorf("Developer Portal accepted Bundle ID %q update, but read-back did not confirm the requested capability assignments", bundleResourceID)
}

func inspectDeveloperBundleCapabilitiesState(current developerBundleIDResponse) (developerBundleCapabilitiesState, error) {
	capabilities, err := developerBundleIDCapabilities(current)
	if err != nil {
		return developerBundleCapabilitiesState{}, err
	}
	var state developerBundleCapabilitiesState
	var foundAppGroups, foundICloud bool
	for _, capRes := range capabilities {
		capID, err := developerBundleIDCapabilityID(capRes)
		if err != nil {
			return developerBundleCapabilitiesState{}, err
		}
		switch capID {
		case appleDeveloperCapabilityAppGroups:
			if foundAppGroups {
				return developerBundleCapabilitiesState{}, fmt.Errorf("Bundle ID %q has duplicate APP_GROUPS capability resources", current.Data.ID)
			}
			foundAppGroups = true
			enabled, err := developerCapabilityEnabledStrict(capRes, capID)
			if err != nil {
				return developerBundleCapabilitiesState{}, err
			}
			ids, err := developerCapabilityAssociationIDsStrict(capRes, "appGroups", "appGroups")
			if err != nil {
				return developerBundleCapabilitiesState{}, fmt.Errorf("Bundle ID %q: %w", current.Data.ID, err)
			}
			state.AppGroups = developerCapabilityAssociationState{Enabled: enabled, IDs: ids}
		case appleDeveloperCapabilityICloud:
			if foundICloud {
				return developerBundleCapabilitiesState{}, fmt.Errorf("Bundle ID %q has duplicate ICLOUD capability resources", current.Data.ID)
			}
			foundICloud = true
			enabled, err := developerCapabilityEnabledStrict(capRes, capID)
			if err != nil {
				return developerBundleCapabilitiesState{}, err
			}
			ids, err := developerCapabilityAssociationIDsOptional(capRes, "cloudContainers", "cloudContainers")
			if err != nil {
				return developerBundleCapabilitiesState{}, fmt.Errorf("Bundle ID %q: %w", current.Data.ID, err)
			}
			state.ICloud = developerCapabilityAssociationState{Enabled: enabled, IDs: ids}
		}
	}
	return state, nil
}

func buildDeveloperBundleCapabilitiesPatch(current developerBundleIDResponse, updateGroups bool, desiredGroups []string, updateCloud bool, desiredContainers []string) (developerBundleIDPatchRequest, error) {
	capabilities, err := developerBundleIDCapabilities(current)
	if err != nil {
		return developerBundleIDPatchRequest{}, err
	}

	updated := make([]developerPortalResource, 0, len(capabilities)+2)
	var foundAppGroups, foundICloud bool

	for _, capRes := range capabilities {
		capID, err := developerBundleIDCapabilityID(capRes)
		if err != nil {
			return developerBundleIDPatchRequest{}, err
		}
		switch capID {
		case appleDeveloperCapabilityAppGroups:
			if updateGroups {
				if foundAppGroups {
					return developerBundleIDPatchRequest{}, fmt.Errorf("Bundle ID %q has duplicate APP_GROUPS capability resources", current.Data.ID)
				}
				foundAppGroups = true
				capRes.Attributes, err = setDeveloperCapabilityEnabled(capRes.Attributes, true, false)
				if err != nil {
					return developerBundleIDPatchRequest{}, err
				}
				if err := setDeveloperCapabilityAssociation(&capRes, "appGroups", "appGroups", desiredGroups); err != nil {
					return developerBundleIDPatchRequest{}, err
				}
			}
			updated = append(updated, capRes)
		case appleDeveloperCapabilityICloud:
			if updateCloud {
				if foundICloud {
					return developerBundleIDPatchRequest{}, fmt.Errorf("Bundle ID %q has duplicate ICLOUD capability resources", current.Data.ID)
				}
				foundICloud = true
				capRes.Attributes, err = setDeveloperCapabilityEnabled(capRes.Attributes, true, true)
				if err != nil {
					return developerBundleIDPatchRequest{}, err
				}
				if err := setDeveloperCapabilityAssociation(&capRes, "cloudContainers", "cloudContainers", desiredContainers); err != nil {
					return developerBundleIDPatchRequest{}, err
				}
			}
			updated = append(updated, capRes)
		default:
			updated = append(updated, capRes)
		}
	}

	if updateGroups && !foundAppGroups {
		capRes := newDeveloperBundleIDCapability(appleDeveloperCapabilityAppGroups, false)
		if err := setDeveloperCapabilityAssociation(&capRes, "appGroups", "appGroups", desiredGroups); err != nil {
			return developerBundleIDPatchRequest{}, err
		}
		updated = append(updated, capRes)
	}
	if updateCloud && !foundICloud {
		capRes := newDeveloperBundleIDCapability(appleDeveloperCapabilityICloud, true)
		if err := setDeveloperCapabilityAssociation(&capRes, "cloudContainers", "cloudContainers", desiredContainers); err != nil {
			return developerBundleIDPatchRequest{}, err
		}
		updated = append(updated, capRes)
	}

	encodedCaps, err := marshalDeveloperBundleIDCapabilitiesForPatch(updated)
	if err != nil {
		return developerBundleIDPatchRequest{}, err
	}
	relationships := cloneDeveloperRawMessageMap(current.Data.Relationships)
	if relationships == nil {
		relationships = make(map[string]json.RawMessage)
	}
	relationships["bundleIdCapabilities"] = encodedCaps

	var payload developerBundleIDPatchRequest
	payload.Data.ID = current.Data.ID
	payload.Data.Type = current.Data.Type
	payload.Data.Attributes = append(json.RawMessage(nil), current.Data.Attributes...)
	payload.Data.Relationships = relationships
	return payload, nil
}

func developerBundleIDCapabilities(current developerBundleIDResponse) ([]developerPortalResource, error) {
	rawRel, ok := current.Data.Relationships["bundleIdCapabilities"]
	if !ok || developerRelationshipUnresolved(rawRel) {
		return nil, fmt.Errorf("cannot safely update Bundle ID %q: Developer Portal omitted its bundleIdCapabilities relationship", current.Data.ID)
	}
	refs, err := decodeStrictDeveloperRelationship(rawRel)
	if err != nil {
		return nil, fmt.Errorf("cannot safely update Bundle ID %q: bundleIdCapabilities %w", current.Data.ID, err)
	}
	if err := validateDeveloperRelationshipCompleteness(rawRel, len(refs), appleDeveloperBundleIDCapabilitiesIncludeLimit, "Bundle ID capability graph"); err != nil {
		return nil, fmt.Errorf("cannot safely update Bundle ID %q: %w", current.Data.ID, err)
	}
	for _, ref := range refs {
		if ref.Type != "bundleIdCapabilities" || strings.TrimSpace(ref.ID) == "" {
			return nil, fmt.Errorf("cannot safely update Bundle ID %q: invalid capability reference (type %q, id %q)", current.Data.ID, ref.Type, ref.ID)
		}
	}

	includedByID := make(map[string]developerPortalResource, len(current.Included))
	referenced := make(map[string]bool, len(refs))
	for _, ref := range refs {
		referenced[ref.ID] = true
	}
	for _, res := range current.Included {
		if res.Type != "bundleIdCapabilities" {
			continue
		}
		if strings.TrimSpace(res.ID) == "" {
			return nil, fmt.Errorf("cannot safely update Bundle ID %q: included capability has no id", current.Data.ID)
		}
		if !referenced[res.ID] {
			return nil, fmt.Errorf("cannot safely update Bundle ID %q: included capability %q is not referenced by the Bundle ID", current.Data.ID, res.ID)
		}
		if prev, dup := includedByID[res.ID]; dup && !reflect.DeepEqual(prev, res) {
			return nil, fmt.Errorf("cannot safely update Bundle ID %q: conflicting representations of capability %q", current.Data.ID, res.ID)
		}
		includedByID[res.ID] = res
	}

	out := make([]developerPortalResource, 0, len(refs))
	seen := make(map[string]bool, len(refs))
	for _, ref := range refs {
		if seen[ref.ID] {
			continue
		}
		seen[ref.ID] = true
		res := ref
		if inc, ok := includedByID[ref.ID]; ok {
			res = inc
		}
		if _, err := developerBundleIDCapabilityID(res); err != nil {
			return nil, fmt.Errorf("cannot safely preserve Bundle ID capability %q: %w", res.ID, err)
		}
		if err := validateDeveloperCapabilityRelationshipCompleteness(res); err != nil {
			return nil, err
		}
		out = append(out, res)
	}
	return out, nil
}

func developerBundleIDCapabilityID(res developerPortalResource) (string, error) {
	raw, ok := res.Relationships["capability"]
	if !ok {
		return "", errors.New("missing capability relationship")
	}
	var rel struct {
		Data developerPortalRelationshipData `json:"data"`
	}
	if err := json.Unmarshal(raw, &rel); err != nil {
		return "", fmt.Errorf("invalid capability relationship: %w", err)
	}
	id := strings.TrimSpace(rel.Data.ID)
	if rel.Data.Type != "capabilities" || id == "" {
		return "", errors.New("invalid capability relationship data")
	}
	return id, nil
}

func developerCapabilityEnabledStrict(capRes developerPortalResource, capName string) (bool, error) {
	if len(capRes.Attributes) == 0 {
		return false, fmt.Errorf("%s capability %q is missing attributes", capName, capRes.ID)
	}
	var attrs map[string]json.RawMessage
	if err := json.Unmarshal(capRes.Attributes, &attrs); err != nil {
		return false, fmt.Errorf("parse %s capability %q attributes: %w", capName, capRes.ID, err)
	}
	raw, ok := attrs["enabled"]
	if !ok || strings.TrimSpace(string(raw)) == "null" {
		return false, fmt.Errorf("%s capability %q has no readable enabled state", capName, capRes.ID)
	}
	var enabled bool
	if err := json.Unmarshal(raw, &enabled); err != nil {
		return false, fmt.Errorf("parse %s capability %q enabled state: %w", capName, capRes.ID, err)
	}
	return enabled, nil
}

func developerCapabilityAssociationIDsStrict(capRes developerPortalResource, relName, wantType string) ([]string, error) {
	raw, ok := capRes.Relationships[relName]
	if !ok {
		return nil, fmt.Errorf("Developer Portal omitted the %s relationship of capability %q", relName, capRes.ID)
	}
	return decodeDeveloperCapabilityAssociationIDs(raw, relName, wantType)
}

func developerCapabilityAssociationIDsOptional(capRes developerPortalResource, relName, wantType string) ([]string, error) {
	raw, ok := capRes.Relationships[relName]
	if !ok {
		return nil, nil
	}
	return decodeDeveloperCapabilityAssociationIDs(raw, relName, wantType)
}

func decodeDeveloperCapabilityAssociationIDs(raw json.RawMessage, relName, wantType string) ([]string, error) {
	items, err := decodeStrictDeveloperRelationship(raw)
	if err != nil {
		return nil, fmt.Errorf("%s relationship %w", relName, err)
	}
	if err := validateDeveloperRelationshipCompleteness(raw, len(items), 0, relName+" relationship"); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item.Type != wantType || item.ID == "" || item.ID != strings.TrimSpace(item.ID) {
			return nil, fmt.Errorf("invalid %s relationship entry (type %q, id %q)", relName, item.Type, item.ID)
		}
		ids = append(ids, item.ID)
	}
	return ids, nil
}

func setDeveloperCapabilityEnabled(raw json.RawMessage, enabled, icloudDefaultSettings bool) (json.RawMessage, error) {
	var attrs map[string]json.RawMessage
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &attrs); err != nil {
			return nil, fmt.Errorf("parse capability attributes: %w", err)
		}
	}
	if attrs == nil {
		attrs = make(map[string]json.RawMessage)
	}
	attrs["enabled"] = json.RawMessage(strconv.FormatBool(enabled))
	if icloudDefaultSettings {
		rawSettings := bytes.TrimSpace(attrs["settings"])
		if len(rawSettings) == 0 || bytes.Equal(rawSettings, []byte("null")) || bytes.Equal(rawSettings, []byte("[]")) {
			attrs["settings"] = json.RawMessage(`[{"key":"ICLOUD_VERSION","options":[{"key":"XCODE_6","enabled":true}]}]`)
		}
	} else if _, ok := attrs["settings"]; !ok {
		attrs["settings"] = json.RawMessage("[]")
	}
	return json.Marshal(attrs)
}

func newDeveloperBundleIDCapability(capabilityID string, icloudDefaultSettings bool) developerPortalResource {
	capRel, _ := json.Marshal(struct {
		Data developerPortalRelationshipData `json:"data"`
	}{Data: developerPortalRelationshipData{Type: "capabilities", ID: capabilityID}})
	attrs := json.RawMessage(`{"enabled":true,"settings":[]}`)
	if icloudDefaultSettings {
		attrs = json.RawMessage(`{"enabled":true,"settings":[{"key":"ICLOUD_VERSION","options":[{"key":"XCODE_6","enabled":true}]}]}`)
	}
	return developerPortalResource{
		Type:       "bundleIdCapabilities",
		Attributes: attrs,
		Relationships: map[string]json.RawMessage{
			"capability": capRel,
		},
	}
}

func setDeveloperCapabilityAssociation(capRes *developerPortalResource, relName, resType string, ids []string) error {
	resources := make([]developerPortalResource, 0, len(ids))
	for _, id := range ids {
		resources = append(resources, developerPortalResource{Type: resType, ID: id})
	}
	encoded, err := json.Marshal(developerPortalResourceRelationship{Data: resources})
	if err != nil {
		return fmt.Errorf("encode %s relationship: %w", relName, err)
	}
	if capRes.Relationships == nil {
		capRes.Relationships = make(map[string]json.RawMessage)
	}
	capRes.Relationships[relName] = encoded
	return nil
}

func marshalDeveloperBundleIDCapabilitiesForPatch(capabilities []developerPortalResource) (json.RawMessage, error) {
	out := make([]developerPortalResource, len(capabilities))
	for i, capRes := range capabilities {
		out[i] = capRes
		if len(capRes.Attributes) == 0 {
			continue
		}
		var attrs map[string]json.RawMessage
		if err := json.Unmarshal(capRes.Attributes, &attrs); err != nil {
			return nil, fmt.Errorf("parse capability %q attributes for patch: %w", capRes.ID, err)
		}
		writable := make(map[string]json.RawMessage, 2)
		for _, k := range []string{"enabled", "settings"} {
			if v, ok := attrs[k]; ok {
				writable[k] = append(json.RawMessage(nil), v...)
			}
		}
		encoded, err := json.Marshal(writable)
		if err != nil {
			return nil, fmt.Errorf("encode capability %q attributes for patch: %w", capRes.ID, err)
		}
		out[i].Attributes = encoded
	}
	return json.Marshal(developerPortalResourceRelationship{Data: out})
}

func addDeveloperPortalTeamID(payload developerBundleIDPatchRequest, teamID string) (developerBundleIDPatchRequest, error) {
	var attrs map[string]json.RawMessage
	if len(payload.Data.Attributes) > 0 {
		if err := json.Unmarshal(payload.Data.Attributes, &attrs); err != nil {
			return payload, fmt.Errorf("parse Bundle ID attributes for teamId: %w", err)
		}
	}
	if attrs == nil {
		attrs = make(map[string]json.RawMessage)
	}
	maps.DeleteFunc(attrs, func(k string, _ json.RawMessage) bool {
		return k == "permissions" || strings.HasPrefix(k, "~permissions.")
	})
	encodedTeam, err := json.Marshal(strings.TrimSpace(teamID))
	if err != nil {
		return payload, err
	}
	attrs["teamId"] = encodedTeam
	encodedAttrs, err := json.Marshal(attrs)
	if err != nil {
		return payload, err
	}
	payload.Data.Attributes = encodedAttrs
	return payload, nil
}

func decodeStrictDeveloperRelationship(raw json.RawMessage) ([]developerPortalResource, error) {
	var rel developerPortalResourceRelationship
	if err := json.Unmarshal(raw, &rel); err != nil {
		return nil, fmt.Errorf("could not be parsed: %w", err)
	}
	if rel.Data == nil {
		return nil, errors.New("has no data collection")
	}
	return rel.Data, nil
}

func developerRelationshipUnresolved(raw json.RawMessage) bool {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil || members == nil {
		return false
	}
	if _, ok := members["data"]; ok {
		return false
	}
	rawLinks, hasLinks := members["links"]
	if !hasLinks {
		return false
	}
	var linkMembers map[string]json.RawMessage
	return json.Unmarshal(rawLinks, &linkMembers) == nil && linkMembers != nil
}

func validateDeveloperRelationshipCompleteness(raw json.RawMessage, returned, requestedLimit int, label string) error {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil || members == nil {
		return fmt.Errorf("%s could not be parsed", label)
	}
	hasExactTotal := false
	if rawLinks, ok := members["links"]; ok && string(bytes.TrimSpace(rawLinks)) != "null" {
		var links map[string]json.RawMessage
		if err := json.Unmarshal(rawLinks, &links); err != nil || links == nil {
			return fmt.Errorf("%s links are unreadable", label)
		}
		if rawNext, ok := links["next"]; ok && string(bytes.TrimSpace(rawNext)) != "null" {
			var next string
			if err := json.Unmarshal(rawNext, &next); err != nil {
				return fmt.Errorf("%s next link is unreadable", label)
			}
			if strings.TrimSpace(next) != "" {
				return fmt.Errorf("%s is paginated and therefore incomplete", label)
			}
		}
	}
	if rawMeta, ok := members["meta"]; ok && string(bytes.TrimSpace(rawMeta)) != "null" {
		var meta map[string]json.RawMessage
		if err := json.Unmarshal(rawMeta, &meta); err != nil || meta == nil {
			return fmt.Errorf("%s metadata is unreadable", label)
		}
		if rawPaging, ok := meta["paging"]; ok && string(bytes.TrimSpace(rawPaging)) != "null" {
			var paging map[string]json.RawMessage
			if err := json.Unmarshal(rawPaging, &paging); err != nil || paging == nil {
				return fmt.Errorf("%s paging metadata is unreadable", label)
			}
			if rawTotal, ok := paging["total"]; ok && string(bytes.TrimSpace(rawTotal)) != "null" {
				var total int
				if err := json.Unmarshal(rawTotal, &total); err != nil || total < 0 {
					return fmt.Errorf("%s paging total is unreadable", label)
				}
				if total != returned && !isDeveloperZeroTotalPlaceholder(paging, total, returned, requestedLimit) {
					return fmt.Errorf("%s returned %d of %d resources", label, returned, total)
				}
				hasExactTotal = true
			}
		}
	}
	if requestedLimit > 0 && returned >= requestedLimit && !hasExactTotal {
		return fmt.Errorf("%s may be truncated at the requested limit of %d", label, requestedLimit)
	}
	return nil
}

func isDeveloperZeroTotalPlaceholder(paging map[string]json.RawMessage, total, returned, requestedLimit int) bool {
	if total != 0 || returned == 0 {
		return false
	}
	rawLimit, ok := paging["limit"]
	if !ok {
		return false
	}
	var limit int
	if err := json.Unmarshal(rawLimit, &limit); err != nil {
		return false
	}
	if requestedLimit > 0 {
		return limit == requestedLimit && returned < requestedLimit
	}
	return limit == appleDeveloperCapabilityPlaceholderLimit
}

func validateDeveloperCapabilityRelationshipCompleteness(capRes developerPortalResource) error {
	for name, raw := range capRes.Relationships {
		var rel struct {
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(raw, &rel); err != nil {
			return fmt.Errorf("cannot safely preserve capability %q relationship %q: %w", capRes.ID, name, err)
		}
		returned := 0
		data := bytes.TrimSpace(rel.Data)
		if len(data) > 0 && data[0] == '[' {
			var refs []json.RawMessage
			if err := json.Unmarshal(data, &refs); err != nil {
				return fmt.Errorf("cannot safely preserve capability %q relationship %q: %w", capRes.ID, name, err)
			}
			returned = len(refs)
		} else if len(data) > 0 && !bytes.Equal(data, []byte("null")) {
			returned = 1
		}
		if err := validateDeveloperRelationshipCompleteness(raw, returned, 0, fmt.Sprintf("capability %q relationship %q", capRes.ID, name)); err != nil {
			return err
		}
	}
	return nil
}

func cloneDeveloperRawMessageMap(src map[string]json.RawMessage) map[string]json.RawMessage {
	if src == nil {
		return nil
	}
	dst := make(map[string]json.RawMessage, len(src))
	for k, v := range src {
		dst[k] = append(json.RawMessage(nil), v...)
	}
	return dst
}

func missingDeveloperJSONValue(v json.RawMessage) bool {
	trimmed := bytes.TrimSpace(v)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func dedupeTrimmedPortalStrings(values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" || slices.Contains(out, v) {
			continue
		}
		out = append(out, v)
	}
	return out
}

func unionPortalStrings(existing, desired []string) []string {
	out := dedupeTrimmedPortalStrings(existing)
	for _, v := range desired {
		v = strings.TrimSpace(v)
		if v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// --- NSGo Manifest -> Developer Portal Plan & Sync ---

type applePortalDesiredContainer struct {
	Identifier string
	Name       string
}

type applePortalDesired struct {
	AppGroup         string
	AppGroupName     string
	AppGroupBundles  []string
	ICloudContainers []applePortalDesiredContainer
	ICloudBundles    []string
	ServicesID       string
	ServicesIDName   string
}

func (d applePortalDesired) empty() bool {
	return d.AppGroup == "" && len(d.ICloudContainers) == 0 && d.ServicesID == ""
}

func (d applePortalDesired) allBundleIdentifiers() []string {
	return unionPortalStrings(d.AppGroupBundles, d.ICloudBundles)
}

func planApplePortalDesired(p *project) (applePortalDesired, error) {
	var d applePortalDesired

	var groupBundles []string
	addGroupBundle := func(id string) {
		id = strings.TrimSpace(id)
		if id != "" && !slices.Contains(groupBundles, id) {
			groupBundles = append(groupBundles, id)
		}
	}

	if len(p.Widgets) > 0 || p.LiveActivities.Enabled {
		addGroupBundle(p.ID)
		addGroupBundle(p.ID + ".widgets")
	}
	if len(p.Apple.ShareTypes) > 0 {
		addGroupBundle(p.ID)
		addGroupBundle(p.ID + ".share")
	}
	if p.AppClip != nil && strings.TrimSpace(p.Apple.AppGroup) != "" {
		addGroupBundle(p.ID)
		clipID := strings.TrimSpace(p.AppClip.ID)
		if clipID == "" {
			clipID = p.ID + ".Clip"
		}
		addGroupBundle(clipID)
	}
	if len(p.Mobile.AssetPacks) > 0 {
		addGroupBundle(p.ID)
		addGroupBundle(p.ID + ".assetdownloader")
	}
	if p.Keyboard != nil && p.Keyboard.OpenAccess && strings.TrimSpace(p.Apple.AppGroup) != "" {
		addGroupBundle(p.ID)
		kbID := strings.TrimSpace(p.Keyboard.ID)
		if kbID == "" {
			kbID = p.ID + ".keyboard"
		}
		addGroupBundle(kbID)
	}
	if strings.TrimSpace(p.Apple.AppGroup) != "" {
		addGroupBundle(p.ID)
	}
	if len(groupBundles) > 0 {
		d.AppGroup = p.appGroup()
		if err := validateDeveloperAppGroupIdentifier(d.AppGroup); err != nil {
			return applePortalDesired{}, err
		}
		d.AppGroupName = applePortalDisplayName(p.Name, "App Group")
		d.AppGroupBundles = groupBundles
	}

	cloudCfg := p.cloudSettings()
	if len(cloudCfg.Containers) > 0 {
		for _, id := range cloudCfg.Containers {
			if err := validateDeveloperICloudContainerIdentifier(id); err != nil {
				return applePortalDesired{}, err
			}
			base := p.Name
			if len(cloudCfg.Containers) > 1 {
				if _, suffix, ok := strings.CutLast(id, "."); ok && suffix != "" {
					base = p.Name + " " + suffix
				}
			}
			d.ICloudContainers = append(d.ICloudContainers, applePortalDesiredContainer{
				Identifier: id,
				Name:       applePortalDisplayName(base, "iCloud"),
			})
		}
		d.ICloudBundles = []string{p.ID}
	}

	if sid := strings.TrimSpace(p.Apple.ServicesID); sid != "" {
		if err := validateDeveloperServiceIDIdentifier(sid); err != nil {
			return applePortalDesired{}, err
		}
		d.ServicesID = sid
		d.ServicesIDName = applePortalDisplayName(p.Name, "Services")
	}

	return d, nil
}

// applePortalDisplayName sanitizes an app display name to Apple Developer
// Portal's allowed identifier description characters (ASCII letters, digits and
// spaces).
func applePortalDisplayName(base, suffix string) string {
	var b strings.Builder
	prevSpace := true
	for _, r := range base {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevSpace = false
		} else if !prevSpace {
			b.WriteByte(' ')
			prevSpace = true
		}
	}
	cleaned := strings.TrimSpace(b.String())
	if cleaned == "" {
		return suffix
	}
	name := cleaned + " " + suffix
	if len(name) > 100 {
		name = strings.TrimSpace(name[:100])
	}
	return name
}

type applePortalBundleAssignmentPlan struct {
	BundleResourceID string
	BundleIdentifier string
	Platform         string
	AssignAppGroup   string
	AssignContainers []string
}

type applePortalSyncPlan struct {
	TeamID                 string
	ExistingAppGroupID     string
	ExistingContainerIDs   map[string]string
	CreateAppGroup         *applePortalAppGroup
	CreateICloudContainers []applePortalDesiredContainer
	CreateServicesID       *applePortalServiceID
	BundleAssignments      []applePortalBundleAssignmentPlan
	MissingBundles         []string
}

func (p applePortalSyncPlan) createCount() int {
	n := len(p.CreateICloudContainers)
	if p.CreateAppGroup != nil {
		n++
	}
	if p.CreateServicesID != nil {
		n++
	}
	return n
}

func (p applePortalSyncPlan) hasChanges() bool {
	return p.createCount() > 0 || len(p.BundleAssignments) > 0
}

type applePortalSyncResult struct {
	TeamID                string
	CreatedAppGroup       *applePortalAppGroup
	CreatedContainers     []applePortalICloudContainer
	CreatedServicesID     *applePortalServiceID
	UpdatedBundles        []applePortalBundleAssignmentPlan
	Plan                  applePortalSyncPlan
	DryRun                bool
	NothingDeclaredInYAML bool
}

func (r applePortalSyncResult) Changed() bool {
	return r.CreatedAppGroup != nil || len(r.CreatedContainers) > 0 || r.CreatedServicesID != nil || len(r.UpdatedBundles) > 0
}

func (r applePortalSyncResult) AffectedBundleIDs() []string {
	var ids []string
	for _, b := range r.UpdatedBundles {
		if !slices.Contains(ids, b.BundleIdentifier) {
			ids = append(ids, b.BundleIdentifier)
		}
	}
	return ids
}

type applePortalIDsOptions struct {
	dryRun        bool
	appleID       string
	appleProvider string
	developerTeam string

	// Injectable client / options for tests.
	webClient  *appleWebClient
	webOptions appleWebClientOptions
}

func syncApplePortalIDs(ctx context.Context, p *project, opts applePortalIDsOptions) (*applePortalSyncResult, error) {
	desired, err := planApplePortalDesired(p)
	if err != nil {
		return nil, err
	}
	if desired.empty() {
		done("no App Groups, iCloud containers or Services IDs declared in nsgo.yaml")
		return &applePortalSyncResult{DryRun: opts.dryRun, NothingDeclaredInYAML: true}, nil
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
		return nil, err
	}

	teamSel := strings.TrimSpace(opts.developerTeam)
	if teamSel == "" {
		teamSel = strings.TrimSpace(os.Getenv(appleDeveloperTeamEnv))
	}
	if teamSel != "" {
		client.setDeveloperTeamSelector(teamSel)
	}

	teamID, err := client.ensureDeveloperPortalSession(ctx)
	if err != nil {
		return nil, formatAppleWebSessionRequiredError(err)
	}

	plan, err := buildApplePortalSyncPlan(ctx, client, teamID, desired)
	if err != nil {
		return nil, formatAppleWebSessionRequiredError(err)
	}

	res := &applePortalSyncResult{
		TeamID: teamID,
		Plan:   plan,
		DryRun: opts.dryRun,
	}

	if opts.dryRun {
		printApplePortalPlan(plan)
		return res, nil
	}

	if len(plan.MissingBundles) > 0 {
		return nil, fmt.Errorf("Developer Portal has no registered Bundle ID for %s; register the Bundle ID(s) first and try again", strings.Join(plan.MissingBundles, ", "))
	}

	if !plan.hasChanges() {
		if loadedSession != nil {
			_ = saveAppleWebAuthSession(ctx, loadedSession)
		}
		done("Developer Portal identifiers are already up to date for team %s", teamID)
		return res, nil
	}

	appGroupID := plan.ExistingAppGroupID
	if plan.CreateAppGroup != nil {
		event("creating App Group %s", plan.CreateAppGroup.Identifier)
		created, err := client.createDeveloperAppGroup(ctx, plan.CreateAppGroup.Name, plan.CreateAppGroup.Identifier)
		if err != nil {
			return res, fmt.Errorf("create App Group %s: %w", plan.CreateAppGroup.Identifier, err)
		}
		appGroupID = created.ID
		res.CreatedAppGroup = &created
	}

	containerIDs := make(map[string]string, len(plan.ExistingContainerIDs)+len(plan.CreateICloudContainers))
	maps.Copy(containerIDs, plan.ExistingContainerIDs)
	for _, c := range plan.CreateICloudContainers {
		event("creating iCloud container %s", c.Identifier)
		created, err := client.createDeveloperICloudContainer(ctx, c.Name, c.Identifier)
		if err != nil {
			return res, fmt.Errorf("create iCloud container %s: %w", c.Identifier, err)
		}
		containerIDs[created.Identifier] = created.ID
		res.CreatedContainers = append(res.CreatedContainers, created)
	}

	if plan.CreateServicesID != nil {
		event("creating Services ID %s", plan.CreateServicesID.Identifier)
		created, err := client.createDeveloperServiceID(ctx, plan.CreateServicesID.Name, plan.CreateServicesID.Identifier)
		if err != nil {
			return res, fmt.Errorf("create Services ID %s: %w", plan.CreateServicesID.Identifier, err)
		}
		res.CreatedServicesID = &created
	}

	for _, assign := range plan.BundleAssignments {
		var groupIDs, cloudIDs []string
		if assign.AssignAppGroup != "" {
			if appGroupID == "" {
				return res, fmt.Errorf("missing Developer Portal resource ID for App Group %s", assign.AssignAppGroup)
			}
			groupIDs = []string{appGroupID}
		}
		for _, cid := range assign.AssignContainers {
			opaque := containerIDs[cid]
			if opaque == "" {
				return res, fmt.Errorf("missing Developer Portal resource ID for iCloud container %s", cid)
			}
			cloudIDs = append(cloudIDs, opaque)
		}
		event("assigning Developer Portal capabilities on %s (%s)", assign.BundleIdentifier, assign.Platform)
		changed, err := client.assignDeveloperBundleIDCapabilities(ctx, assign.BundleResourceID, groupIDs, cloudIDs)
		if err != nil {
			return res, fmt.Errorf("assign capabilities to Bundle ID %s (%s): %w", assign.BundleIdentifier, assign.BundleResourceID, err)
		}
		if changed {
			res.UpdatedBundles = append(res.UpdatedBundles, assign)
		}
	}

	if loadedSession != nil {
		_ = saveAppleWebAuthSession(ctx, loadedSession)
	}

	createdCount := len(res.CreatedContainers)
	if res.CreatedAppGroup != nil {
		createdCount++
	}
	if res.CreatedServicesID != nil {
		createdCount++
	}
	done("synced Developer Portal identifiers for team %s (%d created, %d bundle assignment(s) updated)",
		teamID, createdCount, len(res.UpdatedBundles))
	if affected := res.AffectedBundleIDs(); len(affected) > 0 {
		detail("regenerate provisioning profiles for %s before the next store build", strings.Join(affected, ", "))
	}
	return res, nil
}

func buildApplePortalSyncPlan(ctx context.Context, client *appleWebClient, teamID string, desired applePortalDesired) (applePortalSyncPlan, error) {
	plan := applePortalSyncPlan{
		TeamID:               teamID,
		ExistingContainerIDs: make(map[string]string),
	}

	if desired.AppGroup != "" {
		groups, err := client.listDeveloperAppGroups(ctx)
		if err != nil {
			return plan, fmt.Errorf("list Developer Portal App Groups: %w", err)
		}
		for _, g := range groups {
			if g.Identifier == desired.AppGroup {
				plan.ExistingAppGroupID = g.ID
				break
			}
		}
		if plan.ExistingAppGroupID == "" {
			plan.CreateAppGroup = &applePortalAppGroup{
				Name:       desired.AppGroupName,
				Identifier: desired.AppGroup,
			}
		}
	}

	if len(desired.ICloudContainers) > 0 {
		existingByID := make(map[string]applePortalICloudContainer)
		for _, hidden := range []bool{false, true} {
			items, err := client.listDeveloperICloudContainers(ctx, hidden, true)
			if err != nil {
				return plan, fmt.Errorf("list Developer Portal iCloud containers: %w", err)
			}
			for _, item := range items {
				if _, dup := existingByID[item.Identifier]; !dup {
					existingByID[item.Identifier] = item
				}
			}
		}
		for _, want := range desired.ICloudContainers {
			if found, ok := existingByID[want.Identifier]; ok {
				plan.ExistingContainerIDs[want.Identifier] = found.ID
			} else {
				plan.CreateICloudContainers = append(plan.CreateICloudContainers, want)
			}
		}
	}

	if desired.ServicesID != "" {
		services, err := client.listDeveloperServiceIDs(ctx)
		if err != nil {
			return plan, fmt.Errorf("list Developer Portal Services IDs: %w", err)
		}
		found := false
		for _, s := range services {
			if s.Identifier == desired.ServicesID {
				found = true
				break
			}
		}
		if !found {
			plan.CreateServicesID = &applePortalServiceID{
				Name:       desired.ServicesIDName,
				Identifier: desired.ServicesID,
				Platform:   appleDeveloperServiceIDsListPlatform,
			}
		}
	}

	neededBundles := desired.allBundleIdentifiers()
	if len(neededBundles) == 0 {
		return plan, nil
	}

	allBundles, err := client.listDeveloperBundleIDs(ctx)
	if err != nil {
		return plan, fmt.Errorf("list Developer Portal Bundle IDs: %w", err)
	}
	byIdentifier := make(map[string][]applePortalBundleSummary)
	for _, b := range allBundles {
		if b.Wildcard || b.Platform == appleDeveloperServiceIDsListPlatform {
			continue
		}
		byIdentifier[b.Identifier] = append(byIdentifier[b.Identifier], b)
	}
	for id := range byIdentifier {
		slices.SortFunc(byIdentifier[id], func(a, b applePortalBundleSummary) int {
			if c := cmp.Compare(a.Platform, b.Platform); c != 0 {
				return c
			}
			return cmp.Compare(a.ID, b.ID)
		})
	}

	for _, bundleIdentifier := range neededBundles {
		matches := byIdentifier[bundleIdentifier]
		if len(matches) == 0 {
			plan.MissingBundles = append(plan.MissingBundles, bundleIdentifier)
			continue
		}
		wantsGroup := desired.AppGroup != "" && slices.Contains(desired.AppGroupBundles, bundleIdentifier)
		wantsCloud := len(desired.ICloudContainers) > 0 && slices.Contains(desired.ICloudBundles, bundleIdentifier)

		for _, b := range matches {
			detailResp, err := client.loadDeveloperBundleID(ctx, b.ID)
			if err != nil {
				return plan, fmt.Errorf("inspect Bundle ID %s (%s): %w", b.Identifier, b.ID, err)
			}
			state, err := inspectDeveloperBundleCapabilitiesState(detailResp)
			if err != nil {
				return plan, fmt.Errorf("inspect Bundle ID %s (%s): %w", b.Identifier, b.ID, err)
			}

			var assign applePortalBundleAssignmentPlan
			assign.BundleResourceID = b.ID
			assign.BundleIdentifier = b.Identifier
			assign.Platform = b.Platform

			if wantsGroup {
				if plan.ExistingAppGroupID == "" || !state.AppGroups.hasAll([]string{plan.ExistingAppGroupID}) {
					assign.AssignAppGroup = desired.AppGroup
				}
			}
			if wantsCloud {
				for _, c := range desired.ICloudContainers {
					opaque := plan.ExistingContainerIDs[c.Identifier]
					if opaque == "" || !state.ICloud.hasAll([]string{opaque}) {
						assign.AssignContainers = append(assign.AssignContainers, c.Identifier)
					}
				}
			}
			if assign.AssignAppGroup != "" || len(assign.AssignContainers) > 0 {
				plan.BundleAssignments = append(plan.BundleAssignments, assign)
			}
		}
	}

	return plan, nil
}

func printApplePortalPlan(plan applePortalSyncPlan) {
	if !plan.hasChanges() && len(plan.MissingBundles) == 0 {
		done("Developer Portal identifiers are up to date for team %s (dry run, no changes sent)", plan.TeamID)
		return
	}
	event("Developer Portal identifier plan for team %s:", plan.TeamID)
	if plan.CreateAppGroup != nil {
		detail("+ app group %s (%q)", plan.CreateAppGroup.Identifier, plan.CreateAppGroup.Name)
	}
	for _, c := range plan.CreateICloudContainers {
		detail("+ iCloud container %s (%q) [permanent]", c.Identifier, c.Name)
	}
	if plan.CreateServicesID != nil {
		detail("+ Services ID %s (%q)", plan.CreateServicesID.Identifier, plan.CreateServicesID.Name)
	}
	for _, a := range plan.BundleAssignments {
		var parts []string
		if a.AssignAppGroup != "" {
			parts = append(parts, "app group "+a.AssignAppGroup)
		}
		if len(a.AssignContainers) > 0 {
			parts = append(parts, "iCloud containers "+strings.Join(a.AssignContainers, ", "))
		}
		detail("~ %s (%s, %s): assign %s", a.BundleIdentifier, a.Platform, a.BundleResourceID, strings.Join(parts, "; "))
	}
	for _, missing := range plan.MissingBundles {
		warn("Bundle ID %s is not registered in Developer Portal yet; register it before assigning capabilities", missing)
	}
	done("planned Developer Portal identifiers for team %s: %d create(s), %d bundle assignment(s) (dry run, no changes sent)",
		plan.TeamID, plan.createCount(), len(plan.BundleAssignments))
}

// --- CLI: nsgo publish apple ids ---

func publishApplePortalIDs(ctx context.Context, args []string, webOpts appleWebClientOptions) error {
	fs := flag.NewFlagSet("publish apple ids", flag.ExitOnError)
	var opts applePortalIDsOptions
	opts.webOptions = webOpts
	fs.BoolVar(&opts.dryRun, "dry-run", false, "print the planned App Groups, iCloud containers, Services IDs and bundle assignments without modifying Developer Portal")
	fs.StringVar(&opts.appleID, "apple-id", "", "Apple ID `email` whose cached web session to use (default: NSGO_APPLE_ID or last signed-in session)")
	fs.StringVar(&opts.appleProvider, "provider", "", "App Store Connect `provider` ID or public provider ID to select (default: NSGO_APPLE_PROVIDER)")
	fs.StringVar(&opts.developerTeam, "developer-team", "", "Apple Developer Portal `team` ID or exact team name (default: NSGO_APPLE_DEVELOPER_TEAM or matched from session)")
	if err := parseCommand(fs, args, 1); err != nil {
		return err
	}
	p, err := load(fs.Arg(0))
	if err != nil {
		return err
	}
	_, err = syncApplePortalIDs(ctx, p, opts)
	return err
}
