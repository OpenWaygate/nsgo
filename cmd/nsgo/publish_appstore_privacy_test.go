package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeApplePrivacyServer struct {
	t *testing.T

	mu             sync.Mutex
	server         *httptest.Server
	sessionCookie  string
	appID          string
	bundleID       string
	publishStateID string
	published      bool
	nextUsageSeq   int
	usages         map[string]appDataUsage // id -> usage
	pageSize       int

	deletedCategories map[string]bool
	mutatingCalls     []string // e.g. "POST /iris/v1/appDataUsages"
}

func newFakeApplePrivacyServer(t *testing.T, bundleID, appID string) *fakeApplePrivacyServer {
	t.Helper()
	f := &fakeApplePrivacyServer{
		t:                 t,
		sessionCookie:     "myacinfo-privacy-valid",
		appID:             appID,
		bundleID:          bundleID,
		publishStateID:    "pub-state-" + appID,
		usages:            make(map[string]appDataUsage),
		deletedCategories: make(map[string]bool),
	}
	f.server = httptest.NewTLSServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeApplePrivacyServer) clientOptions() appleWebClientOptions {
	zero := time.Duration(0)
	return appleWebClientOptions{
		endpoints: appleWebEndpoints{
			authURL:            f.server.URL + "/appleauth/auth",
			appStoreURL:        f.server.URL,
			developerPortalURL: f.server.URL,
		},
		transport:          f.server.Client().Transport,
		minRequestInterval: &zero,
	}
}

func (f *fakeApplePrivacyServer) seedCachedSession(t *testing.T, cacheDir, email string) {
	t.Helper()
	t.Setenv(appleWebAuthSessionDirEnv, cacheDir)
	t.Setenv(appleWebIDEnv, "")
	jar, err := newAppleWebCookieJar()
	if err != nil {
		t.Fatal(err)
	}
	u := f.server.URL + "/"
	jar.hydrate(map[string][]applePersistedCookie{
		u: {
			{
				Origin: f.server.URL,
				Name:   "myacinfo",
				Value:  f.sessionCookie,
				Path:   "/",
				Secure: true,
			},
		},
	})
	sess := &appleWebAuthSession{
		Client:           newAppleWebHTTPClient(jar, f.clientOptions()),
		Endpoints:        f.clientOptions().endpoints,
		UserEmail:        email,
		ProviderID:       101,
		PublicProviderID: "TEAM101AAA",
		ProviderName:     "Example Team",
	}
	if err := saveAppleWebAuthSession(t.Context(), sess); err != nil {
		t.Fatalf("saveAppleWebAuthSession: %v", err)
	}
}

func (f *fakeApplePrivacyServer) addRemoteUsage(id, category, purpose, protection string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.usages[id] = appDataUsage{
		ID:             id,
		Category:       category,
		Purpose:        purpose,
		DataProtection: protection,
	}
}

func (f *fakeApplePrivacyServer) resetWriteCounts() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mutatingCalls = nil
}

func (f *fakeApplePrivacyServer) writeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.mutatingCalls)
}

func (f *fakeApplePrivacyServer) snapshotTuples() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.usages))
	for _, u := range f.usages {
		out = append(out, appPrivacyTuple{
			Category:       u.Category,
			Purpose:        u.Purpose,
			DataProtection: u.DataProtection,
		}.key())
	}
	slices.Sort(out)
	return out
}

func encodeUsageResource(u appDataUsage) map[string]any {
	rels := map[string]any{
		"dataProtection": map[string]any{
			"data": map[string]string{"type": "appDataUsageDataProtections", "id": u.DataProtection},
		},
	}
	if u.Category != "" {
		rels["category"] = map[string]any{
			"data": map[string]string{"type": "appDataUsageCategories", "id": u.Category},
		}
	}
	if u.Purpose != "" {
		rels["purpose"] = map[string]any{
			"data": map[string]string{"type": "appDataUsagePurposes", "id": u.Purpose},
		}
	}
	return map[string]any{
		"type":          "appDataUsages",
		"id":            u.ID,
		"relationships": rels,
	}
}

func (f *fakeApplePrivacyServer) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	c, err := r.Cookie("myacinfo")
	if err != nil || c.Value != f.sessionCookie {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"errors":[{"code":"UNAUTHORIZED"}]}`))
		return
	}

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		f.mutatingCalls = append(f.mutatingCalls, r.Method+" "+r.URL.Path)
	}

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/olympus/v1/session":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"provider": map[string]any{"providerId": 101, "publicProviderId": "TEAM101AAA", "name": "Example Team"},
			"user":     map[string]string{"emailAddress": "dev@example.com"},
		})

	case r.Method == http.MethodGet && r.URL.Path == "/iris/v1/apps":
		if r.URL.Query().Get("filter[bundleId]") == f.bundleID {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"type": "apps", "id": f.appID, "attributes": map[string]any{"bundleId": f.bundleID}},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})

	case r.Method == http.MethodGet && r.URL.Path == "/iris/v1/appDataUsageCategories":
		data := make([]map[string]any, 0, len(validAppPrivacyCategories))
		for id := range validAppPrivacyCategories {
			data = append(data, map[string]any{
				"type":       "appDataUsageCategories",
				"id":         id,
				"attributes": map[string]any{"deleted": f.deletedCategories[id]},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})

	case r.Method == http.MethodGet && r.URL.Path == "/iris/v1/appDataUsagePurposes":
		data := make([]map[string]any, 0, len(validAppPrivacyPurposes))
		for id := range validAppPrivacyPurposes {
			data = append(data, map[string]any{
				"type":       "appDataUsagePurposes",
				"id":         id,
				"attributes": map[string]any{"deleted": false},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})

	case r.Method == http.MethodGet && r.URL.Path == "/iris/v1/appDataUsageDataProtections":
		data := make([]map[string]any, 0, len(validAppPrivacyDataProtections))
		for id := range validAppPrivacyDataProtections {
			data = append(data, map[string]any{
				"type":       "appDataUsageDataProtections",
				"id":         id,
				"attributes": map[string]any{"deleted": false},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})

	case r.Method == http.MethodGet && r.URL.Path == "/iris/v1/apps/"+f.appID+"/dataUsages":
		ids := make([]string, 0, len(f.usages))
		for id := range f.usages {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		start := 0
		if p := r.URL.Query().Get("page"); p == "2" && f.pageSize > 0 && f.pageSize < len(ids) {
			start = f.pageSize
		}
		end := len(ids)
		links := map[string]any{}
		if f.pageSize > 0 && start == 0 && len(ids) > f.pageSize {
			end = f.pageSize
			links["next"] = f.server.URL + "/iris/v1/apps/" + f.appID + "/dataUsages?page=2"
		}
		data := make([]map[string]any, 0, end-start)
		for _, id := range ids[start:end] {
			data = append(data, encodeUsageResource(f.usages[id]))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "links": links})

	case r.Method == http.MethodPost && r.URL.Path == "/iris/v1/appDataUsages":
		var payload struct {
			Data struct {
				Relationships struct {
					Category       *struct{ Data struct{ ID string } } `json:"category"`
					Purpose        *struct{ Data struct{ ID string } } `json:"purpose"`
					DataProtection *struct{ Data struct{ ID string } } `json:"dataProtection"`
				} `json:"relationships"`
			} `json:"data"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		u := appDataUsage{}
		if payload.Data.Relationships.Category != nil {
			u.Category = payload.Data.Relationships.Category.Data.ID
		}
		if payload.Data.Relationships.Purpose != nil {
			u.Purpose = payload.Data.Relationships.Purpose.Data.ID
		}
		if payload.Data.Relationships.DataProtection != nil {
			u.DataProtection = payload.Data.Relationships.DataProtection.Data.ID
		}
		// Enforce Apple's mutual exclusivity between DATA_NOT_COLLECTED and collected usages.
		for _, existing := range f.usages {
			if (u.DataProtection == privacyProtectionNotCollected && existing.DataProtection != privacyProtectionNotCollected) ||
				(u.DataProtection != privacyProtectionNotCollected && existing.DataProtection == privacyProtectionNotCollected) {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"errors":[{"code":"CONFLICT","detail":"DATA_NOT_COLLECTED cannot coexist with collected usages"}]}`))
				return
			}
		}
		f.nextUsageSeq++
		u.ID = fmt.Sprintf("usage-%d", f.nextUsageSeq)
		f.usages[u.ID] = u
		f.published = false
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": encodeUsageResource(u)})

	case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/iris/v1/appDataUsages/"):
		id := strings.TrimPrefix(r.URL.Path, "/iris/v1/appDataUsages/")
		if _, ok := f.usages[id]; !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var payload struct {
			Data struct {
				Relationships struct {
					Category       *struct{ Data struct{ ID string } } `json:"category"`
					Purpose        *struct{ Data struct{ ID string } } `json:"purpose"`
					DataProtection *struct{ Data struct{ ID string } } `json:"dataProtection"`
				} `json:"relationships"`
			} `json:"data"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		u := appDataUsage{ID: id}
		if payload.Data.Relationships.Category != nil {
			u.Category = payload.Data.Relationships.Category.Data.ID
		}
		if payload.Data.Relationships.Purpose != nil {
			u.Purpose = payload.Data.Relationships.Purpose.Data.ID
		}
		if payload.Data.Relationships.DataProtection != nil {
			u.DataProtection = payload.Data.Relationships.DataProtection.Data.ID
		}
		f.usages[id] = u
		f.published = false
		_ = json.NewEncoder(w).Encode(map[string]any{"data": encodeUsageResource(u)})

	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/iris/v1/appDataUsages/"):
		id := strings.TrimPrefix(r.URL.Path, "/iris/v1/appDataUsages/")
		if _, ok := f.usages[id]; !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		delete(f.usages, id)
		f.published = false
		w.WriteHeader(http.StatusNoContent)

	case r.Method == http.MethodGet && r.URL.Path == "/iris/v1/apps/"+f.appID+"/dataUsagePublishState":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"type":       "appDataUsagesPublishState",
				"id":         f.publishStateID,
				"attributes": map[string]any{"published": f.published},
			},
		})

	case r.Method == http.MethodPatch && r.URL.Path == "/iris/v1/appDataUsagesPublishState/"+f.publishStateID:
		var payload struct {
			Data struct {
				Attributes struct {
					Published bool `json:"published"`
				} `json:"attributes"`
			} `json:"data"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.published = payload.Data.Attributes.Published
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"type":       "appDataUsagesPublishState",
				"id":         f.publishStateID,
				"attributes": map[string]any{"published": f.published},
			},
		})

	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestLoadAppPrivacyDetailsValidation(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantErr string
		wantLen int
	}{
		{
			name:    "valid data not collected",
			content: `[{"data_protections":["DATA_NOT_COLLECTED"]}]`,
			wantLen: 1,
		},
		{
			name: "valid collected with tracking canonicalization",
			content: `[
				{
					"category": "OTHER_USER_CONTENT",
					"purposes": ["APP_FUNCTIONALITY", "ANALYTICS"],
					"data_protections": ["DATA_NOT_LINKED_TO_YOU"]
				},
				{
					"category": "DEVICE_ID",
					"purposes": ["THIRD_PARTY_ADVERTISING"],
					"data_protections": ["DATA_LINKED_TO_YOU", "DATA_USED_TO_TRACK_YOU"]
				}
			]`,
			wantLen: 4, // 2 for OTHER_USER_CONTENT + 1 linked + 1 category-wide tracking
		},
		{
			name:    "empty array",
			content: `[]`,
			wantErr: "at least one entry",
		},
		{
			name:    "unknown JSON field",
			content: `[{"category":"NAME","purposes":["APP_FUNCTIONALITY"],"data_protections":["DATA_LINKED_TO_YOU"],"extra":true}]`,
			wantErr: "unknown field",
		},
		{
			name:    "unknown category",
			content: `[{"category":"FAVORITE_COLOR","purposes":["APP_FUNCTIONALITY"],"data_protections":["DATA_NOT_LINKED_TO_YOU"]}]`,
			wantErr: `unknown category "FAVORITE_COLOR"`,
		},
		{
			name:    "unknown purpose",
			content: `[{"category":"NAME","purposes":["MAGIC"],"data_protections":["DATA_NOT_LINKED_TO_YOU"]}]`,
			wantErr: `unknown purpose "MAGIC"`,
		},
		{
			name:    "unknown data protection",
			content: `[{"category":"NAME","purposes":["APP_FUNCTIONALITY"],"data_protections":["SECRET"]}]`,
			wantErr: `unknown data_protection "SECRET"`,
		},
		{
			name:    "DATA_NOT_COLLECTED mixed with category",
			content: `[{"category":"NAME","data_protections":["DATA_NOT_COLLECTED"]}]`,
			wantErr: "must not set category",
		},
		{
			name:    "DATA_NOT_COLLECTED mixed with collected entry",
			content: `[{"data_protections":["DATA_NOT_COLLECTED"]},{"category":"NAME","purposes":["APP_FUNCTIONALITY"],"data_protections":["DATA_LINKED_TO_YOU"]}]`,
			wantErr: "cannot be combined with DATA_NOT_COLLECTED",
		},
		{
			name:    "linked and not linked mutually exclusive",
			content: `[{"category":"NAME","purposes":["APP_FUNCTIONALITY"],"data_protections":["DATA_LINKED_TO_YOU","DATA_NOT_LINKED_TO_YOU"]}]`,
			wantErr: "mutually exclusive",
		},
		{
			name:    "missing purposes for collected data",
			content: `[{"category":"NAME","data_protections":["DATA_LINKED_TO_YOU"]}]`,
			wantErr: "purposes is required",
		},
		{
			name:    "trailing JSON data",
			content: `[{"data_protections":["DATA_NOT_COLLECTED"]}] {}`,
			wantErr: "trailing data",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), appPrivacyDetailsFileName)
			if err := os.WriteFile(path, []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			decl, err := loadAppPrivacyDetails(path)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got (%v, %v), want error containing %q", decl, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(decl.Tuples) != tc.wantLen {
				t.Fatalf("got %d tuples, want %d: %+v", len(decl.Tuples), tc.wantLen, decl.Tuples)
			}
		})
	}
}

func TestAppPrivacyPublishApplyIdempotentAndDryRun(t *testing.T) {
	appDir := writeValidTwoLanguageListings(t, t.TempDir())
	privacyJSON := `[
  {
    "category": "OTHER_USER_CONTENT",
    "purposes": ["APP_FUNCTIONALITY"],
    "data_protections": ["DATA_NOT_LINKED_TO_YOU"]
  },
  {
    "category": "CRASH_DATA",
    "purposes": ["ANALYTICS"],
    "data_protections": ["DATA_LINKED_TO_YOU"]
  }
]`
	if err := os.WriteFile(filepath.Join(appDir, "store", appPrivacyDetailsFileName), []byte(privacyJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	fake := newFakeApplePrivacyServer(t, "dev.example.orbit", "app-2606")
	fake.pageSize = 1 // exercise multi-page pagination
	// Seed remote state with:
	// - CRASH_DATA / ANALYTICS as DATA_NOT_LINKED_TO_YOU (should be paired into an in-place PATCH update)
	// - EMAIL_ADDRESS / MARKETING-ish APP_FUNCTIONALITY (should be deleted)
	fake.addRemoteUsage("old-1", "CRASH_DATA", "ANALYTICS", privacyProtectionNotLinked)
	fake.addRemoteUsage("old-2", "EMAIL_ADDRESS", "APP_FUNCTIONALITY", privacyProtectionLinked)

	cacheDir := t.TempDir()
	fake.seedCachedSession(t, cacheDir, "dev@example.com")

	// 1. Dry run prints planned additions, updates and deletions without changing anything.
	dryOut := captureStderr(t, func() {
		if err := publishWithContext(t.Context(), publishOptions{
			appPrivacy:      true,
			dryRun:          true,
			appleWebOptions: fake.clientOptions(),
		}, appDir); err != nil {
			t.Fatalf("dry-run failed: %v", err)
		}
	})
	if fake.writeCount() != 0 {
		t.Fatalf("dry-run sent %d mutating requests: %v", fake.writeCount(), fake.mutatingCalls)
	}
	for _, want := range []string{
		"+ OTHER_USER_CONTENT / APP_FUNCTIONALITY (DATA_NOT_LINKED_TO_YOU)",
		"~ CRASH_DATA / ANALYTICS (DATA_NOT_LINKED_TO_YOU -> DATA_LINKED_TO_YOU)",
		"- EMAIL_ADDRESS / APP_FUNCTIONALITY (DATA_LINKED_TO_YOU)",
		"publish: yes",
	} {
		if !strings.Contains(dryOut, want) {
			t.Errorf("dry-run output missing %q\nfull output:\n%s", want, dryOut)
		}
	}

	// 2. First apply run converges live state and publishes it.
	if err := publishWithContext(t.Context(), publishOptions{
		appPrivacy:      true,
		appleWebOptions: fake.clientOptions(),
	}, appDir); err != nil {
		t.Fatalf("first apply failed: %v", err)
	}
	if !fake.published {
		t.Fatal("expected live App Privacy declaration to be published")
	}
	wantTuples := []string{
		"CRASH_DATA|ANALYTICS|DATA_LINKED_TO_YOU",
		"OTHER_USER_CONTENT|APP_FUNCTIONALITY|DATA_NOT_LINKED_TO_YOU",
	}
	gotTuples := fake.snapshotTuples()
	if strings.Join(gotTuples, ",") != strings.Join(wantTuples, ",") {
		t.Fatalf("live tuples = %v, want %v", gotTuples, wantTuples)
	}

	// 3. Second apply run is a complete no-op (zero mutating HTTP calls).
	fake.resetWriteCounts()
	if err := publishWithContext(t.Context(), publishOptions{
		appPrivacy:      true,
		appleWebOptions: fake.clientOptions(),
	}, appDir); err != nil {
		t.Fatalf("second apply failed: %v", err)
	}
	if fake.writeCount() != 0 {
		t.Fatalf("second run sent %d mutating calls, want 0: %v", fake.writeCount(), fake.mutatingCalls)
	}
}

func TestAppPrivacyTransitionFromDataNotCollected(t *testing.T) {
	appDir := writeValidTwoLanguageListings(t, t.TempDir())
	if err := os.WriteFile(filepath.Join(appDir, "store", appPrivacyDetailsFileName), []byte(`[
		{"category":"OTHER_USER_CONTENT","purposes":["APP_FUNCTIONALITY"],"data_protections":["DATA_NOT_LINKED_TO_YOU"]}
	]`), 0o644); err != nil {
		t.Fatal(err)
	}

	fake := newFakeApplePrivacyServer(t, "dev.example.orbit", "app-2606")
	fake.addRemoteUsage("none-1", "", "", privacyProtectionNotCollected)
	fake.seedCachedSession(t, t.TempDir(), "dev@example.com")

	// Server rejects POST if DATA_NOT_COLLECTED still exists, proving prerequisite delete ran first.
	if err := publishWithContext(t.Context(), publishOptions{
		appPrivacy:      true,
		appleWebOptions: fake.clientOptions(),
	}, appDir); err != nil {
		t.Fatalf("transition from DATA_NOT_COLLECTED failed: %v", err)
	}
	if !fake.published {
		t.Fatal("expected published=true after transition")
	}
	got := fake.snapshotTuples()
	if len(got) != 1 || got[0] != "OTHER_USER_CONTENT|APP_FUNCTIONALITY|DATA_NOT_LINKED_TO_YOU" {
		t.Fatalf("live tuples = %v", got)
	}
}

func TestAppPrivacyMissingSessionLeavesAPIKeyUploadsUnaffected(t *testing.T) {
	appDir := writeValidTwoLanguageListings(t, t.TempDir())
	if err := os.WriteFile(filepath.Join(appDir, "store", appPrivacyDetailsFileName), []byte(`[
		{"data_protections":["DATA_NOT_COLLECTED"]}
	]`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Empty session cache -> no cached Apple web session.
	t.Setenv(appleWebAuthSessionDirEnv, t.TempDir())
	t.Setenv(appleWebIDEnv, "")

	// Fake public App Store Connect API v1 server to verify API-key uploads run and succeed.
	var ascRequests int
	var ascSrv *httptest.Server
	ascSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ascRequests++
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/upload/asset":
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/apps":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"type": "apps", "id": "app-1"}}})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/apps/app-1/appInfos":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"type": "appInfos", "id": "info-1", "attributes": map[string]any{"appStoreState": "PREPARE_FOR_SUBMISSION"}}}})
		case r.Method == http.MethodPatch && r.URL.Path == "/v1/appInfos/info-1":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/appInfos/info-1/appInfoLocalizations":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/appInfoLocalizations":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"type": "appInfoLocalizations", "id": "iloc-1"}})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/apps/app-1/appStoreVersions":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"type": "appStoreVersions", "id": "ver-1"}}})
		case r.Method == http.MethodPatch && r.URL.Path == "/v1/appStoreVersions/ver-1":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/appStoreVersions/ver-1/appStoreVersionLocalizations":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/appStoreVersionLocalizations":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"type": "appStoreVersionLocalizations", "id": "vloc-1"}})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/appScreenshotSets"):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/appScreenshotSets":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"type": "appScreenshotSets", "id": "sset-1"}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/appScreenshots":
			var req struct {
				Data struct {
					Attributes struct {
						FileSize int64 `json:"fileSize"`
					} `json:"attributes"`
				} `json:"data"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "ss-1", "attributes": map[string]any{
				"uploadOperations": []map[string]any{{"method": "PUT", "url": ascSrv.URL + "/upload/asset", "offset": 0, "length": req.Data.Attributes.FileSize}},
			}}})
		case r.Method == http.MethodPatch && r.URL.Path == "/v1/appScreenshots/ss-1":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/appPreviewSets"):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/appPreviewSets":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"type": "appPreviewSets", "id": "pset-1"}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/appPreviews":
			var req struct {
				Data struct {
					Attributes struct {
						FileSize int64 `json:"fileSize"`
					} `json:"attributes"`
				} `json:"data"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "pv-1", "attributes": map[string]any{
				"uploadOperations": []map[string]any{{"method": "PUT", "url": ascSrv.URL + "/upload/asset", "offset": 0, "length": req.Data.Attributes.FileSize}},
			}}})
		case r.Method == http.MethodPatch && r.URL.Path == "/v1/appPreviews/pv-1":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ascSrv.Close()

	// Without -app-privacy, API-key upload succeeds without needing a web session.
	if err := publishWithContext(t.Context(), publishOptions{
		store:          "appstore",
		appStoreClient: &appStoreClient{baseURL: ascSrv.URL, httpClient: ascSrv.Client()},
	}, appDir); err != nil {
		t.Fatalf("API-key upload without -app-privacy failed: %v", err)
	}
	if ascRequests == 0 {
		t.Fatal("expected API-key upload requests")
	}

	// With -app-privacy and no session, API-key upload still completes, then privacy fails with sign-in guidance.
	ascRequests = 0
	err := publishWithContext(t.Context(), publishOptions{
		store:          "appstore",
		appPrivacy:     true,
		appStoreClient: &appStoreClient{baseURL: ascSrv.URL, httpClient: ascSrv.Client()},
	}, appDir)
	if err == nil || !strings.Contains(err.Error(), "nsgo publish apple login") {
		t.Fatalf("got %v, want error explaining how to run nsgo publish apple login", err)
	}
	if ascRequests == 0 {
		t.Fatal("expected API-key upload to remain unaffected before opt-in privacy step failed")
	}
}

func TestAppPrivacyLiveCatalogRejectsDeletedToken(t *testing.T) {
	appDir := writeValidTwoLanguageListings(t, t.TempDir())
	if err := os.WriteFile(filepath.Join(appDir, "store", appPrivacyDetailsFileName), []byte(`[
		{"category":"OTHER_DATA","purposes":["APP_FUNCTIONALITY"],"data_protections":["DATA_NOT_LINKED_TO_YOU"]}
	]`), 0o644); err != nil {
		t.Fatal(err)
	}

	fake := newFakeApplePrivacyServer(t, "dev.example.orbit", "app-2606")
	fake.deletedCategories["OTHER_DATA"] = true
	fake.seedCachedSession(t, t.TempDir(), "dev@example.com")

	err := publishWithContext(t.Context(), publishOptions{
		appPrivacy:      true,
		appleWebOptions: fake.clientOptions(),
	}, appDir)
	if err == nil || !strings.Contains(err.Error(), "deleted in live Apple catalog") {
		t.Fatalf("got %v, want live catalog deleted-token error", err)
	}
	if fake.writeCount() != 0 {
		t.Fatalf("expected 0 writes when live catalog check fails, got %d", fake.writeCount())
	}
}

func TestAppPrivacyFlagGuardsAndDraftPublish(t *testing.T) {
	appDir := writeValidTwoLanguageListings(t, t.TempDir())

	t.Run("play store rejects -app-privacy", func(t *testing.T) {
		err := publishWithContext(t.Context(), publishOptions{
			store:      "play",
			appPrivacy: true,
		}, appDir)
		if err == nil || !strings.Contains(err.Error(), "-app-privacy requires App Store") {
			t.Fatalf("got %v, want -app-privacy requires App Store error", err)
		}
	})

	t.Run("-apple-id requires -app-privacy", func(t *testing.T) {
		err := publishWithContext(t.Context(), publishOptions{
			store:   "appstore",
			appleID: "dev@example.com",
		}, appDir)
		if err == nil || !strings.Contains(err.Error(), "require -app-privacy") {
			t.Fatalf("got %v, want require -app-privacy error", err)
		}
	})

	t.Run("invalid declaration fails before checking session", func(t *testing.T) {
		t.Setenv(appleWebAuthSessionDirEnv, t.TempDir())
		if err := os.WriteFile(filepath.Join(appDir, "store", appPrivacyDetailsFileName), []byte(`[{"category":"BOGUS","purposes":["ANALYTICS"],"data_protections":["DATA_LINKED_TO_YOU"]}]`), 0o644); err != nil {
			t.Fatal(err)
		}
		err := publishWithContext(t.Context(), publishOptions{appPrivacy: true}, appDir)
		if err == nil || !strings.Contains(err.Error(), `unknown category "BOGUS"`) {
			t.Fatalf("got %v, want unknown category error before session check", err)
		}
	})

	t.Run("matching unpublished draft publishes once then is idempotent", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(appDir, "store", appPrivacyDetailsFileName), []byte(`[{"data_protections":["DATA_NOT_COLLECTED"]}]`), 0o644); err != nil {
			t.Fatal(err)
		}
		fake := newFakeApplePrivacyServer(t, "dev.example.orbit", "app-2606")
		fake.addRemoteUsage("none-1", "", "", privacyProtectionNotCollected)
		fake.published = false
		fake.seedCachedSession(t, t.TempDir(), "dev@example.com")

		if err := publishWithContext(t.Context(), publishOptions{
			appPrivacy:      true,
			appleWebOptions: fake.clientOptions(),
		}, appDir); err != nil {
			t.Fatalf("publish draft failed: %v", err)
		}
		if !fake.published || fake.writeCount() != 1 {
			t.Fatalf("expected published=true with 1 PATCH write, got published=%v writes=%v", fake.published, fake.mutatingCalls)
		}

		fake.resetWriteCounts()
		if err := publishWithContext(t.Context(), publishOptions{
			appPrivacy:      true,
			appleWebOptions: fake.clientOptions(),
		}, appDir); err != nil {
			t.Fatalf("second run failed: %v", err)
		}
		if fake.writeCount() != 0 {
			t.Fatalf("second run sent writes: %v", fake.mutatingCalls)
		}
	})
}

func TestLoadAppPrivacyYAML(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, appPrivacyYAMLFileName)
	if err := os.WriteFile(yamlPath, []byte(`- category: OTHER_USER_CONTENT
  purposes: [APP_FUNCTIONALITY]
  data_protections: [DATA_NOT_LINKED_TO_YOU]
`), 0o644); err != nil {
		t.Fatal(err)
	}
	decl, err := loadAppPrivacyDetailsFromDir(dir)
	if err != nil {
		t.Fatalf("loadAppPrivacyDetailsFromDir(yaml) failed: %v", err)
	}
	if decl.Path != yamlPath {
		t.Fatalf("decl.Path = %q, want %q", decl.Path, yamlPath)
	}
	if len(decl.Tuples) != 1 {
		t.Fatalf("got %d tuples, want 1", len(decl.Tuples))
	}

	// Having both YAML and JSON files must fail cleanly.
	if err := os.WriteFile(filepath.Join(dir, appPrivacyDetailsFileName), []byte(`[{"data_protections":["DATA_NOT_COLLECTED"]}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadAppPrivacyDetailsFromDir(dir); err == nil || !strings.Contains(err.Error(), "keep one") {
		t.Fatalf("got %v, want conflict error when both YAML and JSON exist", err)
	}
}
