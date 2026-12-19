package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCDPSessionHandlersRouteConcurrently(t *testing.T) {
	t.Parallel()
	fromSrvR, fromSrvW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	toSrvR, toSrvW, err := os.Pipe()
	if err != nil {
		fromSrvR.Close()
		fromSrvW.Close()
		t.Fatal(err)
	}
	c := newPipeCDP(fromSrvR, toSrvW)
	t.Cleanup(func() {
		toSrvR.Close()
		fromSrvW.Close()
		c.close()
	})

	gotA := make(chan string, 4)
	gotB := make(chan string, 4)
	gotAll := make(chan string, 8)
	c.mu.Lock()
	c.on = func(m cdpMessage) { gotAll <- m.SessionID + ":" + m.Method }
	c.mu.Unlock()
	c.onSession("s-a", func(m cdpMessage) { gotA <- m.Method })
	c.onSession("s-b", func(m cdpMessage) { gotB <- m.Method })

	send := func(session, method string) {
		t.Helper()
		raw, err := json.Marshal(cdpMessage{SessionID: session, Method: method})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fromSrvW.Write(append(raw, 0)); err != nil {
			t.Fatal(err)
		}
	}

	send("s-a", "Runtime.consoleAPICalled")
	send("s-b", "Runtime.bindingCalled")
	if got := <-gotA; got != "Runtime.consoleAPICalled" {
		t.Fatalf("session A got %q", got)
	}
	if got := <-gotB; got != "Runtime.bindingCalled" {
		t.Fatalf("session B got %q", got)
	}

	// Removing session A must not disrupt session B.
	c.offSession("s-a")
	send("s-a", "Runtime.exceptionThrown")
	send("s-b", "Page.frameNavigated")
	if got := <-gotB; got != "Page.frameNavigated" {
		t.Fatalf("session B after offSession(s-a) got %q", got)
	}
	select {
	case extra := <-gotA:
		t.Fatalf("removed session A still received %q", extra)
	default:
	}

	// Fallback c.on still observes all 4 events in order.
	var seen []string
	for range 4 {
		seen = append(seen, <-gotAll)
	}
	want := []string{
		"s-a:Runtime.consoleAPICalled",
		"s-b:Runtime.bindingCalled",
		"s-a:Runtime.exceptionThrown",
		"s-b:Page.frameNavigated",
	}
	if !slices.Equal(seen, want) {
		t.Fatalf("global c.on saw %v, want %v", seen, want)
	}
}

func TestTargetTestWorkers(t *testing.T) {
	t.Parallel()
	explicitFour, err := parseTargetTestFlags([]string{"-parallel=4"})
	if err != nil {
		t.Fatal(err)
	}
	explicitOne, err := parseTargetTestFlags([]string{"-parallel=1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name           string
		runnerParallel int
		flags          targetTestFlags
		opts           testOptions
		want           int
	}{
		{"serial target default", 0, targetTestFlags{}, testOptions{}, 1},
		{"serial target ignores -parallel", 0, explicitFour, testOptions{}, 1},
		{"web target default of one", 1, targetTestFlags{}, testOptions{}, 1},
		{"web target default of one honors -parallel=4", 1, explicitFour, testOptions{}, 4},
		{"web target default", 2, targetTestFlags{}, testOptions{}, 2},
		{"web target explicit -parallel=4", 2, explicitFour, testOptions{}, 4},
		{"web target explicit -parallel=1", 2, explicitOne, testOptions{}, 1},
		{"failfast forces serial", 2, targetTestFlags{failfast: true}, testOptions{}, 1},
		{"fps forces serial", 2, explicitFour, testOptions{fps: true}, 1},
		{"trace forces serial", 2, explicitFour, testOptions{trace: true}, 1},
	} {
		if got := targetTestWorkers(tc.runnerParallel, tc.flags, tc.opts); got != tc.want {
			t.Errorf("%s: targetTestWorkers = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestRunTargetJobsParallelAndDeviceLoss(t *testing.T) {
	t.Parallel()

	t.Run("runs jobs concurrently up to runner parallel", func(t *testing.T) {
		t.Parallel()
		var active, maxActive atomic.Int32
		bothRunning := make(chan struct{})
		runner := targetRunner{
			parallel: 2,
			run: func(ctx context.Context, args, _ []string, out io.Writer) (int, error) {
				cur := active.Add(1)
				for {
					prev := maxActive.Load()
					if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
						break
					}
				}
				if cur == 2 {
					select {
					case <-bothRunning:
					default:
						close(bothRunning)
					}
				}
				select {
				case <-bothRunning:
				case <-time.After(2 * time.Second):
				case <-ctx.Done():
					active.Add(-1)
					return -1, ctx.Err()
				}
				active.Add(-1)
				name := testNameFromRunArgs(args)
				fmt.Fprintf(out, "=== RUN   %s\nnsgo: perf mark %s\n--- PASS: %s (0.01s)\nPASS\n", name, name, name)
				return 0, nil
			},
		}
		var out bytes.Buffer
		r := &testRun{running: map[string]*testResult{}, packages: map[string]*testResult{}, out: &out}
		jobs := []targetJob{
			{name: "TestA", iteration: 1},
			{name: "TestB", iteration: 1},
			{name: "TestC", iteration: 1},
			{name: "TestD", iteration: 1},
		}
		err := runTargetJobs(t.Context(), &project{ID: "dev.example.app"}, testOptions{target: "web"}, targetTestFlags{count: 1},
			runner, jobs, false, t.TempDir(), nil, 0, r, map[string]bool{}, nil, func() error { return r.finish(testOptions{target: "web"}, nil) })
		if err != nil {
			t.Fatalf("runTargetJobs: %v", err)
		}
		if got := maxActive.Load(); got != 2 {
			t.Fatalf("max concurrent tests = %d, want 2", got)
		}
		if len(r.results) != 4 {
			t.Fatalf("got %d results, want 4", len(r.results))
		}
		for _, j := range jobs {
			if !strings.Contains(out.String(), "perf mark "+j.name) {
				t.Errorf("output missing perf mark for %s:\n%s", j.name, out.String())
			}
		}
	})

	t.Run("device loss stops remaining work and preserves completed results", func(t *testing.T) {
		t.Parallel()
		lost := errors.New("browser crashed")
		var ran atomic.Int32
		runner := targetRunner{
			parallel: 2,
			run: func(_ context.Context, args, _ []string, out io.Writer) (int, error) {
				ran.Add(1)
				name := testNameFromRunArgs(args)
				if name == "TestCrash" {
					return -1, &targetDeviceLostError{err: lost}
				}
				fmt.Fprintf(out, "=== RUN   %s\n--- PASS: %s (0.01s)\nPASS\n", name, name)
				return 0, nil
			},
		}
		var out bytes.Buffer
		r := &testRun{running: map[string]*testResult{}, packages: map[string]*testResult{}, out: &out}
		jobs := []targetJob{
			{name: "TestCrash", iteration: 1},
			{name: "TestTwo", iteration: 1},
			{name: "TestThree", iteration: 1},
			{name: "TestFour", iteration: 1},
		}
		finished := false
		err := runTargetJobs(t.Context(), &project{ID: "dev.example.app"}, testOptions{target: "web"}, targetTestFlags{count: 1},
			runner, jobs, false, t.TempDir(), nil, 0, r, map[string]bool{}, nil, func() error { finished = true; return nil })
		if !errors.Is(err, lost) {
			t.Fatalf("err = %v, want %v", err, lost)
		}
		if !finished {
			t.Fatal("finish was not called after device loss")
		}
	})
}

func TestRunTargetJobsKeepsTestsThatFinishedAsTheDeviceWasLost(t *testing.T) {
	t.Parallel()
	lost := errors.New("browser crashed")
	runner := targetRunner{
		parallel: 2,
		run: func(ctx context.Context, args, _ []string, out io.Writer) (int, error) {
			name := testNameFromRunArgs(args)
			switch name {
			case "TestCrash":
				return -1, &targetDeviceLostError{err: lost}
			case "TestFinishing":
				// Finishes with its exit code just as the crash stops the run.
				select {
				case <-ctx.Done():
				case <-time.After(10 * time.Second):
				}
				fmt.Fprintf(out, "=== RUN   %s\n--- FAIL: %s (0.01s)\nFAIL\n", name, name)
				return 1, nil
			}
			fmt.Fprintf(out, "=== RUN   %s\n--- PASS: %s (0.01s)\nPASS\n", name, name)
			return 0, nil
		},
	}
	var out bytes.Buffer
	r := &testRun{running: map[string]*testResult{}, packages: map[string]*testResult{}, out: &out}
	jobs := []targetJob{
		{name: "TestFinishing", iteration: 1},
		{name: "TestCrash", iteration: 1},
		{name: "TestNeverRuns", iteration: 1},
	}
	err := runTargetJobs(t.Context(), &project{ID: "dev.example.app"}, testOptions{target: "web"}, targetTestFlags{count: 1},
		runner, jobs, false, t.TempDir(), nil, 0, r, map[string]bool{}, nil, func() error { return nil })
	if !errors.Is(err, lost) {
		t.Fatalf("err = %v, want %v", err, lost)
	}
	var names []string
	for _, res := range r.results {
		names = append(names, res.Name+":"+res.Status)
	}
	if !slices.Equal(names, []string{"TestFinishing:fail"}) {
		t.Fatalf("results = %v, want [TestFinishing:fail]", names)
	}
}

func testNameFromRunArgs(args []string) string {
	for i, a := range args {
		if v, ok := strings.CutPrefix(a, "-test.run="); ok {
			return strings.TrimSuffix(strings.TrimPrefix(v, "^"), "$")
		}
		if a == "-test.run" && i+1 < len(args) {
			return strings.TrimSuffix(strings.TrimPrefix(args[i+1], "^"), "$")
		}
	}
	return "TestUnknown"
}
