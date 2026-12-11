// Portions of the Apple web-session agreements client and CLI workflow in this
// file are ported from rorkai/App-Store-Connect-CLI (internal/web/agreements.go,
// internal/web/business_agreements.go, internal/web/developer_portal_session.go,
// and internal/cli/web/web_agreements.go) under the MIT License:
//
// Copyright (c) 2026 Rudrank Riyam
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in all
// copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
// SOFTWARE.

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
	"mime"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	appleWebSessionEnv = "NSGO_APPLE_WEB_SESSION"

	defaultAppleAppStoreWebBaseURL    = "https://appstoreconnect.apple.com"
	defaultAppleDeveloperPortalURL    = "https://developer.apple.com"
	appleOlympusContractMessagesPath  = "/olympus/v1/contractMessages"
	appleDeveloperPortalTeamsPath     = "/services-account/QH65B2/account/listTeams.action"
	appleDeveloperPortalHistoryPath   = "/services-account/QH65B2/account/getAgreementHistory"
	appleDeveloperPortalNotifsPath    = "/services-account/QH65B2/account/getNotifications"
	appleDeveloperPortalAcceptPath    = "/services-account/QH65B2/account/acceptAgreements"
	appleBusinessAgreementsPathPrefix = "/WebObjects/iTunesConnect.woa/ra/v1/contentProviders/"

	appleWebSessionCacheMaxBytes  int64 = 16 << 20
	maxAppleAgreementDownloadSize int64 = 64 << 20
)

var appleWebSessionUserCacheDir = os.UserCacheDir

// appStoreAPIErrorItem mirrors one entry in an App Store Connect JSON:API error response.
type appStoreAPIErrorItem struct {
	Status string                `json:"status"`
	Code   string                `json:"code"`
	Title  string                `json:"title"`
	Detail string                `json:"detail"`
	Meta   *appStoreAPIErrorMeta `json:"meta,omitempty"`
}

// appStoreAPIErrorMeta holds optional metadata on an App Store Connect error
// item, including nested associatedErrors keyed by resource path.
type appStoreAPIErrorMeta struct {
	AssociatedErrors map[string][]appStoreAPIErrorItem `json:"associatedErrors,omitempty"`
}

// appStoreAgreementError reports an App Store Connect API refusal caused by a
// missing, pending, or expired Apple legal agreement.
type appStoreAgreementError struct {
	Method    string
	Path      string
	Status    int
	Agreement string
	Details   string
}

func (e *appStoreAgreementError) Error() string {
	var action string
	switch e.Agreement {
	case "Paid Applications Agreement":
		action = "the Paid Applications Agreement (including tax and banking forms) is missing, pending, or expired; the Account Holder must review and accept it in App Store Connect (Business > Agreements)"
	case "Apple Developer Program License Agreement":
		action = "the Apple Developer Program License Agreement is missing, pending, or expired; the Account Holder must review and accept it in App Store Connect or Apple Developer Account (https://developer.apple.com/account)"
	default:
		action = "a required Apple agreement (Apple Developer Program License Agreement or Paid Applications Agreement) is missing, pending, or expired; the Account Holder must review and accept it in App Store Connect (Business > Agreements) or Apple Developer Account (https://developer.apple.com/account)"
	}
	if e.Details != "" {
		return fmt.Sprintf("App Store Connect blocked %s %s (HTTP %d): %s (%s)", e.Method, e.Path, e.Status, action, e.Details)
	}
	return fmt.Sprintf("App Store Connect blocked %s %s (HTTP %d): %s", e.Method, e.Path, e.Status, action)
}

// classifyAppStoreAgreementError inspects an App Store Connect error response
// and returns an *appStoreAgreementError when the failure is caused by a
// missing, pending, or expired Apple agreement.
func classifyAppStoreAgreementError(method, path string, status int, items []appStoreAPIErrorItem, details string) error {
	if !isAppStoreAgreementFailure(status, items) {
		return nil
	}
	return &appStoreAgreementError{
		Method:    method,
		Path:      path,
		Status:    status,
		Agreement: identifyAppStoreAgreement(items),
		Details:   details,
	}
}

func isAppStoreAgreementFailure(status int, items []appStoreAPIErrorItem) bool {
	if len(items) == 0 {
		return false
	}
	for _, item := range items {
		code := strings.ToUpper(strings.TrimSpace(item.Code))
		switch {
		case strings.Contains(code, "REQUIRED_AGREEMENTS_MISSING_OR_EXPIRED"),
			strings.Contains(code, "AGREEMENTS_MISSING"),
			strings.Contains(code, "AGREEMENT_EXPIRED"),
			strings.Contains(code, "AGREEMENT_MISSING"),
			strings.Contains(code, "CONTRACT_NOT_VALID"),
			strings.Contains(code, "CONTRACT_EXPIRED"),
			strings.Contains(code, "CONTRACT_MISSING"),
			strings.Contains(code, "PROGRAM_LICENSE_AGREEMENT"):
			return true
		case (status == http.StatusForbidden || status == http.StatusConflict || status == http.StatusPreconditionFailed) &&
			(strings.Contains(code, "AGREEMENT") || strings.Contains(code, "CONTRACT")):
			return true
		}

		if status != http.StatusForbidden && status != http.StatusConflict && status != http.StatusPreconditionFailed {
			continue
		}
		text := strings.ToLower(strings.TrimSpace(item.Title + " " + item.Detail))
		if isAppStoreAgreementText(text) {
			return true
		}
	}
	return false
}

func isAppStoreAgreementText(text string) bool {
	if text == "" {
		return false
	}
	if strings.Contains(text, "program license agreement") ||
		strings.Contains(text, "paid applications agreement") ||
		strings.Contains(text, "paid apps agreement") ||
		strings.Contains(text, "schedules 2 and 3") ||
		strings.Contains(text, "agreements, tax, and banking") ||
		strings.Contains(text, "in-effect agreement") {
		return true
	}
	if strings.Contains(text, "agreement") &&
		(strings.Contains(text, "missing or has expired") ||
			strings.Contains(text, "has not been signed") ||
			strings.Contains(text, "has expired") ||
			strings.Contains(text, "is missing") ||
			strings.Contains(text, "needs to be reviewed") ||
			strings.Contains(text, "must be accepted") ||
			strings.Contains(text, "accept the latest") ||
			strings.Contains(text, "required agreement")) {
		return true
	}
	if strings.Contains(text, "contract") &&
		(strings.Contains(text, "not valid") ||
			strings.Contains(text, "has expired") ||
			strings.Contains(text, "must be accepted") ||
			strings.Contains(text, "not been signed")) {
		return true
	}
	return false
}

func identifyAppStoreAgreement(items []appStoreAPIErrorItem) string {
	var hasPLA, hasPaid bool
	for _, item := range items {
		text := strings.ToLower(item.Code + " " + item.Title + " " + item.Detail)
		if strings.Contains(text, "program license agreement") ||
			strings.Contains(text, "developer program license") ||
			strings.Contains(text, "program_license") {
			hasPLA = true
		}
		if strings.Contains(text, "paid application") ||
			strings.Contains(text, "paid apps") ||
			strings.Contains(text, "schedule 2") ||
			strings.Contains(text, "schedule 3") ||
			strings.Contains(text, "schedules 2") ||
			strings.Contains(text, "tax and banking") ||
			strings.Contains(text, "tax, and banking") {
			hasPaid = true
		}
	}
	switch {
	case hasPLA && !hasPaid:
		return "Apple Developer Program License Agreement"
	case hasPaid && !hasPLA:
		return "Paid Applications Agreement"
	default:
		return "Apple Developer Program License Agreement or Paid Applications Agreement"
	}
}

// appleWebSession holds the cached Apple web session cookies and team/provider
// metadata written by an Apple web sign-in (see #2606).
type appleWebSession struct {
	Version          int                         `json:"version"`
	UpdatedAt        time.Time                   `json:"updated_at,omitzero"`
	UserEmail        string                      `json:"user_email,omitempty"`
	DeveloperTeamID  string                      `json:"developer_team_id,omitempty"`
	PublicProviderID string                      `json:"public_provider_id,omitempty"`
	ProviderName     string                      `json:"provider_name,omitempty"`
	Cookies          map[string][]appleWebCookie `json:"cookies"`
}

type appleWebCookie struct {
	Name     string    `json:"name"`
	Value    string    `json:"value"`
	Path     string    `json:"path,omitempty"`
	Domain   string    `json:"domain,omitempty"`
	Expires  time.Time `json:"expires,omitzero"`
	MaxAge   int       `json:"max_age,omitempty"`
	Secure   bool      `json:"secure,omitempty"`
	HttpOnly bool      `json:"http_only,omitempty"`
}

func defaultAppleWebSessionPath() (string, error) {
	cacheDir, err := appleWebSessionUserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cacheDir, "nsgo", "apple-web-session.json"), nil
}

// loadCachedAppleWebSession loads a cached Apple web session from explicitPath,
// NSGO_APPLE_WEB_SESSION, or the default user cache file. When no explicit path
// or env var is set and the default cache file does not exist, it returns
// (nil, "", false, nil).
func loadCachedAppleWebSession(explicitPath string) (session *appleWebSession, path string, explicit bool, err error) {
	explicitPath = strings.TrimSpace(explicitPath)
	envPath := strings.TrimSpace(os.Getenv(appleWebSessionEnv))
	switch {
	case explicitPath != "":
		path = explicitPath
		explicit = true
	case envPath != "":
		path = envPath
		explicit = true
	default:
		path, err = defaultAppleWebSessionPath()
		if err != nil {
			return nil, "", false, nil
		}
	}

	info, statErr := os.Stat(path)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) && !explicit {
			return nil, "", false, nil
		}
		return nil, path, explicit, fmt.Errorf("Apple web session %s: %w", path, statErr)
	}
	if !info.Mode().IsRegular() {
		return nil, path, explicit, fmt.Errorf("Apple web session %s must be a regular file", path)
	}
	if info.Size() > appleWebSessionCacheMaxBytes {
		return nil, path, explicit, fmt.Errorf("Apple web session %s exceeds %d bytes", path, appleWebSessionCacheMaxBytes)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, path, explicit, fmt.Errorf("read Apple web session %s: %w", path, err)
	}
	var parsed appleWebSession
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, path, explicit, fmt.Errorf("parse Apple web session %s: %w", path, err)
	}
	if len(parsed.Cookies) == 0 {
		return nil, path, explicit, fmt.Errorf("Apple web session %s has no cookies", path)
	}
	return &parsed, path, explicit, nil
}

func saveAppleWebSession(path string, session *appleWebSession) error {
	if strings.TrimSpace(path) == "" || session == nil {
		return nil
	}
	if err := ensureAppleWebPrivateDir(filepath.Dir(path)); err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to write Apple web session through symlink %s", path)
	}
	session.UpdatedAt = time.Now().UTC()
	if session.Version == 0 {
		session.Version = 1
	}
	data, err := json.MarshalIndent(session, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeAtomicPrivateFile(path, data, true)
}

func cookieJarFromAppleWebSession(session *appleWebSession) (*cookiejar.Jar, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	if session == nil {
		return jar, nil
	}
	for rawOrigin, entries := range session.Cookies {
		u, err := url.Parse(rawOrigin)
		if err != nil || u.Scheme == "" || u.Host == "" {
			continue
		}
		cookies := make([]*http.Cookie, 0, len(entries))
		for _, c := range entries {
			if strings.TrimSpace(c.Name) == "" {
				continue
			}
			cookies = append(cookies, &http.Cookie{
				Name:     c.Name,
				Value:    c.Value,
				Path:     c.Path,
				Domain:   c.Domain,
				Expires:  c.Expires,
				MaxAge:   c.MaxAge,
				Secure:   c.Secure,
				HttpOnly: c.HttpOnly,
			})
		}
		if len(cookies) > 0 {
			jar.SetCookies(u, cookies)
		}
	}
	return jar, nil
}

// appleContractMessage is an App Store Connect Olympus agreement alert banner.
type appleContractMessage struct {
	ID      string `json:"id"`
	Group   string `json:"group"`
	Subject string `json:"subject"`
	Message string `json:"message"`
}

// appleProgramAgreement summarizes one Apple Developer Program agreement record.
type appleProgramAgreement struct {
	AgreementID                         string `json:"agreementId"`
	Title                               string `json:"title"`
	Status                              string `json:"status"`
	Version                             string `json:"version"`
	IsProgramLicenseAgreement           bool   `json:"isProgramLicenseAgreement"`
	Pending                             bool   `json:"pending"`
	DateEffective                       string `json:"dateEffective,omitempty"`
	DateAccepted                        string `json:"dateAccepted,omitempty"`
	DateAgreeBy                         string `json:"dateAgreeBy,omitempty"`
	DownloadURL                         string `json:"downloadUrl,omitempty"`
	ProgramLicenseClassificationUnknown bool   `json:"programLicenseClassificationUnknown,omitempty"`
}

// appleBusinessAgreement summarizes one App Store Connect Business contract
// (including the Paid Applications agreement).
type appleBusinessAgreement struct {
	ContractID                   string  `json:"contractId"`
	ContractDisplayName          string  `json:"contractDisplayName"`
	ConfigID                     string  `json:"configId"`
	ConfigVersion                *int    `json:"configVersion,omitempty"`
	ConfigIsLatestVersion        *bool   `json:"configIsLatestVersion,omitempty"`
	IsInEffect                   *bool   `json:"isInEffect,omitempty"`
	Status                       string  `json:"status"`
	AvailableNewContractConfigID *string `json:"availableNewContractConfigId,omitempty"`
}

// appleAgreementsStatus reports agreement state read through an Apple web session.
type appleAgreementsStatus struct {
	TeamID                  string                   `json:"teamId"`
	Pending                 bool                     `json:"pending"`
	PendingAgreementIDs     []string                 `json:"pendingAgreementIds"`
	Warnings                []string                 `json:"warnings"`
	ContractMessages        []appleContractMessage   `json:"contractMessages"`
	Agreements              []appleProgramAgreement  `json:"agreements"`
	BusinessAgreements      []appleBusinessAgreement `json:"businessAgreements,omitempty"`
	PaidApplicationsChecked bool                     `json:"paidApplicationsChecked,omitempty"`
	PaidApplicationsActive  bool                     `json:"paidApplicationsActive,omitempty"`
	PaidApplicationsStatus  string                   `json:"paidApplicationsStatus,omitempty"`
}

// appleAgreementDownload holds the downloaded bytes of one program agreement.
// It intentionally omits the (possibly signed) download URL.
type appleAgreementDownload struct {
	AgreementID string
	TeamID      string
	Title       string
	Version     string
	ContentType string
	Body        []byte
}

// appleAgreementsAcceptResult reports the verified outcome of accepting agreements.
type appleAgreementsAcceptResult struct {
	TeamID       string                  `json:"teamId"`
	AgreementIDs []string                `json:"agreementIds"`
	Status       string                  `json:"status"`
	Verified     bool                    `json:"verified"`
	Agreements   []appleProgramAgreement `json:"agreements"`
}

// developerPortalAgreementsResultError reports a Developer Portal agreement
// services failure returned inside an HTTP 200 envelope via non-zero resultCode.
type developerPortalAgreementsResultError struct {
	ResultCode int
	Message    string
}

func (e *developerPortalAgreementsResultError) Error() string {
	return fmt.Sprintf("Developer Portal agreements request failed (resultCode %d): %s", e.ResultCode, e.Message)
}

type developerAgreementsEnvelope struct {
	ResultCode    *int                       `json:"resultCode"`
	ResultString  string                     `json:"resultString"`
	UserString    string                     `json:"userString"`
	Agreements    []developerAgreementRecord `json:"agreements"`
	Notifications *struct {
		AgreementsOutstanding []developerAgreementRecord `json:"agreementsOutstanding"`
	} `json:"notifications"`
}

type developerAgreementRecord struct {
	AgreementID          string `json:"agreementId"`
	Title                string `json:"title"`
	Status               string `json:"status"`
	Version              string `json:"version"`
	DateEffective        int64  `json:"dateEffective"`
	DateAccepted         int64  `json:"dateAccepted"`
	DateAgreeBy          int64  `json:"dateAgreeBy"`
	IsAgreementPLA       *bool  `json:"isAgreementPLA"`
	AgreementDownloadURL string `json:"agreementDownloadUrl"`
}

type developerPortalTeam struct {
	TeamID string `json:"teamId"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

// appleWebAgreementsClient queries App Store Connect Olympus, Business, and
// Apple Developer Portal agreement endpoints using a cached Apple web session.
type appleWebAgreementsClient struct {
	appStoreBaseURL        string
	developerPortalBaseURL string
	httpClient             *http.Client
	session                *appleWebSession
	sessionPath            string
	publicProviderID       string
	providerName           string

	mu            sync.Mutex
	teamSelector  string
	teamID        string
	developerCSRF string
	developerTS   string
}

func newAppleWebAgreementsClient(session *appleWebSession, sessionPath string) (*appleWebAgreementsClient, error) {
	jar, err := cookieJarFromAppleWebSession(session)
	if err != nil {
		return nil, err
	}
	c := &appleWebAgreementsClient{
		appStoreBaseURL:        defaultAppleAppStoreWebBaseURL,
		developerPortalBaseURL: defaultAppleDeveloperPortalURL,
		httpClient:             &http.Client{Timeout: 60 * time.Second, Jar: jar},
		session:                session,
		sessionPath:            sessionPath,
	}
	if session != nil {
		c.teamID = strings.TrimSpace(session.DeveloperTeamID)
		c.publicProviderID = strings.TrimSpace(session.PublicProviderID)
		c.providerName = strings.TrimSpace(session.ProviderName)
	}
	return c, nil
}

func (c *appleWebAgreementsClient) setTeamSelector(selector string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.teamSelector = strings.TrimSpace(selector)
}

func (c *appleWebAgreementsClient) appStoreOrigin() string {
	if c != nil && strings.TrimSpace(c.appStoreBaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(c.appStoreBaseURL), "/")
	}
	return defaultAppleAppStoreWebBaseURL
}

func (c *appleWebAgreementsClient) developerPortalOrigin() string {
	if c != nil && strings.TrimSpace(c.developerPortalBaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(c.developerPortalBaseURL), "/")
	}
	return defaultAppleDeveloperPortalURL
}

func (c *appleWebAgreementsClient) client() *http.Client {
	if c != nil && c.httpClient != nil {
		return c.httpClient
	}
	return http.DefaultClient
}

func (c *appleWebAgreementsClient) currentTeamID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.teamID
}

func (c *appleWebAgreementsClient) currentTeamSelector() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.teamSelector
}

func (c *appleWebAgreementsClient) rememberTeam(teamID string) {
	teamID = strings.TrimSpace(teamID)
	c.mu.Lock()
	c.teamID = teamID
	session := c.session
	c.mu.Unlock()
	if session != nil {
		session.DeveloperTeamID = teamID
	}
}

func (c *appleWebAgreementsClient) captureCSRFTokens(headers http.Header) {
	csrf := headerValueFold(headers, "csrf")
	csrfTS := headerValueFold(headers, "csrf_ts")
	if csrf == "" && csrfTS == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if csrf != "" {
		c.developerCSRF = csrf
	}
	if csrfTS != "" {
		c.developerTS = csrfTS
	}
}

func (c *appleWebAgreementsClient) applyCSRFTokens(headers http.Header) {
	c.mu.Lock()
	csrf, csrfTS := c.developerCSRF, c.developerTS
	c.mu.Unlock()
	if csrf != "" {
		headers.Set("csrf", csrf)
	}
	if csrfTS != "" {
		headers.Set("csrf_ts", csrfTS)
	}
}

func headerValueFold(headers http.Header, key string) string {
	for k, vals := range headers {
		if strings.EqualFold(k, key) {
			for _, v := range vals {
				if trimmed := strings.TrimSpace(v); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

// GetAgreementsStatus performs a read-only check of App Store Connect's
// agreement alert banner, the team's Developer Portal agreement history and
// outstanding notifications, and (when a public provider ID is configured on
// the session) App Store Connect's Business agreements for Paid Applications.
func (c *appleWebAgreementsClient) GetAgreementsStatus(ctx context.Context) (*appleAgreementsStatus, error) {
	messages, err := c.getContractMessages(ctx)
	if err != nil {
		return nil, err
	}
	result := &appleAgreementsStatus{
		Pending:          len(messages) > 0,
		ContractMessages: messages,
	}
	teamID, envelope, err := c.fetchAgreementHistory(ctx)
	result.TeamID = teamID
	if err != nil {
		return result, err
	}
	outstanding, err := c.fetchOutstandingAgreements(ctx, teamID)
	c.applyAgreementHistory(result, envelope, outstanding)
	if err != nil {
		return result, err
	}
	if strings.TrimSpace(c.publicProviderID) != "" {
		biz, bizErr := c.listBusinessAgreements(ctx)
		if bizErr != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("could not check Business / Paid Applications agreements: %v", bizErr))
		} else {
			applyBusinessAgreementsStatus(result, biz)
		}
	}
	return result, nil
}

// GetAgreementHistory reads only the team's Developer Portal agreement history.
func (c *appleWebAgreementsClient) GetAgreementHistory(ctx context.Context) (*appleAgreementsStatus, error) {
	teamID, envelope, err := c.fetchAgreementHistory(ctx)
	if err != nil {
		return nil, err
	}
	result := &appleAgreementsStatus{
		TeamID:           teamID,
		ContractMessages: []appleContractMessage{},
	}
	c.applyAgreementHistory(result, envelope, nil)
	return result, nil
}

func (c *appleWebAgreementsClient) applyAgreementHistory(result *appleAgreementsStatus, envelope *developerAgreementsEnvelope, outstanding []developerAgreementRecord) {
	agreements := make([]appleProgramAgreement, 0, len(envelope.Agreements))
	byID := make(map[string]int, len(envelope.Agreements))
	classificationKnown := make(map[string]bool, len(envelope.Agreements))
	for _, record := range envelope.Agreements {
		agreement := c.newAgreement(record)
		byID[agreement.AgreementID] = len(agreements)
		classificationKnown[agreement.AgreementID] = record.IsAgreementPLA != nil
		agreements = append(agreements, agreement)
	}
	for _, record := range outstanding {
		id := strings.TrimSpace(record.AgreementID)
		index, found := byID[id]
		if !found || id == "" {
			index = len(agreements)
			byID[id] = index
			agreements = append(agreements, c.newAgreement(record))
			classificationKnown[id] = record.IsAgreementPLA != nil
		}
		if !classificationKnown[id] && record.IsAgreementPLA != nil {
			agreements[index].IsProgramLicenseAgreement = *record.IsAgreementPLA
			classificationKnown[id] = true
		}
		agreements[index].ProgramLicenseClassificationUnknown = !classificationKnown[id]
		agreements[index].Pending = true
	}
	result.PendingAgreementIDs = []string{}
	result.Warnings = []string{}
	hasPending := false
	seenIDs := make(map[string]bool)
	for _, agreement := range agreements {
		if agreement.Pending {
			hasPending = true
			if id := agreement.AgreementID; id != "" && !seenIDs[id] {
				result.PendingAgreementIDs = append(result.PendingAgreementIDs, id)
				seenIDs[id] = true
			}
			result.Pending = true
		}
	}
	result.Agreements = agreements
	if len(result.ContractMessages) > 0 && !hasPending {
		result.Warnings = append(result.Warnings, "App Store Connect reports an agreement alert, but Developer Portal history and notifications do not identify a pending agreement ID; review the alert in App Store Connect.")
	}
}

func applyBusinessAgreementsStatus(result *appleAgreementsStatus, agreements []appleBusinessAgreement) {
	result.BusinessAgreements = agreements
	result.PaidApplicationsChecked = true
	result.PaidApplicationsActive = false
	result.PaidApplicationsStatus = "not found"

	for _, ag := range agreements {
		name := strings.ToLower(strings.TrimSpace(ag.ContractDisplayName))
		if !strings.Contains(name, "paid app") {
			continue
		}
		status := strings.TrimSpace(ag.Status)
		inEffect := false
		if ag.IsInEffect != nil {
			inEffect = *ag.IsInEffect
		} else if strings.EqualFold(status, "ACTIVE") || strings.EqualFold(status, "IN_EFFECT") {
			inEffect = true
		}
		hasUpdate := ag.AvailableNewContractConfigID != nil && strings.TrimSpace(*ag.AvailableNewContractConfigID) != ""
		switch {
		case inEffect && !hasUpdate:
			result.PaidApplicationsActive = true
			if status == "" {
				status = "active"
			}
			result.PaidApplicationsStatus = status
			return
		case inEffect && hasUpdate:
			result.PaidApplicationsActive = false
			result.PaidApplicationsStatus = "update pending"
			result.Warnings = append(result.Warnings, "Paid Applications Agreement has a pending update in App Store Connect (Business > Agreements).")
			return
		default:
			result.PaidApplicationsActive = false
			if status == "" {
				status = "pending"
			}
			result.PaidApplicationsStatus = status
			return
		}
	}
}

func (c *appleWebAgreementsClient) getContractMessages(ctx context.Context) ([]appleContractMessage, error) {
	reqURL := c.appStoreOrigin() + appleOlympusContractMessagesPath
	headers := http.Header{
		"Accept":  {"application/json"},
		"Referer": {c.appStoreOrigin() + "/"},
	}
	body, err := c.doWebHTTP(ctx, http.MethodGet, reqURL, nil, headers, "App Store Connect")
	if err != nil {
		return nil, fmt.Errorf("fetch App Store Connect contract messages: %w", err)
	}
	var messages []appleContractMessage
	if err := json.Unmarshal(body, &messages); err != nil {
		return nil, fmt.Errorf("parse App Store Connect contract messages: %w", err)
	}
	return messages, nil
}

func (c *appleWebAgreementsClient) listBusinessAgreements(ctx context.Context) ([]appleBusinessAgreement, error) {
	providerID := strings.TrimSpace(c.publicProviderID)
	if providerID == "" {
		return nil, errors.New("public provider ID is required for Business agreements")
	}
	reqURL := c.appStoreOrigin() + appleBusinessAgreementsPathPrefix + url.PathEscape(providerID) + "/agreements"
	headers := http.Header{
		"Accept":              {"application/json"},
		"X-CSRF-ITC":          {"agreements-ui"},
		"X-Connect-Team-Type": {"PURPLESOFTWARE"},
		"X-Connect-Team-ID":   {providerID},
		"Referer":             {c.appStoreOrigin() + "/business"},
	}
	body, err := c.doWebHTTP(ctx, http.MethodGet, reqURL, nil, headers, "App Store Connect Business")
	if err != nil {
		return nil, err
	}
	var resp struct {
		Data *struct {
			Agreements *[]appleBusinessAgreement `json:"agreements"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, errors.New("App Store Connect Business agreements returned a malformed response")
	}
	if resp.Data == nil || resp.Data.Agreements == nil {
		return nil, errors.New("App Store Connect Business agreements response is missing agreements")
	}
	return *resp.Data.Agreements, nil
}

func (c *appleWebAgreementsClient) ensureDeveloperPortalSession(ctx context.Context) error {
	teams, err := c.fetchDeveloperPortalTeams(ctx)
	if err != nil {
		return err
	}
	team, err := resolveDeveloperPortalTeam(teams, c.currentTeamSelector(), c.currentTeamID(), c.publicProviderID, c.providerName)
	if err != nil {
		return err
	}
	c.rememberTeam(team.TeamID)
	return nil
}

func (c *appleWebAgreementsClient) fetchDeveloperPortalTeams(ctx context.Context) ([]developerPortalTeam, error) {
	headers := http.Header{
		"Accept":           {"application/json, text/javascript, */*; q=0.01"},
		"Content-Type":     {"application/x-www-form-urlencoded"},
		"Referer":          {c.developerPortalOrigin() + "/account"},
		"X-Requested-With": {"XMLHttpRequest"},
	}
	body, resp, err := c.doWebHTTPRaw(ctx, http.MethodPost, c.developerPortalOrigin()+appleDeveloperPortalTeamsPath, nil, headers, "Developer Portal")
	if err != nil {
		return nil, err
	}
	c.captureCSRFTokens(resp.Header)
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("Developer Portal web session rejected (HTTP %d); refresh the cached Apple web session", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Developer Portal listTeams failed (HTTP %d)", resp.StatusCode)
	}
	var payload struct {
		ResultCode   *int                  `json:"resultCode"`
		ResultString string                `json:"resultString"`
		UserString   string                `json:"userString"`
		Teams        []developerPortalTeam `json:"teams"`
		Data         struct {
			Teams []developerPortalTeam `json:"teams"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("parse Developer Portal teams response: %w", err)
	}
	teams := payload.Teams
	if len(teams) == 0 {
		teams = payload.Data.Teams
	}
	if len(teams) == 0 && payload.ResultCode != nil && *payload.ResultCode != 0 {
		msg := strings.TrimSpace(firstNonEmpty(payload.UserString, payload.ResultString))
		if msg == "" {
			msg = "unknown Developer Portal error"
		}
		return nil, &developerPortalAgreementsResultError{ResultCode: *payload.ResultCode, Message: msg}
	}
	return teams, nil
}

func resolveDeveloperPortalTeam(teams []developerPortalTeam, selector, cachedTeamID, publicProviderID, providerName string) (developerPortalTeam, error) {
	valid := make([]developerPortalTeam, 0, len(teams))
	for _, team := range teams {
		team.TeamID = strings.TrimSpace(team.TeamID)
		team.Name = strings.TrimSpace(team.Name)
		if team.TeamID != "" {
			valid = append(valid, team)
		}
	}
	if len(valid) == 0 {
		return developerPortalTeam{}, errors.New("Apple account has no Developer Portal team; an active Apple Developer Program membership may be required")
	}
	if selector = strings.TrimSpace(selector); selector != "" {
		return matchDeveloperPortalTeamSelector(valid, selector)
	}
	if cachedTeamID = strings.TrimSpace(cachedTeamID); cachedTeamID != "" {
		for _, team := range valid {
			if strings.EqualFold(cachedTeamID, team.TeamID) {
				return team, nil
			}
		}
	}
	if publicProviderID = strings.TrimSpace(publicProviderID); publicProviderID != "" {
		for _, team := range valid {
			if strings.EqualFold(publicProviderID, team.TeamID) {
				return team, nil
			}
		}
	}
	if providerName = strings.TrimSpace(providerName); providerName != "" {
		var exact []developerPortalTeam
		for _, team := range valid {
			if strings.EqualFold(providerName, team.Name) {
				exact = append(exact, team)
			}
		}
		if len(exact) == 1 {
			return exact[0], nil
		}
		if len(exact) > 1 {
			return developerPortalTeam{}, fmt.Errorf("Developer Portal team %q matches multiple teams; pass -team with one of: %s", providerName, formatDeveloperPortalTeamList(exact))
		}
	}
	if len(valid) == 1 {
		return valid[0], nil
	}
	return developerPortalTeam{}, fmt.Errorf("Apple account belongs to %d Developer Portal teams; pass -team with one of: %s", len(valid), formatDeveloperPortalTeamList(valid))
}

func matchDeveloperPortalTeamSelector(teams []developerPortalTeam, selector string) (developerPortalTeam, error) {
	var idMatches []developerPortalTeam
	for _, team := range teams {
		if strings.EqualFold(selector, team.TeamID) {
			idMatches = append(idMatches, team)
		}
	}
	if len(idMatches) == 1 {
		return idMatches[0], nil
	}
	if len(idMatches) > 1 {
		return developerPortalTeam{}, fmt.Errorf("Developer Portal team %q matches multiple teams; pass -team with one of: %s", selector, formatDeveloperPortalTeamList(idMatches))
	}
	var nameMatches []developerPortalTeam
	for _, team := range teams {
		if team.Name != "" && strings.EqualFold(selector, team.Name) {
			nameMatches = append(nameMatches, team)
		}
	}
	if len(nameMatches) == 1 {
		return nameMatches[0], nil
	}
	if len(nameMatches) > 1 {
		return developerPortalTeam{}, fmt.Errorf("Developer Portal team %q matches multiple teams; pass -team with one of: %s", selector, formatDeveloperPortalTeamList(nameMatches))
	}
	return developerPortalTeam{}, fmt.Errorf("unknown Developer Portal team %q; pass -team with one of: %s", selector, formatDeveloperPortalTeamList(teams))
}

func formatDeveloperPortalTeamList(teams []developerPortalTeam) string {
	listed := append([]developerPortalTeam(nil), teams...)
	slices.SortFunc(listed, func(a, b developerPortalTeam) int {
		if a.TeamID == b.TeamID {
			return cmp.Compare(a.Name, b.Name)
		}
		return cmp.Compare(a.TeamID, b.TeamID)
	})
	parts := make([]string, 0, len(listed))
	for _, team := range listed {
		if team.Name == "" {
			parts = append(parts, team.TeamID)
		} else {
			parts = append(parts, fmt.Sprintf("%s (%s)", team.TeamID, team.Name))
		}
	}
	return strings.Join(parts, ", ")
}

func (c *appleWebAgreementsClient) fetchAgreementHistory(ctx context.Context) (string, *developerAgreementsEnvelope, error) {
	if err := c.ensureDeveloperPortalSession(ctx); err != nil {
		return "", nil, err
	}
	teamID := c.currentTeamID()
	if teamID == "" {
		return "", nil, errors.New("Developer Portal team is not selected; refresh the cached Apple web session or pass -team")
	}
	envelope, err := c.doDeveloperPortalAgreementsRequest(ctx, appleDeveloperPortalHistoryPath, map[string]string{"teamId": teamID})
	if err != nil {
		return teamID, nil, err
	}
	return teamID, envelope, nil
}

func (c *appleWebAgreementsClient) fetchOutstandingAgreements(ctx context.Context, teamID string) ([]developerAgreementRecord, error) {
	envelope, err := c.doDeveloperPortalAgreementsRequest(ctx, appleDeveloperPortalNotifsPath, map[string]string{"teamId": teamID})
	if err != nil {
		return nil, fmt.Errorf("fetch Developer Portal agreement notifications: %w", err)
	}
	if envelope.Notifications == nil {
		return nil, errors.New("Developer Portal agreement notifications response is missing notifications")
	}
	return envelope.Notifications.AgreementsOutstanding, nil
}

func (c *appleWebAgreementsClient) doDeveloperPortalAgreementsRequest(ctx context.Context, path string, payload any) (*developerAgreementsEnvelope, error) {
	headers := http.Header{
		"Accept":           {"application/json, text/javascript, */*; q=0.01"},
		"Content-Type":     {"application/json"},
		"Referer":          {c.developerPortalOrigin() + "/account"},
		"X-Requested-With": {"XMLHttpRequest"},
	}
	c.applyCSRFTokens(headers)
	body, resp, err := c.doWebHTTPRaw(ctx, http.MethodPost, c.developerPortalOrigin()+path, payload, headers, "Developer Portal")
	if err != nil {
		return nil, err
	}
	c.captureCSRFTokens(resp.Header)
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("Developer Portal web session rejected (HTTP %d); refresh the cached Apple web session", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Developer Portal request %s failed (HTTP %d)", path, resp.StatusCode)
	}
	var envelope developerAgreementsEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("parse Developer Portal agreements response: %w", err)
	}
	if envelope.ResultCode == nil {
		return nil, errors.New("Developer Portal agreements response is missing resultCode")
	}
	if *envelope.ResultCode != 0 {
		msg := strings.TrimSpace(firstNonEmpty(envelope.UserString, envelope.ResultString))
		if msg == "" {
			msg = "unknown Developer Portal error"
		}
		return nil, &developerPortalAgreementsResultError{ResultCode: *envelope.ResultCode, Message: msg}
	}
	return &envelope, nil
}

// DownloadAgreement fetches the content of one agreement from the team's
// Developer Portal agreement history. The download URL must be HTTPS on the
// Developer Portal origin and redirects to other origins or plain HTTP are
// rejected. Signed download URLs are never echoed in errors or results.
func (c *appleWebAgreementsClient) DownloadAgreement(ctx context.Context, agreementID string) (*appleAgreementDownload, error) {
	agreementID = strings.TrimSpace(agreementID)
	if agreementID == "" {
		return nil, errors.New("agreement ID is required")
	}
	teamID, envelope, err := c.fetchAgreementHistory(ctx)
	if err != nil {
		return nil, err
	}
	var agreement *appleProgramAgreement
	for _, record := range envelope.Agreements {
		candidate := c.newAgreement(record)
		if candidate.AgreementID == agreementID {
			agreement = &candidate
			break
		}
	}
	if agreement == nil {
		return nil, fmt.Errorf("agreement %q was not found in the team's agreement history; run 'nsgo publish agreements status' to list agreement IDs", agreementID)
	}
	if strings.TrimSpace(agreement.DownloadURL) == "" {
		return nil, fmt.Errorf("agreement %q does not report a download URL", agreementID)
	}

	portalOrigin, err := url.Parse(c.developerPortalOrigin())
	if err != nil {
		return nil, fmt.Errorf("invalid Developer Portal base URL: %w", err)
	}
	target, err := url.Parse(agreement.DownloadURL)
	if err != nil {
		return nil, fmt.Errorf("agreement %q reports an invalid download URL", agreementID)
	}
	if err := validateAgreementDownloadTarget(portalOrigin, target, "download URL"); err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, errors.New("create agreement download request failed")
	}
	req.Header.Set("Accept", "application/pdf, application/octet-stream, */*;q=0.1")
	req.Header.Set("Referer", c.developerPortalOrigin()+"/account")

	httpClient := *c.client()
	prevRedirect := httpClient.CheckRedirect
	httpClient.CheckRedirect = func(redirect *http.Request, via []*http.Request) error {
		if err := validateAgreementDownloadTarget(portalOrigin, redirect.URL, "redirect"); err != nil {
			return err
		}
		if len(via) >= 10 {
			return errors.New("agreement download stopped after 10 redirects")
		}
		if prevRedirect != nil {
			if err := prevRedirect(redirect, via); err != nil {
				return err
			}
			return validateAgreementDownloadTarget(portalOrigin, redirect.URL, "redirect")
		}
		return nil
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, redactAgreementDownloadError(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("Developer Portal web session rejected (HTTP %d); refresh the cached Apple web session", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Developer Portal agreement download failed (HTTP %d)", resp.StatusCode)
	}
	contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if mediaType, _, _ := mime.ParseMediaType(contentType); strings.EqualFold(mediaType, "text/html") {
		return nil, fmt.Errorf("Developer Portal returned an HTML page instead of agreement %q content; refresh the cached Apple web session", agreementID)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAppleAgreementDownloadSize+1))
	if err != nil {
		return nil, fmt.Errorf("read agreement download response: %w", err)
	}
	if int64(len(body)) > maxAppleAgreementDownloadSize {
		return nil, fmt.Errorf("agreement %q content exceeds the %d byte download limit", agreementID, maxAppleAgreementDownloadSize)
	}
	if len(body) == 0 {
		return nil, fmt.Errorf("Developer Portal returned empty content for agreement %q (HTTP %d); nothing was saved", agreementID, resp.StatusCode)
	}
	return &appleAgreementDownload{
		AgreementID: agreement.AgreementID,
		TeamID:      teamID,
		Title:       agreement.Title,
		Version:     agreement.Version,
		ContentType: contentType,
		Body:        body,
	}, nil
}

func validateAgreementDownloadTarget(portalOrigin, target *url.URL, kind string) error {
	if target == nil || target.Hostname() == "" {
		return fmt.Errorf("agreement %s is missing a host", kind)
	}
	if !strings.EqualFold(target.Scheme, "https") {
		return fmt.Errorf("agreement %s to %s must use https", kind, target.Hostname())
	}
	if !sameURLOrigin(portalOrigin, target) {
		return fmt.Errorf("agreement %s targets %s instead of the Developer Portal origin %s", kind, target.Host, portalOrigin.Host)
	}
	return nil
}

func redactAgreementDownloadError(err error) error {
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		if errors.Is(urlErr.Err, context.Canceled) || errors.Is(urlErr.Err, context.DeadlineExceeded) {
			return urlErr.Err
		}
		if strings.Contains(urlErr.Err.Error(), "Location header") {
			return errors.New("agreement download request failed: redirect carried a malformed Location header")
		}
		return fmt.Errorf("agreement download request failed: %w", urlErr.Err)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("agreement download request failed: %w", err)
}

// AcceptAgreements accepts the named Developer Portal agreements for the web
// session's team. Apple only permits the team's Account Holder to accept.
func (c *appleWebAgreementsClient) AcceptAgreements(ctx context.Context, agreementIDs []string) (*appleAgreementsAcceptResult, error) {
	cleaned := uniqueTrimmedStrings(agreementIDs)
	if len(cleaned) == 0 {
		return nil, errors.New("at least one agreement ID is required")
	}
	if err := c.ensureDeveloperPortalSession(ctx); err != nil {
		return nil, err
	}
	teamID := c.currentTeamID()
	if teamID == "" {
		return nil, errors.New("Developer Portal team is not selected; refresh the cached Apple web session or pass -team")
	}
	payload := struct {
		TeamID       string   `json:"teamId"`
		AgreementIDs []string `json:"agreementIds"`
	}{TeamID: teamID, AgreementIDs: cleaned}
	envelope, err := c.doDeveloperPortalAgreementsRequest(ctx, appleDeveloperPortalAcceptPath, payload)
	if err != nil {
		return nil, err
	}
	agreements := make([]appleProgramAgreement, 0, len(envelope.Agreements))
	for _, record := range envelope.Agreements {
		agreements = append(agreements, c.newAgreement(record))
	}
	return &appleAgreementsAcceptResult{
		TeamID:       teamID,
		AgreementIDs: cleaned,
		Status:       "accepted",
		Agreements:   agreements,
	}, nil
}

// verifyAcceptedAgreements confirms against re-read agreement history that
// every accepted agreement ID is present and no longer pending.
func verifyAcceptedAgreements(teamID string, requestedIDs []string, status *appleAgreementsStatus) (*appleAgreementsAcceptResult, error) {
	byID := make(map[string]appleProgramAgreement, len(status.Agreements))
	for _, ag := range status.Agreements {
		byID[ag.AgreementID] = ag
	}
	if strings.TrimSpace(teamID) == "" {
		teamID = status.TeamID
	}
	var missing, pending []string
	agreements := make([]appleProgramAgreement, 0, len(requestedIDs))
	for _, id := range requestedIDs {
		ag, ok := byID[id]
		switch {
		case !ok:
			missing = append(missing, id)
		case ag.Pending:
			pending = append(pending, id)
		default:
			agreements = append(agreements, ag)
		}
	}
	if len(missing) > 0 || len(pending) > 0 {
		var problems []string
		if len(pending) > 0 {
			problems = append(problems, fmt.Sprintf("agreement(s) %s are still pending after acceptance", strings.Join(pending, ", ")))
		}
		if len(missing) > 0 {
			problems = append(problems, fmt.Sprintf("agreement(s) %s are not present in the team's agreement history", strings.Join(missing, ", ")))
		}
		return nil, fmt.Errorf("%s; run 'nsgo publish agreements status' to inspect", strings.Join(problems, "; "))
	}
	return &appleAgreementsAcceptResult{
		TeamID:       teamID,
		AgreementIDs: requestedIDs,
		Status:       "accepted",
		Verified:     true,
		Agreements:   agreements,
	}, nil
}

func (c *appleWebAgreementsClient) newAgreement(record developerAgreementRecord) appleProgramAgreement {
	downloadURL := strings.TrimSpace(record.AgreementDownloadURL)
	if downloadURL != "" && strings.HasPrefix(downloadURL, "/") {
		downloadURL = c.developerPortalOrigin() + downloadURL
	}
	pending := record.DateAccepted < record.DateEffective
	return appleProgramAgreement{
		AgreementID:                         strings.TrimSpace(record.AgreementID),
		Title:                               strings.TrimSpace(record.Title),
		Status:                              strings.TrimSpace(record.Status),
		Version:                             strings.TrimSpace(record.Version),
		IsProgramLicenseAgreement:           record.IsAgreementPLA != nil && *record.IsAgreementPLA,
		Pending:                             pending,
		DateEffective:                       formatAgreementMillis(record.DateEffective),
		DateAccepted:                        formatAgreementMillis(record.DateAccepted),
		DateAgreeBy:                         formatAgreementMillis(record.DateAgreeBy),
		DownloadURL:                         downloadURL,
		ProgramLicenseClassificationUnknown: pending && record.IsAgreementPLA == nil,
	}
}

func formatAgreementMillis(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

func (c *appleWebAgreementsClient) doWebHTTP(ctx context.Context, method, requestURL string, payload any, headers http.Header, service string) ([]byte, error) {
	body, resp, err := c.doWebHTTPRaw(ctx, method, requestURL, payload, headers, service)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("%s web session rejected (HTTP %d); refresh the cached Apple web session", service, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s request failed (HTTP %d)", service, resp.StatusCode)
	}
	return body, nil
}

func (c *appleWebAgreementsClient) doWebHTTPRaw(ctx context.Context, method, requestURL string, payload any, headers http.Header, service string) ([]byte, *http.Response, error) {
	var bodyReader io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, nil, fmt.Errorf("marshal %s request: %w", service, err)
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, requestURL, bodyReader)
	if err != nil {
		return nil, nil, fmt.Errorf("create %s request: %w", service, err)
	}
	for k, vals := range headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}

	httpClient := *c.client()
	prevRedirect := httpClient.CheckRedirect
	httpClient.CheckRedirect = func(redirect *http.Request, via []*http.Request) error {
		if !sameURLOrigin(req.URL, redirect.URL) {
			return fmt.Errorf("authentication redirected to %s instead of %s; refresh the cached Apple web session", redirect.URL.Host, service)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if prevRedirect != nil {
			return prevRedirect(redirect, via)
		}
		return nil
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("request to %s failed: %w", service, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp, fmt.Errorf("read %s response: %w", service, err)
	}
	return body, resp, nil
}

func sameURLOrigin(expected, actual *url.URL) bool {
	if expected == nil || actual == nil || expected.Scheme == "" || actual.Scheme == "" || expected.Hostname() == "" || actual.Hostname() == "" {
		return false
	}
	return strings.EqualFold(expected.Scheme, actual.Scheme) &&
		strings.EqualFold(expected.Hostname(), actual.Hostname()) &&
		effectiveURLPort(expected) == effectiveURLPort(actual)
}

func effectiveURLPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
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

func uniqueTrimmedStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

// checkAppleAgreementsPreflight runs a read-only check against a cached Apple
// web session before uploading to App Store Connect. It never accepts any
// agreement. Pending agreements fail preflight; an inactive Paid Applications
// Agreement warns when requirePaid is true.
func checkAppleAgreementsPreflight(ctx context.Context, client *appleWebAgreementsClient, requirePaid, strict bool) error {
	if client == nil {
		return nil
	}
	status, err := client.GetAgreementsStatus(ctx)
	if err != nil {
		if strict {
			return fmt.Errorf("App Store Connect agreements check failed: %w", err)
		}
		warn("skipping cached Apple web session agreement check: %v", err)
		return nil
	}
	if status.Pending {
		return formatPendingAgreementsError(status)
	}
	if requirePaid && status.PaidApplicationsChecked && !status.PaidApplicationsActive {
		warn("Paid Applications Agreement is not active (%s); the Account Holder must review and accept it and complete tax and banking forms in App Store Connect (Business > Agreements) before selling paid apps or in-app purchases", status.PaidApplicationsStatus)
	}
	return nil
}

func formatPendingAgreementsError(status *appleAgreementsStatus) error {
	var lines []string
	for _, ag := range status.Agreements {
		if !ag.Pending {
			continue
		}
		title := ag.Title
		if title == "" {
			title = "Apple Developer Program agreement"
		}
		desc := title
		if ag.Version != "" {
			desc += " v" + ag.Version
		}
		if ag.AgreementID != "" {
			desc += " [" + ag.AgreementID + "]"
		}
		if ag.DateAgreeBy != "" {
			desc += " (accept by " + ag.DateAgreeBy + ")"
		}
		lines = append(lines, desc)
	}
	for _, msg := range status.ContractMessages {
		text := strings.TrimSpace(msg.Subject)
		if body := strings.TrimSpace(msg.Message); body != "" {
			if text != "" {
				text += ": " + body
			} else {
				text = body
			}
		}
		if text != "" {
			lines = append(lines, text)
		}
	}
	var b strings.Builder
	b.WriteString("App Store Connect has a pending Apple agreement; the Account Holder must review and accept it in App Store Connect or Apple Developer Account (https://developer.apple.com/account)")
	if len(status.PendingAgreementIDs) > 0 {
		fmt.Fprintf(&b, " (or run 'nsgo publish agreements accept -id %s -confirm')", status.PendingAgreementIDs[0])
	}
	for _, l := range lines {
		b.WriteString("\n  ")
		b.WriteString(l)
	}
	return errors.New(b.String())
}

// loadOptionalAppleWebAgreementsClient returns a configured web client when a
// cached Apple web session exists (or was explicitly requested via sessionPath
// or NSGO_APPLE_WEB_SESSION). It returns (nil, false, nil) when no session is
// configured or cached, or when private Apple web-session endpoints are
// disabled and no explicit session path was requested.
func loadOptionalAppleWebAgreementsClient(sessionPath string) (*appleWebAgreementsClient, bool, error) {
	explicitRequested := strings.TrimSpace(sessionPath) != "" || strings.TrimSpace(os.Getenv(appleWebSessionEnv)) != ""
	if isAppleWebSessionDisabled() {
		if explicitRequested {
			return nil, true, newAppleWebDisabledError("Apple agreements preflight", appleWebDisableEnv+" is set")
		}
		return nil, false, nil
	}
	session, resolvedPath, explicit, err := loadCachedAppleWebSession(sessionPath)
	if err != nil {
		return nil, explicit, err
	}
	if session == nil {
		return nil, false, nil
	}
	client, err := newAppleWebAgreementsClient(session, resolvedPath)
	if err != nil {
		return nil, explicit, err
	}
	return client, explicit, nil
}

// loadRequiredAppleWebAgreementsClient loads a cached Apple web session for
// explicit `nsgo publish agreements` commands, returning an actionable error if
// private web endpoints are disabled or no cached session is present.
func loadRequiredAppleWebAgreementsClient(sessionPath string) (*appleWebAgreementsClient, error) {
	if isAppleWebSessionDisabled() {
		return nil, newAppleWebDisabledError("publish agreements", appleWebDisableEnv+" is set")
	}
	session, resolvedPath, _, err := loadCachedAppleWebSession(sessionPath)
	if err != nil {
		return nil, err
	}
	if session == nil {
		defaultPath, _ := defaultAppleWebSessionPath()
		return nil, fmt.Errorf("no cached Apple web session found; set %s or place a cached session at %s", appleWebSessionEnv, defaultPath)
	}
	return newAppleWebAgreementsClient(session, resolvedPath)
}

type repeatableStringFlag []string

func (f *repeatableStringFlag) String() string { return strings.Join(*f, ",") }
func (f *repeatableStringFlag) Set(v string) error {
	*f = append(*f, v)
	return nil
}

// publishAgreements implements `nsgo publish agreements [status|download|accept]`.
func publishAgreements(ctx context.Context, args []string) error {
	sub := "status"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "status", "download", "accept":
			sub = args[0]
			rest = args[1:]
		default:
			if info, err := os.Stat(args[0]); err != nil || !info.IsDir() {
				sub = args[0]
			}
		}
	}
	switch sub {
	case "status":
		return publishAgreementsStatus(ctx, rest, os.Stdout, nil)
	case "download":
		return publishAgreementsDownload(ctx, rest, os.Stdout, nil)
	case "accept":
		return publishAgreementsAccept(ctx, rest, os.Stdout, nil)
	default:
		return fmt.Errorf("publish agreements: unknown subcommand %q (use status, download, or accept)", sub)
	}
}

func publishAgreementsStatus(ctx context.Context, args []string, out io.Writer, client *appleWebAgreementsClient) error {
	fs := flag.NewFlagSet("publish agreements status", flag.ExitOnError)
	team := fs.String("team", "", "Developer Portal team `ID` or exact team name")
	sessionPath := fs.String("session", "", "path to cached Apple web session JSON `file` (default: NSGO_APPLE_WEB_SESSION or user cache)")
	paid := fs.Bool("paid", false, "warn when the Paid Applications Agreement is not active")
	if err := parseCommand(fs, args, 1); err != nil {
		return err
	}
	dir := fs.Arg(0)
	if dir == "" {
		dir = "."
	}
	requirePaid := *paid
	if !requirePaid {
		if p, err := load(dir); err == nil && p.Apple.Purchases {
			requirePaid = true
		}
	}

	if client == nil {
		var err error
		client, err = loadRequiredAppleWebAgreementsClient(*sessionPath)
		if err != nil {
			return err
		}
	}
	if *team != "" {
		client.setTeamSelector(*team)
	}
	status, err := client.GetAgreementsStatus(ctx)
	if err != nil {
		return err
	}
	if client.sessionPath != "" {
		_ = saveAppleWebSession(client.sessionPath, client.session)
	}
	writeAppleAgreementsStatus(out, status, requirePaid)
	return nil
}

func writeAppleAgreementsStatus(w io.Writer, status *appleAgreementsStatus, requirePaid bool) {
	state := "up to date"
	if status.Pending {
		state = "pending"
	}
	fmt.Fprintf(w, "Apple Developer agreements (%s): %s\n", status.TeamID, state)
	for _, msg := range status.ContractMessages {
		if msg.Subject != "" && msg.Message != "" {
			fmt.Fprintf(w, "alert: %s: %s\n", msg.Subject, msg.Message)
		} else if msg.Subject != "" {
			fmt.Fprintf(w, "alert: %s\n", msg.Subject)
		} else if msg.Message != "" {
			fmt.Fprintf(w, "alert: %s\n", msg.Message)
		}
	}
	for _, ag := range status.Agreements {
		agState := "accepted"
		if ag.Pending {
			agState = "PENDING"
		}
		line := fmt.Sprintf("  %s  %s", agState, ag.Title)
		if ag.Version != "" {
			line += " v" + ag.Version
		}
		if ag.AgreementID != "" {
			line += " (" + ag.AgreementID + ")"
		}
		if ag.Pending && ag.DateAgreeBy != "" {
			line += "  accept by " + ag.DateAgreeBy
		}
		fmt.Fprintln(w, line)
	}
	if status.PaidApplicationsChecked {
		if status.PaidApplicationsActive {
			fmt.Fprintf(w, "Paid Applications Agreement: active (%s)\n", status.PaidApplicationsStatus)
		} else {
			fmt.Fprintf(w, "Paid Applications Agreement: not active (%s)\n", status.PaidApplicationsStatus)
			if requirePaid {
				fmt.Fprintln(w, "warning: app uses in-app purchases or paid distribution; the Account Holder must accept the Paid Applications Agreement and complete tax and banking forms in App Store Connect (Business > Agreements)")
			}
		}
	}
	for _, wmsg := range status.Warnings {
		fmt.Fprintf(w, "warning: %s\n", wmsg)
	}
	if status.Pending {
		if len(status.PendingAgreementIDs) > 0 {
			fmt.Fprintf(w, "action: Account Holder must review and accept pending agreement(s) in App Store Connect / Apple Developer Account, or run:\n  nsgo publish agreements download -id %s -out agreement.pdf\n  nsgo publish agreements accept -id %s -confirm\n", status.PendingAgreementIDs[0], status.PendingAgreementIDs[0])
		} else {
			fmt.Fprintln(w, "action: Account Holder must review and accept pending agreement(s) in App Store Connect or Apple Developer Account (https://developer.apple.com/account)")
		}
	}
}

func publishAgreementsDownload(ctx context.Context, args []string, out io.Writer, client *appleWebAgreementsClient) error {
	fs := flag.NewFlagSet("publish agreements download", flag.ExitOnError)
	agreementID := fs.String("id", "", "Developer Portal agreement `ID` to download (from nsgo publish agreements status)")
	outPath := fs.String("out", "", "destination file `path` for the downloaded agreement")
	overwrite := fs.Bool("overwrite", false, "replace an existing file at -out")
	team := fs.String("team", "", "Developer Portal team `ID` or exact team name")
	sessionPath := fs.String("session", "", "path to cached Apple web session JSON `file`")
	if err := parseCommand(fs, args, 0); err != nil {
		return err
	}
	id := strings.TrimSpace(*agreementID)
	if id == "" {
		return errors.New("publish agreements download: -id is required")
	}
	if strings.TrimSpace(*outPath) == "" {
		return errors.New("publish agreements download: -out is required")
	}
	if err := validateDownloadOutputPath(*outPath, *overwrite); err != nil {
		return fmt.Errorf("publish agreements download: %w", err)
	}
	if client == nil {
		var err error
		client, err = loadRequiredAppleWebAgreementsClient(*sessionPath)
		if err != nil {
			return err
		}
	}
	if *team != "" {
		client.setTeamSelector(*team)
	}
	dl, err := client.DownloadAgreement(ctx, id)
	if err != nil {
		return err
	}
	if client.sessionPath != "" {
		_ = saveAppleWebSession(client.sessionPath, client.session)
	}
	if err := writeAtomicPrivateFile(*outPath, dl.Body, *overwrite); err != nil {
		return fmt.Errorf("publish agreements download: save %s: %w", *outPath, err)
	}
	fmt.Fprintf(out, "saved agreement %s (%s v%s, %d bytes) to %s\n", dl.AgreementID, dl.Title, dl.Version, len(dl.Body), *outPath)
	return nil
}

func publishAgreementsAccept(ctx context.Context, args []string, out io.Writer, client *appleWebAgreementsClient) error {
	fs := flag.NewFlagSet("publish agreements accept", flag.ExitOnError)
	var ids repeatableStringFlag
	fs.Var(&ids, "id", "Developer Portal agreement `ID` to accept (repeatable)")
	confirm := fs.Bool("confirm", false, "confirm accepting the agreements on behalf of the Account Holder")
	team := fs.String("team", "", "Developer Portal team `ID` or exact team name")
	sessionPath := fs.String("session", "", "path to cached Apple web session JSON `file`")
	if err := parseCommand(fs, args, 0); err != nil {
		return err
	}
	resolvedIDs := uniqueTrimmedStrings(ids)
	if len(resolvedIDs) == 0 {
		return errors.New("publish agreements accept: at least one -id is required")
	}
	if !*confirm {
		return errors.New("publish agreements accept: accepting an Apple Developer Program agreement is a legal action for the Account Holder; pass -confirm to proceed")
	}
	if client == nil {
		var err error
		client, err = loadRequiredAppleWebAgreementsClient(*sessionPath)
		if err != nil {
			return err
		}
	}
	if *team != "" {
		client.setTeamSelector(*team)
	}
	accepted, err := client.AcceptAgreements(ctx, resolvedIDs)
	if client.sessionPath != "" {
		_ = saveAppleWebSession(client.sessionPath, client.session)
	}
	if err != nil {
		return err
	}
	history, err := client.GetAgreementHistory(ctx)
	if err != nil {
		return fmt.Errorf("publish agreements accept: acceptance succeeded but re-reading agreement history failed; run 'nsgo publish agreements status' to confirm: %w", err)
	}
	verified, err := verifyAcceptedAgreements(accepted.TeamID, resolvedIDs, history)
	if err != nil {
		return fmt.Errorf("publish agreements accept: %w", err)
	}
	fmt.Fprintf(out, "accepted and verified agreement(s) %s for team %s\n", strings.Join(verified.AgreementIDs, ", "), verified.TeamID)
	return nil
}

func validateDownloadOutputPath(outPath string, overwrite bool) error {
	if os.IsPathSeparator(outPath[len(outPath)-1]) {
		return fmt.Errorf("%q ends with a path separator", outPath)
	}
	base := filepath.Base(outPath)
	if base == "." || base == ".." || base == string(filepath.Separator) {
		return fmt.Errorf("%q has no file name", outPath)
	}
	dir := filepath.Dir(outPath)
	dirInfo, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !dirInfo.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	info, err := os.Lstat(outPath)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symbolic link", outPath)
		}
		if info.IsDir() {
			return fmt.Errorf("%s is a directory", outPath)
		}
		if !overwrite {
			return fmt.Errorf("%s already exists; pass -overwrite to replace it", outPath)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func writeAtomicPrivateFile(dst string, data []byte, overwrite bool) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if !overwrite {
		if _, err := os.Lstat(dst); err == nil {
			return fmt.Errorf("%s already exists; pass -overwrite to replace it", dst)
		}
	}
	tmp, err := os.CreateTemp(dir, ".nsgo-agreement-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}
