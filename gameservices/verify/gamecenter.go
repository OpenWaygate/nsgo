// Package verify verifies platform game service identity proofs on an app's
// server: Apple Game Center identity verification signatures and Google Play
// Games Services server authorization codes. It depends only on the Go
// standard library so servers can import it without NSGo's UI or platform
// packages.
package verify

import (
	"context"
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultMaxAge    = 10 * time.Minute
	defaultClockSkew = 1 * time.Minute
	defaultCertTTL   = 1 * time.Hour
	defaultTimeout   = 10 * time.Second
	maxCertBytes     = 64 << 10
	maxCachedCerts   = 64
)

// Sentinel errors returned by package verify.
var (
	// ErrInvalidProof reports a malformed or incomplete identity proof.
	ErrInvalidProof = errors.New("verify: invalid identity proof")
	// ErrInvalidPublicKeyURL reports a public key URL that is not an HTTPS Apple Game Center host (*.gc.apple.com).
	ErrInvalidPublicKeyURL = errors.New("verify: invalid Apple public key URL")
	// ErrBundleIDMismatch reports a proof whose BundleID is not in the verifier's allowed list.
	ErrBundleIDMismatch = errors.New("verify: bundle ID does not match")
	// ErrExpiredProof reports a proof whose timestamp is outside the allowed age or clock skew.
	ErrExpiredProof = errors.New("verify: identity proof timestamp expired")
	// ErrInvalidCertificate reports a signing certificate that cannot be parsed, is expired, or fails chain verification.
	ErrInvalidCertificate = errors.New("verify: invalid signing certificate")
	// ErrInvalidSignature reports a cryptographic signature verification failure.
	ErrInvalidSignature = errors.New("verify: invalid signature")
)

// GameCenterProof holds the fields returned by gameservices.IdentityProof on
// Apple platforms.
type GameCenterProof struct {
	PublicKeyURL string `json:"public_key_url"`
	Signature    []byte `json:"signature"`
	Salt         []byte `json:"salt"`
	Timestamp    uint64 `json:"timestamp"`
	TeamPlayerID string `json:"team_player_id"`
	BundleID     string `json:"bundle_id"`
}

// GameCenterPayload constructs the byte sequence GameKit signs for
// GKLocalPlayer.fetchItemsForIdentityVerificationSignature:
// UTF-8(teamPlayerID) || UTF-8(bundleID) || big-endian uint64(timestamp) || salt.
func GameCenterPayload(teamPlayerID, bundleID string, timestamp uint64, salt []byte) []byte {
	buf := make([]byte, 0, len(teamPlayerID)+len(bundleID)+8+len(salt))
	buf = append(buf, teamPlayerID...)
	buf = append(buf, bundleID...)
	buf = binary.BigEndian.AppendUint64(buf, timestamp)
	buf = append(buf, salt...)
	return buf
}

// ValidateApplePublicKeyURL checks that rawURL is an HTTPS URL on an Apple
// Game Center host (*.gc.apple.com, such as static.gc.apple.com) without
// userinfo, query, fragment, or a non-standard port.
func ValidateApplePublicKeyURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(rawURL)
	if err != nil || !u.IsAbs() {
		return nil, ErrInvalidPublicKeyURL
	}
	if !strings.EqualFold(u.Scheme, "https") || u.User != nil {
		return nil, ErrInvalidPublicKeyURL
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	prefix, ok := strings.CutSuffix(host, ".gc.apple.com")
	if !ok || !isValidHostPrefix(prefix) {
		return nil, ErrInvalidPublicKeyURL
	}
	if port := u.Port(); port != "" && port != "443" {
		return nil, ErrInvalidPublicKeyURL
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, ErrInvalidPublicKeyURL
	}
	return u, nil
}

func isValidHostPrefix(prefix string) bool {
	if prefix == "" {
		return false
	}
	for label := range strings.SplitSeq(prefix, ".") {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
				return false
			}
		}
	}
	return true
}

func isAppleSigningCertificate(cert *x509.Certificate) bool {
	for _, org := range cert.Subject.Organization {
		if org == "Apple Inc." || org == "Apple, Inc." {
			return true
		}
	}
	return false
}

type cachedCert struct {
	cert    *x509.Certificate
	expires time.Time
}

// GameCenterVerifier verifies Apple Game Center identity proofs and caches
// downloaded signing certificates in memory. BundleIDs must contain at least
// one non-blank app bundle identifier; all other fields have safe defaults
// (10-minute max proof age, 1-minute future clock skew, HTTPS *.gc.apple.com
// URL check, embedded Game Center X.509 chain verification, and a 10-second
// HTTP timeout).
type GameCenterVerifier struct {
	// BundleIDs restricts accepted proofs to these app bundle identifiers.
	// At least one non-blank bundle ID is required; Verify and
	// VerifyWithCertificate fail closed when BundleIDs is empty or contains a
	// blank entry.
	BundleIDs []string

	// MaxAge is the maximum age of proof.Timestamp relative to Now.
	// Zero uses 10 minutes; a negative value disables timestamp age checks.
	MaxAge time.Duration

	// ClockSkew is the maximum allowed future skew for proof.Timestamp.
	// Zero uses 1 minute; a negative value sets zero future skew.
	ClockSkew time.Duration

	// HTTPClient downloads public key certificates. Zero uses a client with a
	// 10-second timeout.
	HTTPClient *http.Client

	// Roots overrides the embedded Game Center trust roots used by
	// x509.Certificate.Verify. When nil, the verifier anchors certificates to
	// GameCenterRootCertPool and requires the leaf certificate subject
	// organization to identify Apple Inc.
	Roots *x509.CertPool

	// Intermediates supplies intermediate CA certificates for
	// x509.Certificate.Verify. When both Roots and Intermediates are nil, the
	// verifier supplies GameCenterIntermediateCertPool so single-leaf
	// certificates from static.gc.apple.com verify offline.
	Intermediates *x509.CertPool

	// FetchCertificate overrides certificate downloading and caching when
	// non-nil.
	FetchCertificate func(ctx context.Context, publicKeyURL string) (*x509.Certificate, error)

	// AllowPublicKeyURL overrides ValidateApplePublicKeyURL when non-nil
	// (useful for tests against a local httptest server).
	AllowPublicKeyURL func(rawURL string) error

	// Now returns the current time. Zero uses time.Now.
	Now func() time.Time

	mu    sync.RWMutex
	certs map[string]cachedCert
}

// Verify checks proof's fields, bundle ID, timestamp freshness, public key URL
// and cryptographic signature against Apple's signing certificate.
func (v *GameCenterVerifier) Verify(ctx context.Context, proof GameCenterProof) error {
	if err := v.validateConfig(); err != nil {
		return err
	}
	if proof.PublicKeyURL == "" {
		return fmt.Errorf("%w: public_key_url is required", ErrInvalidProof)
	}
	if err := v.validateProofMeta(proof); err != nil {
		return err
	}
	if err := v.allowURL(proof.PublicKeyURL); err != nil {
		return err
	}
	cert, err := v.certificate(ctx, proof.PublicKeyURL)
	if err != nil {
		return err
	}
	return v.verifySignature(proof, cert)
}

// VerifyWithCertificate checks proof's fields, bundle ID, timestamp freshness
// and cryptographic signature using cert without downloading PublicKeyURL.
func (v *GameCenterVerifier) VerifyWithCertificate(proof GameCenterProof, cert *x509.Certificate) error {
	if err := v.validateConfig(); err != nil {
		return err
	}
	if err := v.validateProofMeta(proof); err != nil {
		return err
	}
	return v.verifySignature(proof, cert)
}

func (v *GameCenterVerifier) validateConfig() error {
	if v == nil || len(v.BundleIDs) == 0 {
		return errors.New("verify: Game Center BundleIDs must contain at least one bundle ID")
	}
	for _, id := range v.BundleIDs {
		if strings.TrimSpace(id) == "" {
			return errors.New("verify: Game Center BundleIDs must not contain blank entries")
		}
	}
	return nil
}

func (v *GameCenterVerifier) now() time.Time {
	if v != nil && v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

func (v *GameCenterVerifier) allowURL(rawURL string) error {
	if v != nil && v.AllowPublicKeyURL != nil {
		if err := v.AllowPublicKeyURL(rawURL); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidPublicKeyURL, err)
		}
		return nil
	}
	_, err := ValidateApplePublicKeyURL(rawURL)
	return err
}

func (v *GameCenterVerifier) validateProofMeta(proof GameCenterProof) error {
	if proof.TeamPlayerID == "" || proof.BundleID == "" || len(proof.Signature) == 0 || len(proof.Salt) == 0 || proof.Timestamp == 0 {
		return ErrInvalidProof
	}
	if !slices.Contains(v.BundleIDs, proof.BundleID) {
		return fmt.Errorf("%w: %q", ErrBundleIDMismatch, proof.BundleID)
	}
	if v.MaxAge < 0 {
		return nil
	}
	if proof.Timestamp > math.MaxInt64 {
		return ErrExpiredProof
	}
	maxAge := v.MaxAge
	if maxAge == 0 {
		maxAge = defaultMaxAge
	}
	skew := v.ClockSkew
	if skew == 0 {
		skew = defaultClockSkew
	} else if skew < 0 {
		skew = 0
	}
	now := v.now()
	issued := time.UnixMilli(int64(proof.Timestamp))
	if now.Sub(issued) > maxAge || issued.Sub(now) > skew {
		return ErrExpiredProof
	}
	return nil
}

func (v *GameCenterVerifier) verifySignature(proof GameCenterProof, cert *x509.Certificate) error {
	if cert == nil {
		return fmt.Errorf("%w: nil certificate", ErrInvalidCertificate)
	}
	now := v.now()
	if now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
		return fmt.Errorf("%w: certificate not valid at %s", ErrInvalidCertificate, now.UTC().Format(time.RFC3339))
	}
	roots := v.Roots
	intermediates := v.Intermediates
	usingDefaultRoots := roots == nil
	if usingDefaultRoots {
		roots = defaultGameCenterRoots()
		if intermediates == nil {
			intermediates = defaultGameCenterIntermediates()
		}
	}
	if _, err := cert.Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		CurrentTime:   now,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	}); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidCertificate, err)
	}
	if usingDefaultRoots && !isAppleSigningCertificate(cert) {
		return fmt.Errorf("%w: certificate subject does not identify Apple Inc.", ErrInvalidCertificate)
	}
	payload := GameCenterPayload(proof.TeamPlayerID, proof.BundleID, proof.Timestamp, proof.Salt)
	var algo x509.SignatureAlgorithm
	switch cert.PublicKey.(type) {
	case *rsa.PublicKey:
		algo = x509.SHA256WithRSA
	case *ecdsa.PublicKey:
		algo = x509.ECDSAWithSHA256
	default:
		return fmt.Errorf("%w: unsupported public key type %T", ErrInvalidCertificate, cert.PublicKey)
	}
	if err := cert.CheckSignature(algo, payload, proof.Signature); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidSignature, err)
	}
	return nil
}

func (v *GameCenterVerifier) certificate(ctx context.Context, publicKeyURL string) (*x509.Certificate, error) {
	if v.FetchCertificate != nil {
		cert, err := v.FetchCertificate(ctx, publicKeyURL)
		if err != nil {
			return nil, err
		}
		if cert == nil {
			return nil, fmt.Errorf("%w: nil certificate", ErrInvalidCertificate)
		}
		return cert, nil
	}
	now := v.now()
	v.mu.RLock()
	entry, ok := v.certs[publicKeyURL]
	v.mu.RUnlock()
	if ok && now.Before(entry.expires) && now.Before(entry.cert.NotAfter) {
		return entry.cert, nil
	}
	cert, ttl, err := v.downloadCertificate(ctx, publicKeyURL, now)
	if err != nil {
		return nil, err
	}
	if ttl > 0 {
		exp := now.Add(ttl)
		if cert.NotAfter.Before(exp) {
			exp = cert.NotAfter
		}
		if exp.After(now) {
			v.mu.Lock()
			if v.certs == nil {
				v.certs = map[string]cachedCert{}
			}
			maps.DeleteFunc(v.certs, func(_ string, existing cachedCert) bool {
				return !now.Before(existing.expires) || !now.Before(existing.cert.NotAfter)
			})
			if _, exists := v.certs[publicKeyURL]; !exists && len(v.certs) >= maxCachedCerts {
				var evictKey string
				var evictExp time.Time
				first := true
				for k, existing := range v.certs {
					if first || existing.expires.Before(evictExp) {
						evictKey = k
						evictExp = existing.expires
						first = false
					}
				}
				if !first {
					delete(v.certs, evictKey)
				}
			}
			v.certs[publicKeyURL] = cachedCert{cert: cert, expires: exp}
			v.mu.Unlock()
		}
	}
	return cert, nil
}

func (v *GameCenterVerifier) downloadCertificate(ctx context.Context, publicKeyURL string, now time.Time) (*x509.Certificate, time.Duration, error) {
	baseClient := v.HTTPClient
	if baseClient == nil {
		baseClient = &http.Client{Timeout: defaultTimeout}
	}
	client := *baseClient
	prevRedirect := baseClient.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := v.allowURL(req.URL.String()); err != nil {
			return err
		}
		if prevRedirect != nil {
			return prevRedirect(req, via)
		}
		if len(via) >= 5 {
			return errors.New("verify: stopped after 5 redirects")
		}
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, publicKeyURL, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %v", ErrInvalidPublicKeyURL, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("verify: fetch public key: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("verify: fetch public key: HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxCertBytes+1))
	if err != nil {
		return nil, 0, fmt.Errorf("verify: read public key: %w", err)
	}
	if len(raw) > maxCertBytes {
		return nil, 0, fmt.Errorf("%w: certificate exceeds %d bytes", ErrInvalidCertificate, maxCertBytes)
	}
	cert, err := parseCertificate(raw)
	if err != nil {
		return nil, 0, err
	}
	return cert, cacheTTL(resp.Header, now), nil
}

func parseCertificate(raw []byte) (*x509.Certificate, error) {
	if cert, err := x509.ParseCertificate(raw); err == nil {
		return cert, nil
	}
	if block, _ := pem.Decode(raw); block != nil {
		if cert, err := x509.ParseCertificate(block.Bytes); err == nil {
			return cert, nil
		}
	}
	return nil, fmt.Errorf("%w: malformed X.509 certificate", ErrInvalidCertificate)
}

func cacheTTL(h http.Header, now time.Time) time.Duration {
	cc := h.Get("Cache-Control")
	if cc != "" {
		for part := range strings.SplitSeq(cc, ",") {
			d := strings.TrimSpace(strings.ToLower(part))
			if d == "no-store" || d == "no-cache" {
				return 0
			}
			if val, ok := strings.CutPrefix(d, "max-age="); ok {
				if secs, err := strconv.ParseInt(strings.Trim(val, `"`), 10, 64); err == nil {
					if secs <= 0 {
						return 0
					}
					return time.Duration(secs) * time.Second
				}
			}
		}
	}
	if exp := h.Get("Expires"); exp != "" {
		if t, err := http.ParseTime(exp); err == nil {
			if d := t.Sub(now); d > 0 {
				return d
			}
			return 0
		}
	}
	return defaultCertTTL
}
