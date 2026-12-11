package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/nsgo-dev/nsgo/cmd/nsgo/apk"
	androidruntime "github.com/nsgo-dev/nsgo/internal/platform/android/runtime"
	"golang.org/x/oauth2"
)

func buildTestPlayAAB(t *testing.T, pkg string, versionCode int) []byte {
	t.Helper()
	key, err := apk.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	m := apk.Manifest{
		Package:     pkg,
		Label:       "Example App",
		VersionName: fmt.Sprintf("1.0.%d", versionCode),
		VersionCode: versionCode,
	}
	if err := apk.WriteBundle(&buf, androidruntime.Manifest, m, nil, key); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type fakePlayState struct {
	mu                     sync.Mutex
	nextEdit               int
	tracks                 map[string]playTrack
	testers                map[string][]string
	testers404WhenEmpty    bool
	createdTracks          []playTrackConfig
	testerPuts             int
	testerPutBodies        []string
	internalUploads        int
	editOpens              int
	editCommits            int
	editDeletes            int
	pendingTracks          map[string]map[string]playTrack
	pendingTesters         map[string]map[string][]string
	pendingCreated         map[string][]playTrackConfig
	pendingBundleVersion   map[string]int64
	lastUploadedBundleSize int64
}

func newFakePlayServer(t *testing.T, pkg string, state *fakePlayState) (*httptest.Server, *googlePlayClient) {
	t.Helper()
	if state.tracks == nil {
		state.tracks = map[string]playTrack{}
	}
	if state.testers == nil {
		state.testers = map[string][]string{}
	}
	state.pendingTracks = map[string]map[string]playTrack{}
	state.pendingTesters = map[string]map[string][]string{}
	state.pendingCreated = map[string][]playTrackConfig{}
	state.pendingBundleVersion = map[string]int64{}

	editsPrefix := "/androidpublisher/v3/applications/" + pkg + "/edits"
	uploadBundlePrefix := "/upload/androidpublisher/v3/applications/" + pkg + "/edits/"
	internalSharingPath := "/upload/androidpublisher/v3/applications/internalappsharing/" + pkg + "/artifacts/bundle"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fake-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"status":"UNAUTHENTICATED","message":"missing bearer token"}}`)
			return
		}
		state.mu.Lock()
		defer state.mu.Unlock()

		// Internal App Sharing bundle upload.
		if r.Method == http.MethodPost && r.URL.Path == internalSharingPath {
			if r.URL.Query().Get("uploadType") != "media" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"missing uploadType=media"}}`)
				return
			}
			if r.Header.Get("Content-Type") != "application/octet-stream" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"wrong content-type"}}`)
				return
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if r.ContentLength != int64(len(body)) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"content-length mismatch"}}`)
				return
			}
			state.internalUploads++
			state.lastUploadedBundleSize = int64(len(body))
			id, err := apk.ReadBundleIdentity(bytes.NewReader(body), int64(len(body)))
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"invalid bundle"}}`)
				return
			}
			_ = json.NewEncoder(w).Encode(playInternalSharingArtifact{
				DownloadURL:            fmt.Sprintf("https://play.google.com/apps/internaltest/%s/%d-%d", pkg, id.VersionCode, state.internalUploads),
				SHA256:                 fmt.Sprintf("deadbeef%02d", state.internalUploads),
				CertificateFingerprint: "AA:BB:CC:DD",
			})
			return
		}

		// Standard bundle upload into an edit.
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, uploadBundlePrefix) && strings.HasSuffix(r.URL.Path, "/bundles") {
			editID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, uploadBundlePrefix), "/bundles")
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			id, err := apk.ReadBundleIdentity(bytes.NewReader(body), int64(len(body)))
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"invalid bundle"}}`)
				return
			}
			state.pendingBundleVersion[editID] = id.VersionCode
			fmt.Fprintf(w, `{"versionCode":%d}`, id.VersionCode)
			return
		}

		// Open edit.
		if r.Method == http.MethodPost && r.URL.Path == editsPrefix {
			state.nextEdit++
			state.editOpens++
			editID := fmt.Sprintf("edit%d", state.nextEdit)
			state.pendingTracks[editID] = map[string]playTrack{}
			maps.Copy(state.pendingTracks[editID], state.tracks)
			state.pendingTesters[editID] = map[string][]string{}
			for k, v := range state.testers {
				state.pendingTesters[editID][k] = slices.Clone(v)
			}
			fmt.Fprintf(w, `{"id":%q}`, editID)
			return
		}

		rest, ok := strings.CutPrefix(r.URL.Path, editsPrefix+"/")
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"message":"unknown endpoint"}}`)
			return
		}

		// Commit edit.
		if editID, ok := strings.CutSuffix(rest, ":commit"); r.Method == http.MethodPost && ok {
			if pt, ok := state.pendingTracks[editID]; ok {
				state.tracks = pt
				delete(state.pendingTracks, editID)
			}
			if ptesters, ok := state.pendingTesters[editID]; ok {
				state.testers = ptesters
				delete(state.pendingTesters, editID)
			}
			if pc, ok := state.pendingCreated[editID]; ok {
				state.createdTracks = append(state.createdTracks, pc...)
				delete(state.pendingCreated, editID)
			}
			state.editCommits++
			fmt.Fprintf(w, `{"id":%q}`, editID)
			return
		}

		// Discard edit.
		if r.Method == http.MethodDelete && !strings.Contains(rest, "/") {
			delete(state.pendingTracks, rest)
			delete(state.pendingTesters, rest)
			delete(state.pendingCreated, rest)
			state.editDeletes++
			w.WriteHeader(http.StatusNoContent)
			return
		}

		editID, sub, ok := strings.Cut(rest, "/")
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		pt, ok := state.pendingTracks[editID]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"message":"edit not found"}}`)
			return
		}

		switch {
		case r.Method == http.MethodPost && sub == "tracks":
			var cfg playTrackConfig
			if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if cfg.Track == "" || cfg.Type != "CLOSED_TESTING" || cfg.FormFactor == "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"invalid track config"}}`)
				return
			}
			created := playTrack{ID: cfg.Track}
			pt[cfg.Track] = created
			state.pendingCreated[editID] = append(state.pendingCreated[editID], cfg)
			_ = json.NewEncoder(w).Encode(created)

		case r.Method == http.MethodGet && strings.HasPrefix(sub, "tracks/"):
			trackID := strings.TrimPrefix(sub, "tracks/")
			tr, exists := pt[trackID]
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error":{"status":"NOT_FOUND","message":"track not found"}}`)
				return
			}
			_ = json.NewEncoder(w).Encode(tr)

		case r.Method == http.MethodPut && strings.HasPrefix(sub, "tracks/"):
			trackID := strings.TrimPrefix(sub, "tracks/")
			var tr playTrack
			if err := json.NewDecoder(r.Body).Decode(&tr); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			tr.ID = trackID
			pt[trackID] = tr
			_ = json.NewEncoder(w).Encode(tr)

		case r.Method == http.MethodGet && strings.HasPrefix(sub, "testers/"):
			trackID := strings.TrimPrefix(sub, "testers/")
			groups, exists := state.pendingTesters[editID][trackID]
			if !exists && state.testers404WhenEmpty {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error":{"status":"NOT_FOUND","message":"testers not configured"}}`)
				return
			}
			_ = json.NewEncoder(w).Encode(playTesters{GoogleGroups: groups})

		case r.Method == http.MethodPut && strings.HasPrefix(sub, "testers/"):
			trackID := strings.TrimPrefix(sub, "testers/")
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var payload playTesters
			if err := json.Unmarshal(raw, &payload); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			state.testerPuts++
			state.testerPutBodies = append(state.testerPutBodies, string(raw))
			state.pendingTesters[editID][trackID] = slices.Clone(payload.GoogleGroups)
			_ = json.NewEncoder(w).Encode(payload)

		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"message":"unexpected path"}}`)
		}
	}))
	t.Cleanup(srv.Close)

	client := &googlePlayClient{
		baseURL:       srv.URL,
		uploadBaseURL: srv.URL,
		httpClient:    srv.Client(),
		tokenFunc:     func(context.Context) (string, error) { return "fake-token", nil },
	}
	return srv, client
}

func TestPlayClosedTrackCreateAndIdempotentTesters(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"nsgo.yaml": "name: Example App\nid: " + testPlayApp + "\nversion: 1.0.0\n",
		"store/listing.yaml": `version: 1
google_play:
  testers:
    closed-beta:
      - Beta-B@GoogleGroups.com
      - beta-a@googlegroups.com
`,
	})
	p, err := load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(p.releaseDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	bundlePath := filepath.Join(p.releaseDir(), p.releaseName("android_universal", ".aab"))

	state := &fakePlayState{testers404WhenEmpty: true}
	_, client := newFakePlayServer(t, testPlayApp, state)

	// Run 1: creates custom closed track and sets normalized Google Groups.
	if err := os.WriteFile(bundlePath, buildTestPlayAAB(t, testPlayApp, 19), 0o600); err != nil {
		t.Fatal(err)
	}
	var runErr error
	out1 := captureStderr(t, func() {
		runErr = publishPlay(t.Context(), playPublishOptions{track: "closed-beta", client: client}, dir)
	})
	if runErr != nil {
		t.Fatalf("run 1 failed: %v", runErr)
	}
	if len(state.createdTracks) != 1 || state.createdTracks[0] != (playTrackConfig{Track: "closed-beta", Type: "CLOSED_TESTING", FormFactor: "DEFAULT"}) {
		t.Fatalf("createdTracks = %+v", state.createdTracks)
	}
	if state.testerPuts != 1 {
		t.Fatalf("testerPuts after run 1 = %d, want 1", state.testerPuts)
	}
	wantGroups := []string{"beta-a@googlegroups.com", "beta-b@googlegroups.com"}
	if !slices.Equal(state.testers["closed-beta"], wantGroups) {
		t.Fatalf("remote testers = %v, want %v", state.testers["closed-beta"], wantGroups)
	}
	if !strings.Contains(out1, "created Google Play closed testing track closed-beta") || !strings.Contains(out1, "updated Google Play testers on track closed-beta") {
		t.Fatalf("unexpected run 1 output: %q", out1)
	}

	// Simulate Google Play returning the same groups in reverse order and mixed case.
	state.testers["closed-beta"] = []string{"BETA-B@googlegroups.com", "beta-a@GOOGLEGROUPS.COM"}

	// Run 2: existing track and matching groups -> no track create and no tester PUT.
	if err := os.WriteFile(bundlePath, buildTestPlayAAB(t, testPlayApp, 20), 0o600); err != nil {
		t.Fatal(err)
	}
	out2 := captureStderr(t, func() {
		runErr = publishPlay(t.Context(), playPublishOptions{track: "closed-beta", client: client}, dir)
	})
	if runErr != nil {
		t.Fatalf("run 2 failed: %v", runErr)
	}
	if len(state.createdTracks) != 1 {
		t.Fatalf("run 2 unexpectedly created track: %+v", state.createdTracks)
	}
	if state.testerPuts != 1 {
		t.Fatalf("testerPuts after run 2 = %d, want 1 (idempotent no-op)", state.testerPuts)
	}
	if !strings.Contains(out2, "already up to date") {
		t.Fatalf("run 2 output missing up-to-date note: %q", out2)
	}

	// Run 3: modify testers -> updates via PUT.
	writeFiles(t, dir, map[string]string{
		"store/listing.yaml": `version: 1
google_play:
  testers:
    closed-beta:
      - beta-a@googlegroups.com
      - beta-c@example.com
`,
	})
	if err := os.WriteFile(bundlePath, buildTestPlayAAB(t, testPlayApp, 21), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := publishPlay(t.Context(), playPublishOptions{track: "closed-beta", client: client}, dir); err != nil {
		t.Fatalf("run 3 failed: %v", err)
	}
	if state.testerPuts != 2 {
		t.Fatalf("testerPuts after run 3 = %d, want 2", state.testerPuts)
	}
	if want := []string{"beta-a@googlegroups.com", "beta-c@example.com"}; !slices.Equal(state.testers["closed-beta"], want) {
		t.Fatalf("remote testers after run 3 = %v, want %v", state.testers["closed-beta"], want)
	}

	// Run 4: clear testers with an explicit empty list -> sends {"googleGroups":[]}.
	writeFiles(t, dir, map[string]string{
		"store/listing.yaml": `version: 1
google_play:
  testers:
    closed-beta: []
`,
	})
	if err := os.WriteFile(bundlePath, buildTestPlayAAB(t, testPlayApp, 22), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := publishPlay(t.Context(), playPublishOptions{track: "closed-beta", client: client}, dir); err != nil {
		t.Fatalf("run 4 failed: %v", err)
	}
	if state.testerPuts != 3 {
		t.Fatalf("testerPuts after run 4 = %d, want 3", state.testerPuts)
	}
	if got := state.testerPutBodies[2]; got != `{"googleGroups":[]}` {
		t.Fatalf("clear testers body = %q, want %q", got, `{"googleGroups":[]}`)
	}

	// Run 5: empty list again -> idempotent no-op.
	if err := os.WriteFile(bundlePath, buildTestPlayAAB(t, testPlayApp, 23), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := publishPlay(t.Context(), playPublishOptions{track: "closed-beta", client: client}, dir); err != nil {
		t.Fatalf("run 5 failed: %v", err)
	}
	if state.testerPuts != 3 {
		t.Fatalf("testerPuts after run 5 = %d, want 3 (already cleared)", state.testerPuts)
	}

	// Run 6: standalone AAB with explicit -listings creates a new closed track and sets testers.
	writeFiles(t, dir, map[string]string{
		"store/listing.yaml": `version: 1
google_play:
  testers:
    early-access:
      - early@googlegroups.com
`,
	})
	standaloneAAB := filepath.Join(t.TempDir(), "standalone.aab")
	if err := os.WriteFile(standaloneAAB, buildTestPlayAAB(t, testPlayApp, 24), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := publishPlay(t.Context(), playPublishOptions{
		track:    "early-access",
		listings: filepath.Join(dir, "store"),
		client:   client,
	}, standaloneAAB); err != nil {
		t.Fatalf("standalone AAB with -listings failed: %v", err)
	}
	if want := []string{"early@googlegroups.com"}; !slices.Equal(state.testers["early-access"], want) {
		t.Fatalf("early-access testers = %v, want %v", state.testers["early-access"], want)
	}

	// Invalid testers fail before opening an edit or making any HTTP request.
	opensBefore := state.editOpens
	writeFiles(t, dir, map[string]string{
		"store/listing.yaml": `version: 1
google_play:
  testers:
    closed-beta:
      - not-an-email
`,
	})
	if err := publishPlay(t.Context(), playPublishOptions{track: "closed-beta", client: client}, dir); err == nil || !strings.Contains(err.Error(), "Google Group email address") {
		t.Fatalf("invalid testers err = %v, want validation error", err)
	}
	if state.editOpens != opensBefore {
		t.Fatalf("editOpens = %d, want %d (validation must run before HTTP)", state.editOpens, opensBefore)
	}
}

func TestPlayClosedTrackFormFactorAndInternalFallback(t *testing.T) {
	t.Run("form factor closed track creation", func(t *testing.T) {
		for _, tc := range []struct {
			track, wantFormFactor string
		}{
			{"wear:closed-wear", "WEAR"},
			{"automotive:closed-auto", "AUTOMOTIVE"},
			{"android_xr:closed-xr", "ANDROID_XR"},
		} {
			t.Run(tc.track, func(t *testing.T) {
				state := &fakePlayState{}
				_, client := newFakePlayServer(t, testPlayApp, state)
				bundle := buildTestPlayAAB(t, testPlayApp, 10)
				app := apk.BundleIdentity{Package: testPlayApp, VersionCode: 10}
				res, err := uploadGooglePlayBundleWithTesters(
					t.Context(), client, app, bytes.NewReader(bundle), int64(len(bundle)),
					playPublishOptions{track: tc.track}, nil,
					playTrackTesters{declared: true, groups: []string{"testers@googlegroups.com"}},
				)
				if err != nil {
					t.Fatal(err)
				}
				if !res.trackCreated || !res.testersUpdated {
					t.Fatalf("result = %+v, want trackCreated && testersUpdated", res)
				}
				if len(state.createdTracks) != 1 || state.createdTracks[0].FormFactor != tc.wantFormFactor || state.createdTracks[0].Type != "CLOSED_TESTING" {
					t.Fatalf("createdTracks = %+v, want formFactor %s", state.createdTracks, tc.wantFormFactor)
				}
			})
		}
	})

	t.Run("internal track qa fallback applies testers to qa", func(t *testing.T) {
		state := &fakePlayState{
			tracks: map[string]playTrack{
				"qa": {ID: "qa", Releases: []playRelease{{VersionCodes: []string{"9"}, Status: "completed"}}},
			},
		}
		_, client := newFakePlayServer(t, testPlayApp, state)
		bundle := buildTestPlayAAB(t, testPlayApp, 10)
		app := apk.BundleIdentity{Package: testPlayApp, VersionCode: 10}
		res, err := uploadGooglePlayBundleWithTesters(
			t.Context(), client, app, bytes.NewReader(bundle), int64(len(bundle)),
			playPublishOptions{track: "internal"}, nil,
			playTrackTesters{declared: true, groups: []string{"internal-qa@googlegroups.com"}},
		)
		if err != nil {
			t.Fatal(err)
		}
		if res.trackCreated || !res.testersUpdated || res.trackID != "qa" {
			t.Fatalf("result = %+v, want trackID=qa testersUpdated=true", res)
		}
		if want := []string{"internal-qa@googlegroups.com"}; !slices.Equal(state.testers["qa"], want) {
			t.Fatalf("qa testers = %v, want %v", state.testers["qa"], want)
		}
	})
}

func TestPlayUndeclaredAndBuiltinTracksNotAutoCreated(t *testing.T) {
	t.Run("undeclared custom track 404 is not auto-created", func(t *testing.T) {
		state := &fakePlayState{}
		_, client := newFakePlayServer(t, testPlayApp, state)
		bundle := buildTestPlayAAB(t, testPlayApp, 10)
		app := apk.BundleIdentity{Package: testPlayApp, VersionCode: 10}
		_, err := uploadGooglePlayBundleWithTesters(
			t.Context(), client, app, bytes.NewReader(bundle), int64(len(bundle)),
			playPublishOptions{track: "typo-track"}, nil,
			playTrackTesters{declared: false},
		)
		if err == nil || !strings.Contains(err.Error(), "track not found") {
			t.Fatalf("err = %v, want track not found", err)
		}
		if len(state.createdTracks) != 0 || state.editDeletes != 1 || state.editCommits != 0 {
			t.Fatalf("created=%d deletes=%d commits=%d, want 0/1/0", len(state.createdTracks), state.editDeletes, state.editCommits)
		}
	})

	t.Run("builtin tracks are not auto-created even when declared in testers", func(t *testing.T) {
		for _, track := range []string{"alpha", "beta", "internal"} {
			t.Run(track, func(t *testing.T) {
				state := &fakePlayState{}
				_, client := newFakePlayServer(t, testPlayApp, state)
				bundle := buildTestPlayAAB(t, testPlayApp, 10)
				app := apk.BundleIdentity{Package: testPlayApp, VersionCode: 10}
				_, err := uploadGooglePlayBundleWithTesters(
					t.Context(), client, app, bytes.NewReader(bundle), int64(len(bundle)),
					playPublishOptions{track: track}, nil,
					playTrackTesters{declared: true, groups: []string{"qa@googlegroups.com"}},
				)
				if err == nil || !strings.Contains(err.Error(), "track not found") {
					t.Fatalf("track %s err = %v, want track not found", track, err)
				}
				if len(state.createdTracks) != 0 || state.editDeletes != 1 {
					t.Fatalf("track %s created=%d deletes=%d, want 0/1", track, len(state.createdTracks), state.editDeletes)
				}
			})
		}
	})
}

func TestPlayTestersSyncFailureDiscardsEdit(t *testing.T) {
	const bundle = "aab-bytes"
	const track = testPlayEdit + "/tracks/closed-beta"
	const testersPath = testPlayEdit + "/testers/closed-beta"

	for _, tc := range []struct {
		name, want string
		steps      []playExchange
	}{
		{
			name: "create closed track error",
			want: "create Google Play closed track",
			steps: []playExchange{
				{http.MethodGet, track, "", `{"error":{"status":"NOT_FOUND","message":"not found"}}`, http.StatusNotFound},
				{http.MethodPost, testPlayEdit + "/tracks", `{"track":"closed-beta","type":"CLOSED_TESTING","formFactor":"DEFAULT"}`, `{"error":{"status":"INVALID_ARGUMENT","message":"bad track name"}}`, http.StatusBadRequest},
			},
		},
		{
			name: "read testers error",
			want: "read Google Play testers",
			steps: []playExchange{
				{http.MethodGet, track, "", `{"track":"closed-beta"}`, 0},
				{http.MethodPost, testPlayUpload, bundle, `{"versionCode":20}`, 0},
				{http.MethodPut, track, `{"track":"closed-beta","releases":[{"versionCodes":["20"],"status":"completed"}]}`, `{"track":"closed-beta"}`, 0},
				{http.MethodGet, testersPath, "", `{"error":{"status":"PERMISSION_DENIED","message":"no testers permission"}}`, http.StatusForbidden},
			},
		},
		{
			name: "write testers error",
			want: "update Google Play testers",
			steps: []playExchange{
				{http.MethodGet, track, "", `{"track":"closed-beta"}`, 0},
				{http.MethodPost, testPlayUpload, bundle, `{"versionCode":20}`, 0},
				{http.MethodPut, track, `{"track":"closed-beta","releases":[{"versionCodes":["20"],"status":"completed"}]}`, `{"track":"closed-beta"}`, 0},
				{http.MethodGet, testersPath, "", `{}`, 0},
				{http.MethodPut, testersPath, `{"googleGroups":["qa@googlegroups.com"]}`, `{"error":{"status":"INVALID_ARGUMENT","message":"unknown group"}}`, http.StatusBadRequest},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := append([]playExchange{{http.MethodPost, testPlayEdits, `{}`, `{"id":"edit1"}`, 0}}, tc.steps...)
			steps = append(steps, playExchange{http.MethodDelete, testPlayEdit, "", "", http.StatusNoContent})
			c := mockPlay(t, steps)
			app := apk.BundleIdentity{Package: testPlayApp, VersionCode: 20}
			_, err := uploadGooglePlayBundleWithTesters(
				t.Context(), c, app, strings.NewReader(bundle), int64(len(bundle)),
				playPublishOptions{track: "closed-beta"}, nil,
				playTrackTesters{declared: true, groups: []string{"qa@googlegroups.com"}},
			)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestPlaySyncTestersDirectlyIdempotent(t *testing.T) {
	state := &fakePlayState{testers404WhenEmpty: true}
	_, client := newFakePlayServer(t, testPlayApp, state)

	_, editPath, err := client.openEdit(t.Context(), testPlayApp)
	if err != nil {
		t.Fatal(err)
	}
	// Empty desired on 404 makes no PUT.
	changed, err := syncGooglePlayTesters(t.Context(), client, editPath, "closed-beta", nil)
	if err != nil || changed || state.testerPuts != 0 {
		t.Fatalf("empty sync = (%v, %v), puts=%d; want (false, nil), 0", changed, err, state.testerPuts)
	}
	// First set updates testers.
	changed, err = syncGooglePlayTesters(t.Context(), client, editPath, "closed-beta", []string{"team@googlegroups.com"})
	if err != nil || !changed || state.testerPuts != 1 {
		t.Fatalf("first sync = (%v, %v), puts=%d; want (true, nil), 1", changed, err, state.testerPuts)
	}
	// Second sync with same group makes no change.
	changed, err = syncGooglePlayTesters(t.Context(), client, editPath, "closed-beta", []string{"TEAM@GoogleGroups.com"})
	if err != nil || changed || state.testerPuts != 1 {
		t.Fatalf("second sync = (%v, %v), puts=%d; want (false, nil), 1", changed, err, state.testerPuts)
	}
}

func TestPlayInternalAppSharingUpload(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"nsgo.yaml": "name: Example App\nid: " + testPlayApp + "\nversion: 1.0.0\n",
	})
	p, err := load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(p.releaseDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	bundlePath := filepath.Join(p.releaseDir(), p.releaseName("android_universal", ".aab"))
	aab19 := buildTestPlayAAB(t, testPlayApp, 19)
	if err := os.WriteFile(bundlePath, aab19, 0o600); err != nil {
		t.Fatal(err)
	}

	state := &fakePlayState{}
	_, client := newFakePlayServer(t, testPlayApp, state)

	// 1. Project directory upload in human mode prints download URL to stdout and stderr.
	var stdout bytes.Buffer
	var runErr error
	stderr := captureStderr(t, func() {
		runErr = publishPlay(t.Context(), playPublishOptions{
			internalSharing: true,
			client:          client,
			stdout:          &stdout,
		}, dir)
	})
	if runErr != nil {
		t.Fatalf("internal sharing upload 1 failed: %v", runErr)
	}
	wantURL1 := "https://play.google.com/apps/internaltest/" + testPlayApp + "/19-1"
	if got := strings.TrimSpace(stdout.String()); got != wantURL1 {
		t.Fatalf("stdout = %q, want %q", got, wantURL1)
	}
	if !strings.Contains(stderr, wantURL1) || !strings.Contains(stderr, "Internal App Sharing") {
		t.Fatalf("stderr = %q, want URL and Internal App Sharing", stderr)
	}
	if state.editOpens != 0 || state.editCommits != 0 {
		t.Fatalf("internal sharing touched edits: opens=%d commits=%d", state.editOpens, state.editCommits)
	}
	if state.lastUploadedBundleSize != int64(len(aab19)) {
		t.Fatalf("uploaded size = %d, want %d", state.lastUploadedBundleSize, len(aab19))
	}

	// 2. Explicit AAB with the SAME version code + -json succeeds (no version code check).
	stdout.Reset()
	if err := publishPlay(t.Context(), playPublishOptions{
		internalSharing: true,
		jsonOut:         true,
		client:          client,
		stdout:          &stdout,
	}, bundlePath); err != nil {
		t.Fatalf("internal sharing upload 2 (same versionCode) failed: %v", err)
	}
	var gotJSON playInternalSharingResult
	if err := json.Unmarshal(stdout.Bytes(), &gotJSON); err != nil {
		t.Fatalf("decode JSON stdout %q: %v", stdout.String(), err)
	}
	wantJSON := playInternalSharingResult{
		PackageName:            testPlayApp,
		VersionCode:            19,
		DownloadURL:            "https://play.google.com/apps/internaltest/" + testPlayApp + "/19-2",
		SHA256:                 "deadbeef02",
		CertificateFingerprint: "AA:BB:CC:DD",
	}
	if gotJSON != wantJSON {
		t.Fatalf("JSON = %+v, want %+v", gotJSON, wantJSON)
	}

	// 3. Lower version code (10 < 19) also succeeds without track/version checks.
	lowerPath := filepath.Join(t.TempDir(), "older.aab")
	if err := os.WriteFile(lowerPath, buildTestPlayAAB(t, testPlayApp, 10), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if err := publishPlay(t.Context(), playPublishOptions{
		internalSharing: true,
		client:          client,
		stdout:          &stdout,
	}, lowerPath); err != nil {
		t.Fatalf("internal sharing upload 3 (lower versionCode) failed: %v", err)
	}
	if got := strings.TrimSpace(stdout.String()); got != "https://play.google.com/apps/internaltest/"+testPlayApp+"/10-3" {
		t.Fatalf("lower versionCode URL = %q", got)
	}
	if state.internalUploads != 3 || state.editOpens != 0 {
		t.Fatalf("internalUploads=%d editOpens=%d, want 3/0", state.internalUploads, state.editOpens)
	}
}

func TestPlayInternalAppSharingErrors(t *testing.T) {
	t.Run("missing downloadUrl fails", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"sha256":"abc"}`)
		}))
		defer srv.Close()
		c := &googlePlayClient{baseURL: srv.URL, uploadBaseURL: srv.URL, httpClient: srv.Client()}
		_, err := c.uploadInternalSharingBundle(t.Context(), testPlayApp, strings.NewReader("aab"), 3)
		if err == nil || !strings.Contains(err.Error(), "no download URL") {
			t.Fatalf("err = %v, want no download URL", err)
		}
	})

	t.Run("403 surfaces credential identity", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":{"status":"PERMISSION_DENIED","message":"internal app sharing disabled"}}`)
		}))
		defer srv.Close()
		c := newGooglePlayClientFromTokenSource(
			oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "secret-tok"}),
			googlePlayCredentialInfo{Type: "service_account", Account: "ci@example.iam.gserviceaccount.com"},
			srv.URL,
			srv.Client(),
		)
		_, err := c.uploadInternalSharingBundle(t.Context(), testPlayApp, strings.NewReader("aab"), 3)
		if err == nil || !strings.Contains(err.Error(), "internal app sharing disabled") || !strings.Contains(err.Error(), "ci@example.iam.gserviceaccount.com") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestPlayPublishDryRun(t *testing.T) {
	isolatePlayADCEnv(t)

	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"nsgo.yaml": "name: Example App\nid: " + testPlayApp + "\nversion: 1.2.3\n",
		"store/listing.yaml": `version: 1
google_play:
  testers:
    closed-beta:
      - beta-testers@googlegroups.com
`,
		"store/en-US/listing.yaml": "version: 1\nrelease_notes: New beta build.\n",
	})
	p, err := load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(p.releaseDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	bundlePath := filepath.Join(p.releaseDir(), p.releaseName("android_universal", ".aab"))
	if err := os.WriteFile(bundlePath, buildTestPlayAAB(t, testPlayApp, 25), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("track release dry-run requires no credentials", func(t *testing.T) {
		var runErr error
		out := captureStderr(t, func() {
			runErr = publishPlay(t.Context(), playPublishOptions{track: "closed-beta", dryRun: true}, dir)
		})
		if runErr != nil {
			t.Fatalf("dry-run failed: %v", runErr)
		}
		for _, want := range []string{
			"dry run: would commit",
			"version code 25",
			"track closed-beta",
			"release notes: 1 locale(s)",
			"closed track closed-beta: would create if absent",
			"testers (closed-beta): beta-testers@googlegroups.com",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("dry-run output %q missing %q", out, want)
			}
		}
	})

	t.Run("rollout action dry-run requires no credentials", func(t *testing.T) {
		var runErr error
		out := captureStderr(t, func() {
			runErr = publishPlay(t.Context(), playPublishOptions{track: "production", action: "halt", dryRun: true}, dir)
		})
		if runErr != nil {
			t.Fatalf("rollout dry-run failed: %v", runErr)
		}
		if !strings.Contains(out, "dry run: would halt Google Play rollout on track production") {
			t.Fatalf("rollout dry-run output = %q", out)
		}
	})

	t.Run("internal sharing dry-run text and json require no credentials", func(t *testing.T) {
		var runErr error
		out := captureStderr(t, func() {
			runErr = publishPlay(t.Context(), playPublishOptions{internalSharing: true, dryRun: true}, dir)
		})
		if runErr != nil {
			t.Fatalf("internal sharing text dry-run failed: %v", runErr)
		}
		if !strings.Contains(out, "dry run: would upload") || !strings.Contains(out, "Internal App Sharing") {
			t.Fatalf("internal sharing dry-run output = %q", out)
		}

		var stdout bytes.Buffer
		if err := publishPlay(t.Context(), playPublishOptions{
			internalSharing: true,
			dryRun:          true,
			jsonOut:         true,
			stdout:          &stdout,
		}, dir); err != nil {
			t.Fatalf("internal sharing json dry-run failed: %v", err)
		}
		var res playInternalSharingResult
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			t.Fatalf("decode dry-run JSON %q: %v", stdout.String(), err)
		}
		if !res.DryRun || res.PackageName != testPlayApp || res.VersionCode != 25 || res.Bundle == "" || res.DownloadURL != "" {
			t.Fatalf("dry-run JSON = %+v", res)
		}
	})
}

func TestPlayTestersValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		testers map[string][]string
		want    string
	}{
		{
			name:    "valid tracks and groups",
			testers: map[string][]string{"internal": {"qa@googlegroups.com"}, "closed-beta": {"beta@company.co.uk"}, "wear:closed-wear": {}},
		},
		{
			name:    "production rejected",
			testers: map[string][]string{"production": {"qa@googlegroups.com"}},
			want:    "production tracks cannot have testers",
		},
		{
			name:    "wear production rejected",
			testers: map[string][]string{"wear:production": {"qa@googlegroups.com"}},
			want:    "production tracks cannot have testers",
		},
		{
			name:    "invalid email rejected",
			testers: map[string][]string{"closed-beta": {"not-an-email"}},
			want:    "must be a Google Group email address",
		},
		{
			name:    "case-insensitive duplicate rejected",
			testers: map[string][]string{"closed-beta": {"qa@googlegroups.com", "QA@GoogleGroups.com"}},
			want:    "duplicate Google Group",
		},
		{
			name:    "invalid track name rejected",
			testers: map[string][]string{"bad/track": {"qa@googlegroups.com"}},
			want:    "contains invalid characters",
		},
		{
			name:    "unsupported form factor rejected",
			testers: map[string][]string{"tv:closed-tv": {"qa@googlegroups.com"}},
			want:    "unsupported Google Play form factor prefix",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &storeListings{
				Dir: "/tmp/store",
				Manifest: storeManifest{
					Version: 1,
					GooglePlay: googlePlayManifestConfig{
						PackageName: testPlayApp,
						Testers:     tc.testers,
					},
				},
				Locales: []resolvedLocaleListing{{
					Locale: "en-US",
					GooglePlay: googlePlayLocaleData{
						Locale:           "en-US",
						Title:            "App",
						ShortDescription: "Short",
						Description:      "Full description",
					},
				}},
			}
			err := l.validate([]string{storeTargetPlay})
			if tc.want == "" {
				if err != nil {
					t.Fatalf("unexpected validation error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validate = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestPlayTestingCLIFlags(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"-target", "android", "-internal-sharing", "-track", "internal"}, "-internal-sharing cannot be combined"},
		{[]string{"-target", "android", "-internal-sharing", "-rollout", "0.1"}, "-internal-sharing cannot be combined"},
		{[]string{"-target", "android", "-internal-sharing", "-listings", "store"}, "-internal-sharing cannot be combined"},
		{[]string{"-target", "android", "-internal-sharing", "-changes-not-sent-for-review"}, "-internal-sharing cannot be combined"},
		{[]string{"-store", "play", "-internal-sharing"}, "require -target android"},
	} {
		cmd := exec.CommandContext(t.Context(), exe, append([]string{"-test.run=^TestCLIProcess$", "--", "publish"}, tc.args...)...)
		cmd.Dir = t.TempDir()
		cmd.Env = append(os.Environ(), "NSGO_CLI_PROCESS=1", googlePlayServiceAccountEnvVar+"=")
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), tc.want) {
			t.Errorf("publish %v exited with %v and %s, want %q", tc.args, err, out, tc.want)
		}
	}

	// End-to-end CLI process test for -internal-sharing -dry-run -json.
	dir := t.TempDir()
	aabPath := filepath.Join(dir, "app.aab")
	if err := os.WriteFile(aabPath, buildTestPlayAAB(t, testPlayApp, 33), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestCLIProcess$", "--", "publish", "-target", "android", "-internal-sharing", "-dry-run", "-json", aabPath)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "NSGO_CLI_PROCESS=1", googlePlayServiceAccountEnvVar+"=", googleAppCredentialsEnvVar+"=")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("CLI dry-run failed: %v\nstderr=%s\nstdout=%s", err, stderr.String(), stdout.String())
	}
	var res playInternalSharingResult
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("CLI JSON decode failed (%q): %v", stdout.String(), err)
	}
	if !res.DryRun || res.PackageName != testPlayApp || res.VersionCode != 33 {
		t.Fatalf("CLI JSON = %+v", res)
	}
}
