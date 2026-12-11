package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/nsgo-dev/nsgo/internal/filelock"
)

type pinned struct {
	name     string
	url      string
	sha256   string
	maxBytes int64
}

const (
	downloadsDirEnv       = "NSGO_DOWNLOADS_DIR"
	defaultMaxPinnedBytes = 256 << 20
	pinnedConnectTimeout  = 30 * time.Second
	pinnedMaxRedirects    = 10
	unpackedReadyMarker   = ".nsgo-ready"
)

var (
	// pinnedFetchTimeout bounds a single download attempt; tests may lower it.
	pinnedFetchTimeout = 5 * time.Minute

	// pinnedTransport carries pinned supply-chain downloads; tests may replace
	// it to reach local TLS servers.
	pinnedTransport http.RoundTripper = defaultPinnedTransport()

	errPinnedSizeExceeded   = errors.New("pinned download exceeds size limit")
	errPinnedDigestMismatch = errors.New("pinned download digest mismatch")
)

func defaultPinnedTransport() *http.Transport {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.DialContext = (&net.Dialer{
		Timeout:   pinnedConnectTimeout,
		KeepAlive: 30 * time.Second,
	}).DialContext
	base.TLSHandshakeTimeout = pinnedConnectTimeout
	base.ResponseHeaderTimeout = pinnedConnectTimeout
	return base
}

func pinnedDownloadsDir() (string, error) {
	if dir := os.Getenv(downloadsDirEnv); dir != "" {
		return dir, nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cache, "nsgo", "downloads"), nil
}

func (r pinned) shortDigest() string {
	if len(r.sha256) >= 16 {
		return r.sha256[:16]
	}
	return r.sha256
}

func (r pinned) byteLimit() int64 {
	if r.maxBytes > 0 {
		return r.maxBytes
	}
	return defaultMaxPinnedBytes
}

func (r pinned) verifyFile(ctx context.Context, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	if fi.Size() > r.byteLimit() {
		return fmt.Errorf("%s exceeds maximum size of %d bytes: %w", r.name, r.byteLimit(), errPinnedSizeExceeded)
	}
	return r.copyVerified(ctx, nil, f)
}

func (r pinned) fetch(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if r.name == "" || r.name != filepath.Base(r.name) || r.name == "." || r.name == ".." {
		return "", fmt.Errorf("invalid pinned download name %q", r.name)
	}
	dir, err := pinnedDownloadsDir()
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, r.name)
	if err := r.verifyFile(ctx, path); err == nil {
		return path, nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	err = withFileLock(ctx, path+".lock", func() error {
		if err := r.verifyFile(ctx, path); err == nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		stage(ctx, "downloading %s", r.name)
		for attempt := 0; ; attempt++ {
			retry, err := r.download(ctx, path)
			if canceled := ctx.Err(); canceled != nil {
				return canceled
			}
			if err == nil {
				return nil
			}
			if !retry || attempt == 2 {
				return err
			}
			timer := time.NewTimer(100 * time.Millisecond << attempt)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	})
	if err != nil {
		return "", err
	}
	return path, nil
}

func checkPinnedURL(u *url.URL) error {
	if u == nil {
		return fmt.Errorf("invalid download URL")
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopbackHost(u.Hostname()) {
			return fmt.Errorf("download URL %s is not https", u.Redacted())
		}
	default:
		return fmt.Errorf("download URL %s is not https", u.Redacted())
	}
	if u.Hostname() == "" || u.User != nil {
		return fmt.Errorf("invalid download URL %s", u.Redacted())
	}
	return nil
}

func checkPinnedRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= pinnedMaxRedirects {
		return fmt.Errorf("stopped after %d redirects", pinnedMaxRedirects)
	}
	switch req.URL.Scheme {
	case "https":
	case "http":
		for _, prev := range via {
			if prev.URL.Scheme == "https" {
				return fmt.Errorf("redirected from https to http (%s)", req.URL.Redacted())
			}
		}
		if !isLoopbackHost(req.URL.Hostname()) {
			return fmt.Errorf("redirected to %s, which is not https", req.URL.Redacted())
		}
	default:
		return fmt.Errorf("redirected to %s, which is not https", req.URL.Redacted())
	}
	if req.URL.Hostname() == "" || req.URL.User != nil {
		return fmt.Errorf("redirected to invalid URL %s", req.URL.Redacted())
	}
	return nil
}

func (r pinned) download(ctx context.Context, path string) (retry bool, err error) {
	parsedURL, err := url.Parse(r.url)
	if err != nil {
		return false, err
	}
	if err := checkPinnedURL(parsedURL); err != nil {
		return false, err
	}
	attemptCtx, cancel := context.WithTimeout(ctx, pinnedFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, r.url, nil)
	if err != nil {
		return false, err
	}
	client := &http.Client{
		Transport:     pinnedTransport,
		CheckRedirect: checkPinnedRedirect,
	}
	resp, err := client.Do(req)
	if err != nil {
		if attemptCtx.Err() != nil {
			return false, err
		}
		return transientPinTransport(err), err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		switch resp.StatusCode {
		case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
			http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout,
			618: // GitHub's release CDN can return this transiently.
			retry = true
		}
		return retry, fmt.Errorf("%s answered %s", r.url, resp.Status)
	}
	limit := r.byteLimit()
	if resp.ContentLength > limit {
		return false, fmt.Errorf("%s exceeds maximum size of %d bytes: %w", r.name, limit, errPinnedSizeExceeded)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(dir, "."+r.name+".tmp-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	err = r.copyVerified(attemptCtx, tmp, resp.Body)
	closeErr := tmp.Close()
	if err != nil {
		if attemptCtx.Err() != nil || errors.Is(err, errPinnedSizeExceeded) || errors.Is(err, errPinnedDigestMismatch) {
			return false, err
		}
		// Filesystem failures from writing the temporary file are not transport errors.
		_, ok := errors.AsType[*os.PathError](err)
		return !ok && transientPinTransport(err), err
	}
	if closeErr != nil {
		return false, closeErr
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return false, filelock.ReplaceFile(tmp.Name(), path)
}

func (r pinned) copyVerified(ctx context.Context, dst io.Writer, src io.Reader) error {
	h := sha256.New()
	var out io.Writer = h
	if dst != nil {
		out = io.MultiWriter(dst, h)
	}
	limit := r.byteLimit()
	n, err := io.Copy(out, io.LimitReader(pinReader{ctx, src}, limit+1))
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if n > limit {
		return fmt.Errorf("%s exceeds maximum size of %d bytes: %w", r.name, limit, errPinnedSizeExceeded)
	}
	if fmt.Sprintf("%x", h.Sum(nil)) != r.sha256 {
		return fmt.Errorf("%s does not have the SHA-256 nsgo pins: %w", r.url, errPinnedDigestMismatch)
	}
	return nil
}

func isUnpackedCacheReady(dir, expectedSHA, requiredRel string) bool {
	marker, err := os.ReadFile(filepath.Join(dir, unpackedReadyMarker))
	if err != nil || strings.TrimSpace(string(marker)) != expectedSHA {
		return false
	}
	fi, err := os.Stat(filepath.Join(dir, requiredRel))
	return err == nil && fi.Mode().IsRegular()
}

// ensureUnpackedDir atomically unpacks an archive into content-addressed dir
// under a cross-process lock, without removing a valid published directory.
func ensureUnpackedDir(ctx context.Context, dir, expectedSHA, requiredRel, tmpPattern string, unpack func(tmpDir string) error) error {
	if isUnpackedCacheReady(dir, expectedSHA, requiredRel) {
		return nil
	}
	return withFileLock(ctx, dir+".lock", func() error {
		if isUnpackedCacheReady(dir, expectedSHA, requiredRel) {
			return nil
		}
		parent := filepath.Dir(dir)
		if err := os.MkdirAll(parent, 0o755); err != nil {
			return err
		}
		tmpDir, err := os.MkdirTemp(parent, tmpPattern)
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmpDir)
		if err := unpack(tmpDir); err != nil {
			return err
		}
		if fi, err := os.Stat(filepath.Join(tmpDir, requiredRel)); err != nil || !fi.Mode().IsRegular() {
			return fmt.Errorf("unpacked cache lacks %s", requiredRel)
		}
		if err := os.WriteFile(filepath.Join(tmpDir, unpackedReadyMarker), []byte(expectedSHA+"\n"), 0o644); err != nil {
			return err
		}
		if err := os.Rename(tmpDir, dir); err != nil {
			if isUnpackedCacheReady(dir, expectedSHA, requiredRel) {
				return nil
			}
			// A non-ready leftover occupies dir while we hold the exclusive lock;
			// move it aside before publishing tmpDir.
			if _, lerr := os.Lstat(dir); lerr == nil {
				broken := filepath.Join(parent, ".broken-"+filepath.Base(tmpDir))
				if moveErr := os.Rename(dir, broken); moveErr == nil {
					_ = os.RemoveAll(broken)
					if retryErr := os.Rename(tmpDir, dir); retryErr == nil {
						return nil
					} else {
						return retryErr
					}
				}
			}
			return err
		}
		return nil
	})
}

type pinReader struct {
	ctx context.Context
	src io.Reader
}

func (r pinReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(p)
}

func transientPinTransport(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	if runtime.GOOS == "windows" &&
		(errors.Is(err, syscall.Errno(10053)) || // WSAECONNABORTED
			errors.Is(err, syscall.Errno(10054)) || // WSAECONNRESET
			errors.Is(err, syscall.Errno(10061))) { // WSAECONNREFUSED
		return true
	}
	if dnsErr, ok := errors.AsType[*net.DNSError](err); ok && dnsErr.IsTemporary {
		return true
	}
	netErr, ok := errors.AsType[net.Error](err)
	return ok && netErr.Timeout()
}
