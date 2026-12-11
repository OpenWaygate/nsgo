// Package playpreflight runs offline Google Play policy and packaging checks on
// an Android App Bundle (.aab) before upload.
//
// Ported from GPC (https://github.com/yasserstudio/gpc),
// Copyright (c) 2026 GPC Contributors, MIT License (see LICENSE).
package playpreflight

import (
	"slices"
	"time"
)

// DefaultTargetSDKMinimum is the targetSdkVersion Google Play requires.
const DefaultTargetSDKMinimum = 36

// Severity ranks a preflight finding.
type Severity string

const (
	SeverityCritical Severity = "critical"
	SeverityError    Severity = "error"
	SeverityWarning  Severity = "warning"
	SeverityInfo     Severity = "info"
)

// Rank orders severities from least to most severe.
func (s Severity) Rank() int {
	switch s {
	case SeverityInfo:
		return 0
	case SeverityWarning:
		return 1
	case SeverityError:
		return 2
	case SeverityCritical:
		return 3
	default:
		return -1
	}
}

// Valid reports whether s is a known severity name.
func (s Severity) Valid() bool {
	return s.Rank() >= 0
}

// Finding is one issue or advisory reported by a preflight scanner.
type Finding struct {
	Scanner            string   `json:"scanner"`
	RuleID             string   `json:"ruleId"`
	Severity           Severity `json:"severity"`
	File               string   `json:"file,omitempty"`
	Title              string   `json:"title"`
	Message            string   `json:"message"`
	Suggestion         string   `json:"suggestion,omitempty"`
	PolicyURL          string   `json:"policyUrl,omitempty"`
	Acknowledged       bool     `json:"acknowledged,omitzero"`
	AcknowledgedReason string   `json:"acknowledgedReason,omitempty"`
}

// Summary counts unacknowledged findings by severity plus acknowledged findings.
type Summary struct {
	Critical     int `json:"critical"`
	Error        int `json:"error"`
	Warning      int `json:"warning"`
	Info         int `json:"info"`
	Acknowledged int `json:"acknowledged,omitzero"`
}

// Result is the output of a preflight run.
type Result struct {
	File       string    `json:"file,omitempty"`
	Package    string    `json:"package,omitempty"`
	Scanners   []string  `json:"scanners"`
	Findings   []Finding `json:"findings"`
	Summary    Summary   `json:"summary"`
	Passed     bool      `json:"passed"`
	DurationMs int64     `json:"durationMs"`
	failOn     Severity
}

// Config configures a preflight run.
type Config struct {
	// File is the display path of the inspected bundle.
	File string
	// Scanners restricts execution to the named scanners; empty runs all scanners.
	Scanners []string
	// FailOn is the minimum unacknowledged severity that fails preflight (default: error).
	FailOn Severity
	// TargetSDKMinimum is the minimum required targetSdkVersion (default: DefaultTargetSDKMinimum).
	TargetSDKMinimum int
	// Acknowledged maps rule IDs to reasons documented in nsgo.yaml.
	Acknowledged map[string]string
	// PreviousCertFingerprint, when set, checks the bundle's signing certificate against it.
	PreviousCertFingerprint string
	// Now overrides the current time for date-dependent checks (default: time.Now().UTC()).
	Now time.Time
}

// Bundle holds the parsed contents of an Android App Bundle.
type Bundle struct {
	Manifest        Manifest
	Entries         []ZipEntry
	DeferredModules []string
	NativeLibs      []NativeLib
	NativeLibCount  int
	SigningCert     *SigningCert
	SigningError    string
}

// Manifest holds the fields decoded from base/manifest/AndroidManifest.xml.
type Manifest struct {
	Package              string
	VersionCode          int64
	VersionName          string
	MinSDK               int
	TargetSDK            int
	Debuggable           bool
	TestOnly             bool
	UsesCleartextTraffic bool
	ExtractNativeLibs    bool
	PageSizeCompat       bool
	Permissions          []string
	Features             []Feature
	Activities           []Component
	Services             []Component
	Receivers            []Component
	Providers            []Component
	MetaData             map[string]string
}

// AllComponents returns activities, services, receivers and providers in order.
func (m Manifest) AllComponents() []Component {
	all := make([]Component, 0, len(m.Activities)+len(m.Services)+len(m.Receivers)+len(m.Providers))
	all = append(all, m.Activities...)
	all = append(all, m.Services...)
	all = append(all, m.Receivers...)
	all = append(all, m.Providers...)
	return all
}

// Feature is a <uses-feature> declaration in the manifest.
type Feature struct {
	Name     string
	Required bool
}

// Component is an <activity>, <service>, <receiver> or <provider> declaration.
type Component struct {
	Kind                  string
	Name                  string
	Exported              *bool
	Permission            string
	ForegroundServiceType string
	HasIntentFilter       bool
	IntentActions         []string
	IntentCategories      []string
}

// ZipEntry is metadata for one file entry in the bundle archive.
type ZipEntry struct {
	Path             string
	CompressedSize   uint64
	UncompressedSize uint64
}

// NativeLib is one inspected native shared library inside the bundle.
type NativeLib struct {
	Path     string
	ABI      string
	ELF      ELFInfo
	ValidELF bool
}

// ELFInfo summarizes the ELF program headers of a native library.
type ELFInfo struct {
	MinAlign uint64
	Is64     bool
}

// SigningCert describes the upload signing certificate extracted from META-INF/*.RSA|.DSA|.EC.
type SigningCert struct {
	Entry       string    `json:"entry"`
	Subject     string    `json:"subject"`
	Fingerprint string    `json:"fingerprint"`
	NotBefore   time.Time `json:"notBefore"`
	NotAfter    time.Time `json:"notAfter"`
}

// SigningConsistencyResult reports signing key consistency across releases.
type SigningConsistencyResult struct {
	Package             string `json:"package,omitempty"`
	CurrentVersionCode  int64  `json:"currentVersionCode,omitzero"`
	CurrentFingerprint  string `json:"currentFingerprint"`
	PreviousVersionCode int64  `json:"previousVersionCode,omitzero"`
	PreviousFingerprint string `json:"previousFingerprint,omitempty"`
	Consistent          bool   `json:"consistent"`
	FirstRelease        bool   `json:"firstRelease,omitzero"`
}

// allScannerNames lists the registered offline scanner names in execution order.
var allScannerNames = []string{
	"manifest",
	"native-libs",
	"permissions",
	"policy",
	"signing",
}

// ScannerNames returns the list of valid offline scanner names.
func ScannerNames() []string {
	return slices.Clone(allScannerNames)
}
