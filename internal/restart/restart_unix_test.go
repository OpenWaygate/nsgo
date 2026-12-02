//go:build (darwin && !ios) || (linux && !android)

package restart

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRestartProgram(t *testing.T) {
	exe := "/Applications/App.app/Contents/MacOS/App"
	want := []string{exe, "--nsgo-lang=de", "file.txt"}
	if runtime.GOOS == "darwin" {
		want = []string{"/usr/bin/open", "-n", "/Applications/App.app", "--args", "--nsgo-lang=de", "file.txt"}
	}
	if got := restartProgram(exe, []string{"--nsgo-lang=de", "file.txt"}); !slices.Equal(got, want) {
		t.Errorf("a bundle restarts with %q, want %q", got, want)
	}
	if got := restartProgram("/usr/local/bin/app", nil); !slices.Equal(got, []string{"/usr/local/bin/app"}) {
		t.Errorf("an executable restarts with %q", got)
	}
	t.Setenv("APPIMAGE", "/tmp/example.AppImage")
	t.Setenv("APPDIR", "/tmp/.mount_example")
	if got := restartProgram("/tmp/.mount_example/usr/bin/app", []string{"--again"}); !slices.Equal(got, []string{"/tmp/example.AppImage", "--again"}) {
		t.Errorf("an AppImage restarts with %q", got)
	}
	// A program an AppImage app started inherits its APPIMAGE and APPDIR, but is not in the image.
	if got := restartProgram("/usr/local/bin/app", nil); !slices.Equal(got, []string{"/usr/local/bin/app"}) {
		t.Errorf("an executable started from an AppImage app restarts with %q", got)
	}
	if got := restartProgram("/tmp/.mount_example2/usr/bin/app", nil); !slices.Equal(got, []string{"/tmp/.mount_example2/usr/bin/app"}) {
		t.Errorf("an executable beside the AppImage's mount restarts with %q", got)
	}
}

func TestRestartCommandDropsStaleAppImageEnvironment(t *testing.T) {
	t.Setenv("APPIMAGE", "/tmp/example.AppImage")
	t.Setenv("APPDIR", "/tmp/.mount_old/AppDir")
	t.Setenv("ARGV0", "/tmp/.mount_old/AppRun")
	cmd := restartCommand(1, []string{"/tmp/example.AppImage"})
	for _, value := range cmd.Env {
		key, _, _ := strings.Cut(value, "=")
		if key == "APPDIR" || key == "APPIMAGE" || key == "ARGV0" {
			t.Errorf("stale AppImage environment %q survived", value)
		}
	}
}

func TestRestartWaitsForTheApp(t *testing.T) {
	app := exec.Command("sleep", "0.5")
	if err := app.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan time.Time, 1)
	go func() { _ = app.Wait(); exited <- time.Now() }()
	started := filepath.Join(t.TempDir(), "started")
	cmd := restartCommand(app.Process.Pid, []string{"/bin/sh", "-c", `touch "$0"`, started})
	guarded := slices.Contains(cmd.Env, guardEnv+"=1")
	if !guarded {
		t.Fatal("restart command did not mark its child")
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(started)
	if err != nil {
		t.Fatal(err)
	}
	if end := <-exited; info.ModTime().Before(end.Add(-50 * time.Millisecond)) {
		t.Errorf("the app started again at %v, before the old one exited at %v", info.ModTime(), end)
	}
}
