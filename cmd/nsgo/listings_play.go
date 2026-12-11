package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/compute/metadata"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const (
	defaultGooglePlayBaseURL          = "https://androidpublisher.googleapis.com"
	defaultGooglePlayReportingBaseURL = "https://playdeveloperreporting.googleapis.com"
	defaultGooglePlayTokenURL         = "https://oauth2.googleapis.com/token"
	googlePlayPublisherScope          = "https://www.googleapis.com/auth/androidpublisher"
	googlePlayReportingScope          = "https://www.googleapis.com/auth/playdeveloperreporting"
	googlePlayReportsScope            = "https://www.googleapis.com/auth/devstorage.read_only"
	googlePlayServiceAccountEnvVar    = "NSGO_PLAY_SERVICE_ACCOUNT"
	googleAppCredentialsEnvVar        = "GOOGLE_APPLICATION_CREDENTIALS"
)

// findGoogleDefaultCredentials and googleMetadataEmail are seams for testing ADC fallback deterministically.
var (
	findGoogleDefaultCredentials = func(ctx context.Context, scopes ...string) (*google.Credentials, error) {
		return google.FindDefaultCredentials(ctx, scopes...)
	}
	googleMetadataEmail = func(ctx context.Context) string {
		if !metadata.OnGCE() {
			return ""
		}
		email, err := metadata.GetWithContext(ctx, "instance/service-accounts/default/email")
		if err != nil {
			return ""
		}
		return strings.TrimSpace(email)
	}
)

type googlePlayCredentialInfo struct {
	Type    string
	Account string
	Source  string
}

func (c googlePlayCredentialInfo) identity() string {
	switch {
	case c.Account != "" && c.Type != "":
		return fmt.Sprintf("%s (%s)", c.Account, c.Type)
	case c.Account != "":
		return c.Account
	case c.Type != "":
		return c.Type + " credentials"
	default:
		return ""
	}
}

func (c googlePlayCredentialInfo) summary() string {
	var parts []string
	if c.Type != "" {
		parts = append(parts, c.Type)
	}
	if c.Account != "" {
		parts = append(parts, c.Account)
	}
	label := strings.Join(parts, " ")
	if c.Source != "" {
		if label != "" {
			return fmt.Sprintf("%s (%s)", label, c.Source)
		}
		return c.Source
	}
	return label
}

type googlePlayClient struct {
	baseURL       string
	uploadBaseURL string
	httpClient    *http.Client
	tokenFunc     func(ctx context.Context) (string, error)
	credential    googlePlayCredentialInfo
}

func (c *googlePlayClient) credentialSummary() string {
	if c == nil {
		return ""
	}
	return c.credential.summary()
}

type googleServiceAccount struct {
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
	TokenURI    string `json:"token_uri"`
}

func hasExplicitGooglePlayCredentialsEnv() bool {
	return strings.TrimSpace(os.Getenv(googlePlayServiceAccountEnvVar)) != "" ||
		strings.TrimSpace(os.Getenv(googleAppCredentialsEnvVar)) != ""
}

func newGooglePlayClientFromEnv(ctx context.Context) (*googlePlayClient, error) {
	return googlePlayClientFromEnv(ctx, nil)
}

// googlePlayClientFromEnv authenticates to Google Play using NSGO_PLAY_SERVICE_ACCOUNT when set,
// or falls back to Application Default Credentials with the androidpublisher scope.
// Requests use httpClient, or a client with a 60-second timeout when it is nil.
func googlePlayClientFromEnv(ctx context.Context, httpClient *http.Client) (*googlePlayClient, error) {
	return googlePlayClientFromEnvWithScope(ctx, defaultGooglePlayBaseURL, googlePlayPublisherScope, httpClient)
}

// googlePlayReportingClientFromEnv authenticates to the Google Play Developer
// Reporting API using the same credentials as googlePlayClientFromEnv with the
// playdeveloperreporting scope.
func googlePlayReportingClientFromEnv(ctx context.Context, httpClient *http.Client) (*googlePlayClient, error) {
	return googlePlayClientFromEnvWithScope(ctx, defaultGooglePlayReportingBaseURL, googlePlayReportingScope, httpClient)
}

func googlePlayClientFromEnvWithScope(ctx context.Context, baseURL, scope string, httpClient *http.Client) (*googlePlayClient, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 60 * time.Second}
	}
	if raw := strings.TrimSpace(os.Getenv(googlePlayServiceAccountEnvVar)); raw != "" {
		return newGooglePlayClientFromServiceAccountWithScope(raw, baseURL, scope, httpClient)
	}
	return newGooglePlayClientFromADCWithScope(ctx, baseURL, scope, httpClient)
}

func newGooglePlayClientFromADC(ctx context.Context, baseURL string, httpClient *http.Client) (*googlePlayClient, error) {
	return newGooglePlayClientFromADCWithScope(ctx, baseURL, googlePlayPublisherScope, httpClient)
}

func newGooglePlayClientFromADCWithScope(ctx context.Context, baseURL, scope string, httpClient *http.Client) (*googlePlayClient, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 60 * time.Second}
	}
	authCtx := context.WithValue(ctx, oauth2.HTTPClient, httpClient)
	creds, err := findGoogleDefaultCredentials(authCtx, scope)
	if err != nil {
		return nil, formatGooglePlayMissingCredentialsError(err)
	}
	if creds == nil || creds.TokenSource == nil {
		return nil, formatGooglePlayMissingCredentialsError(errors.New("Application Default Credentials returned no token source"))
	}
	info := describeGoogleADCCredentials(ctx, creds)
	return newGooglePlayClientFromTokenSource(creds.TokenSource, info, baseURL, httpClient), nil
}

func newGooglePlayClientFromTokenSource(ts oauth2.TokenSource, cred googlePlayCredentialInfo, baseURL string, httpClient *http.Client) *googlePlayClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 60 * time.Second}
	}
	return &googlePlayClient{
		baseURL:       baseURL,
		uploadBaseURL: baseURL,
		httpClient:    httpClient,
		credential:    cred,
		tokenFunc: func(ctx context.Context) (string, error) {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			tok, err := ts.Token()
			if err != nil {
				return "", err
			}
			if tok == nil || tok.AccessToken == "" {
				return "", errors.New("Google OAuth2 returned an empty access token")
			}
			return tok.AccessToken, nil
		},
	}
}

func describeGoogleADCCredentials(ctx context.Context, creds *google.Credentials) googlePlayCredentialInfo {
	info := googlePlayCredentialInfo{Source: "Application Default Credentials"}
	if creds == nil {
		return info
	}
	if len(creds.JSON) == 0 {
		info.Type = "metadata_server"
		info.Account = googleMetadataEmail(ctx)
		return info
	}
	var meta struct {
		Type                           string `json:"type"`
		ClientEmail                    string `json:"client_email"`
		Account                        string `json:"account"`
		ServiceAccountImpersonationURL string `json:"service_account_impersonation_url"`
	}
	if err := json.Unmarshal(creds.JSON, &meta); err != nil {
		return info
	}
	info.Type = strings.TrimSpace(meta.Type)
	switch {
	case strings.TrimSpace(meta.ClientEmail) != "":
		info.Account = strings.TrimSpace(meta.ClientEmail)
	case strings.TrimSpace(meta.ServiceAccountImpersonationURL) != "":
		info.Account = impersonatedServiceAccountEmail(meta.ServiceAccountImpersonationURL)
	case strings.TrimSpace(meta.Account) != "":
		info.Account = strings.TrimSpace(meta.Account)
	}
	return info
}

// impersonatedServiceAccountEmail extracts the service account email from an IAM Credentials
// generateAccessToken URL such as https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/<email>:generateAccessToken.
func impersonatedServiceAccountEmail(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	const marker = "/serviceAccounts/"
	_, rest, ok := strings.Cut(u.Path, marker)
	if !ok {
		return ""
	}
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		rest = rest[:slash]
	}
	if colon := strings.IndexByte(rest, ':'); colon >= 0 {
		rest = rest[:colon]
	}
	rest = strings.TrimSpace(rest)
	if !strings.Contains(rest, "@") {
		return ""
	}
	return rest
}

func formatGooglePlayMissingCredentialsError(adcErr error) error {
	options := fmt.Sprintf("set %s to a service account JSON key or file path, or configure Application Default Credentials (for example, `gcloud auth application-default login --impersonate-service-account=<service-account>`, %s, or Workload Identity Federation)", googlePlayServiceAccountEnvVar, googleAppCredentialsEnvVar)
	msg := sanitizeGoogleCredentialsError(adcErr)
	if msg == "" || (os.Getenv(googleAppCredentialsEnvVar) == "" && strings.Contains(msg, "could not find default credentials")) {
		return authError(storeTargetPlay, fmt.Errorf("Google Play credentials missing: %s", options))
	}
	return authError(storeTargetPlay, fmt.Errorf("Google Play credentials: %s (%s)", msg, options))
}

func sanitizeGoogleCredentialsError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if gac := os.Getenv(googleAppCredentialsEnvVar); gac != "" && strings.Contains(msg, gac) && looksLikeCredentialSecret(gac) {
		msg = strings.ReplaceAll(msg, gac, "<redacted>")
	}
	return msg
}

func looksLikeCredentialSecret(s string) bool {
	trimmed := strings.TrimSpace(s)
	return strings.HasPrefix(trimmed, "{") ||
		strings.ContainsAny(trimmed, "\r\n") ||
		strings.Contains(trimmed, "PRIVATE KEY") ||
		strings.Contains(trimmed, "private_key") ||
		strings.Contains(trimmed, "refresh_token") ||
		strings.Contains(trimmed, "client_secret")
}

func newGooglePlayClientFromServiceAccount(jsonOrPath, baseURL string, httpClient *http.Client) (*googlePlayClient, error) {
	return newGooglePlayClientFromServiceAccountWithScope(jsonOrPath, baseURL, googlePlayPublisherScope, httpClient)
}

func newGooglePlayClientFromServiceAccountWithScope(jsonOrPath, baseURL, scope string, httpClient *http.Client) (*googlePlayClient, error) {
	var data []byte
	if strings.HasPrefix(strings.TrimSpace(jsonOrPath), "{") {
		data = []byte(jsonOrPath)
	} else {
		var err error
		data, err = os.ReadFile(jsonOrPath)
		if err != nil {
			// The value may be a mangled key rather than a path, so leave it out of the error.
			if pathErr, ok := errors.AsType[*os.PathError](err); ok {
				err = pathErr.Err
			}
			return nil, authError(storeTargetPlay, fmt.Errorf("Google Play service account: read %s: %w", googlePlayServiceAccountEnvVar, err))
		}
	}
	var sa googleServiceAccount
	if err := json.Unmarshal(data, &sa); err != nil {
		return nil, authError(storeTargetPlay, fmt.Errorf("Google Play service account: %w", err))
	}
	if sa.ClientEmail == "" || sa.PrivateKey == "" {
		return nil, authError(storeTargetPlay, errors.New("Google Play service account JSON requires client_email and private_key"))
	}
	if sa.TokenURI == "" {
		sa.TokenURI = defaultGooglePlayTokenURL
	}
	privKey, err := parseRSAPrivateKey(sa.PrivateKey)
	if err != nil {
		return nil, authError(storeTargetPlay, fmt.Errorf("Google Play service account private_key: %w", err))
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 60 * time.Second}
	}
	var mu sync.Mutex
	var cachedToken string
	var cachedExpiry time.Time
	return &googlePlayClient{
		baseURL:       baseURL,
		uploadBaseURL: baseURL,
		httpClient:    httpClient,
		credential: googlePlayCredentialInfo{
			Type:    "service_account",
			Account: sa.ClientEmail,
			Source:  googlePlayServiceAccountEnvVar,
		},
		tokenFunc: func(ctx context.Context) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			if cachedToken != "" && time.Now().Add(time.Minute).Before(cachedExpiry) {
				return cachedToken, nil
			}
			tok, expiresIn, err := fetchGooglePlayAccessTokenWithScope(ctx, httpClient, sa.ClientEmail, sa.TokenURI, scope, privKey, time.Now())
			if err != nil {
				return "", err
			}
			cachedToken = tok
			if expiresIn <= 0 {
				expiresIn = 3600
			}
			cachedExpiry = time.Now().Add(time.Duration(expiresIn) * time.Second)
			return cachedToken, nil
		},
	}, nil
}

func parseRSAPrivateKey(pemText string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemText))
	if block == nil {
		return nil, errors.New("not a valid PEM private key")
	}
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rsaKey, ok := k.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("expected an RSA private key")
		}
		return rsaKey, nil
	}
	return x509.ParsePKCS1PrivateKey(block.Bytes)
}

func signGoogleServiceAccountJWT(email, tokenURI string, key *rsa.PrivateKey, now time.Time) (string, error) {
	return signGoogleServiceAccountJWTWithScope(email, tokenURI, googlePlayPublisherScope, key, now)
}

func signGoogleServiceAccountJWTWithScope(email, tokenURI, scope string, key *rsa.PrivateKey, now time.Time) (string, error) {
	headerBytes, err := json.Marshal(map[string]string{
		"alg": "RS256",
		"typ": "JWT",
	})
	if err != nil {
		return "", err
	}
	claimsBytes, err := json.Marshal(map[string]any{
		"iss":   email,
		"scope": scope,
		"aud":   tokenURI,
		"iat":   now.Unix(),
		"exp":   now.Add(time.Hour).Unix(),
	})
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	signingInput := enc.EncodeToString(headerBytes) + "." + enc.EncodeToString(claimsBytes)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + enc.EncodeToString(sig), nil
}

// oauthTokenError is a non-2xx response from Google's OAuth2 token endpoint.
type oauthTokenError struct {
	StatusCode int
	Code       string
	Body       string
}

func (e *oauthTokenError) Error() string {
	return fmt.Sprintf("Google OAuth2 token exchange failed (HTTP %d): %s", e.StatusCode, e.Body)
}

func fetchGooglePlayAccessToken(ctx context.Context, client *http.Client, email, tokenURI string, key *rsa.PrivateKey, now time.Time) (string, int, error) {
	return fetchGooglePlayAccessTokenWithScope(ctx, client, email, tokenURI, googlePlayPublisherScope, key, now)
}

func fetchGooglePlayAccessTokenWithScope(ctx context.Context, client *http.Client, email, tokenURI, scope string, key *rsa.PrivateKey, now time.Time) (string, int, error) {
	assertion, err := signGoogleServiceAccountJWTWithScope(email, tokenURI, scope, key, now)
	if err != nil {
		return "", 0, authError(storeTargetPlay, err)
	}
	form := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":  {assertion},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURI, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		wrapped := fmt.Errorf("Google OAuth2 token exchange: %w", err)
		if errors.Is(err, context.Canceled) {
			return "", 0, wrapped
		}
		return "", 0, networkError(storeTargetPlay, wrapped)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return "", 0, err
		}
		return "", 0, networkError(storeTargetPlay, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var payload struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &payload)
		return "", 0, &oauthTokenError{
			StatusCode: resp.StatusCode,
			Code:       strings.TrimSpace(payload.Error),
			Body:       strings.TrimSpace(string(raw)),
		}
	}
	var tokenResp struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &tokenResp); err != nil {
		return "", 0, err
	}
	if tokenResp.AccessToken == "" {
		return "", 0, authError(storeTargetPlay, errors.New("Google OAuth2 token exchange returned empty access_token"))
	}
	return tokenResp.AccessToken, tokenResp.ExpiresIn, nil
}

func (c *googlePlayClient) client() *http.Client {
	if c.httpClient != nil {
		return c.httpClient
	}
	return http.DefaultClient
}

func (c *googlePlayClient) base() string {
	if c.baseURL != "" {
		return strings.TrimRight(c.baseURL, "/")
	}
	return defaultGooglePlayBaseURL
}

func (c *googlePlayClient) uploadBase() string {
	if c.uploadBaseURL != "" {
		return strings.TrimRight(c.uploadBaseURL, "/")
	}
	return c.base()
}

func (c *googlePlayClient) authorizationHeader(ctx context.Context) (string, error) {
	if c.tokenFunc == nil {
		return "", nil
	}
	token, err := c.tokenFunc(ctx)
	if err != nil {
		var wrapped error
		if id := c.credential.identity(); id != "" {
			wrapped = fmt.Errorf("Google Play auth (%s): %w", id, err)
		} else {
			wrapped = fmt.Errorf("Google Play auth: %w", err)
		}
		if errors.Is(err, context.Canceled) {
			return "", wrapped
		}
		if _, ok := errors.AsType[*oauthTokenError](err); ok {
			return "", wrapped
		}
		if _, ok := errors.AsType[*oauth2.RetrieveError](err); ok {
			return "", wrapped
		}
		if _, ok := errors.AsType[*publishError](err); ok {
			return "", wrapped
		}
		if isNetworkError(err) {
			return "", networkError(storeTargetPlay, wrapped)
		}
		return "", authError(storeTargetPlay, wrapped)
	}
	return "Bearer " + token, nil
}

func (c *googlePlayClient) parseError(method, path string, status int, raw []byte) error {
	err := parseGooglePlayError(method, path, status, raw)
	if playErr, ok := errors.AsType[*googlePlayError](err); ok {
		playErr.Credential = c.credential
	}
	return err
}

func (c *googlePlayClient) doJSON(ctx context.Context, method, path string, reqBody, respBody any) error {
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
	req.Header.Set("Accept", "application/json")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth, err := c.authorizationHeader(ctx); err != nil {
		return err
	} else if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		wrapped := fmt.Errorf("Google Play %s %s: %w", method, path, err)
		if errors.Is(err, context.Canceled) {
			return wrapped
		}
		return networkError(storeTargetPlay, wrapped)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		wrapped := fmt.Errorf("Google Play %s %s: %w", method, path, err)
		if errors.Is(err, context.Canceled) {
			return wrapped
		}
		return networkError(storeTargetPlay, wrapped)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return c.parseError(method, path, resp.StatusCode, raw)
	}
	if respBody != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, respBody); err != nil {
			return fmt.Errorf("Google Play %s %s: decode response: %w", method, path, err)
		}
	}
	return nil
}

func (c *googlePlayClient) uploadImage(ctx context.Context, packageName, editID, language, imageType, filePath string) error {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return err
	}
	path := fmt.Sprintf("/upload/androidpublisher/v3/applications/%s/edits/%s/listings/%s/%s?uploadType=media",
		url.PathEscape(packageName), url.PathEscape(editID), url.PathEscape(language), url.PathEscape(imageType))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.uploadBase()+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", imageMIMEType(filePath))
	req.Header.Set("Accept", "application/json")
	if auth, err := c.authorizationHeader(ctx); err != nil {
		return err
	} else if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		wrapped := fmt.Errorf("Google Play upload %s: %w", filepath.Base(filePath), err)
		if errors.Is(err, context.Canceled) {
			return wrapped
		}
		return networkError(storeTargetPlay, wrapped)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return err
		}
		return networkError(storeTargetPlay, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return c.parseError(http.MethodPost, path, resp.StatusCode, raw)
	}
	return nil
}

// googlePlayError is a non-2xx Android Publisher response.
type googlePlayError struct {
	Method, Path string
	StatusCode   int
	// Status is Google's error status, else its first error reason.
	Status     string
	Message    string
	Body       string
	Credential googlePlayCredentialInfo
}

func (e *googlePlayError) Error() string {
	var msg string
	if e.Message == "" {
		msg = fmt.Sprintf("Google Play %s %s failed with HTTP %d: %s", e.Method, e.Path, e.StatusCode, e.Body)
	} else if e.Status != "" {
		msg = fmt.Sprintf("Google Play %s %s (HTTP %d, %s): %s", e.Method, e.Path, e.StatusCode, e.Status, e.Message)
	} else {
		msg = fmt.Sprintf("Google Play %s %s (HTTP %d): %s", e.Method, e.Path, e.StatusCode, e.Message)
	}
	if e.StatusCode == http.StatusUnauthorized || e.StatusCode == http.StatusForbidden {
		if id := e.Credential.identity(); id != "" {
			msg += fmt.Sprintf("; Google Play refused %s — grant it access to the app in Play Console › Users and permissions", id)
		} else {
			msg += "; grant the authenticated identity access to the app in Play Console › Users and permissions"
		}
	}
	return msg
}

func parseGooglePlayError(method, path string, status int, raw []byte) error {
	e := &googlePlayError{Method: method, Path: path, StatusCode: status, Body: strings.TrimSpace(string(raw))}
	var payload struct {
		Error struct {
			Message string `json:"message"`
			Status  string `json:"status"`
			Errors  []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &payload) == nil && payload.Error.Message != "" {
		e.Message = payload.Error.Message
		e.Status = payload.Error.Status
		if e.Status == "" && len(payload.Error.Errors) > 0 {
			e.Status = payload.Error.Errors[0].Reason
		}
	}
	return e
}

// uploadBundle streams an App Bundle of size bytes into the edit and returns the version code Google Play read from it.
func (c *googlePlayClient) uploadBundle(ctx context.Context, packageName, editID string, bundle io.ReaderAt, size int64) (int64, error) {
	path := fmt.Sprintf("/upload/androidpublisher/v3/applications/%s/edits/%s/bundles?uploadType=media", url.PathEscape(packageName), url.PathEscape(editID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.uploadBase()+path, io.NewSectionReader(bundle, 0, size))
	if err != nil {
		return 0, err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Accept", "application/json")
	if auth, err := c.authorizationHeader(ctx); err != nil {
		return 0, err
	} else if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		wrapped := fmt.Errorf("Google Play upload App Bundle: %w", err)
		if errors.Is(err, context.Canceled) {
			return 0, wrapped
		}
		return 0, networkError(storeTargetPlay, wrapped)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return 0, err
		}
		return 0, networkError(storeTargetPlay, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, c.parseError(http.MethodPost, path, resp.StatusCode, raw)
	}
	var uploaded struct {
		VersionCode int64 `json:"versionCode"`
	}
	if err := json.Unmarshal(raw, &uploaded); err != nil {
		return 0, fmt.Errorf("Google Play upload App Bundle: decode response: %w", err)
	}
	return uploaded.VersionCode, nil
}

// uploadDeobfuscationFile uploads a deobfuscation or native debug symbols file
// (fileType "nativeCode" or "proguard") for versionCode within an open edit.
func (c *googlePlayClient) uploadDeobfuscationFile(ctx context.Context, packageName, editID string, versionCode int64, fileType string, data []byte) error {
	path := fmt.Sprintf("/upload/androidpublisher/v3/applications/%s/edits/%s/apks/%d/deobfuscationFiles/%s?uploadType=media",
		url.PathEscape(packageName), url.PathEscape(editID), versionCode, url.PathEscape(fileType))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.uploadBase()+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(data))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Accept", "application/json")
	if auth, err := c.authorizationHeader(ctx); err != nil {
		return err
	} else if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return fmt.Errorf("Google Play upload %s symbols: %w", fileType, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return c.parseError(http.MethodPost, path, resp.StatusCode, raw)
	}
	return nil
}

func imageMIMEType(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	default:
		return "image/png"
	}
}

// uploadGooglePlayListings creates an edit, uploads all localized listings,
// screenshots, graphics and optional track release notes, validates, and commits.
func uploadGooglePlayListings(ctx context.Context, listings *storeListings, client *googlePlayClient, o playListingReleaseOptions) error {
	_, err := uploadGooglePlayListingsResult(ctx, listings, client, o)
	return err
}

func uploadGooglePlayListingsResult(ctx context.Context, listings *storeListings, client *googlePlayClient, o playListingReleaseOptions) (res googlePlayListingsResult, err error) {
	if client == nil {
		client, err = newGooglePlayClientFromEnv(ctx)
		if err != nil {
			return googlePlayListingsResult{}, err
		}
	}
	if cred := client.credentialSummary(); cred != "" {
		note("Google Play auth: %s", cred)
	}
	pkg := listings.Manifest.GooglePlay.PackageName
	editID, editBase, err := client.openEdit(ctx, pkg)
	if err != nil {
		return googlePlayListingsResult{}, err
	}
	defer client.discardFailedEdit(ctx, editBase, &err)

	var notesTrack *playTrack
	var noteVersionCodes []string
	if track := strings.TrimSpace(listings.Manifest.GooglePlay.Track); track != "" {
		if notes := listings.playReleaseNotes(); len(notes) != 0 {
			current, err := readGooglePlayTrack(ctx, client, editBase, track)
			if err != nil {
				return googlePlayListingsResult{}, err
			}
			codes, err := current.setReleaseNotes(o.versionCode, notes)
			if err != nil {
				return googlePlayListingsResult{}, err
			}
			notesTrack = &current
			noteVersionCodes = codes
		}
	}

	// Update app details if configured.
	details := map[string]any{}
	defaultLang := strings.TrimSpace(listings.Manifest.GooglePlay.DefaultLanguage)
	if defaultLang == "" && listings.Manifest.DefaultLocale != "" {
		for _, loc := range listings.Locales {
			if loc.Locale == listings.Manifest.DefaultLocale {
				defaultLang = loc.GooglePlay.Locale
				break
			}
		}
		if defaultLang == "" {
			defaultLang = mapToGooglePlayLocale(listings.Manifest.DefaultLocale)
		}
	} else if defaultLang != "" {
		defaultLang = mapToGooglePlayLocale(defaultLang)
	}
	if defaultLang != "" {
		details["defaultLanguage"] = defaultLang
	}
	if listings.Manifest.GooglePlay.ContactEmail != "" {
		details["contactEmail"] = listings.Manifest.GooglePlay.ContactEmail
	}
	if listings.Manifest.GooglePlay.ContactWebsite != "" {
		details["contactWebsite"] = listings.Manifest.GooglePlay.ContactWebsite
	}
	if listings.Manifest.GooglePlay.ContactPhone != "" {
		details["contactPhone"] = listings.Manifest.GooglePlay.ContactPhone
	}
	if len(details) > 0 {
		if err := client.doJSON(ctx, http.MethodPatch, editBase+"/details", details, nil); err != nil {
			return googlePlayListingsResult{}, err
		}
	}

	// Update localized store listings and upload images.
	locales := make([]string, 0, len(listings.Locales))
	for _, loc := range listings.Locales {
		g := loc.GooglePlay
		locales = append(locales, g.Locale)
		langEsc := url.PathEscape(g.Locale)
		body := map[string]any{
			"language":         g.Locale,
			"title":            g.Title,
			"shortDescription": g.ShortDescription,
			"fullDescription":  g.Description,
		}
		if g.VideoURL != "" {
			body["video"] = g.VideoURL
		}
		if err := client.doJSON(ctx, http.MethodPut, editBase+"/listings/"+langEsc, body, nil); err != nil {
			return googlePlayListingsResult{}, err
		}

		for _, imgType := range sortedMapKeys(g.Screenshots) {
			files := g.Screenshots[imgType]
			if len(files) == 0 {
				continue
			}
			if err := client.syncPlayImageSet(ctx, pkg, editID, editBase, g.Locale, "screenshots", imgType, files); err != nil {
				return googlePlayListingsResult{}, err
			}
		}
		if g.FeatureGraphic != "" {
			if err := client.syncPlayImageSet(ctx, pkg, editID, editBase, g.Locale, "featureGraphic", "featureGraphic", []string{g.FeatureGraphic}); err != nil {
				return googlePlayListingsResult{}, err
			}
		}
		if g.Icon != "" {
			if err := client.syncPlayImageSet(ctx, pkg, editID, editBase, g.Locale, "icon", "icon", []string{g.Icon}); err != nil {
				return googlePlayListingsResult{}, err
			}
		}
	}

	var trackID string
	if notesTrack != nil {
		if err := client.writeTrack(ctx, editBase, *notesTrack); err != nil {
			return googlePlayListingsResult{}, err
		}
		trackID = notesTrack.ID
	}

	// Validate and commit the edit.
	if err := client.doJSON(ctx, http.MethodPost, editBase+":validate", nil, nil); err != nil {
		return googlePlayListingsResult{}, err
	}
	if err := client.commitEdit(ctx, editBase, o.changesNotSentForReview); err != nil {
		return googlePlayListingsResult{}, err
	}
	return googlePlayListingsResult{
		Package:                 pkg,
		EditID:                  editID,
		Committed:               true,
		Track:                   trackID,
		VersionCodes:            noteVersionCodes,
		ChangesNotSentForReview: o.changesNotSentForReview,
		Locales:                 locales,
	}, nil
}

func (c *googlePlayClient) listImages(ctx context.Context, editBase, language, imageType string) ([]playRemoteImage, error) {
	path := fmt.Sprintf("%s/listings/%s/%s", editBase, url.PathEscape(language), url.PathEscape(imageType))
	var resp struct {
		Images []playRemoteImage `json:"images"`
	}
	err := c.doJSON(ctx, http.MethodGet, path, nil, &resp)
	if err != nil {
		if playErr, ok := errors.AsType[*googlePlayError](err); ok && playErr.StatusCode == http.StatusNotFound {
			return nil, nil
		}
		return nil, err
	}
	return resp.Images, nil
}

func (c *googlePlayClient) deleteAllImages(ctx context.Context, editBase, language, imageType string) error {
	path := fmt.Sprintf("%s/listings/%s/%s", editBase, url.PathEscape(language), url.PathEscape(imageType))
	return c.doJSON(ctx, http.MethodDelete, path, nil, nil)
}

func (c *googlePlayClient) deleteImage(ctx context.Context, editBase, language, imageType, imageID string) error {
	path := fmt.Sprintf("%s/listings/%s/%s/%s", editBase, url.PathEscape(language), url.PathEscape(imageType), url.PathEscape(imageID))
	return c.doJSON(ctx, http.MethodDelete, path, nil, nil)
}

func computeLocalSHA256s(files []string) ([]string, error) {
	hashes := make([]string, len(files))
	for i, f := range files {
		sum, err := fileSHA256Hex(f)
		if err != nil {
			return nil, err
		}
		hashes[i] = sum
	}
	return hashes, nil
}

func (c *googlePlayClient) syncPlayImageSet(ctx context.Context, pkg, editID, editBase, language, mediaKind, imageType string, files []string) error {
	if len(files) == 0 {
		return nil
	}
	hashes, err := computeLocalSHA256s(files)
	if err != nil {
		return err
	}
	remote, err := c.listImages(ctx, editBase, language, imageType)
	if err != nil {
		return err
	}
	plan := planGooglePlayImageSet(language, mediaKind, imageType, files, hashes, remote)
	if len(plan.ToDelete) == 0 && len(plan.ToUpload) == 0 {
		return nil
	}
	if plan.DeleteAll {
		if err := c.deleteAllImages(ctx, editBase, language, imageType); err != nil {
			return err
		}
	} else {
		for _, img := range plan.ToDelete {
			if img.ID == "" {
				continue
			}
			if err := c.deleteImage(ctx, editBase, language, imageType, img.ID); err != nil {
				return err
			}
		}
	}
	for _, f := range plan.ToUpload {
		if err := c.uploadImage(ctx, pkg, editID, language, imageType, f); err != nil {
			return err
		}
	}
	return nil
}

// planGooglePlayListingsMedia opens a temporary edit to inspect remote images and
// discards the edit without committing or mutating any store state.
func planGooglePlayListingsMedia(ctx context.Context, listings *storeListings, client *googlePlayClient) ([]mediaSetPlan, error) {
	hasMedia := false
	for _, loc := range listings.Locales {
		g := loc.GooglePlay
		if len(g.Screenshots) > 0 || g.FeatureGraphic != "" || g.Icon != "" {
			hasMedia = true
			break
		}
	}
	if !hasMedia {
		return nil, nil
	}
	pkg := listings.Manifest.GooglePlay.PackageName
	_, editBase, err := client.openEdit(ctx, pkg)
	if err != nil {
		return nil, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = client.doJSON(cleanup, http.MethodDelete, editBase, nil, nil)
	}()

	var plans []mediaSetPlan
	for _, loc := range listings.Locales {
		g := loc.GooglePlay
		for _, imgType := range sortedMapKeys(g.Screenshots) {
			files := g.Screenshots[imgType]
			if len(files) == 0 {
				continue
			}
			hashes, err := computeLocalSHA256s(files)
			if err != nil {
				return nil, err
			}
			remote, err := client.listImages(ctx, editBase, g.Locale, imgType)
			if err != nil {
				return nil, err
			}
			plans = append(plans, planGooglePlayImageSet(g.Locale, "screenshots", imgType, files, hashes, remote).Summary)
		}
		if g.FeatureGraphic != "" {
			files := []string{g.FeatureGraphic}
			hashes, err := computeLocalSHA256s(files)
			if err != nil {
				return nil, err
			}
			remote, err := client.listImages(ctx, editBase, g.Locale, "featureGraphic")
			if err != nil {
				return nil, err
			}
			plans = append(plans, planGooglePlayImageSet(g.Locale, "featureGraphic", "featureGraphic", files, hashes, remote).Summary)
		}
		if g.Icon != "" {
			files := []string{g.Icon}
			hashes, err := computeLocalSHA256s(files)
			if err != nil {
				return nil, err
			}
			remote, err := client.listImages(ctx, editBase, g.Locale, "icon")
			if err != nil {
				return nil, err
			}
			plans = append(plans, planGooglePlayImageSet(g.Locale, "icon", "icon", files, hashes, remote).Summary)
		}
	}
	return plans, nil
}

type playListingReleaseOptions struct {
	versionCode             string
	changesNotSentForReview bool
}

func (l *storeListings) playReleaseNotes() []playReleaseNote {
	var notes []playReleaseNote
	for _, loc := range l.Locales {
		g := loc.GooglePlay
		if g.ReleaseNotes != "" {
			notes = append(notes, playReleaseNote{Language: g.Locale, Text: g.ReleaseNotes})
		}
	}
	return notes
}

func (track *playTrack) setReleaseNotes(versionCode string, notes []playReleaseNote) ([]string, error) {
	if versionCode == "" {
		switch len(track.Releases) {
		case 0:
			// Keep a notes-only release a draft; this does not assign a bundle.
			track.Releases = []playRelease{{Status: "draft", ReleaseNotes: notes}}
			return nil, nil
		case 1:
			track.Releases[0].ReleaseNotes = notes
			return slices.Clone(track.Releases[0].VersionCodes), nil
		default:
			return nil, validationError(fmt.Errorf("Google Play track %q has multiple releases; use -version-code to select the release for the notes", track.ID))
		}
	}
	var release *playRelease
	for i := range track.Releases {
		r := &track.Releases[i]
		if slices.Contains(r.VersionCodes, versionCode) {
			if release != nil {
				return nil, validationError(fmt.Errorf("Google Play track %q has multiple releases with version code %s", track.ID, versionCode))
			}
			release = r
		}
	}
	if release == nil {
		return nil, validationError(fmt.Errorf("Google Play track %q has no release with version code %s", track.ID, versionCode))
	}
	release.ReleaseNotes = notes
	return slices.Clone(release.VersionCodes), nil
}
