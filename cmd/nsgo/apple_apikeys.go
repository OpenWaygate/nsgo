// App Store Connect API key management (create, list, revoke) and exact role
// lookup via App Store Connect's private Iris/Olympus web endpoints.
//
// The Iris v1/v2 API-key endpoints, one-time P8 download/validation, Olympus
// actor role lookup, and Apple role capability mapping follow App Store Connect
// CLI (https://github.com/rorkai/App-Store-Connect-CLI), Copyright (c) 2026
// Rudrank Riyam, licensed under the MIT License (see NOTICE).

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
)

const (
	appleAPIKeyTypePublic     = "PUBLIC_API"
	appleAPIKeyKindTeam       = "team"
	appleAPIKeyKindIndividual = "individual"

	appleAPIKeyDownloadAttempts = 3
)

var (
	errAppleAPIKeyResponseInvalid = errors.New("invalid App Store Connect API key download response")
	errAppleAPIKeyNotFound        = errors.New("App Store Connect API key not found")
	errAppleAPIKeyNotVisible      = errors.New("App Store Connect API key not visible in accessible key lists")
	errAppleAPIKeyRolesUnresolved = errors.New("App Store Connect API key roles could not be resolved")
	errAppleAPIKeyListPagination  = errors.New("App Store Connect API key list pagination failed")

	// Injectable retry wait hook for tests.
	appleAPIKeyRetryWait = func(ctx context.Context, d time.Duration) error {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			return nil
		}
	}
)

// appleAPIKeyActor identifies the user or actor that generated or revoked a key.
type appleAPIKeyActor struct {
	ID   string
	Name string
}

// appleAPIKey holds non-secret metadata for an App Store Connect API key.
type appleAPIKey struct {
	KeyID          string
	Name           string
	IssuerID       string
	Roles          []string
	Active         bool
	AllAppsVisible bool
	CanDownload    bool
	KeyType        string
	LastUsed       string
	RevokingDate   string
}

// appleAPIKeyListItem holds non-secret metadata for one listed API key.
type appleAPIKeyListItem struct {
	KeyID       string
	Name        string
	Kind        string
	Roles       []string
	Active      bool
	KeyType     string
	LastUsed    string
	GeneratedBy *appleAPIKeyActor
	RevokedBy   *appleAPIKeyActor
}

// appleAPIKeyRoleLookup holds the exact resolved role metadata for one API key.
type appleAPIKeyRoleLookup struct {
	KeyID       string
	Name        string
	Kind        string
	Roles       []string
	RoleSource  string // "key" or "actor"
	Active      bool
	KeyType     string
	LastUsed    string
	Lookup      string // "team_keys" or "individual_keys"
	GeneratedBy *appleAPIKeyActor
	RevokedBy   *appleAPIKeyActor
}

type appleTeamAPIKey struct {
	KeyID       string
	Name        string
	Roles       []string
	Active      bool
	KeyType     string
	LastUsed    string
	GeneratedBy *appleAPIKeyActor
	RevokedBy   *appleAPIKeyActor
}

type appleIndividualAPIKey struct {
	KeyID            string
	Name             string
	Roles            []string
	Active           bool
	KeyType          string
	LastUsed         string
	CreatedByActorID string
	RevokedByActorID string
}

type appleOlympusActor struct {
	ID    string
	Roles []string
	Name  string
}

// --- Shared Iris v1/v2 & Olympus web request helpers on appleWebClient ---

func (c *appleWebClient) irisV1BaseURL() string {
	if strings.TrimSpace(c.irisBaseURL) != "" {
		return strings.TrimRight(c.irisBaseURL, "/")
	}
	return strings.TrimRight(c.appStoreOrigin, "/") + "/iris/v1"
}

func (c *appleWebClient) irisV2BaseURL() string {
	return strings.TrimRight(c.appStoreOrigin, "/") + "/iris/v2"
}

func (c *appleWebClient) olympusV1BaseURL() string {
	return strings.TrimRight(c.appStoreOrigin, "/") + "/olympus/v1"
}

func (c *appleWebClient) integrationsHeaders(refererPath string) http.Header {
	origin := strings.TrimRight(c.appStoreOrigin, "/")
	h := make(http.Header)
	h.Set("Accept", "application/vnd.api+json, application/json, text/csv")
	h.Set("Content-Type", "application/json")
	h.Set("X-CSRF-ITC", "[asc-ui]")
	h.Set("Origin", origin)
	h.Set("Referer", origin+refererPath)
	return h
}

func (c *appleWebClient) olympusHeaders(refererPath string) http.Header {
	origin := strings.TrimRight(c.appStoreOrigin, "/")
	h := make(http.Header)
	h.Set("Accept", "application/json")
	h.Set("Content-Type", "application/json")
	h.Set("X-Requested-With", "xsdr2$")
	if refererPath != "" {
		h.Set("Referer", origin+refererPath)
	}
	return h
}

func (c *appleWebClient) doAppleWebRequest(ctx context.Context, baseURL, method, path string, body any, headers http.Header) ([]byte, error) {
	if c == nil || c.httpClient == nil {
		return nil, errors.New("Apple web client is not initialized")
	}
	if err := c.checkAdapterEnabled(path); err != nil {
		return nil, err
	}
	if err := c.waitRateLimit(ctx); err != nil {
		return nil, err
	}
	fullURL := strings.TrimSpace(path)
	if !strings.HasPrefix(fullURL, "https://") && !strings.HasPrefix(fullURL, "http://") {
		fullURL = strings.TrimRight(baseURL, "/") + path
	}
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
	for k, vals := range headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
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
		return nil, newAppleWebSessionExpiredError(path, resp.StatusCode, "App Store Connect web endpoint rejected session cookies", newAppleWebAPIError(resp, rawResp))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, newAppleWebAPIError(resp, rawResp)
	}
	if isAppleWebHTMLResponse(resp, rawResp) {
		return nil, newAppleWebSchemaDriftError(path, resp.StatusCode, "received HTML page instead of JSON (possible login wall or endpoint change)", nil)
	}
	return rawResp, nil
}

func (c *appleWebClient) doIntegrationsV1(ctx context.Context, method, path string, body any) ([]byte, error) {
	return c.doAppleWebRequest(ctx, c.irisV1BaseURL(), method, path, body, c.integrationsHeaders("/access/integrations/api"))
}

func (c *appleWebClient) doIntegrationsV2(ctx context.Context, method, path string, body any) ([]byte, error) {
	return c.doAppleWebRequest(ctx, c.irisV2BaseURL(), method, path, body, c.integrationsHeaders("/access/integrations/api/individual-keys"))
}

func (c *appleWebClient) doOlympusGet(ctx context.Context, path string) ([]byte, error) {
	return c.doAppleWebRequest(ctx, c.olympusV1BaseURL(), http.MethodGet, path, nil, c.olympusHeaders("/access/integrations/api/individual-keys"))
}

// --- API key operations ---

type appleAPIKeyResource struct {
	Type       string `json:"type"`
	ID         string `json:"id"`
	Attributes struct {
		Nickname       string   `json:"nickname"`
		Roles          []string `json:"roles"`
		AllAppsVisible bool     `json:"allAppsVisible"`
		CanDownload    bool     `json:"canDownload"`
		IsActive       bool     `json:"isActive"`
		KeyType        string   `json:"keyType"`
		LastUsed       string   `json:"lastUsed"`
		RevokingDate   string   `json:"revokingDate"`
		PrivateKey     string   `json:"privateKey"`
		Provider       *struct {
			ID string `json:"id"`
		} `json:"provider"`
	} `json:"attributes"`
	Relationships struct {
		Provider struct {
			Data *struct {
				ID string `json:"id"`
			} `json:"data"`
		} `json:"provider"`
	} `json:"relationships"`
}

type appleAPIKeyPayload struct {
	Data     appleAPIKeyResource   `json:"data"`
	Included []appleAPIKeyResource `json:"included"`
}

// createAPIKey creates an all-apps team API key in App Store Connect.
func (c *appleWebClient) createAPIKey(ctx context.Context, nickname, role string) (*appleAPIKey, error) {
	nickname = strings.TrimSpace(nickname)
	if nickname == "" {
		return nil, errors.New("API key name is required")
	}
	role = strings.ToUpper(strings.TrimSpace(role))
	if role == "" {
		return nil, errors.New("API key role is required")
	}
	req := map[string]any{
		"data": map[string]any{
			"type": "apiKeys",
			"attributes": map[string]any{
				"nickname":       nickname,
				"roles":          []string{role},
				"allAppsVisible": true,
				"keyType":        appleAPIKeyTypePublic,
			},
		},
	}
	body, err := c.doIntegrationsV1(ctx, http.MethodPost, "/apiKeys", req)
	if err != nil {
		return nil, err
	}
	return parseAppleAPIKeyResponse(body, "create API key")
}

// getAPIKey returns metadata for one team API key, including its issuer/provider ID.
func (c *appleWebClient) getAPIKey(ctx context.Context, keyID string) (*appleAPIKey, error) {
	keyID = strings.TrimSpace(keyID)
	if keyID == "" {
		return nil, errors.New("API key ID is required")
	}
	path := "/apiKeys/" + url.PathEscape(keyID) + "?include=provider"
	body, err := c.doIntegrationsV1(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	return parseAppleAPIKeyResponse(body, "get API key")
}

// downloadAPIKey downloads and validates the one-time P8 private key for a newly created key.
func (c *appleWebClient) downloadAPIKey(ctx context.Context, keyID string) ([]byte, error) {
	keyID = strings.TrimSpace(keyID)
	if keyID == "" {
		return nil, errors.New("API key ID is required")
	}
	query := url.Values{}
	query.Set("fields[apiKeys]", "privateKey")
	path := "/apiKeys/" + url.PathEscape(keyID) + "?" + query.Encode()
	body, err := c.doIntegrationsV1(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var payload appleAPIKeyPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("%w: failed to parse JSON: %w", errAppleAPIKeyResponseInvalid, err)
	}
	if strings.TrimSpace(payload.Data.ID) != keyID {
		return nil, fmt.Errorf("%w: response resource ID did not match the created key", errAppleAPIKeyResponseInvalid)
	}
	encoded := strings.TrimSpace(payload.Data.Attributes.PrivateKey)
	if encoded == "" {
		return nil, fmt.Errorf("%w: response did not include a P8 private key", errAppleAPIKeyResponseInvalid)
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(encoded)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: failed to decode P8 private key: %w", errAppleAPIKeyResponseInvalid, err)
	}
	if err := validateAppleAPIKeyP8(decoded); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(decoded), nil
}

func (c *appleWebClient) downloadAPIKeyWithRetry(ctx context.Context, keyID string) ([]byte, error) {
	var lastErr error
	for attempt := range appleAPIKeyDownloadAttempts {
		p8, err := c.downloadAPIKey(ctx, keyID)
		if err == nil {
			return p8, nil
		}
		lastErr = err
		if attempt == appleAPIKeyDownloadAttempts-1 || !isAppleAPIKeyDownloadRetryable(err) {
			break
		}
		if err := appleAPIKeyRetryWait(ctx, time.Duration(attempt+1)*time.Second); err != nil {
			return nil, err
		}
	}
	return nil, lastErr
}

func validateAppleAPIKeyP8(decoded []byte) error {
	trimmed := bytes.TrimSpace(decoded)
	if !bytes.HasPrefix(trimmed, []byte("-----BEGIN ")) {
		return fmt.Errorf("%w: response contained an invalid P8", errAppleAPIKeyResponseInvalid)
	}
	block, rest := pem.Decode(trimmed)
	if block == nil {
		return fmt.Errorf("%w: response contained an invalid P8", errAppleAPIKeyResponseInvalid)
	}
	if block.Type != "PRIVATE KEY" {
		return fmt.Errorf("%w: response P8 is not PKCS#8", errAppleAPIKeyResponseInvalid)
	}
	if len(bytes.TrimSpace(rest)) > 0 {
		return fmt.Errorf("%w: response contained extra PEM data", errAppleAPIKeyResponseInvalid)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return fmt.Errorf("%w: response P8 is not a usable PKCS#8 private key", errAppleAPIKeyResponseInvalid)
	}
	ecKey, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || ecKey.Curve != elliptic.P256() {
		return fmt.Errorf("%w: response P8 is not a P-256 EC private key", errAppleAPIKeyResponseInvalid)
	}
	return nil
}

// isAppleAPIKeyDownloadRetryable reports whether a newly created key download
// may be retried while Apple propagates the key. Transport and decode errors
// are never retried because the one-time P8 may already have been served.
func isAppleAPIKeyDownloadRetryable(err error) bool {
	if err == nil || errors.Is(err, errAppleAPIKeyResponseInvalid) {
		return false
	}
	apiErr, ok := errors.AsType[*appleWebAPIError](err)
	if !ok {
		return false
	}
	switch apiErr.Status {
	case http.StatusNotFound, http.StatusConflict, http.StatusTooManyRequests:
		return true
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusBadRequest:
		return false
	default:
		return apiErr.Status >= http.StatusInternalServerError
	}
}

func parseAppleAPIKeyResponse(body []byte, op string) (*appleAPIKey, error) {
	var payload appleAPIKeyPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("parse %s response: %w", op, err)
	}
	if strings.TrimSpace(payload.Data.ID) == "" {
		return nil, fmt.Errorf("%s response did not include a key ID", op)
	}
	issuerID := ""
	if payload.Data.Attributes.Provider != nil {
		issuerID = strings.TrimSpace(payload.Data.Attributes.Provider.ID)
	}
	if issuerID == "" && payload.Data.Relationships.Provider.Data != nil {
		issuerID = strings.TrimSpace(payload.Data.Relationships.Provider.Data.ID)
	}
	return &appleAPIKey{
		KeyID:          strings.TrimSpace(payload.Data.ID),
		Name:           strings.TrimSpace(payload.Data.Attributes.Nickname),
		IssuerID:       issuerID,
		Roles:          append([]string(nil), payload.Data.Attributes.Roles...),
		Active:         payload.Data.Attributes.IsActive,
		AllAppsVisible: payload.Data.Attributes.AllAppsVisible,
		CanDownload:    payload.Data.Attributes.CanDownload,
		KeyType:        strings.TrimSpace(payload.Data.Attributes.KeyType),
		LastUsed:       strings.TrimSpace(payload.Data.Attributes.LastUsed),
		RevokingDate:   strings.TrimSpace(payload.Data.Attributes.RevokingDate),
	}, nil
}

func fullActorName(first, last string) string {
	return strings.TrimSpace(strings.TrimSpace(first) + " " + strings.TrimSpace(last))
}

func nextAppleAPIKeyPagePath(links map[string]any, baseURL, label string) (string, error) {
	nextLink, err := extractIrisNextLink(links)
	if err != nil {
		return "", fmt.Errorf("parse %s pagination links: %w", label, err)
	}
	if strings.TrimSpace(nextLink) == "" {
		return "", nil
	}
	nextPath, err := normalizeIrisNextPath(nextLink, baseURL)
	if err != nil {
		return "", fmt.Errorf("normalize %s pagination link: %w", label, err)
	}
	return nextPath, nil
}

func wrapAppleAPIKeyListPageError(err error, pagesFetched int) error {
	if err == nil || pagesFetched == 0 {
		return err
	}
	return fmt.Errorf("%w: %w", errAppleAPIKeyListPagination, err)
}

func shouldFallbackAppleAPIKeyFamily(err error) bool {
	if errors.Is(err, errAppleAPIKeyListPagination) {
		return false
	}
	apiErr, ok := errors.AsType[*appleWebAPIError](err)
	if !ok {
		return false
	}
	return apiErr.Status == http.StatusForbidden || apiErr.Status == http.StatusNotFound
}

func shouldFallbackAppleActorList(err error) bool {
	apiErr, ok := errors.AsType[*appleWebAPIError](err)
	if !ok {
		return false
	}
	switch apiErr.Status {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed:
		return true
	default:
		return false
	}
}

func (c *appleWebClient) listTeamAPIKeys(ctx context.Context) ([]appleTeamAPIKey, error) {
	type teamKeyPayload struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				LastUsed       string   `json:"lastUsed"`
				Roles          []string `json:"roles"`
				Nickname       string   `json:"nickname"`
				RevokingDate   string   `json:"revokingDate"`
				AllAppsVisible bool     `json:"allAppsVisible"`
				CanDownload    bool     `json:"canDownload"`
				IsActive       bool     `json:"isActive"`
				KeyType        string   `json:"keyType"`
			} `json:"attributes"`
			Relationships struct {
				CreatedBy struct {
					Data *struct {
						ID string `json:"id"`
					} `json:"data"`
				} `json:"createdBy"`
				RevokedBy struct {
					Data *struct {
						ID string `json:"id"`
					} `json:"data"`
				} `json:"revokedBy"`
			} `json:"relationships"`
		} `json:"data"`
		Included []struct {
			Type       string `json:"type"`
			ID         string `json:"id"`
			Attributes struct {
				FirstName string `json:"firstName"`
				LastName  string `json:"lastName"`
			} `json:"attributes"`
		} `json:"included"`
		Links map[string]any `json:"links"`
	}

	nextPath := "/apiKeys?include=createdBy,revokedBy,provider&sort=-isActive,-revokingDate&limit=2000"
	visited := map[string]bool{}
	var payloads []teamKeyPayload

	for nextPath != "" {
		if visited[nextPath] {
			return nil, errors.New("team API keys pagination loop detected")
		}
		visited[nextPath] = true

		body, err := c.doIntegrationsV1(ctx, http.MethodGet, nextPath, nil)
		if err != nil {
			return nil, wrapAppleAPIKeyListPageError(err, len(payloads))
		}
		var payload teamKeyPayload
		if err := json.Unmarshal(body, &payload); err != nil {
			return nil, fmt.Errorf("parse team API keys response: %w", err)
		}
		payloads = append(payloads, payload)

		nextPath, err = nextAppleAPIKeyPagePath(payload.Links, c.irisV1BaseURL(), "team API keys")
		if err != nil {
			return nil, err
		}
	}

	users := map[string]string{}
	totalKeys := 0
	for _, p := range payloads {
		totalKeys += len(p.Data)
		for _, inc := range p.Included {
			if inc.Type == "users" {
				users[inc.ID] = fullActorName(inc.Attributes.FirstName, inc.Attributes.LastName)
			}
		}
	}

	keys := make([]appleTeamAPIKey, 0, totalKeys)
	for _, p := range payloads {
		for _, item := range p.Data {
			key := appleTeamAPIKey{
				KeyID:    strings.TrimSpace(item.ID),
				Name:     strings.TrimSpace(item.Attributes.Nickname),
				Roles:    append([]string(nil), item.Attributes.Roles...),
				Active:   item.Attributes.IsActive,
				KeyType:  strings.TrimSpace(item.Attributes.KeyType),
				LastUsed: strings.TrimSpace(item.Attributes.LastUsed),
			}
			if item.Relationships.CreatedBy.Data != nil {
				id := strings.TrimSpace(item.Relationships.CreatedBy.Data.ID)
				key.GeneratedBy = &appleAPIKeyActor{ID: id, Name: strings.TrimSpace(users[id])}
			}
			if item.Relationships.RevokedBy.Data != nil {
				id := strings.TrimSpace(item.Relationships.RevokedBy.Data.ID)
				key.RevokedBy = &appleAPIKeyActor{ID: id, Name: strings.TrimSpace(users[id])}
			}
			keys = append(keys, key)
		}
	}
	return keys, nil
}

func (c *appleWebClient) listIndividualAPIKeys(ctx context.Context) ([]appleIndividualAPIKey, error) {
	type individualKeyPayload struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				LastUsed string   `json:"lastUsed"`
				Roles    []string `json:"roles"`
				Nickname string   `json:"nickname"`
				Name     string   `json:"name"`
				IsActive bool     `json:"isActive"`
				KeyType  string   `json:"keyType"`
			} `json:"attributes"`
			Relationships struct {
				CreatedByActor struct {
					Data *struct {
						ID string `json:"id"`
					} `json:"data"`
				} `json:"createdByActor"`
				RevokedByActor struct {
					Data *struct {
						ID string `json:"id"`
					} `json:"data"`
				} `json:"revokedByActor"`
			} `json:"relationships"`
		} `json:"data"`
		Links map[string]any `json:"links"`
	}

	nextPath := "/apiKeys?include=visibleApps,createdByActor,revokedByActor&limit[visibleApps]=3&limit=2000"
	visited := map[string]bool{}
	var payloads []individualKeyPayload

	for nextPath != "" {
		if visited[nextPath] {
			return nil, errors.New("individual API keys pagination loop detected")
		}
		visited[nextPath] = true

		body, err := c.doIntegrationsV2(ctx, http.MethodGet, nextPath, nil)
		if err != nil {
			return nil, wrapAppleAPIKeyListPageError(err, len(payloads))
		}
		var payload individualKeyPayload
		if err := json.Unmarshal(body, &payload); err != nil {
			return nil, fmt.Errorf("parse individual API keys response: %w", err)
		}
		payloads = append(payloads, payload)

		nextPath, err = nextAppleAPIKeyPagePath(payload.Links, c.irisV2BaseURL(), "individual API keys")
		if err != nil {
			return nil, err
		}
	}

	totalKeys := 0
	for _, p := range payloads {
		totalKeys += len(p.Data)
	}
	keys := make([]appleIndividualAPIKey, 0, totalKeys)
	for _, p := range payloads {
		for _, item := range p.Data {
			name := strings.TrimSpace(item.Attributes.Nickname)
			if name == "" {
				name = strings.TrimSpace(item.Attributes.Name)
			}
			key := appleIndividualAPIKey{
				KeyID:    strings.TrimSpace(item.ID),
				Name:     name,
				Roles:    append([]string(nil), item.Attributes.Roles...),
				Active:   item.Attributes.IsActive,
				KeyType:  strings.TrimSpace(item.Attributes.KeyType),
				LastUsed: strings.TrimSpace(item.Attributes.LastUsed),
			}
			if item.Relationships.CreatedByActor.Data != nil {
				key.CreatedByActorID = strings.TrimSpace(item.Relationships.CreatedByActor.Data.ID)
			}
			if item.Relationships.RevokedByActor.Data != nil {
				key.RevokedByActorID = strings.TrimSpace(item.Relationships.RevokedByActor.Data.ID)
			}
			keys = append(keys, key)
		}
	}
	return keys, nil
}

// listAPIKeys lists all team and individual API keys visible to the web session.
func (c *appleWebClient) listAPIKeys(ctx context.Context) ([]appleAPIKeyListItem, error) {
	teamKeys, teamErr := c.listTeamAPIKeys(ctx)
	if teamErr != nil && !shouldFallbackAppleAPIKeyFamily(teamErr) {
		return nil, teamErr
	}
	individualKeys, indErr := c.listIndividualAPIKeys(ctx)
	if indErr != nil && !shouldFallbackAppleAPIKeyFamily(indErr) {
		return nil, indErr
	}
	if teamErr != nil && indErr != nil {
		return nil, teamErr
	}
	var items []appleAPIKeyListItem
	if teamErr == nil {
		items = append(items, teamAPIKeyListItems(teamKeys)...)
	}
	if indErr == nil {
		items = append(items, individualAPIKeyListItems(individualKeys)...)
	}
	return items, nil
}

// listAPIKeysByKind lists only one key family (team or individual) without fallback.
func (c *appleWebClient) listAPIKeysByKind(ctx context.Context, kind string) ([]appleAPIKeyListItem, error) {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case appleAPIKeyKindTeam:
		keys, err := c.listTeamAPIKeys(ctx)
		if err != nil {
			return nil, err
		}
		return teamAPIKeyListItems(keys), nil
	case appleAPIKeyKindIndividual:
		keys, err := c.listIndividualAPIKeys(ctx)
		if err != nil {
			return nil, err
		}
		return individualAPIKeyListItems(keys), nil
	default:
		return nil, errors.New("API key type must be team or individual")
	}
}

func cloneAppleAPIKeyActor(a *appleAPIKeyActor) *appleAPIKeyActor {
	if a == nil {
		return nil
	}
	return new(*a)
}

func teamAPIKeyListItems(keys []appleTeamAPIKey) []appleAPIKeyListItem {
	items := make([]appleAPIKeyListItem, 0, len(keys))
	for _, k := range keys {
		items = append(items, appleAPIKeyListItem{
			KeyID:       k.KeyID,
			Name:        k.Name,
			Kind:        appleAPIKeyKindTeam,
			Roles:       append([]string(nil), k.Roles...),
			Active:      k.Active,
			KeyType:     k.KeyType,
			LastUsed:    k.LastUsed,
			GeneratedBy: cloneAppleAPIKeyActor(k.GeneratedBy),
			RevokedBy:   cloneAppleAPIKeyActor(k.RevokedBy),
		})
	}
	return items
}

func individualAPIKeyListItems(keys []appleIndividualAPIKey) []appleAPIKeyListItem {
	items := make([]appleAPIKeyListItem, 0, len(keys))
	for _, k := range keys {
		item := appleAPIKeyListItem{
			KeyID:    k.KeyID,
			Name:     k.Name,
			Kind:     appleAPIKeyKindIndividual,
			Roles:    append([]string(nil), k.Roles...),
			Active:   k.Active,
			KeyType:  k.KeyType,
			LastUsed: k.LastUsed,
		}
		if k.CreatedByActorID != "" {
			item.GeneratedBy = &appleAPIKeyActor{ID: k.CreatedByActorID}
		}
		if k.RevokedByActorID != "" {
			item.RevokedBy = &appleAPIKeyActor{ID: k.RevokedByActorID}
		}
		items = append(items, item)
	}
	return items
}

// revokeAPIKey marks one team or individual API key inactive via the family's Iris endpoint.
func (c *appleWebClient) revokeAPIKey(ctx context.Context, keyID, kind string) error {
	keyID = strings.TrimSpace(keyID)
	if keyID == "" {
		return errors.New("API key ID is required")
	}
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind != appleAPIKeyKindTeam && kind != appleAPIKeyKindIndividual {
		return errors.New("API key type must be team or individual")
	}
	req := map[string]any{
		"data": map[string]any{
			"id":   keyID,
			"type": "apiKeys",
			"attributes": map[string]any{
				"isActive": false,
			},
		},
	}
	path := "/apiKeys/" + url.PathEscape(keyID)
	if kind == appleAPIKeyKindTeam {
		_, err := c.doIntegrationsV1(ctx, http.MethodPatch, path, req)
		return err
	}
	_, err := c.doIntegrationsV2(ctx, http.MethodPatch, path, req)
	return err
}

// --- Olympus actor lookup & exact API key role resolution ---

func (c *appleWebClient) getOlympusActor(ctx context.Context, actorID string) (*appleOlympusActor, error) {
	actorID = strings.TrimSpace(actorID)
	if actorID == "" {
		return nil, errors.New("actor ID is required")
	}
	body, err := c.doOlympusGet(ctx, "/actors/"+url.PathEscape(actorID)+"?include=provider,person")
	if err != nil {
		return nil, err
	}
	return decodeAppleOlympusActor(body)
}

func (c *appleWebClient) listOlympusActors(ctx context.Context) ([]appleOlympusActor, error) {
	type actorsPayload struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				Roles []string `json:"roles"`
			} `json:"attributes"`
			Relationships struct {
				Person struct {
					Data *struct {
						ID string `json:"id"`
					} `json:"data"`
				} `json:"person"`
				Provider struct {
					Data *struct {
						ID string `json:"id"`
					} `json:"data"`
				} `json:"provider"`
			} `json:"relationships"`
		} `json:"data"`
		Included []struct {
			Type       string `json:"type"`
			ID         string `json:"id"`
			Attributes struct {
				FirstName string `json:"firstName"`
				LastName  string `json:"lastName"`
				Name      string `json:"name"`
			} `json:"attributes"`
		} `json:"included"`
		Links map[string]any `json:"links"`
	}

	nextPath := "/actors?include=provider,person&limit=2000"
	visited := map[string]bool{}
	var payloads []actorsPayload

	for nextPath != "" {
		if visited[nextPath] {
			return nil, errors.New("Olympus actors pagination loop detected")
		}
		visited[nextPath] = true

		body, err := c.doOlympusGet(ctx, nextPath)
		if err != nil {
			return nil, err
		}
		var payload actorsPayload
		if err := json.Unmarshal(body, &payload); err != nil {
			return nil, fmt.Errorf("parse actors response: %w", err)
		}
		payloads = append(payloads, payload)

		nextPath, err = nextAppleAPIKeyPagePath(payload.Links, c.olympusV1BaseURL(), "actors")
		if err != nil {
			return nil, err
		}
	}

	names := map[string]string{}
	totalActors := 0
	for _, p := range payloads {
		totalActors += len(p.Data)
		for _, inc := range p.Included {
			switch inc.Type {
			case "people":
				names[inc.ID] = fullActorName(inc.Attributes.FirstName, inc.Attributes.LastName)
			case "providers":
				names[inc.ID] = strings.TrimSpace(inc.Attributes.Name)
			}
		}
	}

	actors := make([]appleOlympusActor, 0, totalActors)
	for _, p := range payloads {
		for _, item := range p.Data {
			actor := appleOlympusActor{
				ID:    strings.TrimSpace(item.ID),
				Roles: append([]string(nil), item.Attributes.Roles...),
			}
			if item.Relationships.Person.Data != nil {
				actor.Name = strings.TrimSpace(names[item.Relationships.Person.Data.ID])
			}
			if actor.Name == "" && item.Relationships.Provider.Data != nil {
				actor.Name = strings.TrimSpace(names[item.Relationships.Provider.Data.ID])
			}
			actors = append(actors, actor)
		}
	}
	return actors, nil
}

func decodeAppleOlympusActor(body []byte) (*appleOlympusActor, error) {
	var payload struct {
		Data struct {
			ID         string `json:"id"`
			Attributes struct {
				Roles []string `json:"roles"`
			} `json:"attributes"`
			Relationships struct {
				Person struct {
					Data *struct {
						ID string `json:"id"`
					} `json:"data"`
				} `json:"person"`
				Provider struct {
					Data *struct {
						ID string `json:"id"`
					} `json:"data"`
				} `json:"provider"`
			} `json:"relationships"`
		} `json:"data"`
		Included []struct {
			Type       string `json:"type"`
			ID         string `json:"id"`
			Attributes struct {
				FirstName string `json:"firstName"`
				LastName  string `json:"lastName"`
				Name      string `json:"name"`
			} `json:"attributes"`
		} `json:"included"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("parse actor response: %w", err)
	}
	names := make(map[string]string, len(payload.Included))
	for _, inc := range payload.Included {
		switch inc.Type {
		case "people":
			names[inc.ID] = fullActorName(inc.Attributes.FirstName, inc.Attributes.LastName)
		case "providers":
			names[inc.ID] = strings.TrimSpace(inc.Attributes.Name)
		}
	}
	actor := &appleOlympusActor{
		ID:    strings.TrimSpace(payload.Data.ID),
		Roles: append([]string(nil), payload.Data.Attributes.Roles...),
	}
	if payload.Data.Relationships.Person.Data != nil {
		actor.Name = strings.TrimSpace(names[payload.Data.Relationships.Person.Data.ID])
	}
	if actor.Name == "" && payload.Data.Relationships.Provider.Data != nil {
		actor.Name = strings.TrimSpace(names[payload.Data.Relationships.Provider.Data.ID])
	}
	return actor, nil
}

func (c *appleWebClient) resolveOlympusActor(ctx context.Context, actorID string) (*appleOlympusActor, map[string]appleOlympusActor, error) {
	actorID = strings.TrimSpace(actorID)
	if actorID == "" {
		return nil, nil, nil
	}
	actor, err := c.getOlympusActor(ctx, actorID)
	if err == nil {
		return actor, map[string]appleOlympusActor{actor.ID: *actor}, nil
	}
	if !shouldFallbackAppleActorList(err) {
		return nil, nil, err
	}
	actors, listErr := c.listOlympusActors(ctx)
	if listErr != nil {
		if shouldFallbackAppleActorList(listErr) {
			return nil, nil, errAppleAPIKeyRolesUnresolved
		}
		return nil, nil, listErr
	}
	byID := make(map[string]appleOlympusActor, len(actors))
	for _, item := range actors {
		byID[item.ID] = item
	}
	match, ok := byID[actorID]
	if !ok {
		return nil, byID, nil
	}
	return &match, byID, nil
}

// lookupAPIKeyRoles resolves the exact App Store Connect roles for one API key ID.
func (c *appleWebClient) lookupAPIKeyRoles(ctx context.Context, keyID string) (*appleAPIKeyRoleLookup, error) {
	keyID = strings.TrimSpace(keyID)
	if keyID == "" {
		return nil, errors.New("API key ID is required")
	}

	var teamErr error
	teamKeys, err := c.listTeamAPIKeys(ctx)
	if err != nil {
		if !shouldFallbackAppleAPIKeyFamily(err) {
			return nil, err
		}
		teamErr = err
	} else {
		for _, item := range teamKeys {
			if item.KeyID != keyID {
				continue
			}
			return &appleAPIKeyRoleLookup{
				KeyID:       item.KeyID,
				Name:        item.Name,
				Kind:        appleAPIKeyKindTeam,
				Roles:       append([]string(nil), item.Roles...),
				RoleSource:  "key",
				Active:      item.Active,
				KeyType:     item.KeyType,
				LastUsed:    item.LastUsed,
				Lookup:      "team_keys",
				GeneratedBy: cloneAppleAPIKeyActor(item.GeneratedBy),
				RevokedBy:   cloneAppleAPIKeyActor(item.RevokedBy),
			}, nil
		}
	}

	individualKeys, err := c.listIndividualAPIKeys(ctx)
	if err != nil {
		if shouldFallbackAppleAPIKeyFamily(err) {
			return nil, fmt.Errorf("%w: %s", errAppleAPIKeyNotVisible, keyID)
		}
		return nil, err
	}
	for _, item := range individualKeys {
		if item.KeyID != keyID {
			continue
		}
		res := &appleAPIKeyRoleLookup{
			KeyID:      item.KeyID,
			Name:       item.Name,
			Kind:       appleAPIKeyKindIndividual,
			Roles:      append([]string(nil), item.Roles...),
			RoleSource: "key",
			Active:     item.Active,
			KeyType:    item.KeyType,
			LastUsed:   item.LastUsed,
			Lookup:     "individual_keys",
		}
		if item.CreatedByActorID != "" {
			res.GeneratedBy = &appleAPIKeyActor{ID: item.CreatedByActorID}
		}
		if item.RevokedByActorID != "" {
			res.RevokedBy = &appleAPIKeyActor{ID: item.RevokedByActorID}
		}
		if len(res.Roles) > 0 {
			return res, nil
		}

		actor, actors, err := c.resolveOlympusActor(ctx, item.CreatedByActorID)
		if err != nil {
			if errors.Is(err, errAppleAPIKeyRolesUnresolved) {
				return nil, fmt.Errorf("%w: %s", errAppleAPIKeyRolesUnresolved, keyID)
			}
			return nil, err
		}
		if actor == nil || len(actor.Roles) == 0 {
			return nil, fmt.Errorf("%w: %s", errAppleAPIKeyRolesUnresolved, keyID)
		}
		res.Roles = append([]string(nil), actor.Roles...)
		res.RoleSource = "actor"
		res.GeneratedBy = &appleAPIKeyActor{ID: actor.ID, Name: actor.Name}
		if res.RevokedBy != nil {
			if rev, ok := actors[res.RevokedBy.ID]; ok {
				res.RevokedBy.Name = rev.Name
			}
		}
		return res, nil
	}

	if teamErr != nil {
		return nil, fmt.Errorf("%w: %s", errAppleAPIKeyNotVisible, keyID)
	}
	return nil, fmt.Errorf("%w: %s", errAppleAPIKeyNotFound, keyID)
}

// --- Apple role capabilities & publish step requirements ---

type appleRoleDefinition struct {
	Code              string
	Label             string
	TeamKeySelectable bool
	Capabilities      []string
}

var appleRoleDefinitions = []appleRoleDefinition{
	{
		Code:              "ACCOUNT_HOLDER",
		Label:             "Account Holder",
		TeamKeySelectable: false,
		Capabilities: []string{
			"app_development_and_delivery",
			"app_pricing_and_store_info",
			"certificates_identifiers_profiles_default",
			"sales_and_trends",
			"payments_financial_reports_and_tax",
			"customer_reviews",
			"marketing_and_promotional_artwork",
		},
	},
	{
		Code:              "ADMIN",
		Label:             "Admin",
		TeamKeySelectable: true,
		Capabilities: []string{
			"app_development_and_delivery",
			"app_pricing_and_store_info",
			"certificates_identifiers_profiles_default",
			"sales_and_trends",
			"payments_financial_reports_and_tax",
			"customer_reviews",
			"marketing_and_promotional_artwork",
		},
	},
	{
		Code:              "APP_MANAGER",
		Label:             "App Manager",
		TeamKeySelectable: true,
		Capabilities: []string{
			"app_development_and_delivery",
			"app_pricing_and_store_info",
		},
	},
	{
		Code:              "DEVELOPER",
		Label:             "Developer",
		TeamKeySelectable: true,
		Capabilities: []string{
			"app_development_and_delivery",
		},
	},
	{
		Code:              "FINANCE",
		Label:             "Finance",
		TeamKeySelectable: true,
		Capabilities: []string{
			"sales_and_trends",
			"payments_financial_reports_and_tax",
		},
	},
	{
		Code:              "SALES",
		Label:             "Sales",
		TeamKeySelectable: true,
		Capabilities: []string{
			"sales_and_trends",
		},
	},
	{
		Code:              "CUSTOMER_SUPPORT",
		Label:             "Customer Support",
		TeamKeySelectable: true,
		Capabilities: []string{
			"customer_reviews",
		},
	},
	{
		Code:              "MARKETING",
		Label:             "Marketing",
		TeamKeySelectable: true,
		Capabilities: []string{
			"marketing_and_promotional_artwork",
		},
	},
}

var appleCapabilityLabels = map[string]string{
	"app_development_and_delivery":              "Build uploads and delivery",
	"app_pricing_and_store_info":                "App Store metadata, pricing and Game Center",
	"certificates_identifiers_profiles_default": "Certificates, Identifiers & Profiles",
	"sales_and_trends":                          "Sales and Trends reports",
	"payments_financial_reports_and_tax":        "Payments, financial reports and tax",
	"customer_reviews":                          "Customer reviews",
	"marketing_and_promotional_artwork":         "Marketing and promotional artwork",
}

type applePublishStep string

const (
	applePublishStepUploads   applePublishStep = "uploads"
	applePublishStepMetadata  applePublishStep = "metadata"
	applePublishStepSigning   applePublishStep = "signing"
	applePublishStepSales     applePublishStep = "sales"
	applePublishStepFinance   applePublishStep = "finance"
	applePublishStepReviews   applePublishStep = "reviews"
	applePublishStepMarketing applePublishStep = "marketing"
)

type appleStepRequirement struct {
	Step         applePublishStep
	Capability   string
	AllowedRoles []string
	TeamRoles    []string // Selectable team API key roles in ascending privilege order
}

var appleStepRequirements = map[applePublishStep]appleStepRequirement{
	applePublishStepUploads: {
		Step:         applePublishStepUploads,
		Capability:   "app_development_and_delivery",
		AllowedRoles: []string{"DEVELOPER", "APP_MANAGER", "ADMIN", "ACCOUNT_HOLDER"},
		TeamRoles:    []string{"DEVELOPER", "APP_MANAGER", "ADMIN"},
	},
	applePublishStepMetadata: {
		Step:         applePublishStepMetadata,
		Capability:   "app_pricing_and_store_info",
		AllowedRoles: []string{"APP_MANAGER", "ADMIN", "ACCOUNT_HOLDER"},
		TeamRoles:    []string{"APP_MANAGER", "ADMIN"},
	},
	applePublishStepSigning: {
		Step:         applePublishStepSigning,
		Capability:   "certificates_identifiers_profiles_default",
		AllowedRoles: []string{"ADMIN", "ACCOUNT_HOLDER"},
		TeamRoles:    []string{"ADMIN"},
	},
	applePublishStepSales: {
		Step:         applePublishStepSales,
		Capability:   "sales_and_trends",
		AllowedRoles: []string{"SALES", "FINANCE", "ADMIN", "ACCOUNT_HOLDER"},
		TeamRoles:    []string{"SALES", "FINANCE", "ADMIN"},
	},
	applePublishStepFinance: {
		Step:         applePublishStepFinance,
		Capability:   "payments_financial_reports_and_tax",
		AllowedRoles: []string{"FINANCE", "ADMIN", "ACCOUNT_HOLDER"},
		TeamRoles:    []string{"FINANCE", "ADMIN"},
	},
	applePublishStepReviews: {
		Step:         applePublishStepReviews,
		Capability:   "customer_reviews",
		AllowedRoles: []string{"CUSTOMER_SUPPORT", "ADMIN", "ACCOUNT_HOLDER"},
		TeamRoles:    []string{"CUSTOMER_SUPPORT", "ADMIN"},
	},
	applePublishStepMarketing: {
		Step:         applePublishStepMarketing,
		Capability:   "marketing_and_promotional_artwork",
		AllowedRoles: []string{"MARKETING", "ADMIN", "ACCOUNT_HOLDER"},
		TeamRoles:    []string{"MARKETING", "ADMIN"},
	},
}

func selectableAppleTeamKeyRoles() []string {
	var out []string
	for _, r := range appleRoleDefinitions {
		if r.TeamKeySelectable {
			out = append(out, r.Code)
		}
	}
	return out
}

func lookupAppleRoleDefinition(code string) (appleRoleDefinition, bool) {
	upper := strings.ToUpper(strings.TrimSpace(code))
	for _, r := range appleRoleDefinitions {
		if r.Code == upper {
			return r, true
		}
	}
	return appleRoleDefinition{}, false
}

func isAppleAPIKeyRoleIdentifier(role string) bool {
	if role == "" {
		return false
	}
	for i := range len(role) {
		c := role[i]
		if c >= 'A' && c <= 'Z' {
			continue
		}
		if i > 0 && (c == '_' || (c >= '0' && c <= '9')) {
			continue
		}
		return false
	}
	return true
}

func normalizeAppleTeamAPIKeyRole(raw string, warnFn func(string, ...any)) (string, error) {
	role := strings.ToUpper(strings.TrimSpace(raw))
	if role == "" {
		return "", errors.New("-role is required")
	}
	if !isAppleAPIKeyRoleIdentifier(role) {
		return "", errors.New("-role must be a role identifier such as APP_MANAGER or ADMIN (letters, digits and underscores; case-insensitive)")
	}
	if def, ok := lookupAppleRoleDefinition(role); ok {
		if !def.TeamKeySelectable {
			return "", fmt.Errorf("-role %s is not a selectable team API key role (choose one of: %s)",
				role, strings.Join(selectableAppleTeamKeyRoles(), ", "))
		}
		return role, nil
	}
	if warnFn != nil {
		warnFn("-role %s is not a documented team API key role; sending to App Store Connect", role)
	}
	return role, nil
}

func parseApplePublishSteps(raw string) ([]applePublishStep, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var out []applePublishStep
	seen := map[applePublishStep]bool{}
	for _, part := range splitList(raw) {
		norm := strings.ToLower(strings.TrimSpace(part))
		var step applePublishStep
		switch norm {
		case "upload", "uploads", "ios", "macos", "builds":
			step = applePublishStepUploads
		case "metadata", "listings", "games", "store":
			step = applePublishStepMetadata
		case "signing", "signing_assets", "signing-assets", "certificates", "profiles":
			step = applePublishStepSigning
		case "sales", "sales_reports", "sales-reports", "analytics":
			step = applePublishStepSales
		case "finance", "financial", "financial_reports", "financial-reports":
			step = applePublishStepFinance
		case "reviews", "customer_reviews", "customer-reviews":
			step = applePublishStepReviews
		case "marketing":
			step = applePublishStepMarketing
		default:
			return nil, fmt.Errorf("unknown publish step %q (use uploads, metadata, signing, sales, finance, reviews or marketing)", part)
		}
		if !seen[step] {
			seen[step] = true
			out = append(out, step)
		}
	}
	return out, nil
}

func appleRolesCapabilities(roles []string) []string {
	seen := map[string]bool{}
	var labels []string
	for _, r := range roles {
		def, ok := lookupAppleRoleDefinition(r)
		if !ok {
			continue
		}
		for _, capID := range def.Capabilities {
			if seen[capID] {
				continue
			}
			seen[capID] = true
			if label := appleCapabilityLabels[capID]; label != "" {
				labels = append(labels, label)
			} else {
				labels = append(labels, capID)
			}
		}
	}
	return labels
}

func formatRoleList(roles []string) string {
	switch len(roles) {
	case 0:
		return ""
	case 1:
		return roles[0]
	case 2:
		return roles[0] + " or " + roles[1]
	default:
		return strings.Join(roles[:len(roles)-1], ", ") + " or " + roles[len(roles)-1]
	}
}

// checkAppleAPIKeyRolesForSteps verifies that an API key is active and holds a
// role permitted for every requested publish step.
func checkAppleAPIKeyRolesForSteps(lookup *appleAPIKeyRoleLookup, steps []applePublishStep) error {
	if lookup == nil {
		return errors.New("API key role lookup returned no result")
	}
	if !lookup.Active {
		return fmt.Errorf("App Store Connect API key %s is revoked (inactive)", lookup.KeyID)
	}
	if len(steps) == 0 {
		return nil
	}
	normalizedRoles := make([]string, 0, len(lookup.Roles))
	for _, r := range lookup.Roles {
		if u := strings.ToUpper(strings.TrimSpace(r)); u != "" {
			normalizedRoles = append(normalizedRoles, u)
		}
	}
	haveLabel := "none"
	if len(normalizedRoles) > 0 {
		haveLabel = strings.Join(normalizedRoles, ", ")
	}
	var missing []string
	for _, step := range steps {
		req, ok := appleStepRequirements[step]
		if !ok {
			return fmt.Errorf("unknown publish step %q", step)
		}
		allowed := false
		for _, r := range normalizedRoles {
			if slices.Contains(req.AllowedRoles, r) {
				allowed = true
				break
			}
		}
		if !allowed {
			missing = append(missing, fmt.Sprintf("%s requires %s", step, formatRoleList(req.TeamRoles)))
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("App Store Connect API key %s (role: %s) lacks the role needed for %s",
			lookup.KeyID, haveLabel, strings.Join(missing, "; "))
	}
	return nil
}

// configuredAppStoreKeyID returns the API key ID configured in NSGO_APP_STORE_KEY_ID
// or NSGO_NOTARY_KEY_ID, matching appStoreCredentialsFromEnv's precedence.
func configuredAppStoreKeyID() (keyID, envName string, err error) {
	if strings.TrimSpace(os.Getenv(appStoreKeyEnv[0])) != "" || strings.TrimSpace(os.Getenv(appStoreKeyEnv[1])) != "" {
		if id := strings.TrimSpace(os.Getenv(appStoreKeyEnv[1])); id != "" {
			return id, appStoreKeyEnv[1], nil
		}
	}
	if id := strings.TrimSpace(os.Getenv(notaryKeyEnv[1])); id != "" {
		return id, notaryKeyEnv[1], nil
	}
	return "", "", fmt.Errorf("App Store Connect API key ID missing: pass -key-id or set %s (or %s)", appStoreKeyEnv[1], notaryKeyEnv[1])
}

type appleAPIKeyRoleCheckOptions struct {
	keyID             string
	steps             []applePublishStep
	appleID           string
	appleProvider     string
	refuseSwitchUnder string

	webClient  *appleWebClient
	webOptions appleWebClientOptions
}

func resolveAppleWebClientForCommand(ctx context.Context, appleID, appleProvider, refuseSwitchUnder string, injected *appleWebClient, opts appleWebClientOptions) (*appleWebClient, *appleWebAuthSession, error) {
	return openAppleWebClient(ctx, injected, appleWebClientRequest{
		AppleID:           appleID,
		Provider:          appleProvider,
		RefuseSwitchUnder: refuseSwitchUnder,
		Options:           opts,
	})
}

// verifyConfiguredAppleAPIKeyRole looks up the configured API key's exact role
// through a cached Apple web session and verifies it satisfies opts.steps.
func verifyConfiguredAppleAPIKeyRole(ctx context.Context, opts appleAPIKeyRoleCheckOptions) (*appleAPIKeyRoleLookup, error) {
	keyID := strings.TrimSpace(opts.keyID)
	if keyID == "" {
		var err error
		keyID, _, err = configuredAppStoreKeyID()
		if err != nil {
			return nil, err
		}
	}
	client, _, err := resolveAppleWebClientForCommand(ctx, opts.appleID, opts.appleProvider, opts.refuseSwitchUnder, opts.webClient, opts.webOptions)
	if err != nil {
		return nil, err
	}
	lookup, err := client.lookupAPIKeyRoles(ctx, keyID)
	if err != nil {
		return nil, err
	}
	if err := checkAppleAPIKeyRolesForSteps(lookup, opts.steps); err != nil {
		return lookup, err
	}
	return lookup, nil
}

// --- Safe P8 file path validation and atomic reservation ---

// validateAPIKeyOutputPath ensures the destination file path for a one-time .p8
// key is a new file strictly outside any NSGo project or Git repository.
func validateAPIKeyOutputPath(rawPath string) (absPath, parentDir, fileName string, err error) {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" {
		return "", "", "", errors.New("-output is required (choose a .p8 file path outside the project)")
	}
	if strings.HasSuffix(rawPath, "/") || strings.HasSuffix(rawPath, string(filepath.Separator)) {
		return "", "", "", fmt.Errorf("-output %q must be a file path, not a directory", rawPath)
	}
	absPath, err = filepath.Abs(rawPath)
	if err != nil {
		return "", "", "", fmt.Errorf("-output: %w", err)
	}
	fileName = filepath.Base(absPath)
	if fileName == "" || fileName == "." || fileName == ".." || fileName == string(filepath.Separator) {
		return "", "", "", fmt.Errorf("-output %q must name a file", rawPath)
	}
	parentDir = filepath.Dir(absPath)

	if err := rejectProjectOrRepoPath(parentDir); err != nil {
		return "", "", "", err
	}
	if _, statErr := os.Lstat(absPath); statErr == nil {
		return "", "", "", fmt.Errorf("-output %q already exists; refusing to overwrite an existing file", absPath)
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return "", "", "", fmt.Errorf("-output %q: %w", absPath, statErr)
	}
	return absPath, parentDir, fileName, nil
}

func rejectProjectOrRepoPath(dir string) error {
	if err := checkAncestorsOutsideProject(dir); err != nil {
		return err
	}
	if resolved := resolveDeepestExistingDir(dir); resolved != "" && resolved != dir {
		if err := checkAncestorsOutsideProject(resolved); err != nil {
			return err
		}
	}
	return nil
}

func resolveDeepestExistingDir(dir string) string {
	cur := filepath.Clean(dir)
	for {
		if info, err := os.Lstat(cur); err == nil {
			if info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				if real, err := filepath.EvalSymlinks(cur); err == nil {
					return real
				}
			}
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

func checkAncestorsOutsideProject(dir string) error {
	cur := filepath.Clean(dir)
	for {
		if _, err := os.Stat(filepath.Join(cur, "nsgo.yaml")); err == nil {
			return fmt.Errorf("refusing to write private key inside an NSGo project (%s); choose a path outside the project", cur)
		}
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return fmt.Errorf("refusing to write private key inside a Git repository (%s); choose a path outside the repository", cur)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return nil
		}
		cur = parent
	}
}

func reserveAPIKeyOutputFile(parentDir, fileName string) (*os.Root, *os.File, error) {
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		return nil, nil, fmt.Errorf("create output directory %q: %w", parentDir, err)
	}
	if err := rejectProjectOrRepoPath(parentDir); err != nil {
		return nil, nil, err
	}
	root, err := os.OpenRoot(parentDir)
	if err != nil {
		return nil, nil, fmt.Errorf("open output directory %q: %w", parentDir, err)
	}
	f, err := root.OpenFile(fileName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		root.Close()
		return nil, nil, err
	}
	return root, f, nil
}

// --- CLI: nsgo publish apple api-keys list|create|revoke|check ---

func publishAppleAPIKeys(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("publish apple api-keys: use list, create, revoke or check")
	}
	switch sub, rest := args[0], args[1:]; sub {
	case "list":
		return publishAppleAPIKeysList(ctx, rest, appleWebClientOptions{}, os.Stdout)
	case "create":
		return publishAppleAPIKeysCreate(ctx, rest, appleWebClientOptions{}, os.Stdout)
	case "revoke":
		return publishAppleAPIKeysRevoke(ctx, rest, appleWebClientOptions{}, os.Stdout)
	case "check":
		return publishAppleAPIKeysCheck(ctx, rest, appleWebClientOptions{}, os.Stdout)
	default:
		return fmt.Errorf("publish apple api-keys: unknown subcommand %q (use list, create, revoke or check)", sub)
	}
}

func publishAppleAPIKeysList(ctx context.Context, args []string, opts appleWebClientOptions, out io.Writer) error {
	fs := flag.NewFlagSet("publish apple api-keys list", flag.ExitOnError)
	kind := fs.String("type", "all", "API key `type` to list: all, team or individual")
	appleID := fs.String("apple-id", "", "Apple ID `email` (default: NSGO_APPLE_ID or last cached session)")
	provider := fs.String("provider", "", "App Store Connect `provider` ID or public provider ID (default: NSGO_APPLE_PROVIDER)")
	if err := parseCommand(fs, args, 0); err != nil {
		return err
	}
	normKind := strings.ToLower(strings.TrimSpace(*kind))
	if normKind != "all" && normKind != appleAPIKeyKindTeam && normKind != appleAPIKeyKindIndividual {
		return fmt.Errorf("publish apple api-keys list: -type must be all, team or individual (got %q)", *kind)
	}

	client, _, err := resolveAppleWebClientForCommand(ctx, *appleID, *provider, "", nil, opts)
	if err != nil {
		return err
	}
	var keys []appleAPIKeyListItem
	if normKind == "all" {
		keys, err = client.listAPIKeys(ctx)
	} else {
		keys, err = client.listAPIKeysByKind(ctx, normKind)
	}
	if err != nil {
		return err
	}
	if len(keys) == 0 {
		done("no App Store Connect API keys found")
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "KEY ID\tNAME\tKIND\tROLES\tSTATUS\tLAST USED")
	for _, k := range keys {
		status := "revoked"
		if k.Active {
			status = "active"
		}
		roles := strings.Join(k.Roles, ",")
		if roles == "" {
			roles = "-"
		}
		lastUsed := k.LastUsed
		if lastUsed == "" {
			lastUsed = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", k.KeyID, k.Name, k.Kind, roles, status, lastUsed)
	}
	return tw.Flush()
}

func publishAppleAPIKeysCreate(ctx context.Context, args []string, opts appleWebClientOptions, out io.Writer) error {
	fs := flag.NewFlagSet("publish apple api-keys create", flag.ExitOnError)
	name := fs.String("name", "", "API key `name` in App Store Connect")
	role := fs.String("role", "APP_MANAGER", "team API key `role` (e.g. APP_MANAGER, ADMIN, DEVELOPER, SALES, FINANCE, CUSTOMER_SUPPORT, MARKETING)")
	outputPath := fs.String("output", "", "file `path` outside the project to write the one-time .p8 private key (mode 0600)")
	appleID := fs.String("apple-id", "", "Apple ID `email` (default: NSGO_APPLE_ID or last cached session)")
	provider := fs.String("provider", "", "App Store Connect `provider` ID or public provider ID (default: NSGO_APPLE_PROVIDER)")
	if err := parseCommand(fs, args, 0); err != nil {
		return err
	}

	nameVal := strings.TrimSpace(*name)
	if nameVal == "" {
		return errors.New("publish apple api-keys create: -name is required")
	}
	roleVal, err := normalizeAppleTeamAPIKeyRole(*role, warn)
	if err != nil {
		return fmt.Errorf("publish apple api-keys create: %w", err)
	}
	absPath, parentDir, fileName, err := validateAPIKeyOutputPath(*outputPath)
	if err != nil {
		return fmt.Errorf("publish apple api-keys create: %w", err)
	}

	client, session, err := resolveAppleWebClientForCommand(ctx, *appleID, *provider, "", nil, opts)
	if err != nil {
		return err
	}

	created, err := client.createAPIKey(ctx, nameVal, roleVal)
	if err != nil {
		return err
	}

	root, reservedFile, err := reserveAPIKeyOutputFile(parentDir, fileName)
	if err != nil {
		return fmt.Errorf("API key %q (%s) was created, but %q could not be reserved before its one-time P8 download; the P8 was not downloaded: %w",
			nameVal, created.KeyID, absPath, err)
	}

	p8, err := client.downloadAPIKeyWithRetry(ctx, created.KeyID)
	if err != nil {
		_ = reservedFile.Close()
		removeErr := root.Remove(fileName)
		_ = root.Close()
		dlErr := fmt.Errorf("API key %q (%s) was created, but its one-time P8 could not be downloaded: %w",
			nameVal, created.KeyID, err)
		if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return errors.Join(dlErr, fmt.Errorf("remove empty reserved P8 file %q: %w", absPath, removeErr))
		}
		return dlErr
	}

	p8Out := append(bytes.Clone(p8), '\n')
	if _, err := reservedFile.Write(p8Out); err != nil {
		_ = reservedFile.Close()
		_ = root.Close()
		return fmt.Errorf("API key %q (%s) was created and its one-time P8 was downloaded, but writing %q failed; the P8 cannot be downloaded again: %w",
			nameVal, created.KeyID, absPath, err)
	}
	if err := reservedFile.Sync(); err != nil {
		_ = reservedFile.Close()
		_ = root.Close()
		return fmt.Errorf("API key %q (%s) was created and its one-time P8 was downloaded, but syncing %q failed; the P8 cannot be downloaded again: %w",
			nameVal, created.KeyID, absPath, err)
	}
	if err := reservedFile.Close(); err != nil {
		_ = root.Close()
		return fmt.Errorf("API key %q (%s) was created and its one-time P8 was downloaded, but closing %q failed: %w",
			nameVal, created.KeyID, absPath, err)
	}
	_ = root.Close()

	issuerID := strings.TrimSpace(created.IssuerID)
	roles := created.Roles
	if issuerID == "" {
		details, err := client.getAPIKey(ctx, created.KeyID)
		if err != nil {
			return fmt.Errorf("API key %q (%s) was created and its P8 was saved to %q, but the issuer ID could not be loaded: %w",
				nameVal, created.KeyID, absPath, err)
		}
		issuerID = strings.TrimSpace(details.IssuerID)
		if len(details.Roles) > 0 {
			roles = details.Roles
		}
	}
	if issuerID == "" {
		return fmt.Errorf("API key %q (%s) was created and its P8 was saved to %q, but App Store Connect did not return an issuer ID",
			nameVal, created.KeyID, absPath)
	}
	if len(roles) == 0 {
		roles = []string{roleVal}
	}
	if session != nil {
		_ = saveAppleWebAuthSession(ctx, session)
	}

	fmt.Fprintf(out, "%s=%s\n%s=%s\n%s=%s\n",
		appStoreKeyEnv[0], absPath,
		appStoreKeyEnv[1], created.KeyID,
		appStoreKeyEnv[2], issuerID,
	)
	done("created App Store Connect team API key %q (%s, role %s)", nameVal, created.KeyID, strings.Join(roles, ", "))
	detail("saved private key to %s (0600); keep it out of the repository and set the printed variables in CI", absPath)
	return nil
}

func publishAppleAPIKeysRevoke(ctx context.Context, args []string, opts appleWebClientOptions, _ io.Writer) error {
	fs := flag.NewFlagSet("publish apple api-keys revoke", flag.ExitOnError)
	keyID := fs.String("key-id", "", "API key `ID` to revoke")
	kind := fs.String("type", appleAPIKeyKindTeam, "API key `type`: team or individual")
	confirm := fs.Bool("confirm", false, "confirm revoking this API key")
	appleID := fs.String("apple-id", "", "Apple ID `email` (default: NSGO_APPLE_ID or last cached session)")
	provider := fs.String("provider", "", "App Store Connect `provider` ID or public provider ID (default: NSGO_APPLE_PROVIDER)")
	if err := parseCommand(fs, args, 0); err != nil {
		return err
	}

	resolvedKeyID := strings.TrimSpace(*keyID)
	if resolvedKeyID == "" {
		return errors.New("publish apple api-keys revoke: -key-id is required")
	}
	resolvedKind := strings.ToLower(strings.TrimSpace(*kind))
	if resolvedKind != appleAPIKeyKindTeam && resolvedKind != appleAPIKeyKindIndividual {
		return fmt.Errorf("publish apple api-keys revoke: -type must be team or individual (got %q)", *kind)
	}
	if !*confirm {
		return fmt.Errorf("publish apple api-keys revoke: pass -confirm to revoke API key %s", resolvedKeyID)
	}

	client, session, err := resolveAppleWebClientForCommand(ctx, *appleID, *provider, "", nil, opts)
	if err != nil {
		return err
	}

	before, err := client.listAPIKeysByKind(ctx, resolvedKind)
	if err != nil {
		return err
	}
	selected, err := findAppleAPIKeyForRevoke(before, resolvedKeyID, resolvedKind)
	if err != nil {
		return err
	}
	if !selected.Active {
		done("App Store Connect %s API key %s is already revoked", resolvedKind, resolvedKeyID)
		return nil
	}

	if err := client.revokeAPIKey(ctx, resolvedKeyID, resolvedKind); err != nil {
		if isUnknownAppleAPIKeyRevokeError(err) {
			return fmt.Errorf("revoke API key %s outcome is unknown; no automatic retry was sent: %w", resolvedKeyID, err)
		}
		return err
	}

	after, err := client.listAPIKeysByKind(ctx, resolvedKind)
	if err != nil {
		return fmt.Errorf("revoke API key %s outcome is unknown after post-state verification: %w", resolvedKeyID, err)
	}
	verified, err := findAppleAPIKeyForRevoke(after, resolvedKeyID, resolvedKind)
	if err != nil {
		return fmt.Errorf("revoke API key %s outcome is unknown after post-state verification: %w", resolvedKeyID, err)
	}
	if verified.Active {
		return fmt.Errorf("revoke API key %s outcome is unknown: key remains active after post-state verification", resolvedKeyID)
	}
	if session != nil {
		_ = saveAppleWebAuthSession(ctx, session)
	}
	done("revoked App Store Connect %s API key %s", resolvedKind, resolvedKeyID)
	return nil
}

func isUnknownAppleAPIKeyRevokeError(err error) bool {
	if apiErr, ok := errors.AsType[*appleWebAPIError](err); ok {
		return apiErr.Status >= http.StatusInternalServerError
	}
	return true
}

func findAppleAPIKeyForRevoke(keys []appleAPIKeyListItem, keyID, kind string) (appleAPIKeyListItem, error) {
	var selected appleAPIKeyListItem
	found := false
	for _, k := range keys {
		if strings.TrimSpace(k.KeyID) != keyID {
			continue
		}
		if strings.TrimSpace(k.Kind) != kind {
			return appleAPIKeyListItem{}, fmt.Errorf("API key %q was listed as type %q, not %q", keyID, k.Kind, kind)
		}
		if found {
			return appleAPIKeyListItem{}, fmt.Errorf("API key %q appeared more than once in the %s key list", keyID, kind)
		}
		selected = k
		found = true
	}
	if !found {
		return appleAPIKeyListItem{}, fmt.Errorf("API key %q of type %q was not found", keyID, kind)
	}
	return selected, nil
}

func publishAppleAPIKeysCheck(ctx context.Context, args []string, opts appleWebClientOptions, out io.Writer) error {
	fs := flag.NewFlagSet("publish apple api-keys check", flag.ExitOnError)
	keyID := fs.String("key-id", "", "API key `ID` to inspect (default: NSGO_APP_STORE_KEY_ID or NSGO_NOTARY_KEY_ID)")
	stepsFlag := fs.String("steps", "", "comma-separated publish `steps` to require: uploads, metadata, signing, sales, finance, reviews, marketing")
	appleID := fs.String("apple-id", "", "Apple ID `email` (default: NSGO_APPLE_ID or last cached session)")
	provider := fs.String("provider", "", "App Store Connect `provider` ID or public provider ID (default: NSGO_APPLE_PROVIDER)")
	if err := parseCommand(fs, args, 0); err != nil {
		return err
	}

	steps, err := parseApplePublishSteps(*stepsFlag)
	if err != nil {
		return fmt.Errorf("publish apple api-keys check: %w", err)
	}
	resolvedKeyID := strings.TrimSpace(*keyID)
	if resolvedKeyID == "" {
		resolvedKeyID, _, err = configuredAppStoreKeyID()
		if err != nil {
			return fmt.Errorf("publish apple api-keys check: %w", err)
		}
	}

	client, _, err := resolveAppleWebClientForCommand(ctx, *appleID, *provider, "", nil, opts)
	if err != nil {
		return err
	}
	lookup, err := client.lookupAPIKeyRoles(ctx, resolvedKeyID)
	if err != nil {
		return err
	}

	status := "revoked"
	if lookup.Active {
		status = "active"
	}
	fmt.Fprintf(out, "key_id: %s\n", lookup.KeyID)
	if lookup.Name != "" {
		fmt.Fprintf(out, "name: %s\n", lookup.Name)
	}
	fmt.Fprintf(out, "kind: %s\n", lookup.Kind)
	fmt.Fprintf(out, "status: %s\n", status)
	fmt.Fprintf(out, "roles: %s\n", strings.Join(lookup.Roles, ", "))
	fmt.Fprintf(out, "role_source: %s\n", lookup.RoleSource)
	if caps := appleRolesCapabilities(lookup.Roles); len(caps) > 0 {
		fmt.Fprintf(out, "capabilities: %s\n", strings.Join(caps, "; "))
	}

	if err := checkAppleAPIKeyRolesForSteps(lookup, steps); err != nil {
		return err
	}
	if len(steps) > 0 {
		stepNames := make([]string, len(steps))
		for i, s := range steps {
			stepNames[i] = string(s)
		}
		done("App Store Connect API key %s (%s) is valid for %s", lookup.KeyID, strings.Join(lookup.Roles, ", "), strings.Join(stepNames, ", "))
	} else {
		done("App Store Connect API key %s (%s) is active", lookup.KeyID, strings.Join(lookup.Roles, ", "))
	}
	return nil
}
