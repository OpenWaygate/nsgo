package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"debug/elf"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo/cmd/nsgo/apk"
	androidruntime "github.com/nsgo-dev/nsgo/internal/platform/android/runtime"
)

func TestPublishVitalsPlayReadAndGate(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"nsgo.yaml": "name: Example App\nid: " + testPlayApp + "\nversion: 1.2.3\nstore:\n  vitals:\n    crash_rate: 0.02\n    anr_rate: 0.01\n",
	})

	for _, tc := range []struct {
		name         string
		crashVal     string
		anrVal       string
		overrideFlag *float64
		wantBreach   bool
		wantMetric   string
	}{
		{"below thresholds", "0.012", "0.004", nil, false, ""},
		{"crash over yaml threshold", "0.035", "0.004", nil, true, "crash_rate"},
		{"anr over yaml threshold", "0.010", "0.015", nil, true, "anr_rate"},
		{"flag overrides yaml threshold", "0.035", "0.004", new(0.05), false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pub := mockPlay(t, []playExchange{
				{http.MethodPost, testPlayEdits, `{}`, `{"id":"edit1"}`, 0},
				{http.MethodGet, testPlayProd, "", `{"track":"production","releases":[{"versionCodes":["42"],"status":"inProgress","userFraction":0.25}]}`, 0},
				{http.MethodDelete, testPlayEdit, "", "", http.StatusNoContent},
			})

			var querySeen atomic.Int32
			repSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer test-reporting-token" {
					t.Errorf("missing reporting auth header on %s %s", r.Method, r.URL.Path)
				}
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v1beta1/apps/"+testPlayApp+"/crashRateMetricSet":
					io.WriteString(w, `{"freshnessInfo":{"freshnesses":[{"aggregationPeriod":"DAILY","latestEndTime":{"year":2026,"month":12,"day":7}}]}}`)
				case r.Method == http.MethodPost && r.URL.Path == "/v1beta1/apps/"+testPlayApp+"/crashRateMetricSet:query":
					querySeen.Add(1)
					var req playMetricSetQuery
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Errorf("decode crash query: %v", err)
					}
					if req.Filter != "versionCode = 42" {
						t.Errorf("crash query filter = %q, want %q", req.Filter, "versionCode = 42")
					}
					if req.TimelineSpec.EndTime.Day != 7 || req.TimelineSpec.StartTime.Month != 11 || req.TimelineSpec.StartTime.Day != 30 {
						t.Errorf("crash query timeline = %+v", req.TimelineSpec)
					}
					// Array-shaped metrics (Google's REST shape), two days so latestWorstReportingMetric picks Dec 7.
					fmt.Fprintf(w, `{"rows":[
						{"startTime":{"year":2026,"month":12,"day":6},"metrics":[{"metric":"crashRate","decimalValue":{"value":"0.001"}}]},
						{"startTime":{"year":2026,"month":12,"day":7},"metrics":[{"metric":"crashRate","decimalValue":{"value":%q}},{"metric":"userPerceivedCrashRate","decimalValue":{"value":"0.008"}},{"metric":"distinctUsers","decimalValue":{"value":"1200"}}]}
					]}`, tc.crashVal)
				case r.Method == http.MethodGet && r.URL.Path == "/v1beta1/apps/"+testPlayApp+"/anrRateMetricSet":
					io.WriteString(w, `{"freshnessInfo":{"freshnesses":[{"aggregationPeriod":"DAILY","latestEndTime":{"year":2026,"month":12,"day":7}}]}}`)
				case r.Method == http.MethodPost && r.URL.Path == "/v1beta1/apps/"+testPlayApp+"/anrRateMetricSet:query":
					querySeen.Add(1)
					// Map-shaped metrics to verify both shapes parse cleanly.
					fmt.Fprintf(w, `{"rows":[
						{"startTime":{"year":2026,"month":12,"day":7},"metrics":{"anrRate":{"decimalValue":{"value":%q}},"userPerceivedAnrRate":{"decimalValue":{"value":"0.002"}},"distinctUsers":{"decimalValue":{"value":"1200"}}}}
					]}`, tc.anrVal)
				case r.Method == http.MethodGet && r.URL.Path == "/v1beta1/apps/"+testPlayApp+"/errorIssues:search":
					io.WriteString(w, `{"errorIssues":[{"name":"apps/`+testPlayApp+`/errorIssues/99","type":"CRASH","cause":"SIGSEGV","location":"libnsgo.so!main.run","errorReportCount":"14","distinctUsers":"9"}]}`)
				default:
					t.Errorf("unexpected reporting request: %s %s", r.Method, r.URL.RequestURI())
					http.NotFound(w, r)
				}
			}))
			defer repSrv.Close()

			repClient := &googlePlayClient{
				baseURL:    repSrv.URL,
				httpClient: repSrv.Client(),
				tokenFunc:  func(context.Context) (string, error) { return "test-reporting-token", nil },
			}

			var stdout bytes.Buffer
			err := publishVitals(t.Context(), vitalsOptions{
				store:               "play",
				crashThreshold:      tc.overrideFlag,
				jsonOutput:          true,
				playClient:          pub,
				playReportingClient: repClient,
				stdout:              &stdout,
				now:                 func() time.Time { return time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC) },
			}, dir)

			if querySeen.Load() != 2 {
				t.Fatalf("reporting metric queries = %d, want 2", querySeen.Load())
			}

			var rep vitalsReport
			if decErr := json.Unmarshal(stdout.Bytes(), &rep); decErr != nil {
				t.Fatalf("decode JSON output: %v\nraw: %s", decErr, stdout.String())
			}
			if rep.Play == nil || rep.Play.VersionCode != 42 || len(rep.Play.ErrorClusters) != 1 {
				t.Fatalf("unexpected play report: %+v", rep.Play)
			}
			if !tc.wantBreach {
				if err != nil {
					t.Fatalf("publishVitals error = %v, want nil", err)
				}
				if rep.Breached {
					t.Fatalf("report.Breached = true, want false")
				}
				return
			}
			if ec, ok := errors.AsType[*exitCodeError](err); !ok || ec.code != publishExitThresholdBreached {
				t.Fatalf("error = %v, want exitCodeError(%d)", err, publishExitThresholdBreached)
			}
			if !rep.Breached || len(rep.Breaches) == 0 || rep.Breaches[0].Metric != tc.wantMetric {
				t.Fatalf("breaches = %+v, want metric %q", rep.Breaches, tc.wantMetric)
			}
		})
	}
}

func TestPublishVitalsPlayReportingFailureDoesNotPass(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"nsgo.yaml": "name: Example App\nid: " + testPlayApp + "\nversion: 1.2.3\n",
	})
	pub := mockPlay(t, []playExchange{
		{http.MethodPost, testPlayEdits, `{}`, `{"id":"edit1"}`, 0},
		{http.MethodGet, testPlayProd, "", `{"track":"production","releases":[{"versionCodes":["42"],"status":"completed"}]}`, 0},
		{http.MethodDelete, testPlayEdit, "", "", http.StatusNoContent},
	})
	repSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `{"error":{"status":"PERMISSION_DENIED","message":"reporting disabled"}}`)
	}))
	defer repSrv.Close()

	err := publishVitals(t.Context(), vitalsOptions{
		store:               "play",
		crashThreshold:      new(0.02),
		playClient:          pub,
		playReportingClient: &googlePlayClient{baseURL: repSrv.URL, httpClient: repSrv.Client()},
	}, dir)
	if err == nil || !strings.Contains(err.Error(), "PERMISSION_DENIED") {
		t.Fatalf("err = %v, want PERMISSION_DENIED", err)
	}
	if _, ok := errors.AsType[*exitCodeError](err); ok {
		t.Fatalf("API error must not masquerade as breach exit code: %v", err)
	}
}

func TestPublishVitalsPlayWatchOnlyHaltsWhenAsked(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"nsgo.yaml": "name: Example App\nid: " + testPlayApp + "\nversion: 1.2.3\n",
	})

	for _, tc := range []struct {
		name     string
		onBreach string
		wantHalt bool
	}{
		{"watch without on-breach never halts", "", false},
		{"watch with on-breach halt halts rollout", "halt", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const staged = `{"track":"production","releases":[{"versionCodes":["41"],"status":"completed"},{"versionCodes":["42"],"status":"inProgress","userFraction":0.2}]}`
			const halted = `{"track":"production","releases":[{"versionCodes":["41"],"status":"completed"},{"versionCodes":["42"],"status":"halted","userFraction":0.2}]}`

			steps := []playExchange{
				// Round 1 read-only track lookup (healthy).
				{http.MethodPost, testPlayEdits, `{}`, `{"id":"edit1"}`, 0},
				{http.MethodGet, testPlayProd, "", staged, 0},
				{http.MethodDelete, testPlayEdit, "", "", http.StatusNoContent},
				// Round 2 read-only track lookup (breached).
				{http.MethodPost, testPlayEdits, `{}`, `{"id":"edit1"}`, 0},
				{http.MethodGet, testPlayProd, "", staged, 0},
				{http.MethodDelete, testPlayEdit, "", "", http.StatusNoContent},
			}
			if tc.wantHalt {
				steps = append(steps,
					playExchange{http.MethodPost, testPlayEdits, `{}`, `{"id":"edit1"}`, 0},
					playExchange{http.MethodGet, testPlayProd, "", staged, 0},
					playExchange{http.MethodPut, testPlayProd, halted, `{}`, 0},
					playExchange{http.MethodPost, testPlayEdit + ":commit?changesNotSentForReview=true", "", `{"id":"edit1"}`, 0},
				)
			}
			pub := mockPlay(t, steps)

			var crashCalls atomic.Int32
			repSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/crashRateMetricSet"):
					io.WriteString(w, `{"freshnessInfo":{"freshnesses":[{"aggregationPeriod":"DAILY","latestEndTime":{"year":2026,"month":12,"day":7}}]}}`)
				case strings.HasSuffix(r.URL.Path, "/crashRateMetricSet:query"):
					n := crashCalls.Add(1)
					rate := "0.005"
					if n >= 2 {
						rate = "0.050"
					}
					fmt.Fprintf(w, `{"rows":[{"startTime":{"year":2026,"month":12,"day":7},"metrics":[{"metric":"crashRate","decimalValue":{"value":%q}}]}]}`, rate)
				case strings.HasSuffix(r.URL.Path, "/anrRateMetricSet"):
					io.WriteString(w, `{"freshnessInfo":{"freshnesses":[{"aggregationPeriod":"DAILY","latestEndTime":{"year":2026,"month":12,"day":7}}]}}`)
				case strings.HasSuffix(r.URL.Path, "/anrRateMetricSet:query"):
					io.WriteString(w, `{"rows":[{"startTime":{"year":2026,"month":12,"day":7},"metrics":[{"metric":"anrRate","decimalValue":{"value":"0.001"}}]}]}`)
				case strings.HasSuffix(r.URL.Path, "/errorIssues:search"):
					io.WriteString(w, `{"errorIssues":[]}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer repSrv.Close()

			var sleeps int
			var stdout bytes.Buffer
			err := publishVitals(t.Context(), vitalsOptions{
				store:                   "play",
				crashThreshold:          new(0.02),
				watch:                   true,
				interval:                time.Minute,
				maxRounds:               2,
				onBreach:                tc.onBreach,
				changesNotSentForReview: true,
				jsonOutput:              true,
				playClient:              pub,
				playReportingClient:     &googlePlayClient{baseURL: repSrv.URL, httpClient: repSrv.Client()},
				stdout:                  &stdout,
				sleep: func(context.Context, time.Duration) error {
					sleeps++
					return nil
				},
			}, dir)

			var ec *exitCodeError
			if !errors.As(err, &ec) || ec.code != publishExitThresholdBreached {
				t.Fatalf("watch error = %v, want exitCodeError(%d)", err, publishExitThresholdBreached)
			}
			if sleeps != 1 {
				t.Errorf("sleeps = %d, want 1", sleeps)
			}
			lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
			if len(lines) != 2 {
				t.Fatalf("watch emitted %d JSON rounds, want 2:\n%s", len(lines), stdout.String())
			}
			var last vitalsReport
			if err := json.Unmarshal([]byte(lines[1]), &last); err != nil {
				t.Fatalf("decode round 2 JSON: %v", err)
			}
			if tc.wantHalt {
				if len(last.Actions) != 1 || last.Actions[0].Action != "halt" || !last.Actions[0].Applied {
					t.Fatalf("round 2 actions = %+v, want applied halt", last.Actions)
				}
			} else if len(last.Actions) != 0 {
				t.Fatalf("unexpected actions without -on-breach: %+v", last.Actions)
			}
		})
	}
}

func TestPublishVitalsAppStoreReadGateAndWatchPause(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"nsgo.yaml": "name: Example App\nid: dev.example.apple\nversion: 2.0.0\n",
	})

	for _, tc := range []struct {
		name           string
		watch          bool
		onBreach       string
		maxCrashes     *int
		maxRegressions *int
		wantBreach     bool
		wantPause      bool
	}{
		{"read-only passes", false, "", new(5), new(5), false, false},
		{"read-only breaches on crashes without pausing", false, "", new(1), nil, true, false},
		{"read-only breaches on regressions without pausing", false, "", nil, new(1), true, false},
		{"watch without on-breach never pauses", true, "", new(1), nil, true, false},
		{"watch with on-breach pause pauses phased release", true, "pause", new(1), nil, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var paused atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer test-asc-jwt" {
					t.Errorf("missing ASC auth header on %s %s", r.Method, r.URL.Path)
				}
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v1/apps":
					io.WriteString(w, `{"data":[{"id":"app-1","attributes":{"bundleId":"dev.example.apple"}}]}`)
				case r.Method == http.MethodGet && r.URL.Path == "/v1/apps/app-1/appStoreVersions":
					io.WriteString(w, `{
						"data":[{"id":"ver-1","attributes":{"versionString":"2.0.0","appStoreState":"READY_FOR_SALE"},"relationships":{"build":{"data":{"id":"build-9"}}}}],
						"included":[{"type":"builds","id":"build-9","attributes":{"version":"204"}}]
					}`)
				case r.Method == http.MethodGet && r.URL.Path == "/v1/appStoreVersions/ver-1/appStoreVersionPhasedRelease":
					io.WriteString(w, `{"data":{"id":"pr-7","attributes":{"phasedReleaseState":"ACTIVE","currentDayNumber":3}}}`)
				case r.Method == http.MethodGet && r.URL.Path == "/v1/builds/build-9/perfPowerMetrics":
					if r.Header.Get("Accept") != ascPerfPowerMetricsAccept {
						t.Errorf("perfPowerMetrics Accept = %q, want %q", r.Header.Get("Accept"), ascPerfPowerMetricsAccept)
					}
					io.WriteString(w, `{
						"version":"1.0.0",
						"insights":{"trendingUp":[{"metric":"launch"}],"regressions":[{"metric":"memory"}]},
						"productData":[{"metricCategories":[
							{"identifier":"LAUNCH","metrics":[{"identifier":"launchTime","unit":{"displayName":"ms"},"datasets":[{"points":[{"version":"2.0.0","value":420}]}]}]},
							{"identifier":"MEMORY","metrics":[{"identifier":"peakMemory","unit":{"displayName":"MB"},"datasets":[{"points":[{"version":"2.0.0","value":128.5}]}]}]}
						]}]
					}`)
				case r.Method == http.MethodGet && r.URL.Path == "/v1/builds/build-9/diagnosticSignatures":
					io.WriteString(w, `{"data":[
						{"id":"sig-1","attributes":{"diagnosticType":"HANGS","weight":42.5,"signature":"main thread stall","insight":{"direction":"REGRESSION"}}},
						{"id":"sig-2","attributes":{"diagnosticType":"LAUNCHES","weight":12.0,"signature":"slow startup"}}
					]}`)
				case r.Method == http.MethodGet && r.URL.Path == "/v1/apps/app-1/betaFeedbackCrashSubmissions":
					if r.URL.Query().Get("filter[build]") != "build-9" {
						t.Errorf("betaFeedbackCrashSubmissions query = %v", r.URL.Query())
					}
					io.WriteString(w, `{"data":[{"id":"c1"},{"id":"c2"},{"id":"c3"}]}`)
				case r.Method == http.MethodGet && r.URL.Path == "/v1/apps/app-1/betaFeedbackScreenshotSubmissions":
					io.WriteString(w, `{"data":[{"id":"f1"},{"id":"f2"}]}`)
				case r.Method == http.MethodPatch && r.URL.Path == "/v1/appStoreVersionPhasedReleases/pr-7":
					var body struct {
						Data struct {
							Type       string `json:"type"`
							ID         string `json:"id"`
							Attributes struct {
								PhasedReleaseState string `json:"phasedReleaseState"`
							} `json:"attributes"`
						} `json:"data"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("decode pause body: %v", err)
					}
					if body.Data.Type != "appStoreVersionPhasedReleases" || body.Data.ID != "pr-7" || body.Data.Attributes.PhasedReleaseState != "PAUSED" {
						t.Errorf("unexpected pause payload: %+v", body)
					}
					paused.Store(true)
					io.WriteString(w, `{"data":{"id":"pr-7","attributes":{"phasedReleaseState":"PAUSED"}}}`)
				default:
					t.Errorf("unexpected ASC request: %s %s", r.Method, r.URL.RequestURI())
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			asc := &appStoreClient{
				baseURL:    srv.URL,
				httpClient: srv.Client(),
				tokenFunc:  func(context.Context) (string, error) { return "test-asc-jwt", nil },
			}

			var stdout bytes.Buffer
			maxRounds := 0
			if tc.watch {
				maxRounds = 1
			}
			err := publishVitals(t.Context(), vitalsOptions{
				store:          "appstore",
				maxCrashes:     tc.maxCrashes,
				maxRegressions: tc.maxRegressions,
				watch:          tc.watch,
				interval:       time.Minute,
				maxRounds:      maxRounds,
				onBreach:       tc.onBreach,
				jsonOutput:     true,
				appStoreClient: asc,
				stdout:         &stdout,
				sleep:          func(context.Context, time.Duration) error { return nil },
			}, dir)

			if paused.Load() != tc.wantPause {
				t.Fatalf("phased release paused = %v, want %v", paused.Load(), tc.wantPause)
			}

			var rep vitalsReport
			if decErr := json.Unmarshal(stdout.Bytes(), &rep); decErr != nil {
				t.Fatalf("decode JSON output: %v\nraw: %s", decErr, stdout.String())
			}
			if rep.AppStore == nil {
				t.Fatalf("missing AppStore report")
			}
			if rep.AppStore.HangSignatures != 1 || rep.AppStore.LaunchSignatures != 1 || rep.AppStore.DiagRegressions != 1 {
				t.Errorf("diagnostics = %+v", rep.AppStore)
			}
			if rep.AppStore.TestFlightCrashes != 3 || rep.AppStore.TestFlightFeedback != 2 {
				t.Errorf("testflight counts = crashes %d feedback %d, want 3 / 2", rep.AppStore.TestFlightCrashes, rep.AppStore.TestFlightFeedback)
			}
			if rep.AppStore.RegressionCount != 1 || len(rep.AppStore.Metrics) != 2 {
				t.Errorf("perf metrics = %+v", rep.AppStore)
			}

			if !tc.wantBreach {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			var ec *exitCodeError
			if !errors.As(err, &ec) || ec.code != publishExitThresholdBreached {
				t.Fatalf("error = %v, want exitCodeError(%d)", err, publishExitThresholdBreached)
			}
		})
	}
}

func TestPublishVitalsAppStoreGraceful404Fallbacks(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"nsgo.yaml": "name: Example App\nid: dev.example.apple\nversion: 1.0.0\n",
	})
	var hitAppMetrics atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/apps":
			io.WriteString(w, `{"data":[{"id":"app-1","attributes":{"bundleId":"dev.example.apple"}}]}`)
		case "/v1/apps/app-1/appStoreVersions":
			io.WriteString(w, `{"data":[{"id":"ver-1","attributes":{"versionString":"1.0.0"},"relationships":{"build":{"data":{"id":"build-1"}}}}]}`)
		case "/v1/appStoreVersions/ver-1/appStoreVersionPhasedRelease":
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"errors":[{"status":"404","code":"NOT_FOUND"}]}`)
		case "/v1/builds/build-1/perfPowerMetrics":
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"errors":[{"status":"404","code":"NOT_FOUND"}]}`)
		case "/v1/apps/app-1/perfPowerMetrics":
			hitAppMetrics.Store(true)
			io.WriteString(w, `{"version":"1.0.0","insights":{"trendingUp":[],"regressions":[]},"productData":[]}`)
		case "/v1/builds/build-1/diagnosticSignatures":
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"errors":[{"status":"404","code":"NOT_FOUND"}]}`)
		case "/v1/apps/app-1/betaFeedbackCrashSubmissions", "/v1/apps/app-1/betaFeedbackScreenshotSubmissions":
			io.WriteString(w, `{"data":[]}`)
		default:
			t.Errorf("unexpected ASC request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	err := publishVitals(t.Context(), vitalsOptions{
		store:          "appstore",
		appStoreClient: &appStoreClient{baseURL: srv.URL, httpClient: srv.Client()},
	}, dir)
	if err != nil {
		t.Fatalf("publishVitals failed on 404 fallbacks: %v", err)
	}
	if !hitAppMetrics.Load() {
		t.Error("expected build perfPowerMetrics 404 to fall back to app perfPowerMetrics")
	}
}

func TestGooglePlayReportingClientUsesReportingScope(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	var gotScope string
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		assertion := r.FormValue("assertion")
		parts := strings.Split(assertion, ".")
		if len(parts) != 3 {
			t.Errorf("invalid JWT: %q", assertion)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		payload, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			t.Errorf("decode JWT payload: %v", err)
			return
		}
		var claims map[string]any
		if err := json.Unmarshal(payload, &claims); err != nil {
			t.Errorf("unmarshal claims: %v", err)
			return
		}
		gotScope, _ = claims["scope"].(string)
		io.WriteString(w, `{"access_token":"rep-tok","expires_in":3600}`)
	}))
	defer tokenSrv.Close()

	saJSON, err := json.Marshal(googleServiceAccount{
		ClientEmail: "vitals@example.iam.gserviceaccount.com",
		PrivateKey:  string(pemBytes),
		TokenURI:    tokenSrv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(googlePlayServiceAccountEnvVar, string(saJSON))

	client, err := googlePlayReportingClientFromEnv(t.Context(), tokenSrv.Client())
	if err != nil {
		t.Fatalf("googlePlayReportingClientFromEnv: %v", err)
	}
	if client.baseURL != defaultGooglePlayReportingBaseURL {
		t.Errorf("baseURL = %q, want %q", client.baseURL, defaultGooglePlayReportingBaseURL)
	}
	tok, err := client.tokenFunc(t.Context())
	if err != nil {
		t.Fatalf("tokenFunc: %v", err)
	}
	if tok != "rep-tok" {
		t.Errorf("token = %q, want rep-tok", tok)
	}
	if gotScope != googlePlayReportingScope {
		t.Errorf("JWT scope = %q, want %q", gotScope, googlePlayReportingScope)
	}
}

func TestPublishVitalsValidationBeforeRequests(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"nsgo.yaml": "name: Example App\nid: " + testPlayApp + "\nversion: 1.0.0\n",
	})
	for _, tc := range []struct {
		name string
		o    vitalsOptions
		want string
	}{
		{"missing store", vitalsOptions{}, "-store is required"},
		{"percentage mistake crash threshold", vitalsOptions{store: "play", crashThreshold: new(2.0)}, "write rates as fractions"},
		{"negative anr threshold", vitalsOptions{store: "play", anrThreshold: new(-0.01)}, "invalid anr threshold"},
		{"on-breach without watch", vitalsOptions{store: "play", crashThreshold: new(0.02), onBreach: "halt"}, "requires -watch"},
		{"on-breach without threshold", vitalsOptions{store: "play", watch: true, onBreach: "halt"}, "requires at least one threshold"},
		{"unknown on-breach", vitalsOptions{store: "play", watch: true, crashThreshold: new(0.02), onBreach: "rollback"}, "unknown -on-breach"},
		{"max-rounds without watch", vitalsOptions{store: "play", maxRounds: 2}, "requires -watch"},
		{"days out of range", vitalsOptions{store: "play", days: 120}, "between 1 and 90"},
		{"negative max-crashes", vitalsOptions{store: "appstore", maxCrashes: new(-1)}, "zero or positive"},
		{"changes-not-sent-for-review on appstore", vitalsOptions{store: "appstore", changesNotSentForReview: true}, "requires -store play"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := publishVitals(t.Context(), tc.o, dir)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("publishVitals = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestPlayPublishUploadsNativeDebugSymbolsInSameEdit(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"nsgo.yaml": "name: Example App\nid: " + testPlayApp + "\nversion: 1.2.3\n",
	})
	key, err := apk.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	var bundle bytes.Buffer
	m := apk.Manifest{Package: testPlayApp, Label: "Example App", VersionName: "1.2.3", VersionCode: 25}
	files := []apk.File{
		{Name: "lib/arm64-v8a/libnsgo.so", Data: []byte("arm64-stripped-elf")},
		{Name: "lib/x86_64/libnsgo.so", Data: []byte("x86_64-stripped-elf")},
	}
	if err := apk.WriteBundle(&bundle, androidruntime.Manifest, m, files, key); err != nil {
		t.Fatal(err)
	}
	p, err := load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(p.releaseDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	bundlePath := filepath.Join(p.releaseDir(), p.releaseName("android_universal", ".aab"))
	if err := os.WriteFile(bundlePath, bundle.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	const deobPath = "/upload" + testPlayEdit + "/apks/25/deobfuscationFiles/nativeCode?uploadType=media"

	runCheck := func(t *testing.T, opts playPublishOptions, wantEntries map[string]string) {
		t.Helper()
		var step atomic.Int32
		var uploadedZip []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := step.Add(1)
			switch n {
			case 1:
				if r.Method != http.MethodPost || r.URL.RequestURI() != testPlayEdits {
					t.Errorf("step 1 = %s %s", r.Method, r.URL.RequestURI())
				}
				io.WriteString(w, `{"id":"edit1"}`)
			case 2:
				if r.Method != http.MethodGet || r.URL.RequestURI() != testPlayProd {
					t.Errorf("step 2 = %s %s", r.Method, r.URL.RequestURI())
				}
				io.WriteString(w, `{"track":"production","releases":[{"versionCodes":["24"],"status":"completed"}]}`)
			case 3:
				if r.Method != http.MethodPost || r.URL.RequestURI() != testPlayUpload {
					t.Errorf("step 3 = %s %s", r.Method, r.URL.RequestURI())
				}
				io.WriteString(w, `{"versionCode":25}`)
			case 4:
				if r.Method != http.MethodPost || r.URL.RequestURI() != deobPath {
					t.Errorf("step 4 = %s %s, want POST %s", r.Method, r.URL.RequestURI(), deobPath)
				}
				if r.Header.Get("Content-Type") != "application/octet-stream" {
					t.Errorf("deobfuscation content-type = %q", r.Header.Get("Content-Type"))
				}
				var readErr error
				uploadedZip, readErr = io.ReadAll(r.Body)
				if readErr != nil {
					t.Errorf("read symbols body: %v", readErr)
				}
				io.WriteString(w, `{"deobfuscationFile":{"symbolType":"nativeCode"}}`)
			case 5:
				if r.Method != http.MethodPut || r.URL.RequestURI() != testPlayProd {
					t.Errorf("step 5 = %s %s", r.Method, r.URL.RequestURI())
				}
				io.WriteString(w, `{}`)
			case 6:
				if r.Method != http.MethodPost || r.URL.RequestURI() != testPlayEdit+":commit" {
					t.Errorf("step 6 = %s %s", r.Method, r.URL.RequestURI())
				}
				io.WriteString(w, `{"id":"edit1"}`)
			default:
				t.Errorf("unexpected step %d: %s %s", n, r.Method, r.URL.RequestURI())
				w.WriteHeader(http.StatusBadRequest)
			}
		}))
		defer srv.Close()

		opts.track = "production"
		opts.client = &googlePlayClient{
			baseURL:    srv.URL,
			httpClient: srv.Client(),
			tokenFunc:  func(context.Context) (string, error) { return "test-access-token", nil },
		}
		if err := publishPlay(t.Context(), opts, dir); err != nil {
			t.Fatalf("publishPlay: %v", err)
		}
		if got := step.Load(); got != 6 {
			t.Fatalf("Play requests = %d, want 6", got)
		}
		zr, err := zip.NewReader(bytes.NewReader(uploadedZip), int64(len(uploadedZip)))
		if err != nil {
			t.Fatalf("uploaded native symbols is not a valid zip: %v", err)
		}
		got := map[string]string{}
		for _, f := range zr.File {
			rc, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(rc)
			rc.Close()
			if err != nil {
				t.Fatal(err)
			}
			got[f.Name] = string(data)
		}
		if len(got) != len(wantEntries) {
			t.Fatalf("uploaded symbol entries = %v, want %v", got, wantEntries)
		}
		for k, v := range wantEntries {
			if got[k] != v {
				t.Errorf("entry %q = %q, want %q", k, got[k], v)
			}
		}
	}

	t.Run("extracted from bundle so files", func(t *testing.T) {
		runCheck(t, playPublishOptions{}, map[string]string{
			"arm64-v8a/libnsgo.so": "arm64-stripped-elf",
			"x86_64/libnsgo.so":    "x86_64-stripped-elf",
		})
	})

	t.Run("prefers sibling symbols zip", func(t *testing.T) {
		sibling := strings.TrimSuffix(bundlePath, ".aab") + "-symbols.zip"
		if err := writeNativeSymbolsZipFile(sibling, []apk.File{
			{Name: "arm64-v8a/libnsgo.so", Data: []byte("arm64-unstripped-dwarf")},
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Remove(sibling) })
		runCheck(t, playPublishOptions{}, map[string]string{
			"arm64-v8a/libnsgo.so": "arm64-unstripped-dwarf",
		})
	})

	t.Run("explicit symbols directory", func(t *testing.T) {
		symDir := t.TempDir()
		writeFiles(t, symDir, map[string]string{
			"arm64-v8a/libnsgo.so.sym": "explicit-sym-data",
		})
		runCheck(t, playPublishOptions{symbols: symDir}, map[string]string{
			"arm64-v8a/libnsgo.so.sym": "explicit-sym-data",
		})
	})

	t.Run("invalid explicit symbols fails before opening edit", func(t *testing.T) {
		badZip := filepath.Join(t.TempDir(), "empty.zip")
		if err := writeNativeSymbolsZipFile(badZip, []apk.File{{Name: "README.txt", Data: []byte("hi")}}); err != nil {
			t.Fatal(err)
		}
		c := mockPlay(t, nil)
		err := publishPlay(t.Context(), playPublishOptions{track: "production", symbols: badZip, client: c}, dir)
		if err == nil || !strings.Contains(err.Error(), "no <abi>/*.so") {
			t.Fatalf("publishPlay(bad symbols) = %v, want validation error", err)
		}
	})
}

func TestReleaseAndroidBundleWritesMatchingNativeSymbols(t *testing.T) {
	if testing.Short() {
		t.Skip("skips real Go Android cross-compilation in -short mode")
	}
	t.Parallel()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod":    "module example.com/symtest\n\ngo 1.27.5\n",
		"nsgo.yaml": "name: SymTest\nid: dev.example.symtest\nversion: 1.0.0\nupdates:\n  channel: store\n",
		"main.go":   "package main\nfunc main() {}\n",
	})
	p, err := load(dir)
	if err != nil {
		t.Fatal(err)
	}
	p.Release = true
	if err := os.MkdirAll(p.releaseDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	stageOut := t.TempDir()
	if err := releaseAndroidBundle(t.Context(), p, stageOut, "android_arm64", "arm64"); err != nil {
		t.Fatalf("releaseAndroidBundle: %v", err)
	}
	aabPath := filepath.Join(p.releaseDir(), p.releaseName("android_arm64", ".aab"))
	symPath := filepath.Join(p.releaseDir(), p.releaseName("android_arm64", "-symbols.zip"))

	readEntry := func(archive, name string) []byte {
		t.Helper()
		zr, err := zip.OpenReader(archive)
		if err != nil {
			t.Fatalf("open %s: %v", archive, err)
		}
		defer zr.Close()
		for _, f := range zr.File {
			if f.Name == name {
				rc, err := f.Open()
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(rc)
				rc.Close()
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
		}
		t.Fatalf("%s missing entry %s", archive, name)
		return nil
	}

	stripped := readEntry(aabPath, "base/lib/arm64-v8a/libnsgo.so")
	unstripped := readEntry(symPath, "arm64-v8a/libnsgo.so")

	strippedELF, err := elf.NewFile(bytes.NewReader(stripped))
	if err != nil {
		t.Fatalf("parse stripped ELF: %v", err)
	}
	defer strippedELF.Close()
	unstrippedELF, err := elf.NewFile(bytes.NewReader(unstripped))
	if err != nil {
		t.Fatalf("parse unstripped ELF: %v", err)
	}
	defer unstrippedELF.Close()

	if unstrippedELF.Section(".symtab") == nil {
		t.Error("unstripped symbols .so is missing .symtab")
	}
	if strippedELF.Section(".symtab") != nil {
		t.Error("stripped bundle .so unexpectedly retained .symtab")
	}

	readBuildID := func(ef *elf.File) []byte {
		sec := ef.Section(".note.gnu.build-id")
		if sec == nil {
			return nil
		}
		b, err := sec.Data()
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	idA := readBuildID(strippedELF)
	idB := readBuildID(unstrippedELF)
	if len(idA) == 0 || !slices.Equal(idA, idB) {
		t.Errorf("GNU build-id mismatch between bundle (%x) and symbols (%x)", idA, idB)
	}
}
