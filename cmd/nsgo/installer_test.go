package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPackageSlugs(t *testing.T) {
	for _, c := range []struct{ name, id, pkg, want string }{
		{"Gallery", "dev.oneo.gallery", "", "gallery"},
		{"My App 2", "dev.example.app", "", "my-app-2"},
		{"  Café--Tools ", "dev.example.cafe", "", "caf-tools"},
		{"画廊", "dev.oneo.Gallery", "", "gallery"},
		{"画廊", "画廊", "", "app"},
		{"爱发电", "dev.example.foo.nsgo", "aifadian", "aifadian"},
	} {
		p := &project{Name: c.name, ID: c.id, Package: c.pkg}
		if got := p.packageSlug(); got != c.want {
			t.Errorf("packageSlug(%q, %q, %q) = %q, want %q", c.name, c.id, c.pkg, got, c.want)
		}
	}
}

func TestLinuxVersions(t *testing.T) {
	for _, c := range []struct{ v, deb, arch string }{
		{"1.2.0", "1.2.0", "1.2.0"},
		{"v1.2.0-beta.1", "1.2.0~beta.1", "1.2.0_beta.1"},
		{"1.2.0+build.5", "1.2.0~build.5", "1.2.0_build.5"},
	} {
		if got := debVersion(c.v); got != c.deb {
			t.Errorf("debVersion(%q) = %q, want %q", c.v, got, c.deb)
		}
		if got := archVersion(c.v); got != c.arch {
			t.Errorf("archVersion(%q) = %q, want %q", c.v, got, c.arch)
		}
	}
}

// The installer installs every file of the package but an earlier NSIS script and this app's setups, the app's own programs named *-setup.exe included, and its uninstaller removes those files alone. windows.command_line and windows.path both put the folder on the user's Path.
func TestWindowsInstallerPlan(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"locales/en.yaml": "appName: My App\n"})
	pkg := filepath.Join(dir, "pkg")
	writeFiles(t, pkg, map[string]string{"MyApp.exe": "exe", "fonts/a$b.ttf": "font", "MyApp.nsi": "old", "myapp-0.9-windows-x64-setup.exe": "old", "helper-setup.exe": "a program of the app's"})
	p := &project{Dir: dir, Name: "MyApp", ID: "dev.example.app", Version: "1.2.0-beta.1"}
	p.I18n.Dir, p.I18n.Source = filepath.Join(dir, "locales"), "en"
	d, err := windowsInstallerPlan(t.Context(), p, pkg, "arm64")
	if err != nil {
		t.Fatal(err)
	}
	if d.Name != "My App" || d.Exe != "MyApp.exe" || d.Output != "myapp-1.2.0-beta.1-windows-arm64-setup.exe" || !d.ARM64 || d.Command {
		t.Fatalf("installer identity: %+v", d)
	}
	if !slices.Equal(d.Files, []string{"MyApp.exe", `fonts\a$b.ttf`, "helper-setup.exe"}) || !slices.Equal(d.Dirs, []string{"fonts"}) {
		t.Fatalf("installer file list: %v, %v", d.Files, d.Dirs)
	}
	for _, set := range []func(){func() { p.Windows.CommandLine = true }, func() { p.Windows.CommandLine, p.Windows.Path = false, true }} {
		set()
		if d, err = windowsInstallerPlan(t.Context(), p, pkg, "arm64"); err != nil {
			t.Fatal(err)
		}
		if !d.Command {
			t.Errorf("command_line %v, path %v puts nothing on Path", p.Windows.CommandLine, p.Windows.Path)
		}
	}
}

// The installer builds with Go alone, including configured icons and quoted names.
func TestWindowsInstallerBuildsWithoutMakensis(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"App.exe": "exe", "fonts/a.ttf": "font"})
	locales := t.TempDir()
	writeFiles(t, locales, map[string]string{"en.yaml": "appName: \"Bob's `Notes`\"\n"})
	p := &project{Dir: dir, Name: "App", ID: "dev.example.app", Version: "1.0.0", Release: true}
	p.I18n.Dir, p.I18n.Source = locales, "en"
	if _, err := buildWindowsInstaller(t.Context(), p, dir, "x64"); err != nil {
		t.Fatal(err)
	}
	// Icons of their own, a PNG and an .ico of one size, other than the
	// app's.
	icons := t.TempDir()
	img := image.NewNRGBA(image.Rect(0, 0, 64, 64))
	var b bytes.Buffer
	png.Encode(&b, img)
	one := image.NewNRGBA(image.Rect(0, 0, 48, 48))
	var ico bytes.Buffer
	binary.Write(&ico, binary.LittleEndian, [3]uint16{0, 1, 1})
	var pngOne bytes.Buffer
	png.Encode(&pngOne, one)
	binary.Write(&ico, binary.LittleEndian, [4]uint8{48, 48, 0, 0})
	binary.Write(&ico, binary.LittleEndian, [2]uint16{1, 32})
	binary.Write(&ico, binary.LittleEndian, [2]uint32{uint32(pngOne.Len()), 22})
	ico.Write(pngOne.Bytes())
	writeFiles(t, icons, map[string]string{"Setup.png": b.String(), "Uninstall.ico": ico.String()})
	p.Windows.InstallerIcon = filepath.Join(icons, "Setup.png")
	p.Windows.UninstallerIcon = filepath.Join(icons, "Uninstall.ico")
	setup, err := buildWindowsInstaller(t.Context(), p, dir, "x64")
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(setup); err != nil || info.Size() == 0 {
		t.Fatalf("no installer: %v", err)
	}
	verifyInstallerPayload(t, setup)
}

func TestICOFiles(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 64, 64))
	img.Set(1, 1, color.White)
	ico := icoFile(img)
	var head [3]uint16
	binary.Read(bytes.NewReader(ico), binary.LittleEndian, &head)
	if head != [3]uint16{0, 1, uint16(len(windowsIconSizes))} {
		t.Fatalf("header %v", head)
	}
	for i, size := range windowsIconSizes {
		entry := ico[6+16*i:]
		length := binary.LittleEndian.Uint32(entry[8:])
		offset := binary.LittleEndian.Uint32(entry[12:])
		if int(entry[0]) != size%256 || !bytes.HasPrefix(ico[offset:offset+length], []byte("\x89PNG")) {
			t.Errorf("image %d (%d px) is not a PNG at its offset", i, size)
		}
	}
}

// Both Linux packages install the package's directory in /opt, a command,
// a desktop entry and the icon, and leave out what the tool wrote beside
// the app.
func TestLinuxPackages(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"App":                                "binary",
		"fonts/a.ttf":                        "font",
		"dev.example.app.png":                "icon",
		"dev.example.app.desktop":            "entry",
		"app-0.9.0-linux-x64.deb":            "old",
		"app-0.9.0-linux-x64.AppImage":       "old",
		"app-0.9.0-linux-x64.AppImage.zsync": "old-control",
	})
	os.Chmod(filepath.Join(dir, "App"), 0o755)
	p := &project{Dir: dir, Name: "App", ID: "dev.example.app", Version: "1.0.0-rc.1"}
	files, err := linuxPackageFiles(p, dir)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]linuxPackageEntry{}
	for _, f := range files {
		if _, ok := byName[f.name]; ok {
			t.Errorf("%s is listed twice", f.name)
		}
		byName[f.name] = f
	}
	for _, name := range []string{"opt", "opt/app", "opt/app/App", "opt/app/fonts/a.ttf", "usr/bin/app",
		"usr/share/applications/dev.example.app.desktop"} {
		if _, ok := byName[name]; !ok {
			t.Errorf("packages lack %s", name)
		}
	}
	for _, name := range []string{"opt/app/dev.example.app.png", "opt/app/dev.example.app.desktop", "opt/app/app-0.9.0-linux-x64.deb", "opt/app/app-0.9.0-linux-x64.AppImage", "opt/app/app-0.9.0-linux-x64.AppImage.zsync"} {
		if _, ok := byName[name]; ok {
			t.Errorf("packages install %s", name)
		}
	}
	if f := byName["opt/app/App"]; f.mode != 0o755 {
		t.Errorf("the executable's mode is %o", f.mode)
	}
	if f := byName["usr/bin/app"]; f.link != "/opt/app/App" {
		t.Errorf("the command links to %q", f.link)
	}
	if entry := string(byName["usr/share/applications/dev.example.app.desktop"].data); !strings.Contains(entry, `Exec="/opt/app/App"`) ||
		!strings.Contains(entry, "StartupWMClass=dev.example.app") {
		t.Errorf("desktop entry:\n%s", entry)
	}

	deb, err := debPackage(p, files, "amd64")
	if err != nil {
		t.Fatal(err)
	}
	members := arMembers(t, deb)
	if string(members["debian-binary"]) != "2.0\n" {
		t.Errorf("debian-binary is %q", members["debian-binary"])
	}
	control := tarFiles(t, members["control.tar.gz"])["./control"]
	for _, want := range []string{"Package: app\n", "Version: 1.0.0~rc.1\n", "Architecture: amd64\n", "Maintainer: App\n", "\nDepends: libgtk-4-1\nRecommends: libwebkitgtk-6.0-4\n"} {
		if !strings.Contains(control, want) {
			t.Errorf("control lacks %q:\n%s", want, control)
		}
	}
	if got := tarFiles(t, members["data.tar.gz"])["./opt/app/fonts/a.ttf"]; got != "font" {
		t.Errorf("data.tar.gz holds %q for the font", got)
	}

	p.Linux.Maintainer = "Jane <jane@example.com>"
	pkg, err := archPackage(p, files, "arm64")
	if err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(pkg))
	if err != nil {
		t.Fatal(err)
	}
	first, err := tar.NewReader(gz).Next()
	if err != nil || first.Name != ".PKGINFO" {
		t.Fatalf("the package starts with %v, %v", first, err)
	}
	info := tarFiles(t, pkg)[".PKGINFO"]
	for _, want := range []string{"pkgname = app\n", "pkgver = 1.0.0_rc.1-1\n", "arch = aarch64\n", "packager = Jane <jane@example.com>\n", "\ndepend = gtk4\noptdepend = webkitgtk-6.0: web views\n"} {
		if !strings.Contains(info, want) {
			t.Errorf(".PKGINFO lacks %q:\n%s", want, info)
		}
	}
	if n := strings.Count(info, "depend = "); n != 2 {
		t.Errorf(".PKGINFO has %d dependency lines:\n%s", n, info)
	}

	p.Linux.Depends = linuxDeps{Deb: []string{"gstreamer1.0-plugins-good", "libsoup-3.0-0 | libsoup3"}, Arch: []string{"gst-plugins-good"}}
	p.Linux.Recommends = linuxDeps{Deb: []string{"gstreamer1.0-libav", "ffmpeg (>= 7)"}, Arch: []string{"gst-libav: H.264 and AAC video", "ffmpeg: thumbnails"}}
	deb, err = debPackage(p, files, "amd64")
	if err != nil {
		t.Fatal(err)
	}
	control = tarFiles(t, arMembers(t, deb)["control.tar.gz"])["./control"]
	if want := "\nDepends: libgtk-4-1, gstreamer1.0-plugins-good, libsoup-3.0-0 | libsoup3\nRecommends: libwebkitgtk-6.0-4, gstreamer1.0-libav, ffmpeg (>= 7)\n"; !strings.Contains(control, want) {
		t.Errorf("control lacks %q:\n%s", want, control)
	}
	pkg, err = archPackage(p, files, "arm64")
	if err != nil {
		t.Fatal(err)
	}
	info = tarFiles(t, pkg)[".PKGINFO"]
	if want := "\ndepend = gtk4\ndepend = gst-plugins-good\noptdepend = webkitgtk-6.0: web views\noptdepend = gst-libav: H.264 and AAC video\noptdepend = ffmpeg: thumbnails\n"; !strings.Contains(info, want) {
		t.Errorf(".PKGINFO lacks %q:\n%s", want, info)
	}
}

// The direct channel's Linux packages carry NSGo's direct-release marker in their metadata, and a build for another channel's, such as a packager's -channel none, do not.
func TestLinuxPackagesMarkTheDirectChannel(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"App": "binary", "dev.example.app.png": "icon", "dev.example.app.desktop": "entry"})
	for _, tc := range []struct {
		name    string
		key     string
		channel string
		marked  bool
	}{
		{"direct", "key", "", true},
		{"none", "", "", false},
		{"packager", "key", channelNone, false},
		{"store", "key", channelStore, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &project{Dir: dir, Name: "App", ID: "dev.example.app", Version: "1.0.0"}
			p.Updates.Key, p.Updates.Channel = tc.key, tc.channel
			files, err := linuxPackageFiles(p, dir)
			if err != nil {
				t.Fatal(err)
			}
			deb, err := debPackage(p, files, "amd64")
			if err != nil {
				t.Fatal(err)
			}
			control := tarFiles(t, arMembers(t, deb)["control.tar.gz"])["./control"]
			if got := strings.Contains(control, "\nNSGo-Channel: direct\n"); got != tc.marked {
				t.Errorf("control marked %v:\n%s", got, control)
			}
			pkg, err := archPackage(p, files, "amd64")
			if err != nil {
				t.Fatal(err)
			}
			info := tarFiles(t, pkg)[".PKGINFO"]
			if got := strings.Contains(info, "\nxdata = nsgo-channel=direct\n"); got != tc.marked {
				t.Errorf(".PKGINFO marked %v:\n%s", got, info)
			}
			for _, f := range files {
				if strings.Contains(f.name, "nsgo-channel") || bytes.Contains(f.data, []byte("NSGo-Channel")) {
					t.Errorf("the package installs the marker in %s", f.name)
				}
			}
		})
	}
}

// arMembers reads the members of an ar archive by name.
func arMembers(t *testing.T, data []byte) map[string][]byte {
	t.Helper()
	if !bytes.HasPrefix(data, []byte("!<arch>\n")) {
		t.Fatal("not an ar archive")
	}
	members := map[string][]byte{}
	for rest := data[8:]; len(rest) >= 60; {
		name := strings.TrimSpace(string(rest[:16]))
		var size int
		for _, c := range strings.TrimSpace(string(rest[48:58])) {
			size = size*10 + int(c-'0')
		}
		members[name] = rest[60 : 60+size]
		rest = rest[60+size+size%2:]
	}
	return members
}

// tarFiles reads the regular files of a gzip-compressed tar archive.
func tarFiles(t *testing.T, data []byte) map[string]string {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return files
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			b, _ := io.ReadAll(tr)
			files[h.Name] = string(b)
		}
	}
}

// The disk image's layout is one .DS_Store page placing the app and the
// Applications link.
func TestDiskImageLayout(t *testing.T) {
	data, err := dsStore(dmgRecords("App.app", layoutFor(dmgDefaultWidth, dmgDefaultHeight)))
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 4+0x4000 || string(data[4:8]) != "Bud1" {
		t.Fatalf("%d bytes starting %q", len(data), data[:8])
	}
	for _, name := range []string{"App.app", "Applications"} {
		var utf16 []byte
		for _, r := range name {
			utf16 = append(utf16, 0, byte(r))
		}
		if !bytes.Contains(data, append(utf16, "Iloc"...)) {
			t.Errorf("%s has no location", name)
		}
	}
}

// The releases directory keeps one version: this version's files from
// other builds stay, another version's go; installers move in, other
// packages' files and directories are copied, with checksums for files.
func TestReleaseDirectory(t *testing.T) {
	dir := t.TempDir()
	p := &project{Dir: dir, Name: "App", ID: "dev.example.app", Version: "1.1.0"}
	p.Build.Output = filepath.Join(dir, "dist")
	writeFiles(t, p.releaseDir(), map[string]string{".version": "1.0.0\n", "app-1.0.0-macos-arm64.dmg": "old"})
	if err := p.cleanReleaseDir(); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, p.releaseDir(), map[string]string{"app-1.1.0-linux-x64.deb": "from another machine"})
	if err := p.cleanReleaseDir(); err != nil {
		t.Fatal(err)
	}
	pkg := filepath.Join(dir, "pkg")
	writeFiles(t, pkg, map[string]string{"app-1.1.0-macos-arm64.dmg": "image", "App.apk": "apk", "site/index.html": "page"})
	if err := p.releaseAssets(filepath.Join(pkg, "app-1.1.0-macos-arm64.dmg"), ""); err != nil {
		t.Fatal(err)
	}
	if err := p.releaseCopy(filepath.Join(pkg, "App.apk"), "app-1.1.0-android-arm64.apk"); err != nil {
		t.Fatal(err)
	}
	if err := p.releaseZip(filepath.Join(pkg, "site"), "app-1.1.0-web.zip"); err != nil {
		t.Fatal(err)
	}
	if err := p.releaseTree(filepath.Join(pkg, "site"), "miniprogram/wechat"); err != nil {
		t.Fatal(err)
	}
	var got []string
	filepath.WalkDir(p.releaseDir(), func(path string, d fs.DirEntry, err error) error {
		if !d.IsDir() {
			rel, _ := filepath.Rel(p.releaseDir(), path)
			got = append(got, filepath.ToSlash(rel))
		}
		return nil
	})
	want := ".version,app-1.1.0-android-arm64.apk,app-1.1.0-android-arm64.apk.sha256,app-1.1.0-linux-x64.deb,app-1.1.0-macos-arm64.dmg,app-1.1.0-macos-arm64.dmg.sha256,app-1.1.0-web.zip,app-1.1.0-web.zip.sha256,miniprogram/wechat/index.html"
	if strings.Join(got, ",") != want {
		t.Fatalf("releases holds %v, want %s", got, want)
	}
	if _, err := os.Stat(filepath.Join(pkg, "App.apk")); err != nil {
		t.Error("the APK left its package")
	}
	sum, _ := os.ReadFile(filepath.Join(p.releaseDir(), "app-1.1.0-macos-arm64.dmg.sha256"))
	if want := "6105d6cc76af400325e94d588ce511be5bfdbb73b437dc51eca43917d7a43e3d  app-1.1.0-macos-arm64.dmg\n"; string(sum) != want {
		t.Errorf("checksum %q, want %q", sum, want)
	}
	zr, err := zip.OpenReader(filepath.Join(p.releaseDir(), "app-1.1.0-web.zip"))
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	if len(zr.File) != 1 || zr.File[0].Name != "index.html" {
		t.Errorf("the site's archive holds %v, want index.html at its top", zr.File)
	}
}

func TestMiniProgramTargetGroup(t *testing.T) {
	got, err := expandTargets([]string{"web", "miniprogram", "miniprogram_qq"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "web,miniprogram_wechat,miniprogram_qq,miniprogram_alipay,miniprogram_douyin"; strings.Join(got, ",") != want {
		t.Errorf("targets %v, want %s", got, want)
	}
	all, _ := expandTargets([]string{"all"})
	if slices.ContainsFunc(all, func(t string) bool { return strings.HasPrefix(t, "miniprogram_") }) {
		t.Error("all holds mini programs")
	}
}

// The install scripts name the app's repository, files and version, and
// the shell one parses; builds with no desktop package write none.
func TestInstallScripts(t *testing.T) {
	dir := t.TempDir()
	p := &project{Dir: dir, Name: "My App", ID: "dev.example.app", Version: "1.2.0-beta.1"}
	p.Build.Output = filepath.Join(dir, "dist")
	if err := p.writeInstallScripts(t.Context(), []string{"macos_arm64"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(p.releaseDir(), "install.sh")); err == nil {
		t.Fatal("scripts written without release.github")
	}
	p.Releases.GitHub = "me/my-app"
	p.Build.SkipInstallers = []string{"macos"}
	for _, targets := range [][]string{{"web", "android_arm64"}, {"web", "macos_arm64"}} {
		if err := p.writeInstallScripts(t.Context(), targets); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"install.sh", "install.ps1"} {
			if _, err := os.Stat(filepath.Join(p.releaseDir(), name)); !os.IsNotExist(err) {
				t.Errorf("%s for %v: want no script, got %v", name, targets, err)
			}
		}
	}
	if err := p.writeInstallScripts(t.Context(), []string{"web", "linux_x64"}); err != nil {
		t.Fatal(err)
	}
	sh, _ := os.ReadFile(filepath.Join(p.releaseDir(), "install.sh"))
	ps, _ := os.ReadFile(filepath.Join(p.releaseDir(), "install.ps1"))
	for _, want := range []string{"repository='me/my-app'\n", "slug='my-app'\n", "app='My App.app'\n", "version=\"${MY_APP_VERSION:-}\"",
		"version='1.2.0-beta.1'\n", "tag='v'\"$version\"", "https://github.com/me/my-app/releases/latest/download/install.sh"} {
		if !strings.Contains(string(sh), want) {
			t.Errorf("install.sh lacks %q", want)
		}
	}
	for _, want := range []string{"$repository = 'me/my-app'\r\n", "$env:MY_APP_VERSION", "\"$slug-$version-windows-$arch-setup.exe\""} {
		if !strings.Contains(string(ps), want) {
			t.Errorf("install.ps1 lacks %q", want)
		}
	}
	if strings.Contains(string(sh)+string(ps), "@@") {
		t.Error("a script keeps a placeholder")
	}
	if out, err := exec.Command("sh", "-n", filepath.Join(p.releaseDir(), "install.sh")).CombinedOutput(); err != nil {
		t.Errorf("sh -n: %v\n%s", err, out)
	}
	// The shell's version conversions agree with the packages' names.
	for _, v := range []string{"1.2.0", "1.2.0-beta.1", "1.2.0-rc-2+build.5"} {
		deb, _ := exec.Command("sh", "-c", `echo "$1" | sed -e 's/-/~/' -e 's/-/./g' -e 's/+/~/g'`, "sh", v).Output()
		arch, _ := exec.Command("sh", "-c", `echo "$1" | sed 's/[-+]/_/g'`, "sh", v).Output()
		if got := strings.TrimSpace(string(deb)); got != debVersion(v) {
			t.Errorf("install.sh's Debian version of %s is %s, want %s", v, got, debVersion(v))
		}
		if got := strings.TrimSpace(string(arch)); got != archVersion(v) {
			t.Errorf("install.sh's Arch version of %s is %s, want %s", v, got, archVersion(v))
		}
	}
}

func TestPowerShellQuotes(t *testing.T) {
	for s, want := range map[string]string{
		"":       "''",
		"it's":   "'it''s'",
		"画廊 App": "([string]'' + [char]0x753B + [char]0x5ECA + ' App')",
		"a😀":     "([string]'' + 'a' + [char]0xD83D + [char]0xDE00)",
	} {
		if got := psQuote(s); got != want {
			t.Errorf("psQuote(%q) = %s, want %s", s, got, want)
		}
	}
}

func TestNotarization(t *testing.T) {
	r, err := parseNotaryResult([]byte("Conducting pre-submission checks...\n{\"id\":\"abc\",\"status\":\"Invalid\",\"message\":\"Processing complete\"}\n"))
	if err != nil || r.ID != "abc" || r.Status != "Invalid" {
		t.Fatalf("parsed %+v, %v", r, err)
	}
	for _, k := range notaryKeyEnv {
		t.Setenv(k, "")
	}
	p := &project{Release: true}
	if p.notarizing() {
		t.Fatal("notarizing without credentials")
	}
	p.Sign.Notarize = "nsgo"
	if err := p.checkNotarizing(); err == nil {
		t.Error("notarizing without a Developer ID identity")
	}
	p.Sign.Identity = "Developer ID Application: Jane (ABCDE12345)"
	if args, _ := p.notaryCredentials(); strings.Join(args, " ") != "--keychain-profile nsgo" {
		t.Errorf("credentials %v", args)
	}
	if args := p.macSignArgs("A.app"); strings.Join(args, " ") != "--force --sign "+p.Sign.Identity+" --options runtime --timestamp A.app" {
		t.Errorf("codesign %v", args)
	}
	t.Setenv("NSGO_NOTARY_KEY", "key.p8")
	if _, err := p.notaryCredentials(); err == nil {
		t.Error("an API key without its ID and issuer")
	}
	t.Setenv("NSGO_NOTARY_KEY_ID", "KEY")
	t.Setenv("NSGO_NOTARY_ISSUER", "ISSUER")
	if args, _ := p.notaryCredentials(); strings.Join(args, " ") != "--key key.p8 --key-id KEY --issuer ISSUER" {
		t.Errorf("credentials %v", args)
	}
	p.Apple.Info = map[string]any{"NSMicrophoneUsageDescription": "Records"}
	if ents := p.hardenedEntitlements(); ents["com.apple.security.device.audio-input"] != true || len(ents) != 1 {
		t.Errorf("entitlements %v", ents)
	}
	// Reminders share the calendars' entitlement.
	p.Apple.Info = map[string]any{"NSRemindersFullAccessUsageDescription": "Lists"}
	if ents := p.hardenedEntitlements(); ents["com.apple.security.personal-information.calendars"] != true || len(ents) != 1 {
		t.Errorf("reminders' entitlements %v", ents)
	}
}

// A background's alias holds the volume's and the file's names, IDs and
// path, and the layout names it as a picture.
func TestDiskImageBackground(t *testing.T) {
	alias := macAlias(macAliasInfo{volume: "画廊 Gallery", volumeCreated: 1, parentCNID: 17, parentName: ".background",
		fileCNID: 18, fileCreated: 2, fileName: "background.tiff", path: "/.background/background.tiff"})
	if got := int(binary.BigEndian.Uint16(alias[4:])); got != len(alias) || binary.BigEndian.Uint16(alias[6:]) != 2 {
		t.Fatalf("alias of %d bytes says %d, version %d", len(alias), got, binary.BigEndian.Uint16(alias[6:]))
	}
	if binary.BigEndian.Uint32(alias[46:]) != 17 || binary.BigEndian.Uint32(alias[114:]) != 18 || string(alias[51:51+alias[50]]) != "background.tiff" {
		t.Error("the alias's IDs or name are misplaced")
	}
	for _, want := range []string{"/.background/background.tiff", "/Volumes/画廊 Gallery"} {
		if !bytes.Contains(alias, []byte(want)) {
			t.Errorf("alias lacks %s", want)
		}
	}
	if !bytes.HasSuffix(alias, []byte{0xff, 0xff, 0, 0}) {
		t.Error("alias does not end")
	}
	l := layoutFor(dmgDefaultWidth, dmgDefaultHeight)
	l.BackgroundAlias = alias
	data, err := dsStore(dmgRecords("App.app", l))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, alias) || !bytes.Contains(data, []byte("backgroundImageAlias")) {
		t.Error("the layout lacks the background's alias")
	}

	// The built-in picture: the gradient at the corners, the arrow's ink
	// between the icons, at both resolutions.
	for _, scale := range []int{1, 2} {
		img := arrowBackground(l, scale)
		if b := img.Bounds(); b.Dx() != l.Width*scale || b.Dy() != l.Height*scale {
			t.Fatalf("@%dx is %v", scale, b)
		}
		mid := img.NRGBAAt((l.AppX+l.ApplicationsX)/2*scale, l.AppY*scale)
		corner := img.NRGBAAt(0, 0)
		if mid.R >= corner.R-0x30 {
			t.Errorf("@%dx: no arrow between the icons (%v against %v)", scale, mid, corner)
		}
		if above := img.NRGBAAt((l.AppX+l.ApplicationsX)/2*scale, (l.AppY-40)*scale); above.R < corner.R-0x10 {
			t.Errorf("@%dx: ink above the arrow", scale)
		}
	}
}

// Installers' pictures and icons resolve against the app, must exist and
// take their formats, and an icon is the app's unless one is given.
func TestInstallerFiles(t *testing.T) {
	dir := t.TempDir()
	icon := image.NewNRGBA(image.Rect(0, 0, 32, 32))
	var b bytes.Buffer
	png.Encode(&b, icon)
	writeFiles(t, dir, map[string]string{"assets/Icon.png": b.String(), "assets/Setup.ico": "ico", "assets/bg.jpg": "jpg"})
	p := &project{Dir: dir, Name: "App"}
	p.Icon.PNG = filepath.Join(dir, "assets/Icon.png")
	p.Windows.InstallerIcon = "assets/Setup.ico"
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	if data, _ := p.iconFile(p.Windows.InstallerIcon, ".ico"); string(data) != "ico" {
		t.Errorf("an .ico is not taken as it is: %q", data)
	}
	if data, _ := p.iconFile("", ".ico"); !bytes.HasPrefix(data, []byte{0, 0, 1, 0}) {
		t.Error("no .ico of the app's icon")
	}
	if data, _ := p.iconFile(p.Icon.PNG, ".icns"); !bytes.HasPrefix(data, []byte("icns")) {
		t.Error("no .icns of a PNG")
	}
	p.MacOS.DMGBackground = "assets/bg.jpg"
	if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "macos.dmg_background") {
		t.Errorf("a JPEG background: %v", err)
	}
	p.MacOS.DMGBackground = "assets/missing.png"
	if err := p.Validate(); err == nil {
		t.Error("a missing background")
	}
}
