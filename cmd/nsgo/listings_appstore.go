package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const defaultAppStoreConnectBaseURL = "https://api.appstoreconnect.apple.com"

var (
	appStoreKeyEnv = [3]string{"NSGO_APP_STORE_KEY", "NSGO_APP_STORE_KEY_ID", "NSGO_APP_STORE_ISSUER"}
)

type appStoreClient struct {
	baseURL    string
	httpClient *http.Client
	tokenFunc  func(ctx context.Context) (string, error)
	now        func() time.Time
}

func (c *appStoreClient) currentTime() time.Time {
	if c != nil && c.now != nil {
		return c.now()
	}
	return time.Now()
}

func newAppStoreClientFromEnv() (*appStoreClient, error) {
	key, keyID, issuer, err := appStoreCredentialsFromEnv()
	if err != nil {
		return nil, err
	}
	privKey, err := loadECDSAPrivateKey(key)
	if err != nil {
		return nil, authError(storeTargetAppStore, fmt.Errorf("app store connect key: %w", err))
	}
	return &appStoreClient{
		baseURL:    defaultAppStoreConnectBaseURL,
		httpClient: &http.Client{Timeout: 60 * time.Second},
		tokenFunc: func(context.Context) (string, error) {
			return signAppStoreJWT(privKey, keyID, issuer, time.Now())
		},
	}, nil
}

func hasAppStoreCredentialsEnv() bool {
	return strings.TrimSpace(os.Getenv(appStoreKeyEnv[0])) != "" ||
		strings.TrimSpace(os.Getenv(notaryKeyEnv[0])) != ""
}

func appStoreCredentialsFromEnv() (key, keyID, issuer string, err error) {
	if v := strings.TrimSpace(os.Getenv(appStoreKeyEnv[0])); v != "" {
		keyID = strings.TrimSpace(os.Getenv(appStoreKeyEnv[1]))
		issuer = strings.TrimSpace(os.Getenv(appStoreKeyEnv[2]))
		if keyID == "" || issuer == "" {
			return "", "", "", authError(storeTargetAppStore, fmt.Errorf("%s requires %s and %s", appStoreKeyEnv[0], appStoreKeyEnv[1], appStoreKeyEnv[2]))
		}
		return v, keyID, issuer, nil
	}
	if v := strings.TrimSpace(os.Getenv(notaryKeyEnv[0])); v != "" {
		keyID = strings.TrimSpace(os.Getenv(notaryKeyEnv[1]))
		issuer = strings.TrimSpace(os.Getenv(notaryKeyEnv[2]))
		if keyID == "" || issuer == "" {
			return "", "", "", authError(storeTargetAppStore, fmt.Errorf("%s requires %s and %s", notaryKeyEnv[0], notaryKeyEnv[1], notaryKeyEnv[2]))
		}
		return v, keyID, issuer, nil
	}
	return "", "", "", authError(storeTargetAppStore, fmt.Errorf("App Store Connect credentials missing: set %s, %s and %s (or %s, %s and %s)",
		appStoreKeyEnv[0], appStoreKeyEnv[1], appStoreKeyEnv[2],
		notaryKeyEnv[0], notaryKeyEnv[1], notaryKeyEnv[2]))
}

func loadECDSAPrivateKey(keyOrPath string) (*ecdsa.PrivateKey, error) {
	var pemBytes []byte
	if strings.Contains(keyOrPath, "-----BEGIN") {
		pemBytes = []byte(keyOrPath)
	} else {
		var err error
		pemBytes, err = os.ReadFile(keyOrPath)
		if err != nil {
			if looksLikeCredentialSecret(keyOrPath) {
				if pathErr, ok := errors.AsType[*os.PathError](err); ok {
					err = pathErr.Err
				}
			}
			return nil, err
		}
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("not a valid PEM private key")
	}
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		ec, ok := k.(*ecdsa.PrivateKey)
		if !ok {
			return nil, errors.New("expected an ECDSA P-256 private key")
		}
		if ec.Curve != elliptic.P256() {
			return nil, errors.New("expected an ECDSA P-256 private key")
		}
		return ec, nil
	}
	ec, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	if ec.Curve != elliptic.P256() {
		return nil, errors.New("expected an ECDSA P-256 private key")
	}
	return ec, nil
}

// signAppStoreJWT signs an ES256 JWT for App Store Connect API v1.
func signAppStoreJWT(key *ecdsa.PrivateKey, keyID, issuer string, now time.Time) (string, error) {
	headerBytes, err := json.Marshal(map[string]string{
		"alg": "ES256",
		"kid": keyID,
		"typ": "JWT",
	})
	if err != nil {
		return "", err
	}
	claimsBytes, err := json.Marshal(map[string]any{
		"iss": issuer,
		"iat": now.Unix(),
		"exp": now.Add(15 * time.Minute).Unix(),
		"aud": "appstoreconnect-v1",
	})
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	signingInput := enc.EncodeToString(headerBytes) + "." + enc.EncodeToString(claimsBytes)
	digest := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signingInput + "." + enc.EncodeToString(sig), nil
}

func (c *appStoreClient) client() *http.Client {
	if c.httpClient != nil {
		return c.httpClient
	}
	return http.DefaultClient
}

func (c *appStoreClient) base() string {
	if c.baseURL != "" {
		return strings.TrimRight(c.baseURL, "/")
	}
	return defaultAppStoreConnectBaseURL
}

func (c *appStoreClient) doJSON(ctx context.Context, method, path string, reqBody, respBody any) error {
	return c.doAccept(ctx, method, path, "application/json", reqBody, respBody)
}

func (c *appStoreClient) doAccept(ctx context.Context, method, path, accept string, reqBody, respBody any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		data, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base()+path, bodyReader)
	if err != nil {
		return err
	}
	if accept == "" {
		accept = "application/json"
	}
	req.Header.Set("Accept", accept)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.tokenFunc != nil {
		token, err := c.tokenFunc(ctx)
		if err != nil {
			wrapped := fmt.Errorf("App Store Connect auth: %w", err)
			if isNetworkError(err) {
				return networkError(storeTargetAppStore, wrapped)
			}
			return authError(storeTargetAppStore, wrapped)
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		wrapped := fmt.Errorf("App Store Connect %s %s: %w", method, path, err)
		if errors.Is(err, context.Canceled) {
			return wrapped
		}
		return networkError(storeTargetAppStore, wrapped)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		wrapped := fmt.Errorf("App Store Connect %s %s: %w", method, path, err)
		if errors.Is(err, context.Canceled) {
			return wrapped
		}
		return networkError(storeTargetAppStore, wrapped)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseAppStoreError(method, path, resp.StatusCode, raw)
	}
	if respBody != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, respBody); err != nil {
			return fmt.Errorf("App Store Connect %s %s: decode response: %w", method, path, err)
		}
	}
	return nil
}

// appStoreError is a non-2xx App Store Connect API response.
type appStoreError struct {
	Method, Path string
	StatusCode   int
	Code         string
	Title        string
	Detail       string
	Parts        []string
	Body         string
}

func (e *appStoreError) Error() string {
	what := fmt.Sprintf("App Store Connect %s %s (HTTP %d)", e.Method, e.Path, e.StatusCode)
	if e.StatusCode == http.StatusUnauthorized || e.StatusCode == http.StatusForbidden {
		what = fmt.Sprintf("App Store Connect refused the API key for %s %s (HTTP %d), check the key ID, issuer and the key's access to the app", e.Method, e.Path, e.StatusCode)
	}
	if len(e.Parts) > 0 {
		return fmt.Sprintf("%s: %s", what, strings.Join(e.Parts, "; "))
	}
	if e.Body != "" {
		return fmt.Sprintf("%s: %s", what, e.Body)
	}
	return what
}

func formatAppStoreErrorItem(item appStoreAPIErrorItem) string {
	var fields []string
	for _, s := range []string{item.Code, item.Title, item.Detail} {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			fields = append(fields, trimmed)
		}
	}
	return strings.Join(fields, ": ")
}

func appendAppStoreErrorParts(parts *[]string, item appStoreAPIErrorItem, depth int) {
	if msg := formatAppStoreErrorItem(item); msg != "" {
		*parts = append(*parts, msg)
	}
	if item.Meta == nil || len(item.Meta.AssociatedErrors) == 0 || depth >= 4 {
		return
	}
	for _, resource := range sortedMapKeys(item.Meta.AssociatedErrors) {
		for _, assoc := range item.Meta.AssociatedErrors[resource] {
			if msg := formatAppStoreErrorItem(assoc); msg != "" {
				*parts = append(*parts, fmt.Sprintf("associated %s: %s", resource, msg))
			}
			if assoc.Meta != nil && len(assoc.Meta.AssociatedErrors) > 0 && depth+1 < 4 {
				appendAppStoreErrorParts(parts, appStoreAPIErrorItem{Meta: assoc.Meta}, depth+1)
			}
		}
	}
}

func parseAppStoreError(method, path string, status int, raw []byte) error {
	e := &appStoreError{
		Method:     method,
		Path:       path,
		StatusCode: status,
		Body:       strings.TrimSpace(string(raw)),
	}
	var payload struct {
		Errors []appStoreAPIErrorItem `json:"errors"`
	}
	if err := json.Unmarshal(raw, &payload); err == nil && len(payload.Errors) > 0 {
		e.Code = payload.Errors[0].Code
		e.Title = payload.Errors[0].Title
		e.Detail = payload.Errors[0].Detail
		parts := make([]string, 0, len(payload.Errors))
		for _, item := range payload.Errors {
			appendAppStoreErrorParts(&parts, item, 0)
		}
		e.Parts = parts
		if agreementErr := classifyAppStoreAgreementError(method, path, status, payload.Errors, strings.Join(parts, "; ")); agreementErr != nil {
			return agreementErr
		}
	}
	return e
}

type ascRawRelationship struct {
	Data json.RawMessage `json:"data,omitempty"`
}

type ascResource struct {
	Type          string                        `json:"type"`
	ID            string                        `json:"id,omitempty"`
	Attributes    map[string]any                `json:"attributes,omitempty"`
	Relationships map[string]ascRawRelationship `json:"relationships,omitempty"`
}

type ascListResponse struct {
	Data  []ascResource `json:"data"`
	Links struct {
		Next string `json:"next,omitempty"`
	} `json:"links"`
}

// listAll fetches all pages of an App Store Connect collection endpoint,
// ensuring pagination links stay on the client's configured host.
func (c *appStoreClient) listAll(ctx context.Context, path string) ([]ascResource, error) {
	const maxPages = 100
	baseURL, err := url.Parse(c.base())
	if err != nil {
		return nil, err
	}
	var out []ascResource
	next := path
	for range maxPages {
		var resp ascListResponse
		if err := c.doJSON(ctx, http.MethodGet, next, nil, &resp); err != nil {
			return nil, err
		}
		out = append(out, resp.Data...)
		if strings.TrimSpace(resp.Links.Next) == "" {
			return out, nil
		}
		nextPath, err := resolveASCNextPath(baseURL, resp.Links.Next)
		if err != nil {
			return nil, err
		}
		next = nextPath
	}
	return nil, fmt.Errorf("App Store Connect %s exceeded %d pagination pages", path, maxPages)
}

func resolveASCNextPath(base *url.URL, rawNext string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawNext))
	if err != nil {
		return "", fmt.Errorf("App Store Connect returned invalid pagination link %q: %w", rawNext, err)
	}
	if u.IsAbs() {
		if !strings.EqualFold(u.Scheme, base.Scheme) || !strings.EqualFold(u.Host, base.Host) {
			return "", fmt.Errorf("App Store Connect pagination link %q points outside %s", rawNext, base.Host)
		}
		return u.RequestURI(), nil
	}
	if !strings.HasPrefix(u.Path, "/") {
		return "", fmt.Errorf("App Store Connect returned relative pagination link %q", rawNext)
	}
	return u.RequestURI(), nil
}

type ascSingleResponse struct {
	Data ascResource `json:"data"`
}

type ascUploadOperation struct {
	Method         string `json:"method"`
	URL            string `json:"url"`
	Length         int64  `json:"length"`
	Offset         int64  `json:"offset"`
	RequestHeaders []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"requestHeaders"`
}

// uploadAppStoreListingsResult uploads all localized metadata, screenshots and previews
// to App Store Connect API v1.
func uploadAppStoreListingsResult(ctx context.Context, listings *storeListings, client *appStoreClient) (appStoreListingsResult, error) {
	if client == nil {
		var err error
		client, err = newAppStoreClientFromEnv()
		if err != nil {
			return appStoreListingsResult{}, err
		}
	}
	platform, ok := normalizeAppStorePlatform(listings.Manifest.AppStore.Platform)
	if !ok {
		return appStoreListingsResult{}, validationError(fmt.Errorf("unsupported App Store platform %q", listings.Manifest.AppStore.Platform))
	}

	appID, err := client.resolveAppID(ctx, listings.Manifest.AppStore.AppID, listings.Manifest.AppStore.BundleID)
	if err != nil {
		return appStoreListingsResult{}, err
	}

	versions, err := client.listAppStoreVersions(ctx, appID, platform)
	if err != nil {
		return appStoreListingsResult{}, err
	}
	verRes := resolveAppStoreVersionFromList(versions, listings.Manifest.AppStore.Version)

	// Preflight phased release state before any writes when phased_release is configured.
	var (
		existingPhased *appStorePhasedRelease
		phasedOp       phasedReleaseSyncOp
	)
	if listings.Manifest.AppStore.PhasedRelease != nil {
		wantPhased := *listings.Manifest.AppStore.PhasedRelease
		if verRes.Version != nil {
			existingPhased, err = client.getPhasedRelease(ctx, verRes.Version.ID)
			if err != nil {
				return appStoreListingsResult{}, err
			}
			phasedOp, err = planAppStorePhasedReleaseSync(*verRes.Version, existingPhased, wantPhased)
			if err != nil {
				return appStoreListingsResult{}, err
			}
		} else if wantPhased {
			phasedOp = phasedSyncCreate
		}
	}

	// Plan availability and pricing read-only before any write so an unknown
	// territory or unresolvable price point fails before modifying App Store Connect.
	var pricingPlan *appStorePricingPlan
	if listings.AppStorePricing != nil {
		var planErr error
		pricingPlan, planErr = client.planAppStorePricing(ctx, appID, listings.AppStorePricing, false)
		if planErr != nil {
			return appStoreListingsResult{}, planErr
		}
	}
	if pricingPlan != nil {
		if err := client.applyAppStorePricing(ctx, pricingPlan); err != nil {
			return appStoreListingsResult{}, err
		}
	}

	// 1. Update appInfo categories (when configured) and appInfoLocalizations (name, subtitle, privacyPolicyUrl).
	appInfoID, err := client.resolveAppInfoID(ctx, appID)
	if err != nil {
		return appStoreListingsResult{}, err
	}
	if err := client.updateAppInfoCategories(ctx, appInfoID, listings.Manifest.AppStore.PrimaryCategory, listings.Manifest.AppStore.SecondaryCategory); err != nil {
		return appStoreListingsResult{}, err
	}
	existingInfoLocs, err := client.listLocalizations(ctx, fmt.Sprintf("/v1/appInfos/%s/appInfoLocalizations", url.PathEscape(appInfoID)))
	if err != nil {
		return appStoreListingsResult{}, err
	}
	for _, loc := range listings.Locales {
		a := loc.AppStore
		attrs := map[string]any{
			"name": a.Title,
		}
		if a.Subtitle != "" {
			attrs["subtitle"] = a.Subtitle
		}
		if a.PrivacyPolicyURL != "" {
			attrs["privacyPolicyUrl"] = a.PrivacyPolicyURL
		}
		if locID, ok := existingInfoLocs[a.Locale]; ok {
			body := map[string]any{
				"data": map[string]any{
					"type":       "appInfoLocalizations",
					"id":         locID,
					"attributes": attrs,
				},
			}
			if err := client.doJSON(ctx, http.MethodPatch, "/v1/appInfoLocalizations/"+url.PathEscape(locID), body, nil); err != nil {
				return appStoreListingsResult{}, err
			}
		} else {
			attrs["locale"] = a.Locale
			body := map[string]any{
				"data": map[string]any{
					"type":       "appInfoLocalizations",
					"attributes": attrs,
					"relationships": map[string]any{
						"appInfo": map[string]any{
							"data": map[string]string{"type": "appInfos", "id": appInfoID},
						},
					},
				},
			}
			if err := client.doJSON(ctx, http.MethodPost, "/v1/appInfoLocalizations", body, nil); err != nil {
				return appStoreListingsResult{}, err
			}
		}
	}

	// 2. Resolve or create appStoreVersion and apply phased release if configured.
	var versionID string
	if verRes.Version != nil {
		versionID = verRes.Version.ID
		if verRes.RenameFrom != "" {
			note("reusing existing App Store %s version %s (%s) and updating version string to %s",
				platform, verRes.RenameFrom, versionID, listings.Manifest.AppStore.Version)
			if err := client.updateAppStoreVersion(ctx, versionID, listings.Manifest.AppStore.Version, listings.Manifest.AppStore.Copyright); err != nil {
				return appStoreListingsResult{}, err
			}
		} else if err := client.updateVersionCopyright(ctx, versionID, listings.Manifest.AppStore.Copyright); err != nil {
			return appStoreListingsResult{}, err
		}
	} else {
		versionID, err = client.createVersion(ctx, appID, platform, listings.Manifest.AppStore.Version, listings.Manifest.AppStore.Copyright)
		if err != nil {
			return appStoreListingsResult{}, err
		}
	}
	switch phasedOp {
	case phasedSyncCreate:
		if _, err := client.createPhasedRelease(ctx, versionID, phasedReleaseInactive); err != nil {
			return appStoreListingsResult{}, err
		}
	case phasedSyncDelete:
		if err := client.deletePhasedRelease(ctx, existingPhased.ID); err != nil {
			return appStoreListingsResult{}, err
		}
	}

	// 3. Update appStoreVersionLocalizations (description, keywords, whatsNew, promotionalText, supportUrl, marketingUrl).
	existingVerLocs, err := client.listLocalizations(ctx, fmt.Sprintf("/v1/appStoreVersions/%s/appStoreVersionLocalizations", url.PathEscape(versionID)))
	if err != nil {
		return appStoreListingsResult{}, err
	}
	omitWhatsNew := verRes.IsInitialRelease
	if omitWhatsNew && hasAppStoreReleaseNotes(listings) {
		warn("App Store %s has no prior released version; omitting whatsNew (release_notes) on initial release", platform)
	}
	locales := make([]string, 0, len(listings.Locales))
	for _, loc := range listings.Locales {
		a := loc.AppStore
		locales = append(locales, a.Locale)
		attrs := map[string]any{
			"description": a.Description,
			"supportUrl":  a.SupportURL,
		}
		if a.Keywords != "" {
			attrs["keywords"] = a.Keywords
		}
		if a.ReleaseNotes != "" && !omitWhatsNew {
			attrs["whatsNew"] = a.ReleaseNotes
		}
		if a.PromotionalText != "" {
			attrs["promotionalText"] = a.PromotionalText
		}
		if a.MarketingURL != "" {
			attrs["marketingUrl"] = a.MarketingURL
		}

		var verLocID string
		if id, ok := existingVerLocs[a.Locale]; ok {
			verLocID = id
			if err := client.patchVersionLocalization(ctx, verLocID, attrs, &omitWhatsNew); err != nil {
				return appStoreListingsResult{}, err
			}
		} else {
			attrs["locale"] = a.Locale
			verLocID, err = client.createVersionLocalization(ctx, versionID, attrs, &omitWhatsNew)
			if err != nil {
				return appStoreListingsResult{}, err
			}
		}

		// 4. Upload screenshots for this localization.
		if len(a.Screenshots) > 0 {
			if err := client.uploadScreenshots(ctx, a.Locale, verLocID, a.Screenshots); err != nil {
				return appStoreListingsResult{}, fmt.Errorf("%s screenshots: %w", a.Locale, err)
			}
		}
		// 5. Upload app previews for this localization.
		if len(a.Previews) > 0 {
			if err := client.uploadPreviews(ctx, a.Locale, verLocID, a.Previews); err != nil {
				return appStoreListingsResult{}, fmt.Errorf("%s previews: %w", a.Locale, err)
			}
		}
	}
	// 6. Sync App Clip default experience and optional advanced experiences on iOS.
	if platform == "IOS" && listings.hasAppClip() {
		if err := client.syncAppClip(ctx, appID, versionID, listings); err != nil {
			return appStoreListingsResult{}, err
		}
	}
	return appStoreListingsResult{
		AppID:     appID,
		BundleID:  listings.Manifest.AppStore.BundleID,
		Platform:  platform,
		Version:   listings.Manifest.AppStore.Version,
		AppInfoID: appInfoID,
		VersionID: versionID,
		Locales:   locales,
	}, nil
}

func (c *appStoreClient) resolveAppInfoID(ctx context.Context, appID string) (string, error) {
	var resp ascListResponse
	if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/apps/%s/appInfos", url.PathEscape(appID)), nil, &resp); err != nil {
		return "", err
	}
	if len(resp.Data) == 0 {
		return "", fmt.Errorf("App Store Connect: app %s has no appInfos", appID)
	}
	for _, info := range resp.Data {
		if state, _ := info.Attributes["appStoreState"].(string); state == "PREPARE_FOR_SUBMISSION" {
			return info.ID, nil
		}
	}
	return resp.Data[0].ID, nil
}

func (c *appStoreClient) updateAppInfoCategories(ctx context.Context, appInfoID, primary, secondary string) error {
	primary = strings.TrimSpace(primary)
	secondary = strings.TrimSpace(secondary)
	if primary == "" && secondary == "" {
		return nil
	}
	rels := map[string]any{}
	if primary != "" {
		rels["primaryCategory"] = map[string]any{
			"data": map[string]string{"type": "appCategories", "id": primary},
		}
	}
	if secondary != "" {
		rels["secondaryCategory"] = map[string]any{
			"data": map[string]string{"type": "appCategories", "id": secondary},
		}
	}
	body := map[string]any{
		"data": map[string]any{
			"type":          "appInfos",
			"id":            appInfoID,
			"relationships": rels,
		},
	}
	return c.doJSON(ctx, http.MethodPatch, "/v1/appInfos/"+url.PathEscape(appInfoID), body, nil)
}

func (c *appStoreClient) listLocalizations(ctx context.Context, path string) (map[string]string, error) {
	var resp ascListResponse
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(resp.Data))
	for _, item := range resp.Data {
		if locale, _ := item.Attributes["locale"].(string); locale != "" {
			out[locale] = item.ID
		}
	}
	return out, nil
}

// appStoreVersionResolution summarizes how a desired versionString maps onto
// an app's existing App Store Connect versions for a platform.
type appStoreVersionResolution struct {
	Version          *appStoreVersion // exact match or reusable PREPARE_FOR_SUBMISSION version; nil means create new
	RenameFrom       string           // prior versionString when reusing a PREPARE_FOR_SUBMISSION version with a different string
	IsInitialRelease bool             // true when the app has no previously released version for this platform
}

func (c *appStoreClient) listAppStoreVersions(ctx context.Context, appID, platform string) ([]appStoreVersion, error) {
	q := fmt.Sprintf("/v1/apps/%s/appStoreVersions?filter[platform]=%s&limit=200",
		url.PathEscape(appID), url.QueryEscape(platform))
	items, err := c.listAll(ctx, q)
	if err != nil {
		return nil, err
	}
	out := make([]appStoreVersion, 0, len(items))
	for _, item := range items {
		p := strings.ToUpper(strings.TrimSpace(ascResAttrString(item, "platform")))
		if p == "" {
			p = platform
		}
		out = append(out, appStoreVersion{
			ID:              item.ID,
			Platform:        p,
			VersionString:   strings.TrimSpace(ascResAttrString(item, "versionString")),
			AppStoreState:   strings.ToUpper(strings.TrimSpace(ascResAttrString(item, "appStoreState"))),
			AppVersionState: strings.ToUpper(strings.TrimSpace(ascResAttrString(item, "appVersionState"))),
			ReleaseType:     strings.ToUpper(strings.TrimSpace(ascResAttrString(item, "releaseType"))),
			Copyright:       strings.TrimSpace(ascResAttrString(item, "copyright")),
		})
	}
	return out, nil
}

func resolveAppStoreVersionFromList(versions []appStoreVersion, wantVersion string) appStoreVersionResolution {
	wantVersion = strings.TrimSpace(wantVersion)
	var res appStoreVersionResolution

	// 1. Prefer an exact versionString match.
	for i := range versions {
		if wantVersion != "" && versions[i].VersionString == wantVersion {
			v := versions[i]
			res.Version = &v
			break
		}
	}
	// 2. Otherwise reuse an existing editable PREPARE_FOR_SUBMISSION version
	// (Apple permits only one editable version per platform and rejects POST with 409).
	if res.Version == nil {
		for i := range versions {
			if versions[i].state() == "PREPARE_FOR_SUBMISSION" {
				v := versions[i]
				res.Version = &v
				if v.VersionString != "" && wantVersion != "" && v.VersionString != wantVersion {
					res.RenameFrom = v.VersionString
				}
				break
			}
		}
	}
	// 3. Preserve compatibility with minimal unattributed stub responses.
	if res.Version == nil && len(versions) == 1 && versions[0].VersionString == "" && versions[0].state() == "" {
		v := versions[0]
		res.Version = &v
	}

	// Determine whether this platform has any previously released version.
	if len(versions) == 0 {
		res.IsInitialRelease = true
		return res
	}
	currentID := ""
	if res.Version != nil {
		currentID = res.Version.ID
	}
	hasStateInfo := false
	for _, v := range versions {
		st := v.state()
		if st != "" {
			hasStateInfo = true
		}
		if v.ID == currentID {
			continue
		}
		if isReleasedAppStoreVersionState(st) {
			return res
		}
	}
	if hasStateInfo {
		res.IsInitialRelease = true
	}
	return res
}

func hasAppStoreReleaseNotes(listings *storeListings) bool {
	if listings == nil {
		return false
	}
	for _, loc := range listings.Locales {
		if loc.AppStore.ReleaseNotes != "" {
			return true
		}
	}
	return false
}

func isWhatsNewUneditableError(err error) bool {
	ascErr, ok := errors.AsType[*appStoreError](err)
	if !ok || ascErr.StatusCode != http.StatusConflict {
		return false
	}
	msg := strings.ToLower(ascErr.Error())
	return strings.Contains(msg, "whatsnew") && strings.Contains(msg, "cannot be edited")
}

func (c *appStoreClient) patchVersionLocalization(ctx context.Context, verLocID string, attrs map[string]any, omitWhatsNew *bool) error {
	body := map[string]any{
		"data": map[string]any{
			"type":       "appStoreVersionLocalizations",
			"id":         verLocID,
			"attributes": attrs,
		},
	}
	err := c.doJSON(ctx, http.MethodPatch, "/v1/appStoreVersionLocalizations/"+url.PathEscape(verLocID), body, nil)
	if err != nil && attrs["whatsNew"] != nil && isWhatsNewUneditableError(err) {
		if omitWhatsNew != nil && !*omitWhatsNew {
			*omitWhatsNew = true
			warn("App Store Connect rejected whatsNew as uneditable; retrying without release_notes")
		}
		delete(attrs, "whatsNew")
		return c.doJSON(ctx, http.MethodPatch, "/v1/appStoreVersionLocalizations/"+url.PathEscape(verLocID), body, nil)
	}
	return err
}

func (c *appStoreClient) createVersionLocalization(ctx context.Context, versionID string, attrs map[string]any, omitWhatsNew *bool) (string, error) {
	body := map[string]any{
		"data": map[string]any{
			"type":       "appStoreVersionLocalizations",
			"attributes": attrs,
			"relationships": map[string]any{
				"appStoreVersion": map[string]any{
					"data": map[string]string{"type": "appStoreVersions", "id": versionID},
				},
			},
		},
	}
	var created ascSingleResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/appStoreVersionLocalizations", body, &created)
	if err != nil && attrs["whatsNew"] != nil && isWhatsNewUneditableError(err) {
		if omitWhatsNew != nil && !*omitWhatsNew {
			*omitWhatsNew = true
			warn("App Store Connect rejected whatsNew as uneditable; retrying without release_notes")
		}
		delete(attrs, "whatsNew")
		if err := c.doJSON(ctx, http.MethodPost, "/v1/appStoreVersionLocalizations", body, &created); err != nil {
			return "", err
		}
		return created.Data.ID, nil
	}
	if err != nil {
		return "", err
	}
	return created.Data.ID, nil
}

func (c *appStoreClient) updateAppStoreVersion(ctx context.Context, id, versionString, copyright string) error {
	attrs := map[string]any{}
	if versionString != "" {
		attrs["versionString"] = versionString
	}
	if copyright != "" {
		attrs["copyright"] = copyright
	}
	if len(attrs) == 0 {
		return nil
	}
	body := map[string]any{
		"data": map[string]any{
			"type":       "appStoreVersions",
			"id":         id,
			"attributes": attrs,
		},
	}
	return c.doJSON(ctx, http.MethodPatch, "/v1/appStoreVersions/"+url.PathEscape(id), body, nil)
}

func (c *appStoreClient) updateVersionCopyright(ctx context.Context, id, copyright string) error {
	return c.updateAppStoreVersion(ctx, id, "", copyright)
}

func (c *appStoreClient) resolveOrCreateVersion(ctx context.Context, appID, platform, version, copyright string) (string, error) {
	versions, err := c.listAppStoreVersions(ctx, appID, platform)
	if err != nil {
		return "", err
	}
	res := resolveAppStoreVersionFromList(versions, version)
	if res.Version != nil {
		if res.RenameFrom != "" {
			note("reusing existing App Store %s version %s (%s) and updating version string to %s",
				platform, res.RenameFrom, res.Version.ID, version)
			if err := c.updateAppStoreVersion(ctx, res.Version.ID, version, copyright); err != nil {
				return "", err
			}
		} else if err := c.updateVersionCopyright(ctx, res.Version.ID, copyright); err != nil {
			return "", err
		}
		return res.Version.ID, nil
	}
	return c.createVersion(ctx, appID, platform, version, copyright)
}

func (c *appStoreClient) createVersion(ctx context.Context, appID, platform, version, copyright string) (string, error) {
	attrs := map[string]any{
		"platform":      platform,
		"versionString": version,
	}
	if copyright != "" {
		attrs["copyright"] = copyright
	}
	body := map[string]any{
		"data": map[string]any{
			"type":       "appStoreVersions",
			"attributes": attrs,
			"relationships": map[string]any{
				"app": map[string]any{
					"data": map[string]string{"type": "apps", "id": appID},
				},
			},
		},
	}
	var created ascSingleResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/appStoreVersions", body, &created); err != nil {
		return "", err
	}
	return created.Data.ID, nil
}

type ascMediaSetSpec struct {
	mediaKind string
	setType   string
	setAttr   string
	itemType  string
	relName   string
	maxItems  int
	isPreview bool
}

var (
	ascScreenshotSetSpec = ascMediaSetSpec{
		mediaKind: "screenshots",
		setType:   "appScreenshotSets",
		setAttr:   "screenshotDisplayType",
		itemType:  "appScreenshots",
		relName:   "appScreenshotSet",
		maxItems:  appStoreMaxScreenshots,
	}
	ascPreviewSetSpec = ascMediaSetSpec{
		mediaKind: "previews",
		setType:   "appPreviewSets",
		setAttr:   "previewType",
		itemType:  "appPreviews",
		relName:   "appPreviewSet",
		maxItems:  appStoreMaxPreviews,
		isPreview: true,
	}
)

// planAppStoreListingsDryRun inspects remote App Store Connect version state
// and media sets without mutating them.
func planAppStoreListingsDryRun(ctx context.Context, listings *storeListings, client *appStoreClient) (appStoreVersionResolution, []mediaSetPlan, error) {
	platform, ok := normalizeAppStorePlatform(listings.Manifest.AppStore.Platform)
	if !ok {
		return appStoreVersionResolution{}, nil, fmt.Errorf("unsupported App Store platform %q", listings.Manifest.AppStore.Platform)
	}
	appID, err := client.resolveAppID(ctx, listings.Manifest.AppStore.AppID, listings.Manifest.AppStore.BundleID)
	if err != nil {
		return appStoreVersionResolution{}, nil, err
	}
	versions, err := client.listAppStoreVersions(ctx, appID, platform)
	if err != nil {
		return appStoreVersionResolution{}, nil, err
	}
	verRes := resolveAppStoreVersionFromList(versions, listings.Manifest.AppStore.Version)

	hasMedia := false
	for _, loc := range listings.Locales {
		if len(loc.AppStore.Screenshots) > 0 || len(loc.AppStore.Previews) > 0 {
			hasMedia = true
			break
		}
	}
	if !hasMedia {
		return verRes, nil, nil
	}

	var existingVerLocs map[string]string
	if verRes.Version != nil {
		existingVerLocs, err = client.listLocalizations(ctx, fmt.Sprintf("/v1/appStoreVersions/%s/appStoreVersionLocalizations", url.PathEscape(verRes.Version.ID)))
		if err != nil {
			return appStoreVersionResolution{}, nil, err
		}
	}

	var plans []mediaSetPlan
	for _, loc := range listings.Locales {
		a := loc.AppStore
		verLocID := existingVerLocs[a.Locale]
		if len(a.Screenshots) > 0 {
			p, err := client.planMediaSets(ctx, a.Locale, verLocID, a.Screenshots, ascScreenshotSetSpec)
			if err != nil {
				return appStoreVersionResolution{}, nil, fmt.Errorf("%s screenshots: %w", a.Locale, err)
			}
			plans = append(plans, p...)
		}
		if len(a.Previews) > 0 {
			p, err := client.planMediaSets(ctx, a.Locale, verLocID, a.Previews, ascPreviewSetSpec)
			if err != nil {
				return appStoreVersionResolution{}, nil, fmt.Errorf("%s previews: %w", a.Locale, err)
			}
			plans = append(plans, p...)
		}
	}
	return verRes, plans, nil
}

func (c *appStoreClient) planMediaSets(ctx context.Context, locale, verLocID string, media map[string][]string, spec ascMediaSetSpec) ([]mediaSetPlan, error) {
	sets := map[string]string{}
	if verLocID != "" {
		var err error
		sets, err = c.listMediaSets(ctx, verLocID, spec)
		if err != nil {
			return nil, err
		}
	}
	var plans []mediaSetPlan
	for _, key := range sortedMapKeys(media) {
		files := media[key]
		if len(files) == 0 {
			continue
		}
		hashes, err := computeLocalMD5s(files)
		if err != nil {
			return nil, err
		}
		var remote []ascRemoteMediaItem
		if setID, ok := sets[key]; ok {
			remote, err = c.listMediaSetItems(ctx, setID, spec)
			if err != nil {
				return nil, err
			}
		}
		plan := planAppStoreMediaSet(locale, spec.mediaKind, key, files, hashes, remote, spec.maxItems)
		plans = append(plans, plan.Summary)
	}
	return plans, nil
}

func (c *appStoreClient) uploadScreenshots(ctx context.Context, locale, verLocID string, screenshots map[string][]string) error {
	return c.syncMediaSets(ctx, locale, verLocID, screenshots, ascScreenshotSetSpec)
}

func (c *appStoreClient) uploadPreviews(ctx context.Context, locale, verLocID string, previews map[string][]string) error {
	return c.syncMediaSets(ctx, locale, verLocID, previews, ascPreviewSetSpec)
}

func (c *appStoreClient) listMediaSets(ctx context.Context, verLocID string, spec ascMediaSetSpec) (map[string]string, error) {
	var setsResp ascListResponse
	path := fmt.Sprintf("/v1/appStoreVersionLocalizations/%s/%s", url.PathEscape(verLocID), spec.setType)
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &setsResp); err != nil {
		return nil, err
	}
	sets := make(map[string]string, len(setsResp.Data))
	for _, s := range setsResp.Data {
		if dt, _ := s.Attributes[spec.setAttr].(string); dt != "" {
			sets[dt] = s.ID
		}
	}
	return sets, nil
}

func (c *appStoreClient) listMediaSetItems(ctx context.Context, setID string, spec ascMediaSetSpec) ([]ascRemoteMediaItem, error) {
	var existing ascListResponse
	path := fmt.Sprintf("/v1/%s/%s/%s", spec.setType, url.PathEscape(setID), spec.itemType)
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &existing); err != nil {
		return nil, err
	}
	out := make([]ascRemoteMediaItem, 0, len(existing.Data))
	for _, item := range existing.Data {
		if item.ID == "" {
			continue
		}
		fileName, _ := item.Attributes["fileName"].(string)
		checksum, _ := item.Attributes["sourceFileChecksum"].(string)
		out = append(out, ascRemoteMediaItem{
			ID:       item.ID,
			FileName: fileName,
			Checksum: strings.ToLower(strings.TrimSpace(checksum)),
			Failed:   ascMediaDeliveryFailed(item.Attributes, spec.isPreview),
		})
	}
	return out, nil
}

func ascMediaDeliveryFailed(attrs map[string]any, isPreview bool) bool {
	if isPreview {
		if video, ok := attrs["videoDeliveryState"].(map[string]any); ok {
			if state, _ := video["state"].(string); state != "" {
				return strings.EqualFold(state, "FAILED")
			}
		}
	}
	if delivery, ok := attrs["assetDeliveryState"].(map[string]any); ok {
		if state, _ := delivery["state"].(string); state != "" {
			return strings.EqualFold(state, "FAILED")
		}
	}
	return false
}

func computeLocalMD5s(files []string) ([]string, error) {
	hashes := make([]string, len(files))
	for i, f := range files {
		sum, err := fileMD5Hex(f)
		if err != nil {
			return nil, err
		}
		hashes[i] = sum
	}
	return hashes, nil
}

func (c *appStoreClient) syncMediaSets(ctx context.Context, locale, verLocID string, media map[string][]string, spec ascMediaSetSpec) error {
	sets, err := c.listMediaSets(ctx, verLocID, spec)
	if err != nil {
		return err
	}
	for _, key := range sortedMapKeys(media) {
		files := media[key]
		if len(files) == 0 {
			continue
		}
		hashes, err := computeLocalMD5s(files)
		if err != nil {
			return err
		}
		setID, exists := sets[key]
		var remote []ascRemoteMediaItem
		if exists {
			remote, err = c.listMediaSetItems(ctx, setID, spec)
			if err != nil {
				return err
			}
		}
		plan := planAppStoreMediaSet(locale, spec.mediaKind, key, files, hashes, remote, spec.maxItems)
		if exists && len(plan.ToUpload) == 0 && len(plan.DeleteBeforeUpload) == 0 && len(plan.DeleteAfterUpload) == 0 && !plan.NeedsReorder {
			continue
		}
		if !exists {
			body := map[string]any{
				"data": map[string]any{
					"type": spec.setType,
					"attributes": map[string]any{
						spec.setAttr: key,
					},
					"relationships": map[string]any{
						"appStoreVersionLocalization": map[string]any{
							"data": map[string]string{"type": "appStoreVersionLocalizations", "id": verLocID},
						},
					},
				},
			}
			var created ascSingleResponse
			if err := c.doJSON(ctx, http.MethodPost, "/v1/"+spec.setType, body, &created); err != nil {
				return err
			}
			setID = created.Data.ID
		}

		itemBasePath := "/v1/" + spec.itemType
		for _, item := range plan.DeleteBeforeUpload {
			if err := c.doJSON(ctx, http.MethodDelete, itemBasePath+"/"+url.PathEscape(item.ID), nil, nil); err != nil {
				return err
			}
		}
		for _, slotIdx := range plan.ToUpload {
			filePath := plan.Slots[slotIdx].FilePath
			mimeType := ""
			if spec.isPreview {
				mimeType = previewMIMEType(filePath)
			}
			id, err := c.uploadMediaAsset(ctx, spec.itemType, itemBasePath, spec.relName, spec.setType, setID, filePath, mimeType)
			if err != nil {
				return err
			}
			plan.Slots[slotIdx].KeptID = id
		}
		for _, item := range plan.DeleteAfterUpload {
			if err := c.doJSON(ctx, http.MethodDelete, itemBasePath+"/"+url.PathEscape(item.ID), nil, nil); err != nil {
				return err
			}
		}
		if plan.NeedsReorder {
			ordered := make([]map[string]string, 0, len(plan.Slots))
			for _, slot := range plan.Slots {
				if slot.KeptID == "" {
					continue
				}
				ordered = append(ordered, map[string]string{
					"type": spec.itemType,
					"id":   slot.KeptID,
				})
			}
			relPath := fmt.Sprintf("/v1/%s/%s/relationships/%s", spec.setType, url.PathEscape(setID), spec.itemType)
			if err := c.doJSON(ctx, http.MethodPatch, relPath, map[string]any{"data": ordered}, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *appStoreClient) deleteExistingMedia(ctx context.Context, listPath, itemBasePath string) error {
	var existing ascListResponse
	if err := c.doJSON(ctx, http.MethodGet, listPath, nil, &existing); err != nil {
		return err
	}
	for _, item := range existing.Data {
		if item.ID == "" {
			continue
		}
		if err := c.doJSON(ctx, http.MethodDelete, itemBasePath+"/"+url.PathEscape(item.ID), nil, nil); err != nil {
			return err
		}
	}
	return nil
}

func (c *appStoreClient) uploadMediaAsset(ctx context.Context, resType, endpoint, relName, relType, setID, filePath, mimeType string) (string, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return "", err
	}
	attrs := map[string]any{
		"fileName": filepath.Base(filePath),
		"fileSize": len(data),
	}
	if mimeType != "" {
		attrs["mimeType"] = mimeType
	}
	reserveData := map[string]any{
		"type":       resType,
		"attributes": attrs,
	}
	if relName != "" {
		reserveData["relationships"] = map[string]any{
			relName: map[string]any{
				"data": map[string]string{"type": relType, "id": setID},
			},
		}
	}
	reserveBody := map[string]any{"data": reserveData}
	var reserved struct {
		Data struct {
			ID         string `json:"id"`
			Attributes struct {
				UploadOperations []ascUploadOperation `json:"uploadOperations"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := c.doJSON(ctx, http.MethodPost, endpoint, reserveBody, &reserved); err != nil {
		return "", err
	}
	if reserved.Data.ID == "" {
		return "", fmt.Errorf("App Store Connect returned no ID for %s (%s)", resType, filepath.Base(filePath))
	}
	if len(data) > 0 && len(reserved.Data.Attributes.UploadOperations) == 0 {
		return "", fmt.Errorf("App Store Connect returned no upload operations for %s (%s)", resType, filepath.Base(filePath))
	}
	for _, op := range reserved.Data.Attributes.UploadOperations {
		method := op.Method
		if method == "" {
			method = http.MethodPut
		}
		end := op.Offset + op.Length
		if op.Offset < 0 || op.Length < 0 || end > int64(len(data)) {
			return "", fmt.Errorf("App Store Connect returned out-of-range upload chunk [%d:%d] for %s (%d bytes)", op.Offset, end, filepath.Base(filePath), len(data))
		}
		chunk := data[op.Offset:end]
		req, err := http.NewRequestWithContext(ctx, method, op.URL, bytes.NewReader(chunk))
		if err != nil {
			return "", err
		}
		for _, h := range op.RequestHeaders {
			req.Header.Set(h.Name, h.Value)
		}
		resp, err := c.client().Do(req)
		if err != nil {
			wrapped := fmt.Errorf("upload %s: %w", filepath.Base(filePath), err)
			if errors.Is(err, context.Canceled) {
				return "", wrapped
			}
			return "", networkError(storeTargetAppStore, wrapped)
		}
		respBytes, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", apiError(storeTargetAppStore, resp.StatusCode, http.StatusText(resp.StatusCode),
				fmt.Errorf("upload %s failed with HTTP %d: %s", filepath.Base(filePath), resp.StatusCode, strings.TrimSpace(string(respBytes))))
		}
	}

	sum := md5.Sum(data)
	commitBody := map[string]any{
		"data": map[string]any{
			"type": resType,
			"id":   reserved.Data.ID,
			"attributes": map[string]any{
				"uploaded":           true,
				"sourceFileChecksum": hex.EncodeToString(sum[:]),
			},
		},
	}
	if err := c.doJSON(ctx, http.MethodPatch, endpoint+"/"+url.PathEscape(reserved.Data.ID), commitBody, nil); err != nil {
		return "", err
	}
	return reserved.Data.ID, nil
}

func previewMIMEType(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mov":
		return "video/quicktime"
	case ".m4v":
		return "video/x-m4v"
	default:
		return "video/mp4"
	}
}
