package nativeext

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// UnloadPolicy declares whether an extension expects to stay resident in the
// process after Close or supports explicit unloading (dlclose / FreeLibrary).
type UnloadPolicy string

const (
	// UnloadResident keeps the native module mapped in memory until application
	// exit after Close. This is the safe default for most native runtimes.
	UnloadResident UnloadPolicy = "resident"

	// UnloadAllow permits the host to unload the native module on Close when
	// both Host/LoadOptions.AllowUnload and the extension's descriptor flag
	// NSGO_NATIVEEXT_FLAG_SAFE_UNLOAD agree.
	UnloadAllow UnloadPolicy = "allow_unload"
)

// ModuleFormat identifies a desktop dynamic library format.
type ModuleFormat string

const (
	FormatDylib ModuleFormat = "dylib"
	FormatDLL   ModuleFormat = "dll"
	FormatSO    ModuleFormat = "so"
)

var supportedDesktopTargets = map[string]ModuleFormat{
	"macos_arm64":   FormatDylib,
	"macos_x64":     FormatDylib,
	"windows_x64":   FormatDLL,
	"windows_arm64": FormatDLL,
	"linux_x64":     FormatSO,
	"linux_arm64":   FormatSO,
}

// CurrentTarget returns the current desktop target name (such as "macos_arm64",
// "windows_x64", or "linux_x64"), its expected native library format, and true.
// Non-desktop targets return ("", "", false).
func CurrentTarget() (target string, format ModuleFormat, ok bool) {
	if !Supported {
		return "", "", false
	}
	switch runtime.GOOS {
	case "darwin":
		switch runtime.GOARCH {
		case "arm64":
			return "macos_arm64", FormatDylib, true
		case "amd64":
			return "macos_x64", FormatDylib, true
		}
	case "windows":
		switch runtime.GOARCH {
		case "amd64":
			return "windows_x64", FormatDLL, true
		case "arm64":
			return "windows_arm64", FormatDLL, true
		}
	case "linux":
		switch runtime.GOARCH {
		case "amd64":
			return "linux_x64", FormatSO, true
		case "arm64":
			return "linux_arm64", FormatSO, true
		}
	}
	return "", "", false
}

// ManifestCapabilities declares the host API capabilities an extension expects
// before its native library is opened.
type ManifestCapabilities struct {
	Required []string `yaml:"required"`
	Optional []string `yaml:"optional"`
}

// TargetArtifact describes one desktop target's compiled native module inside a
// Manifest.
type TargetArtifact struct {
	Path      string       `yaml:"path"`
	Format    ModuleFormat `yaml:"format"`
	SHA256    string       `yaml:"sha256"`
	Signature string       `yaml:"signature"`
}

// Manifest is the YAML metadata describing a native extension package before
// any native binary is opened or executed.
type Manifest struct {
	SchemaVersion int                       `yaml:"schema_version"`
	ID            string                    `yaml:"id"`
	Name          string                    `yaml:"name"`
	Version       string                    `yaml:"version"`
	ABI           ABIVersion                `yaml:"abi"`
	Entry         string                    `yaml:"entry"`
	UnloadPolicy  UnloadPolicy              `yaml:"unload_policy"`
	Capabilities  ManifestCapabilities      `yaml:"capabilities"`
	Targets       map[string]TargetArtifact `yaml:"targets"`

	// Dir is the base directory used to resolve relative TargetArtifact.Path
	// values. LoadManifest sets it to the manifest file's directory.
	Dir string `yaml:"-"`
}

// VerificationInfo is passed to a custom Verifier before any native binary is
// opened by the OS dynamic loader.
//
// Path is the immutable staged file inside the host's private staging directory
// that the dynamic loader will actually open (eliminating filesystem TOCTOU
// races). SourcePath is the original resolved binary path before staging.
type VerificationInfo struct {
	Manifest   *Manifest
	Target     string
	Format     ModuleFormat
	Path       string
	SourcePath string
	SHA256     string
	Signature  string
}

// Verifier validates a staged native module's authenticity, code signature,
// trust root, or user consent before the host executes native code. Returning a
// non-nil error aborts loading and removes the staged copy before
// dlopen/LoadLibraryExW.
type Verifier func(ctx context.Context, info VerificationInfo) error

// LoadManifest reads and strictly validates a YAML native extension manifest.
func LoadManifest(path string) (*Manifest, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidManifest, err)
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return nil, err
	}
	m, err := ParseManifest(data)
	if err != nil {
		return nil, err
	}
	m.Dir = filepath.Dir(abs)
	return m, nil
}

// ParseManifest decodes and validates YAML extension manifest bytes. Unknown
// fields are refused.
func ParseManifest(data []byte) (*Manifest, error) {
	var m Manifest
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidManifest, err)
	}
	// Ensure there is no unexpected second YAML document trailing in the file.
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: unexpected trailing YAML document", ErrInvalidManifest)
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// Validate checks manifest schema, ABI fields, capability names, unload policy,
// and target declarations, filling defaults for Entry and UnloadPolicy.
func (m *Manifest) Validate() error {
	if m == nil {
		return fmt.Errorf("%w: nil manifest", ErrInvalidManifest)
	}
	if m.SchemaVersion != ManifestSchemaVersion {
		return fmt.Errorf("%w: unsupported schema_version %d (want %d)", ErrInvalidManifest, m.SchemaVersion, ManifestSchemaVersion)
	}
	if strings.TrimSpace(m.ID) == "" {
		return fmt.Errorf("%w: id is required", ErrInvalidManifest)
	}
	if strings.TrimSpace(m.Name) == "" {
		return fmt.Errorf("%w: name is required", ErrInvalidManifest)
	}
	if strings.TrimSpace(m.Version) == "" {
		return fmt.Errorf("%w: version is required", ErrInvalidManifest)
	}
	if m.ABI.Major == 0 {
		return fmt.Errorf("%w: abi.major must be >= 1", ErrInvalidManifest)
	}
	if m.Entry == "" {
		m.Entry = DefaultEntrySymbol
	} else if strings.ContainsAny(m.Entry, " \t\r\n\x00") {
		return fmt.Errorf("%w: invalid entry symbol %q", ErrInvalidManifest, m.Entry)
	}
	switch m.UnloadPolicy {
	case "":
		m.UnloadPolicy = UnloadResident
	case UnloadResident, UnloadAllow:
	default:
		return fmt.Errorf("%w: invalid unload_policy %q", ErrInvalidManifest, m.UnloadPolicy)
	}
	if _, err := m.RequiredCapabilities(); err != nil {
		return err
	}
	if _, err := m.OptionalCapabilities(); err != nil {
		return err
	}
	if len(m.Targets) == 0 {
		return fmt.Errorf("%w: at least one desktop target is required", ErrInvalidManifest)
	}
	for target, art := range m.Targets {
		wantFormat, ok := supportedDesktopTargets[target]
		if !ok {
			return fmt.Errorf("%w: unknown desktop target %q", ErrInvalidManifest, target)
		}
		if strings.TrimSpace(art.Path) == "" {
			return fmt.Errorf("%w: target %s requires path", ErrInvalidManifest, target)
		}
		if art.Format == "" {
			art.Format = wantFormat
			m.Targets[target] = art
		} else if art.Format != wantFormat {
			return fmt.Errorf("%w: target %s format %q does not match expected %q", ErrInvalidManifest, target, art.Format, wantFormat)
		}
		if art.SHA256 != "" {
			norm, err := normalizeSHA256Hex(art.SHA256)
			if err != nil {
				return fmt.Errorf("%w: target %s sha256: %v", ErrInvalidManifest, target, err)
			}
			art.SHA256 = norm
			m.Targets[target] = art
		}
	}
	return nil
}

// RequiredCapabilities returns the Capability bitmask declared under
// capabilities.required.
func (m *Manifest) RequiredCapabilities() (Capability, error) {
	var mask Capability
	for _, name := range m.Capabilities.Required {
		bit, err := ParseCapability(name)
		if err != nil {
			return CapNone, err
		}
		mask |= bit
	}
	return mask, nil
}

// OptionalCapabilities returns the Capability bitmask declared under
// capabilities.optional.
func (m *Manifest) OptionalCapabilities() (Capability, error) {
	var mask Capability
	for _, name := range m.Capabilities.Optional {
		bit, err := ParseCapability(name)
		if err != nil {
			return CapNone, err
		}
		mask |= bit
	}
	return mask, nil
}

// ResolveTarget looks up target in m.Targets and resolves its file path.
// Relative paths are resolved against m.Dir and rejected if they escape m.Dir.
func (m *Manifest) ResolveTarget(target string) (TargetArtifact, string, error) {
	art, ok := m.Targets[target]
	if !ok {
		avail := make([]string, 0, len(m.Targets))
		for k := range m.Targets {
			avail = append(avail, k)
		}
		slices.Sort(avail)
		return TargetArtifact{}, "", &TargetMismatchError{Target: target, Available: avail}
	}
	wantFormat, ok := supportedDesktopTargets[target]
	if !ok {
		return TargetArtifact{}, "", &TargetMismatchError{Target: target}
	}
	if art.Format == "" {
		art.Format = wantFormat
	} else if art.Format != wantFormat {
		return TargetArtifact{}, "", fmt.Errorf("%w: target %s format %q does not match expected %q", ErrInvalidManifest, target, art.Format, wantFormat)
	}
	path := art.Path
	if !filepath.IsAbs(path) {
		base := m.Dir
		if base == "" {
			var err error
			base, err = os.Getwd()
			if err != nil {
				return TargetArtifact{}, "", err
			}
		}
		baseAbs, err := filepath.Abs(base)
		if err != nil {
			return TargetArtifact{}, "", err
		}
		joined := filepath.Clean(filepath.Join(baseAbs, filepath.FromSlash(path)))
		rel, err := filepath.Rel(baseAbs, joined)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return TargetArtifact{}, "", fmt.Errorf("%w: target %s path %q escapes manifest directory", ErrInvalidManifest, target, art.Path)
		}
		path = joined
	} else {
		path = filepath.Clean(path)
	}
	return art, path, nil
}

// FileSHA256 computes the lowercase hex SHA-256 digest of the file at path.
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// VerifyFileSHA256 hashes path with SHA-256 and compares it in constant time
// against expectedHex. It returns the computed lowercase hex digest.
func VerifyFileSHA256(path, expectedHex string) (string, error) {
	norm, err := normalizeSHA256Hex(expectedHex)
	if err != nil {
		return "", &IntegrityError{Path: path, Expected: expectedHex, Cause: err}
	}
	wantBytes, err := hex.DecodeString(norm)
	if err != nil {
		return "", &IntegrityError{Path: path, Expected: expectedHex, Cause: err}
	}
	actualHex, err := FileSHA256(path)
	if err != nil {
		return "", &IntegrityError{Path: path, Expected: norm, Cause: err}
	}
	actualBytes, err := hex.DecodeString(actualHex)
	if err != nil {
		return "", &IntegrityError{Path: path, Expected: norm, Cause: err}
	}
	if subtle.ConstantTimeCompare(actualBytes, wantBytes) != 1 {
		return actualHex, &IntegrityError{Path: path, Expected: norm, Actual: actualHex}
	}
	return actualHex, nil
}

func normalizeSHA256Hex(s string) (string, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	s = strings.TrimPrefix(s, "sha256:")
	if len(s) != 64 {
		return "", fmt.Errorf("expected 64 hex digits, got %d", len(s))
	}
	if _, err := hex.DecodeString(s); err != nil {
		return "", err
	}
	return s, nil
}
