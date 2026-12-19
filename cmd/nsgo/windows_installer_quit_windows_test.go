package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// TestWindowsInstallerQuitsTheAppNative installs, upgrades and uninstalls testdata/installedapp while it runs: the app quits with its handlers run, windows.before_uninstall's command runs before the files go, even when the app is not running and however the command ends, a canceled uninstall does neither, and the login entry goes with the app but not with an upgrade.
func TestWindowsInstallerQuitsTheAppNative(t *testing.T) {
	if os.Getenv("NSGO_FILE_ASSOCIATIONS") == "" {
		t.Skip("set NSGO_FILE_ASSOCIATIONS=1 to test Windows install and uninstall")
	}
	t.Parallel()
	const (
		runKey      = `Software\Microsoft\Windows\CurrentVersion\Run`
		approvedKey = `Software\Microsoft\Windows\CurrentVersion\Explorer\StartupApproved\Run`
	)
	p, err := load(filepath.Join("..", "..", "internal", "testhost", "testdata", "installedapp"))
	if err != nil {
		t.Fatal(err)
	}
	p.ID = fmt.Sprintf("dev.nsgo.installedapp.%d", time.Now().UnixNano())
	p.Release = true
	arch := map[string]string{"amd64": "x64", "arm64": "arm64"}[runtime.GOARCH]
	pkg, installed := t.TempDir(), filepath.Join(t.TempDir(), "installed app")
	logFile := filepath.Join(t.TempDir(), "steps.txt")
	childEnv := append(os.Environ(), "NSGO_INSTALLED_LOG="+logFile)
	if err := goBuild(t.Context(), p, filepath.Join(pkg, p.Name+".exe"), []string{"CGO_ENABLED=0"}, "-H=windowsgui"); err != nil {
		t.Fatal(err)
	}
	setup, err := buildWindowsInstaller(t.Context(), p, pkg, arch)
	if err != nil {
		t.Fatal(err)
	}
	program, uninstaller := filepath.Join(installed, p.Name+".exe"), filepath.Join(installed, "Uninstall.exe")

	open := func(key string) registry.Key {
		t.Helper()
		k, _, err := registry.CreateKey(registry.CURRENT_USER, key, registry.QUERY_VALUE|registry.SET_VALUE)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	run, approved := open(runKey), open(approvedKey)
	t.Cleanup(func() {
		run.DeleteValue(p.ID)
		approved.DeleteValue(p.ID)
		run.Close()
		approved.Close()
		exec.Command("reg", "delete", `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\`+p.ID, "/f").Run()
	})
	loginEntry := func() string {
		value, _, _ := run.GetStringValue(p.ID)
		return value
	}
	switchOff := []byte{3, 0, 0, 0, 1, 2, 3, 4, 5, 6, 7, 8}
	loginSwitch := func() []byte {
		value, _, _ := approved.GetBinaryValue(p.ID)
		return value
	}

	steps := func() []string {
		data, _ := os.ReadFile(logFile)
		return strings.FieldsFunc(string(data), func(r rune) bool { return r == '\n' })
	}
	wait := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); !done(); time.Sleep(25 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s; steps %q", what, steps())
			}
		}
	}
	start := func(args ...string) (exited chan struct{}) {
		t.Helper()
		os.Remove(logFile)
		app := exec.Command(program, args...)
		app.Env = childEnv
		if err := app.Start(); err != nil {
			t.Fatal(err)
		}
		exited = make(chan struct{})
		go func() { app.Wait(); close(exited) }()
		t.Cleanup(func() { app.Process.Kill(); <-exited })
		wait("the app to start", func() bool { return len(steps()) > 0 })
		return exited
	}
	ended := func(exited chan struct{}) bool {
		select {
		case <-exited:
			return true
		default:
			return false
		}
	}
	install := func() {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), setup)
		cmd.Env = childEnv
		cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `"` + setup + `" /S /D=` + installed}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("install: %v\n%s", err, out)
		}
	}
	uninstall := func(extraEnv ...string) time.Duration {
		t.Helper()
		began := time.Now()
		cmd := exec.CommandContext(t.Context(), uninstaller, "/S")
		cmd.Env = append(slices.Clone(childEnv), extraEnv...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("uninstall: %v\n%s", err, out)
		}
		took := time.Since(began)
		if _, err := os.Stat(program); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the uninstall left the program: %v", err)
		}
		wait("the uninstaller to go", func() bool { _, err := os.Stat(uninstaller); return err != nil })
		return took
	}
	expect := func(what string, want ...string) {
		t.Helper()
		if got := steps(); !slices.Equal(got, want) {
			t.Errorf("%s: steps %q, want %q", what, got, want)
		}
	}
	const started, request, restore = "started login=true", "request forced=true", "restore two words"

	install()
	exited := start()
	if !strings.Contains(loginEntry(), p.Name+".exe") {
		t.Fatalf("the app registered %q to start at login", loginEntry())
	}
	if err := approved.SetBinaryValue(p.ID, switchOff); err != nil {
		t.Fatal(err)
	}
	entry := loginEntry()
	install()
	if !ended(exited) {
		t.Error("the upgrade left the app running")
	}
	expect("upgrade", started, request, "quit", "cleanup")
	if loginEntry() != entry || !bytes.Equal(loginSwitch(), switchOff) {
		t.Errorf("the upgrade changed the login entry to %q, %v", loginEntry(), loginSwitch())
	}

	// Cancel at the uninstaller's question, then at the one about the running app.
	exited = start()
	for _, accept := range []bool{false, true} {
		cmd := exec.CommandContext(t.Context(), uninstaller)
		cmd.Env = childEnv
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill() })
		dialog := waitInstallerDialog(t, p.Name, false)
		if accept {
			postInstallerMessage(dialog, 0x400+102, 100) // TDM_CLICK_BUTTON, Uninstall
			dialog = waitInstallerDialog(t, p.Name, true)
		}
		postInstallerMessage(dialog, 0x10, 0) // WM_CLOSE
		if err := cmd.Wait(); err != nil {
			t.Errorf("canceled uninstall: %v", err)
		}
	}
	if ended(exited) {
		t.Error("a canceled uninstall ended the app")
	}
	expect("canceled uninstall", started)
	if err := approved.SetBinaryValue(p.ID, switchOff); err != nil {
		t.Fatal(err)
	}
	uninstall()
	if !ended(exited) {
		t.Error("the uninstall left the app running")
	}
	expect("uninstall", started, request, "quit", "cleanup", restore)
	if loginEntry() != "" || loginSwitch() != nil {
		t.Errorf("the uninstall kept the login entry %q, %v", loginEntry(), loginSwitch())
	}

	// The same through the dialogs: install over the running app, then uninstall it running.
	install()
	for _, step := range []struct {
		name, program string
		want          []string
	}{
		{"install through the dialogs", setup, []string{started, request, "quit", "cleanup"}},
		{"uninstall through the dialogs", uninstaller, []string{started, request, "quit", "cleanup", restore}},
	} {
		exited = start()
		cmd := exec.CommandContext(t.Context(), step.program)
		cmd.Env = childEnv
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill() })
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		postInstallerMessage(waitInstallerDialog(t, p.Name, false), 0x400+102, 100) // TDM_CLICK_BUTTON, Install or Uninstall
		postInstallerMessage(waitInstallerDialog(t, p.Name, true), 0x111, 1)        // WM_COMMAND, IDOK
		if step.program == setup {
			wait("the setup to close", func() bool {
				// Close on the last page; the progress before it has no such button.
				if dialog := findInstallerDialog(p.Name, false); dialog != 0 {
					postInstallerMessage(dialog, 0x400+102, 8)
				}
				return len(done) > 0
			})
		} else {
			wait("the uninstaller to close", func() bool { return len(done) > 0 })
		}
		if err := <-done; err != nil {
			t.Errorf("%s: %v", step.name, err)
		}
		if !ended(exited) {
			t.Errorf("%s left the app running", step.name)
		}
		expect(step.name, step.want...)
	}
	if _, err := os.Stat(program); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the uninstall through the dialogs left the program: %v", err)
	}
	wait("the uninstaller to go", func() bool { _, err := os.Stat(uninstaller); return err != nil })

	// An app that outlives its quit is ended.
	install()
	exited = start("--stay")
	if took := uninstall(); took > 20*time.Second {
		t.Errorf("ending an app that stays took %v", took)
	}
	if !ended(exited) {
		t.Error("the uninstall left an app that stays running")
	}
	expect("uninstall of an app that stays", started, request, "quit", "cleanup", "stayed", restore)

	// The command runs without the app, and one that hangs is ended. Another copy's login entry stays.
	install()
	os.Remove(logFile)
	other := `"C:\Elsewhere\` + p.Name + `.exe" --nsgo-launched-at-login`
	if err := errors.Join(run.SetStringValue(p.ID, other), approved.SetBinaryValue(p.ID, switchOff)); err != nil {
		t.Fatal(err)
	}
	if took := uninstall("NSGO_INSTALLED_HANG=1"); took > 25*time.Second {
		t.Errorf("ending a command that hangs took %v", took)
	}
	expect("uninstall without the app", restore)
	if loginEntry() != other || !bytes.Equal(loginSwitch(), switchOff) {
		t.Errorf("the uninstall changed another copy's login entry to %q, %v", loginEntry(), loginSwitch())
	}
}

var (
	findWindow = windows.NewLazySystemDLL("user32.dll").NewProc("FindWindowExW")
	getDlgItem = windows.NewLazySystemDLL("user32.dll").NewProc("GetDlgItem")
)

// waitInstallerDialog waits for the dialog findInstallerDialog finds.
func waitInstallerDialog(t *testing.T, title string, messageBox bool) uintptr {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if hwnd := findInstallerDialog(title, messageBox); hwnd != 0 {
			return hwnd
		}
	}
	t.Fatal("the installer showed no dialog")
	return 0
}

// findInstallerDialog finds a visible dialog titled title: a message box, whose buttons are controls of it, or else a task dialog, such as the progress behind one.
func findInstallerDialog(title string, messageBox bool) uintptr {
	class, text := windows.StringToUTF16Ptr("#32770"), windows.StringToUTF16Ptr(title)
	for hwnd := uintptr(0); ; {
		hwnd, _, _ = findWindow.Call(0, hwnd, uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(text)))
		if hwnd == 0 {
			return 0
		}
		cancel, _, _ := getDlgItem.Call(hwnd, 2) // IDCANCEL
		if (cancel != 0) == messageBox && windows.IsWindowVisible(windows.HWND(hwnd)) {
			return hwnd
		}
	}
}

func postInstallerMessage(hwnd uintptr, message, wparam uintptr) {
	windows.NewLazySystemDLL("user32.dll").NewProc("PostMessageW").Call(hwnd, message, wparam, 0)
}
