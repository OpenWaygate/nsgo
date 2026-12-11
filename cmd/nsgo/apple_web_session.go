// Shared Apple web session client for App Store Connect's private Iris/Olympus
// endpoints and Apple Developer Portal sessions.
//
// The SRP, two-factor, session-cache, provider-selection and Developer Portal
// session flows follow App Store Connect CLI (https://github.com/rorkai/App-Store-Connect-CLI),
// Copyright (c) 2026 Rudrank Riyam, licensed under the MIT License (see NOTICE).

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/pbkdf2"
)

const (
	defaultAppleAuthBaseURL           = "https://idmsa.apple.com/appleauth/auth"
	defaultAppleAppStoreBaseURL       = "https://appstoreconnect.apple.com"
	defaultAppleWebDeveloperPortalURL = "https://developer.apple.com"

	// Public production widget key shipped by Apple's App Store Connect login page.
	// Used only as fallback when discovery endpoints return 404.
	defaultAppleWidgetKey = "e0b80c3bf78523bfe80974d320935bfa30add02e1bff88ec2166c6bd5a706c42"

	appleWebSRPSecretBytes        = 256
	appleWebSRPDerivedPasswordLen = 32
	appleWebMaxHashcashBits       = 24

	appleWebAuthSessionCacheVersion  = 1
	appleWebAuthSessionCacheMaxBytes = 16 << 20
	appleWebAuthSessionDirEnv        = "NSGO_APPLE_WEB_SESSION_DIR"
	appleWebIDEnv                    = "NSGO_APPLE_ID"
	appleWebPasswordEnv              = "NSGO_APPLE_PASSWORD"
	appleWebProviderEnv              = "NSGO_APPLE_PROVIDER"
	appleWeb2FACommandEnv            = "NSGO_APPLE_2FA_CODE_COMMAND"

	appleWebDeveloperPortalTeamsPath = "/services-account/QH65B2/account/listTeams.action"
)

var (
	errAppleWebSessionMissing        = errors.New("no cached Apple web session found")
	errAppleWebSessionExpired        = errors.New("cached Apple web session expired")
	errAppleWebInvalidCredentials    = errors.New("incorrect Apple ID email or password")
	errAppleWebAccountActionRequired = errors.New("complete the pending Apple Account prompt in a browser and try again")
	errAppleWebTwoFactorRejected     = errors.New("two-factor verification code was rejected")
	errAppleWebNoTrustedPhones       = errors.New("no trusted phone numbers are available for SMS verification")
	errAppleWebInvalidProvider       = errors.New("invalid App Store Connect provider selection")

	appleWebUserCacheDir      = os.UserCacheDir
	appleWebDefaultMinSpacing = 250 * time.Millisecond
)

// appleWebEndpoints holds the base URLs used by Apple web authentication,
// App Store Connect Olympus/Iris APIs, and Developer Portal sessions.
type appleWebEndpoints struct {
	authURL            string
	appStoreURL        string
	developerPortalURL string
}

func defaultAppleWebEndpoints() appleWebEndpoints {
	return appleWebEndpoints{
		authURL:            defaultAppleAuthBaseURL,
		appStoreURL:        defaultAppleAppStoreBaseURL,
		developerPortalURL: defaultAppleWebDeveloperPortalURL,
	}
}

func (e appleWebEndpoints) normalized() appleWebEndpoints {
	def := defaultAppleWebEndpoints()
	if strings.TrimSpace(e.authURL) == "" {
		e.authURL = def.authURL
	}
	if strings.TrimSpace(e.appStoreURL) == "" {
		e.appStoreURL = def.appStoreURL
	}
	if strings.TrimSpace(e.developerPortalURL) == "" {
		e.developerPortalURL = def.developerPortalURL
	}
	e.authURL = strings.TrimRight(e.authURL, "/")
	e.appStoreURL = strings.TrimRight(e.appStoreURL, "/")
	e.developerPortalURL = strings.TrimRight(e.developerPortalURL, "/")
	return e
}

func (e appleWebEndpoints) olympusSessionURL() string {
	return e.normalized().appStoreURL + "/olympus/v1/session"
}

func (e appleWebEndpoints) irisV1URL() string {
	return e.normalized().appStoreURL + "/iris/v1"
}

// appleWebClientOptions configures HTTP transport, adapter, and endpoint
// overrides for Apple web session operations (used by tests with httptest.NewTLSServer).
type appleWebClientOptions struct {
	endpoints          appleWebEndpoints
	transport          http.RoundTripper
	timeout            time.Duration
	minRequestInterval *time.Duration
	adapter            appleWebSessionAdapter
}

// appleWebProviderInfo describes one App Store Connect team/provider on an account.
type appleWebProviderInfo struct {
	ProviderID       int64  `json:"providerId"`
	PublicProviderID string `json:"publicProviderId"`
	Name             string `json:"name"`
}

// appleWebProviderSelection selects a provider by numeric ID or public ID.
type appleWebProviderSelection struct {
	ProviderID        int64
	PublicProviderID  string
	RefuseSwitchUnder string
}

func (s appleWebProviderSelection) empty() bool {
	return s.ProviderID == 0 && strings.TrimSpace(s.PublicProviderID) == ""
}

func parseAppleProviderSelection(raw string) appleWebProviderSelection {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return appleWebProviderSelection{}
	}
	if id, err := strconv.ParseInt(raw, 10, 64); err == nil && id > 0 {
		return appleWebProviderSelection{ProviderID: id}
	}
	return appleWebProviderSelection{PublicProviderID: raw}
}

// appleWebAuthSession holds an authenticated (or 2FA-pending) Apple web session.
type appleWebAuthSession struct {
	Client             *http.Client
	Endpoints          appleWebEndpoints
	ProviderID         int64
	PublicProviderID   string
	ProviderName       string
	TeamID             string
	UserEmail          string
	DeveloperTeamID    string
	AvailableProviders []appleWebProviderInfo

	// Continuation state after a 409 SRP completion response requiring 2FA.
	ServiceKey       string
	AppleIDSessionID string
	SCNT             string

	// Prepared 2FA challenge state.
	twoFactorMethod         string
	twoFactorPhoneID        int
	twoFactorPhoneMode      string
	twoFactorDestination    string
	twoFactorCodeRequested  bool
	twoFactorModePreference string

	cachedUpdatedAt  time.Time
	cachedGeneration string
	adapter          appleWebSessionAdapter
}

// appleWebLoginCredentials holds Apple ID credentials used only in memory during sign-in.
type appleWebLoginCredentials struct {
	Username string
	Password string
}

// appleWebTwoFactorRequiredError signals that SRP succeeded and Apple requires a 2FA code.
type appleWebTwoFactorRequiredError struct {
	AppleIDSessionID string
	SCNT             string
}

func (e *appleWebTwoFactorRequiredError) Error() string {
	return "two-factor authentication required"
}

// appleWebTwoFactorChallenge describes the active 2FA delivery method for prompting.
type appleWebTwoFactorChallenge struct {
	Method      string // "trusted_device" or "phone"
	PhoneID     int
	PhoneMode   string
	Destination string
	CodeLength  int
}

// appleWebAPIError wraps a non-2xx private Apple web API response without exposing
// raw response bodies in Error().
type appleWebAPIError struct {
	Status         int
	AppleRequestID string
	CorrelationKey string
	Codes          []string
	rawBody        []byte
}

func (e *appleWebAPIError) Error() string {
	parts := []string{fmt.Sprintf("Apple web API error (HTTP %d)", e.Status)}
	if e.AppleRequestID != "" {
		parts = append(parts, "request_id="+e.AppleRequestID)
	}
	if e.CorrelationKey != "" {
		parts = append(parts, "correlation_key="+e.CorrelationKey)
	}
	if len(e.Codes) > 0 {
		parts = append(parts, "codes="+strings.Join(e.Codes, ","))
	}
	return strings.Join(parts, ", ")
}

type appleWebAuthSessionInfo struct {
	Provider           appleWebProviderInfo   `json:"provider"`
	AvailableProviders []appleWebProviderInfo `json:"availableProviders"`
	User               struct {
		EmailAddress string `json:"emailAddress"`
	} `json:"user"`
}

type appleWebSRPInitResp struct {
	Iteration  int             `json:"iteration"`
	Salt       string          `json:"salt"`
	Protocol   string          `json:"protocol"`
	ServerPubB string          `json:"b"`
	Challenge  json.RawMessage `json:"c"`
}

// appleWebCookieJar wraps cookiejar.Jar to quote Apple DES trust cookies on
// outgoing requests and retain Set-Cookie metadata (Domain, Path, Expires,
// Secure, HttpOnly) for persistence across runs.
type appleWebCookieJar struct {
	http.CookieJar
	mu      sync.Mutex
	tracked map[string]applePersistedCookie // keyed by host|path|name
}

type applePersistedCookie struct {
	Origin   string    `json:"origin,omitempty"`
	Name     string    `json:"name"`
	Value    string    `json:"value"`
	Path     string    `json:"path,omitempty"`
	Domain   string    `json:"domain,omitempty"`
	Expires  time.Time `json:"expires,omitzero"`
	Secure   bool      `json:"secure,omitempty"`
	HttpOnly bool      `json:"http_only,omitempty"`
	SameSite int       `json:"same_site,omitempty"`
}

func newAppleWebCookieJar() (*appleWebCookieJar, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	return &appleWebCookieJar{
		CookieJar: jar,
		tracked:   make(map[string]applePersistedCookie),
	}, nil
}

func isAppleTrustCookieName(name string) bool {
	return strings.Contains(name, "DES")
}

func appleCookieForRequest(c *http.Cookie) *http.Cookie {
	if c == nil || c.Quoted || !isAppleTrustCookieName(c.Name) {
		return c
	}
	quoted := *c
	quoted.Value = strings.Trim(quoted.Value, `"`)
	quoted.Quoted = true
	return &quoted
}

func (j *appleWebCookieJar) Cookies(u *url.URL) []*http.Cookie {
	if j == nil || j.CookieJar == nil {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	cookies := j.CookieJar.Cookies(u)
	for i, c := range cookies {
		cookies[i] = appleCookieForRequest(c)
	}
	return cookies
}

func cookieDefaultPath(requestPath string) string {
	if requestPath == "" || !strings.HasPrefix(requestPath, "/") {
		return "/"
	}
	before, _, ok := strings.CutLast(requestPath, "/")
	if !ok || before == "" {
		return "/"
	}
	return before
}

func cookieTrackingKey(u *url.URL, domain, path, name string) string {
	effDomain := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(domain), "."))
	if effDomain == "" && u != nil {
		effDomain = strings.ToLower(u.Hostname())
	}
	return effDomain + "|" + path + "|" + name
}

func cookieDomainMatchesHost(cookieDomain, host string) bool {
	d := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(cookieDomain), "."))
	h := strings.ToLower(strings.TrimSpace(host))
	if d == "" || h == "" {
		return false
	}
	return h == d || strings.HasSuffix(h, "."+d)
}

func (j *appleWebCookieJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	if j == nil || j.CookieJar == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.CookieJar.SetCookies(u, cookies)
	now := time.Now().UTC()
	origin := u.Scheme + "://" + u.Host
	for _, c := range cookies {
		if c == nil || c.Name == "" {
			continue
		}
		path := c.Path
		if path == "" || !strings.HasPrefix(path, "/") {
			path = cookieDefaultPath(u.Path)
		}
		key := cookieTrackingKey(u, c.Domain, path, c.Name)
		deleting := c.MaxAge < 0 || (!c.Expires.IsZero() && !c.Expires.After(now))
		if deleting {
			delete(j.tracked, key)
			continue
		}
		exp := c.Expires
		if c.MaxAge > 0 {
			exp = now.Add(time.Duration(c.MaxAge) * time.Second)
		}
		j.tracked[key] = applePersistedCookie{
			Origin:   origin,
			Name:     c.Name,
			Value:    c.Value,
			Path:     path,
			Domain:   c.Domain,
			Expires:  exp,
			Secure:   c.Secure,
			HttpOnly: c.HttpOnly,
			SameSite: int(c.SameSite),
		}
	}
}

func (j *appleWebCookieJar) snapshot(endpoints appleWebEndpoints) map[string][]applePersistedCookie {
	j.mu.Lock()
	defer j.mu.Unlock()
	now := time.Now().UTC()
	out := make(map[string][]applePersistedCookie)
	seen := make(map[string]bool)
	var emitted []applePersistedCookie

	// Record tracked cookies with full attributes first.
	for _, c := range j.tracked {
		if !c.Expires.IsZero() && !c.Expires.After(now) {
			continue
		}
		origin := c.Origin
		if origin == "" {
			continue
		}
		u, err := url.Parse(origin)
		if err != nil {
			continue
		}
		u.Path = c.Path
		// Verify cookie is still active in the underlying jar.
		active := false
		for _, live := range j.CookieJar.Cookies(u) {
			if live.Name == c.Name {
				c.Value = live.Value
				active = true
				break
			}
		}
		if !active {
			continue
		}
		k := cookieTrackingKey(u, c.Domain, c.Path, c.Name)
		if seen[k] {
			continue
		}
		seen[k] = true
		out[origin] = append(out[origin], c)
		emitted = append(emitted, c)
	}

	// Also probe standard origins for any cookies not captured via SetCookies.
	for _, probe := range appleSessionProbeURLs(endpoints) {
		origin := probe.Scheme + "://" + probe.Host
		for _, live := range j.CookieJar.Cookies(probe) {
			k := cookieTrackingKey(probe, "", "/", live.Name)
			if seen[k] {
				continue
			}
			covered := false
			for _, em := range emitted {
				if em.Name == live.Name && em.Path == "/" && cookieDomainMatchesHost(em.Domain, probe.Hostname()) {
					covered = true
					break
				}
			}
			if covered {
				continue
			}
			seen[k] = true
			out[origin] = append(out[origin], applePersistedCookie{
				Origin: origin,
				Name:   live.Name,
				Value:  live.Value,
				Path:   "/",
				Secure: probe.Scheme == "https",
			})
		}
	}
	return out
}

func (j *appleWebCookieJar) hydrate(cookiesByOrigin map[string][]applePersistedCookie) int {
	j.mu.Lock()
	defer j.mu.Unlock()
	now := time.Now().UTC()
	loaded := 0
	for origin, list := range cookiesByOrigin {
		u, err := url.Parse(origin)
		if err != nil || u.Scheme == "" || u.Host == "" {
			continue
		}
		var batch []*http.Cookie
		for _, c := range list {
			if c.Name == "" {
				continue
			}
			if !c.Expires.IsZero() && !c.Expires.After(now) {
				continue
			}
			path := c.Path
			if path == "" || !strings.HasPrefix(path, "/") {
				path = "/"
			}
			hc := &http.Cookie{
				Name:     c.Name,
				Value:    c.Value,
				Path:     path,
				Domain:   c.Domain,
				Expires:  c.Expires,
				Secure:   c.Secure,
				HttpOnly: c.HttpOnly,
				SameSite: http.SameSite(c.SameSite),
			}
			batch = append(batch, hc)
			key := cookieTrackingKey(u, c.Domain, path, c.Name)
			copied := c
			copied.Origin = u.Scheme + "://" + u.Host
			copied.Path = path
			j.tracked[key] = copied
			loaded++
		}
		if len(batch) > 0 {
			j.CookieJar.SetCookies(u, batch)
		}
	}
	return loaded
}

func appleSessionProbeURLs(endpoints appleWebEndpoints) []*url.URL {
	ep := endpoints.normalized()
	raw := []string{
		ep.appStoreURL + "/",
		ep.developerPortalURL + "/",
		ep.authURL,
		"https://appstoreconnect.apple.com/",
		"https://developer.apple.com/",
		"https://idmsa.apple.com/",
		"https://gsa.apple.com/",
	}
	seen := make(map[string]bool)
	out := make([]*url.URL, 0, len(raw))
	for _, r := range raw {
		u, err := url.Parse(r)
		if err != nil || u.Scheme == "" || u.Host == "" {
			continue
		}
		root := &url.URL{Scheme: u.Scheme, Host: u.Host, Path: "/"}
		key := strings.ToLower(root.String())
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, root)
	}
	return out
}

func newAppleWebHTTPClient(jar http.CookieJar, opts appleWebClientOptions) *http.Client {
	timeout := opts.timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	transport := opts.transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	return &http.Client{
		Jar:       jar,
		Timeout:   timeout,
		Transport: transport,
	}
}

// appleWebSRPGroup2048 returns RFC 5054 Appendix A 2048-bit prime N and generator g=2.
var appleWebSRPGroup2048 = sync.OnceValues(func() (*big.Int, *big.Int) {
	const prime = "AC6BDB41324A9A9BF166DE5E1389582FAF72B6651987EE07FC3192943DB56050" +
		"A37329CBB4A099ED8193E0757767A13DD52312AB4B03310DCD7F48A9DA04FD50" +
		"E8083969EDB767B0CF6095179A163AB3661A05FBD5FAAAE82918A9962F0B93B8" +
		"55F97993EC975EEAA80D740ADBF4FF747359D041D5C33EA71D281E446B14773B" +
		"CA97B43A23FB801676BD207A436C6481F1D2B9078717461A5B9D32E688F87748" +
		"544523B524B0D57D5EA77A2775D2ECFA032CFBDBF52FB3786160279004E57AE6" +
		"AF874E7303CE53299CCC041C7BC308D82A5698F3A8D0C38271AE35F8E9DBFBB6" +
		"94B5C803D89F7AE435DE236D525F54759B65E372FCD68EF20FA7111F9E4AFF73"
	n, ok := new(big.Int).SetString(prime, 16)
	if !ok {
		panic("invalid RFC 5054 2048-bit SRP prime")
	}
	return n, big.NewInt(2)
})

// appleWebLogin performs Apple ID SRP-6a authentication against Apple's web auth
// endpoints through the active opt-in adapter. When 2FA is required, it returns
// a partial session alongside an error wrapping *appleWebTwoFactorRequiredError.
func appleWebLogin(ctx context.Context, creds appleWebLoginCredentials, opts appleWebClientOptions) (*appleWebAuthSession, error) {
	return resolveAppleWebAdapter(opts).Login(ctx, creds, opts)
}

func appleWebLoginDirect(ctx context.Context, creds appleWebLoginCredentials, opts appleWebClientOptions) (*appleWebAuthSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	username := strings.TrimSpace(creds.Username)
	if username == "" {
		return nil, errors.New("apple id is required")
	}
	if strings.TrimSpace(creds.Password) == "" {
		return nil, errors.New("password is required")
	}
	jar, err := newAppleWebCookieJar()
	if err != nil {
		return nil, fmt.Errorf("create cookie jar: %w", err)
	}
	client := newAppleWebHTTPClient(jar, opts)
	endpoints := opts.endpoints.normalized()
	adapter := resolveAppleWebAdapter(opts)

	serviceKey, err := discoverAppleAuthServiceKey(ctx, client, endpoints)
	if err != nil {
		return nil, fmt.Errorf("load Apple sign-in configuration: %w", err)
	}

	if err := performAppleSRPLogin(ctx, client, endpoints, username, creds.Password, serviceKey); err != nil {
		if tfaErr, ok := errors.AsType[*appleWebTwoFactorRequiredError](err); ok {
			return &appleWebAuthSession{
				Client:           client,
				Endpoints:        endpoints,
				ServiceKey:       serviceKey,
				AppleIDSessionID: tfaErr.AppleIDSessionID,
				SCNT:             tfaErr.SCNT,
				UserEmail:        username,
				adapter:          adapter,
			}, err
		}
		return nil, err
	}

	info, err := fetchAppleWebSessionInfo(ctx, client, endpoints)
	if err != nil {
		return nil, fmt.Errorf("fetch App Store Connect session info: %w", err)
	}
	session := &appleWebAuthSession{
		Client:     client,
		Endpoints:  endpoints,
		ServiceKey: serviceKey,
		UserEmail:  username,
		adapter:    adapter,
	}
	applyAppleWebSessionInfo(session, info)
	return session, nil
}

func discoverAppleAuthServiceKey(ctx context.Context, client *http.Client, endpoints appleWebEndpoints) (string, error) {
	if key, err := discoverAppleAuthServiceKeyFromSignout(ctx, client, endpoints); err == nil {
		return key, nil
	} else if ctx.Err() != nil {
		return "", ctx.Err()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoints.appStoreURL+"/olympus/v1/app/config?hostname=itunesconnect.apple.com", nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode == http.StatusNotFound {
		return defaultAppleWidgetKey, nil
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("auth config returned HTTP %d", resp.StatusCode)
	}
	if isAppleWebHTMLResponse(resp, body) {
		return "", newAppleWebSchemaDriftError("/olympus/v1/app/config", resp.StatusCode, "received HTML page instead of auth config JSON", nil)
	}
	var payload struct {
		AuthServiceKey string `json:"authServiceKey"`
		ServiceKey     string `json:"serviceKey"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", newAppleWebSchemaDriftError("/olympus/v1/app/config", resp.StatusCode, "decode auth config JSON failed", err)
	}
	key := strings.TrimSpace(payload.AuthServiceKey)
	if key == "" {
		key = strings.TrimSpace(payload.ServiceKey)
	}
	if key == "" {
		return "", newAppleWebSchemaDriftError("/olympus/v1/app/config", resp.StatusCode, "auth config omitted authServiceKey", nil)
	}
	return key, nil
}

func discoverAppleAuthServiceKeyFromSignout(ctx context.Context, client *http.Client, endpoints appleWebEndpoints) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, endpoints.appStoreURL+"/logout", nil)
	if err != nil {
		return "", err
	}
	probeClient := *client
	probeClient.Jar = nil
	probeClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	resp, err := probeClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
	default:
		return "", fmt.Errorf("signout probe returned HTTP %d", resp.StatusCode)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || loc.User != nil {
		return "", errors.New("invalid signout redirect")
	}
	authParsed, err := url.Parse(endpoints.authURL)
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(loc.Scheme, authParsed.Scheme) || !strings.EqualFold(loc.Host, authParsed.Host) || loc.Path != "/appleauth/signout" {
		return "", errors.New("unexpected signout redirect target")
	}
	keys := loc.Query()["widgetKey"]
	if len(keys) != 1 || strings.TrimSpace(keys[0]) == "" {
		return "", errors.New("signout redirect missing widgetKey")
	}
	return strings.TrimSpace(keys[0]), nil
}

func performAppleSRPLogin(ctx context.Context, client *http.Client, endpoints appleWebEndpoints, username, password, serviceKey string) error {
	n, g := appleWebSRPGroup2048()
	aBytes := make([]byte, appleWebSRPSecretBytes)
	if _, err := rand.Read(aBytes); err != nil {
		return fmt.Errorf("generate SRP ephemeral secret: %w", err)
	}
	a := new(big.Int).SetBytes(aBytes)
	A := new(big.Int).Exp(g, a, n)
	aBase64 := base64.StdEncoding.EncodeToString(A.Bytes())

	initResp, err := appleWebSRPInit(ctx, client, endpoints, username, aBase64, serviceKey)
	if err != nil {
		return err
	}
	salt, err := base64.StdEncoding.DecodeString(initResp.Salt)
	if err != nil {
		return fmt.Errorf("decode SRP salt: %w", err)
	}
	if initResp.Iteration <= 0 {
		return newAppleWebSchemaDriftError("/signin/init", http.StatusOK, fmt.Sprintf("invalid SRP iteration count %d", initResp.Iteration), nil)
	}
	if strings.TrimSpace(initResp.Salt) == "" || strings.TrimSpace(initResp.ServerPubB) == "" {
		return newAppleWebSchemaDriftError("/signin/init", http.StatusOK, "signin/init response omitted salt or server public key", nil)
	}
	prepared, err := appleSRPPreparePassword(password, initResp.Protocol)
	if err != nil {
		return newAppleWebSchemaDriftError("/signin/init", http.StatusOK, err.Error(), err)
	}
	derived := pbkdf2.Key(prepared, salt, initResp.Iteration, appleWebSRPDerivedPasswordLen, sha256.New)

	serverB, err := base64.StdEncoding.DecodeString(initResp.ServerPubB)
	if err != nil {
		return fmt.Errorf("decode SRP server public key: %w", err)
	}
	m1, m2, err := appleSRPComputeProof(username, a, A, n, g, serverB, derived, salt)
	if err != nil {
		return fmt.Errorf("compute SRP proof: %w", err)
	}

	hashcash, err := appleWebFetchHashcash(ctx, client, endpoints, serviceKey)
	if err != nil {
		return fmt.Errorf("fetch sign-in challenge: %w", err)
	}

	return appleWebSRPComplete(ctx, client, endpoints, username, m1, m2, initResp.Challenge, serviceKey, hashcash)
}

func appleSRPPreparePassword(password, protocol string) ([]byte, error) {
	digest := sha256.Sum256([]byte(password))
	switch protocol {
	case "s2k":
		return digest[:], nil
	case "s2k_fo":
		return []byte(hex.EncodeToString(digest[:])), nil
	default:
		return nil, fmt.Errorf("unsupported SRP protocol %q", protocol)
	}
}

func appleSRPComputeProof(username string, a, A, n, g *big.Int, serverB, derivedPassword, salt []byte) (string, string, error) {
	bHex := hex.EncodeToString(serverB)
	saltHex := hex.EncodeToString(salt)
	aHex := srpNumToHex(A)
	derivedHex := hex.EncodeToString(derivedPassword)

	x, err := srpCalcX(derivedHex, saltHex)
	if err != nil {
		return "", "", err
	}
	k, err := srpHashPadded(n, srpNumToHex(n), srpNumToHex(g))
	if err != nil {
		return "", "", err
	}
	u, err := srpHashPadded(n, aHex, bHex)
	if err != nil {
		return "", "", err
	}
	if u.Sign() == 0 {
		return "", "", errors.New("invalid SRP scrambling parameter")
	}

	B := new(big.Int).SetBytes(serverB)
	if new(big.Int).Mod(B, n).Sign() == 0 {
		return "", "", errors.New("invalid SRP server public key")
	}

	gx := new(big.Int).Exp(g, x, n)
	kgx := new(big.Int).Mul(k, gx)
	kgx.Mod(kgx, n)
	base := new(big.Int).Sub(B, kgx)
	base.Mod(base, n)
	if base.Sign() < 0 {
		base.Add(base, n)
	}
	exp := new(big.Int).Add(a, new(big.Int).Mul(u, x))
	S := new(big.Int).Exp(base, exp, n)

	kHex, err := srpSHA256Hex(srpNumToHex(S))
	if err != nil {
		return "", "", err
	}
	m1Hex, err := srpCalcM1(n, g, username, saltHex, aHex, bHex, kHex)
	if err != nil {
		return "", "", err
	}
	m2Hex, err := srpCalcM2(aHex, m1Hex, kHex)
	if err != nil {
		return "", "", err
	}
	m1Bytes, err := hex.DecodeString(m1Hex)
	if err != nil {
		return "", "", err
	}
	m2Bytes, err := hex.DecodeString(m2Hex)
	if err != nil {
		return "", "", err
	}
	return base64.StdEncoding.EncodeToString(m1Bytes), base64.StdEncoding.EncodeToString(m2Bytes), nil
}

func srpCalcX(derivedHex, saltHex string) (*big.Int, error) {
	inner, err := srpSHA256Hex("3a" + derivedHex)
	if err != nil {
		return nil, err
	}
	outer, err := srpSHA256Hex(saltHex + inner)
	if err != nil {
		return nil, err
	}
	x, ok := new(big.Int).SetString(outer, 16)
	if !ok {
		return nil, errors.New("parse SRP x value")
	}
	return x, nil
}

func srpCalcM1(n, g *big.Int, username, saltHex, aHex, bHex, kHex string) (string, error) {
	hn, err := srpHashPadded(n, srpNumToHex(n))
	if err != nil {
		return "", err
	}
	hg, err := srpHashPadded(n, srpNumToHex(g))
	if err != nil {
		return "", err
	}
	hxor := new(big.Int).Xor(hn, hg)
	var hxorBuf [32]byte
	hxor.FillBytes(hxorBuf[:])
	userHash := sha256.Sum256([]byte(username))
	input := hex.EncodeToString(hxorBuf[:]) + hex.EncodeToString(userHash[:]) + saltHex + aHex + bHex + kHex
	raw, err := hex.DecodeString(input)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func srpCalcM2(aHex, m1Hex, kHex string) (string, error) {
	raw, err := hex.DecodeString(aHex + m1Hex + kHex)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func srpHashPadded(n *big.Int, values ...string) (*big.Int, error) {
	nHexLen := len(fmt.Sprintf("%x", n))
	nLen := 2 * (((nHexLen * 4) + 7) >> 3)
	var b strings.Builder
	for _, v := range values {
		if v == "" {
			continue
		}
		v = strings.ToLower(v)
		if len(v) > nLen {
			return nil, errors.New("SRP operand exceeds modulus width")
		}
		b.WriteString(strings.Repeat("0", nLen-len(v)))
		b.WriteString(v)
	}
	digestHex, err := srpSHA256Hex(b.String())
	if err != nil {
		return nil, err
	}
	res, ok := new(big.Int).SetString(digestHex, 16)
	if !ok {
		return nil, errors.New("parse SRP hash digest")
	}
	return res.Mod(res, n), nil
}

func srpSHA256Hex(hexInput string) (string, error) {
	raw, err := hex.DecodeString(hexInput)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func srpNumToHex(v *big.Int) string {
	s := strings.ToLower(v.Text(16))
	if len(s)%2 == 1 {
		s = "0" + s
	}
	return s
}

func appleWebSRPInit(ctx context.Context, client *http.Client, endpoints appleWebEndpoints, username, aBase64, serviceKey string) (*appleWebSRPInitResp, error) {
	payload, err := json.Marshal(map[string]any{
		"accountName": username,
		"protocols":   []string{"s2k", "s2k_fo"},
		"a":           aBase64,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoints.authURL+"/signin/init", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Apple-Widget-Key", serviceKey)
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Accept", "application/json, text/javascript")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, newAppleWebAPIError(resp, body)
	}
	if isAppleWebHTMLResponse(resp, body) {
		return nil, newAppleWebSchemaDriftError("/signin/init", resp.StatusCode, "received HTML page instead of signin/init JSON", nil)
	}
	var out appleWebSRPInitResp
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, newAppleWebSchemaDriftError("/signin/init", resp.StatusCode, "decode signin/init JSON failed", err)
	}
	if len(out.Challenge) == 0 || bytes.Equal(bytes.TrimSpace(out.Challenge), []byte("null")) {
		return nil, newAppleWebSchemaDriftError("/signin/init", resp.StatusCode, "signin/init response omitted challenge field 'c'", nil)
	}
	return &out, nil
}

func appleWebFetchHashcash(ctx context.Context, client *http.Client, endpoints appleWebEndpoints, serviceKey string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoints.authURL+"/signin?widgetKey="+url.QueryEscape(serviceKey), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("sign-in page returned HTTP %d", resp.StatusCode)
	}
	bitsRaw := strings.TrimSpace(resp.Header.Get("X-Apple-HC-Bits"))
	challenge := strings.TrimSpace(resp.Header.Get("X-Apple-HC-Challenge"))
	if bitsRaw == "" || challenge == "" {
		return "", nil
	}
	bits, err := strconv.Atoi(bitsRaw)
	if err != nil || bits < 0 || bits > appleWebMaxHashcashBits {
		return "", fmt.Errorf("unsupported X-Apple-HC-Bits value %q", bitsRaw)
	}
	return computeAppleHashcash(ctx, bits, challenge, time.Now().UTC())
}

func computeAppleHashcash(ctx context.Context, bits int, challenge string, now time.Time) (string, error) {
	date := now.Format("20060102150405")
	for counter := 0; ; counter++ {
		if counter&0xfff == 0 {
			if err := ctx.Err(); err != nil {
				return "", err
			}
		}
		candidate := fmt.Sprintf("1:%d:%s:%s::%d", bits, date, challenge, counter)
		sum := sha1.Sum([]byte(candidate))
		if hasLeadingZeroBits(sum[:], bits) {
			return candidate, nil
		}
	}
}

func hasLeadingZeroBits(sum []byte, bits int) bool {
	full := bits / 8
	rem := bits % 8
	for i := range full {
		if sum[i] != 0 {
			return false
		}
	}
	if rem == 0 {
		return true
	}
	mask := byte(0xFF << (8 - rem))
	return (sum[full] & mask) == 0
}

func appleWebSRPComplete(ctx context.Context, client *http.Client, endpoints appleWebEndpoints, username, m1, m2 string, challenge json.RawMessage, serviceKey, hashcash string) error {
	payload, err := json.Marshal(struct {
		AccountName string          `json:"accountName"`
		RememberMe  bool            `json:"rememberMe"`
		M1          string          `json:"m1"`
		M2          string          `json:"m2"`
		C           json.RawMessage `json:"c"`
	}{
		AccountName: username,
		RememberMe:  false,
		M1:          m1,
		M2:          m2,
		C:           challenge,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoints.authURL+"/signin/complete?isRememberMeEnabled=false", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Apple-Widget-Key", serviceKey)
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Accept", "application/json, text/javascript")
	if strings.TrimSpace(hashcash) != "" {
		req.Header.Set("X-Apple-HC", hashcash)
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	if resp.StatusCode == http.StatusConflict {
		if isAppleWebHTMLResponse(resp, body) {
			return newAppleWebSchemaDriftError("/signin/complete", resp.StatusCode, "received HTML page on 2FA challenge instead of JSON", nil)
		}
		var challengeMeta struct {
			AuthType string `json:"authType"`
		}
		if len(bytes.TrimSpace(body)) > 0 {
			_ = json.Unmarshal(body, &challengeMeta)
		}
		if authType := strings.TrimSpace(challengeMeta.AuthType); authType != "" && !isSupportedAppleTwoFactorAuthType(authType) {
			return newAppleWebTwoFactorDriftError("/signin/complete", resp.StatusCode, fmt.Sprintf("unsupported Apple authType %q", authType), nil)
		}
		sessionID := strings.TrimSpace(resp.Header.Get("X-Apple-ID-Session-Id"))
		scnt := strings.TrimSpace(resp.Header.Get("scnt"))
		if sessionID == "" || scnt == "" {
			return newAppleWebHeaderDriftError("/signin/complete", resp.StatusCode, "2FA challenge response omitted required X-Apple-ID-Session-Id or scnt header", nil)
		}
		return &appleWebTwoFactorRequiredError{
			AppleIDSessionID: sessionID,
			SCNT:             scnt,
		}
	}
	codes := extractAppleServiceErrorCodes(body)
	if resp.StatusCode == http.StatusUnauthorized && slices.Contains(codes, "-20101") {
		return errAppleWebInvalidCredentials
	}
	if resp.StatusCode == http.StatusPreconditionFailed || slices.Contains(codes, "-20209") || slices.Contains(codes, "-22406") {
		return errAppleWebAccountActionRequired
	}
	return newAppleWebAPIError(resp, body)
}

func appleWebAuthSessionHeaders(session *appleWebAuthSession) http.Header {
	h := make(http.Header)
	h.Set("X-Apple-ID-Session-Id", session.AppleIDSessionID)
	h.Set("X-Apple-Widget-Key", session.ServiceKey)
	h.Set("scnt", session.SCNT)
	h.Set("Accept", "application/json")
	return h
}

func isSupportedAppleTwoFactorAuthType(authType string) bool {
	switch strings.ToLower(strings.TrimSpace(authType)) {
	case "", "hsa2", "hsa", "sa", "two-factor", "non-sa":
		return true
	default:
		return false
	}
}

func sessionAdapter(session *appleWebAuthSession) appleWebSessionAdapter {
	if session != nil && session.adapter != nil {
		return session.adapter
	}
	return resolveAppleWebAdapter(appleWebClientOptions{})
}

type appleAuthOptionsResponse struct {
	AuthType            string `json:"authType"`
	NoTrustedDevices    bool   `json:"noTrustedDevices"`
	TrustedPhoneNumbers []struct {
		ID                 int    `json:"id"`
		NumberWithDialCode string `json:"numberWithDialCode"`
		PushMode           string `json:"pushMode"`
	} `json:"trustedPhoneNumbers"`
	SecurityCode struct {
		Length int `json:"length"`
	} `json:"securityCode"`
}

// appleWebPrepareTwoFactor inspects the account's 2FA options and, when phone
// SMS delivery is selected or no trusted devices exist, triggers SMS delivery.
func appleWebPrepareTwoFactor(ctx context.Context, session *appleWebAuthSession) (*appleWebTwoFactorChallenge, error) {
	return sessionAdapter(session).PrepareTwoFactor(ctx, session)
}

func appleWebPrepareTwoFactorDirect(ctx context.Context, session *appleWebAuthSession) (*appleWebTwoFactorChallenge, error) {
	if session == nil || session.Client == nil {
		return nil, errors.New("apple web session is required")
	}
	if session.ServiceKey == "" || session.AppleIDSessionID == "" || session.SCNT == "" {
		return nil, newAppleWebHeaderDriftError("/appleauth/auth", 0, "apple web session is missing 2FA continuation headers (X-Apple-Widget-Key, X-Apple-ID-Session-Id, or scnt)", nil)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, session.Endpoints.normalized().authURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header = appleWebAuthSessionHeaders(session)
	resp, err := session.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, newAppleWebSessionExpiredError("/appleauth/auth", resp.StatusCode, "2FA session was rejected before challenge inspection", newAppleWebAPIError(resp, body))
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusGone {
		return nil, newAppleWebTwoFactorDriftError("/appleauth/auth", resp.StatusCode, "2FA options endpoint returned an unexpected status", newAppleWebAPIError(resp, body))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, newAppleWebAPIError(resp, body)
	}
	if isAppleWebHTMLResponse(resp, body) {
		return nil, newAppleWebSchemaDriftError("/appleauth/auth", resp.StatusCode, "received HTML page instead of 2FA options JSON", nil)
	}
	var opts appleAuthOptionsResponse
	if err := json.Unmarshal(body, &opts); err != nil {
		return nil, newAppleWebSchemaDriftError("/appleauth/auth", resp.StatusCode, "decode 2FA auth options JSON failed", err)
	}
	if authType := strings.TrimSpace(opts.AuthType); authType != "" && !isSupportedAppleTwoFactorAuthType(authType) {
		return nil, newAppleWebTwoFactorDriftError("/appleauth/auth", resp.StatusCode, fmt.Sprintf("unsupported Apple 2FA authType %q", authType), nil)
	}
	codeLen := opts.SecurityCode.Length
	if codeLen <= 0 {
		codeLen = 6
	}

	wantSMS := strings.EqualFold(strings.TrimSpace(session.twoFactorModePreference), "sms") || opts.NoTrustedDevices
	if !wantSMS {
		session.twoFactorMethod = "trusted_device"
		session.twoFactorPhoneID = 0
		session.twoFactorPhoneMode = ""
		session.twoFactorDestination = ""
		session.twoFactorCodeRequested = true
		return &appleWebTwoFactorChallenge{
			Method:     "trusted_device",
			CodeLength: codeLen,
		}, nil
	}

	if len(opts.TrustedPhoneNumbers) == 0 {
		return nil, newAppleWebTwoFactorDriftError("/appleauth/auth", resp.StatusCode, "no trusted phone numbers are available for SMS verification", errAppleWebNoTrustedPhones)
	}
	phone := opts.TrustedPhoneNumbers[0]
	if phone.ID <= 0 {
		return nil, newAppleWebTwoFactorDriftError("/appleauth/auth", resp.StatusCode, "trusted phone number entry omitted a valid phone id", nil)
	}
	mode := strings.TrimSpace(phone.PushMode)
	if mode == "" {
		mode = "sms"
	}
	session.twoFactorMethod = "phone"
	session.twoFactorPhoneID = phone.ID
	session.twoFactorPhoneMode = mode
	session.twoFactorDestination = strings.TrimSpace(phone.NumberWithDialCode)
	if err := appleWebRequestPhoneCode(ctx, session, phone.ID, mode); err != nil {
		return nil, err
	}
	session.twoFactorCodeRequested = true
	return &appleWebTwoFactorChallenge{
		Method:      "phone",
		PhoneID:     phone.ID,
		PhoneMode:   mode,
		Destination: session.twoFactorDestination,
		CodeLength:  codeLen,
	}, nil
}

func appleWebRequestPhoneCode(ctx context.Context, session *appleWebAuthSession, phoneID int, mode string) error {
	payload, err := json.Marshal(map[string]any{
		"phoneNumber": map[string]int{"id": phoneID},
		"mode":        mode,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, session.Endpoints.normalized().authURL+"/verify/phone", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header = appleWebAuthSessionHeaders(session)
	req.Header.Set("Content-Type", "application/json")
	resp, err := session.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusGone || resp.StatusCode == http.StatusUnprocessableEntity {
		return newAppleWebTwoFactorDriftError("/verify/phone", resp.StatusCode, "SMS challenge delivery endpoint rejected request", newAppleWebAPIError(resp, body))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return newAppleWebAPIError(resp, body)
	}
	if isAppleWebHTMLResponse(resp, body) {
		return newAppleWebSchemaDriftError("/verify/phone", resp.StatusCode, "received HTML page instead of JSON when requesting SMS code", nil)
	}
	return nil
}

// appleWebSubmitTwoFactorCode verifies the 2FA code, trusts the session, and
// bootstraps App Store Connect Olympus session metadata.
func appleWebSubmitTwoFactorCode(ctx context.Context, session *appleWebAuthSession, code string) error {
	return sessionAdapter(session).SubmitTwoFactorCode(ctx, session, code)
}

func appleWebSubmitTwoFactorCodeDirect(ctx context.Context, session *appleWebAuthSession, code string) error {
	if session == nil || session.Client == nil {
		return errors.New("apple web session is required")
	}
	code = strings.TrimSpace(code)
	if code == "" {
		return errors.New("two-factor code is required")
	}
	if session.twoFactorMethod == "" {
		if _, err := appleWebPrepareTwoFactorDirect(ctx, session); err != nil {
			return err
		}
	}

	ep := session.Endpoints.normalized()
	var verifyURL string
	var verifyPath string
	var payloadObj map[string]any
	if session.twoFactorMethod == "phone" {
		verifyPath = "/verify/phone/securitycode"
		verifyURL = ep.authURL + verifyPath
		payloadObj = map[string]any{
			"securityCode": map[string]string{"code": code},
			"phoneNumber":  map[string]int{"id": session.twoFactorPhoneID},
			"mode":         session.twoFactorPhoneMode,
		}
	} else {
		verifyPath = "/verify/trusteddevice/securitycode"
		verifyURL = ep.authURL + verifyPath
		payloadObj = map[string]any{
			"securityCode": map[string]string{"code": code},
		}
	}
	payload, err := json.Marshal(payloadObj)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, verifyURL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header = appleWebAuthSessionHeaders(session)
	req.Header.Set("Content-Type", "application/json")
	resp, err := session.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusBadRequest {
		return fmt.Errorf("%w: %v", errAppleWebTwoFactorRejected, newAppleWebAPIError(resp, body))
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusGone {
		return newAppleWebTwoFactorDriftError(verifyPath, resp.StatusCode, "2FA verification endpoint returned an unexpected status", newAppleWebAPIError(resp, body))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return newAppleWebAPIError(resp, body)
	}

	// Trust the verified session so App Store Connect cookies are issued.
	trustReq, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.authURL+"/2sv/trust", nil)
	if err != nil {
		return err
	}
	trustReq.Header = appleWebAuthSessionHeaders(session)
	trustResp, err := session.Client.Do(trustReq)
	if err != nil {
		return err
	}
	defer trustResp.Body.Close()
	trustBody, err := io.ReadAll(trustResp.Body)
	if err != nil {
		return err
	}
	if trustResp.StatusCode < 200 || trustResp.StatusCode >= 300 {
		return newAppleWebTwoFactorDriftError("/2sv/trust", trustResp.StatusCode, "2FA trust step failed", newAppleWebAPIError(trustResp, trustBody))
	}

	info, err := fetchAppleWebSessionInfo(ctx, session.Client, ep)
	if err != nil {
		return fmt.Errorf("bootstrap App Store Connect session after 2FA: %w", err)
	}
	applyAppleWebSessionInfo(session, info)
	// Clear transient 2FA continuation material once session bootstrap succeeds.
	session.AppleIDSessionID = ""
	session.SCNT = ""
	session.twoFactorMethod = ""
	session.twoFactorPhoneID = 0
	session.twoFactorPhoneMode = ""
	session.twoFactorDestination = ""
	session.twoFactorCodeRequested = false
	return nil
}

func fetchAppleWebSessionInfo(ctx context.Context, client *http.Client, endpoints appleWebEndpoints) (*appleWebAuthSessionInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoints.olympusSessionURL(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, newAppleWebSessionExpiredError("/olympus/v1/session", resp.StatusCode, "App Store Connect rejected cached session cookies", newAppleWebAPIError(resp, body))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, newAppleWebAPIError(resp, body)
	}
	if isAppleWebHTMLResponse(resp, body) {
		return nil, newAppleWebSchemaDriftError("/olympus/v1/session", resp.StatusCode, "received HTML page instead of session JSON (possible login wall or endpoint change)", nil)
	}
	var info appleWebAuthSessionInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return nil, newAppleWebSchemaDriftError("/olympus/v1/session", resp.StatusCode, "decode session info JSON failed", err)
	}
	if info.Provider.ProviderID == 0 && len(info.AvailableProviders) == 0 && strings.TrimSpace(info.User.EmailAddress) == "" {
		return nil, newAppleWebSchemaDriftError("/olympus/v1/session", resp.StatusCode, "session response omitted expected provider and user fields", nil)
	}
	return &info, nil
}

func applyAppleWebSessionInfo(session *appleWebAuthSession, info *appleWebAuthSessionInfo) {
	if session == nil || info == nil {
		return
	}
	session.ProviderID = info.Provider.ProviderID
	session.PublicProviderID = strings.TrimSpace(info.Provider.PublicProviderID)
	session.ProviderName = strings.TrimSpace(info.Provider.Name)
	if info.Provider.ProviderID != 0 {
		session.TeamID = strconv.FormatInt(info.Provider.ProviderID, 10)
	}
	if email := strings.TrimSpace(info.User.EmailAddress); email != "" {
		session.UserEmail = email
	}
	session.AvailableProviders = info.AvailableProviders
}

// appleWebSelectProvider switches an authenticated App Store Connect web session
// to the requested provider/team. When selection.RefuseSwitchUnder is non-empty,
// switching away from the active provider is refused without sending a POST.
func appleWebSelectProvider(ctx context.Context, session *appleWebAuthSession, selection appleWebProviderSelection) error {
	return sessionAdapter(session).SelectProvider(ctx, session, selection)
}

func appleWebSelectProviderDirect(ctx context.Context, session *appleWebAuthSession, selection appleWebProviderSelection) error {
	if selection.empty() {
		return nil
	}
	if session == nil || session.Client == nil {
		return errors.New("apple web session is required")
	}
	ep := session.Endpoints.normalized()
	info, err := fetchAppleWebSessionInfo(ctx, session.Client, ep)
	if err != nil {
		return err
	}
	providers := info.AvailableProviders
	if len(providers) == 0 && info.Provider.ProviderID != 0 {
		providers = []appleWebProviderInfo{info.Provider}
	}
	var matched *appleWebProviderInfo
	for i := range providers {
		p := providers[i]
		idOK := selection.ProviderID != 0 && p.ProviderID == selection.ProviderID
		pubOK := selection.PublicProviderID != "" && strings.EqualFold(strings.TrimSpace(p.PublicProviderID), strings.TrimSpace(selection.PublicProviderID))
		if selection.ProviderID != 0 && selection.PublicProviderID != "" {
			if idOK && pubOK {
				matched = &p
				break
			}
			continue
		}
		if idOK || pubOK {
			matched = &p
			break
		}
	}
	if matched == nil {
		var names []string
		for _, p := range providers {
			names = append(names, formatAppleProvider(p))
		}
		if len(names) > 0 {
			return fmt.Errorf("%w: no matching provider (available: %s)", errAppleWebInvalidProvider, strings.Join(names, ", "))
		}
		return fmt.Errorf("%w: no matching provider", errAppleWebInvalidProvider)
	}
	if info.Provider.ProviderID == matched.ProviderID {
		applyAppleWebSessionInfo(session, info)
		return nil
	}
	if setting := strings.TrimSpace(selection.RefuseSwitchUnder); setting != "" {
		return fmt.Errorf("%s is set; refusing to switch the cached Apple web session from provider %s to %s (run nsgo publish apple login -provider %d first)",
			setting, formatAppleProvider(info.Provider), formatAppleProvider(*matched), matched.ProviderID)
	}

	payload, err := json.Marshal(map[string]any{
		"provider": map[string]int64{"providerId": matched.ProviderID},
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.olympusSessionURL(), bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Requested-With", "olympus-ui")
	resp, err := session.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return newAppleWebAPIError(resp, body)
	}

	refreshed, err := fetchAppleWebSessionInfo(ctx, session.Client, ep)
	if err != nil {
		return fmt.Errorf("refresh session after provider switch: %w", err)
	}
	if refreshed.Provider.ProviderID != matched.ProviderID {
		return fmt.Errorf("provider switch did not take effect: expected %d, got %d", matched.ProviderID, refreshed.Provider.ProviderID)
	}
	applyAppleWebSessionInfo(session, refreshed)
	session.DeveloperTeamID = ""
	return nil
}

func formatAppleProvider(p appleWebProviderInfo) string {
	parts := []string{strconv.FormatInt(p.ProviderID, 10)}
	if pub := strings.TrimSpace(p.PublicProviderID); pub != "" {
		parts = append(parts, pub)
	}
	if name := strings.TrimSpace(p.Name); name != "" {
		parts = append(parts, name)
	}
	return strings.Join(parts, " / ")
}

// --- Session cache & cross-process lock ---

type persistedAppleWebSession struct {
	Version          int                               `json:"version"`
	UpdatedAt        time.Time                         `json:"updated_at"`
	Generation       string                            `json:"generation,omitempty"`
	UserEmail        string                            `json:"user_email,omitempty"`
	ProviderID       int64                             `json:"provider_id,omitempty"`
	PublicProviderID string                            `json:"public_provider_id,omitempty"`
	ProviderName     string                            `json:"provider_name,omitempty"`
	DeveloperTeamID  string                            `json:"developer_team_id,omitempty"`
	Cookies          map[string][]applePersistedCookie `json:"cookies"`
}

type persistedAppleWebLast struct {
	Version int    `json:"version"`
	Key     string `json:"key"`
	Email   string `json:"email,omitempty"`
}

func appleWebAuthSessionCacheDir() (string, error) {
	if envDir := strings.TrimSpace(os.Getenv(appleWebAuthSessionDirEnv)); envDir != "" {
		return envDir, nil
	}
	root, err := appleWebUserCacheDir()
	if err != nil {
		return "", fmt.Errorf("resolve cache directory: %w", err)
	}
	return filepath.Join(root, "nsgo", "apple-web"), nil
}

func appleWebAuthSessionKey(appleID string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(appleID))))
	return hex.EncodeToString(sum[:])
}

func ensureAppleWebPrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to use symlink session directory %s", dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("session cache path %s is not a directory", dir)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
	}
	return nil
}

func withAppleWebSessionLock(ctx context.Context, dir string, fn func() error) error {
	if err := ensureAppleWebPrivateDir(dir); err != nil {
		return err
	}
	lockPath := filepath.Join(dir, "session.lock")
	if info, err := os.Lstat(lockPath); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to lock symlink %s", lockPath)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if runtime.GOOS != "windows" {
		if err := f.Chmod(0o600); err != nil {
			return err
		}
	}

	for {
		locked, err := tryLockFile(f)
		if err != nil {
			return err
		}
		if locked {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	defer func() { _ = unlockFile(f) }()
	return fn()
}

func writeAppleWebPrivateFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := ensureAppleWebPrivateDir(dir); err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to write through symlink %s", path)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-session-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if runtime.GOOS != "windows" {
		if err := tmp.Chmod(0o600); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func readPrivateFileBounded(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing to read symlink %s", path)
	}
	if info.Size() > appleWebAuthSessionCacheMaxBytes {
		return nil, fmt.Errorf("session file %s exceeds maximum size", path)
	}
	return os.ReadFile(path)
}

func randomHexToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// saveAppleWebAuthSession writes the session's cookies and metadata atomically under a lock.
// Passwords are never persisted.
func saveAppleWebAuthSession(ctx context.Context, session *appleWebAuthSession) error {
	if session == nil || session.Client == nil {
		return errors.New("apple web session is required")
	}
	email := strings.TrimSpace(session.UserEmail)
	if email == "" {
		return errors.New("apple web session has no Apple ID email")
	}
	jar, ok := session.Client.Jar.(*appleWebCookieJar)
	if !ok {
		return errors.New("apple web session does not use a persistable cookie jar")
	}
	dir, err := appleWebAuthSessionCacheDir()
	if err != nil {
		return err
	}
	key := appleWebAuthSessionKey(email)
	now := time.Now().UTC()
	gen := randomHexToken(16)
	rec := persistedAppleWebSession{
		Version:          appleWebAuthSessionCacheVersion,
		UpdatedAt:        now,
		Generation:       gen,
		UserEmail:        email,
		ProviderID:       session.ProviderID,
		PublicProviderID: session.PublicProviderID,
		ProviderName:     session.ProviderName,
		DeveloperTeamID:  session.DeveloperTeamID,
		Cookies:          jar.snapshot(session.Endpoints),
	}
	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	lastRaw, err := json.MarshalIndent(persistedAppleWebLast{
		Version: appleWebAuthSessionCacheVersion,
		Key:     key,
		Email:   email,
	}, "", "  ")
	if err != nil {
		return err
	}
	if err := withAppleWebSessionLock(ctx, dir, func() error {
		if err := writeAppleWebPrivateFileAtomic(filepath.Join(dir, "session-"+key+".json"), raw); err != nil {
			return err
		}
		return writeAppleWebPrivateFileAtomic(filepath.Join(dir, "last.json"), lastRaw)
	}); err != nil {
		return err
	}
	session.cachedUpdatedAt = now
	session.cachedGeneration = gen
	return nil
}

// loadAppleWebSession loads a cached Apple web session (for appleID, NSGO_APPLE_ID,
// or the last signed-in session) and validates it against App Store Connect.
func loadAppleWebSession(ctx context.Context, appleID string, opts appleWebClientOptions) (*appleWebAuthSession, error) {
	return resolveAppleWebAdapter(opts).LoadSession(ctx, appleID, opts)
}

func loadAppleWebSessionDirect(ctx context.Context, appleID string, opts appleWebClientOptions) (*appleWebAuthSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	dir, err := appleWebAuthSessionCacheDir()
	if err != nil {
		return nil, err
	}
	appleID = strings.TrimSpace(appleID)
	if appleID == "" {
		appleID = strings.TrimSpace(os.Getenv(appleWebIDEnv))
	}

	var rec persistedAppleWebSession
	var loadedKey string
	found := false
	err = withAppleWebSessionLock(ctx, dir, func() error {
		var key string
		if appleID != "" {
			key = appleWebAuthSessionKey(appleID)
		} else {
			lastData, err := readPrivateFileBounded(filepath.Join(dir, "last.json"))
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return err
			}
			var last persistedAppleWebLast
			if err := json.Unmarshal(lastData, &last); err != nil || strings.TrimSpace(last.Key) == "" {
				return nil
			}
			key = strings.TrimSpace(last.Key)
		}
		data, err := readPrivateFileBounded(filepath.Join(dir, "session-"+key+".json"))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if err := json.Unmarshal(data, &rec); err != nil {
			return fmt.Errorf("cached Apple web session is malformed: %w", err)
		}
		loadedKey = key
		found = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errAppleWebSessionMissing
	}

	jar, err := newAppleWebCookieJar()
	if err != nil {
		return nil, err
	}
	if jar.hydrate(rec.Cookies) == 0 {
		_, _ = deleteAppleWebSessionByKey(ctx, dir, loadedKey)
		return nil, newAppleWebSessionExpiredError("/olympus/v1/session", 0, "all cached Apple web cookies have expired; stale session cache removed", nil)
	}
	client := newAppleWebHTTPClient(jar, opts)
	ep := opts.endpoints.normalized()
	info, err := fetchAppleWebSessionInfo(ctx, client, ep)
	if err != nil {
		if errors.Is(err, errAppleWebSessionExpired) {
			_, _ = deleteAppleWebSessionByKey(ctx, dir, loadedKey)
		}
		return nil, err
	}
	if rec.UserEmail != "" && info.User.EmailAddress != "" && !strings.EqualFold(rec.UserEmail, info.User.EmailAddress) {
		_, _ = deleteAppleWebSessionByKey(ctx, dir, loadedKey)
		return nil, newAppleWebSessionExpiredError("/olympus/v1/session", http.StatusOK, "active Apple session account does not match cached account; stale session cache removed", nil)
	}
	session := &appleWebAuthSession{
		Client:           client,
		Endpoints:        ep,
		UserEmail:        strings.TrimSpace(rec.UserEmail),
		DeveloperTeamID:  strings.TrimSpace(rec.DeveloperTeamID),
		cachedUpdatedAt:  rec.UpdatedAt,
		cachedGeneration: rec.Generation,
		adapter:          resolveAppleWebAdapter(opts),
	}
	applyAppleWebSessionInfo(session, info)
	return session, nil
}

func deleteAppleWebSessionByKey(ctx context.Context, dir, key string) (bool, error) {
	if strings.TrimSpace(key) == "" {
		return false, nil
	}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	removed := false
	err := withAppleWebSessionLock(ctx, dir, func() error {
		path := filepath.Join(dir, "session-"+key+".json")
		if err := os.Remove(path); err == nil {
			removed = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if lastData, err := readPrivateFileBounded(filepath.Join(dir, "last.json")); err == nil {
			var last persistedAppleWebLast
			if json.Unmarshal(lastData, &last) == nil && last.Key == key {
				_ = os.Remove(filepath.Join(dir, "last.json"))
			}
		}
		return nil
	})
	return removed, err
}

// clearAppleWebSession atomically removes the cached session for appleID, or
// all cached sessions and temp artifacts when appleID is empty.
func clearAppleWebSession(ctx context.Context, appleID string) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	dir, err := appleWebAuthSessionCacheDir()
	if err != nil {
		return false, err
	}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	appleID = strings.TrimSpace(appleID)
	if appleID != "" {
		return deleteAppleWebSessionByKey(ctx, dir, appleWebAuthSessionKey(appleID))
	}
	removed := false
	err = withAppleWebSessionLock(ctx, dir, func() error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			name := e.Name()
			if name == "last.json" ||
				(strings.HasPrefix(name, "session-") && strings.HasSuffix(name, ".json")) ||
				strings.HasPrefix(name, ".tmp-session-") {
				if err := os.Remove(filepath.Join(dir, name)); err == nil {
					removed = true
				}
			}
		}
		return nil
	})
	return removed, err
}

// deleteAppleWebSession removes the cached session for appleID, or all cached
// sessions when appleID is empty.
func deleteAppleWebSession(ctx context.Context, appleID string) (bool, error) {
	return clearAppleWebSession(ctx, appleID)
}

// --- Shared Iris & Developer Portal client ---

type appleWebClient struct {
	session            *appleWebAuthSession
	adapter            appleWebSessionAdapter
	httpClient         *http.Client
	irisBaseURL        string
	appStoreOrigin     string
	developerPortalURL string

	minRequestInterval time.Duration
	rateLimitMu        sync.Mutex
	nextAllowedAt      time.Time

	developerMu           sync.Mutex
	developerCSRF         string
	developerCSRFTS       string
	developerTeamID       string
	developerTeamSelector string
}

func newAppleWebClient(session *appleWebAuthSession, minSpacing *time.Duration) *appleWebClient {
	ep := session.Endpoints.normalized()
	interval := appleWebDefaultMinSpacing
	if minSpacing != nil {
		interval = *minSpacing
	}
	return &appleWebClient{
		session:            session,
		adapter:            session.adapter,
		httpClient:         session.Client,
		irisBaseURL:        ep.irisV1URL(),
		appStoreOrigin:     ep.appStoreURL,
		developerPortalURL: ep.developerPortalURL,
		developerTeamID:    strings.TrimSpace(session.DeveloperTeamID),
		minRequestInterval: interval,
	}
}

func (c *appleWebClient) waitRateLimit(ctx context.Context) error {
	if c == nil || c.minRequestInterval <= 0 {
		return nil
	}
	for {
		c.rateLimitMu.Lock()
		now := time.Now()
		if c.nextAllowedAt.IsZero() || !now.Before(c.nextAllowedAt) {
			c.nextAllowedAt = now.Add(c.minRequestInterval)
			c.rateLimitMu.Unlock()
			return nil
		}
		wait := time.Until(c.nextAllowedAt)
		c.rateLimitMu.Unlock()
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			if !t.Stop() {
				<-t.C
			}
			return ctx.Err()
		case <-t.C:
		}
	}
}

func (c *appleWebClient) doIrisRequest(ctx context.Context, method, path string, body any) ([]byte, error) {
	if err := c.checkAdapterEnabled(path); err != nil {
		return nil, err
	}
	if err := c.waitRateLimit(ctx); err != nil {
		return nil, err
	}
	fullURL := strings.TrimSpace(path)
	if !strings.HasPrefix(fullURL, "https://") && !strings.HasPrefix(fullURL, "http://") {
		fullURL = strings.TrimRight(c.irisBaseURL, "/") + path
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
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Origin", c.appStoreOrigin)
	req.Header.Set("Referer", c.appStoreOrigin+"/")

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
		return nil, newAppleWebSessionExpiredError(path, resp.StatusCode, "App Store Connect Iris endpoint rejected session cookies", newAppleWebAPIError(resp, rawResp))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, newAppleWebAPIError(resp, rawResp)
	}
	if isAppleWebHTMLResponse(resp, rawResp) {
		return nil, newAppleWebSchemaDriftError(path, resp.StatusCode, "received HTML page instead of Iris JSON (possible login wall or endpoint change)", nil)
	}
	return rawResp, nil
}

type irisResource struct {
	Type          string                     `json:"type"`
	ID            string                     `json:"id"`
	Attributes    map[string]any             `json:"attributes"`
	Relationships map[string]json.RawMessage `json:"relationships"`
}

func (r irisResource) relationshipID(name string) string {
	raw, ok := r.Relationships[name]
	if !ok || len(bytes.TrimSpace(raw)) == 0 {
		return ""
	}
	var single struct {
		Data *struct {
			Type string `json:"type"`
			ID   string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &single); err == nil && single.Data != nil {
		return strings.TrimSpace(single.Data.ID)
	}
	return ""
}

func (c *appleWebClient) listIrisResources(ctx context.Context, path string) ([]irisResource, error) {
	var all []irisResource
	seen := make(map[string]bool)
	nextPath := path
	for nextPath != "" {
		if seen[nextPath] {
			return nil, fmt.Errorf("Apple web pagination loop detected at %s", nextPath)
		}
		seen[nextPath] = true
		body, err := c.doIrisRequest(ctx, http.MethodGet, nextPath, nil)
		if err != nil {
			return nil, err
		}
		var page struct {
			Data  json.RawMessage `json:"data"`
			Links map[string]any  `json:"links"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, newAppleWebSchemaDriftError(nextPath, http.StatusOK, "decode Apple web JSON failed", err)
		}
		if len(bytes.TrimSpace(page.Data)) == 0 {
			return nil, newAppleWebSchemaDriftError(nextPath, http.StatusOK, "Iris response omitted expected 'data' field", nil)
		}
		var items []irisResource
		if err := json.Unmarshal(page.Data, &items); err != nil {
			return nil, newAppleWebSchemaDriftError(nextPath, http.StatusOK, "Iris 'data' field has unexpected shape", err)
		}
		all = append(all, items...)
		rawNext, err := extractIrisNextLink(page.Links)
		if err != nil {
			return nil, err
		}
		if rawNext == "" {
			break
		}
		nextPath, err = normalizeIrisNextPath(rawNext, c.irisBaseURL)
		if err != nil {
			return nil, err
		}
	}
	return all, nil
}

func extractIrisNextLink(links map[string]any) (string, error) {
	if len(links) == 0 {
		return "", nil
	}
	raw, ok := links["next"]
	if !ok || raw == nil {
		return "", nil
	}
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v), nil
	case map[string]any:
		if href, ok := v["href"].(string); ok {
			return strings.TrimSpace(href), nil
		}
		if u, ok := v["url"].(string); ok {
			return strings.TrimSpace(u), nil
		}
		return "", errors.New("pagination next link object missing href/url")
	default:
		return "", fmt.Errorf("unsupported pagination next link type %T", raw)
	}
}

func normalizeIrisNextPath(nextLink, baseURL string) (string, error) {
	baseParsed, err := url.Parse(baseURL)
	if err != nil {
		return "", err
	}
	nextParsed, err := url.Parse(nextLink)
	if err != nil {
		return "", err
	}
	if nextParsed.Fragment != "" || nextParsed.User != nil {
		return "", errors.New("invalid pagination next link")
	}
	basePath := strings.TrimSuffix(baseParsed.EscapedPath(), "/")
	var nextPath string
	if nextParsed.IsAbs() {
		if !strings.EqualFold(nextParsed.Scheme, baseParsed.Scheme) || !strings.EqualFold(nextParsed.Host, baseParsed.Host) {
			return "", fmt.Errorf("pagination next link host %q does not match %q", nextParsed.Host, baseParsed.Host)
		}
		nextPath = nextParsed.EscapedPath()
		if basePath != "" && nextPath != basePath && !strings.HasPrefix(nextPath, basePath+"/") {
			return "", fmt.Errorf("pagination next link path %q is outside %q", nextPath, basePath)
		}
	} else {
		if nextParsed.Host != "" {
			return "", errors.New("pagination next link must not set host without scheme")
		}
		nextPath = nextParsed.EscapedPath()
	}
	if basePath != "" && (nextPath == basePath || strings.HasPrefix(nextPath, basePath+"/")) {
		nextPath = strings.TrimPrefix(nextPath, basePath)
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

// --- Developer Portal session layer (shared for Developer Portal features) ---

type appleDeveloperPortalTeam struct {
	TeamID string `json:"teamId"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

// ensureDeveloperPortalSession establishes Developer Portal team and CSRF
// context on top of an authenticated App Store Connect web session.
func (c *appleWebClient) ensureDeveloperPortalSession(ctx context.Context) (string, error) {
	teams, err := c.listDeveloperPortalTeams(ctx)
	if err != nil {
		return "", err
	}
	if len(teams) == 0 {
		return "", errors.New("Apple account has no Developer Portal team")
	}
	c.developerMu.Lock()
	selector := c.developerTeamSelector
	cachedTeamID := c.developerTeamID
	c.developerMu.Unlock()

	var chosen *appleDeveloperPortalTeam
	match := func(pred func(appleDeveloperPortalTeam) bool) *appleDeveloperPortalTeam {
		for i := range teams {
			if pred(teams[i]) {
				return &teams[i]
			}
		}
		return nil
	}
	switch {
	case selector != "":
		chosen = match(func(t appleDeveloperPortalTeam) bool {
			return strings.EqualFold(t.TeamID, selector) || strings.EqualFold(t.Name, selector)
		})
		if chosen == nil {
			return "", fmt.Errorf("Developer Portal team %q not found", selector)
		}
	case cachedTeamID != "":
		chosen = match(func(t appleDeveloperPortalTeam) bool { return strings.EqualFold(t.TeamID, cachedTeamID) })
	case c.session != nil && c.session.PublicProviderID != "":
		chosen = match(func(t appleDeveloperPortalTeam) bool { return strings.EqualFold(t.TeamID, c.session.PublicProviderID) })
	}
	if chosen == nil && c.session != nil && c.session.ProviderName != "" {
		chosen = match(func(t appleDeveloperPortalTeam) bool { return strings.EqualFold(t.Name, c.session.ProviderName) })
	}
	if chosen == nil {
		if len(teams) == 1 {
			chosen = &teams[0]
		} else {
			return "", fmt.Errorf("multiple Developer Portal teams available (%d); select one explicitly", len(teams))
		}
	}

	c.developerMu.Lock()
	c.developerTeamID = chosen.TeamID
	c.developerMu.Unlock()
	if c.session != nil {
		c.session.DeveloperTeamID = chosen.TeamID
	}
	return chosen.TeamID, nil
}

func (c *appleWebClient) listDeveloperPortalTeams(ctx context.Context) ([]appleDeveloperPortalTeam, error) {
	if err := c.checkAdapterEnabled(appleWebDeveloperPortalTeamsPath); err != nil {
		return nil, err
	}
	if err := c.waitRateLimit(ctx); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.developerPortalURL, "/")+appleWebDeveloperPortalTeamsPath, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json, text/javascript, */*; q=0.01")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	httpClient := *c.httpClient
	prevCheck := httpClient.CheckRedirect
	httpClient.CheckRedirect = func(redirect *http.Request, via []*http.Request) error {
		if !sameApplePortalOrigin(req.URL, redirect.URL) {
			return newAppleWebSessionExpiredError(appleWebDeveloperPortalTeamsPath, http.StatusFound, "Developer Portal redirected to "+redirect.URL.Host, nil)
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
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	c.captureDeveloperPortalCSRF(resp.Header)
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, newAppleWebSessionExpiredError(appleWebDeveloperPortalTeamsPath, resp.StatusCode, "Developer Portal rejected session cookies", newAppleWebAPIError(resp, body))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, newAppleWebAPIError(resp, body)
	}
	if isAppleWebHTMLResponse(resp, body) {
		return nil, newAppleWebSchemaDriftError(appleWebDeveloperPortalTeamsPath, resp.StatusCode, "received HTML page instead of Developer Portal teams JSON", nil)
	}
	var rawObj map[string]json.RawMessage
	if err := json.Unmarshal(body, &rawObj); err != nil {
		return nil, newAppleWebSchemaDriftError(appleWebDeveloperPortalTeamsPath, resp.StatusCode, "decode Developer Portal teams JSON failed", err)
	}
	_, hasTeams := rawObj["teams"]
	_, hasData := rawObj["data"]
	if !hasTeams && !hasData {
		return nil, newAppleWebSchemaDriftError(appleWebDeveloperPortalTeamsPath, resp.StatusCode, "Developer Portal response omitted expected 'teams' field", nil)
	}
	var payload struct {
		Teams []appleDeveloperPortalTeam `json:"teams"`
		Data  struct {
			Teams []appleDeveloperPortalTeam `json:"teams"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, newAppleWebSchemaDriftError(appleWebDeveloperPortalTeamsPath, resp.StatusCode, "decode Developer Portal teams payload failed", err)
	}
	teams := payload.Teams
	if len(teams) == 0 {
		teams = payload.Data.Teams
	}
	out := make([]appleDeveloperPortalTeam, 0, len(teams))
	for _, t := range teams {
		t.TeamID = strings.TrimSpace(t.TeamID)
		t.Name = strings.TrimSpace(t.Name)
		if t.TeamID != "" {
			out = append(out, t)
		}
	}
	return out, nil
}

func (c *appleWebClient) captureDeveloperPortalCSRF(h http.Header) {
	csrf := strings.TrimSpace(h.Get("csrf"))
	ts := strings.TrimSpace(h.Get("csrf_ts"))
	if csrf == "" && ts == "" {
		return
	}
	c.developerMu.Lock()
	defer c.developerMu.Unlock()
	if csrf != "" {
		c.developerCSRF = csrf
	}
	if ts != "" {
		c.developerCSRFTS = ts
	}
}

func newAppleWebAPIError(resp *http.Response, body []byte) *appleWebAPIError {
	return &appleWebAPIError{
		Status:         resp.StatusCode,
		AppleRequestID: strings.TrimSpace(resp.Header.Get("X-Apple-Request-UUID")),
		CorrelationKey: strings.TrimSpace(resp.Header.Get("X-Apple-Jingle-Correlation-Key")),
		Codes:          extractAppleServiceErrorCodes(body),
		rawBody:        body,
	}
}

func extractAppleServiceErrorCodes(body []byte) []string {
	var payload struct {
		ServiceErrors []struct {
			Code string `json:"code"`
		} `json:"serviceErrors"`
		Errors []struct {
			Code string `json:"code"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil
	}
	var codes []string
	for _, e := range payload.ServiceErrors {
		if c := strings.TrimSpace(e.Code); c != "" {
			codes = append(codes, c)
		}
	}
	for _, e := range payload.Errors {
		if c := strings.TrimSpace(e.Code); c != "" {
			codes = append(codes, c)
		}
	}
	return codes
}

// --- CLI: nsgo publish apple login|status|logout|create|ids|api-keys ---

func publishAppleWeb(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("publish apple: use login, status, logout, create, ids or api-keys")
	}
	switch sub, rest := args[0], args[1:]; sub {
	case "login":
		return publishAppleWebLogin(ctx, rest, appleWebClientOptions{})
	case "status":
		return publishAppleWebStatus(ctx, rest, appleWebClientOptions{})
	case "logout":
		return publishAppleWebLogout(ctx, rest)
	case "create":
		return publishAppStoreCreateCommand(ctx, rest)
	case "ids":
		return publishApplePortalIDs(ctx, rest, appleWebClientOptions{})
	case "api-keys":
		return publishAppleAPIKeys(ctx, rest)
	default:
		return fmt.Errorf("publish apple: unknown subcommand %q (use login, status, logout, create, ids or api-keys)", sub)
	}
}

func publishAppleWebLogin(ctx context.Context, args []string, opts appleWebClientOptions) error {
	fs := flag.NewFlagSet("publish apple login", flag.ExitOnError)
	appleID := fs.String("apple-id", "", "Apple ID email (default: NSGO_APPLE_ID or prompt)")
	provider := fs.String("provider", "", "App Store Connect provider ID or public provider ID to select (default: NSGO_APPLE_PROVIDER)")
	twoFactorCmd := fs.String("two-factor-code-command", "", "shell `command` that prints the two-factor verification code (default: NSGO_APPLE_2FA_CODE_COMMAND)")
	twoFactorMode := fs.String("two-factor-mode", "trusted", "two-factor delivery mode: `trusted` (trusted device) or `sms`")
	if err := parseCommand(fs, args, 0); err != nil {
		return err
	}
	adapter := resolveAppleWebAdapter(opts)
	if !adapter.Enabled() {
		return newAppleWebDisabledError("publish apple login", appleWebDisableEnv+" is set")
	}

	email := strings.TrimSpace(*appleID)
	if email == "" {
		email = strings.TrimSpace(os.Getenv(appleWebIDEnv))
	}
	if email == "" {
		if !stdinIsTerminal() {
			return fmt.Errorf("publish apple login: pass -apple-id or set %s", appleWebIDEnv)
		}
		var err error
		email, err = promptLine("Apple ID: ")
		if err != nil {
			return err
		}
		email = strings.TrimSpace(email)
		if email == "" {
			return errors.New("publish apple login: Apple ID is required")
		}
	}

	password := os.Getenv(appleWebPasswordEnv)
	if strings.TrimSpace(password) == "" {
		if !stdinIsTerminal() {
			return fmt.Errorf("publish apple login: password required; run interactively or set %s (never store it in the project)", appleWebPasswordEnv)
		}
		var err error
		password, err = readSecretFromTerminal("Password: ")
		if err != nil {
			return err
		}
		if strings.TrimSpace(password) == "" {
			return errors.New("publish apple login: password is required")
		}
	}

	mode := strings.ToLower(strings.TrimSpace(*twoFactorMode))
	if mode != "trusted" && mode != "sms" {
		return fmt.Errorf("publish apple login: -two-factor-mode must be trusted or sms (got %q)", *twoFactorMode)
	}

	codeCmd := strings.TrimSpace(*twoFactorCmd)
	if codeCmd == "" {
		codeCmd = strings.TrimSpace(os.Getenv(appleWeb2FACommandEnv))
	}

	session, err := adapter.Login(ctx, appleWebLoginCredentials{
		Username: email,
		Password: password,
	}, opts)
	if err != nil {
		if _, ok := errors.AsType[*appleWebTwoFactorRequiredError](err); !ok {
			return err
		}
		session.twoFactorModePreference = mode
		challenge, prepErr := adapter.PrepareTwoFactor(ctx, session)
		if prepErr != nil {
			return prepErr
		}
		code, codeErr := obtainTwoFactorCode(ctx, challenge, codeCmd)
		if codeErr != nil {
			return codeErr
		}
		if submitErr := adapter.SubmitTwoFactorCode(ctx, session, code); submitErr != nil {
			return submitErr
		}
	}

	provRaw := strings.TrimSpace(*provider)
	if provRaw == "" {
		provRaw = strings.TrimSpace(os.Getenv(appleWebProviderEnv))
	}
	if sel := parseAppleProviderSelection(provRaw); !sel.empty() {
		if err := adapter.SelectProvider(ctx, session, sel); err != nil {
			return err
		}
	}

	if err := adapter.SaveSession(ctx, session); err != nil {
		return fmt.Errorf("save Apple web session: %w", err)
	}
	if session.ProviderID != 0 {
		done("signed in to App Store Connect as %s (%s)", session.UserEmail, formatAppleProvider(appleWebProviderInfo{
			ProviderID:       session.ProviderID,
			PublicProviderID: session.PublicProviderID,
			Name:             session.ProviderName,
		}))
	} else {
		done("signed in to App Store Connect as %s", session.UserEmail)
	}
	return nil
}

func publishAppleWebStatus(ctx context.Context, args []string, opts appleWebClientOptions) error {
	fs := flag.NewFlagSet("publish apple status", flag.ExitOnError)
	appleID := fs.String("apple-id", "", "Apple ID email (default: NSGO_APPLE_ID or last cached session)")
	if err := parseCommand(fs, args, 0); err != nil {
		return err
	}
	adapter := resolveAppleWebAdapter(opts)
	if !adapter.Enabled() {
		return newAppleWebDisabledError("publish apple status", appleWebDisableEnv+" is set")
	}
	session, err := adapter.LoadSession(ctx, *appleID, opts)
	if err != nil {
		return formatAppleWebSessionRequiredError(err)
	}
	done("Apple web session active for %s (provider %s)", session.UserEmail, formatAppleProvider(appleWebProviderInfo{
		ProviderID:       session.ProviderID,
		PublicProviderID: session.PublicProviderID,
		Name:             session.ProviderName,
	}))
	if len(session.AvailableProviders) > 1 {
		for _, p := range session.AvailableProviders {
			detail("available provider: %s", formatAppleProvider(p))
		}
	}
	return nil
}

func publishAppleWebLogout(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("publish apple logout", flag.ExitOnError)
	appleID := fs.String("apple-id", "", "Apple ID email to sign out (default: remove all cached sessions)")
	if err := parseCommand(fs, args, 0); err != nil {
		return err
	}
	removed, err := clearAppleWebSession(ctx, *appleID)
	if err != nil {
		return err
	}
	if removed {
		done("removed cached Apple web session")
	} else {
		done("no cached Apple web session to remove")
	}
	return nil
}

func formatAppleWebSessionRequiredError(err error) error {
	if _, ok := errors.AsType[*appleWebDiagnosticError](err); ok {
		return err
	}
	if errors.Is(err, errAppleWebSessionMissing) {
		return errors.New("no cached Apple web session found; sign in first with: nsgo publish apple login")
	}
	if errors.Is(err, errAppleWebSessionExpired) {
		return errors.New("cached Apple web session expired; sign in again with: nsgo publish apple login")
	}
	return err
}

func obtainTwoFactorCode(ctx context.Context, challenge *appleWebTwoFactorChallenge, command string) (string, error) {
	if strings.TrimSpace(command) != "" {
		return runTwoFactorCodeCommand(ctx, command)
	}
	if !stdinIsTerminal() {
		return "", fmt.Errorf("two-factor code required; run interactively or set -two-factor-code-command / %s", appleWeb2FACommandEnv)
	}
	prompt := "Two-factor code (trusted device): "
	if challenge != nil && challenge.Method == "phone" {
		if challenge.Destination != "" {
			prompt = fmt.Sprintf("Two-factor code (SMS to %s): ", challenge.Destination)
		} else {
			prompt = "Two-factor code (SMS): "
		}
	}
	code, err := promptLine(prompt)
	if err != nil {
		return "", err
	}
	code = strings.TrimSpace(code)
	if code == "" {
		return "", errors.New("two-factor code is required")
	}
	return code, nil
}

func runTwoFactorCodeCommand(ctx context.Context, command string) (string, error) {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "cmd", "/C", command)
	} else {
		cmd = exec.CommandContext(ctx, "sh", "-c", command)
	}
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("two-factor code command failed: %w", err)
	}
	code := strings.TrimSpace(string(out))
	if code == "" {
		return "", errors.New("two-factor code command produced empty output")
	}
	return code, nil
}

func promptLine(prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && err != io.EOF {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}
