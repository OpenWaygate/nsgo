package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPinnedDownload(t *testing.T) {
	const want = "the pinned release"
	for _, tc := range []struct {
		name     string
		statuses []int
		body     string
		calls    int32
		failure  string
	}{
		{"recovers", []int{618, 429}, want, 3, ""},
		{"truncated body", []int{-1}, want, 2, ""},
		{"exhausted", []int{503, 503, 503}, want, 3, "503"},
		{"not found", []int{404}, want, 1, "404"},
		{"not implemented", []int{501}, want, 1, "501"},
		{"wrong digest", nil, "not the pinned release", 1, "SHA-256"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv(downloadsDirEnv, dir)
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				i := int(calls.Add(1) - 1)
				if i < len(tc.statuses) {
					status := tc.statuses[i]
					if status == -1 {
						w.Header().Set("Content-Length", "100")
						io.WriteString(w, "incomplete")
					} else {
						w.WriteHeader(status)
					}
					return
				}
				io.WriteString(w, tc.body)
			}))
			defer server.Close()
			pin := pinned{name: "release", url: server.URL, sha256: fmt.Sprintf("%x", sha256.Sum256([]byte(want)))}
			path, err := pin.fetch(t.Context())
			if tc.failure == "" {
				if err != nil || path != filepath.Join(dir, pin.name) {
					t.Fatalf("fetch = %q, %v", path, err)
				}
				if data, err := os.ReadFile(path); err != nil || string(data) != want {
					t.Fatalf("cached data = %q, %v", data, err)
				}
				if cached, err := pin.fetch(t.Context()); err != nil || cached != path {
					t.Fatalf("second fetch = %q, %v", cached, err)
				}
			} else {
				if err == nil || path != "" || !strings.Contains(err.Error(), tc.failure) {
					t.Fatalf("fetch = %q, %v; want failure containing %q", path, err, tc.failure)
				}
				entries, err := os.ReadDir(dir)
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range entries {
					if e.Name() != pin.name+".lock" {
						t.Fatalf("failed download left unexpected cache entry %q (all: %v)", e.Name(), entries)
					}
				}
			}
			if got := calls.Load(); got != tc.calls {
				t.Errorf("requests = %d; want %d", got, tc.calls)
			}
		})
	}
}

func TestPinnedDownloadRejectsCorruptCache(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(downloadsDirEnv, dir)
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	pin := pinned{name: "release", url: server.URL, sha256: fmt.Sprintf("%x", sha256.Sum256([]byte("the pinned release")))}
	if err := os.WriteFile(filepath.Join(dir, pin.name), []byte("corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if path, err := pin.fetch(t.Context()); path != "" || err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("fetch with corrupt cache = %q, %v; want download failure", path, err)
	}
}

func TestPinnedDownloadCancellation(t *testing.T) {
	t.Setenv(downloadsDirEnv, t.TempDir())
	started := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	pin := pinned{name: "release", url: server.URL, sha256: "unused"}
	active, cancelActive := context.WithCancel(t.Context())
	defer cancelActive()
	done := make(chan error, 1)
	go func() {
		_, err := pin.fetch(active)
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first request did not start")
	}

	queued, cancelQueued := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancelQueued()
	queuedDone := make(chan error, 1)
	go func() {
		_, err := pin.fetch(queued)
		queuedDone <- err
	}()
	select {
	case err := <-queuedDone:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("waiting fetch = %v; want deadline exceeded", err)
		}
	case <-time.After(time.Second):
		t.Fatal("waiting fetch did not return while the active download held the cache")
	}
	cancelActive()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("active fetch = %v; want context cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("active fetch did not return after cancellation")
	}
}

func TestPinnedDownloadHTTPSAndRedirectPolicy(t *testing.T) {
	t.Run("rejects non-loopback http URL", func(t *testing.T) {
		t.Setenv(downloadsDirEnv, t.TempDir())
		pin := pinned{name: "release", url: "http://example.com/release.tar.gz", sha256: strings.Repeat("a", 64)}
		if _, err := pin.fetch(t.Context()); err == nil || !strings.Contains(err.Error(), "not https") {
			t.Fatalf("fetch non-loopback http = %v; want not https", err)
		}
	})

	t.Run("rejects non-http scheme", func(t *testing.T) {
		t.Setenv(downloadsDirEnv, t.TempDir())
		pin := pinned{name: "release", url: "file:///etc/passwd", sha256: strings.Repeat("a", 64)}
		if _, err := pin.fetch(t.Context()); err == nil || !strings.Contains(err.Error(), "not https") {
			t.Fatalf("fetch file:// = %v; want not https", err)
		}
	})

	t.Run("rejects https to http downgrade redirect", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv(downloadsDirEnv, dir)
		const body = "downgraded payload"
		var httpHits atomic.Int32
		plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpHits.Add(1)
			io.WriteString(w, body)
		}))
		defer plain.Close()

		var tlsHits atomic.Int32
		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tlsHits.Add(1)
			http.Redirect(w, r, plain.URL+"/payload", http.StatusFound)
		}))
		defer tlsSrv.Close()

		origTransport := pinnedTransport
		pinnedTransport = tlsSrv.Client().Transport
		t.Cleanup(func() { pinnedTransport = origTransport })

		pin := pinned{name: "release", url: tlsSrv.URL + "/start", sha256: fmt.Sprintf("%x", sha256.Sum256([]byte(body)))}
		if _, err := pin.fetch(t.Context()); err == nil || !strings.Contains(err.Error(), "redirected from https to http") {
			t.Fatalf("https->http redirect = %v; want downgrade rejection", err)
		}
		if got := tlsHits.Load(); got != 1 {
			t.Errorf("tls hits = %d; want 1 (no retries on policy violation)", got)
		}
		if got := httpHits.Load(); got != 0 {
			t.Errorf("http hits = %d; want 0", got)
		}
		if _, err := os.Stat(filepath.Join(dir, pin.name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("cache file should not exist after rejected redirect: %v", err)
		}
	})

	t.Run("allows https to https redirect", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv(downloadsDirEnv, dir)
		const body = "verified tls payload"
		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/start" {
				http.Redirect(w, r, "/final", http.StatusFound)
				return
			}
			io.WriteString(w, body)
		}))
		defer tlsSrv.Close()

		origTransport := pinnedTransport
		pinnedTransport = tlsSrv.Client().Transport
		t.Cleanup(func() { pinnedTransport = origTransport })

		pin := pinned{name: "release", url: tlsSrv.URL + "/start", sha256: fmt.Sprintf("%x", sha256.Sum256([]byte(body)))}
		gotPath, err := pin.fetch(t.Context())
		if err != nil {
			t.Fatalf("https->https redirect failed: %v", err)
		}
		if data, err := os.ReadFile(gotPath); err != nil || string(data) != body {
			t.Fatalf("cached body = %q, %v; want %q", data, err, body)
		}
	})

	t.Run("rejects excessive redirects", func(t *testing.T) {
		t.Setenv(downloadsDirEnv, t.TempDir())
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/loop", http.StatusFound)
		}))
		defer srv.Close()

		pin := pinned{name: "release", url: srv.URL + "/loop", sha256: strings.Repeat("b", 64)}
		if _, err := pin.fetch(t.Context()); err == nil || !strings.Contains(err.Error(), "10 redirects") {
			t.Fatalf("redirect loop = %v; want stopped after 10 redirects", err)
		}
	})
}

func TestPinnedDownloadMaxSizeCutoff(t *testing.T) {
	t.Run("rejects declared Content-Length over cap", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv(downloadsDirEnv, dir)
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			payload := bytes.Repeat([]byte("A"), 2048)
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			_, _ = w.Write(payload)
		}))
		defer srv.Close()

		pin := pinned{name: "release", url: srv.URL, sha256: strings.Repeat("c", 64), maxBytes: 1024}
		if _, err := pin.fetch(t.Context()); err == nil || !errors.Is(err, errPinnedSizeExceeded) {
			t.Fatalf("oversized Content-Length = %v; want errPinnedSizeExceeded", err)
		}
		if got := calls.Load(); got != 1 {
			t.Errorf("calls = %d; want 1", got)
		}
		if _, err := os.Stat(filepath.Join(dir, pin.name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("oversized download left cache file: %v", err)
		}
	})

	t.Run("cuts off chunked stream over cap", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv(downloadsDirEnv, dir)
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			// Flush header with no Content-Length so transfer is chunked.
			flusher, _ := w.(http.Flusher)
			chunk := bytes.Repeat([]byte("B"), 512)
			for range 16 {
				if _, err := w.Write(chunk); err != nil {
					return
				}
				if flusher != nil {
					flusher.Flush()
				}
			}
		}))
		defer srv.Close()

		pin := pinned{name: "release", url: srv.URL, sha256: strings.Repeat("d", 64), maxBytes: 1024}
		if _, err := pin.fetch(t.Context()); err == nil || !errors.Is(err, errPinnedSizeExceeded) {
			t.Fatalf("oversized chunked stream = %v; want errPinnedSizeExceeded", err)
		}
		if got := calls.Load(); got != 1 {
			t.Errorf("calls = %d; want 1", got)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Name() != pin.name+".lock" {
				t.Fatalf("oversized stream left unexpected file %q", e.Name())
			}
		}
	})

	t.Run("replaces oversized cached file", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv(downloadsDirEnv, dir)
		const good = "small good payload"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, good)
		}))
		defer srv.Close()

		pin := pinned{name: "release", url: srv.URL, sha256: fmt.Sprintf("%x", sha256.Sum256([]byte(good))), maxBytes: 64}
		if err := os.WriteFile(filepath.Join(dir, pin.name), bytes.Repeat([]byte("X"), 256), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := pin.fetch(t.Context())
		if err != nil {
			t.Fatalf("fetch after oversized cache = %v", err)
		}
		if data, err := os.ReadFile(got); err != nil || string(data) != good {
			t.Fatalf("replaced cache = %q, %v; want %q", data, err, good)
		}
	})
}

func TestPinnedDownloadAttemptTimeout(t *testing.T) {
	t.Setenv(downloadsDirEnv, t.TempDir())
	origTimeout := pinnedFetchTimeout
	pinnedFetchTimeout = 80 * time.Millisecond
	t.Cleanup(func() { pinnedFetchTimeout = origTimeout })

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		<-r.Context().Done()
	}))
	defer srv.Close()

	pin := pinned{name: "release", url: srv.URL, sha256: strings.Repeat("e", 64)}
	if _, err := pin.fetch(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stalled download = %v; want context.DeadlineExceeded", err)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("stalled download calls = %d; want 1", got)
	}
}

func TestHelperPinnedFetch(t *testing.T) {
	if os.Getenv("NSGO_TEST_HELPER_PINNED_FETCH") != "1" {
		return
	}
	pin := pinned{
		name:     os.Getenv("NSGO_TEST_PIN_NAME"),
		url:      os.Getenv("NSGO_TEST_PIN_URL"),
		sha256:   os.Getenv("NSGO_TEST_PIN_SHA"),
		maxBytes: 1 << 20,
	}
	path, err := pin.fetch(t.Context())
	if err != nil {
		t.Fatalf("helper pinned.fetch: %v", err)
	}
	fmt.Printf("PINNED_PATH=%s\n", path)
}

func TestPinnedDownloadMultiProcessConcurrency(t *testing.T) {
	dir := t.TempDir()
	payload := bytes.Repeat([]byte("pinned-multiprocess-payload-"), 128)
	sum := fmt.Sprintf("%x", sha256.Sum256(payload))

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(80 * time.Millisecond)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	const workers = 4
	var wg sync.WaitGroup
	errs := make([]error, workers)
	outs := make([]string, workers)
	for i := range workers {
		wg.Go(func() {
			cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestHelperPinnedFetch$", "-test.v")
			cmd.Env = append(os.Environ(),
				"NSGO_TEST_HELPER_PINNED_FETCH=1",
				downloadsDirEnv+"="+dir,
				"NSGO_TEST_PIN_NAME=shared.bin",
				"NSGO_TEST_PIN_URL="+srv.URL,
				"NSGO_TEST_PIN_SHA="+sum,
			)
			out, err := cmd.CombinedOutput()
			outs[i] = string(out)
			errs[i] = err
		})
	}
	wg.Wait()

	wantLine := "PINNED_PATH=" + filepath.Join(dir, "shared.bin")
	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v\n%s", i, errs[i], outs[i])
		}
		if !strings.Contains(outs[i], wantLine) {
			t.Fatalf("worker %d output missing %q:\n%s", i, wantLine, outs[i])
		}
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("concurrent multi-process HTTP calls = %d; want 1", got)
	}
	data, err := os.ReadFile(filepath.Join(dir, "shared.bin"))
	if err != nil || !bytes.Equal(data, payload) {
		t.Fatalf("final cached file mismatch: len=%d err=%v", len(data), err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "shared.bin" && e.Name() != "shared.bin.lock" {
			t.Errorf("leftover temp/unexpected entry %q", e.Name())
		}
	}
}

func TestHelperSparkleUnpack(t *testing.T) {
	if os.Getenv("NSGO_TEST_HELPER_SPARKLE") != "1" {
		return
	}
	orig := sparkleRelease
	sparkleRelease = pinned{
		name:     os.Getenv("NSGO_TEST_SPARKLE_NAME"),
		url:      os.Getenv("NSGO_TEST_SPARKLE_URL"),
		sha256:   os.Getenv("NSGO_TEST_SPARKLE_SHA"),
		maxBytes: 1 << 20,
	}
	defer func() { sparkleRelease = orig }()

	marker := os.Getenv("NSGO_TEST_SPARKLE_MARKER")
	ctx := withProcessRunner(t, func(_ context.Context, cmd processCommand) ([]byte, error) {
		if cmd.name != "tar" {
			return nil, fmt.Errorf("unexpected command %s", cmd.name)
		}
		// tar -xJf <archive> -C <tmp> ./Sparkle.framework
		tmpDir := cmd.args[3]
		time.Sleep(60 * time.Millisecond)
		if marker != "" {
			f, err := os.OpenFile(marker, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				return nil, err
			}
			_, _ = f.WriteString("x\n")
			_ = f.Close()
		}
		fw := filepath.Join(tmpDir, "Sparkle.framework")
		if err := os.MkdirAll(fw, 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(fw, "Sparkle"), []byte("sparkle-binary-"+sparkleRelease.shortDigest()), 0o755); err != nil {
			return nil, err
		}
		return nil, nil
	})

	fw, err := sparkleFramework(ctx)
	if err != nil {
		t.Fatalf("helper sparkleFramework: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(fw, "Sparkle"))
	if err != nil || string(data) != "sparkle-binary-"+sparkleRelease.shortDigest() {
		t.Fatalf("unpacked Sparkle binary = %q, %v", data, err)
	}
	fmt.Printf("SPARKLE_FRAMEWORK=%s\n", fw)
}

func TestSparkleFrameworkVersioningRecoveryAndMultiProcess(t *testing.T) {
	t.Run("version bump resolves to new digest-keyed cache directory", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv(downloadsDirEnv, dir)

		v1Archive := []byte("sparkle-archive-v1")
		v2Archive := []byte("sparkle-archive-v2")
		v1SHA := fmt.Sprintf("%x", sha256.Sum256(v1Archive))
		v2SHA := fmt.Sprintf("%x", sha256.Sum256(v2Archive))

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1":
				_, _ = w.Write(v1Archive)
			case "/v2":
				_, _ = w.Write(v2Archive)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		var tarCalls atomic.Int32
		ctx := withProcessRunner(t, func(_ context.Context, cmd processCommand) ([]byte, error) {
			if cmd.name != "tar" {
				return nil, fmt.Errorf("unexpected command %s", cmd.name)
			}
			tarCalls.Add(1)
			archiveBytes, err := os.ReadFile(cmd.args[1])
			if err != nil {
				return nil, err
			}
			fw := filepath.Join(cmd.args[3], "Sparkle.framework")
			if err := os.MkdirAll(fw, 0o755); err != nil {
				return nil, err
			}
			return nil, os.WriteFile(filepath.Join(fw, "Sparkle"), archiveBytes, 0o755)
		})

		orig := sparkleRelease
		t.Cleanup(func() { sparkleRelease = orig })

		sparkleRelease = pinned{name: "Sparkle.tar.xz", url: srv.URL + "/v1", sha256: v1SHA, maxBytes: 1 << 20}
		fw1, err := sparkleFramework(ctx)
		if err != nil {
			t.Fatalf("sparkleFramework v1: %v", err)
		}
		if !strings.Contains(fw1, "Sparkle-"+v1SHA[:16]) {
			t.Errorf("fw1 = %q; want digest-keyed dir %q", fw1, "Sparkle-"+v1SHA[:16])
		}
		// Cache hit must not invoke tar again.
		fw1Again, err := sparkleFramework(ctx)
		if err != nil || fw1Again != fw1 {
			t.Fatalf("sparkleFramework v1 cache hit = %q, %v", fw1Again, err)
		}
		if got := tarCalls.Load(); got != 1 {
			t.Errorf("tar calls after v1 cache hit = %d; want 1", got)
		}

		// Bump SHA-256 (even with the same archive name): must resolve to a new cache directory.
		sparkleRelease = pinned{name: "Sparkle.tar.xz", url: srv.URL + "/v2", sha256: v2SHA, maxBytes: 1 << 20}
		fw2, err := sparkleFramework(ctx)
		if err != nil {
			t.Fatalf("sparkleFramework v2: %v", err)
		}
		if fw2 == fw1 || !strings.Contains(fw2, "Sparkle-"+v2SHA[:16]) {
			t.Fatalf("fw2 = %q (fw1=%q); want new digest-keyed dir %q", fw2, fw1, "Sparkle-"+v2SHA[:16])
		}
		if data, err := os.ReadFile(filepath.Join(fw2, "Sparkle")); err != nil || !bytes.Equal(data, v2Archive) {
			t.Fatalf("fw2 Sparkle = %q, %v; want %q", data, err, v2Archive)
		}
		// v1 directory remains intact for any concurrent consumer.
		if data, err := os.ReadFile(filepath.Join(fw1, "Sparkle")); err != nil || !bytes.Equal(data, v1Archive) {
			t.Fatalf("fw1 Sparkle disturbed = %q, %v", data, err)
		}
	})

	t.Run("recovers from partial or corrupt unpack directory", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv(downloadsDirEnv, dir)

		archive := []byte("sparkle-archive-recovery")
		sum := fmt.Sprintf("%x", sha256.Sum256(archive))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(archive)
		}))
		defer srv.Close()

		orig := sparkleRelease
		t.Cleanup(func() { sparkleRelease = orig })
		sparkleRelease = pinned{name: "Sparkle.tar.xz", url: srv.URL, sha256: sum, maxBytes: 1 << 20}

		// Seed a corrupt partial directory (missing .nsgo-ready and Sparkle binary).
		corruptDir := filepath.Join(dir, "Sparkle-"+sum[:16])
		if err := os.MkdirAll(filepath.Join(corruptDir, "Sparkle.framework"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(corruptDir, "Sparkle.framework", "partial"), []byte("junk"), 0o644); err != nil {
			t.Fatal(err)
		}

		ctx := withProcessRunner(t, func(_ context.Context, cmd processCommand) ([]byte, error) {
			fw := filepath.Join(cmd.args[3], "Sparkle.framework")
			if err := os.MkdirAll(fw, 0o755); err != nil {
				return nil, err
			}
			return nil, os.WriteFile(filepath.Join(fw, "Sparkle"), []byte("recovered-sparkle"), 0o755)
		})
		fw, err := sparkleFramework(ctx)
		if err != nil {
			t.Fatalf("sparkleFramework recovery: %v", err)
		}
		if data, err := os.ReadFile(filepath.Join(fw, "Sparkle")); err != nil || string(data) != "recovered-sparkle" {
			t.Fatalf("recovered Sparkle = %q, %v", data, err)
		}
		if _, err := os.Stat(filepath.Join(fw, "partial")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("corrupt leftover file survived recovery: %v", err)
		}
	})

	t.Run("multi-process concurrent unpacks without tearing", func(t *testing.T) {
		dir := t.TempDir()
		archive := []byte("sparkle-archive-concurrent")
		sum := fmt.Sprintf("%x", sha256.Sum256(archive))
		marker := filepath.Join(t.TempDir(), "tar-invocations.log")

		var httpCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpCalls.Add(1)
			time.Sleep(40 * time.Millisecond)
			_, _ = w.Write(archive)
		}))
		defer srv.Close()

		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}

		const workers = 4
		var wg sync.WaitGroup
		errs := make([]error, workers)
		outs := make([]string, workers)
		for i := range workers {
			wg.Go(func() {
				cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestHelperSparkleUnpack$", "-test.v")
				cmd.Env = append(os.Environ(),
					"NSGO_TEST_HELPER_SPARKLE=1",
					downloadsDirEnv+"="+dir,
					"NSGO_TEST_SPARKLE_NAME=Sparkle-test.tar.xz",
					"NSGO_TEST_SPARKLE_URL="+srv.URL,
					"NSGO_TEST_SPARKLE_SHA="+sum,
					"NSGO_TEST_SPARKLE_MARKER="+marker,
				)
				out, err := cmd.CombinedOutput()
				outs[i] = string(out)
				errs[i] = err
			})
		}
		wg.Wait()

		wantFW := filepath.Join(dir, "Sparkle-"+sum[:16], "Sparkle.framework")
		for i := range workers {
			if errs[i] != nil {
				t.Fatalf("worker %d failed: %v\n%s", i, errs[i], outs[i])
			}
			if !strings.Contains(outs[i], "SPARKLE_FRAMEWORK="+wantFW) {
				t.Fatalf("worker %d missing %q:\n%s", i, wantFW, outs[i])
			}
		}
		if got := httpCalls.Load(); got != 1 {
			t.Errorf("HTTP calls = %d; want 1", got)
		}
		tarLog, err := os.ReadFile(marker)
		if err != nil {
			t.Fatalf("read tar marker: %v", err)
		}
		if lines := strings.Count(string(tarLog), "\n"); lines != 1 {
			t.Errorf("tar unpack ran %d times across %d processes; want 1", lines, workers)
		}
	})
}

func TestAppImageUsesSeededPinnedRuntime(t *testing.T) {
	cache := t.TempDir()
	t.Setenv(downloadsDirEnv, cache)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.NotFound(w, r)
	}))
	defer server.Close()
	runtime := appImageELFFixture(elf.EM_X86_64, 1024)
	original := appImageRuntimes["amd64"]
	appImageRuntimes["amd64"] = pinned{name: original.name, url: server.URL, sha256: fmt.Sprintf("%x", sha256.Sum256(runtime)), maxBytes: original.maxBytes}
	t.Cleanup(func() { appImageRuntimes["amd64"] = original })
	if err := os.WriteFile(filepath.Join(cache, original.name), runtime, 0o644); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	p := &project{Name: "Hello", ID: "dev.example.hello", Version: "1.0.0", Dir: dir}
	p.Releases.GitHub = "example/hello"
	update := ""
	p.Linux.AppImageUpdate = &update
	for _, name := range []string{p.Name, p.ID + ".desktop"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("fixture"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	image, _, err := buildAppImage(t.Context(), p, dir, "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(image); err != nil || !bytes.HasPrefix(data, runtime) || !bytes.HasPrefix(data[len(runtime):], []byte("hsqs")) {
		t.Fatalf("AppImage did not package the seeded runtime followed by SquashFS: %v", err)
	}
	if got := calls.Load(); got != 0 {
		t.Errorf("AppImage issued %d network requests with a verified runtime in the override directory", got)
	}
}
