package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/template"
)

// nsgoTemplates are the module templates in NSGo's own module, nsgoModule, which init takes by name, such as nsgo init server-todolist myapp, at nsgoTemplateVersion.
var nsgoTemplates = []string{"server-todolist", "notes", "tabs", "fetch", "desktop"}

// nsgoTemplateVersion is the version of NSGo's module whose templates an nsgo of version tool writes: its own, so that a template matches the tool and the go.mod init pins, or main's for a development build, which has no version the module proxy serves.
func nsgoTemplateVersion(tool string) string {
	if tool == "" || strings.Contains(tool, "+") {
		return "main"
	}
	return tool
}

// expandTemplate turns a template name, with an optional @version, into the module template it names: one of nsgoTemplates is NSGo's own, at this nsgo's version unless given, and another that is neither built in nor a module path is NSGo Game's, which game reports.
func expandTemplate(kind string) (expanded string, game bool) {
	name, version, hasVersion := strings.Cut(kind, "@")
	if slices.Contains(nsgoTemplates, name) && (!hasVersion || version != "" && !strings.ContainsAny(version, "@#/")) {
		return nsgoModule + "@" + cmp.Or(version, nsgoTemplateVersion(toolVersion())) + "#" + name, false
	}
	return expandGameTemplate(kind)
}

// gameTemplates is the module path that, followed by a template's name, is one of NSGo Game's templates, so that nsgo init platformer2d mygame needs no module path.
const gameTemplates = "github.com/nsgo-dev/game/template/"

const gameTemplateList = "https://github.com/nsgo-dev/game/blob/main/docs/en/templates.md"

// gameTemplateName is the name of an NSGo Game template, as its registry allows (github.com/nsgo-dev/game's internal/gamecli/templates_test.go), with an optional @version.
var gameTemplateName = regexp.MustCompile(`^[a-z][a-z0-9-]*(@[^@#/]+)?$`)

// expandGameTemplate turns a template name that is neither built in nor a module path, with an optional @version, into the module of NSGo Game's template of that name.
func expandGameTemplate(kind string) (string, bool) {
	if slices.Contains(templates, kind) || !gameTemplateName.MatchString(kind) {
		return kind, false
	}
	return gameTemplates + kind, true
}

// templateFlagUsage is the help of init's -template flag, which names the templates and nsgoTemplates.
func templateFlagUsage() string {
	return "the app to write: " + strings.Join(templates, ", ") + "; one of NSGo's module templates at this nsgo's version: " + strings.Join(nsgoTemplates, ", ") + "; an NSGo Game template such as platformer2d; or a module path with optional @version and #name, such as github.com/nsgo-dev/nsgo-tsx#tsx for a TSX app; also the first of two arguments"
}

func noTemplateError(kind string) error {
	return fmt.Errorf("init: no template %q; use %s, an NSGo Game template such as platformer2d (%s), or a module path with optional @version and #name", kind, strings.Join(slices.Concat(templates, nsgoTemplates), ", "), gameTemplateList)
}

func parseModuleTemplate(kind string) (module, version, name string, ok bool) {
	spec, rawName, hasName := strings.Cut(kind, "#")
	module, version, hasVersion := strings.Cut(spec, "@")
	domain, _, _ := strings.Cut(module, "/")
	if !strings.Contains(domain, ".") || strings.HasPrefix(module, "-") || hasVersion && version == "" {
		return "", "", "", false
	}
	if hasName {
		localName, err := filepath.Localize(rawName)
		if err != nil || localName == "" || localName == "." {
			return "", "", "", false
		}
		name = localName
	}
	switch {
	case hasVersion:
	case module == nsgoModule:
		version = nsgoTemplateVersion(toolVersion())
	default:
		version = "latest"
	}
	return module, version, name, true
}

func openModuleTemplateRoot(moduleDir, module, name string) (*os.Root, error) {
	root, err := os.OpenRoot(filepath.Join(moduleDir, "template"))
	if err != nil {
		return nil, fmt.Errorf("init: module %s has no readable template directory: %w", module, err)
	}
	if name == "" {
		return root, nil
	}
	sub, err := root.OpenRoot(name)
	root.Close()
	if err != nil {
		return nil, fmt.Errorf("init: module %s has no readable template %q: %w", module, filepath.ToSlash(name), err)
	}
	return sub, nil
}

// initModuleTemplate writes the template kind names into dir. Its go.mod.tmpl, or else the go.mod init writes as for a built-in template outside any module or with -module, makes dir a new module, which completeModule completes as it does a built-in template's, keeping the template's own lines; otherwise the module enclosing dir, at enclosing, gets the lines it lacks.
func initModuleTemplate(ctx context.Context, dir, kind string, data initData, enclosing string) error {
	given := kind
	kind, game := expandTemplate(kind)
	module, version, name, ok := parseModuleTemplate(kind)
	if !ok {
		return noTemplateError(given)
	}
	moduleDir, resolved, err := downloadInitModule(ctx, module+"@"+version)
	if err != nil {
		if game {
			return fmt.Errorf("%w: %w", noTemplateError(given), err)
		}
		return err
	}
	src, err := openModuleTemplateRoot(moduleDir, module+"@"+version, name)
	if err != nil {
		return err
	}
	defer src.Close()

	if name == "" && !isTemplateDir(src.FS(), ".") {
		if names, _, err := moduleTemplateNames(src.FS()); err == nil && len(names) > 0 {
			return fmt.Errorf("init: module %s has no default template; select one with -template %s#<name> from: %s", module, kind, strings.Join(names, ", "))
		}
	}
	// An NSGo template at a version the user named requires NSGo at that version, which reads the nsgo.yaml it wrote, rather than this nsgo's, which may not.
	require := initNSGoVersion()
	if module == nsgoModule && strings.Contains(given, "@") {
		require = resolved
	}
	return writeTemplate(ctx, dir, kind, src, data, enclosing, require)
}

// writeTemplate writes the module template at src, which kind names, into dir and completes its module, requiring NSGo at version. A template with no go.mod of its own written into the module enclosing dir, at enclosing, without -module imports its own packages by their path in that module.
func writeTemplate(ctx context.Context, dir, kind string, src *os.Root, data initData, enclosing, version string) error {
	writeModule := data.Module != "" || enclosing == ""
	if !writeModule && !hasTemplateEntry(src.FS(), ".", "go.mod") {
		var err error
		if data.Module, err = enclosingPackagePath(ctx, dir, enclosing); err != nil {
			return err
		}
	}
	files, err := moduleTemplateFiles(src.FS(), data, writeModule)
	if err != nil {
		return fmt.Errorf("init: template %s: %w", kind, err)
	}
	if err := writeModuleTemplate(dir, src, files); err != nil {
		return err
	}
	newModule := slices.ContainsFunc(files, func(f moduleTemplateFile) bool { return f.name == "go.mod" })
	var goFiles []string
	for _, f := range files {
		if !f.dir && strings.HasSuffix(f.name, ".go") {
			goFiles = append(goFiles, f.name)
		}
	}
	return completeModule(ctx, dir, enclosing, newModule, version, goFiles)
}

// enclosingPackagePath is the import path of dir in the module whose go.mod is enclosing.
func enclosingPackagePath(ctx context.Context, dir, enclosing string) (string, error) {
	mod, err := readGoMod(ctx, enclosing)
	if err != nil {
		return "", fmt.Errorf("init: %w", err)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	sub, err := filepath.Rel(filepath.Dir(enclosing), abs)
	if err != nil {
		return "", err
	}
	return path.Join(mod.Module.Path, filepath.ToSlash(sub)), nil
}

func listInitTemplates(ctx context.Context, w io.Writer, kind string) error {
	if slices.Contains(templates, kind) {
		for _, name := range slices.Concat(templates, nsgoTemplates) {
			if _, err := fmt.Fprintln(w, name); err != nil {
				return err
			}
		}
		return nil
	}
	given := kind
	kind, _ = expandTemplate(kind)
	module, version, name, ok := parseModuleTemplate(kind)
	if !ok {
		return noTemplateError(given)
	}
	if name != "" {
		return errors.New("init: -list does not take a #template name")
	}
	moduleDir, _, err := downloadInitModule(ctx, module+"@"+version)
	if err != nil {
		return err
	}
	root, err := openModuleTemplateRoot(moduleDir, module+"@"+version, "")
	if err != nil {
		return err
	}
	defer root.Close()

	names, hasRoot, err := moduleTemplateNames(root.FS())
	if err != nil {
		return fmt.Errorf("init: list templates in %s: %w", module, err)
	}
	if len(names) == 0 && !hasRoot {
		return fmt.Errorf("init: module %s has no templates", module)
	}
	if hasRoot {
		if _, err := fmt.Fprintln(w, "(default)"); err != nil {
			return err
		}
	}
	for _, n := range names {
		if _, err := fmt.Fprintln(w, n); err != nil {
			return err
		}
	}
	return nil
}

// A template/ directory that is itself a template is copied whole, so its subdirectories are part of it rather than named templates.
func moduleTemplateNames(src fs.FS) ([]string, bool, error) {
	if isTemplateDir(src, ".") {
		return nil, true, nil
	}
	var names []string
	err := fs.WalkDir(src, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." || !entry.IsDir() {
			return err
		}
		if isTemplateDir(src, name) {
			names = append(names, name)
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	slices.Sort(names)
	return names, false, nil
}

func isTemplateDir(src fs.FS, dir string) bool {
	return hasTemplateEntry(src, dir, "nsgo.yaml") && hasTemplateEntry(src, dir, "main.go")
}

func hasTemplateEntry(src fs.FS, dir, base string) bool {
	for _, name := range []string{base, base + ".tmpl"} {
		p := name
		if dir != "." {
			p = dir + "/" + name
		}
		info, err := fs.Stat(src, p)
		if err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// Use an isolated directory so a caller's module, workspace and replace
// directives cannot influence the download or receive its checksums.
// downloadInitModule downloads the module query names and returns its directory and the version query resolved to, such as a commit's pseudo-version.
func downloadInitModule(ctx context.Context, query string) (dir, version string, err error) {
	tmp, err := os.MkdirTemp("", "nsgo-init-")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(tmp)

	env := append(os.Environ(), "GO111MODULE=on", "GOWORK=off", "GOTOOLCHAIN=local", "GONOPROXY=none")
	goCommand := func(args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "go", args...)
		cmd.Dir, cmd.Env = tmp, env
		return cmd
	}
	proxy, err := goCommand("env", "GOPROXY").Output()
	if err != nil {
		return "", "", fmt.Errorf("init: read Go module proxy: %w", err)
	}
	env = append(env, "GOPROXY="+initModuleProxy(strings.TrimSpace(string(proxy))))

	out, err := goCommand("mod", "download", "-json", query).Output()
	var result struct{ Dir, Version, Error string }
	decodeErr := json.Unmarshal(out, &result)
	if err != nil {
		if result.Error != "" {
			return "", "", fmt.Errorf("init: download template %s: %s", query, result.Error)
		}
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && len(exitErr.Stderr) != 0 {
			return "", "", fmt.Errorf("init: download template %s: %s", query, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return "", "", fmt.Errorf("init: download template %s: %w", query, err)
	}
	if decodeErr != nil {
		return "", "", fmt.Errorf("init: read download result for %s: %w", query, decodeErr)
	}
	if result.Dir == "" {
		return "", "", fmt.Errorf("init: download template %s returned no module directory", query)
	}
	return result.Dir, result.Version, nil
}

func initModuleProxy(proxies string) string {
	start := 0
	for {
		end := strings.IndexAny(proxies[start:], ",|")
		if end < 0 {
			end = len(proxies) - start
		}
		value := strings.TrimSpace(proxies[start : start+end])
		if value == "direct" {
			return proxies[:start] + "off"
		}
		if start+end == len(proxies) {
			return proxies
		}
		start += end + 1
	}
}

type moduleTemplateFile struct {
	name, source string
	dir          bool
	content      []byte
}

// Read and render every template before opening any destination file. writeModule writes a go.mod, as for a built-in template, when the template has none.
func moduleTemplateFiles(src fs.FS, data initData, writeModule bool) ([]moduleTemplateFile, error) {
	if data.Module == "" {
		data.Module = defaultModule(data.Slug)
	}
	var files []moduleTemplateFile
	seen := make(map[string]bool)
	err := fs.WalkDir(src, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		file := moduleTemplateFile{source: name, dir: entry.IsDir()}
		target := name
		if !file.dir {
			if !entry.Type().IsRegular() {
				return fmt.Errorf("%s is not a regular file", name)
			}
			var marked bool
			target, marked = strings.CutSuffix(name, ".tmpl")
			if marked || target == "nsgo.yaml" || target == "main.go" {
				var err error
				file.content, err = renderInitTemplate(src, name, data)
				if err != nil {
					return err
				}
				file.source = ""
			}
		}
		if _, exists := seen[target]; target == "." || exists {
			return fmt.Errorf("%s conflicts with another template entry", target)
		}
		file.name, err = filepath.Localize(target)
		if err != nil {
			return fmt.Errorf("invalid output path %q: %w", target, err)
		}
		files = append(files, file)
		seen[target] = !file.dir
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"nsgo.yaml", "main.go"} {
		if !seen[name] {
			return nil, fmt.Errorf("missing %s", name)
		}
	}
	hasModuleFile, hasModuleEntry := seen["go.mod"]
	if hasModuleEntry && !hasModuleFile {
		return nil, fmt.Errorf("go.mod is a directory")
	}
	if writeModule && !hasModuleEntry {
		var content bytes.Buffer
		if err := initMod.Execute(&content, data); err != nil {
			return nil, err
		}
		files = append(files, moduleTemplateFile{name: "go.mod", content: content.Bytes()})
	}
	return files, nil
}

func renderInitTemplate(src fs.FS, name string, data initData) ([]byte, error) {
	content, err := fs.ReadFile(src, name)
	if err != nil {
		return nil, err
	}
	t, err := template.New(name).Option("missingkey=error").Parse(string(content))
	if err != nil {
		return nil, err
	}
	var rendered bytes.Buffer
	if err := t.Execute(&rendered, data); err != nil {
		return nil, err
	}
	return rendered.Bytes(), nil
}

func writeModuleTemplate(dir string, src *os.Root, files []moduleTemplateFile) (err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	dst, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer dst.Close()

	for _, file := range files {
		info, err := dst.Lstat(file.name)
		switch {
		case err == nil && !(file.dir && info.IsDir()):
			return fmt.Errorf("init: %s exists", rel(filepath.Join(dir, file.name)))
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			return err
		}
	}
	var created []string
	defer func() {
		if err != nil {
			for _, c := range slices.Backward(created) {
				err = errors.Join(err, dst.Remove(c))
			}
		}
	}()
	for _, file := range files {
		if file.dir {
			if err := dst.Mkdir(file.name, 0o755); err != nil {
				if info, statErr := dst.Lstat(file.name); !errors.Is(err, fs.ErrExist) || statErr != nil || !info.IsDir() {
					return err
				}
				continue
			}
		} else {
			if err := copyModuleTemplateFile(src, dst, file); err != nil {
				return err
			}
		}
		created = append(created, file.name)
	}
	for _, file := range files {
		if !file.dir {
			done("create %s", rel(filepath.Join(dir, file.name)))
		}
	}
	return nil
}

func copyModuleTemplateFile(src, dst *os.Root, file moduleTemplateFile) error {
	var content io.Reader = bytes.NewReader(file.content)
	if file.source != "" {
		f, err := src.Open(file.source)
		if err != nil {
			return err
		}
		defer f.Close()
		content = f
	}
	f, err := dst.OpenFile(file.name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(f, content)
	if err := errors.Join(copyErr, f.Close()); err != nil {
		return errors.Join(err, dst.Remove(file.name))
	}
	return nil
}
