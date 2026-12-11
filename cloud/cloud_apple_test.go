//go:build darwin

package cloud

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"

	"github.com/nsgo-dev/nsgo/internal/platform/objcblock"
)

func init() { runtime.LockOSThread() }

var (
	testAppleOnce        sync.Once
	pthreadSelfFn        func() uintptr
	objcInitWeak         func(location *objc.ID, obj objc.ID) objc.ID
	objcLoadWeakRetained func(location *objc.ID) objc.ID
	objcDestroyWeak      func(location *objc.ID)
)

func initTestAppleRuntime(t *testing.T) {
	t.Helper()
	initApple()
	testAppleOnce.Do(func() {
		sysLib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err == nil {
			purego.RegisterLibFunc(&pthreadSelfFn, sysLib, "pthread_self")
		}
		objcLib, err := purego.Dlopen("/usr/lib/libobjc.A.dylib", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err == nil {
			purego.RegisterLibFunc(&objcInitWeak, objcLib, "objc_initWeak")
			purego.RegisterLibFunc(&objcLoadWeakRetained, objcLib, "objc_loadWeakRetained")
			purego.RegisterLibFunc(&objcDestroyWeak, objcLib, "objc_destroyWeak")
		}
	})
}

var testMainLoop struct {
	running sync.Mutex
	holds   atomic.Int32
	wake    chan struct{}
}

func holdMainLoop() func() {
	if testMainLoop.holds.Add(1) == 1 {
		select {
		case testMainLoop.wake <- struct{}{}:
		default:
		}
	}
	return sync.OnceFunc(func() {
		if testMainLoop.holds.Add(-1) == 0 {
			testMainLoop.running.Lock()
			testMainLoop.running.Unlock()
		}
	})
}

func TestMain(m *testing.M) {
	testMainLoop.wake = make(chan struct{}, 1)
	initApple()
	go func() { os.Exit(m.Run()) }()
	loopCls := objc.GetClass("NSRunLoop")
	portCls := objc.GetClass("NSMachPort")
	dateCls := objc.GetClass("NSDate")
	if loopCls == 0 || portCls == 0 || dateCls == 0 {
		select {}
	}
	loop := objc.ID(loopCls).Send(sel("mainRunLoop"))
	mode := newNSString("kCFRunLoopDefaultMode")
	defer mode.Send(selRelease)
	loop.Send(sel("addPort:forMode:"), objc.ID(portCls).Send(sel("port")), mode)
	for {
		if testMainLoop.holds.Load() == 0 {
			<-testMainLoop.wake
			continue
		}
		testMainLoop.running.Lock()
		if testMainLoop.holds.Load() > 0 {
			withAutoreleasePool(func() {
				until := objc.ID(dateCls).Send(sel("dateWithTimeIntervalSinceNow:"), 0.02)
				loop.Send(sel("runMode:beforeDate:"), mode, until)
			})
		}
		testMainLoop.running.Unlock()
	}
}

func drainMainQueue(t *testing.T) {
	t.Helper()
	mainQ := defaultAppleMainQueue()
	if mainQ == 0 {
		return
	}
	done := make(chan struct{})
	block := objcblock.New(func(_ objc.Block) {
		close(done)
	})
	mainQ.Send(sel("addOperationWithBlock:"), block)
	block.Release()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for NSOperationQueue.mainQueue to drain")
	}
}

func TestAppleAutoreleasePoolLocksOSThread(t *testing.T) {
	initTestAppleRuntime(t)
	if pthreadSelfFn == nil {
		t.Skip("pthread_self unavailable")
	}
	prev := runtime.GOMAXPROCS(max(runtime.GOMAXPROCS(0), 4))
	defer runtime.GOMAXPROCS(prev)

	dir := t.TempDir()
	var mu sync.Mutex
	var wg sync.WaitGroup
	var threadMismatches atomic.Int64

	const workers = 8
	const iters = 32
	for worker := range workers {
		wg.Go(func() {
			for i := range iters {
				withAutoreleasePool(func() {
					before := pthreadSelfFn()
					// Allocate autoreleased Foundation objects inside the pool.
					_ = fileURLForPath(filepath.Join(dir, "probe.bin"))

					// Force blocking I/O, mutex contention, and scheduler yields that
					// would migrate an unlocked goroutine across OS threads.
					p := filepath.Join(dir, "io.bin")
					_ = writeAtomicFile(p, []byte("payload"))
					_, _ = os.ReadFile(p)
					mu.Lock()
					runtime.Gosched()
					mu.Unlock()
					if (worker+i)%4 == 0 {
						time.Sleep(time.Millisecond)
					}

					after := pthreadSelfFn()
					if before != after {
						threadMismatches.Add(1)
					}
				})
			}
		})
	}
	wg.Wait()

	if got := threadMismatches.Load(); got != 0 {
		t.Fatalf("goroutine migrated OS thread inside withAutoreleasePool %d times", got)
	}
}

func TestAppleMetadataQueryStopBeforeStartNoUAF(t *testing.T) {
	initTestAppleRuntime(t)
	if objcInitWeak == nil || objcLoadWeakRetained == nil || objcDestroyWeak == nil {
		t.Skip("libobjc weak reference helpers unavailable")
	}

	centerCls := objc.GetClass("NSNotificationCenter")
	opQueueCls := objc.GetClass("NSOperationQueue")
	if centerCls == 0 || opQueueCls == 0 {
		t.Skip("Foundation classes unavailable")
	}
	center := objc.ID(centerCls).Send(sel("defaultCenter"))

	queue := objc.ID(opQueueCls).Send(sel("new"))
	defer queue.Send(selRelease)
	queue.Send(sel("setMaxConcurrentOperationCount:"), 1)
	queue.Send(sel("setSuspended:"), true)

	origQueue := appleMainQueue
	appleMainQueue = func() objc.ID { return queue }
	defer func() { appleMainQueue = origQueue }()

	// Install a watcher and start NSMetadataQuery while the serial queue is suspended.
	appleWatch.mu.Lock()
	if appleWatch.watchers == nil {
		appleWatch.watchers = map[uint64]func(ChangeEvent){}
	}
	appleWatch.nextID++
	id := appleWatch.nextID
	appleWatch.watchers[id] = func(ChangeEvent) {}
	appleWatch.generation++
	gen := appleWatch.generation
	appleWatch.mu.Unlock()

	withAutoreleasePool(func() {
		startAppleMetadataQuery(center, gen)
	})

	appleWatch.mu.Lock()
	query := appleWatch.mdQuery
	appleWatch.mu.Unlock()
	if query == 0 {
		t.Fatal("expected startAppleMetadataQuery to install mdQuery")
	}

	var weakQuery objc.ID
	objcInitWeak(&weakQuery, query)
	defer objcDestroyWeak(&weakQuery)

	// Stop the watcher BEFORE the queued startBlock has executed.
	appleWatch.mu.Lock()
	delete(appleWatch.watchers, id)
	appleWatch.generation++
	kvObs, q, mdObs := detachAppleObserversLocked()
	appleWatch.mu.Unlock()
	stopAppleObservers(kvObs, q, mdObs)

	// query must remain alive while startBlock and stopBlock are queued (no UAF).
	if alive := objcLoadWeakRetained(&weakQuery); alive == 0 {
		t.Fatal("NSMetadataQuery was deallocated while main-queue start/stop blocks were still pending")
	} else {
		alive.Send(selRelease)
	}

	// Resume the queue; startBlock must observe cancellation and skip startQuery,
	// and stopBlock must run stopQuery + release.
	var startedAfterCancel atomic.Bool
	checkBlock := objcblock.New(func(_ objc.Block) {
		if alive := objcLoadWeakRetained(&weakQuery); alive != 0 {
			if objc.Send[bool](alive, sel("isStarted")) {
				startedAfterCancel.Store(true)
			}
			alive.Send(selRelease)
		}
	})
	queue.Send(sel("addOperationWithBlock:"), checkBlock)
	checkBlock.Release()

	queue.Send(sel("setSuspended:"), false)
	queue.Send(sel("waitUntilAllOperationsAreFinished"))

	if startedAfterCancel.Load() {
		t.Fatal("cancelled NSMetadataQuery was started after stop")
	}
	if alive := objcLoadWeakRetained(&weakQuery); alive != 0 {
		alive.Send(selRelease)
		t.Fatal("NSMetadataQuery leaked after startBlock and stopBlock drained")
	}
}

func TestAppleMetadataQueryABAGenerationCancelsStaleStart(t *testing.T) {
	initTestAppleRuntime(t)
	if objcInitWeak == nil || objcLoadWeakRetained == nil || objcDestroyWeak == nil {
		t.Skip("libobjc weak reference helpers unavailable")
	}

	centerCls := objc.GetClass("NSNotificationCenter")
	opQueueCls := objc.GetClass("NSOperationQueue")
	if centerCls == 0 || opQueueCls == 0 {
		t.Skip("Foundation classes unavailable")
	}
	center := objc.ID(centerCls).Send(sel("defaultCenter"))

	queue := objc.ID(opQueueCls).Send(sel("new"))
	defer queue.Send(selRelease)
	queue.Send(sel("setMaxConcurrentOperationCount:"), 1)
	queue.Send(sel("setSuspended:"), true)

	origQueue := appleMainQueue
	appleMainQueue = func() objc.ID { return queue }
	defer func() { appleMainQueue = origQueue }()

	// Session 1 starts while the queue is suspended.
	appleWatch.mu.Lock()
	if appleWatch.watchers == nil {
		appleWatch.watchers = map[uint64]func(ChangeEvent){}
	}
	appleWatch.nextID++
	id1 := appleWatch.nextID
	appleWatch.watchers[id1] = func(ChangeEvent) {}
	appleWatch.generation++
	gen1 := appleWatch.generation
	appleWatch.mu.Unlock()

	withAutoreleasePool(func() {
		startAppleMetadataQuery(center, gen1)
	})

	appleWatch.mu.Lock()
	query1 := appleWatch.mdQuery
	appleWatch.mu.Unlock()
	if query1 == 0 {
		t.Fatal("expected session 1 mdQuery")
	}
	var weak1 objc.ID
	objcInitWeak(&weak1, query1)
	defer objcDestroyWeak(&weak1)

	// Session 1 stops and Session 2 immediately starts before queue drains (ABA).
	appleWatch.mu.Lock()
	delete(appleWatch.watchers, id1)
	appleWatch.generation++
	kv1, q1, md1 := detachAppleObserversLocked()
	appleWatch.nextID++
	id2 := appleWatch.nextID
	appleWatch.watchers[id2] = func(ChangeEvent) {}
	appleWatch.generation++
	gen2 := appleWatch.generation
	appleWatch.mu.Unlock()

	stopAppleObservers(kv1, q1, md1)
	withAutoreleasePool(func() {
		startAppleMetadataQuery(center, gen2)
	})

	appleWatch.mu.Lock()
	query2 := appleWatch.mdQuery
	appleWatch.mu.Unlock()
	if query2 == 0 || query2 == query1 {
		t.Fatalf("expected distinct session 2 mdQuery, got query1=%v query2=%v", query1, query2)
	}
	var weak2 objc.ID
	objcInitWeak(&weak2, query2)
	defer objcDestroyWeak(&weak2)

	// Stop session 2 as well before draining so all queries cleanly finish and deallocate.
	appleWatch.mu.Lock()
	delete(appleWatch.watchers, id2)
	appleWatch.generation++
	kv2, q2, md2 := detachAppleObserversLocked()
	appleWatch.mu.Unlock()
	stopAppleObservers(kv2, q2, md2)

	queue.Send(sel("setSuspended:"), false)
	queue.Send(sel("waitUntilAllOperationsAreFinished"))

	if alive := objcLoadWeakRetained(&weak1); alive != 0 {
		alive.Send(selRelease)
		t.Fatal("session 1 NSMetadataQuery leaked after ABA cancellation")
	}
	if alive := objcLoadWeakRetained(&weak2); alive != 0 {
		alive.Send(selRelease)
		t.Fatal("session 2 NSMetadataQuery leaked after stop")
	}
}

func TestAppleConcurrentCloudAndWatchStress(t *testing.T) {
	initTestAppleRuntime(t)
	prev := runtime.GOMAXPROCS(max(runtime.GOMAXPROCS(0), 4))
	defer runtime.GOMAXPROCS(prev)

	release := holdMainLoop()
	defer release()

	centerCls := objc.GetClass("NSNotificationCenter")
	var center objc.ID
	if centerCls != 0 {
		center = objc.ID(centerCls).Send(sel("defaultCenter"))
	}

	var wg sync.WaitGroup

	// 1. Concurrent cloud KV/file operations under GOMAXPROCS > 1.
	for range 4 {
		wg.Go(func() {
			for range 25 {
				_, _ = platformGet("stress-key")
				_, _ = platformReadFile("stress.bin")
				_ = platformWriteFile("stress.bin", []byte("data"))
				_, _ = platformListFiles()
			}
		})
	}

	// 2. Concurrent platformWatchChanges start/stop loops.
	for range 4 {
		wg.Go(func() {
			for range 30 {
				stop := platformWatchChanges(func(ChangeEvent) {})
				runtime.Gosched()
				stop()
			}
		})
	}

	// 3. Direct NSMetadataQuery start/stop stress against real NSOperationQueue.mainQueue
	// so the metadata query path is exercised even on hosts without iCloud entitlements.
	if center != 0 {
		for range 4 {
			wg.Go(func() {
				for range 20 {
					appleWatch.mu.Lock()
					if appleWatch.watchers == nil {
						appleWatch.watchers = map[uint64]func(ChangeEvent){}
					}
					appleWatch.nextID++
					id := appleWatch.nextID
					appleWatch.watchers[id] = func(ChangeEvent) {}
					needStart := len(appleWatch.watchers) == 1
					var gen uint64
					if needStart {
						appleWatch.generation++
						gen = appleWatch.generation
					}
					appleWatch.mu.Unlock()

					if needStart {
						withAutoreleasePool(func() {
							startAppleMetadataQuery(center, gen)
						})
					}
					runtime.Gosched()

					appleWatch.mu.Lock()
					delete(appleWatch.watchers, id)
					var kvObs, q objc.ID
					var mdObs []objc.ID
					if len(appleWatch.watchers) == 0 {
						appleWatch.generation++
						kvObs, q, mdObs = detachAppleObserversLocked()
					}
					appleWatch.mu.Unlock()
					if kvObs != 0 || q != 0 || len(mdObs) > 0 {
						stopAppleObservers(kvObs, q, mdObs)
					}
				}
			})
		}
	}

	wg.Wait()
	drainMainQueue(t)

	appleWatch.mu.Lock()
	remainingWatchers := len(appleWatch.watchers)
	remainingQuery := appleWatch.mdQuery
	appleWatch.mu.Unlock()
	if remainingWatchers != 0 || remainingQuery != 0 {
		t.Fatalf("leaked watch state after stress: watchers=%d mdQuery=%v", remainingWatchers, remainingQuery)
	}
}

func TestAppleICloudPlaceholderHelpers(t *testing.T) {
	for _, tc := range []struct {
		base   string
		want   string
		wantOK bool
	}{
		{".save.json.icloud", "save.json", true},
		{".slot1.sav.icloud", "slot1.sav", true},
		{".a.icloud", "a", true},
		{"save.json", "", false},
		{".icloud", "", false},
		{"..icloud", "", false},
		{"...icloud", "", false},
		{"..hidden.icloud", "", false},
		{".nsgo-cloud-123456", "", false},
		{".nsgo-cloud-123456.icloud", "nsgo-cloud-123456", true},
		{".DS_Store", "", false},
	} {
		got, ok := icloudPlaceholderName(tc.base)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("icloudPlaceholderName(%q) = (%q, %v), want (%q, %v)", tc.base, got, ok, tc.want, tc.wantOK)
		}
	}

	gotPath := icloudPlaceholderPath(filepath.Join("/tmp/docs", "saves", "slot1.sav"))
	wantPath := filepath.Join("/tmp/docs", "saves", ".slot1.sav.icloud")
	if gotPath != wantPath {
		t.Errorf("icloudPlaceholderPath = %q, want %q", gotPath, wantPath)
	}
}

func TestAppleListFilesAndReadFilePlaceholders(t *testing.T) {
	initTestAppleRuntime(t)
	dir := t.TempDir()

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Real local files.
	writeFile("local.json", `{"local":true}`)
	writeFile("nested/real.sav", "real-save")

	// Evicted iCloud placeholders (only .<name>.icloud present on disk).
	writeFile(".evicted.json.icloud", "placeholder-plist")
	writeFile("saves/.slot1.sav.icloud", "placeholder-plist")

	// Both local file and placeholder present (must be deduplicated and readable).
	writeFile("both.sav", "local-wins")
	writeFile(".both.sav.icloud", "placeholder-plist")

	// Temporary files and unrelated dotfiles that must stay hidden.
	writeFile(".nsgo-cloud-123456", "tmp")
	writeFile("saves/.nsgo-cloud-999999", "tmp")
	writeFile(".DS_Store", "junk")
	writeFile(".icloud", "junk")
	writeFile("..icloud", "junk")
	writeFile("..hidden.icloud", "junk")

	// A directory whose name happens to look like a placeholder must not count as a file placeholder.
	if err := os.MkdirAll(filepath.Join(dir, ".dir-only.icloud"), 0o755); err != nil {
		t.Fatal(err)
	}

	origDir := appleUbiquityDir
	origStart := appleStartDownload
	defer func() {
		appleUbiquityDir = origDir
		appleStartDownload = origStart
	}()

	var downloadCalls [][2]string
	appleUbiquityDir = func() (string, error) { return dir, nil }
	appleStartDownload = func(placeholder, full string) {
		downloadCalls = append(downloadCalls, [2]string{placeholder, full})
	}

	names, err := platformListFiles()
	if err != nil {
		t.Fatalf("platformListFiles failed: %v", err)
	}
	wantNames := []string{"both.sav", "evicted.json", "local.json", "nested/real.sav", "saves/slot1.sav"}
	if !slices.Equal(names, wantNames) {
		t.Fatalf("platformListFiles = %v, want %v", names, wantNames)
	}

	// Reading an evicted placeholder starts download and returns ErrDownloading (never ErrNotFound).
	for _, evicted := range []string{"evicted.json", "saves/slot1.sav"} {
		downloadCalls = nil
		data, err := platformReadFile(evicted)
		if !errors.Is(err, ErrDownloading) {
			t.Fatalf("platformReadFile(%q) err = %v, want ErrDownloading", evicted, err)
		}
		if errors.Is(err, ErrNotFound) {
			t.Fatalf("platformReadFile(%q) must not match ErrNotFound", evicted)
		}
		if data != nil {
			t.Fatalf("platformReadFile(%q) data = %q, want nil", evicted, data)
		}
		full := filepath.Join(dir, filepath.FromSlash(evicted))
		wantPlaceholder := icloudPlaceholderPath(full)
		if len(downloadCalls) != 1 || downloadCalls[0][0] != wantPlaceholder || downloadCalls[0][1] != full {
			t.Fatalf("downloadCalls for %q = %v, want [[%q %q]]", evicted, downloadCalls, wantPlaceholder, full)
		}
	}

	// Reading a missing file with neither local file nor placeholder returns ErrNotFound without requesting a download.
	downloadCalls = nil
	if _, err := platformReadFile("missing.json"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("platformReadFile(missing) = %v, want ErrNotFound", err)
	}
	if len(downloadCalls) != 0 {
		t.Fatalf("missing file unexpectedly requested download: %v", downloadCalls)
	}

	// Directory named like a placeholder returns ErrNotFound.
	if _, err := platformReadFile("dir-only"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("platformReadFile(dir-only) = %v, want ErrNotFound", err)
	}

	// Reading real local files succeeds without requesting a download.
	downloadCalls = nil
	if got, err := platformReadFile("local.json"); err != nil || string(got) != `{"local":true}` {
		t.Fatalf("platformReadFile(local.json) = (%q, %v)", got, err)
	}
	if got, err := platformReadFile("both.sav"); err != nil || string(got) != "local-wins" {
		t.Fatalf("platformReadFile(both.sav) = (%q, %v)", got, err)
	}
	if len(downloadCalls) != 0 {
		t.Fatalf("local files unexpectedly requested download: %v", downloadCalls)
	}

	// Once iCloud finishes materializing the file, ReadFile returns its bytes.
	if err := os.Remove(filepath.Join(dir, ".evicted.json.icloud")); err != nil {
		t.Fatal(err)
	}
	writeFile("evicted.json", `{"progress":42}`)
	if got, err := platformReadFile("evicted.json"); err != nil || string(got) != `{"progress":42}` {
		t.Fatalf("platformReadFile(evicted.json) after download = (%q, %v)", got, err)
	}
}
