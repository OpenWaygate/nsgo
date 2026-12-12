package main

import (
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/pbkdf2"
)

// fakeAppleAuthServer simulates Apple's SRP, 2FA, Olympus session and Developer Portal
// endpoints over TLS for testing apple_web_session.go without contacting Apple.
type fakeAppleAuthServer struct {
	t *testing.T

	mu                 sync.Mutex
	server             *httptest.Server
	widgetKey          string
	expectedUser       string
	expectedPassword   string
	srpProtocol        string // "s2k" or "s2k_fo"
	requireHashcash    int    // bits, 0 to disable
	require2FA         bool
	noTrustedDevices   bool
	expected2FACode    string
	sessionCookieValue string
	trustCookieName    string
	trustCookieValue   string

	// Per-login SRP verifier state.
	salt       []byte
	iterations int
	b          *big.Int
	B          *big.Int
	expectedM1 string
	expectedM2 string

	// Runtime state & assertions.
	activeProviderID int64
	providers        []appleWebProviderInfo
	phoneCodeSent    bool
	trusted2FA       bool
	authenticated    bool
	sawQuotedDES     bool
	sawHashcash      string
	providerSwitches int
	portalTeams      []appleDeveloperPortalTeam
}

func newFakeAppleAuthServer(t *testing.T) *fakeAppleAuthServer {
	t.Helper()
	f := &fakeAppleAuthServer{
		t:                  t,
		widgetKey:          "test-widget-key-123",
		expectedUser:       "dev@example.com",
		expectedPassword:   "correct-horse-battery",
		srpProtocol:        "s2k",
		requireHashcash:    4,
		expected2FACode:    "654321",
		sessionCookieValue: "myacinfo-valid-token",
		trustCookieName:    "DES5c148586daa451e55afb017aa62418f91",
		trustCookieValue:   "trust-cookie-value",
		iterations:         1000,
		activeProviderID:   101,
		providers: []appleWebProviderInfo{
			{ProviderID: 101, PublicProviderID: "TEAM101AAA", Name: "Primary Team"},
			{ProviderID: 202, PublicProviderID: "TEAM202BBB", Name: "Secondary Team"},
		},
		portalTeams: []appleDeveloperPortalTeam{
			{TeamID: "TEAM101AAA", Name: "Primary Team", Status: "active"},
		},
	}
	f.server = httptest.NewTLSServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeAppleAuthServer) clientOptions() appleWebClientOptions {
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

func (f *fakeAppleAuthServer) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, c := range r.Cookies() {
		if c.Name == f.trustCookieName && strings.Contains(r.Header.Get("Cookie"), `"`+f.trustCookieValue+`"`) {
			f.sawQuotedDES = true
		}
	}

	switch {
	case r.Method == http.MethodHead && r.URL.Path == "/logout":
		w.Header().Set("Location", f.server.URL+"/appleauth/signout?widgetKey="+f.widgetKey)
		w.WriteHeader(http.StatusFound)

	case r.Method == http.MethodGet && r.URL.Path == "/appleauth/auth/signin":
		if f.requireHashcash > 0 {
			w.Header().Set("X-Apple-HC-Bits", strconv.Itoa(f.requireHashcash))
			w.Header().Set("X-Apple-HC-Challenge", "testchallenge")
		}
		w.WriteHeader(http.StatusOK)

	case r.Method == http.MethodPost && r.URL.Path == "/appleauth/auth/signin/init":
		if r.Header.Get("X-Apple-Widget-Key") != f.widgetKey {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		var req struct {
			AccountName string `json:"accountName"`
			A           string `json:"a"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		aBytes, err := base64.StdEncoding.DecodeString(req.A)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		A := new(big.Int).SetBytes(aBytes)

		n, g := appleWebSRPGroup2048()
		f.salt = []byte("0123456789abcdef")
		bBytes := make([]byte, 32)
		_, _ = rand.Read(bBytes)
		f.b = new(big.Int).SetBytes(bBytes)

		prepared, err := appleSRPPreparePassword(f.expectedPassword, f.srpProtocol)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		derived := pbkdf2.Key(prepared, f.salt, f.iterations, appleWebSRPDerivedPasswordLen, sha256.New)
		saltHex := hex.EncodeToString(f.salt)
		x, _ := srpCalcX(hex.EncodeToString(derived), saltHex)
		v := new(big.Int).Exp(g, x, n)
		k, _ := srpHashPadded(n, srpNumToHex(n), srpNumToHex(g))
		gb := new(big.Int).Exp(g, f.b, n)
		kv := new(big.Int).Mul(k, v)
		f.B = new(big.Int).Add(kv, gb)
		f.B.Mod(f.B, n)

		// Precompute expected M1 & M2 from server side using client's A and verifier v.
		aHex := srpNumToHex(A)
		bHex := hex.EncodeToString(f.B.Bytes())
		u, _ := srpHashPadded(n, aHex, bHex)
		vu := new(big.Int).Exp(v, u, n)
		Avu := new(big.Int).Mul(A, vu)
		Avu.Mod(Avu, n)
		S := new(big.Int).Exp(Avu, f.b, n)
		kHex, _ := srpSHA256Hex(srpNumToHex(S))
		m1Hex, _ := srpCalcM1(n, g, f.expectedUser, saltHex, aHex, bHex, kHex)
		m2Hex, _ := srpCalcM2(aHex, m1Hex, kHex)
		m1Bytes, _ := hex.DecodeString(m1Hex)
		m2Bytes, _ := hex.DecodeString(m2Hex)
		f.expectedM1 = base64.StdEncoding.EncodeToString(m1Bytes)
		f.expectedM2 = base64.StdEncoding.EncodeToString(m2Bytes)

		_ = json.NewEncoder(w).Encode(map[string]any{
			"iteration": f.iterations,
			"salt":      base64.StdEncoding.EncodeToString(f.salt),
			"protocol":  f.srpProtocol,
			"b":         base64.StdEncoding.EncodeToString(f.B.Bytes()),
			"c":         "challenge-token-1",
		})

	case r.Method == http.MethodPost && r.URL.Path == "/appleauth/auth/signin/complete":
		if f.requireHashcash > 0 {
			hc := r.Header.Get("X-Apple-HC")
			sum := sha1.Sum([]byte(hc))
			if hc == "" || !hasLeadingZeroBits(sum[:], f.requireHashcash) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			f.sawHashcash = hc
		}
		var req struct {
			AccountName string `json:"accountName"`
			M1          string `json:"m1"`
			M2          string `json:"m2"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.AccountName != f.expectedUser || req.M1 != f.expectedM1 || req.M2 != f.expectedM2 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"serviceErrors":[{"code":"-20101","message":"Invalid credentials"}]}`))
			return
		}
		if f.require2FA {
			w.Header().Set("X-Apple-ID-Session-Id", "session-id-409")
			w.Header().Set("scnt", "scnt-token-409")
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"authType":"hsa2"}`))
			return
		}
		f.authenticated = true
		http.SetCookie(w, &http.Cookie{Name: "myacinfo", Value: f.sessionCookieValue, Path: "/", Secure: true})
		http.SetCookie(w, &http.Cookie{Name: f.trustCookieName, Value: f.trustCookieValue, Path: "/", Secure: true})
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"authType":"hsa2"}`))

	case r.Method == http.MethodGet && r.URL.Path == "/appleauth/auth":
		if r.Header.Get("X-Apple-ID-Session-Id") != "session-id-409" || r.Header.Get("scnt") != "scnt-token-409" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"noTrustedDevices": f.noTrustedDevices,
			"trustedPhoneNumbers": []map[string]any{
				{"id": 1, "numberWithDialCode": "+1 (•••) •••-0100", "pushMode": "sms"},
			},
			"securityCode": map[string]int{"length": 6},
		})

	case r.Method == http.MethodPut && r.URL.Path == "/appleauth/auth/verify/phone":
		f.phoneCodeSent = true
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))

	case r.Method == http.MethodPost && (r.URL.Path == "/appleauth/auth/verify/trusteddevice/securitycode" || r.URL.Path == "/appleauth/auth/verify/phone/securitycode"):
		var req struct {
			SecurityCode struct {
				Code string `json:"code"`
			} `json:"securityCode"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.SecurityCode.Code != f.expected2FACode {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"serviceErrors":[{"code":"-21669"}]}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)

	case r.Method == http.MethodGet && r.URL.Path == "/appleauth/auth/2sv/trust":
		f.trusted2FA = true
		f.authenticated = true
		http.SetCookie(w, &http.Cookie{Name: "myacinfo", Value: f.sessionCookieValue, Path: "/", Secure: true})
		http.SetCookie(w, &http.Cookie{Name: f.trustCookieName, Value: f.trustCookieValue, Path: "/", Secure: true})
		w.WriteHeader(http.StatusNoContent)

	case r.Method == http.MethodGet && r.URL.Path == "/olympus/v1/session":
		c, err := r.Cookie("myacinfo")
		if err != nil || c.Value != f.sessionCookieValue {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		active := f.providers[0]
		for _, p := range f.providers {
			if p.ProviderID == f.activeProviderID {
				active = p
				break
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"provider":           active,
			"availableProviders": f.providers,
			"user":               map[string]string{"emailAddress": f.expectedUser},
		})

	case r.Method == http.MethodPost && r.URL.Path == "/olympus/v1/session":
		c, err := r.Cookie("myacinfo")
		if err != nil || c.Value != f.sessionCookieValue {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct {
			Provider struct {
				ProviderID int64 `json:"providerId"`
			} `json:"provider"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.activeProviderID = req.Provider.ProviderID
		f.providerSwitches++
		w.WriteHeader(http.StatusNoContent)

	case r.Method == http.MethodPost && r.URL.Path == appleDeveloperPortalTeamsPath:
		c, err := r.Cookie("myacinfo")
		if err != nil || c.Value != f.sessionCookieValue {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("csrf", "portal-csrf-abc")
		w.Header().Set("csrf_ts", "1700000000")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"teams": f.portalTeams,
		})

	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestAppleWebLoginSRPAndProtocols(t *testing.T) {
	for _, proto := range []string{"s2k", "s2k_fo"} {
		t.Run(proto, func(t *testing.T) {
			fake := newFakeAppleAuthServer(t)
			fake.srpProtocol = proto

			session, err := appleWebLogin(t.Context(), appleWebLoginCredentials{
				Username: fake.expectedUser,
				Password: fake.expectedPassword,
			}, fake.clientOptions())
			if err != nil {
				t.Fatalf("appleWebLogin(%s) failed: %v", proto, err)
			}
			if session.UserEmail != fake.expectedUser || session.ProviderID != 101 || session.PublicProviderID != "TEAM101AAA" {
				t.Fatalf("unexpected session: email=%q provider=%d public=%q", session.UserEmail, session.ProviderID, session.PublicProviderID)
			}
			if fake.sawHashcash == "" {
				t.Fatal("expected X-Apple-HC hashcash header to be sent")
			}
		})
	}
}

func TestAppleWebLoginInvalidCredentials(t *testing.T) {
	fake := newFakeAppleAuthServer(t)
	_, err := appleWebLogin(t.Context(), appleWebLoginCredentials{
		Username: fake.expectedUser,
		Password: "wrong-password",
	}, fake.clientOptions())
	if !errors.Is(err, errAppleWebInvalidCredentials) {
		t.Fatalf("got %v, want errAppleWebInvalidCredentials", err)
	}
}

func TestAppleWebTwoFactorTrustedAndSMS(t *testing.T) {
	t.Run("trusted device", func(t *testing.T) {
		fake := newFakeAppleAuthServer(t)
		fake.require2FA = true

		session, err := appleWebLogin(t.Context(), appleWebLoginCredentials{
			Username: fake.expectedUser,
			Password: fake.expectedPassword,
		}, fake.clientOptions())
		if _, ok := errors.AsType[*appleWebTwoFactorRequiredError](err); !ok {
			t.Fatalf("got %v, want *appleWebTwoFactorRequiredError", err)
		}
		challenge, err := appleWebPrepareTwoFactor(t.Context(), session)
		if err != nil || challenge.Method != "trusted_device" {
			t.Fatalf("prepare 2FA = (%+v, %v), want trusted_device", challenge, err)
		}
		if err := appleWebSubmitTwoFactorCode(t.Context(), session, "000000"); !errors.Is(err, errAppleWebTwoFactorRejected) {
			t.Fatalf("bad code got %v, want errAppleWebTwoFactorRejected", err)
		}
		if err := appleWebSubmitTwoFactorCode(t.Context(), session, fake.expected2FACode); err != nil {
			t.Fatalf("valid code failed: %v", err)
		}
		if !fake.trusted2FA || session.ProviderID != 101 {
			t.Fatalf("expected trusted session on provider 101; trusted=%v provider=%d", fake.trusted2FA, session.ProviderID)
		}
	})

	t.Run("sms fallback", func(t *testing.T) {
		fake := newFakeAppleAuthServer(t)
		fake.require2FA = true
		fake.noTrustedDevices = true

		session, err := appleWebLogin(t.Context(), appleWebLoginCredentials{
			Username: fake.expectedUser,
			Password: fake.expectedPassword,
		}, fake.clientOptions())
		if _, ok := errors.AsType[*appleWebTwoFactorRequiredError](err); !ok {
			t.Fatalf("got %v, want *appleWebTwoFactorRequiredError", err)
		}
		challenge, err := appleWebPrepareTwoFactor(t.Context(), session)
		if err != nil || challenge.Method != "phone" || !fake.phoneCodeSent {
			t.Fatalf("prepare SMS 2FA = (%+v, %v) phoneCodeSent=%v", challenge, err, fake.phoneCodeSent)
		}
		if err := appleWebSubmitTwoFactorCode(t.Context(), session, fake.expected2FACode); err != nil {
			t.Fatalf("SMS 2FA failed: %v", err)
		}
	})
}

func TestAppleWebSessionCachePersistenceLockAndDESQuoting(t *testing.T) {
	cacheDir := t.TempDir()
	t.Setenv(appleWebAuthSessionDirEnv, cacheDir)
	t.Setenv(appleWebIDEnv, "")
	t.Setenv(appleWebPasswordEnv, "correct-horse-battery")

	fake := newFakeAppleAuthServer(t)
	fake.require2FA = true

	// Login via CLI helper using -two-factor-code-command.
	codeCmd := "echo " + fake.expected2FACode
	if err := publishAppleWebLogin(t.Context(), []string{
		"-apple-id", fake.expectedUser,
		"-two-factor-code-command", codeCmd,
	}, fake.clientOptions()); err != nil {
		t.Fatalf("publishAppleWebLogin failed: %v", err)
	}

	// Verify file permissions (0o600 on Unix) and no password stored on disk.
	sessionFile := filepath.Join(cacheDir, "session-"+appleWebAuthSessionKey(fake.expectedUser)+".json")
	info, err := os.Stat(sessionFile)
	if err != nil {
		t.Fatalf("session file missing: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("session file mode = %o, want 0600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(sessionFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), fake.expectedPassword) {
		t.Fatal("cached session file must never contain password")
	}

	// Reload from cache and verify DES trust cookie is quoted on outgoing requests.
	reloaded, err := loadAppleWebSession(t.Context(), "", fake.clientOptions())
	if err != nil {
		t.Fatalf("loadAppleWebSession failed: %v", err)
	}
	if reloaded.UserEmail != fake.expectedUser || reloaded.ProviderID != 101 {
		t.Fatalf("unexpected reloaded session: %+v", reloaded)
	}
	if !fake.sawQuotedDES {
		t.Fatal("expected DES trust cookie to be sent quoted after cache hydration")
	}

	// Provider selection refuses switch under -dry-run, then succeeds normally.
	if err := appleWebSelectProvider(t.Context(), reloaded, appleWebProviderSelection{
		PublicProviderID:  "TEAM202BBB",
		RefuseSwitchUnder: "-dry-run",
	}); err == nil || !strings.Contains(err.Error(), "-dry-run") {
		t.Fatalf("expected dry-run provider switch refusal, got %v", err)
	}
	if fake.providerSwitches != 0 {
		t.Fatalf("dry-run must not send provider switch, got %d", fake.providerSwitches)
	}
	if err := appleWebSelectProvider(t.Context(), reloaded, parseAppleProviderSelection("TEAM202BBB")); err != nil {
		t.Fatalf("selectProvider failed: %v", err)
	}
	if reloaded.ProviderID != 202 || fake.providerSwitches != 1 {
		t.Fatalf("expected provider 202 after switch, got %d (switches=%d)", reloaded.ProviderID, fake.providerSwitches)
	}

	// Developer Portal session bootstrap captures CSRF headers and team ID.
	webClient := newAppleWebClient(reloaded, fake.clientOptions().minRequestInterval)
	teamID, err := webClient.ensureDeveloperPortalSession(t.Context())
	if err != nil {
		t.Fatalf("ensureDeveloperPortalSession failed: %v", err)
	}
	if teamID != "TEAM101AAA" || webClient.developerCSRF != "portal-csrf-abc" || webClient.developerCSRFTS != "1700000000" {
		t.Fatalf("unexpected portal state: team=%q csrf=%q ts=%q", teamID, webClient.developerCSRF, webClient.developerCSRFTS)
	}

	// Logout clears cached sessions.
	removed, err := clearAppleWebSession(t.Context(), "")
	if err != nil || !removed {
		t.Fatalf("clearAppleWebSession = (%v, %v), want (true, nil)", removed, err)
	}
	if _, err := loadAppleWebSession(t.Context(), "", fake.clientOptions()); !errors.Is(err, errAppleWebSessionMissing) {
		t.Fatalf("after logout got %v, want errAppleWebSessionMissing", err)
	}

	// Expired session is detected cleanly and evicts stale cached cookies.
	if err := saveAppleWebAuthSession(t.Context(), reloaded); err != nil {
		t.Fatalf("re-save session failed: %v", err)
	}
	fake.mu.Lock()
	fake.sessionCookieValue = "rotated-token"
	fake.mu.Unlock()
	if _, err := loadAppleWebSession(t.Context(), "", fake.clientOptions()); !errors.Is(err, errAppleWebSessionExpired) {
		t.Fatalf("got %v, want errAppleWebSessionExpired", err)
	}
	if _, statErr := os.Stat(sessionFile); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expired session file should be cleaned up, stat err = %v", statErr)
	}
}
