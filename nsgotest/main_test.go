package nsgotest

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if mark := os.Getenv("NSGO_MAINFUNC_MARK"); mark != "" {
		write := func(s string) {
			f, err := os.OpenFile(mark, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				panic(err)
			}
			defer f.Close()
			if _, err := f.WriteString(s + "\n"); err != nil {
				panic(err)
			}
		}
		MainFunc(func() int {
			defer write("teardown")
			write("tests")
			return 17
		})
		panic("MainFunc returned")
	}
	if !onTarget() {
		Main(m)
	}
	os.Exit(m.Run())
}

// MainFunc runs its function to the end, deferred calls included, before the process ends with the function's code. The test runs itself again with TestMain calling MainFunc, then reads the process's exit code and marks.
func TestMainFuncEndsAfterItsTeardown(t *testing.T) {
	switch runtime.GOOS {
	case "js", "wasip1", "android", "ios":
		t.Skip("the platform cannot start the test binary again")
	}
	mark := filepath.Join(t.TempDir(), "mark")
	if err := os.WriteFile(mark, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMainFuncEndsAfterItsTeardown$")
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "NSGO_TEST_TARGET=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "NSGO_MAINFUNC_MARK="+mark)
	out, err := cmd.CombinedOutput()
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 17 {
		t.Fatalf("the process ended with %v, want exit status 17:\n%s", err, out)
	}
	got, err := os.ReadFile(mark)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "tests\nteardown\n" {
		t.Fatalf("the process wrote %q, want the tests and then the teardown", got)
	}
}
