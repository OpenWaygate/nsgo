package main

import (
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

const (
	defaultPlayDataSafetyFile = "data_safety.csv"
	playDataSafetyStateFile   = "play-data-safety.yaml"
	maxPlayDataSafetyBytes    = 4 << 20
)

// playDataSafety holds a validated Google Play Data safety CSV export ready to upload.
type playDataSafety struct {
	Path    string
	Content string
	SHA256  string
	Rows    int
}

// playDataSafetyState records the last Data safety CSV uploaded for a project
// under .nsgo/ so unchanged publish runs are a no-op and store builds know the
// declaration has been uploaded.
type playDataSafetyState struct {
	Package string `yaml:"package"`
	SHA256  string `yaml:"sha256"`
}

// resolveSafeListingFile resolves a relative path inside a store listings root
// directory, rejecting absolute paths and traversal outside rootDir.
func resolveSafeListingFile(rootDir, raw, field string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", nil
	}
	if filepath.IsAbs(p) {
		return "", fmt.Errorf("%s %q must be relative to the listings directory", field, p)
	}
	joined := filepath.Clean(filepath.Join(rootDir, filepath.FromSlash(p)))
	relToRoot, err := filepath.Rel(rootDir, joined)
	if err != nil || relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%s %q escapes the listings directory", field, p)
	}
	return joined, nil
}

func resolvePlayDataSafetyFlag(flagPath, baseDir string, p *project) string {
	flagPath = strings.TrimSpace(flagPath)
	if flagPath == "" || filepath.IsAbs(flagPath) {
		return flagPath
	}
	if p != nil {
		candidate := p.resolve(flagPath)
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
		if _, err := os.Stat(flagPath); err != nil {
			return candidate
		}
		return flagPath
	}
	if baseDir != "" && baseDir != "." {
		candidate := filepath.Join(baseDir, flagPath)
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
		if _, err := os.Stat(flagPath); err != nil {
			return candidate
		}
	}
	return flagPath
}

// resolvePlayDataSafetyPath finds the Google Play Data safety CSV path in order:
// CLI -data-safety flag, store/listing.yaml's google_play.data_safety,
// nsgo.yaml's store.data_safety, and finally data_safety.csv in listingsDir.
func resolvePlayDataSafetyPath(flagPath, manifestPath, listingsDir, baseDir string, p *project) (string, bool, error) {
	if strings.TrimSpace(flagPath) != "" {
		return resolvePlayDataSafetyFlag(flagPath, baseDir, p), true, nil
	}
	if manifestPath != "" {
		return manifestPath, true, nil
	}
	if p != nil && p.Store.DataSafety != "" {
		return p.Store.DataSafety, true, nil
	}
	if listingsDir == "" {
		return "", false, nil
	}
	candidate := filepath.Join(listingsDir, defaultPlayDataSafetyFile)
	if _, err := os.Stat(candidate); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	return candidate, false, nil
}

func resolveAndLoadPlayDataSafety(flagPath, manifestPath, listingsDir, baseDir string, p *project) (*playDataSafety, error) {
	csvPath, _, err := resolvePlayDataSafetyPath(flagPath, manifestPath, listingsDir, baseDir, p)
	if err != nil || csvPath == "" {
		return nil, err
	}
	return loadPlayDataSafety(csvPath)
}

// loadPlayDataSafety reads and validates a Google Play Data safety CSV file.
func loadPlayDataSafety(path string) (*playDataSafety, error) {
	display := rel(path)
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("Google Play Data safety %s: %w", display, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%s: row 1: expected a Data safety CSV file, got a directory", display)
	}
	if info.Size() > maxPlayDataSafetyBytes {
		return nil, fmt.Errorf("%s: row 1: Data safety CSV exceeds %d bytes", display, maxPlayDataSafetyBytes)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("Google Play Data safety %s: %w", display, err)
	}
	if len(raw) > maxPlayDataSafetyBytes {
		return nil, fmt.Errorf("%s: row 1: Data safety CSV exceeds %d bytes", display, maxPlayDataSafetyBytes)
	}
	ds, err := parsePlayDataSafetyCSV(display, raw)
	if err != nil {
		return nil, err
	}
	absPath, err := filepath.Abs(path)
	if err == nil {
		ds.Path = absPath
	} else {
		ds.Path = path
	}
	return ds, nil
}

// parsePlayDataSafetyCSV validates raw as a Google Play Console Data safety CSV
// export. Every validation failure names displayPath and the 1-based row number.
func parsePlayDataSafetyCSV(displayPath string, raw []byte) (*playDataSafety, error) {
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("%s: row 1: Data safety CSV is not valid UTF-8", displayPath)
	}
	text := strings.TrimPrefix(string(raw), "\uFEFF")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	if strings.TrimSpace(text) == "" {
		return nil, fmt.Errorf("%s: row 1: Data safety CSV is empty", displayPath)
	}

	reader := csv.NewReader(strings.NewReader(text))
	reader.FieldsPerRecord = 0

	header, err := reader.Read()
	if err != nil {
		return nil, fmt.Errorf("%s: row 1: %w", displayPath, err)
	}
	if len(header) < 3 {
		return nil, fmt.Errorf("%s: row 1: expected at least 3 columns (Question ID, Response ID, Response value), got %d", displayPath, len(header))
	}

	qCol, rCol, vCol, reqCol := -1, -1, -1, -1
	for i, col := range header {
		switch normalizePlayDataSafetyHeader(col) {
		case "question id (machine readable)", "question id":
			if qCol >= 0 {
				return nil, fmt.Errorf("%s: row 1: duplicate Question ID header column", displayPath)
			}
			qCol = i
		case "response id (machine readable)", "response (machine readable)", "response id":
			if rCol >= 0 {
				return nil, fmt.Errorf("%s: row 1: duplicate Response ID header column", displayPath)
			}
			rCol = i
		case "response value":
			if vCol >= 0 {
				return nil, fmt.Errorf("%s: row 1: duplicate Response value header column", displayPath)
			}
			vCol = i
		case "answer requirement":
			if reqCol >= 0 {
				return nil, fmt.Errorf("%s: row 1: duplicate Answer requirement header column", displayPath)
			}
			reqCol = i
		}
	}
	if qCol < 0 {
		return nil, fmt.Errorf("%s: row 1: missing required Google Play Data safety header %q", displayPath, "Question ID (machine readable)")
	}
	if rCol < 0 {
		return nil, fmt.Errorf("%s: row 1: missing required Google Play Data safety header %q", displayPath, "Response ID (machine readable)")
	}
	if vCol < 0 {
		return nil, fmt.Errorf("%s: row 1: missing required Google Play Data safety header %q", displayPath, "Response value")
	}

	seen := map[string]int{}
	singleChoiceTrue := map[string]int{}
	dataRows := 0
	for recordNum := 2; ; recordNum++ {
		rec, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			row := recordNum
			if parseErr, ok := errors.AsType[*csv.ParseError](err); ok && parseErr.Line > 0 {
				row = parseErr.Line
			}
			return nil, fmt.Errorf("%s: row %d: %w", displayPath, row, err)
		}
		row, _ := reader.FieldPos(0)
		if row <= 0 {
			row = recordNum
		}
		qID := strings.TrimSpace(rec[qCol])
		rID := strings.TrimSpace(rec[rCol])
		val := strings.TrimSpace(rec[vCol])

		if qID == "" {
			return nil, fmt.Errorf("%s: row %d: Question ID is required", displayPath, row)
		}
		if !validPlaySafetyQuestionID(qID) {
			return nil, fmt.Errorf("%s: row %d: invalid Question ID %q (expected a PSL_* identifier)", displayPath, row, qID)
		}
		if rID != "" && !validPlaySafetyToken(rID) {
			return nil, fmt.Errorf("%s: row %d: invalid Response ID %q", displayPath, row, rID)
		}
		key := qID + "\x00" + rID
		if prevRow, dup := seen[key]; dup {
			if rID != "" {
				return nil, fmt.Errorf("%s: row %d: duplicate entry for %s / %s (already defined on row %d)", displayPath, row, qID, rID, prevRow)
			}
			return nil, fmt.Errorf("%s: row %d: duplicate entry for %s (already defined on row %d)", displayPath, row, qID, prevRow)
		}
		seen[key] = row

		if reqCol >= 0 {
			req := strings.ToUpper(strings.TrimSpace(rec[reqCol]))
			switch req {
			case "", "OPTIONAL", "MAYBE_REQUIRED":
			case "REQUIRED":
				if val == "" {
					return nil, fmt.Errorf("%s: row %d: %s is REQUIRED and must have a Response value", displayPath, row, qID)
				}
			case "SINGLE_CHOICE":
				if val != "" {
					b, ok := parsePlaySafetyBool(val)
					if !ok {
						return nil, fmt.Errorf("%s: row %d: %s response value %q must be TRUE or FALSE", displayPath, row, qID, val)
					}
					if b {
						if prevRow, exists := singleChoiceTrue[qID]; exists {
							return nil, fmt.Errorf("%s: row %d: %s is SINGLE_CHOICE and already has TRUE on row %d", displayPath, row, qID, prevRow)
						}
						singleChoiceTrue[qID] = row
					}
				}
			case "MULTIPLE_CHOICE":
				if val != "" {
					if _, ok := parsePlaySafetyBool(val); !ok {
						return nil, fmt.Errorf("%s: row %d: %s response value %q must be TRUE or FALSE", displayPath, row, qID, val)
					}
				}
			default:
				return nil, fmt.Errorf("%s: row %d: unknown Answer requirement %q", displayPath, row, strings.TrimSpace(rec[reqCol]))
			}
		}

		if qID == "PSL_DATA_COLLECTION_COLLECTS_PERSONAL_DATA" && val != "" {
			if _, ok := parsePlaySafetyBool(val); !ok {
				return nil, fmt.Errorf("%s: row %d: %s response value %q must be TRUE or FALSE", displayPath, row, qID, val)
			}
		}
		if (strings.HasSuffix(qID, "_URL") || strings.Contains(qID, "_URL_")) && val != "" {
			if err := validateHTTPURL(val); err != nil {
				return nil, fmt.Errorf("%s: row %d: %s: %w", displayPath, row, qID, err)
			}
		}
		dataRows++
	}
	if dataRows == 0 {
		return nil, fmt.Errorf("%s: row 1: Data safety CSV has no answer rows", displayPath)
	}
	sum := sha256.Sum256([]byte(text))
	return &playDataSafety{
		Content: text,
		SHA256:  hex.EncodeToString(sum[:]),
		Rows:    dataRows,
	}, nil
}

func normalizePlayDataSafetyHeader(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

func validPlaySafetyQuestionID(s string) bool {
	if !strings.HasPrefix(s, "PSL_") || len(s) == len("PSL_") {
		return false
	}
	return validPlaySafetyToken(s)
}

func validPlaySafetyToken(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == ':' || c == '-' || c == '.' {
			continue
		}
		return false
	}
	return true
}

func parsePlaySafetyBool(s string) (bool, bool) {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "TRUE":
		return true, true
	case "FALSE":
		return false, true
	default:
		return false, false
	}
}

// uploadDataSafety posts the validated CSV contents to Google Play's
// applications.dataSafety endpoint (Android Publisher API v3).
func (c *googlePlayClient) uploadDataSafety(ctx context.Context, packageName, safetyLabels string) error {
	path := "/androidpublisher/v3/applications/" + url.PathEscape(packageName) + "/dataSafety"
	body := struct {
		SafetyLabels string `json:"safetyLabels"`
	}{
		SafetyLabels: safetyLabels,
	}
	if err := c.doJSON(ctx, http.MethodPost, path, body, nil); err != nil {
		return fmt.Errorf("upload Google Play Data safety: %w", err)
	}
	return nil
}

func playDataSafetyStatePath(p *project) string {
	if p == nil || p.Dir == "" {
		return ""
	}
	return p.cache(playDataSafetyStateFile)
}

func readPlayDataSafetyState(p *project) (playDataSafetyState, bool) {
	statePath := playDataSafetyStatePath(p)
	if statePath == "" {
		return playDataSafetyState{}, false
	}
	data, err := os.ReadFile(statePath)
	if err != nil {
		return playDataSafetyState{}, false
	}
	var state playDataSafetyState
	if err := yaml.Unmarshal(data, &state); err != nil {
		return playDataSafetyState{}, false
	}
	if state.Package == "" || state.SHA256 == "" {
		return playDataSafetyState{}, false
	}
	return state, true
}

func writePlayDataSafetyState(p *project, state playDataSafetyState) error {
	statePath := playDataSafetyStatePath(p)
	if statePath == "" {
		return nil
	}
	data, err := yaml.Marshal(state)
	if err != nil {
		return err
	}
	dir := filepath.Dir(statePath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".play-data-safety-*.yaml")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, statePath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func playDataSafetyUnchanged(p *project, pkg string, ds *playDataSafety) bool {
	if ds == nil || pkg == "" {
		return false
	}
	state, ok := readPlayDataSafetyState(p)
	return ok && state.Package == pkg && state.SHA256 == ds.SHA256
}

// playDataSafetyUploaded reports whether the project's Data safety CSV is
// present, valid, and matches the last declaration uploaded by nsgo publish.
func (p *project) playDataSafetyUploaded() bool {
	if p == nil || p.Dir == "" {
		return false
	}
	state, ok := readPlayDataSafetyState(p)
	if !ok {
		return false
	}
	listingsDir := resolveStoreListingsDir("", p.Dir, p)
	manifestPkg, manifestDataSafety := readPlayListingDataSafetyHints(listingsDir)
	pkg := strings.TrimSpace(firstNonEmpty(manifestPkg, p.ID))
	if pkg == "" || state.Package != pkg {
		return false
	}
	ds, err := resolveAndLoadPlayDataSafety("", manifestDataSafety, listingsDir, p.Dir, p)
	if err != nil || ds == nil {
		return false
	}
	return state.SHA256 == ds.SHA256
}

// readPlayListingDataSafetyHints reads google_play.package_name and
// google_play.data_safety from listingsDir/listing.yaml when present.
func readPlayListingDataSafetyHints(listingsDir string) (pkg, dataSafety string) {
	if listingsDir == "" {
		return "", ""
	}
	absDir, err := filepath.Abs(listingsDir)
	if err != nil {
		return "", ""
	}
	data, err := os.ReadFile(filepath.Join(absDir, "listing.yaml"))
	if err != nil {
		return "", ""
	}
	var manifest storeManifest
	if err := decodeStrictYAML(data, &manifest); err != nil {
		return "", ""
	}
	if manifest.GooglePlay.DataSafety != "" {
		resolved, err := resolveSafeListingFile(absDir, manifest.GooglePlay.DataSafety, "google_play.data_safety")
		if err == nil {
			dataSafety = resolved
		}
	}
	return strings.TrimSpace(manifest.GooglePlay.PackageName), dataSafety
}

// syncGooglePlayDataSafety uploads ds to Google Play unless the project's local
// state already records the same package and digest.
func syncGooglePlayDataSafety(ctx context.Context, client *googlePlayClient, pkg string, ds *playDataSafety, p *project) (bool, error) {
	if ds == nil {
		return false, nil
	}
	if playDataSafetyUnchanged(p, pkg, ds) {
		note("Google Play Data safety declaration for %s is unchanged (%s)", pkg, rel(ds.Path))
		return false, nil
	}
	if err := client.uploadDataSafety(ctx, pkg, ds.Content); err != nil {
		return false, err
	}
	if err := writePlayDataSafetyState(p, playDataSafetyState{Package: pkg, SHA256: ds.SHA256}); err != nil {
		return false, err
	}
	done("updated Google Play Data safety declaration for %s (%s)", pkg, rel(ds.Path))
	return true, nil
}

// publishPlayDataSafety validates and uploads a Google Play Data safety CSV
// without uploading a bundle or store listings.
func publishPlayDataSafety(ctx context.Context, o publishOptions, path string) error {
	baseDir := path
	if baseDir == "" {
		baseDir = "."
	}
	var p *project
	loaded, err := load(baseDir)
	if err == nil {
		p = loaded
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	listingsDir := resolveStoreListingsDir(o.listings, baseDir, p)
	manifestPkg, manifestDataSafety := readPlayListingDataSafetyHints(listingsDir)

	ds, err := resolveAndLoadPlayDataSafety(o.dataSafety, manifestDataSafety, listingsDir, baseDir, p)
	if err != nil {
		return err
	}
	if ds == nil {
		return errors.New("publish: no Google Play Data safety CSV found")
	}

	pkg := manifestPkg
	if pkg == "" && p != nil {
		pkg = p.ID
	}
	pkg = strings.TrimSpace(pkg)
	if pkg == "" {
		return errors.New("publish: Google Play package name is required (set id in nsgo.yaml or google_play.package_name in store/listing.yaml)")
	}

	if o.dryRun {
		done("validated Google Play Data safety declaration for %s (%s, %d row(s))", pkg, rel(ds.Path), ds.Rows)
		return nil
	}
	if playDataSafetyUnchanged(p, pkg, ds) {
		done("Google Play Data safety declaration for %s is already up to date (%s)", pkg, rel(ds.Path))
		return nil
	}

	client := o.googlePlayClient
	if client == nil {
		client, err = newGooglePlayClientFromEnv(ctx)
		if err != nil {
			return err
		}
		if cred := client.credentialSummary(); cred != "" {
			note("Google Play auth: %s", cred)
		}
	}
	if err := client.uploadDataSafety(ctx, pkg, ds.Content); err != nil {
		return err
	}
	if err := writePlayDataSafetyState(p, playDataSafetyState{Package: pkg, SHA256: ds.SHA256}); err != nil {
		return err
	}
	done("updated Google Play Data safety declaration for %s (%s)", pkg, rel(ds.Path))
	return nil
}
