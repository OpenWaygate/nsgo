package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
)

// cacheFile writes content to .nsgo under a name of its own content, so
// builds of several targets at once share it.
func (p *project) cacheFile(prefix, ext, content string) (string, error) {
	sum := sha256.Sum256([]byte(content))
	path := p.cache(prefix + "-" + hex.EncodeToString(sum[:8]) + ext)
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), prefix+"-*.tmp")
	if err != nil {
		return "", err
	}
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return "", err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	return path, nil
}

// overlay writes go's -overlay file adding files, by name, to the main
// package. go names the package's files by its directory as $PWD spells
// it or by its real path (macOS's /tmp is /private/tmp), so the overlay
// names both.
func (p *project) overlay(files map[string]string) (string, error) {
	data, err := p.overlayJSON(files)
	if err != nil {
		return "", err
	}
	return p.cacheFile("overlay", ".json", string(data))
}

func (p *project) overlayJSON(files map[string]string) ([]byte, error) {
	abs, err := filepath.Abs(p.Dir)
	if err != nil {
		return nil, err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	replace := map[string]string{}
	for name, src := range files {
		replace[filepath.Join(abs, name)] = src
		replace[filepath.Join(real, name)] = src
	}
	return json.Marshal(map[string]map[string]string{"Replace": replace})
}

// packageName is the name of the package in dir.
func packageName(dir string) (string, error) {
	fset := token.NewFileSet()
	matches, _ := filepath.Glob(filepath.Join(dir, "*.go"))
	for _, file := range matches {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, file, nil, parser.PackageClauseOnly)
		if err != nil {
			return "", err
		}
		return f.Name.Name, nil
	}
	return "", fmt.Errorf("%s has no Go package", dir)
}
