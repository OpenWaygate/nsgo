//go:build linux && !android

package linux

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// snapLoginEntry follows snap userd's contract: the filename must match an
// app's autostart metadata and lives under SNAP_USER_DATA, irrespective of the
// sandbox's XDG_CONFIG_HOME. snapd substitutes that app's wrapper for argv[0].
func snapLoginEntry(id, name, executable, snapRoot, userData, instance, label string) (loginEntry, error) {
	if !filepath.IsAbs(snapRoot) || !filepath.IsAbs(userData) {
		return loginEntry{}, errors.New("Snap login registration needs SNAP and SNAP_USER_DATA")
	}
	relative, err := filepath.Rel(snapRoot, executable)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return loginEntry{}, errors.New("the executable is outside the Snap package")
	}
	data, err := os.ReadFile(filepath.Join(snapRoot, "meta", "snap.yaml"))
	if err != nil {
		return loginEntry{}, err
	}
	apps := parseSnapApps(data)
	appName := ""
	if prefix := "snap." + instance + "."; instance != "" && strings.HasPrefix(label, prefix) {
		if words := strings.Fields(strings.TrimPrefix(label, prefix)); len(words) > 0 {
			appName = words[0]
		}
	}
	if appName == "" {
		for candidate, app := range apps {
			words := strings.Fields(app.command)
			if len(words) == 0 || filepath.Clean(words[0]) != filepath.Clean(relative) {
				continue
			}
			if appName != "" {
				return loginEntry{}, errors.New("Snap apps sharing an executable need an AppArmor app identity")
			}
			appName = candidate
		}
		if appName == "" && len(apps) == 1 {
			for candidate := range apps {
				appName = candidate
			}
		}
	}
	app, ok := apps[appName]
	if !ok || app.autostart == "" {
		return loginEntry{}, errors.New("the Snap app must declare autostart in snap.yaml")
	}
	if filepath.Base(app.autostart) != app.autostart || !strings.HasSuffix(app.autostart, ".desktop") || strings.ContainsAny(app.autostart, "\\\x00") {
		return loginEntry{}, fmt.Errorf("invalid Snap autostart filename %q", app.autostart)
	}
	if appName == "" || strings.ContainsRune(appName, '%') {
		return loginEntry{}, fmt.Errorf("invalid Snap app name %q", appName)
	}
	if name == "" {
		name = id
	}
	if name == "" {
		name = appName
	}
	// Use the revision-independent Snap app name in Exec: snap userd replaces
	// argv[0] with the app's wrapper and preserves the login marker, so a Snap
	// refresh copying SNAP_USER_DATA keeps LaunchAtLogin accurate.
	return loginEntry{path: filepath.Join(userData, ".config", "autostart", app.autostart), name: name, executable: appName}, nil
}

type snapAppMeta struct {
	command   string
	autostart string
}

// parseSnapApps extracts apps.<name>.command and apps.<name>.autostart from
// meta/snap.yaml without linking go.yaml.in/yaml/v3 into every Linux app.
func parseSnapApps(data []byte) map[string]snapAppMeta {
	apps := map[string]snapAppMeta{}
	inApps := false
	appsIndent := -1
	curApp := ""
	curAppIndent := -1
	for raw := range strings.SplitSeq(string(data), "\n") {
		line := strings.TrimRight(raw, "\r")
		trimmed := strings.TrimLeft(line, " ")
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(trimmed)
		if !inApps {
			if indent == 0 && (trimmed == "apps:" || strings.HasPrefix(trimmed, "apps:")) {
				rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "apps:"))
				if rest == "" || strings.HasPrefix(rest, "#") {
					inApps = true
				}
			}
			continue
		}
		if indent == 0 {
			break
		}
		if appsIndent < 0 {
			appsIndent = indent
		}
		if indent == appsIndent {
			curApp, curAppIndent = "", -1
			key, rest, ok := strings.Cut(trimmed, ":")
			if !ok {
				continue
			}
			rest = strings.TrimSpace(rest)
			if rest != "" && !strings.HasPrefix(rest, "#") {
				continue
			}
			curApp = unquoteSnapScalar(strings.TrimSpace(key))
			if curApp != "" {
				if _, exists := apps[curApp]; !exists {
					apps[curApp] = snapAppMeta{}
				}
			}
			continue
		}
		if curApp == "" || indent < appsIndent {
			continue
		}
		if curAppIndent < 0 {
			curAppIndent = indent
		}
		if indent != curAppIndent {
			continue
		}
		key, val, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		val = unquoteSnapScalar(strings.TrimSpace(val))
		meta := apps[curApp]
		switch strings.TrimSpace(key) {
		case "command":
			meta.command = val
		case "autostart":
			meta.autostart = val
		default:
			continue
		}
		apps[curApp] = meta
	}
	return apps
}

func unquoteSnapScalar(s string) string {
	if len(s) >= 2 && s[0] == '\'' {
		if end := strings.IndexByte(s[1:], '\''); end >= 0 {
			return strings.ReplaceAll(s[1:1+end], "''", "'")
		}
	}
	if len(s) >= 2 && s[0] == '"' {
		var b strings.Builder
		for i := 1; i < len(s); i++ {
			if s[i] == '\\' && i+1 < len(s) {
				i++
				switch s[i] {
				case 'n':
					b.WriteByte('\n')
				case 'r':
					b.WriteByte('\r')
				case 't':
					b.WriteByte('\t')
				case '\\', '"', '/':
					b.WriteByte(s[i])
				default:
					b.WriteByte('\\')
					b.WriteByte(s[i])
				}
				continue
			}
			if s[i] == '"' {
				return b.String()
			}
			b.WriteByte(s[i])
		}
	}
	if before, _, ok := strings.Cut(s, " #"); ok {
		s = strings.TrimSpace(before)
	}
	return s
}
