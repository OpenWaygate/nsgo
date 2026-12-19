package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nsgo-dev/nsgo/cmd/nsgo/apk"
	"github.com/nsgo-dev/nsgo/cmd/nsgo/playpreflight"
	androidruntime "github.com/nsgo-dev/nsgo/internal/platform/android/runtime"
)

func testELF64(align uint64) []byte {
	const (
		phOff  = 64
		phSize = 56
		ptLoad = 1
	)
	buf := make([]byte, phOff+phSize)
	copy(buf[0:4], []byte{0x7f, 'E', 'L', 'F'})
	buf[4] = 2 // ELF64
	buf[5] = 1 // little-endian
	binary.LittleEndian.PutUint64(buf[32:40], phOff)
	binary.LittleEndian.PutUint16(buf[54:56], phSize)
	binary.LittleEndian.PutUint16(buf[56:58], 1)
	binary.LittleEndian.PutUint32(buf[phOff:phOff+4], ptLoad)
	binary.LittleEndian.PutUint64(buf[phOff+48:phOff+56], align)
	return buf
}

func writeTestPlayBundle(t *testing.T, path string, m apk.Manifest, files []apk.File, key *apk.Key) *apk.Key {
	t.Helper()
	if key == nil {
		var err error
		key, err = apk.NewKey()
		if err != nil {
			t.Fatal(err)
		}
	}
	var buf bytes.Buffer
	if err := apk.WriteBundle(&buf, androidruntime.Manifest, m, files, key); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return key
}

func TestPlayPublishRefusesPreflightErrorsBeforeAnyRequest(t *testing.T) {
	t.Run("4kb-aligned-native-library", func(t *testing.T) {
		dir := t.TempDir()
		bundlePath := filepath.Join(dir, "bad-align.aab")
		writeTestPlayBundle(t, bundlePath, apk.Manifest{
			Package:     testPlayApp,
			Label:       "Example",
			VersionName: "1.0.0",
			VersionCode: 19,
		}, []apk.File{
			{Name: "lib/arm64-v8a/libfoo.so", Data: testELF64(4096)},
		}, nil)

		// mockPlay(t, nil) fails the test if ANY HTTP request is made.
		o := playPublishOptions{track: "internal", client: mockPlay(t, nil)}
		err := publishPlay(t.Context(), o, bundlePath)
		if err == nil {
			t.Fatal("expected publishPlay to refuse 4KB-aligned native library")
		}
		for _, want := range []string{"bad-align.aab", "base/lib/arm64-v8a/libfoo.so", "native-libs-16kb-alignment"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %q, want substring %q", err.Error(), want)
			}
		}
	})

	t.Run("debuggable-manifest", func(t *testing.T) {
		dir := t.TempDir()
		bundlePath := filepath.Join(dir, "debuggable.aab")
		writeTestPlayBundle(t, bundlePath, apk.Manifest{
			Package:     testPlayApp,
			Label:       "Example",
			VersionName: "1.0.0",
			VersionCode: 19,
			Debuggable:  true,
		}, []apk.File{
			{Name: "lib/arm64-v8a/libnsgo.so", Data: testELF64(65536)},
		}, nil)

		o := playPublishOptions{track: "internal", client: mockPlay(t, nil)}
		err := publishPlay(t.Context(), o, bundlePath)
		if err == nil {
			t.Fatal("expected publishPlay to refuse debuggable bundle")
		}
		for _, want := range []string{"debuggable.aab", "debuggable-true"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %q, want substring %q", err.Error(), want)
			}
		}
	})
}

func TestPlayPublishWarnsAndHonorsAcknowledgements(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"nsgo.yaml": `name: Example App
id: ` + testPlayApp + `
version: 1.2.3
compliance:
  google_play:
    acknowledged:
      restricted-read_media_images: "Approved gallery access declaration in Play Console"
`,
	})
	p, err := load(dir)
	if err != nil {
		t.Fatal(err)
	}
	bundlePath := filepath.Join(p.releaseDir(), p.releaseName("android_arm64", ".aab"))
	writeTestPlayBundle(t, bundlePath, apk.Manifest{
		Package:     testPlayApp,
		Label:       "Example App",
		VersionName: "1.2.3",
		VersionCode: 19,
		Cleartext:   true,
		Permissions: []string{"android.permission.READ_MEDIA_IMAGES"},
	}, []apk.File{
		{Name: "lib/arm64-v8a/libnsgo.so", Data: testELF64(65536)},
	}, nil)

	bundleBytes, err := os.ReadFile(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	symbolsBytes, err := extractBundleNativeSymbols(bytes.NewReader(bundleBytes), int64(len(bundleBytes)))
	if err != nil {
		t.Fatal(err)
	}
	const deobPath = "/upload" + testPlayEdit + "/apks/19/deobfuscationFiles/nativeCode?uploadType=media"
	o := playPublishOptions{
		track: "internal",
		client: mockPlay(t, []playExchange{
			{http.MethodPost, testPlayEdits, `{}`, `{"id":"edit1"}`, 0},
			{http.MethodGet, testPlayTrack, "", `{"track":"internal","releases":[{"versionCodes":["18"]}]}`, 0},
			{http.MethodPost, testPlayUpload, string(bundleBytes), `{"versionCode":19}`, 0},
			{http.MethodPost, deobPath, string(symbolsBytes), `{}`, 0},
			{http.MethodPut, testPlayTrack, `{"track":"internal","releases":[{"versionCodes":["19"],"status":"completed"}]}`, `{"track":"internal"}`, 0},
			{http.MethodPost, testPlayEdit + ":commit", "", `{"id":"edit1"}`, 0},
		}),
	}
	out := captureStderr(t, func() { err = publishPlay(t.Context(), o, dir) })
	if err != nil {
		t.Fatalf("publishPlay with acknowledged error + warning failed: %v", err)
	}
	if !strings.Contains(out, "cleartext-traffic") {
		t.Errorf("expected cleartext-traffic warning in stderr, got:\n%s", out)
	}
	if !strings.Contains(out, "restricted-read_media_images") {
		t.Errorf("expected acknowledged rule note in stderr, got:\n%s", out)
	}
}

func TestPublishPreflightOfflineCommands(t *testing.T) {
	dir := t.TempDir()
	cleanPath := filepath.Join(dir, "clean.aab")
	keyA := writeTestPlayBundle(t, cleanPath, apk.Manifest{
		Package:     testPlayApp,
		Label:       "Example",
		VersionName: "1.0.0",
		VersionCode: 10,
	}, []apk.File{
		{Name: "lib/arm64-v8a/libnsgo.so", Data: testELF64(65536)},
	}, nil)

	badPath := filepath.Join(dir, "bad.aab")
	writeTestPlayBundle(t, badPath, apk.Manifest{
		Package:     testPlayApp,
		Label:       "Example",
		VersionName: "1.0.0",
		VersionCode: 11,
		Debuggable:  true,
		Permissions: []string{"android.permission.READ_SMS"},
	}, []apk.File{
		{Name: "lib/arm64-v8a/libfoo.so", Data: testELF64(4096)},
	}, nil)

	t.Run("json-output-on-clean-bundle", func(t *testing.T) {
		var stdout bytes.Buffer
		err := runPublishPreflightCommand(t.Context(), []string{"-json", cleanPath}, &stdout, nil)
		if err != nil {
			t.Fatalf("preflight -json clean: %v", err)
		}
		var res playpreflight.Result
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			t.Fatalf("invalid JSON %q: %v", stdout.String(), err)
		}
		if !res.Passed || res.Package != testPlayApp {
			t.Fatalf("unexpected JSON result: %+v", res)
		}
	})

	t.Run("json-output-on-failing-bundle", func(t *testing.T) {
		var stdout bytes.Buffer
		err := runPublishPreflightCommand(t.Context(), []string{"-json", badPath}, &stdout, nil)
		if err == nil {
			t.Fatal("expected failure on bad.aab")
		}
		var res playpreflight.Result
		if jsonErr := json.Unmarshal(stdout.Bytes(), &res); jsonErr != nil {
			t.Fatalf("stdout must remain valid JSON on failure: %q (%v)", stdout.String(), jsonErr)
		}
		if res.Passed || res.Summary.Critical < 3 {
			t.Fatalf("expected >=3 critical findings (debuggable, 4KB, READ_SMS), got %+v", res.Summary)
		}
	})

	t.Run("subcommand-manifest-only", func(t *testing.T) {
		var stdout bytes.Buffer
		err := runPublishPreflightCommand(t.Context(), []string{"manifest", "-json", badPath}, &stdout, nil)
		if err == nil {
			t.Fatal("expected manifest failure on debuggable bundle")
		}
		var res playpreflight.Result
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		if len(res.Scanners) != 1 || res.Scanners[0] != "manifest" {
			t.Fatalf("scanners = %v, want [manifest]", res.Scanners)
		}
		for _, f := range res.Findings {
			if f.Scanner != "manifest" {
				t.Errorf("unexpected finding from scanner %q", f.Scanner)
			}
		}
	})

	t.Run("subcommand-permissions-only", func(t *testing.T) {
		var stdout bytes.Buffer
		err := runPublishPreflightCommand(t.Context(), []string{"permissions", "-json", badPath}, &stdout, nil)
		if err == nil {
			t.Fatal("expected permissions failure on READ_SMS bundle")
		}
		var res playpreflight.Result
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		if len(res.Scanners) != 1 || res.Scanners[0] != "permissions" {
			t.Fatalf("scanners = %v, want [permissions]", res.Scanners)
		}
	})

	t.Run("offline-signing-previous-comparison", func(t *testing.T) {
		sameKeyPath := filepath.Join(dir, "v2-same-key.aab")
		writeTestPlayBundle(t, sameKeyPath, apk.Manifest{
			Package:     testPlayApp,
			Label:       "Example",
			VersionName: "1.1.0",
			VersionCode: 12,
		}, nil, keyA)

		var stdout bytes.Buffer
		if err := runPublishPreflightCommand(t.Context(), []string{"signing", "-json", "-previous", cleanPath, sameKeyPath}, &stdout, nil); err != nil {
			t.Fatalf("same-key signing check failed: %v", err)
		}
		var sameRes playpreflight.SigningConsistencyResult
		if err := json.Unmarshal(stdout.Bytes(), &sameRes); err != nil {
			t.Fatal(err)
		}
		if !sameRes.Consistent {
			t.Fatalf("expected consistent=true: %+v", sameRes)
		}

		stdout.Reset()
		err := runPublishPreflightCommand(t.Context(), []string{"signing", "-json", "-previous", cleanPath, badPath}, &stdout, nil)
		if err == nil || !strings.Contains(err.Error(), "signing-certificate-mismatch") {
			t.Fatalf("different-key signing check = %v, want signing-certificate-mismatch", err)
		}
		var diffRes playpreflight.SigningConsistencyResult
		if err := json.Unmarshal(stdout.Bytes(), &diffRes); err != nil {
			t.Fatal(err)
		}
		if diffRes.Consistent {
			t.Fatalf("expected consistent=false: %+v", diffRes)
		}
	})

	t.Run("unknown-scanner-and-bad-fail-on", func(t *testing.T) {
		if err := runPublishPreflightCommand(t.Context(), []string{"-scanners", "bogus", cleanPath}, &bytes.Buffer{}, nil); err == nil || !strings.Contains(err.Error(), "unknown preflight scanner") {
			t.Fatalf("expected unknown scanner error, got %v", err)
		}
		if err := runPublishPreflightCommand(t.Context(), []string{"-fail-on", "bogus", cleanPath}, &bytes.Buffer{}, nil); err == nil || !strings.Contains(err.Error(), "invalid -fail-on") {
			t.Fatalf("expected invalid -fail-on error, got %v", err)
		}
	})
}

func TestPublishPreflightSigningOnline(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"nsgo.yaml": "name: Example\nid: " + testPlayApp + "\nversion: 1.0.0\n",
	})
	const (
		fpA         = "AA:BB:CC:DD"
		fpB         = "11:22:33:44"
		bundlesPath = testPlayEdit + "/bundles"
		genApks18   = "/androidpublisher/v3/applications/" + testPlayApp + "/generatedApks/18"
		genApks19   = "/androidpublisher/v3/applications/" + testPlayApp + "/generatedApks/19"
	)

	t.Run("consistent", func(t *testing.T) {
		c := mockPlay(t, []playExchange{
			{http.MethodPost, testPlayEdits, `{}`, `{"id":"edit1"}`, 0},
			{http.MethodGet, bundlesPath, "", `{"bundles":[{"versionCode":18},{"versionCode":19}]}`, 0},
			{http.MethodGet, genApks19, "", `{"generatedApks":[{"certificateSha256Fingerprint":"` + fpA + `"}]}`, 0},
			{http.MethodGet, genApks18, "", `{"generatedApks":[{"certificateSha256Fingerprint":"` + fpA + `"}]}`, 0},
			{http.MethodDelete, testPlayEdit, "", "", http.StatusNoContent},
		})
		var stdout bytes.Buffer
		if err := runPublishPreflightCommand(t.Context(), []string{"signing", "-json", dir}, &stdout, c); err != nil {
			t.Fatalf("consistent signing check failed: %v", err)
		}
		var res playpreflight.SigningConsistencyResult
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		if !res.Consistent || res.CurrentVersionCode != 19 || res.PreviousVersionCode != 18 {
			t.Fatalf("unexpected result: %+v", res)
		}
	})

	t.Run("mismatch", func(t *testing.T) {
		c := mockPlay(t, []playExchange{
			{http.MethodPost, testPlayEdits, `{}`, `{"id":"edit1"}`, 0},
			{http.MethodGet, bundlesPath, "", `{"bundles":[{"versionCode":18},{"versionCode":19}]}`, 0},
			{http.MethodGet, genApks19, "", `{"generatedApks":[{"certificateSha256Fingerprint":"` + fpB + `"}]}`, 0},
			{http.MethodGet, genApks18, "", `{"generatedApks":[{"certificateSha256Fingerprint":"` + fpA + `"}]}`, 0},
			{http.MethodDelete, testPlayEdit, "", "", http.StatusNoContent},
		})
		var stdout bytes.Buffer
		err := runPublishPreflightCommand(t.Context(), []string{"signing", "-json", dir}, &stdout, c)
		if err == nil || !strings.Contains(err.Error(), "signing-certificate-mismatch") {
			t.Fatalf("mismatch signing check = %v, want signing-certificate-mismatch", err)
		}
		var res playpreflight.SigningConsistencyResult
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		if res.Consistent {
			t.Fatalf("expected consistent=false: %+v", res)
		}
	})

	t.Run("first-release", func(t *testing.T) {
		c := mockPlay(t, []playExchange{
			{http.MethodPost, testPlayEdits, `{}`, `{"id":"edit1"}`, 0},
			{http.MethodGet, bundlesPath, "", `{"bundles":[{"versionCode":19}]}`, 0},
			{http.MethodGet, genApks19, "", `{"generatedApks":[{"certificateSha256Fingerprint":"` + fpA + `"}]}`, 0},
			{http.MethodDelete, testPlayEdit, "", "", http.StatusNoContent},
		})
		var stdout bytes.Buffer
		if err := runPublishPreflightCommand(t.Context(), []string{"signing", "-json", dir}, &stdout, c); err != nil {
			t.Fatalf("first-release signing check failed: %v", err)
		}
		var res playpreflight.SigningConsistencyResult
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		if !res.Consistent || !res.FirstRelease {
			t.Fatalf("unexpected first-release result: %+v", res)
		}
	})
}

func TestPublishPreflightCLIProcess(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	aabPath := filepath.Join(dir, "app.aab")
	writeTestPlayBundle(t, aabPath, apk.Manifest{
		Package:     testPlayApp,
		Label:       "Example",
		VersionName: "1.0.0",
		VersionCode: 10,
	}, []apk.File{
		{Name: "lib/arm64-v8a/libnsgo.so", Data: testELF64(65536)},
	}, nil)

	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestCLIProcess$", "--", "publish", "preflight", "-json", aabPath)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "NSGO_CLI_PROCESS=1", googlePlayServiceAccountEnvVar+"=")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("nsgo publish preflight -json failed: %v", err)
	}
	var res playpreflight.Result
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("invalid JSON from CLI: %q (%v)", string(out), err)
	}
	if !res.Passed {
		t.Fatalf("expected clean bundle to pass CLI preflight: %+v", res)
	}
}

func TestTemplateAppStoreAABPassesPreflight(t *testing.T) {
	if testing.Short() {
		t.Skip("builds an Android App Bundle with Go")
	}
	t.Parallel()
	appDir := filepath.Join(t.TempDir(), "Hello")
	if err := initApp(t.Context(), appDir, "Hello", "", "go"); err != nil {
		t.Fatal(err)
	}
	p, err := load(appDir)
	if err != nil {
		t.Fatal(err)
	}
	p.Build.Targets = []string{"android_arm64"}
	p.Updates.Channel = channelStore
	p.Release = true
	if err := buildAll(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	aabPath, _, err := playBundlePath(appDir)
	if err != nil {
		t.Fatal(err)
	}
	res, _, err := playpreflight.RunFile(aabPath, playpreflight.Config{
		File:             rel(aabPath),
		TargetSDKMinimum: androidPlayTargetSDK,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Passed {
		t.Fatalf("template app store AAB failed preflight: %v", playpreflight.FormatFailure(res))
	}
	if res.Summary.Critical != 0 || res.Summary.Error != 0 || res.Summary.Warning != 0 {
		t.Fatalf("template app store AAB had issues: summary=%+v findings=%+v", res.Summary, res.Findings)
	}
}
