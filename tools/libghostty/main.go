// Command libghostty builds libghostty-vt, Ghostty's terminal emulator as a library, for every target base/terminal runs on, desktops, iOS, tvOS and the browser, from Ghostty's sources at the commit it binds, and writes the themes that Ghostty ships. Run it on a Mac with Xcode, from the repository's root:
//
//	go run ./tools/libghostty
//
// It clones Ghostty into the user's cache, downloads the Zig its
// build.zig.zon asks for from ziglang.org and checks it against the
// index's SHA-256, and writes the libraries into
// base/terminal/internal/library/lib/<goos>-<goarch>/, which are
// committed, and base/terminal/ghostty_themes.go. With -themes it writes
// the themes alone, which needs no Zig.
package main

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

// commit is the commit of Ghostty base/terminal binds; change it with the
// binding (base/terminal/internal/vt) and run the command again.
const commit = "58deb5fb92503433c9da25047f9e7932b0ef1a2c"

// libDir is where the libraries go, by GOOS-GOARCH.
const libDir = "base/terminal/internal/library/lib"

type libraryTarget struct {
	goos, goarch, zig string
	// name is the library's file; built is where Zig puts it.
	name, built string
}

var targets = []libraryTarget{
	{"js", "wasm", "wasm32-freestanding", "ghostty-vt.wasm", "bin/ghostty-vt.wasm"},
	{"darwin", "arm64", "aarch64-macos", "libghostty-vt.dylib", "lib/libghostty-vt.dylib"},
	{"darwin", "amd64", "x86_64-macos", "libghostty-vt.dylib", "lib/libghostty-vt.dylib"},
	// The glibc of Debian 10 and Ubuntu 20.04, and later.
	{"linux", "amd64", "x86_64-linux-gnu.2.28", "libghostty-vt.so", "lib/libghostty-vt.so"},
	{"linux", "arm64", "aarch64-linux-gnu.2.28", "libghostty-vt.so", "lib/libghostty-vt.so"},
	// Android's bionic sysroot comes from the pinned NDK below; unlike the
	// desktop Linux builds, this is loaded from an APK's ABI directory.
	{"android", "arm64", "aarch64-linux-android", "libghostty-vt.so", "lib/libghostty-vt.so"},
	{"windows", "amd64", "x86_64-windows-gnu", "ghostty-vt.dll", "bin/ghostty-vt.dll"},
	{"windows", "arm64", "aarch64-windows-gnu", "ghostty-vt.dll", "bin/ghostty-vt.dll"},
	// iOS and tvOS builds are not embedded: the nsgo tool signs them into
	// apps as a framework and packages them into companion XCFrameworks.
	{"ios", "arm64", "aarch64-ios", "libghostty-vt.dylib", "lib/libghostty-vt.dylib"},
	{"iossimulator", "arm64", "aarch64-ios-simulator", "libghostty-vt.dylib", "lib/libghostty-vt.dylib"},
	{"iossimulator", "amd64", "x86_64-ios-simulator", "libghostty-vt.dylib", "lib/libghostty-vt.dylib"},
	{"ioscatalyst", "arm64", "aarch64-maccatalyst", "libghostty-vt.dylib", "lib/libghostty-vt.dylib"},
	{"ioscatalyst", "amd64", "x86_64-maccatalyst", "libghostty-vt.dylib", "lib/libghostty-vt.dylib"},
	{"tvos", "arm64", "aarch64-tvos", "libghostty-vt.dylib", "lib/libghostty-vt.dylib"},
	{"tvossimulator", "arm64", "aarch64-tvos-simulator", "libghostty-vt.dylib", "lib/libghostty-vt.dylib"},
	{"tvossimulator", "amd64", "x86_64-tvos-simulator", "libghostty-vt.dylib", "lib/libghostty-vt.dylib"},
}

func main() {
	log.SetFlags(0)
	src := flag.String("src", "", "a checkout of Ghostty at the commit (cloned into the user's cache when empty)")
	themes := flag.Bool("themes", false, "only write the themes")
	targetNames := flag.String("target", "all", "comma-separated library targets (goos-goarch), or all")
	flag.Parse()
	if _, err := os.Stat("base/terminal"); err != nil {
		log.Fatal("run it from the repository's root")
	}
	if *themes {
		writeThemes(*src)
		return
	}
	selected, err := selectTargets(*targetNames)
	if err != nil {
		log.Fatal(err)
	}
	if *src == "" {
		*src = checkout()
	}
	zig := zigFor(*src)
	buildLibraries(*src, zig, selected)
	writeThemes(*src)
}

func buildLibraries(src, zig string, selected []libraryTarget) {
	for _, t := range selected {
		prefix, err := os.MkdirTemp("", "libghostty-vt-")
		if err != nil {
			log.Fatal(err)
		}
		defer os.RemoveAll(prefix)
		log.Printf("building %s/%s", t.goos, t.goarch)
		optimize := "ReleaseFast"
		buildSource := src
		if t.goos == "js" {
			optimize = "ReleaseSmall"
			var cleanup func()
			buildSource, cleanup, err = wasmSource(src)
			if err != nil {
				log.Fatal(err)
			}
			defer cleanup()
		} else if t.goos == "tvos" || t.goos == "tvossimulator" {
			var cleanup func()
			buildSource, cleanup, err = tvosSource(src)
			if err != nil {
				log.Fatal(err)
			}
			defer cleanup()
		}
		args := []string{"build", "-Demit-lib-vt", "-Dtarget=" + t.zig, "-Doptimize=" + optimize, "-Dstrip=true", "--prefix", prefix}
		if t.goos == "android" {
			ndk := androidNDK()
			runEnv(buildSource, []string{"ANDROID_NDK_HOME=" + ndk}, zig, args...)
		} else {
			run(buildSource, zig, args...)
		}
		built := filepath.Join(prefix, t.built)
		if t.goos == "linux" || t.goos == "android" {
			// The build keeps the debug information of ELF libraries,
			// four fifths of them.
			built = stripELF(built)
		}
		dst := filepath.Join(libDir, t.goos+"-"+t.goarch, t.name)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			log.Fatal(err)
		}
		log.Printf("  %s %s", dst, copyFile(built, dst))
		if t.goos == "js" {
			if err := writeWasmLicense(buildSource, zig); err != nil {
				log.Fatal(err)
			}
		}
	}
}

// cacheDir is NSGo's directory in the user's cache.
func cacheDir() string {
	cache, err := os.UserCacheDir()
	if err != nil {
		log.Fatal(err)
	}
	return filepath.Join(cache, "nsgo")
}

// checkout returns a checkout of Ghostty at the commit in the user's
// cache, cloning or fetching it.
func checkout() string {
	dir := filepath.Join(cacheDir(), "ghostty-src")
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		run("", "git", "clone", "--filter=blob:none", "https://github.com/ghostty-org/ghostty", dir)
	} else {
		run(dir, "git", "fetch", "origin")
	}
	run(dir, "git", "checkout", "--detach", commit)
	return dir
}

// zigFor returns the zig command of the version Ghostty's build.zig.zon
// asks for: one on the PATH of that version, else the release from
// ziglang.org, downloaded once into the user's cache.
func zigFor(src string) string {
	zon, err := os.ReadFile(filepath.Join(src, "build.zig.zon"))
	if err != nil {
		log.Fatal(err)
	}
	m := regexp.MustCompile(`\.minimum_zig_version\s*=\s*"([^"]+)"`).FindSubmatch(zon)
	if m == nil {
		log.Fatal("build.zig.zon names no minimum_zig_version")
	}
	version := string(m[1])
	if out, err := exec.Command("zig", "version").Output(); err == nil && strings.TrimSpace(string(out)) == version {
		return "zig"
	}
	host := map[string]string{"arm64": "aarch64", "amd64": "x86_64"}[runtime.GOARCH] + "-" + map[string]string{"darwin": "macos"}[runtime.GOOS]
	dir := filepath.Join(cacheDir(), "zig-"+host+"-"+version)
	zig := filepath.Join(dir, "zig")
	if _, err := os.Stat(zig); err == nil {
		return zig
	}
	var index map[string]map[string]json.RawMessage
	if err := json.Unmarshal(fetch("https://ziglang.org/download/index.json"), &index); err != nil {
		log.Fatal(err)
	}
	var release struct {
		Tarball, Shasum string
	}
	if err := json.Unmarshal(index[version][host], &release); err != nil || release.Tarball == "" {
		log.Fatalf("ziglang.org has no Zig %s for %s", version, host)
	}
	log.Printf("downloading %s", release.Tarball)
	data := fetch(release.Tarball)
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != release.Shasum {
		log.Fatalf("%s does not have the SHA-256 the index gives", release.Tarball)
	}
	tmp, err := os.MkdirTemp(cacheDir(), "zig-")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(tmp)
	archive := filepath.Join(tmp, "zig.tar.xz")
	if err := os.WriteFile(archive, data, 0o644); err != nil {
		log.Fatal(err)
	}
	run(tmp, "tar", "-xJf", archive, "--strip-components=1")
	os.Remove(archive)
	if err := os.Rename(tmp, dir); err != nil {
		log.Fatal(err)
	}
	return zig
}

const androidNDKVersion = "28.2.13676358"

type androidNDKArchive struct {
	name, sha1 string
}

var androidNDKArchives = map[string]androidNDKArchive{
	"darwin":  {"android-ndk-r28c-darwin.zip", "fc20a6bf15a30fb3428c9b60a7308793a362dc6d"},
	"linux":   {"android-ndk-r28c-linux.zip", "a7b54a5de87fecd125a17d54f73c446199e72a64"},
	"windows": {"android-ndk-r28c-windows.zip", "086bba43ff2f5eb0e387b15c8278bb4e0d89ba1d"},
}

func androidNDK() string {
	for _, dir := range androidNDKCandidates() {
		if isDir(dir) {
			return dir
		}
	}
	archive, ok := androidNDKArchives[runtime.GOOS]
	if !ok {
		log.Fatalf("Ghostty's Android library needs an NDK on %s", runtime.GOOS)
	}
	dir := filepath.Join(cacheDir(), "android-ndk-"+androidNDKVersion)
	if isDir(dir) {
		return dir
	}
	parent, err := os.MkdirTemp(cacheDir(), "android-ndk-")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(parent)
	zipPath := filepath.Join(parent, archive.name)
	log.Printf("downloading Android NDK %s", androidNDKVersion)
	download(zipPath, "https://dl.google.com/android/repository/"+archive.name, archive.sha1)
	run(parent, "unzip", "-q", zipPath)
	root := filepath.Join(parent, strings.TrimSuffix(archive.name, ".zip"))
	if err := os.Rename(root, dir); err != nil {
		log.Fatal(err)
	}
	return dir
}

func androidNDKCandidates() []string {
	var out []string
	if dir := os.Getenv("ANDROID_NDK_HOME"); dir != "" {
		out = append(out, dir)
	}
	if dir := os.Getenv("ANDROID_NDK_ROOT"); dir != "" && dir != os.Getenv("ANDROID_NDK_HOME") {
		out = append(out, dir)
	}
	for _, sdk := range []string{os.Getenv("ANDROID_HOME"), os.Getenv("ANDROID_SDK_ROOT"), filepath.Join(os.Getenv("HOME"), "Library", "Android", "sdk"), filepath.Join(os.Getenv("HOME"), "Android", "Sdk")} {
		if sdk == "" {
			continue
		}
		out = append(out, filepath.Join(sdk, "ndk", androidNDKVersion))
	}
	return out
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func download(path, url, wantSHA1 string) {
	res, err := http.Get(url)
	if err != nil {
		log.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		log.Fatalf("%s: %s", url, res.Status)
	}
	f, err := os.Create(path)
	if err != nil {
		log.Fatal(err)
	}
	h := sha1.New()
	_, copyErr := io.Copy(io.MultiWriter(f, h), res.Body)
	closeErr := f.Close()
	if copyErr != nil {
		log.Fatal(copyErr)
	}
	if closeErr != nil {
		log.Fatal(closeErr)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != wantSHA1 {
		log.Fatalf("%s does not have the SHA-1 the Android repository gives (%s)", url, got)
	}
}

func run(dir, name string, args ...string) { runEnv(dir, nil, name, args...) }

func runEnv(dir string, env []string, name string, args ...string) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	if len(env) != 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		log.Fatalf("%s %s: %v", name, strings.Join(args, " "), err)
	}
}

// copyFile copies src, following links, to dst and returns its SHA-256.
func copyFile(src, dst string) string {
	in, err := os.Open(src)
	if err != nil {
		log.Fatal(err)
	}
	defer in.Close()
	f, err := os.Create(dst)
	if err != nil {
		log.Fatal(err)
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), in); err != nil {
		log.Fatal(err)
	}
	if err := f.Close(); err != nil {
		log.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// stripELF writes a copy of the ELF library at path without the contents
// of its debug sections, as `strip --strip-debug` would, and returns its
// path. What loading uses (the segments, and the sections in them) stays
// in place; the other sections after the segments move down, and the
// debug sections keep their headers, empty, so that no index changes.
func stripELF(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		log.Fatal(err)
	}
	f, err := elf.NewFile(bytes.NewReader(data))
	if err != nil {
		log.Fatal(err)
	}
	if f.Class != elf.ELFCLASS64 || f.Data != elf.ELFDATA2LSB {
		log.Fatalf("%s: not a 64-bit little-endian ELF file", path)
	}
	end := uint64(0)
	for _, p := range f.Progs {
		end = max(end, p.Off+p.Filesz)
	}
	out := bytes.Clone(data[:end])
	le := binary.LittleEndian
	shoff := le.Uint64(data[0x28:])
	shentsize, shnum := uint64(le.Uint16(data[0x3a:])), uint64(le.Uint16(data[0x3c:]))
	headers := bytes.Clone(data[shoff : shoff+shentsize*shnum])
	for i, s := range f.Sections {
		h := headers[uint64(i)*shentsize:]
		if s.Type == elf.SHT_NULL || s.Type == elf.SHT_NOBITS || s.Flags&elf.SHF_ALLOC != 0 || s.Offset < end {
			continue
		}
		size := s.FileSize
		if strings.HasPrefix(s.Name, ".debug") || strings.HasPrefix(s.Name, ".zdebug") {
			size = 0
		}
		align := max(s.Addralign, 1)
		for uint64(len(out))%align != 0 {
			out = append(out, 0)
		}
		le.PutUint64(h[0x18:], uint64(len(out))) // sh_offset
		le.PutUint64(h[0x20:], size)             // sh_size
		out = append(out, data[s.Offset:s.Offset+size]...)
	}
	for len(out)%8 != 0 {
		out = append(out, 0)
	}
	le.PutUint64(out[0x28:], uint64(len(out))) // e_shoff
	out = append(out, headers...)
	stripped := path + ".stripped"
	if err := os.WriteFile(stripped, out, 0o755); err != nil {
		log.Fatal(err)
	}
	return stripped
}

func selectTargets(names string) ([]libraryTarget, error) {
	var selected []libraryTarget
	for name := range strings.SplitSeq(names, ",") {
		name = strings.TrimSpace(name)
		if name == "all" {
			selected = append([]libraryTarget(nil), targets...)
			continue
		}
		index := slices.IndexFunc(targets, func(t libraryTarget) bool { return t.goos+"-"+t.goarch == name })
		if index < 0 {
			return nil, fmt.Errorf("unknown library target %q", name)
		}
		if !slices.Contains(selected, targets[index]) {
			selected = append(selected, targets[index])
		}
	}
	return selected, nil
}
