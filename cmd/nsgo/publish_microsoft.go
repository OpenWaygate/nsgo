package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultMicrosoftStoreBaseURL = "https://manage.devcenter.microsoft.com"
	defaultMicrosoftAuthBaseURL  = "https://login.microsoftonline.com"
	microsoftStoreResource       = "https://manage.devcenter.microsoft.com"

	microsoftTenantIDEnvVar     = "NSGO_MICROSOFT_TENANT_ID"
	microsoftClientIDEnvVar     = "NSGO_MICROSOFT_CLIENT_ID"
	microsoftClientSecretEnvVar = "NSGO_MICROSOFT_CLIENT_SECRET"
	microsoftAppIDEnvVar        = "NSGO_MICROSOFT_APP_ID"

	defaultMicrosoftPollInterval = 15 * time.Second
	defaultMicrosoftPollTimeout  = 30 * time.Minute
)

type microsoftPublishOptions struct {
	listingsDir string
	flight      string
	rollout     *float64
	dryRun      bool
	client      *microsoftStoreClient
	output      io.Writer
}

func (o microsoftPublishOptions) validate() error {
	if o.rollout != nil {
		if strings.TrimSpace(o.flight) != "" {
			return errors.New("publish: -rollout is not supported for Microsoft Store package flights (-flight)")
		}
		f := *o.rollout
		if math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 || f >= 1 {
			return errors.New("publish: -rollout must be strictly between 0 and 1 (e.g. 0.1 for 10%); omit -rollout for 100%")
		}
	}
	return nil
}

func (o microsoftPublishOptions) rolloutPercentage() (bool, float64) {
	if o.rollout == nil {
		return false, 0
	}
	return true, math.Round(*o.rollout*10000) / 100
}

func (o microsoftPublishOptions) writer() io.Writer {
	if o.output != nil {
		return o.output
	}
	return os.Stdout
}

// microsoftPackage holds the validated manifest identity of a local .msix or .msixbundle file.
type microsoftPackage struct {
	Path         string
	FileName     string
	Identity     string
	Publisher    string
	Version      string
	Architecture string
	Bundle       bool
}

// microsoftStoreClient talks to the Microsoft Store Submission API v1.0 (Partner Center)
// and Azure Blob Storage SAS upload URLs.
type microsoftStoreClient struct {
	baseURL      string
	authBaseURL  string
	httpClient   *http.Client
	tokenFunc    func(ctx context.Context) (string, error)
	pollInterval time.Duration
	pollTimeout  time.Duration
}

func newMicrosoftStoreClientFromEnv(httpClient *http.Client) (*microsoftStoreClient, error) {
	tenantID := strings.TrimSpace(os.Getenv(microsoftTenantIDEnvVar))
	clientID := strings.TrimSpace(os.Getenv(microsoftClientIDEnvVar))
	clientSecret := strings.TrimSpace(os.Getenv(microsoftClientSecretEnvVar))
	var missing []string
	if tenantID == "" {
		missing = append(missing, microsoftTenantIDEnvVar)
	}
	if clientID == "" {
		missing = append(missing, microsoftClientIDEnvVar)
	}
	if clientSecret == "" {
		missing = append(missing, microsoftClientSecretEnvVar)
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("Microsoft Store credentials missing: set %s from your Azure AD app in Partner Center", strings.Join(missing, ", "))
	}
	return newMicrosoftStoreClientWithCredentials(tenantID, clientID, clientSecret, defaultMicrosoftStoreBaseURL, defaultMicrosoftAuthBaseURL, httpClient), nil
}

func newMicrosoftStoreClientWithCredentials(tenantID, clientID, clientSecret, baseURL, authBaseURL string, httpClient *http.Client) *microsoftStoreClient {
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: 5 * time.Minute,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	if authBaseURL == "" {
		authBaseURL = defaultMicrosoftAuthBaseURL
	}
	if baseURL == "" {
		baseURL = defaultMicrosoftStoreBaseURL
	}
	var mu sync.Mutex
	var cachedToken string
	var cachedExpiry time.Time
	return &microsoftStoreClient{
		baseURL:      strings.TrimRight(baseURL, "/"),
		authBaseURL:  strings.TrimRight(authBaseURL, "/"),
		httpClient:   httpClient,
		pollInterval: defaultMicrosoftPollInterval,
		pollTimeout:  defaultMicrosoftPollTimeout,
		tokenFunc: func(ctx context.Context) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			if cachedToken != "" && time.Now().Add(time.Minute).Before(cachedExpiry) {
				return cachedToken, nil
			}
			tok, expiresIn, err := fetchMicrosoftAccessToken(ctx, httpClient, authBaseURL, tenantID, clientID, clientSecret)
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
	}
}

func fetchMicrosoftAccessToken(ctx context.Context, client *http.Client, authBaseURL, tenantID, clientID, clientSecret string) (string, int, error) {
	tokenURL := strings.TrimRight(authBaseURL, "/") + "/" + url.PathEscape(tenantID) + "/oauth2/token"
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {clientID},
		"client_secret": {clientSecret},
		"resource":      {microsoftStoreResource},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("Microsoft Entra ID token exchange: %w", redactMicrosoftSecret(err, clientSecret))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", 0, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(raw))
		if clientSecret != "" {
			msg = strings.ReplaceAll(msg, clientSecret, "<redacted>")
		}
		return "", 0, fmt.Errorf("Microsoft Entra ID token exchange failed (HTTP %d): %s", resp.StatusCode, msg)
	}
	var tokenResp struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   any    `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &tokenResp); err != nil {
		return "", 0, fmt.Errorf("Microsoft Entra ID token exchange: decode response: %w", err)
	}
	if tokenResp.AccessToken == "" {
		return "", 0, errors.New("Microsoft Entra ID token exchange returned an empty access_token")
	}
	return tokenResp.AccessToken, parseMicrosoftExpiresIn(tokenResp.ExpiresIn), nil
}

func parseMicrosoftExpiresIn(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(x))
		return n
	default:
		return 0
	}
}

func redactMicrosoftSecret(err error, secret string) error {
	if err == nil || secret == "" {
		return err
	}
	msg := err.Error()
	if !strings.Contains(msg, secret) {
		return err
	}
	return errors.New(strings.ReplaceAll(msg, secret, "<redacted>"))
}

func (c *microsoftStoreClient) client() *http.Client {
	if c.httpClient != nil {
		return c.httpClient
	}
	return http.DefaultClient
}

func (c *microsoftStoreClient) base() string {
	if c.baseURL != "" {
		return strings.TrimRight(c.baseURL, "/")
	}
	return defaultMicrosoftStoreBaseURL
}

func (c *microsoftStoreClient) interval() time.Duration {
	if c.pollInterval > 0 {
		return c.pollInterval
	}
	return defaultMicrosoftPollInterval
}

func (c *microsoftStoreClient) timeout() time.Duration {
	if c.pollTimeout > 0 {
		return c.pollTimeout
	}
	return defaultMicrosoftPollTimeout
}

func (c *microsoftStoreClient) resolveURL(endpoint string) (string, error) {
	if strings.HasPrefix(endpoint, "http://") || strings.HasPrefix(endpoint, "https://") {
		baseParsed, err := url.Parse(c.base())
		if err != nil {
			return "", err
		}
		targetParsed, err := url.Parse(endpoint)
		if err != nil {
			return "", err
		}
		if !strings.EqualFold(baseParsed.Scheme, targetParsed.Scheme) || !strings.EqualFold(baseParsed.Host, targetParsed.Host) {
			return "", fmt.Errorf("Microsoft Store API returned a nextLink for an unexpected host %q", targetParsed.Host)
		}
		return endpoint, nil
	}
	if !strings.HasPrefix(endpoint, "/") {
		endpoint = "/" + endpoint
	}
	return c.base() + endpoint, nil
}

func (c *microsoftStoreClient) doJSON(ctx context.Context, method, endpoint string, reqBody, respBody any) error {
	targetURL, err := c.resolveURL(endpoint)
	if err != nil {
		return err
	}
	var bodyReader io.Reader
	if reqBody != nil {
		data, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.tokenFunc != nil {
		token, err := c.tokenFunc(ctx)
		if err != nil {
			return fmt.Errorf("Microsoft Store auth: %w", err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return fmt.Errorf("Microsoft Store %s %s: %w", method, endpoint, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("Microsoft Store %s %s: %w", method, endpoint, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseMicrosoftStoreError(method, endpoint, resp.StatusCode, raw)
	}
	if respBody != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, respBody); err != nil {
			return fmt.Errorf("Microsoft Store %s %s: decode response: %w", method, endpoint, err)
		}
	}
	return nil
}

// uploadBlob uploads the submission ZIP to Partner Center's Azure Blob Storage SAS URL.
// It deliberately omits the Partner Center Authorization header.
func (c *microsoftStoreClient) uploadBlob(ctx context.Context, sasURL, zipPath string) error {
	f, err := os.Open(zipPath)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, sasURL, f)
	if err != nil {
		return fmt.Errorf("Microsoft Store package upload: %s", redactURLQuery(err.Error()))
	}
	req.ContentLength = info.Size()
	req.Header.Set("x-ms-blob-type", "BlockBlob")
	req.Header.Set("Content-Type", "application/zip")
	resp, err := c.client().Do(req)
	if err != nil {
		return fmt.Errorf("Microsoft Store package upload (%s): %s", redactURLQuery(sasURL), redactURLQuery(err.Error()))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Microsoft Store package upload (%s) failed with HTTP %d: %s", redactURLQuery(sasURL), resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

func redactURLQuery(raw string) string {
	u, err := url.Parse(raw)
	if err == nil && u.RawQuery != "" {
		u.RawQuery = "<redacted>"
		return u.String()
	}
	if before, _, ok := strings.Cut(raw, "?"); ok {
		return before + "?<redacted>"
	}
	return raw
}

type microsoftStoreError struct {
	Method, Path string
	StatusCode   int
	Code         string
	Message      string
	Body         string
}

func (e *microsoftStoreError) Error() string {
	switch {
	case e.Message != "" && e.Code != "":
		return fmt.Sprintf("Microsoft Store %s %s (HTTP %d, %s): %s", e.Method, e.Path, e.StatusCode, e.Code, e.Message)
	case e.Message != "":
		return fmt.Sprintf("Microsoft Store %s %s (HTTP %d): %s", e.Method, e.Path, e.StatusCode, e.Message)
	default:
		return fmt.Sprintf("Microsoft Store %s %s failed with HTTP %d: %s", e.Method, e.Path, e.StatusCode, e.Body)
	}
}

func parseMicrosoftStoreError(method, path string, status int, raw []byte) error {
	e := &microsoftStoreError{Method: method, Path: path, StatusCode: status, Body: strings.TrimSpace(string(raw))}
	var payload struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Error   struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &payload) == nil {
		e.Code = firstNonEmpty(payload.Code, payload.Error.Code)
		e.Message = firstNonEmpty(payload.Message, payload.Error.Message)
	}
	return e
}

type microsoftResourceLink struct {
	ID               string `json:"id"`
	ResourceLocation string `json:"resourceLocation"`
}

type microsoftApplication struct {
	ID                           string                 `json:"id"`
	PrimaryName                  string                 `json:"primaryName"`
	LastPublishedApplicationSub  *microsoftResourceLink `json:"lastPublishedApplicationSubmission"`
	PendingApplicationSubmission *microsoftResourceLink `json:"pendingApplicationSubmission"`
	PackageFamilyName            string                 `json:"packageFamilyName"`
}

type microsoftFlight struct {
	FlightID                string                 `json:"flightId"`
	FriendlyName            string                 `json:"friendlyName"`
	LastPublishedFlightSub  *microsoftResourceLink `json:"lastPublishedFlightSubmission"`
	PendingFlightSubmission *microsoftResourceLink `json:"pendingFlightSubmission"`
}

type microsoftSubmissionStatus struct {
	Status        string `json:"status"`
	StatusDetails struct {
		Errors []struct {
			Code    string `json:"code"`
			Details string `json:"details"`
		} `json:"errors"`
		Warnings []struct {
			Code    string `json:"code"`
			Details string `json:"details"`
		} `json:"warnings"`
		CertificationReports []struct {
			Date      string `json:"date"`
			ReportURL string `json:"reportUrl"`
		} `json:"certificationReports"`
	} `json:"statusDetails"`
}

// publishMicrosoftStore submits an MSIX/MSIXBundle (and optional store listings)
// to the Microsoft Store through Partner Center's Submission API v1.0.
func publishMicrosoftStore(ctx context.Context, o microsoftPublishOptions, path string) (err error) {
	if err := o.validate(); err != nil {
		return err
	}
	o.flight = strings.TrimSpace(o.flight)

	pkgs, p, err := microsoftPackagePaths(path)
	if err != nil {
		return err
	}
	listings, listingAppID, err := loadOptionalMicrosoftListings(o.listingsDir, path, p, o.flight != "")
	if err != nil {
		return err
	}
	if o.flight != "" && o.listingsDir != "" {
		note("Microsoft Store package flights do not update store listings")
	}

	appID := resolveMicrosoftAppID(p, listingAppID)
	if appID == "" {
		return errors.New("publish: set windows.store.app_id in nsgo.yaml, microsoft_store.app_id in listing.yaml, or NSGO_MICROSOFT_APP_ID")
	}

	client := o.client
	if client == nil {
		client, err = newMicrosoftStoreClientFromEnv(nil)
		if err != nil {
			return err
		}
	}

	submissionsPath, packagesKey, targetLabel, lastPublished, pending, err := resolveMicrosoftTarget(ctx, client, appID, o.flight)
	if err != nil {
		return err
	}

	var pendingSub map[string]any
	var pendingStatus string
	if pending != nil && pending.ID != "" {
		if err := client.doJSON(ctx, http.MethodGet, submissionsPath+"/"+url.PathEscape(pending.ID), nil, &pendingSub); err != nil {
			return fmt.Errorf("read pending Microsoft Store submission %s: %w", pending.ID, err)
		}
		pendingStatus = stringField(pendingSub, "status")
	}

	var publishedSub map[string]any
	if lastPublished != nil && lastPublished.ID != "" {
		if err := client.doJSON(ctx, http.MethodGet, submissionsPath+"/"+url.PathEscape(lastPublished.ID), nil, &publishedSub); err != nil {
			return fmt.Errorf("read published Microsoft Store submission %s: %w", lastPublished.ID, err)
		}
	}

	rolloutEnabled, rolloutPct := o.rolloutPercentage()
	plan := microsoftSubmissionPlan{
		packagesKey:    packagesKey,
		packages:       pkgs,
		rolloutEnabled: rolloutEnabled,
		rolloutPct:     rolloutPct,
		listings:       listings,
	}

	// If a committed submission is already in progress, check whether it already matches.
	if pendingSub != nil && isMicrosoftSubmissionActive(pendingStatus) {
		diff := computeMicrosoftSubmissionDiff(pendingSub, plan)
		if !diff.hasChanges() {
			if o.dryRun {
				fmt.Fprintf(o.writer(), "Microsoft Store (%s): no changes to submit (submission %s is in %s)\n", targetLabel, pending.ID, pendingStatus)
				return nil
			}
			done("Microsoft Store %s already matches submission %s (%s); nothing to change", targetLabel, pending.ID, pendingStatus)
			return nil
		}
		if o.dryRun {
			writeMicrosoftDiff(o.writer(), targetLabel, pending.ID, pendingStatus, diff)
			fmt.Fprintf(o.writer(), "dry run: submission %s is currently in %s; no submission created or committed\n", pending.ID, pendingStatus)
			return nil
		}
		return fmt.Errorf("Microsoft Store submission %s is already in %s; wait for it to finish before submitting new changes", pending.ID, pendingStatus)
	}

	// Compare against the last published submission to keep repeated runs idempotent.
	referenceSub := publishedSub
	referenceID := ""
	referenceStatus := "none"
	if lastPublished != nil && lastPublished.ID != "" {
		referenceID = lastPublished.ID
		referenceStatus = "Published"
	}
	diff := computeMicrosoftSubmissionDiff(referenceSub, plan)

	if o.dryRun {
		if !diff.hasChanges() {
			fmt.Fprintf(o.writer(), "Microsoft Store (%s): no changes to submit\n", targetLabel)
			return nil
		}
		writeMicrosoftDiff(o.writer(), targetLabel, referenceID, referenceStatus, diff)
		fmt.Fprintln(o.writer(), "dry run: no submission created or committed")
		return nil
	}

	if !diff.hasChanges() {
		done("Microsoft Store %s already matches published submission %s; nothing to change", targetLabel, referenceID)
		return nil
	}

	// Delete any stale uncommitted draft so POST cleanly clones the last published submission.
	if pendingSub != nil && pending != nil && pending.ID != "" {
		if err := client.doJSON(ctx, http.MethodDelete, submissionsPath+"/"+url.PathEscape(pending.ID), nil, nil); err != nil {
			return fmt.Errorf("delete stale Microsoft Store draft submission %s: %w", pending.ID, err)
		}
	}

	// Create a new submission cloned from the last published one.
	var created map[string]any
	if err := client.doJSON(ctx, http.MethodPost, submissionsPath, nil, &created); err != nil {
		return fmt.Errorf("create Microsoft Store submission: %w", err)
	}
	submissionID := stringField(created, "id")
	if submissionID == "" {
		return errors.New("Microsoft Store returned a submission without an ID")
	}
	submissionPath := submissionsPath + "/" + url.PathEscape(submissionID)

	committed := false
	defer func() {
		if err != nil && !committed {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			_ = client.doJSON(cleanup, http.MethodDelete, submissionPath, nil, nil)
		}
	}()

	uploadURL := stringField(created, "fileUploadUrl")
	uploadFiles, err := applyMicrosoftSubmissionPlan(created, plan)
	if err != nil {
		return err
	}

	if err := client.doJSON(ctx, http.MethodPut, submissionPath, created, nil); err != nil {
		return fmt.Errorf("update Microsoft Store submission %s: %w", submissionID, err)
	}

	if len(uploadFiles) > 0 {
		if strings.TrimSpace(uploadURL) == "" {
			return fmt.Errorf("Microsoft Store submission %s returned no fileUploadUrl", submissionID)
		}
		zipPath, err := writeMicrosoftUploadZip(uploadFiles)
		if err != nil {
			return err
		}
		defer os.Remove(zipPath)
		if err := client.uploadBlob(ctx, uploadURL, zipPath); err != nil {
			return err
		}
	}

	if err := client.doJSON(ctx, http.MethodPost, submissionPath+"/commit", nil, nil); err != nil {
		return fmt.Errorf("commit Microsoft Store submission %s: %w", submissionID, err)
	}
	committed = true

	finalStatus, err := pollMicrosoftSubmissionStatus(ctx, client, submissionPath, submissionID)
	if err != nil {
		return err
	}

	rolloutNote := ""
	if rolloutEnabled {
		rolloutNote = fmt.Sprintf(" (gradual rollout %g%%)", rolloutPct)
	}
	done("submitted %s to Microsoft Store %s (submission %s, status: %s)%s", formatMicrosoftPackageSummary(pkgs), targetLabel, submissionID, finalStatus, rolloutNote)
	return nil
}

func resolveMicrosoftAppID(p *project, listingAppID string) string {
	if env := strings.TrimSpace(os.Getenv(microsoftAppIDEnvVar)); env != "" {
		return env
	}
	if id := strings.TrimSpace(listingAppID); id != "" {
		return id
	}
	if p != nil {
		return strings.TrimSpace(p.Windows.Store.AppID)
	}
	return ""
}

func resolveMicrosoftTarget(ctx context.Context, client *microsoftStoreClient, appID, flightName string) (submissionsPath, packagesKey, label string, lastPublished, pending *microsoftResourceLink, err error) {
	appBase := "/v1.0/my/applications/" + url.PathEscape(appID)
	if flightName == "" {
		var app microsoftApplication
		if err := client.doJSON(ctx, http.MethodGet, appBase, nil, &app); err != nil {
			return "", "", "", nil, nil, fmt.Errorf("read Microsoft Store application %s: %w", appID, err)
		}
		return appBase + "/submissions", "applicationPackages", appID, app.LastPublishedApplicationSub, app.PendingApplicationSubmission, nil
	}

	flight, err := findMicrosoftFlight(ctx, client, appBase, flightName)
	if err != nil {
		return "", "", "", nil, nil, err
	}
	flightLabel := flight.FriendlyName
	if flightLabel == "" {
		flightLabel = flight.FlightID
	}
	return appBase + "/flights/" + url.PathEscape(flight.FlightID) + "/submissions", "flightPackages",
		fmt.Sprintf("%s flight %q", appID, flightLabel), flight.LastPublishedFlightSub, flight.PendingFlightSubmission, nil
}

func findMicrosoftFlight(ctx context.Context, client *microsoftStoreClient, appBase, query string) (microsoftFlight, error) {
	endpoint := appBase + "/listflights"
	var flights []microsoftFlight
	seen := map[string]bool{}
	const maxFlightPages = 100
	for pages := 0; endpoint != ""; pages++ {
		if seen[endpoint] {
			return microsoftFlight{}, fmt.Errorf("list Microsoft Store package flights: pagination loop at %q", endpoint)
		}
		if pages >= maxFlightPages {
			return microsoftFlight{}, fmt.Errorf("list Microsoft Store package flights: exceeded %d pages", maxFlightPages)
		}
		seen[endpoint] = true
		var page struct {
			Value    []microsoftFlight `json:"value"`
			NextLink string            `json:"@nextLink"`
		}
		if err := client.doJSON(ctx, http.MethodGet, endpoint, nil, &page); err != nil {
			return microsoftFlight{}, fmt.Errorf("list Microsoft Store package flights: %w", err)
		}
		flights = append(flights, page.Value...)
		next := strings.TrimSpace(page.NextLink)
		if next != "" && !strings.HasPrefix(next, "http://") && !strings.HasPrefix(next, "https://") {
			trimmed := strings.TrimPrefix(next, "/")
			if strings.HasPrefix(trimmed, "v1.0/") {
				next = "/" + trimmed
			} else {
				next = "/v1.0/my/" + trimmed
			}
		}
		endpoint = next
	}
	var ciMatches []microsoftFlight
	var available []string
	for _, f := range flights {
		if f.FriendlyName != "" {
			available = append(available, f.FriendlyName)
		}
		if f.FlightID == query || f.FriendlyName == query {
			return f, nil
		}
		if strings.EqualFold(f.FriendlyName, query) {
			ciMatches = append(ciMatches, f)
		}
	}
	if len(ciMatches) == 1 {
		return ciMatches[0], nil
	}
	if len(ciMatches) > 1 {
		return microsoftFlight{}, fmt.Errorf("Microsoft Store flight %q matches multiple flights; pass the exact friendly name or flight ID", query)
	}
	if len(available) > 0 {
		slices.Sort(available)
		return microsoftFlight{}, fmt.Errorf("Microsoft Store flight %q not found (available: %s)", query, strings.Join(available, ", "))
	}
	return microsoftFlight{}, fmt.Errorf("Microsoft Store flight %q not found; create the package flight in Partner Center first", query)
}

func isMicrosoftSubmissionActive(status string) bool {
	switch status {
	case "CommitStarted", "PreProcessing", "Certification", "Release", "Publishing", "Published":
		return true
	default:
		return false
	}
}

func pollMicrosoftSubmissionStatus(ctx context.Context, client *microsoftStoreClient, submissionPath, submissionID string) (string, error) {
	pollCtx, cancel := context.WithTimeout(ctx, client.timeout())
	defer cancel()

	var lastStatus string
	seenWarnings := map[string]bool{}
	for {
		var st microsoftSubmissionStatus
		if err := client.doJSON(pollCtx, http.MethodGet, submissionPath+"/status", nil, &st); err != nil {
			return "", fmt.Errorf("poll Microsoft Store submission %s status: %w", submissionID, err)
		}
		if st.Status != lastStatus {
			note("Microsoft Store submission %s: %s", submissionID, st.Status)
			lastStatus = st.Status
		}
		for _, w := range st.StatusDetails.Warnings {
			key := w.Code + "\x00" + w.Details
			if seenWarnings[key] {
				continue
			}
			seenWarnings[key] = true
			if w.Code != "" && w.Details != "" {
				warn("Microsoft Store warning (%s): %s", w.Code, w.Details)
			} else if w.Details != "" {
				warn("Microsoft Store warning: %s", w.Details)
			}
		}
		switch st.Status {
		case "Certification", "Release", "Publishing", "Published":
			return st.Status, nil
		case "CommitFailed", "PreProcessingFailed", "CertificationFailed", "ReleaseFailed", "PublishFailed", "Canceled":
			return "", formatMicrosoftStatusFailure(submissionID, st)
		case "PendingCommit", "CommitStarted", "PreProcessing", "":
			timer := time.NewTimer(client.interval())
			select {
			case <-pollCtx.Done():
				timer.Stop()
				if errors.Is(pollCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
					return "", fmt.Errorf("timed out waiting for Microsoft Store submission %s to reach certification (last status: %s)", submissionID, st.Status)
				}
				return "", pollCtx.Err()
			case <-timer.C:
			}
		default:
			return "", fmt.Errorf("Microsoft Store submission %s entered unexpected status %q", submissionID, st.Status)
		}
	}
}

func formatMicrosoftStatusFailure(submissionID string, st microsoftSubmissionStatus) error {
	var parts []string
	for _, e := range st.StatusDetails.Errors {
		switch {
		case e.Code != "" && e.Details != "":
			parts = append(parts, fmt.Sprintf("%s: %s", e.Code, e.Details))
		case e.Details != "":
			parts = append(parts, e.Details)
		case e.Code != "":
			parts = append(parts, e.Code)
		}
	}
	for _, r := range st.StatusDetails.CertificationReports {
		if r.ReportURL != "" {
			parts = append(parts, "report: "+r.ReportURL)
		}
	}
	if len(parts) > 0 {
		return fmt.Errorf("Microsoft Store submission %s failed (%s): %s", submissionID, st.Status, strings.Join(parts, "; "))
	}
	return fmt.Errorf("Microsoft Store submission %s failed (%s)", submissionID, st.Status)
}

func microsoftPackagePaths(path string) ([]microsoftPackage, *project, error) {
	ext := strings.ToLower(filepath.Ext(path))
	if ext == ".msix" || ext == ".msixbundle" {
		pkg, err := readMicrosoftPackage(path)
		if err != nil {
			return nil, nil, err
		}
		return []microsoftPackage{pkg}, nil, nil
	}
	p, err := load(path)
	if err != nil {
		return nil, nil, err
	}

	var bundlePath string
	bundleCandidate := filepath.Join(p.releaseDir(), p.releaseName("windows", ".msixbundle"))
	if info, err := os.Stat(bundleCandidate); err == nil && info.Mode().IsRegular() {
		bundlePath = bundleCandidate
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}

	var msixPaths []string
	for _, target := range []string{"windows_arm64", "windows_x64"} {
		candidate := filepath.Join(p.releaseDir(), p.releaseName(target, ".msix"))
		info, err := os.Stat(candidate)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if info.Mode().IsRegular() {
			msixPaths = append(msixPaths, candidate)
		}
	}

	if bundlePath != "" && len(msixPaths) > 0 {
		return nil, nil, fmt.Errorf("both an .msixbundle and .msix packages exist in %s; pass the package file to publish", rel(p.releaseDir()))
	}
	var candidates []string
	if bundlePath != "" {
		candidates = []string{bundlePath}
	} else {
		candidates = msixPaths
	}
	if len(candidates) == 0 {
		return nil, nil, fmt.Errorf("no MSIX package in %s for %s %s. Run nsgo build -target windows -channel store", rel(p.releaseDir()), p.Name, p.Version)
	}

	pkgs := make([]microsoftPackage, 0, len(candidates))
	seenArch := map[string]bool{}
	for _, c := range candidates {
		pkg, err := readMicrosoftPackage(c)
		if err != nil {
			return nil, nil, err
		}
		if p.Windows.Store.Identity != "" && pkg.Identity != p.Windows.Store.Identity {
			return nil, nil, fmt.Errorf("MSIX package identity %q differs from windows.store.identity %q", pkg.Identity, p.Windows.Store.Identity)
		}
		if p.Windows.Store.Publisher != "" && pkg.Publisher != p.Windows.Store.Publisher {
			return nil, nil, fmt.Errorf("MSIX package publisher %q differs from windows.store.publisher %q", pkg.Publisher, p.Windows.Store.Publisher)
		}
		if len(pkgs) > 0 {
			if pkg.Identity != pkgs[0].Identity || pkg.Publisher != pkgs[0].Publisher || pkg.Version != pkgs[0].Version {
				return nil, nil, fmt.Errorf("MSIX packages in %s disagree on identity or version (%s vs %s)", rel(p.releaseDir()), pkgs[0].FileName, pkg.FileName)
			}
		}
		if pkg.Architecture != "" {
			archKey := strings.ToLower(pkg.Architecture)
			if seenArch[archKey] {
				return nil, nil, fmt.Errorf("multiple MSIX packages for architecture %q in %s", pkg.Architecture, rel(p.releaseDir()))
			}
			seenArch[archKey] = true
		}
		pkgs = append(pkgs, pkg)
	}
	return pkgs, p, nil
}

func readMicrosoftPackage(filePath string) (microsoftPackage, error) {
	info, err := os.Stat(filePath)
	if err != nil {
		return microsoftPackage{}, fmt.Errorf("open MSIX package: %w", err)
	}
	if !info.Mode().IsRegular() {
		return microsoftPackage{}, fmt.Errorf("expected an MSIX package file at %s", rel(filePath))
	}
	z, err := zip.OpenReader(filePath)
	if err != nil {
		return microsoftPackage{}, fmt.Errorf("read MSIX package %s: %w", rel(filePath), err)
	}
	defer z.Close()

	isBundle := strings.EqualFold(filepath.Ext(filePath), ".msixbundle")
	wantManifest := "appxmanifest.xml"
	if isBundle {
		wantManifest = "appxmetadata/appxbundlemanifest.xml"
	}
	var manifestFile *zip.File
	for _, f := range z.File {
		name := strings.ToLower(strings.ReplaceAll(f.Name, `\`, "/"))
		if name == wantManifest {
			manifestFile = f
			break
		}
	}
	if manifestFile == nil {
		return microsoftPackage{}, fmt.Errorf("MSIX package %s is missing %s", rel(filePath), wantManifest)
	}
	r, err := manifestFile.Open()
	if err != nil {
		return microsoftPackage{}, err
	}
	defer r.Close()
	const maxManifest = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(r, maxManifest+1))
	if err != nil {
		return microsoftPackage{}, err
	}
	if len(raw) > maxManifest {
		return microsoftPackage{}, fmt.Errorf("MSIX package %s manifest exceeds 1 MiB", rel(filePath))
	}

	pkg := microsoftPackage{
		Path:     filePath,
		FileName: filepath.Base(filePath),
		Bundle:   isBundle,
	}
	if isBundle {
		var bundle struct {
			Identity struct {
				Name      string `xml:"Name,attr"`
				Publisher string `xml:"Publisher,attr"`
				Version   string `xml:"Version,attr"`
			} `xml:"Identity"`
			Packages struct {
				Package []struct {
					Type         string `xml:"Type,attr"`
					Architecture string `xml:"Architecture,attr"`
				} `xml:"Package"`
			} `xml:"Packages"`
		}
		if err := xml.Unmarshal(raw, &bundle); err != nil {
			return microsoftPackage{}, fmt.Errorf("parse %s in %s: %w", wantManifest, rel(filePath), err)
		}
		pkg.Identity = strings.TrimSpace(bundle.Identity.Name)
		pkg.Publisher = strings.TrimSpace(bundle.Identity.Publisher)
		pkg.Version = strings.TrimSpace(bundle.Identity.Version)
		var arches []string
		for _, p := range bundle.Packages.Package {
			if p.Type == "" || strings.EqualFold(p.Type, "application") {
				if a := strings.ToLower(strings.TrimSpace(p.Architecture)); a != "" && !slices.Contains(arches, a) {
					arches = append(arches, a)
				}
			}
		}
		slices.Sort(arches)
		if len(arches) > 0 {
			pkg.Architecture = strings.Join(arches, ",")
		}
	} else {
		var manifest struct {
			Identity struct {
				Name                  string `xml:"Name,attr"`
				Publisher             string `xml:"Publisher,attr"`
				Version               string `xml:"Version,attr"`
				ProcessorArchitecture string `xml:"ProcessorArchitecture,attr"`
			} `xml:"Identity"`
		}
		if err := xml.Unmarshal(raw, &manifest); err != nil {
			return microsoftPackage{}, fmt.Errorf("parse %s in %s: %w", wantManifest, rel(filePath), err)
		}
		pkg.Identity = strings.TrimSpace(manifest.Identity.Name)
		pkg.Publisher = strings.TrimSpace(manifest.Identity.Publisher)
		pkg.Version = strings.TrimSpace(manifest.Identity.Version)
		pkg.Architecture = strings.TrimSpace(manifest.Identity.ProcessorArchitecture)
	}
	if pkg.Identity == "" || pkg.Publisher == "" || pkg.Version == "" {
		return microsoftPackage{}, fmt.Errorf("MSIX package %s manifest needs Identity Name, Publisher and Version", rel(filePath))
	}
	return pkg, nil
}

func loadOptionalMicrosoftListings(listingsDir, pathArg string, p *project, isFlight bool) (*storeListings, string, error) {
	if listingsDir == "" && p == nil {
		return nil, "", nil
	}
	baseDir := pathArg
	if p != nil {
		baseDir = p.Dir
	}
	if baseDir == "" {
		baseDir = "."
	}
	optional := listingsDir == "" && (p == nil || p.Store.Dir == "")
	dir := resolveStoreListingsDir(listingsDir, baseDir, p)
	listings, err := loadStoreListings(dir, p)
	if err != nil {
		if optional && errors.Is(err, os.ErrNotExist) {
			absDir, absErr := filepath.Abs(dir)
			if absErr != nil {
				absDir = dir
			}
			if pathErr, ok := errors.AsType[*os.PathError](err); ok && (pathErr.Path == filepath.Join(absDir, "listing.yaml") || pathErr.Path == filepath.Join(dir, "listing.yaml")) {
				return nil, "", nil
			}
		}
		if isFlight && listingsDir == "" && errors.Is(err, os.ErrNotExist) {
			return nil, "", nil
		}
		return nil, "", err
	}
	appID := strings.TrimSpace(listings.Manifest.MicrosoftStore.AppID)
	if isFlight {
		return nil, appID, nil
	}
	if err := listings.validate([]string{storeTargetMicrosoft}); err != nil {
		return nil, "", err
	}
	return listings, appID, nil
}

type microsoftSubmissionPlan struct {
	packagesKey    string
	packages       []microsoftPackage
	rolloutEnabled bool
	rolloutPct     float64
	listings       *storeListings
}

type microsoftPackageRef struct {
	FileName     string
	Version      string
	Architecture string
}

type microsoftListingDiff struct {
	Locale  string
	Added   bool
	Changes []string
}

type microsoftSubmissionDiff struct {
	PackagesChanged bool
	RemovedPackages []microsoftPackageRef
	AddedPackages   []microsoftPackageRef
	RolloutChanged  bool
	OldRollout      string
	NewRollout      string
	ListingDiffs    []microsoftListingDiff
}

func (d microsoftSubmissionDiff) hasChanges() bool {
	return d.PackagesChanged || d.RolloutChanged || len(d.ListingDiffs) > 0
}

func computeMicrosoftSubmissionDiff(current map[string]any, plan microsoftSubmissionPlan) microsoftSubmissionDiff {
	var diff microsoftSubmissionDiff

	remotePkgs := activeMicrosoftPackages(current, plan.packagesKey)
	localPkgs := make([]microsoftPackageRef, len(plan.packages))
	for i, p := range plan.packages {
		localPkgs[i] = microsoftPackageRef{
			FileName:     p.FileName,
			Version:      p.Version,
			Architecture: p.Architecture,
		}
	}
	if !microsoftPackageSetsMatch(remotePkgs, localPkgs) {
		diff.PackagesChanged = true
		diff.RemovedPackages = remotePkgs
		diff.AddedPackages = localPkgs
	}

	curEnabled, curPct := readMicrosoftRollout(current)
	if curEnabled != plan.rolloutEnabled || (plan.rolloutEnabled && math.Abs(curPct-plan.rolloutPct) >= 0.001) {
		diff.RolloutChanged = true
		diff.OldRollout = formatMicrosoftRollout(curEnabled, curPct)
		diff.NewRollout = formatMicrosoftRollout(plan.rolloutEnabled, plan.rolloutPct)
	}

	if plan.listings != nil {
		listingsMap := mapField(current, "listings")
		for _, loc := range plan.listings.Locales {
			m := loc.MicrosoftStore
			var base map[string]any
			_, localeEntry := findMicrosoftLocaleEntry(listingsMap, m.Locale)
			if localeEntry != nil {
				base = mapField(localeEntry, "baseListing")
			}
			changes := diffMicrosoftBaseListing(base, m)
			if len(changes) > 0 {
				diff.ListingDiffs = append(diff.ListingDiffs, microsoftListingDiff{
					Locale:  m.Locale,
					Added:   localeEntry == nil,
					Changes: changes,
				})
			}
		}
	}

	return diff
}

func activeMicrosoftPackages(sub map[string]any, packagesKey string) []microsoftPackageRef {
	if sub == nil {
		return nil
	}
	raw, _ := sub[packagesKey].([]any)
	var out []microsoftPackageRef
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if strings.EqualFold(stringField(m, "fileStatus"), "PendingDelete") {
			continue
		}
		out = append(out, microsoftPackageRef{
			FileName:     stringField(m, "fileName"),
			Version:      stringField(m, "version"),
			Architecture: stringField(m, "architecture"),
		})
	}
	return out
}

func microsoftPackageSetsMatch(remote, local []microsoftPackageRef) bool {
	if len(remote) != len(local) {
		return false
	}
	used := make([]bool, len(remote))
	for _, l := range local {
		matched := false
		for i, r := range remote {
			if used[i] {
				continue
			}
			if microsoftPackageMatches(r, l) {
				used[i] = true
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func microsoftPackageMatches(remote, local microsoftPackageRef) bool {
	if !strings.EqualFold(remote.FileName, local.FileName) {
		return false
	}
	if remote.Version != "" && remote.Version != local.Version {
		return false
	}
	if strings.HasSuffix(strings.ToLower(local.FileName), ".msixbundle") {
		return true
	}
	if remote.Architecture != "" && local.Architecture != "" &&
		!strings.EqualFold(remote.Architecture, "neutral") &&
		!strings.EqualFold(local.Architecture, "neutral") &&
		!strings.EqualFold(remote.Architecture, local.Architecture) {
		return false
	}
	return true
}

func readMicrosoftRollout(sub map[string]any) (bool, float64) {
	opts := mapField(sub, "packageDeliveryOptions")
	rollout := mapField(opts, "packageRollout")
	if rollout == nil {
		return false, 0
	}
	enabled, _ := rollout["isPackageRollout"].(bool)
	status := stringField(rollout, "packageRolloutStatus")
	pct := floatField(rollout, "packageRolloutPercentage")
	if !enabled || strings.EqualFold(status, "PackageRolloutComplete") || pct >= 100 {
		return false, 0
	}
	return true, pct
}

func formatMicrosoftRollout(enabled bool, pct float64) string {
	if !enabled {
		return "100%"
	}
	return fmt.Sprintf("%g%%", pct)
}

func diffMicrosoftBaseListing(base map[string]any, m microsoftStoreLocaleData) []string {
	var changes []string
	checkString := func(field, desired string) {
		if desired == "" {
			return
		}
		if stringField(base, field) != desired {
			changes = append(changes, field)
		}
	}
	checkString("title", m.Title)
	checkString("shortTitle", m.ShortTitle)
	checkString("shortDescription", m.ShortDescription)
	checkString("description", m.Description)
	checkString("releaseNotes", m.ReleaseNotes)
	checkString("copyrightAndTrademarkInfo", m.Copyright)
	checkString("additionalLicenseTerms", m.LicenseTerms)
	checkString("supportContactInfo", m.SupportContact)

	if len(m.Keywords) > 0 && !slices.Equal(stringSliceField(base, "keywords"), m.Keywords) {
		changes = append(changes, "keywords")
	}
	if len(m.Features) > 0 && !slices.Equal(stringSliceField(base, "features"), m.Features) {
		changes = append(changes, "features")
	}
	for _, imgType := range sortedMapKeys(m.Screenshots) {
		files := m.Screenshots[imgType]
		if len(files) == 0 {
			continue
		}
		desiredNames := plannedMicrosoftImageNames(m.Locale, imgType, files)
		currentNames := activeMicrosoftImagesByType(base, imgType)
		if !microsoftImageNamesMatch(currentNames, desiredNames) {
			changes = append(changes, fmt.Sprintf("images[%s]", imgType))
		}
	}
	return changes
}

func activeMicrosoftImagesByType(base map[string]any, imgType string) []string {
	if base == nil {
		return nil
	}
	raw, _ := base["images"].([]any)
	var out []string
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if strings.EqualFold(stringField(m, "fileStatus"), "PendingDelete") {
			continue
		}
		if strings.EqualFold(stringField(m, "imageType"), imgType) {
			out = append(out, stringField(m, "fileName"))
		}
	}
	return out
}

func microsoftImageNamesMatch(current, desired []string) bool {
	if len(current) != len(desired) {
		return false
	}
	for i := range current {
		c := strings.ReplaceAll(current[i], `\`, "/")
		d := strings.ReplaceAll(desired[i], `\`, "/")
		if !strings.EqualFold(c, d) && !strings.EqualFold(path.Base(c), path.Base(d)) {
			return false
		}
	}
	return true
}

func plannedMicrosoftImageNames(locale, imgType string, absPaths []string) []string {
	out := make([]string, len(absPaths))
	seen := map[string]int{}
	for i, p := range absPaths {
		base := filepath.Base(p)
		lower := strings.ToLower(base)
		seen[lower]++
		if seen[lower] > 1 {
			base = fmt.Sprintf("%02d-%s", i+1, base)
		}
		out[i] = path.Join("listings", locale, imgType, base)
	}
	return out
}

func writeMicrosoftDiff(w io.Writer, targetLabel, refID, refStatus string, diff microsoftSubmissionDiff) {
	if refID != "" {
		fmt.Fprintf(w, "Microsoft Store (%s) diff against submission %s (%s):\n", targetLabel, refID, refStatus)
	} else {
		fmt.Fprintf(w, "Microsoft Store (%s) initial submission plan:\n", targetLabel)
	}
	if diff.PackagesChanged {
		for _, p := range diff.RemovedPackages {
			fmt.Fprintf(w, "  - package %s\n", formatMicrosoftPackageRef(p))
		}
		for _, p := range diff.AddedPackages {
			fmt.Fprintf(w, "  + package %s\n", formatMicrosoftPackageRef(p))
		}
	}
	if diff.RolloutChanged {
		fmt.Fprintf(w, "  ~ rollout: %s -> %s\n", diff.OldRollout, diff.NewRollout)
	}
	for _, ld := range diff.ListingDiffs {
		prefix := "~"
		if ld.Added {
			prefix = "+"
		}
		fmt.Fprintf(w, "  %s listing %s: %s\n", prefix, ld.Locale, strings.Join(ld.Changes, ", "))
	}
}

func formatMicrosoftPackageRef(p microsoftPackageRef) string {
	var meta []string
	if p.Version != "" {
		meta = append(meta, p.Version)
	}
	if p.Architecture != "" {
		meta = append(meta, p.Architecture)
	}
	if len(meta) == 0 {
		return p.FileName
	}
	return fmt.Sprintf("%s (%s)", p.FileName, strings.Join(meta, ", "))
}

func formatMicrosoftPackageSummary(pkgs []microsoftPackage) string {
	if len(pkgs) == 1 {
		return fmt.Sprintf("%s (%s)", pkgs[0].FileName, pkgs[0].Version)
	}
	return fmt.Sprintf("%d packages (%s)", len(pkgs), pkgs[0].Version)
}

type microsoftUploadFile struct {
	zipName   string
	localPath string
}

// applyMicrosoftSubmissionPlan mutates the cloned Partner Center submission map in place
// while preserving every unmanaged field, returning the files that must be placed in the
// upload ZIP archive.
func applyMicrosoftSubmissionPlan(sub map[string]any, plan microsoftSubmissionPlan) ([]microsoftUploadFile, error) {
	diff := computeMicrosoftSubmissionDiff(sub, plan)
	var uploads []microsoftUploadFile

	if diff.PackagesChanged {
		minDX := "None"
		minRAM := "None"
		existing, _ := sub[plan.packagesKey].([]any)
		updated := make([]any, 0, len(existing)+len(plan.packages))
		for _, item := range existing {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if !strings.EqualFold(stringField(m, "fileStatus"), "PendingDelete") {
				if v := stringField(m, "minimumDirectXVersion"); v != "" && minDX == "None" {
					minDX = v
				}
				if v := stringField(m, "minimumSystemRam"); v != "" && minRAM == "None" {
					minRAM = v
				}
			}
			m["fileStatus"] = "PendingDelete"
			updated = append(updated, m)
		}
		for _, pkg := range plan.packages {
			entry := map[string]any{
				"fileName":              pkg.FileName,
				"fileStatus":            "PendingUpload",
				"minimumDirectXVersion": minDX,
				"minimumSystemRam":      minRAM,
			}
			updated = append(updated, entry)
			uploads = append(uploads, microsoftUploadFile{
				zipName:   pkg.FileName,
				localPath: pkg.Path,
			})
		}
		sub[plan.packagesKey] = updated
	}

	if diff.RolloutChanged {
		opts := mapField(sub, "packageDeliveryOptions")
		if opts == nil {
			opts = map[string]any{}
			sub["packageDeliveryOptions"] = opts
		}
		rollout := mapField(opts, "packageRollout")
		if rollout == nil {
			rollout = map[string]any{}
			opts["packageRollout"] = rollout
		}
		rollout["isPackageRollout"] = plan.rolloutEnabled
		rollout["packageRolloutPercentage"] = plan.rolloutPct
	}

	if plan.listings != nil {
		listingsMap := mapField(sub, "listings")
		if listingsMap == nil {
			listingsMap = map[string]any{}
			sub["listings"] = listingsMap
		}
		for _, loc := range plan.listings.Locales {
			m := loc.MicrosoftStore
			localeKey, localeEntry := findMicrosoftLocaleEntry(listingsMap, m.Locale)
			if localeEntry == nil {
				localeKey = m.Locale
				localeEntry = map[string]any{}
				listingsMap[localeKey] = localeEntry
			}
			base := mapField(localeEntry, "baseListing")
			if base == nil {
				base = map[string]any{}
				localeEntry["baseListing"] = base
			}
			setIfNonEmpty := func(field, val string) {
				if val != "" {
					base[field] = val
				}
			}
			setIfNonEmpty("title", m.Title)
			setIfNonEmpty("shortTitle", m.ShortTitle)
			setIfNonEmpty("shortDescription", m.ShortDescription)
			setIfNonEmpty("description", m.Description)
			setIfNonEmpty("releaseNotes", m.ReleaseNotes)
			setIfNonEmpty("copyrightAndTrademarkInfo", m.Copyright)
			setIfNonEmpty("additionalLicenseTerms", m.LicenseTerms)
			setIfNonEmpty("supportContactInfo", m.SupportContact)

			if len(m.Keywords) > 0 {
				base["keywords"] = m.Keywords
			}
			if len(m.Features) > 0 {
				base["features"] = m.Features
			}

			if len(m.Screenshots) > 0 {
				existingImages, _ := base["images"].([]any)
				var nextImages []any
				replacedTypes := map[string]bool{}
				plannedByType := map[string][]string{}
				for _, imgType := range sortedMapKeys(m.Screenshots) {
					files := m.Screenshots[imgType]
					if len(files) == 0 {
						continue
					}
					desiredNames := plannedMicrosoftImageNames(m.Locale, imgType, files)
					currentNames := activeMicrosoftImagesByType(base, imgType)
					if !microsoftImageNamesMatch(currentNames, desiredNames) {
						replacedTypes[strings.ToLower(imgType)] = true
						plannedByType[imgType] = desiredNames
					}
				}
				if len(replacedTypes) > 0 {
					for _, item := range existingImages {
						img, ok := item.(map[string]any)
						if !ok {
							continue
						}
						if replacedTypes[strings.ToLower(stringField(img, "imageType"))] {
							img["fileStatus"] = "PendingDelete"
						}
						nextImages = append(nextImages, img)
					}
					for _, imgType := range sortedMapKeys(plannedByType) {
						files := m.Screenshots[imgType]
						names := plannedByType[imgType]
						for i, absPath := range files {
							nextImages = append(nextImages, map[string]any{
								"fileName":   names[i],
								"imageType":  imgType,
								"fileStatus": "PendingUpload",
							})
							uploads = append(uploads, microsoftUploadFile{
								zipName:   names[i],
								localPath: absPath,
							})
						}
					}
					base["images"] = nextImages
				}
			}
		}
	}

	return uploads, nil
}

func writeMicrosoftUploadZip(files []microsoftUploadFile) (string, error) {
	tmp, err := os.CreateTemp("", "nsgo-msstore-*.zip")
	if err != nil {
		return "", err
	}
	zipPath := tmp.Name()
	zw := zip.NewWriter(tmp)
	for _, f := range files {
		src, err := os.Open(f.localPath)
		if err != nil {
			zw.Close()
			tmp.Close()
			os.Remove(zipPath)
			return "", err
		}
		h := &zip.FileHeader{
			Name:   f.zipName,
			Method: zip.Store,
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			src.Close()
			zw.Close()
			tmp.Close()
			os.Remove(zipPath)
			return "", err
		}
		if _, err := io.Copy(w, src); err != nil {
			src.Close()
			zw.Close()
			tmp.Close()
			os.Remove(zipPath)
			return "", err
		}
		src.Close()
	}
	if err := zw.Close(); err != nil {
		tmp.Close()
		os.Remove(zipPath)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(zipPath)
		return "", err
	}
	return zipPath, nil
}

func mapField(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	v, _ := m[key].(map[string]any)
	return v
}

func findMicrosoftLocaleEntry(listings map[string]any, locale string) (string, map[string]any) {
	if listings == nil {
		return "", nil
	}
	if entry := mapField(listings, locale); entry != nil {
		return locale, entry
	}
	for k, v := range listings {
		if strings.EqualFold(k, locale) {
			if entry, ok := v.(map[string]any); ok {
				return k, entry
			}
		}
	}
	return "", nil
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, _ := m[key].(string)
	return v
}

func floatField(m map[string]any, key string) float64 {
	if m == nil {
		return 0
	}
	v, _ := m[key].(float64)
	return v
}

func stringSliceField(m map[string]any, key string) []string {
	if m == nil {
		return nil
	}
	raw, ok := m[key].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
