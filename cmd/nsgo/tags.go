package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
)

// goTags merges GOFLAGS, project tags (including release_tags for the release variant), and the tool's tags.
func goTags(ctx context.Context, p *project, env []string, extra ...string) ([]string, error) {
	flags, err := goFlags(ctx, p.Dir, env)
	if err != nil {
		return nil, err
	}
	tags := append(goFlagTags(flags), p.Build.Tags...)
	if p.buildReleaseTags && !p.devClient && !p.testBinary {
		tags = append(tags, p.Build.ReleaseTags...)
	}
	if p.steamBuild(envTarget(env)) {
		tags = append(tags, steamBuildTag)
	}
	tags = append(tags, extra...)
	return uniqueTags(tags), nil
}

// tagsArgs is the -tags flag for tags, or nothing for none, so GOFLAGS's own -tags still applies.
func tagsArgs(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	return []string{"-tags", strings.Join(tags, ",")}
}

type goEnvCacheKey struct {
	goenv, goenvData, home, xdgConfig, goflags, goexperiment string
	gotmpdir, goos, goarch, goroot                           string
}

type goEnvCacheVal struct {
	goflags      string
	goexperiment string
	gotmpdir     string
	goos         string
	goarch       string
	goroot       string
}

var goEnvCache sync.Map // goEnvCacheKey -> goEnvCacheVal

func lastEnvValue(env []string, key string) string {
	prefix := key + "="
	val := ""
	for _, entry := range env {
		if v, ok := strings.CutPrefix(entry, prefix); ok {
			val = v
		}
	}
	return val
}

// cachedGoEnv queries GOFLAGS, GOEXPERIMENT, GOTMPDIR, GOOS, GOARCH and GOROOT
// in one go env -json call and caches the result per effective environment for
// the lifetime of the process.
func cachedGoEnv(ctx context.Context, dir string, env []string) (goEnvCacheVal, error) {
	fullEnv := append(os.Environ(), env...)
	goenvPath := lastEnvValue(fullEnv, "GOENV")
	goenvData := ""
	if goenvPath != "" && goenvPath != "off" {
		if raw, err := os.ReadFile(goenvPath); err == nil {
			goenvData = string(raw)
		}
	}
	key := goEnvCacheKey{
		goenv:        goenvPath,
		goenvData:    goenvData,
		home:         lastEnvValue(fullEnv, "HOME"),
		xdgConfig:    lastEnvValue(fullEnv, "XDG_CONFIG_HOME"),
		goflags:      lastEnvValue(fullEnv, "GOFLAGS"),
		goexperiment: lastEnvValue(fullEnv, "GOEXPERIMENT"),
		gotmpdir:     lastEnvValue(fullEnv, "GOTMPDIR"),
		goos:         lastEnvValue(fullEnv, "GOOS"),
		goarch:       lastEnvValue(fullEnv, "GOARCH"),
		goroot:       lastEnvValue(fullEnv, "GOROOT"),
	}
	if v, ok := goEnvCache.Load(key); ok {
		return v.(goEnvCacheVal), nil
	}
	out, err := execute(ctx, processCommand{
		name: "go", args: []string{"env", "-json", "GOFLAGS", "GOEXPERIMENT", "GOTMPDIR", "GOOS", "GOARCH", "GOROOT"}, dir: dir, env: fullEnv,
	})
	if err != nil {
		return goEnvCacheVal{}, err
	}
	var parsed struct {
		GOFLAGS      string `json:"GOFLAGS"`
		GOEXPERIMENT string `json:"GOEXPERIMENT"`
		GOTMPDIR     string `json:"GOTMPDIR"`
		GOOS         string `json:"GOOS"`
		GOARCH       string `json:"GOARCH"`
		GOROOT       string `json:"GOROOT"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return goEnvCacheVal{}, err
	}
	val := goEnvCacheVal{
		goflags:      strings.TrimSpace(parsed.GOFLAGS),
		goexperiment: strings.TrimSpace(parsed.GOEXPERIMENT),
		gotmpdir:     parsed.GOTMPDIR,
		goos:         parsed.GOOS,
		goarch:       parsed.GOARCH,
		goroot:       parsed.GOROOT,
	}
	goEnvCache.Store(key, val)
	return val, nil
}

// goFlags returns the GOFLAGS the go command takes in dir under env, which counts what go env -w set.
func goFlags(ctx context.Context, dir string, env []string) (string, error) {
	if !hasCustomRunner(ctx) {
		val, err := cachedGoEnv(ctx, dir, env)
		if err != nil {
			return "", fmt.Errorf("go env GOFLAGS: %w", err)
		}
		return val.goflags, nil
	}
	out, err := execute(ctx, processCommand{
		name: "go", args: []string{"env", "GOFLAGS"}, dir: dir, env: append(os.Environ(), env...),
	})
	if err != nil {
		return "", fmt.Errorf("go env GOFLAGS: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// goFlagTags returns the tags of GOFLAGS's -tags settings. The go command takes each GOFLAGS entry as -flag=value, with one dash or two, and a later -tags replaces an earlier one, as on a command line.
func goFlagTags(flags string) []string {
	var tags []string
	for field := range strings.FieldsSeq(flags) {
		if strings.HasPrefix(field, "--") {
			field = field[1:]
		}
		value, ok := strings.CutPrefix(field, "-tags=")
		if !ok {
			continue
		}
		tags = tags[:0]
		for tag := range strings.SplitSeq(value, ",") {
			if tag = strings.TrimSpace(tag); tag != "" {
				tags = append(tags, tag)
			}
		}
	}
	return tags
}

// uniqueTags returns tags without empty and repeated ones, in their first order.
func uniqueTags(tags []string) []string {
	seen := make(map[string]bool, len(tags))
	out := make([]string, 0, len(tags))
	for _, tag := range tags {
		if tag != "" && !seen[tag] {
			seen[tag] = true
			out = append(out, tag)
		}
	}
	return out
}

// targetTags are the tags target's build adds to the app's, as buildHarmony, watchos.go and miniprogram.go pass them: nsgoharmony for harmonyos, nsgowatch for watchos and watchos_simulator, and miniprogramTags for every miniprogram_<platform>.
func targetTags(target string) []string {
	switch os, _, _ := strings.Cut(target, "_"); os {
	case "tui":
		return []string{"nsgotui"}
	case "harmonyos":
		return []string{"nsgoharmony"}
	case "watchos":
		return []string{"nsgowatch"}
	case "miniprogram":
		return miniprogramTags
	case "minigame":
		return minigameTags
	}
	return nil
}
