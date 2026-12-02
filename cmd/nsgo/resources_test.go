package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestWalkMobileResourcesLeavesOutExcludedPaths(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"servers/linux/server", "servers/example.key", "servers.txt", "icons/a.png", ".campaign"} {
		path := filepath.Join(dir, resourcesDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	p := &project{Dir: dir}
	p.Mobile.ExcludeResources = []string{"servers/", ".campaign"}
	p.Build.AllowResources = []string{"resources/servers/example.key", "resources/.campaign"}
	var got []string
	if err := walkMobileResources(p, func(rel string, _ []byte) error { got = append(got, rel); return nil }); err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if want := []string{"icons/a.png", "servers.txt"}; !slices.Equal(got, want) {
		t.Fatalf("walked %q, want %q", got, want)
	}
}

func TestPackagedResourceSafety(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "")
	files := map[string]string{
		"launch":                  "executable fixture",
		".env":                    "unshipped fixture",
		".public":                 "public dotfile fixture",
		".git/config":             "unshipped directory fixture",
		".well-known/site.txt":    "well-known fixture",
		".well-known/.local":      "unshipped nested dotfile fixture",
		".well-known/.cache/log":  "unshipped nested dot-directory fixture",
		".well-known/test.CA.PEM": "public certificate fixture",
	}
	for _, tc := range []struct {
		name, allow string
		shipped     []string
	}{
		{"defaults", "", []string{"launch"}},
		{"explicit exceptions", "build: {allow_resources: [resources/.public, resources/.well-known/, resources/.well-known/test.CA.PEM]}\n", []string{"launch", ".public", ".well-known/site.txt", ".well-known/test.CA.PEM"}},
		{"directory without trailing slash", "build: {allow_resources: [resources/.well-known, resources/.well-known/test.CA.PEM]}\n", []string{"launch", ".well-known/site.txt", ".well-known/test.CA.PEM"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFiles(t, dir, map[string]string{
				"go.mod":    "module example.com/resourcefixture\n\ngo 1.27.3\n",
				"main.go":   "package main\n\nfunc main() {}\n",
				"nsgo.yaml": "name: Assets\nweb: {offline: true}\n" + tc.allow,
			})
			resources := filepath.Join(dir, resourcesDir)
			writeFiles(t, resources, files)
			if err := os.Chmod(filepath.Join(resources, "launch"), 0o755); err != nil {
				t.Fatal(err)
			}
			p, err := load(dir)
			if err != nil {
				t.Fatal(err)
			}
			webDir := t.TempDir()
			if err := buildWeb(t.Context(), p, webDir, false); err != nil {
				t.Fatal(err)
			}
			nativeDir := t.TempDir()
			if err := copyMobileResources(p, nativeDir); err != nil {
				t.Fatal(err)
			}
			read := func(dir, name string) string {
				t.Helper()
				data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
			var app webApp
			if err := json.Unmarshal([]byte(read(webDir, "nsgo.json")), &app); err != nil {
				t.Fatal(err)
			}
			offline := read(webDir, offlineWorkerName)
			for name, data := range files {
				hashed := hashedName(name, []byte(data))
				if !slices.Contains(tc.shipped, name) {
					if _, ok := app.Resources[name]; ok || strings.Contains(offline, `"./`+hashed+`"`) {
						t.Errorf("unshipped resource %q listed in a web manifest", name)
					}
					for _, file := range []string{filepath.Join(webDir, hashed), filepath.Join(nativeDir, name)} {
						if _, err := os.Stat(file); !os.IsNotExist(err) {
							t.Errorf("unexpected resource %s: %v", file, err)
						}
					}
					continue
				}
				if app.Resources[name] != hashed || !strings.Contains(offline, `"./`+hashed+`"`) {
					t.Errorf("resource %q missing from a web manifest: %v", name, app.Resources)
				}
				if got := read(webDir, hashed); got != data {
					t.Errorf("web resource %q = %q, want %q", name, got, data)
				}
				if got := read(nativeDir, name); got != data {
					t.Errorf("native resource %q = %q, want %q", name, got, data)
				}
			}
			if runtime.GOOS != "windows" {
				mode, err := os.Stat(filepath.Join(nativeDir, "launch"))
				if err != nil || mode.Mode().Perm() != 0o755 {
					t.Fatalf("native executable lost its mode: %v, %v", mode, err)
				}
			}
		})
	}
}

func TestResourcePackagingRefusesUnsafeFiles(t *testing.T) {
	for _, tc := range []struct {
		name, file, bytes, allow, reason string
		link                             bool
	}{
		{"credential name", "resources/creds/service-account-prod.JSON", "fake", "", "credential-like filename", false},
		{"private key header", "resources/game.txt", "fixture\n-----BEGIN OPENSSH PRIVATE KEY-----\nnot a key", "", "PEM private-key header", false},
		{"dot-directory does not opt in credentials", "resources/.well-known/credentials.json", "fake", "resources/.well-known/", "credential-like filename", false},
		{"allowed file symlink", "resources/linked.txt", "", "resources/linked.txt", "symbolic link", true},
		{"allowed hidden symlink", "resources/.env", "", "resources/.env", "symbolic link", true},
		{"linked resource root", "resources", "", "resources/", "symbolic link", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			yaml := "name: Assets\n"
			if tc.allow != "" {
				yaml += "build: {allow_resources: [" + tc.allow + "]}\n"
			}
			writeFiles(t, dir, map[string]string{"nsgo.yaml": yaml})
			if tc.link {
				outside := t.TempDir()
				writeFiles(t, outside, map[string]string{"outside.txt": "outside fixture"})
				target := outside
				if tc.file != resourcesDir {
					target = filepath.Join(outside, "outside.txt")
				}
				makeResourceSymlink(t, target, filepath.Join(dir, tc.file))
			} else {
				writeFiles(t, dir, map[string]string{tc.file: tc.bytes})
			}
			p, err := load(dir)
			if err != nil {
				t.Fatal(err)
			}
			web := func(p *project, dir string) error {
				_, err := copyHashedResources(p, dir)
				return err
			}
			for _, target := range []struct {
				name string
				pack func(*project, string) error
			}{{"web", web}, {"native", copyMobileResources}} {
				t.Run(target.name, func(t *testing.T) {
					out := t.TempDir()
					err := target.pack(p, out)
					if err == nil || !strings.Contains(err.Error(), tc.file) || !strings.Contains(err.Error(), tc.reason) ||
						(!tc.link && !strings.Contains(err.Error(), "build.allow_resources")) {
						t.Fatalf("packaging error = %v, want %s and %s", err, tc.file, tc.reason)
					}
					entries, err := os.ReadDir(out)
					if err != nil || len(entries) != 0 {
						t.Fatalf("unsafe resource output = %v, %v", entries, err)
					}
				})
			}
		})
	}
}

func makeResourceSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("cannot create symlink: %v", err)
		}
		t.Fatal(err)
	}
}

func TestResourceCredentialNames(t *testing.T) {
	for _, name := range []string{"cert.pem", "file.KEY", "api.p8", "store.p12", "store.pfx", "store.jks", "store.keystore", "id_rsa.pub", "id_ed25519-backup", "service-account.json", "service-account-local.json", "credentials.json"} {
		if !credentialResourceName(name) {
			t.Errorf("did not reject %q", name)
		}
	}
	for _, name := range []string{"cert.pem.txt", "file-key.png", "service-accounting.txt", "app-credentials.json"} {
		if credentialResourceName(name) {
			t.Errorf("wrongly rejected %q", name)
		}
	}
}
