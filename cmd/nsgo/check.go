package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// nsgo check: the catalogs and their code, go vet, then the checks of the app's plugins, such as
// nsgo-tsx's type-checking. A directory without nsgo.yaml has no plugins; one with nsgo.yaml but no Go,
// as a package's TSX app that a host runs, has nothing to vet, and runs its plugins' checks alone.

// check checks p: its catalogs, go vet and its plugins' checks. Without targets go vet runs for the host, and in NSGo's repository for the dev client too; with targets it runs for them alone, up to jobs at once (checkTargets), defaulting to half the CPUs when jobs is 0, with each command's compile workers (-p) set by compileWorkers(slots). Checks of one module wait for each other (lockCheck).
func check(ctx context.Context, p *project, target string, jobs int) error {
	if jobs < 0 {
		return fmt.Errorf("-jobs is %d; use 1 or more, or 0 for half the CPUs", jobs)
	}
	unlock, err := lockCheck(ctx, p.Dir)
	if err != nil {
		return err
	}
	defer unlock()
	if err := checkGoFormat(ctx, p, jobs); err != nil {
		return err
	}
	if !p.bare {
		if err := p.checkWebMeta(); err != nil {
			return err
		}
	}
	if err := checkModuleComponents(ctx, p); err != nil {
		return err
	}
	s := begin("checking catalogs")
	if err := p.prepareCatalogs(ctx, true, "./..."); err != nil {
		s.fail()
		return err
	}
	s.done("checked catalogs", "")
	if err := checkCopies(p.Dir); err != nil {
		return err
	}
	if !p.bare && !hasGo(p.Dir) {
		return p.checkPlugins(ctx)
	}
	ctx = withSmallJSONCache(ctx)
	if target == "" {
		if err := checkHost(ctx, p, jobs); err != nil {
			return err
		}
	} else if err := checkTargets(ctx, p, target, jobs); err != nil {
		return err
	}
	if p.bare {
		return nil
	}
	return p.checkPlugins(ctx)
}

// checkHost vets p for the host and, in NSGo's own repository, the dev client.
func checkHost(ctx context.Context, p *project, jobs int) error {
	s := begin("vetting")
	var hostEnv []string
	if target := hostTargetName(); target != "" && !p.bare {
		env, err := vetEnvFor(ctx, p, target)
		if err == nil {
			if p.targetCgoEnabled(target) {
				hostEnv = env
			}
			var warnings []string
			warnings, err = checkTargetCgo(ctx, p, target, env)
			for _, w := range warnings {
				warn("%s", w)
			}
		}
		if err != nil {
			s.fail()
			return err
		}
	}
	if err := vetVariants(ctx, p, hostEnv, nil, compileWorkers(1)); err != nil {
		s.fail()
		return err
	}
	s.done("vetted", "")
	if target := hostTargetName(); target != "" {
		for _, w := range checkLinkedModuleTargets(ctx, p, target, hostEnv, nil) {
			warn("%s", w)
		}
	}
	// The dev client builds only into nsgo dev's builds, which take the nsgodev tag, and the automation agent with nsgoautomation, so NSGo's own repository vets them as they build them.
	if path, err := importPathOf(p.Dir); err == nil && path == nsgoModule {
		s = begin("vetting the dev client")
		vetTasks := []func(context.Context, int) error{
			func(ctx context.Context, w int) error {
				return goToolWithTags(ctx, p, nil, []string{"nsgodev"}, vetArgs(w, ".", "./internal/dev")...)
			},
			func(ctx context.Context, w int) error {
				return vetAutomation(ctx, p, []string{"GOOS=darwin", "GOARCH=arm64", "CGO_ENABLED=0"}, w, "macos")
			},
			func(ctx context.Context, w int) error {
				return goToolWithTags(ctx, p, []string{"GOOS=android", "GOARCH=arm64", "CGO_ENABLED=0"}, []string{"nsgodev", "nsgoautomation"}, vetArgs(w, ".", "./internal/dev", "./nsgotest", "./internal/platform/android")...)
			},
			func(ctx context.Context, w int) error {
				return goToolWithTags(ctx, p, []string{"GOOS=windows", "GOARCH=arm64", "CGO_ENABLED=0"}, []string{"nsgodev", "nsgoautomation"}, vetArgs(w, ".", "./internal/dev", "./nsgotest", "./internal/platform/windows")...)
			},
			func(ctx context.Context, w int) error {
				return goToolWithTags(ctx, p, []string{"GOOS=js", "GOARCH=wasm"}, []string{"nsgodev", "nsgoautomation"}, vetArgs(w, ".", "./internal/dev", "./nsgotest", "./internal/platform/web")...)
			},
		}
		if runtime.GOOS == "linux" {
			vetTasks = append(vetTasks, func(ctx context.Context, w int) error {
				return vetAutomation(ctx, p, nil, w, "linux")
			})
		}
		if err := runCheckTasks(ctx, jobs, vetTasks); err != nil {
			s.fail()
			return err
		}
		s.done("vetted the dev client", "")
	}
	repo, err := nsgoRepositoryOf(p)
	if err != nil || repo == nil {
		return err
	}
	s = begin("checking go fix")
	fixTasks := []func(context.Context, int) error{
		func(ctx context.Context, w int) error {
			return repo.fix(ctx, nil, nil, w, "./...")
		},
		func(ctx context.Context, w int) error {
			return repo.fix(ctx, nil, []string{"nsgodev"}, w, ".", "./internal/dev")
		},
	}
	if err := runCheckTasks(ctx, jobs, fixTasks); err != nil {
		s.fail()
		return err
	}
	s.done("checked go fix", "")
	return nil
}

// nsgoRepository is NSGo's own module as nsgo check guards it with go fix -diff: root is the project at the module's root, and sub the checked directory relative to it, "." at the root.
type nsgoRepository struct {
	root *project
	sub  string
}

// nsgoRepositoryOf is the NSGo module p's directory is in, or nil when it is in another module. A directory below the root is in it too, so checking a single package of NSGo still runs the go fix guard CI runs at the root, over that package's tree.
func nsgoRepositoryOf(p *project) (*nsgoRepository, error) {
	dir, err := filepath.Abs(p.Dir)
	if err != nil {
		return nil, err
	}
	root := moduleRootOf(dir)
	if module, err := importPathOf(root); err != nil || module != nsgoModule {
		return nil, nil
	}
	sub, err := filepath.Rel(root, dir)
	if err != nil {
		return nil, err
	}
	if sub == "." {
		return &nsgoRepository{root: p, sub: "."}, nil
	}
	rootProject, err := loadOrDir(root)
	if err != nil {
		return nil, err
	}
	return &nsgoRepository{root: rootProject, sub: filepath.ToSlash(sub)}, nil
}

// fix runs go fix -diff at the module's root for the part of patterns, written from the root, in the checked tree; it does nothing when none is.
func (r *nsgoRepository) fix(ctx context.Context, env, extra []string, jobs int, patterns ...string) error {
	patterns = patternsInTree(r.sub, patterns)
	if len(patterns) == 0 {
		return nil
	}
	return goToolWithTags(ctx, r.root, env, extra, fixArgs(jobs, patterns...)...)
}

// patternsInTree is the part of patterns, package patterns written from the module's root such as ".", "./internal/dev" or "./internal/platform/...", that falls in the tree of the root-relative directory sub: a pattern whose packages are all in it as is, and a /... pattern that holds sub narrowed to sub's tree.
func patternsInTree(sub string, patterns []string) []string {
	if sub == "." {
		return patterns
	}
	within := func(dir, tree string) bool {
		return tree == "." || dir == tree || strings.HasPrefix(dir, tree+"/")
	}
	var in []string
	for _, pattern := range patterns {
		dir, recursive := strings.CutSuffix(pattern, "/...")
		dir = path.Clean(dir)
		switch {
		case within(dir, sub):
			in = append(in, pattern)
		case recursive && within(sub, dir):
			in = append(in, "./"+sub+"/...")
		}
	}
	return in
}

// runCheckTasks runs independent check tasks concurrently (up to jobs or half the CPUs),
// bounding each command's -p so total compiler concurrency stays within the machine's CPUs.
func runCheckTasks(ctx context.Context, jobs int, tasks []func(context.Context, int) error) error {
	if len(tasks) <= 1 || hasCustomRunner(ctx) {
		for _, fn := range tasks {
			if err := fn(ctx, compileWorkers(1)); err != nil {
				return err
			}
		}
		return nil
	}
	conc := jobs
	if conc <= 0 {
		conc = max(1, runtime.NumCPU()/2)
	}
	conc = min(conc, len(tasks))
	workerP := compileWorkers(conc)
	taskCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make([]error, len(tasks))
	slots := make(chan struct{}, conc)
	var wg sync.WaitGroup
	for i, fn := range tasks {
		select {
		case slots <- struct{}{}:
		case <-taskCtx.Done():
		}
		if taskCtx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-slots }()
			if err := fn(taskCtx, workerP); err != nil {
				errs[i] = err
				cancel()
			}
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

// vetAutomation checks the tagged agent and the platform surface it drives.
func vetAutomation(ctx context.Context, p *project, env []string, jobs int, platform string) error {
	return goToolWithTags(ctx, p, env, []string{"nsgodev", "nsgoautomation"}, vetArgs(jobs, ".", "./internal/dev", "./nsgotest", "./internal/platform/"+platform)...)
}

// vetArgs is go vet's arguments for patterns, with -p jobs when jobs is above 0.
func vetArgs(jobs int, patterns ...string) []string {
	args := []string{"vet"}
	if jobs > 0 {
		args = append(args, "-p", strconv.Itoa(jobs))
	}
	return append(args, patterns...)
}

// fixArgs is go fix's arguments for checking modernization without modifying files, with -p jobs when jobs is above 0.
func fixArgs(jobs int, patterns ...string) []string {
	args := []string{"fix", "-diff"}
	if jobs > 0 {
		args = append(args, "-p", strconv.Itoa(jobs))
	}
	return append(args, patterns...)
}

// vetVariants checks the app as a local build and, if configured, as a release build. A variant with no packages is a skip only when neither has packages.
func vetVariants(ctx context.Context, p *project, env, extra []string, jobs int, patterns ...string) error {
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	args := vetArgs(jobs, patterns...)
	base := goToolWithTags(ctx, p, env, extra, args...)
	if len(p.Build.ReleaseTags) == 0 || ctx.Err() != nil {
		return base
	}
	release := *p
	release.buildReleaseTags = true
	tagged := goToolWithTags(ctx, &release, env, extra, args...)
	if ctx.Err() == nil {
		baseEmpty := base != nil && base.Error() == emptyVetError
		taggedEmpty := tagged != nil && tagged.Error() == emptyVetError
		if baseEmpty && taggedEmpty {
			return base
		}
		if baseEmpty {
			base = nil
		}
		if taggedEmpty {
			tagged = nil
		}
	}
	if tagged == nil {
		return base
	}
	tagged = fmt.Errorf("release tags: %w", tagged)
	if base == nil {
		return tagged
	}
	return errors.Join(base, tagged)
}

// checkTargetCgo uses the same package patterns and tag variants as vet, but
// still probes both slices of a universal build even when vet runs only once.
func checkTargetCgo(ctx context.Context, p *project, target string, env []string) ([]string, error) {
	var envs [][]string
	if target == "macos_universal" {
		for _, arch := range []string{"arm64", "amd64"} {
			if !p.targetCgoEnabled("macos_" + goArchName(arch)) {
				envs = append(envs, []string{"GOOS=darwin", "GOARCH=" + arch, "CGO_ENABLED=0"})
			}
		}
	} else if checksCgo(env) {
		envs = [][]string{env}
	}
	if len(envs) == 0 {
		return nil, nil
	}
	var warnings []string
	var errs []error
	extra := targetTags(target)
	for _, e := range envs {
		name := cgoTargetName(target, e)
		seen := map[cgoDiagnostic]bool{}
		for _, release := range []bool{false, true} {
			if release && (len(p.Build.ReleaseTags) == 0 || p.buildReleaseTags || ctx.Err() != nil) {
				break
			}
			variant := *p
			variant.buildReleaseTags = variant.buildReleaseTags || release
			tags, err := goTags(ctx, &variant, e, extra...)
			if err != nil {
				return warnings, err
			}
			ds, err := inspectAppCgo(ctx, p.Dir, e, tags, []string{"-test"}, "", "./...")
			if err != nil {
				return warnings, err
			}
			ds = slices.DeleteFunc(ds, func(d cgoDiagnostic) bool {
				duplicate := seen[d]
				seen[d] = true
				return duplicate
			})
			if err := reportCgo(name, ds, func(w string) { warnings = append(warnings, w) }); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return warnings, errors.Join(errs...)
}

const emptyVetReason = "no packages match ./... under the build constraints"

// goTool prefixes Go's diagnostics with the command that failed. Match
// the whole diagnostic so a package-load or vet error is never a skip.
const emptyVetError = `go vet failed
go: warning: "./..." matched no packages
no packages to vet`

// checkTargetOrder returns indices into names so full base targets dispatch
// before narrowed sibling targets (vetBaseTarget != ""). Base targets finish
// sooner to warm shared GOCACHE entries and shorter narrowed siblings fill the
// worker pool's tail while outcomes keep the caller's target order.
func checkTargetOrder(names, active []string) []int {
	base := make([]int, 0, len(names))
	narrowed := make([]int, 0, len(names))
	for i, name := range names {
		if vetBaseTarget(name, active) != "" {
			narrowed = append(narrowed, i)
		} else {
			base = append(base, i)
		}
	}
	return append(base, narrowed...)
}

// checkTargets vets the requested targets, up to jobs at once (half the CPUs
// when jobs is 0), bounding each go vet and go fix invocation with
// compileWorkers(slots). It skips empty package sets and, only for Apple mobile
// targets included through all, unavailable SDKs. Failures do not stop the
// other targets, but cancellation stops starting new ones.
func checkTargets(ctx context.Context, p *project, target string, jobs int) error {
	requested := strings.Split(target, ",")
	names, err := expandTargets(requested)
	if err != nil {
		return err
	}
	repository := false
	var repo *nsgoRepository
	var idx *checkIndex
	atRoot := false
	if p != nil {
		path, err := importPathOf(p.Dir)
		repository = err == nil && path == nsgoModule
		if repo, err = nsgoRepositoryOf(p); err != nil {
			return err
		}
		if ctx.Err() == nil {
			idx = loadCheckIndex(moduleRootOf(p.Dir))
			if idx != nil {
				if absDir, err := filepath.Abs(p.Dir); err == nil && absDir == idx.root {
					atRoot = true
				}
			}
		}
	}
	// Each target's outcome stands at its index, so the skips, warnings and failures are reported in the targets' order whichever finishes first.
	type outcome struct {
		err error
		// why is set when the target was skipped.
		why      string
		warnings []string
	}
	outcomes := make([]outcome, len(names))
	var activeNames []string
	for i, name := range names {
		_, _, apple := appleOSOf(name)
		optional := apple && slices.Contains(requested, "all") && !slices.Contains(requested, name)
		if optional && runtime.GOOS != "darwin" {
			outcomes[i].why = "they need macOS with Xcode"
			continue
		}
		activeNames = append(activeNames, name)
	}
	active := len(activeNames)
	slotCount := jobs
	if slotCount == 0 {
		slotCount = max(1, runtime.NumCPU()/2)
	}
	slotCount = max(1, min(slotCount, active))
	workerP := compileWorkers(slotCount)
	slots := make(chan struct{}, slotCount)
	var fixMu sync.Mutex
	fixSeen := map[string]bool{}
	fixClaimed := map[string]map[string]bool{}
	narrowVet := func(name string, env []string) ([]string, bool) {
		if idx == nil || !atRoot || len(p.Build.ReleaseTags) > 0 || hasCustomRunner(ctx) {
			return []string{"./..."}, true
		}
		baseName := vetBaseTarget(name, activeNames)
		if baseName == "" {
			return []string{"./..."}, true
		}
		baseEnv, bErr := vetEnvFor(ctx, p, baseName)
		if bErr != nil || !slices.Equal(baseEnv, env) {
			return []string{"./..."}, true
		}
		effBaseTags, t1Err := goTags(ctx, p, baseEnv, targetTags(baseName)...)
		effTargetTags, t2Err := goTags(ctx, p, env, targetTags(name)...)
		if t1Err != nil || t2Err != nil {
			return []string{"./..."}, true
		}
		if !idx.hasActivePackages(baseEnv, effBaseTags) || !idx.hasActivePackages(env, effTargetTags) {
			return []string{"./..."}, true
		}
		baseEval := idx.eval(baseEnv, effBaseTags)
		targetEval := idx.eval(env, effTargetTags)
		pats, allActive := idx.narrowPatterns(targetEval, []string{"./..."}, idx.affectedSet(baseEval, targetEval))
		if allActive {
			return []string{"./..."}, true
		}
		return pats, len(pats) > 0
	}
	narrowOverlay := func(name string, env, extraTags []string, baseRunsOverlay bool, scopePatterns ...string) ([]string, bool) {
		if idx == nil || !atRoot {
			return scopePatterns, true
		}
		baseTags := targetTags(name)
		effBaseTags, t1Err := goTags(ctx, p, env, baseTags...)
		effOverlayTags, t2Err := goTags(ctx, p, env, slices.Concat(baseTags, extraTags)...)
		if t1Err != nil || t2Err != nil {
			return scopePatterns, true
		}
		baseEval := idx.eval(env, effBaseTags)
		overlayEval := idx.eval(env, effOverlayTags)
		sets := []map[string]bool{idx.affectedSet(baseEval, overlayEval)}
		if baseRunsOverlay {
			if baseName := vetBaseTarget(name, activeNames); baseName != "" {
				if baseEnv, bErr := vetEnvFor(ctx, p, baseName); bErr == nil && slices.Equal(baseEnv, env) {
					if baseOverlayTags, btErr := goTags(ctx, p, baseEnv, slices.Concat(targetTags(baseName), extraTags)...); btErr == nil {
						baseOverlayEval := idx.eval(baseEnv, baseOverlayTags)
						sets = append(sets, idx.affectedSet(baseOverlayEval, overlayEval))
					}
				}
			}
		}
		pats, allActive := idx.narrowPatterns(overlayEval, scopePatterns, sets...)
		if allActive {
			return scopePatterns, true
		}
		return pats, len(pats) > 0
	}
	claimFix := func(env, extraTags []string, scopePatterns ...string) ([]string, bool) {
		treePatterns := patternsInTree(repo.sub, scopePatterns)
		if len(treePatterns) == 0 {
			return nil, false
		}
		if idx == nil {
			return treePatterns, true
		}
		effTags, tErr := goTags(ctx, repo.root, env, extraTags...)
		if tErr != nil {
			return treePatterns, true
		}
		ev := idx.eval(env, effTags)
		keys := idx.fixKeys(ev)
		candidates := idx.matchingPackages(treePatterns)
		fixMu.Lock()
		defer fixMu.Unlock()
		activeCount := 0
		var claimed []string
		for _, pkg := range candidates {
			sig := ev[pkg.relDir].allSig
			if !pkg.uncertain && sig == "" {
				continue
			}
			activeCount++
			if pkg.uncertain {
				claimed = append(claimed, pkg.pattern)
				continue
			}
			seen := fixClaimed[pkg.relDir]
			if seen == nil {
				seen = map[string]bool{}
				fixClaimed[pkg.relDir] = seen
			}
			if key := keys[pkg.relDir]; !seen[key] {
				seen[key] = true
				claimed = append(claimed, pkg.pattern)
			}
		}
		if len(claimed) == 0 {
			return nil, false
		}
		if len(claimed) == activeCount {
			return treePatterns, true
		}
		return claimed, true
	}
	var wg sync.WaitGroup
	for _, i := range checkTargetOrder(names, activeNames) {
		name := names[i]
		if ctx.Err() != nil {
			break
		}
		if outcomes[i].why != "" {
			continue
		}
		_, _, apple := appleOSOf(name)
		optional := apple && slices.Contains(requested, "all") && !slices.Contains(requested, name)
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-slots }()
			env, err := vetEnvFor(ctx, p, name)
			if err != nil && optional && ctx.Err() == nil {
				outcomes[i].why = err.Error()
				return
			}
			s := begin("vetting for %s", name)
			if err == nil {
				warnings, cgoErr := checkTargetCgo(ctx, p, name, env)
				outcomes[i].warnings = warnings
				if cgoErr != nil {
					s.fail()
					outcomes[i].err = cgoErr
					return
				}
			}
			if err == nil {
				if pats, run := narrowVet(name, env); run {
					err = vetVariants(ctx, p, env, targetTags(name), workerP, pats...)
					if err != nil && ctx.Err() == nil && err.Error() == emptyVetError {
						s.fail()
						outcomes[i].why = emptyVetReason
						return
					}
				}
			}
			if err == nil && repository {
				// The test hosts build only with nsgotest, which no app build sets, and each must implement testhost.Surface, so the repository vets them for every target it checks.
				if pats, run := narrowOverlay(name, env, []string{"nsgotest"}, true, "./internal/platform/..."); run {
					err = goToolWithTags(ctx, p, env, slices.Concat(targetTags(name), []string{"nsgotest"}), vetArgs(workerP, pats...)...)
					if err != nil {
						err = fmt.Errorf("test hosts: %w", err)
					}
				}
				if err == nil && (strings.HasPrefix(name, "macos_") || strings.HasPrefix(name, "windows_")) {
					baseHasAutoHost := false
					if baseName := vetBaseTarget(name, activeNames); baseName != "" {
						baseHasAutoHost = strings.HasPrefix(baseName, "macos_") || strings.HasPrefix(baseName, "windows_")
					}
					if pats, run := narrowOverlay(name, env, []string{"nsgoautomation"}, baseHasAutoHost, "./internal/platform/..."); run {
						err = goToolWithTags(ctx, p, env, slices.Concat(targetTags(name), []string{"nsgoautomation"}), vetArgs(workerP, pats...)...)
						if err != nil {
							err = fmt.Errorf("automation hosts: %w", err)
						}
					}
				}
			}
			if err == nil && repository && targetSupportsAutomation(name) {
				baseHasAuto := false
				if baseName := vetBaseTarget(name, activeNames); baseName != "" {
					baseHasAuto = targetSupportsAutomation(baseName)
				}
				if pats, run := narrowOverlay(name, env, []string{"nsgodev", "nsgoautomation"}, baseHasAuto, ".", "./internal/dev", "./nsgotest", "./internal/platform/..."); run {
					err = goToolWithTags(ctx, p, env, slices.Concat(targetTags(name), []string{"nsgodev", "nsgoautomation"}), vetArgs(workerP, pats...)...)
					if err != nil {
						err = fmt.Errorf("automation: %w", err)
					}
				}
			}
			hostDev := false
			if err == nil && repository && name == hostTargetName() {
				if goflags, gfErr := goFlags(ctx, p.Dir, env); gfErr == nil && !slices.Contains(goFlagTags(goflags), "nsgodev") {
					hostDev = true
					// Cover the host's nsgodev-without-nsgoautomation build (e.g. internal/dev/automation_off.go) when vetting target lists including the host.
					err = goToolWithTags(ctx, p, env, []string{"nsgodev"}, vetArgs(workerP, ".", "./internal/dev")...)
					if err != nil {
						err = fmt.Errorf("dev client: %w", err)
					}
				}
			}
			if err == nil && repository && (strings.HasPrefix(name, "miniprogram_") || strings.HasPrefix(name, "minigame_")) {
				// Mini programs and mini games build their own nsgodev transport without net/http.
				baseHasMiniDev := false
				if baseName := vetBaseTarget(name, activeNames); baseName != "" {
					baseHasMiniDev = strings.HasPrefix(baseName, "miniprogram_") || strings.HasPrefix(baseName, "minigame_")
				}
				if pats, run := narrowOverlay(name, env, []string{"nsgodev"}, baseHasMiniDev, ".", "./internal/dev", "./internal/devtools", "./internal/backend"); run {
					err = goToolWithTags(ctx, p, env, slices.Concat(targetTags(name), []string{"nsgodev"}), vetArgs(workerP, pats...)...)
					if err != nil {
						err = fmt.Errorf("dev client: %w", err)
					}
				}
			}
			if err == nil && repository && strings.HasPrefix(name, "minigame_") {
				// A mini game that draws with shaders builds without nsgo_noshader, which takes the screen's WebGL code in.
				baseHasWebGL := false
				if baseName := vetBaseTarget(name, activeNames); baseName != "" {
					baseHasWebGL = strings.HasPrefix(baseName, "minigame_")
				}
				if !baseHasWebGL {
					err = goToolWithTags(ctx, p, env, minigameGPUTags, vetArgs(workerP, "./internal/platform/miniprogram/...", "./internal/platform/webgl/...")...)
					if err != nil {
						err = fmt.Errorf("WebGL: %w", err)
					}
				}
			}
			if err == nil && repo != nil {
				key := fixDedupKey(env, targetTags(name))
				fixMu.Lock()
				runFix := !fixSeen[key]
				if runFix {
					fixSeen[key] = true
				}
				fixMu.Unlock()
				if runFix {
					// Guard each distinct GOOS, GOARCH, cgo setting and target-tag set with go fix -diff, skipping packages whose active Go files and module-local dependencies' files another target in this run already checked.
					if pats, run := claimFix(env, targetTags(name), "./..."); run {
						err = repo.fix(ctx, env, targetTags(name), workerP, pats...)
					}
					if err == nil {
						if pats, run := claimFix(env, slices.Concat(targetTags(name), []string{"nsgotest"}), "./internal/platform/..."); run {
							err = repo.fix(ctx, env, slices.Concat(targetTags(name), []string{"nsgotest"}), workerP, pats...)
						}
					}
				}
				// The host's dev client is outside the deduplicated pass, so a sibling target with the same key never skips it.
				if err == nil && hostDev {
					err = repo.fix(ctx, env, []string{"nsgodev"}, workerP, ".", "./internal/dev")
				}
				if err != nil {
					err = fmt.Errorf("go fix: %w", err)
				}
			}
			if err != nil {
				s.fail()
				outcomes[i].err = fmt.Errorf("%s: %w", name, err)
				return
			}
			outcomes[i].warnings = append(outcomes[i].warnings, checkLinkedModuleTargets(ctx, p, name, env, targetTags(name))...)
			if !repository && strings.HasPrefix(name, "miniprogram_") {
				if use, err := shaderUse(ctx, p, env, targetTags(name)...); err == nil && use != "" {
					outcomes[i].warnings = append(outcomes[i].warnings, name+": "+miniProgramShaderWarning(use))
				}
			}
			s.done("vetted for "+name, "")
		})
	}
	wg.Wait()
	var skipped []string
	// An SDK warning keeps the first lookup error as before, but empty
	// package sets have their own reason. Report both in target order.
	var why string
	var failures []error
	vetted := false
	for i, o := range outcomes {
		switch {
		case o.why != "":
			if why != "" && (why == emptyVetReason) != (o.why == emptyVetReason) {
				warn("skipped %s: %s", strings.Join(skipped, ", "), why)
				skipped = skipped[:0]
			}
			if len(skipped) == 0 {
				why = o.why
			}
			skipped = append(skipped, names[i])
		case o.err != nil:
			failures = append(failures, o.err)
		default:
			vetted = true
		}
		for _, w := range o.warnings {
			warn("%s", w)
		}
	}
	if err := ctx.Err(); err != nil {
		failures = append(failures, err)
	}
	if len(skipped) > 0 {
		warn("skipped %s: %s", strings.Join(skipped, ", "), why)
	}
	if !vetted && len(failures) == 0 {
		return errors.New("nothing was vetted: every requested target was skipped")
	}
	return errors.Join(failures...)
}

// fixDedupKey identifies the GOOS, GOARCH, cgo setting and target build tags that determine which Go source files go fix analyzes for a target.
func fixDedupKey(env, extra []string) string {
	return strings.Join([]string{lastEnvValue(env, "GOOS"), lastEnvValue(env, "GOARCH"), lastEnvValue(env, "CGO_ENABLED"), strings.Join(extra, ",")}, "\x00")
}

// lockCheck waits until no other nsgo check runs in dir's module, saying once which process it waits for, and returns what ends its own turn. The lock is the operating system's on .nsgo/check.lock at the module's root, so a check that crashed or was killed holds it no longer; the file stays, as removing it would let a check that opened it before take a lock no later one sees.
func lockCheck(ctx context.Context, dir string) (unlock func(), err error) {
	root := moduleRootOf(dir)
	if err := os.MkdirAll(filepath.Join(root, ".nsgo"), 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(root, ".nsgo", "check.lock")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	var tick *time.Ticker
	for {
		locked, err := tryLockFile(f)
		if err != nil {
			f.Close()
			return nil, fmt.Errorf("locking %s: %w", rel(path), err)
		}
		if locked {
			break
		}
		if tick == nil {
			holder := "another nsgo check"
			if data, err := os.ReadFile(path); err == nil {
				if pid := strings.TrimSpace(string(data)); pid != "" {
					holder += " (pid " + pid + ")"
				}
			}
			note("%s is checking %s; waiting for it", holder, rel(root))
			tick = time.NewTicker(250 * time.Millisecond)
			defer tick.Stop()
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-tick.C:
		}
	}
	// The pid is only for the message above; a write that fails leaves it out.
	if f.Truncate(0) == nil {
		f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	}
	return func() {
		f.Truncate(0)
		unlockFile(f)
		f.Close()
	}, nil
}

// moduleRootOf is the directory of the go.mod dir is in, or dir outside any module.
func moduleRootOf(dir string) string {
	for mod := dir; ; mod = filepath.Dir(mod) {
		if _, err := os.Stat(filepath.Join(mod, "go.mod")); err == nil {
			return mod
		}
		if filepath.Dir(mod) == mod {
			return dir
		}
	}
}

// targetSupportsAutomation reports whether checkTargets vets target's live automation build too.
func targetSupportsAutomation(name string) bool {
	if strings.HasPrefix(name, "android_") {
		return true
	}
	if _, ok := miniProgramPlatformOf(name); ok {
		return true
	}
	switch name {
	case "macos_arm64", "macos_x64", "macos_universal", "windows_arm64", "windows_x64", "linux_arm64", "linux_x64", "web", "ios", "tvos", "watchos", "ios_simulator", "tvos_simulator", "watchos_simulator":
		return true
	}
	return false
}

// vetEnv is the environment go vets a target's build in, using the default (cgo-disabled) policy for opt-in native targets.
func vetEnv(ctx context.Context, target string) ([]string, error) {
	return vetEnvFor(ctx, nil, target)
}

// vetEnvFor is the environment go vets p's build for target in, honoring p's build.cgo setting; the tags its build adds are targetTags'.
func vetEnvFor(ctx context.Context, p *project, target string) ([]string, error) {
	os, arch, _ := strings.Cut(target, "_")
	switch os {
	case "tui":
		return tuiEnvFor(ctx, p, target)
	case "macos":
		if target == "macos_universal" {
			// The universal package builds the same Go source for both architectures and joins the binaries, so vet it once as arm64.
			arch = "arm64"
		}
		return macOSEnv(ctx, p, goArch(arch), "")
	case "windows", "linux":
		return desktopEnv(ctx, p, os, goArch(arch))
	case "web", "miniprogram", "minigame":
		return []string{"GOOS=js", "GOARCH=wasm"}, nil
	case "harmonyos":
		return []string{"GOOS=js", "GOARCH=wasm"}, nil
	case "ios", "tvos":
		sys, _, _ := appleOSOf(os)
		return iosEnv(ctx, sys, arch == "simulator")
	case "watchos":
		return iosEnv(ctx, watchOS, arch == "simulator")
	case "android":
		return androidEnv(p, goArch(arch))
	}
	return nil, fmt.Errorf("unknown target %q", target)
}

// hasGo reports whether dir holds Go files.
func hasGo(dir string) bool {
	files, _ := filepath.Glob(filepath.Join(dir, "*.go"))
	return len(files) > 0
}

// goToolWithTags is goTool in p's directory with goTags' tags, extra the tool's, after args[0], the go command's subcommand; GOFLAGS's other flags still apply.
func goToolWithTags(ctx context.Context, p *project, env, extra []string, args ...string) error {
	tags, err := goTags(ctx, p, env, extra...)
	if err != nil {
		return err
	}
	args = append(append([]string{args[0]}, tagsArgs(tags)...), args[1:]...)
	given := env
	if args[0] == "vet" || args[0] == "fix" {
		if slices.Contains(extra, "nsgominiprogram") {
			env, err = miniProgramJSONEnv(ctx, p.Dir, env)
		} else {
			// Include test dependencies and leave package load errors to vet or fix.
			listArgs := append([]string{"-e", "-test"}, args[1:]...)
			if args[0] == "fix" {
				listArgs = slices.DeleteFunc(listArgs, func(a string) bool { return a == "-diff" })
			}
			env, err = smallJSON(ctx, p.Dir, env, listArgs...)
		}
		if err != nil {
			return err
		}
	}
	err = goTool(ctx, p.Dir, env, args...)
	if err != nil && args[0] == "fix" {
		return fmt.Errorf("%w\napply it at the module's root with: %s", err, fixCommand(given, args))
	}
	return err
}

// fixCommand is the shell command that applies what go fix -diff args reports, in env.
func fixCommand(env, args []string) string {
	words := slices.Clone(env)
	words = append(words, "go")
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-diff":
			continue
		case "-p":
			i++
			continue
		}
		words = append(words, args[i])
	}
	for i, w := range words {
		if strings.ContainsFunc(w, unsafeInShell) {
			words[i] = "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
		}
	}
	return strings.Join(words, " ")
}

// unsafeInShell reports whether r needs quoting in a POSIX shell word.
func unsafeInShell(r rune) bool {
	return !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_=./,:+@%", r)
}
