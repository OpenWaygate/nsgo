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
	"path/filepath"
	"strings"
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
			pin := pinned{"release", server.URL, fmt.Sprintf("%x", sha256.Sum256([]byte(want)))}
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
				if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
					t.Fatalf("failed download left cache entries: %v, %v", entries, err)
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
	pin := pinned{"release", server.URL, fmt.Sprintf("%x", sha256.Sum256([]byte("the pinned release")))}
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
	pin := pinned{"release", server.URL, "unused"}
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
	appImageRuntimes["amd64"] = pinned{original.name, server.URL, fmt.Sprintf("%x", sha256.Sum256(runtime))}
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
