package main

import (
	"archive/zip"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	defaultGoogleStorageBaseURL = "https://storage.googleapis.com"

	appStoreVendorEnvVar    = "NSGO_APP_STORE_VENDOR_NUMBER"
	ascVendorEnvVar         = "ASC_VENDOR_NUMBER"
	appStoreAppIDEnvVar     = "NSGO_APP_STORE_APP_ID"
	playReportsBucketEnvVar = "NSGO_PLAY_REPORTS_BUCKET"
	playDeveloperIDEnvVar   = "NSGO_PLAY_DEVELOPER_ID"

	maxReportDownloadBytes = 512 << 20 // 512 MiB ceiling on downloads and inflated report files.
	maxPlayZipEntries      = 64
)

var (
	salesReportVersionRe = regexp.MustCompile(`^[0-9]+_[0-9]+$`)
	gcsBucketNameRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,221}$`)
	sixDigitMonthRe      = regexp.MustCompile(`([0-9]{4})([0-9]{2})`)
)

// publishReportsOptions holds the flags and testable dependencies for nsgo publish reports.
type publishReportsOptions struct {
	store      string
	report     string
	date       string
	output     string
	listings   string
	jsonOutput bool
	list       bool

	// App Store Connect options.
	vendor     string
	reportType string
	subtype    string
	frequency  string
	version    string
	region     string
	app        string
	accessType string
	category   string
	name       string

	// Google Play options.
	bucket      string
	developerID string
	pkg         string
	dimension   string

	// Injectable clients and output stream for tests.
	appStoreClient    *appStoreClient
	playStorageClient *googlePlayClient
	stdout            io.Writer
}

type reportOutputResult struct {
	Store          string             `json:"store"`
	Report         string             `json:"report"`
	Date           string             `json:"date,omitempty"`
	RequestID      string             `json:"request_id,omitempty"`
	RequestCreated bool               `json:"request_created,omitempty"`
	Pending        bool               `json:"pending,omitempty"`
	Bucket         string             `json:"bucket,omitempty"`
	Files          []reportFileResult `json:"files,omitempty"`
	Available      []reportListItem   `json:"available,omitempty"`
}

type reportFileResult struct {
	Path   string `json:"path"`
	Bytes  int64  `json:"bytes"`
	Source string `json:"source,omitempty"`
}

type reportListItem struct {
	Name        string `json:"name"`
	Category    string `json:"category,omitempty"`
	Granularity string `json:"granularity,omitempty"`
	Date        string `json:"date,omitempty"`
	ID          string `json:"id,omitempty"`
	Size        int64  `json:"size,omitempty"`
	Updated     string `json:"updated,omitempty"`
}

type downloadedReportFile struct {
	defaultName string
	source      string
	data        []byte
}

func publishReports(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("publish reports", flag.ExitOnError)
	var o publishReportsOptions
	bindPublishReportsFlags(fs, &o)
	if err := parseCommand(fs, args, 1); err != nil {
		return err
	}
	return runPublishReports(ctx, o, fs.Arg(0))
}

func bindPublishReportsFlags(fs *flag.FlagSet, o *publishReportsOptions) {
	fs.StringVar(&o.store, "store", "", "store to read reports from: `appstore` or `play`")
	fs.StringVar(&o.report, "report", "", "report to fetch: appstore (`sales`, `finance`, `analytics`) or play (`earnings`, `sales`, `estimated_sales`, `play_balance`, `installs`, `crashes`, `ratings`, `reviews`, `store_performance`, `subscriptions`)")
	fs.StringVar(&o.date, "date", "", "report `date` or period (YYYY-MM-DD, YYYY-MM or YYYY depending on report)")
	fs.StringVar(&o.output, "output", "", "output file path, directory, or `-` for standard output (default: current directory)")
	fs.StringVar(&o.listings, "listings", "", "store listings `directory` for resolving app IDs or package names")
	fs.BoolVar(&o.jsonOutput, "json", false, "write a JSON summary of written or listed reports to standard output")
	fs.BoolVar(&o.list, "list", false, "list available reports without downloading")

	// App Store Connect flags.
	fs.StringVar(&o.vendor, "vendor", "", "App Store Connect vendor `number` for sales and finance reports (env: NSGO_APP_STORE_VENDOR_NUMBER)")
	fs.StringVar(&o.reportType, "type", "", "App Store report `type` override (sales: SALES, SUBSCRIPTION, SUBSCRIBER, ...; finance: FINANCIAL, FINANCE_DETAIL)")
	fs.StringVar(&o.subtype, "subtype", "", "App Store sales report `subtype`: SUMMARY, DETAILED, SUMMARY_INSTALL_TYPE, SUMMARY_TERRITORY or SUMMARY_CHANNEL")
	fs.StringVar(&o.frequency, "frequency", "", "App Store `frequency` or granularity: DAILY, WEEKLY, MONTHLY or YEARLY")
	fs.StringVar(&o.version, "version", "", "App Store sales report `version` (e.g. 1_0, 1_4; default chosen for the report)")
	fs.StringVar(&o.region, "region", "", "App Store finance `region` code (default: ZZ for FINANCIAL, Z1 for FINANCE_DETAIL)")
	fs.StringVar(&o.app, "app", "", "App Store Connect app `ID` or bundle ID for analytics reports (env: NSGO_APP_STORE_APP_ID)")
	fs.StringVar(&o.accessType, "access-type", "", "App Store analytics request access `type`: ONGOING (default) or ONE_TIME_SNAPSHOT")
	fs.StringVar(&o.category, "category", "", "App Store analytics report `category` filter (e.g. APP_USAGE, COMMERCE)")
	fs.StringVar(&o.name, "name", "", "App Store analytics report `name` filter")

	// Google Play flags.
	fs.StringVar(&o.bucket, "bucket", "", "Google Play Cloud Storage `bucket` name or gs:// URI (env: NSGO_PLAY_REPORTS_BUCKET)")
	fs.StringVar(&o.developerID, "developer-id", "", "Google Play developer account `ID` used to derive pubsite_prod_rev_<id> (env: NSGO_PLAY_DEVELOPER_ID)")
	fs.StringVar(&o.pkg, "package", "", "Google Play Android `package` name for statistics reports (default: store listing or nsgo.yaml id)")
	fs.StringVar(&o.dimension, "dimension", "", "Google Play statistics report `dimension`: overview (default), country, language, os_version, device, app_version, carrier or traffic_source")
}

func runPublishReports(ctx context.Context, o publishReportsOptions, dir string) error {
	if o.stdout == nil {
		o.stdout = os.Stdout
	}
	store := strings.ToLower(strings.TrimSpace(o.store))
	if store == "" {
		return errors.New("publish reports: -store is required (use appstore or play)")
	}
	if store != storeTargetAppStore && store != storeTargetPlay {
		return fmt.Errorf("publish reports: unknown -store %q; use appstore or play", o.store)
	}
	report := strings.ToLower(strings.TrimSpace(o.report))
	if report == "" {
		if store == storeTargetAppStore {
			return errors.New("publish reports: -report is required for appstore (use sales, finance or analytics)")
		}
		return errors.New("publish reports: -report is required for play (use earnings, sales, estimated_sales, play_balance, installs, crashes, ratings, reviews, store_performance or subscriptions)")
	}
	if o.output == "-" && o.jsonOutput {
		return errors.New("publish reports: -output - cannot be combined with -json")
	}
	if o.output != "" && o.list {
		return errors.New("publish reports: -output cannot be used with -list")
	}

	var result reportOutputResult
	var err error
	switch store {
	case storeTargetAppStore:
		if o.bucket != "" || o.developerID != "" || o.pkg != "" || o.dimension != "" {
			return errors.New("publish reports: -bucket, -developer-id, -package and -dimension apply only to -store play")
		}
		result, err = runAppStoreReports(ctx, o, report, dir)
	case storeTargetPlay:
		if o.vendor != "" || o.reportType != "" || o.subtype != "" || o.frequency != "" || o.version != "" || o.region != "" || o.app != "" || o.accessType != "" || o.category != "" || o.name != "" {
			return errors.New("publish reports: -vendor, -type, -subtype, -frequency, -version, -region, -app, -access-type, -category and -name apply only to -store appstore")
		}
		result, err = runGooglePlayReports(ctx, o, report, dir)
	}
	if err != nil {
		return err
	}

	if o.jsonOutput {
		enc := json.NewEncoder(o.stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(result)
	}
	if o.list {
		for _, item := range result.Available {
			var meta []string
			if item.Category != "" {
				meta = append(meta, item.Category)
			}
			if item.Granularity != "" {
				meta = append(meta, item.Granularity)
			}
			if item.Date != "" {
				meta = append(meta, item.Date)
			}
			if item.Size > 0 {
				meta = append(meta, fmt.Sprintf("%d bytes", item.Size))
			}
			if len(meta) > 0 {
				fmt.Fprintf(o.stdout, "%s\t%s\n", item.Name, strings.Join(meta, "\t"))
			} else {
				fmt.Fprintln(o.stdout, item.Name)
			}
		}
		if len(result.Available) == 0 {
			note("no matching %s %s reports found", result.Store, result.Report)
		}
		return nil
	}
	if result.Pending {
		if result.RequestCreated {
			done("created App Store analytics report request %s", result.RequestID)
		} else {
			note("App Store analytics report request %s is active", result.RequestID)
		}
		note("Apple generates analytics report instances asynchronously (typically within 24-48 hours); run this command again later to download them")
		return nil
	}
	if o.output != "-" {
		for _, f := range result.Files {
			done("wrote %s (%d bytes)", rel(f.Path), f.Bytes)
		}
	}
	return nil
}

// resolveReportProjectContext optionally loads nsgo.yaml and store/listing.yaml to discover
// app identifiers. When dir is empty, missing project/listing files are ignored so the
// command works outside an app directory.
func resolveReportProjectContext(dir, listingsFlag string) (appID, bundleID, playPkg string, err error) {
	var p *project
	if strings.TrimSpace(dir) != "" {
		p, err = load(dir)
		if err != nil {
			return "", "", "", err
		}
	} else if _, statErr := os.Stat("nsgo.yaml"); statErr == nil {
		p, err = load(".")
		if err != nil {
			return "", "", "", err
		}
	}
	if p != nil {
		bundleID = strings.TrimSpace(p.ID)
		playPkg = strings.TrimSpace(p.ID)
	}
	listingsDir := strings.TrimSpace(listingsFlag)
	if listingsDir == "" {
		if p != nil && strings.TrimSpace(p.Store.Dir) != "" {
			listingsDir = resolveStoreListingsDir("", dir, p)
		} else {
			base := dir
			if base == "" {
				base = "."
			}
			candidate := filepath.Join(base, defaultStoreListingsDir)
			if _, statErr := os.Stat(filepath.Join(candidate, "listing.yaml")); statErr == nil {
				listingsDir = candidate
			}
		}
	}
	if listingsDir != "" {
		listings, loadErr := loadStoreListings(listingsDir, p)
		if loadErr != nil {
			if listingsFlag != "" {
				return "", "", "", loadErr
			}
		} else {
			if id := strings.TrimSpace(listings.Manifest.AppStore.AppID); id != "" {
				appID = id
			}
			if bid := strings.TrimSpace(listings.Manifest.AppStore.BundleID); bid != "" {
				bundleID = bid
			}
			if pkg := strings.TrimSpace(listings.Manifest.GooglePlay.PackageName); pkg != "" {
				playPkg = pkg
			}
		}
	}
	return appID, bundleID, playPkg, nil
}

// --- App Store Connect reports ---

func runAppStoreReports(ctx context.Context, o publishReportsOptions, report, dir string) (reportOutputResult, error) {
	switch report {
	case "sales":
		if o.list {
			return reportOutputResult{}, errors.New("publish reports: -list is not supported for App Store sales reports")
		}
		return runAppStoreSalesReport(ctx, o)
	case "finance", "earnings":
		if o.list {
			return reportOutputResult{}, errors.New("publish reports: -list is not supported for App Store finance reports")
		}
		return runAppStoreFinanceReport(ctx, o)
	case "analytics":
		return runAppStoreAnalyticsReports(ctx, o, dir)
	default:
		return reportOutputResult{}, fmt.Errorf("publish reports: unknown App Store report %q; use sales, finance or analytics", report)
	}
}

func resolveAppStoreVendor(flagValue string) (string, error) {
	if v := strings.TrimSpace(flagValue); v != "" {
		return v, nil
	}
	if v := strings.TrimSpace(os.Getenv(appStoreVendorEnvVar)); v != "" {
		return v, nil
	}
	if v := strings.TrimSpace(os.Getenv(ascVendorEnvVar)); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("App Store Connect vendor number missing: pass -vendor or set %s (find it in App Store Connect -> Payments and Financial Reports, next to your legal entity name)", appStoreVendorEnvVar)
}

func appStoreReportsClient(c *appStoreClient) (*appStoreClient, error) {
	if c != nil {
		return c, nil
	}
	client, err := newAppStoreClientFromEnv()
	if err != nil {
		return nil, err
	}
	client.httpClient = &http.Client{Timeout: 2 * time.Minute}
	return client, nil
}

func runAppStoreSalesReport(ctx context.Context, o publishReportsOptions) (reportOutputResult, error) {
	if o.region != "" || o.app != "" || o.accessType != "" || o.category != "" || o.name != "" {
		return reportOutputResult{}, errors.New("publish reports: -region, -app, -access-type, -category and -name do not apply to App Store sales reports")
	}
	vendor, err := resolveAppStoreVendor(o.vendor)
	if err != nil {
		return reportOutputResult{}, err
	}
	reportType, err := normalizeAppStoreSalesType(o.reportType)
	if err != nil {
		return reportOutputResult{}, err
	}
	subtypeFlag := o.subtype
	if strings.TrimSpace(subtypeFlag) == "" && reportType == "SUBSCRIBER" {
		subtypeFlag = "DETAILED"
	}
	subType, err := normalizeAppStoreSalesSubType(subtypeFlag)
	if err != nil {
		return reportOutputResult{}, err
	}
	frequency, err := normalizeAppStoreSalesFrequency(o.frequency)
	if err != nil {
		return reportOutputResult{}, err
	}
	reportDate, err := normalizeAppStoreSalesDate(o.date, frequency)
	if err != nil {
		return reportOutputResult{}, err
	}
	version, err := normalizeAppStoreSalesVersion(o.version, reportType, subType, frequency)
	if err != nil {
		return reportOutputResult{}, err
	}
	client, err := appStoreReportsClient(o.appStoreClient)
	if err != nil {
		return reportOutputResult{}, err
	}

	query := url.Values{
		"filter[vendorNumber]":  {vendor},
		"filter[reportType]":    {reportType},
		"filter[reportSubType]": {subType},
		"filter[frequency]":     {frequency},
		"filter[version]":       {version},
	}
	if reportDate != "" {
		query.Set("filter[reportDate]", reportDate)
	}
	path := "/v1/salesReports?" + query.Encode()
	raw, err := client.downloadGzipReport(ctx, path)
	if err != nil {
		return reportOutputResult{}, formatAppStoreReportError("sales", err, vendor, reportDate)
	}
	decompressed, err := gunzipIfNeeded(raw, maxReportDownloadBytes)
	if err != nil {
		return reportOutputResult{}, fmt.Errorf("decompress App Store sales report: %w", err)
	}
	nameDate := reportDate
	if nameDate == "" {
		nameDate = "latest"
	}
	files, err := writeReportFiles(o.output, o.stdout, []downloadedReportFile{{
		defaultName: fmt.Sprintf("sales_report_%s_%s.tsv", nameDate, reportType),
		source:      path,
		data:        decompressed,
	}})
	if err != nil {
		return reportOutputResult{}, err
	}
	return reportOutputResult{
		Store:  storeTargetAppStore,
		Report: "sales",
		Date:   reportDate,
		Files:  files,
	}, nil
}

func runAppStoreFinanceReport(ctx context.Context, o publishReportsOptions) (reportOutputResult, error) {
	if o.subtype != "" || o.frequency != "" || o.version != "" || o.app != "" || o.accessType != "" || o.category != "" || o.name != "" {
		return reportOutputResult{}, errors.New("publish reports: -subtype, -frequency, -version, -app, -access-type, -category and -name do not apply to App Store finance reports")
	}
	vendor, err := resolveAppStoreVendor(o.vendor)
	if err != nil {
		return reportOutputResult{}, err
	}
	reportType, err := normalizeAppStoreFinanceType(o.reportType)
	if err != nil {
		return reportOutputResult{}, err
	}
	region, err := normalizeAppStoreFinanceRegion(reportType, o.region)
	if err != nil {
		return reportOutputResult{}, err
	}
	reportDate, err := normalizeAppStoreFinanceDate(o.date)
	if err != nil {
		return reportOutputResult{}, err
	}
	client, err := appStoreReportsClient(o.appStoreClient)
	if err != nil {
		return reportOutputResult{}, err
	}

	query := url.Values{
		"filter[vendorNumber]": {vendor},
		"filter[reportType]":   {reportType},
		"filter[regionCode]":   {region},
		"filter[reportDate]":   {reportDate},
	}
	path := "/v1/financeReports?" + query.Encode()
	raw, err := client.downloadGzipReport(ctx, path)
	if err != nil {
		return reportOutputResult{}, formatAppStoreReportError("finance", err, vendor, reportDate)
	}
	decompressed, err := gunzipIfNeeded(raw, maxReportDownloadBytes)
	if err != nil {
		return reportOutputResult{}, fmt.Errorf("decompress App Store finance report: %w", err)
	}
	files, err := writeReportFiles(o.output, o.stdout, []downloadedReportFile{{
		defaultName: fmt.Sprintf("finance_report_%s_%s_%s.tsv", reportDate, reportType, region),
		source:      path,
		data:        decompressed,
	}})
	if err != nil {
		return reportOutputResult{}, err
	}
	return reportOutputResult{
		Store:  storeTargetAppStore,
		Report: "finance",
		Date:   reportDate,
		Files:  files,
	}, nil
}

func runAppStoreAnalyticsReports(ctx context.Context, o publishReportsOptions, dir string) (reportOutputResult, error) {
	if o.vendor != "" || o.reportType != "" || o.subtype != "" || o.version != "" || o.region != "" {
		return reportOutputResult{}, errors.New("publish reports: -vendor, -type, -subtype, -version and -region do not apply to App Store analytics reports")
	}
	accessType, err := normalizeAppStoreAnalyticsAccessType(o.accessType)
	if err != nil {
		return reportOutputResult{}, err
	}
	granularity, err := normalizeAppStoreAnalyticsGranularity(o.frequency)
	if err != nil {
		return reportOutputResult{}, err
	}
	processingDate := strings.TrimSpace(o.date)
	if processingDate != "" {
		parsed, parseErr := time.Parse("2006-01-02", processingDate)
		if parseErr != nil {
			return reportOutputResult{}, errors.New("publish reports: -date for App Store analytics must be YYYY-MM-DD")
		}
		processingDate = parsed.Format("2006-01-02")
	}

	appRef := cmp.Or(strings.TrimSpace(o.app), strings.TrimSpace(os.Getenv(appStoreAppIDEnvVar)))
	if appRef == "" {
		cfgAppID, cfgBundleID, _, cfgErr := resolveReportProjectContext(dir, o.listings)
		if cfgErr != nil {
			return reportOutputResult{}, cfgErr
		}
		if cfgAppID != "" {
			appRef = cfgAppID
		} else {
			appRef = cfgBundleID
		}
	}
	if appRef == "" {
		return reportOutputResult{}, fmt.Errorf("App Store app ID or bundle ID missing: pass -app, set %s, or run from an app directory with nsgo.yaml", appStoreAppIDEnvVar)
	}

	client, err := appStoreReportsClient(o.appStoreClient)
	if err != nil {
		return reportOutputResult{}, err
	}

	appID, err := client.resolveReportsAppID(ctx, appRef)
	if err != nil {
		return reportOutputResult{}, formatAppStoreReportError("analytics", err, "", processingDate)
	}

	var requestID string
	var created bool
	if o.list {
		requests, listErr := client.listAnalyticsReportRequests(ctx, appID)
		if listErr != nil {
			return reportOutputResult{}, formatAppStoreReportError("analytics", listErr, "", processingDate)
		}
		var ok bool
		requestID, ok = findActiveAnalyticsRequest(requests, accessType)
		if !ok {
			return reportOutputResult{
				Store:     storeTargetAppStore,
				Report:    "analytics",
				Date:      processingDate,
				Available: []reportListItem{},
			}, nil
		}
	} else {
		requestID, created, err = client.ensureAnalyticsReportRequest(ctx, appID, accessType)
		if err != nil {
			return reportOutputResult{}, formatAppStoreReportError("analytics", err, "", processingDate)
		}
	}

	reports, err := client.listAnalyticsReports(ctx, requestID, o.category, o.name)
	if err != nil {
		return reportOutputResult{}, formatAppStoreReportError("analytics", err, "", processingDate)
	}
	if len(reports) == 0 {
		return reportOutputResult{
			Store:          storeTargetAppStore,
			Report:         "analytics",
			Date:           processingDate,
			RequestID:      requestID,
			RequestCreated: created,
			Pending:        true,
		}, nil
	}

	type reportWithInstances struct {
		report    ascAnalyticsReport
		instances []ascAnalyticsReportInstance
	}
	var all []reportWithInstances
	var available []reportListItem
	for _, r := range reports {
		instances, listErr := client.listAnalyticsReportInstances(ctx, r.ID, granularity, processingDate)
		if listErr != nil {
			return reportOutputResult{}, formatAppStoreReportError("analytics", listErr, "", processingDate)
		}
		if len(instances) == 0 {
			continue
		}
		slices.SortFunc(instances, func(a, b ascAnalyticsReportInstance) int {
			return cmp.Or(cmp.Compare(a.ProcessingDate, b.ProcessingDate), cmp.Compare(a.ID, b.ID))
		})
		all = append(all, reportWithInstances{report: r, instances: instances})
		for _, inst := range instances {
			available = append(available, reportListItem{
				Name:        r.Name,
				Category:    r.Category,
				Granularity: inst.Granularity,
				Date:        inst.ProcessingDate,
				ID:          inst.ID,
			})
		}
	}

	if o.list {
		return reportOutputResult{
			Store:          storeTargetAppStore,
			Report:         "analytics",
			Date:           processingDate,
			RequestID:      requestID,
			RequestCreated: created,
			Available:      available,
		}, nil
	}

	if len(all) == 0 {
		if processingDate != "" && !created {
			return reportOutputResult{}, fmt.Errorf("App Store Connect: no analytics report instances found for %s (request %s); run with -list to see available dates", processingDate, requestID)
		}
		return reportOutputResult{
			Store:          storeTargetAppStore,
			Report:         "analytics",
			Date:           processingDate,
			RequestID:      requestID,
			RequestCreated: created,
			Pending:        true,
		}, nil
	}

	var toWrite []downloadedReportFile
	for _, group := range all {
		selected := group.instances
		if processingDate == "" {
			// Without an explicit -date, take the most recent instance per report.
			selected = selected[len(selected)-1:]
		}
		for _, inst := range selected {
			segments, segErr := client.listAnalyticsReportSegments(ctx, inst.ID)
			if segErr != nil {
				return reportOutputResult{}, formatAppStoreReportError("analytics", segErr, "", processingDate)
			}
			if err := validateAnalyticsSegments(segments); err != nil {
				return reportOutputResult{}, fmt.Errorf("App Store analytics instance %s: %w", inst.ID, err)
			}
			for i, seg := range segments {
				raw, dlErr := client.downloadAnalyticsSegment(ctx, seg)
				if dlErr != nil {
					return reportOutputResult{}, fmt.Errorf("App Store analytics segment %s: %w", seg.ID, dlErr)
				}
				decompressed, decErr := gunzipIfNeeded(raw, maxReportDownloadBytes)
				if decErr != nil {
					return reportOutputResult{}, fmt.Errorf("decompress App Store analytics segment %s: %w", seg.ID, decErr)
				}
				toWrite = append(toWrite, downloadedReportFile{
					defaultName: analyticsSegmentFilename(group.report.Name, inst, i, len(segments)),
					source:      fmt.Sprintf("%s/%s/%s", group.report.ID, inst.ID, seg.ID),
					data:        decompressed,
				})
			}
		}
	}

	if len(toWrite) == 0 {
		return reportOutputResult{
			Store:          storeTargetAppStore,
			Report:         "analytics",
			Date:           processingDate,
			RequestID:      requestID,
			RequestCreated: created,
			Pending:        true,
		}, nil
	}

	files, err := writeReportFiles(o.output, o.stdout, toWrite)
	if err != nil {
		return reportOutputResult{}, err
	}
	return reportOutputResult{
		Store:          storeTargetAppStore,
		Report:         "analytics",
		Date:           processingDate,
		RequestID:      requestID,
		RequestCreated: created,
		Files:          files,
	}, nil
}

func (c *appStoreClient) resolveReportsAppID(ctx context.Context, appOrBundle string) (string, error) {
	if isAllDigits(appOrBundle) {
		return appOrBundle, nil
	}
	var resp ascListResponse
	q := url.Values{
		"filter[bundleId]": {appOrBundle},
		"fields[apps]":     {"bundleId"},
		"limit":            {"2"},
	}
	if err := c.doJSON(ctx, http.MethodGet, "/v1/apps?"+q.Encode(), nil, &resp); err != nil {
		return "", err
	}
	for _, app := range resp.Data {
		if bid, _ := app.Attributes["bundleId"].(string); bid == appOrBundle && app.ID != "" {
			return app.ID, nil
		}
	}
	return "", fmt.Errorf("App Store Connect: no app found for bundle ID %q visible to the API key", appOrBundle)
}

func (c *appStoreClient) downloadGzipReport(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base()+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/a-gzip")
	if c.tokenFunc != nil {
		token, err := c.tokenFunc(ctx)
		if err != nil {
			return nil, fmt.Errorf("App Store Connect auth: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("App Store Connect GET %s: %w", path, err)
	}
	defer resp.Body.Close()
	raw, err := readBounded(resp.Body, maxReportDownloadBytes)
	if err != nil {
		return nil, fmt.Errorf("App Store Connect GET %s: %w", path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, parseAppStoreError(http.MethodGet, path, resp.StatusCode, raw)
	}
	return raw, nil
}

type ascAnalyticsReportRequest struct {
	ID                     string
	AccessType             string
	StoppedDueToInactivity bool
}

type ascAnalyticsReport struct {
	ID       string
	Name     string
	Category string
}

type ascAnalyticsReportInstance struct {
	ID             string
	ProcessingDate string
	Granularity    string
}

type ascAnalyticsReportSegment struct {
	ID          string
	URL         string
	Checksum    string
	SizeInBytes int64
}

type ascPagedListResponse struct {
	Data  []ascResource `json:"data"`
	Links struct {
		Next string `json:"next"`
	} `json:"links"`
}

func (c *appStoreClient) doPagedList(ctx context.Context, initialPath string) ([]ascResource, error) {
	var all []ascResource
	next := initialPath
	for pages := 0; next != "" && pages < 50; pages++ {
		var page ascPagedListResponse
		if err := c.doJSON(ctx, http.MethodGet, next, nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Data...)
		next = ""
		if page.Links.Next != "" {
			relPath, err := relativeAPINextPath(c.base(), page.Links.Next)
			if err != nil {
				return nil, err
			}
			next = relPath
		}
	}
	return all, nil
}

func relativeAPINextPath(baseURL, nextURL string) (string, error) {
	base, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil {
		return "", err
	}
	parsed, err := url.Parse(strings.TrimSpace(nextURL))
	if err != nil {
		return "", fmt.Errorf("invalid pagination URL %q: %w", nextURL, err)
	}
	if parsed.IsAbs() {
		if !strings.EqualFold(parsed.Scheme, base.Scheme) || !strings.EqualFold(parsed.Host, base.Host) {
			return "", fmt.Errorf("pagination URL %q does not match API host %q", nextURL, base.Host)
		}
	}
	out := parsed.EscapedPath()
	if parsed.RawQuery != "" {
		out += "?" + parsed.RawQuery
	}
	return out, nil
}

func (c *appStoreClient) listAnalyticsReportRequests(ctx context.Context, appID string) ([]ascAnalyticsReportRequest, error) {
	path := fmt.Sprintf("/v1/apps/%s/analyticsReportRequests?limit=200", url.PathEscape(appID))
	items, err := c.doPagedList(ctx, path)
	if err != nil {
		return nil, err
	}
	out := make([]ascAnalyticsReportRequest, 0, len(items))
	for _, item := range items {
		at, _ := item.Attributes["accessType"].(string)
		stopped, _ := item.Attributes["stoppedDueToInactivity"].(bool)
		out = append(out, ascAnalyticsReportRequest{
			ID:                     item.ID,
			AccessType:             at,
			StoppedDueToInactivity: stopped,
		})
	}
	return out, nil
}

func findActiveAnalyticsRequest(requests []ascAnalyticsReportRequest, accessType string) (string, bool) {
	for _, r := range requests {
		if r.ID != "" && r.AccessType == accessType && !r.StoppedDueToInactivity {
			return r.ID, true
		}
	}
	return "", false
}

// ensureAnalyticsReportRequest reuses an active analytics report request for appID and
// accessType, or creates one once when missing (re-checking on HTTP 409 Conflict).
func (c *appStoreClient) ensureAnalyticsReportRequest(ctx context.Context, appID, accessType string) (requestID string, created bool, err error) {
	requests, err := c.listAnalyticsReportRequests(ctx, appID)
	if err != nil {
		return "", false, err
	}
	if id, ok := findActiveAnalyticsRequest(requests, accessType); ok {
		return id, false, nil
	}

	payload := map[string]any{
		"data": map[string]any{
			"type": "analyticsReportRequests",
			"attributes": map[string]any{
				"accessType": accessType,
			},
			"relationships": map[string]any{
				"app": map[string]any{
					"data": map[string]any{
						"type": "apps",
						"id":   appID,
					},
				},
			},
		},
	}
	var resp ascSingleResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/analyticsReportRequests", payload, &resp); err != nil {
		if apiErr, ok := errors.AsType[*appStoreError](err); ok && apiErr.StatusCode == http.StatusConflict {
			requests, listErr := c.listAnalyticsReportRequests(ctx, appID)
			if listErr != nil {
				return "", false, listErr
			}
			if id, ok := findActiveAnalyticsRequest(requests, accessType); ok {
				return id, false, nil
			}
		}
		return "", false, err
	}
	if resp.Data.ID == "" {
		return "", false, errors.New("App Store Connect returned an analytics report request without an ID")
	}
	return resp.Data.ID, true, nil
}

func (c *appStoreClient) listAnalyticsReports(ctx context.Context, requestID, category, name string) ([]ascAnalyticsReport, error) {
	q := url.Values{"limit": {"200"}}
	if v := strings.ToUpper(strings.TrimSpace(category)); v != "" {
		q.Set("filter[category]", v)
	}
	if v := strings.TrimSpace(name); v != "" {
		q.Set("filter[name]", v)
	}
	path := fmt.Sprintf("/v1/analyticsReportRequests/%s/reports?%s", url.PathEscape(requestID), q.Encode())
	items, err := c.doPagedList(ctx, path)
	if err != nil {
		return nil, err
	}
	out := make([]ascAnalyticsReport, 0, len(items))
	for _, item := range items {
		rName, _ := item.Attributes["name"].(string)
		rCat, _ := item.Attributes["category"].(string)
		out = append(out, ascAnalyticsReport{ID: item.ID, Name: rName, Category: rCat})
	}
	return out, nil
}

func (c *appStoreClient) listAnalyticsReportInstances(ctx context.Context, reportID, granularity, processingDate string) ([]ascAnalyticsReportInstance, error) {
	q := url.Values{"limit": {"200"}}
	if granularity != "" {
		q.Set("filter[granularity]", granularity)
	}
	if processingDate != "" {
		q.Set("filter[processingDate]", processingDate)
	}
	path := fmt.Sprintf("/v1/analyticsReports/%s/instances?%s", url.PathEscape(reportID), q.Encode())
	items, err := c.doPagedList(ctx, path)
	if err != nil {
		return nil, err
	}
	out := make([]ascAnalyticsReportInstance, 0, len(items))
	for _, item := range items {
		pd, _ := item.Attributes["processingDate"].(string)
		g, _ := item.Attributes["granularity"].(string)
		out = append(out, ascAnalyticsReportInstance{
			ID:             item.ID,
			ProcessingDate: pd,
			Granularity:    g,
		})
	}
	return out, nil
}

func (c *appStoreClient) listAnalyticsReportSegments(ctx context.Context, instanceID string) ([]ascAnalyticsReportSegment, error) {
	path := fmt.Sprintf("/v1/analyticsReportInstances/%s/segments?limit=200", url.PathEscape(instanceID))
	items, err := c.doPagedList(ctx, path)
	if err != nil {
		return nil, err
	}
	out := make([]ascAnalyticsReportSegment, 0, len(items))
	for _, item := range items {
		u, _ := item.Attributes["url"].(string)
		chk, _ := item.Attributes["checksum"].(string)
		var sz int64
		if f, ok := item.Attributes["sizeInBytes"].(float64); ok {
			sz = int64(f)
		}
		out = append(out, ascAnalyticsReportSegment{
			ID:          item.ID,
			URL:         strings.TrimSpace(u),
			Checksum:    strings.TrimSpace(chk),
			SizeInBytes: sz,
		})
	}
	return out, nil
}

func validateAnalyticsSegments(segments []ascAnalyticsReportSegment) error {
	seen := make(map[string]bool, len(segments))
	for _, seg := range segments {
		if strings.TrimSpace(seg.ID) == "" {
			return errors.New("segment ID is empty")
		}
		if seen[seg.ID] {
			return fmt.Errorf("segment %q is listed more than once", seg.ID)
		}
		seen[seg.ID] = true
		if seg.URL == "" {
			return fmt.Errorf("segment %q has no download URL yet", seg.ID)
		}
		if err := validatePresignedDownloadURL(seg.URL); err != nil {
			return fmt.Errorf("segment %q: %w", seg.ID, err)
		}
		if seg.SizeInBytes < 0 {
			return fmt.Errorf("segment %q has an invalid size %d", seg.ID, seg.SizeInBytes)
		}
		if seg.Checksum != "" {
			decoded, err := hex.DecodeString(seg.Checksum)
			if err != nil || len(decoded) != md5.Size {
				return fmt.Errorf("segment %q has an invalid MD5 checksum", seg.ID)
			}
		}
	}
	return nil
}

func validatePresignedDownloadURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid download URL %q", rawURL)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		if host == "localhost" {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
		return fmt.Errorf("refusing non-HTTPS download URL %q", rawURL)
	default:
		return fmt.Errorf("unsupported download URL scheme %q", u.Scheme)
	}
}

// downloadAnalyticsSegment downloads a presigned analytics segment without sending
// App Store Connect Authorization headers, verifying declared size and MD5 checksum.
func (c *appStoreClient) downloadAnalyticsSegment(ctx context.Context, seg ascAnalyticsReportSegment) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, seg.URL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/a-gzip")
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := readBounded(resp.Body, maxReportDownloadBytes)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d downloading segment", resp.StatusCode)
	}
	if seg.SizeInBytes > 0 && int64(len(raw)) != seg.SizeInBytes {
		return nil, fmt.Errorf("size mismatch: downloaded %d bytes, expected %d", len(raw), seg.SizeInBytes)
	}
	if seg.Checksum != "" {
		sum := md5.Sum(raw)
		if !strings.EqualFold(hex.EncodeToString(sum[:]), seg.Checksum) {
			return nil, errors.New("MD5 checksum mismatch")
		}
	}
	return raw, nil
}

func formatAppStoreReportError(kind string, err error, vendor, date string) error {
	apiErr, ok := errors.AsType[*appStoreError](err)
	if !ok {
		return err
	}
	switch apiErr.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		switch kind {
		case "sales":
			return fmt.Errorf("%w\nGrant the API key the Sales, Finance, Admin or Account Holder role in App Store Connect -> Users and Access -> Integrations -> App Store Connect API, and verify -vendor (%s)", err, vendor)
		case "finance":
			return fmt.Errorf("%w\nGrant the API key the Finance, Admin or Account Holder role in App Store Connect -> Users and Access -> Integrations -> App Store Connect API, and verify -vendor (%s)", err, vendor)
		default:
			return fmt.Errorf("%w\nGrant the API key the Admin, App Manager, Developer, Marketing or Sales role in App Store Connect -> Users and Access -> Integrations -> App Store Connect API", err)
		}
	case http.StatusNotFound:
		switch kind {
		case "sales":
			return fmt.Errorf("%w\nNo sales report was available for vendor %s (date %q): Apple publishes daily reports the next day and returns 404 when a period has no sales", err, vendor, date)
		case "finance":
			return fmt.Errorf("%w\nApple publishes financial reports after the fiscal month closes (by the first Friday of the next fiscal month) and only for regions with purchases or refunds; check -date, -vendor and -region (try -region ZZ for FINANCIAL)", err)
		}
	}
	return err
}

func normalizeAppStoreSalesType(value string) (string, error) {
	v := strings.ToUpper(strings.TrimSpace(value))
	if v == "" {
		return "SALES", nil
	}
	switch v {
	case "SALES", "PRE_ORDER", "NEWSSTAND", "SUBSCRIPTION", "SUBSCRIPTION_EVENT",
		"SUBSCRIBER", "SUBSCRIPTION_OFFER_CODE_REDEMPTION", "INSTALLS",
		"FIRST_ANNUAL", "WIN_BACK_ELIGIBILITY":
		return v, nil
	default:
		return "", fmt.Errorf("publish reports: unknown App Store sales -type %q; use SALES, PRE_ORDER, NEWSSTAND, SUBSCRIPTION, SUBSCRIPTION_EVENT, SUBSCRIBER, SUBSCRIPTION_OFFER_CODE_REDEMPTION, INSTALLS, FIRST_ANNUAL or WIN_BACK_ELIGIBILITY", value)
	}
}

func normalizeAppStoreSalesSubType(value string) (string, error) {
	v := strings.ToUpper(strings.TrimSpace(value))
	if v == "" {
		return "SUMMARY", nil
	}
	switch v {
	case "SUMMARY", "DETAILED", "SUMMARY_INSTALL_TYPE", "SUMMARY_TERRITORY", "SUMMARY_CHANNEL":
		return v, nil
	default:
		return "", fmt.Errorf("publish reports: unknown App Store sales -subtype %q; use SUMMARY, DETAILED, SUMMARY_INSTALL_TYPE, SUMMARY_TERRITORY or SUMMARY_CHANNEL", value)
	}
}

func normalizeAppStoreSalesFrequency(value string) (string, error) {
	v := strings.ToUpper(strings.TrimSpace(value))
	if v == "" {
		return "DAILY", nil
	}
	switch v {
	case "DAILY", "WEEKLY", "MONTHLY", "YEARLY":
		return v, nil
	default:
		return "", fmt.Errorf("publish reports: unknown App Store sales -frequency %q; use DAILY, WEEKLY, MONTHLY or YEARLY", value)
	}
}

func normalizeAppStoreSalesDate(value, frequency string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		if frequency == "DAILY" {
			return "", nil
		}
		return "", fmt.Errorf("publish reports: -date is required for %s App Store sales reports", frequency)
	}
	switch frequency {
	case "DAILY":
		parsed, err := time.Parse("2006-01-02", trimmed)
		if err != nil {
			return "", errors.New("publish reports: -date must be YYYY-MM-DD for DAILY sales reports")
		}
		return parsed.Format("2006-01-02"), nil
	case "WEEKLY":
		parsed, err := time.Parse("2006-01-02", trimmed)
		if err != nil {
			return "", errors.New("publish reports: -date must be YYYY-MM-DD (Sunday end date or Monday start date) for WEEKLY sales reports")
		}
		switch parsed.Weekday() {
		case time.Sunday:
			return parsed.Format("2006-01-02"), nil
		case time.Monday:
			return parsed.AddDate(0, 0, 6).Format("2006-01-02"), nil
		default:
			return "", errors.New("publish reports: -date for WEEKLY sales reports must be the week's Sunday end date (or Monday start date)")
		}
	case "MONTHLY":
		if parsed, err := time.Parse("2006-01", trimmed); err == nil {
			return parsed.Format("2006-01"), nil
		}
		if parsed, err := time.Parse("2006-01-02", trimmed); err == nil {
			return parsed.Format("2006-01"), nil
		}
		return "", errors.New("publish reports: -date must be YYYY-MM or YYYY-MM-DD for MONTHLY sales reports")
	case "YEARLY":
		if parsed, err := time.Parse("2006", trimmed); err == nil {
			return parsed.Format("2006"), nil
		}
		if parsed, err := time.Parse("2006-01-02", trimmed); err == nil {
			return parsed.Format("2006"), nil
		}
		return "", errors.New("publish reports: -date must be YYYY or YYYY-MM-DD for YEARLY sales reports")
	default:
		return "", fmt.Errorf("publish reports: unsupported frequency %q", frequency)
	}
}

func allowedAppStoreSalesVersions(reportType, subType, frequency string) ([]string, error) {
	var versions []string
	switch {
	case reportType == "FIRST_ANNUAL" && subType == "DETAILED" && frequency == "DAILY":
		versions = []string{"1_0"}
	case reportType == "FIRST_ANNUAL" && subType == "SUMMARY" && frequency == "YEARLY":
		versions = []string{"1_0"}
	case reportType == "INSTALLS" && frequency == "YEARLY" &&
		(subType == "SUMMARY_CHANNEL" || subType == "SUMMARY_INSTALL_TYPE" || subType == "SUMMARY_TERRITORY" || subType == "DETAILED"):
		versions = []string{"1_0", "1_1"}
	case reportType == "INSTALLS" && frequency == "MONTHLY" &&
		(subType == "SUMMARY" || subType == "DETAILED"):
		versions = []string{"1_2"}
	case reportType == "NEWSSTAND" && subType == "DETAILED" &&
		(frequency == "DAILY" || frequency == "WEEKLY"):
		versions = []string{"1_0"}
	case reportType == "PRE_ORDER" && subType == "SUMMARY":
		versions = []string{"1_0"}
	case reportType == "SALES" && subType == "SUMMARY":
		versions = []string{"1_0"}
	case reportType == "SUBSCRIBER" && subType == "DETAILED" && frequency == "DAILY":
		versions = []string{"1_3"}
	case reportType == "SUBSCRIPTION" && subType == "SUMMARY" && frequency == "DAILY":
		versions = []string{"1_3", "1_4"}
	case reportType == "SUBSCRIPTION_EVENT" && subType == "SUMMARY" && frequency == "DAILY":
		versions = []string{"1_3"}
	case reportType == "SUBSCRIPTION_OFFER_CODE_REDEMPTION" && subType == "SUMMARY" && frequency == "DAILY":
		versions = []string{"1_0"}
	case reportType == "WIN_BACK_ELIGIBILITY" && subType == "SUMMARY" && frequency == "DAILY":
		versions = []string{"1_0"}
	}
	if len(versions) == 0 {
		return nil, fmt.Errorf("publish reports: unsupported App Store sales combination (-type %s -subtype %s -frequency %s)", reportType, subType, frequency)
	}
	return versions, nil
}

func normalizeAppStoreSalesVersion(value, reportType, subType, frequency string) (string, error) {
	allowed, err := allowedAppStoreSalesVersions(reportType, subType, frequency)
	if err != nil {
		return "", err
	}
	v := strings.TrimSpace(value)
	if v == "" {
		if reportType == "SUBSCRIPTION" {
			// Apple serves 1_4 in production even where older docs mention 1_3.
			return "1_4", nil
		}
		return allowed[0], nil
	}
	if slices.Contains(allowed, v) {
		return v, nil
	}
	if !salesReportVersionRe.MatchString(v) {
		return "", fmt.Errorf("publish reports: -version must use major_minor format (allowed for %s/%s/%s: %s)", reportType, subType, frequency, strings.Join(allowed, ", "))
	}
	return "", fmt.Errorf("publish reports: -version %s is not supported for %s/%s/%s (allowed: %s)", v, reportType, subType, frequency, strings.Join(allowed, ", "))
}

func normalizeAppStoreFinanceType(value string) (string, error) {
	v := strings.ToUpper(strings.TrimSpace(value))
	if v == "" {
		return "FINANCIAL", nil
	}
	switch v {
	case "FINANCIAL", "FINANCE_DETAIL":
		return v, nil
	default:
		return "", fmt.Errorf("publish reports: unknown App Store finance -type %q; use FINANCIAL or FINANCE_DETAIL", value)
	}
}

func normalizeAppStoreFinanceRegion(reportType, value string) (string, error) {
	v := strings.ToUpper(strings.TrimSpace(value))
	if v == "" {
		if reportType == "FINANCE_DETAIL" {
			return "Z1", nil
		}
		return "ZZ", nil
	}
	if reportType == "FINANCE_DETAIL" && v != "Z1" {
		return "", fmt.Errorf("publish reports: FINANCE_DETAIL requires -region Z1 (got %q)", value)
	}
	if len(v) != 2 {
		return "", fmt.Errorf("publish reports: invalid App Store finance -region %q; use a two-character code such as US, EU, ZZ or Z1", value)
	}
	return v, nil
}

func normalizeAppStoreFinanceDate(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", errors.New("publish reports: -date (YYYY-MM, Apple fiscal month) is required for App Store finance reports")
	}
	parsed, err := time.Parse("2006-01", trimmed)
	if err != nil {
		return "", fmt.Errorf("publish reports: invalid -date %q for App Store finance report; use YYYY-MM (e.g. 2026-02)", value)
	}
	return parsed.Format("2006-01"), nil
}

func normalizeAppStoreAnalyticsAccessType(value string) (string, error) {
	v := strings.ToUpper(strings.TrimSpace(value))
	if v == "" {
		return "ONGOING", nil
	}
	switch v {
	case "ONGOING", "ONE_TIME_SNAPSHOT":
		return v, nil
	default:
		return "", fmt.Errorf("publish reports: unknown -access-type %q; use ONGOING or ONE_TIME_SNAPSHOT", value)
	}
}

func normalizeAppStoreAnalyticsGranularity(value string) (string, error) {
	v := strings.ToUpper(strings.TrimSpace(value))
	if v == "" {
		return "", nil
	}
	switch v {
	case "DAILY", "WEEKLY", "MONTHLY":
		return v, nil
	default:
		return "", fmt.Errorf("publish reports: unknown analytics -frequency %q; use DAILY, WEEKLY or MONTHLY", value)
	}
}

func analyticsSegmentFilename(reportName string, inst ascAnalyticsReportInstance, index, total int) string {
	base := sanitizeFilenamePart(reportName)
	if base == "" {
		base = "report"
	}
	datePart := sanitizeFilenamePart(inst.ProcessingDate)
	if datePart == "" {
		datePart = sanitizeFilenamePart(inst.ID)
	}
	name := fmt.Sprintf("analytics_%s_%s", base, datePart)
	if g := sanitizeFilenamePart(strings.ToLower(inst.Granularity)); g != "" {
		name += "_" + g
	}
	if total > 1 {
		name += fmt.Sprintf("_part%d", index+1)
	}
	return name + ".csv"
}

// --- Google Play Cloud Storage reports ---

var (
	playFinancialReports = map[string]string{
		"earnings":        "earnings",
		"finance":         "earnings",
		"sales":           "sales",
		"estimated_sales": "estimated_sales",
		"play_balance":    "play_balance",
	}
	playStatsReports = map[string]bool{
		"installs":          true,
		"crashes":           true,
		"ratings":           true,
		"reviews":           true,
		"store_performance": true,
		"subscriptions":     true,
	}
	playStatsDimensions = map[string]bool{
		"overview":       true,
		"country":        true,
		"language":       true,
		"os_version":     true,
		"device":         true,
		"app_version":    true,
		"carrier":        true,
		"traffic_source": true,
	}
)

func runGooglePlayReports(ctx context.Context, o publishReportsOptions, report, dir string) (reportOutputResult, error) {
	canonical, isFinancial := playFinancialReports[report]
	isStats := playStatsReports[report]
	if !isFinancial && !isStats {
		return reportOutputResult{}, fmt.Errorf("publish reports: unknown Google Play report %q; use earnings, sales, estimated_sales, play_balance, installs, crashes, ratings, reviews, store_performance or subscriptions", report)
	}
	if isFinancial {
		report = canonical
	}

	bucket, err := resolvePlayReportsBucket(o.bucket, o.developerID)
	if err != nil {
		return reportOutputResult{}, err
	}

	var month, token string
	if strings.TrimSpace(o.date) != "" {
		month, token, err = parseReportMonth(o.date)
		if err != nil {
			return reportOutputResult{}, err
		}
	} else if !o.list {
		return reportOutputResult{}, errors.New("publish reports: -date (YYYY-MM) is required to download a Google Play report")
	}

	pkg := strings.TrimSpace(o.pkg)
	dimension := strings.ToLower(strings.TrimSpace(o.dimension))
	if isFinancial && dimension != "" {
		return reportOutputResult{}, errors.New("publish reports: -dimension applies only to Google Play statistics reports")
	}
	if isStats {
		if pkg == "" {
			_, _, cfgPkg, cfgErr := resolveReportProjectContext(dir, o.listings)
			if cfgErr != nil {
				return reportOutputResult{}, cfgErr
			}
			pkg = cfgPkg
		}
		if pkg == "" && !o.list {
			return reportOutputResult{}, errors.New("publish reports: Google Play statistics reports require -package (or google_play.package_name in store/listing.yaml, or id in nsgo.yaml)")
		}
		if dimension == "" {
			dimension = "overview"
		}
		if !playStatsDimensions[dimension] {
			return reportOutputResult{}, fmt.Errorf("publish reports: unknown -dimension %q; use overview, country, language, os_version, device, app_version, carrier or traffic_source", o.dimension)
		}
	}

	client, err := playReportsClient(ctx, o.playStorageClient)
	if err != nil {
		return reportOutputResult{}, err
	}

	if o.list {
		prefix := playReportPrefix(report, pkg)
		serverMonth := isStats && pkg != "" && token != ""
		if serverMonth {
			prefix += token
		}
		objects, err := listGCSObjects(ctx, client, bucket, prefix)
		if err != nil {
			return reportOutputResult{}, err
		}
		var available []reportListItem
		for _, obj := range objects {
			if token != "" && !serverMonth && !nameHasMonthToken(obj.Name, token) {
				continue
			}
			available = append(available, reportListItem{
				Name:    obj.Name,
				Size:    obj.Size,
				Updated: obj.Updated,
			})
		}
		return reportOutputResult{
			Store:     storeTargetPlay,
			Report:    report,
			Date:      month,
			Bucket:    bucket,
			Available: available,
		}, nil
	}

	if isFinancial {
		return downloadPlayFinancialReport(ctx, client, bucket, report, month, token, o.output, o.stdout)
	}
	return downloadPlayStatsReport(ctx, client, bucket, report, pkg, month, token, dimension, o.output, o.stdout)
}

func resolvePlayReportsBucket(bucketFlag, devIDFlag string) (string, error) {
	explicit := strings.TrimSpace(bucketFlag)
	if explicit == "" {
		explicit = strings.TrimSpace(os.Getenv(playReportsBucketEnvVar))
	}
	if explicit != "" {
		reduced := strings.TrimPrefix(explicit, "gs://")
		if slash := strings.IndexByte(reduced, '/'); slash >= 0 {
			reduced = reduced[:slash]
		}
		reduced = strings.TrimSpace(reduced)
		if !gcsBucketNameRe.MatchString(reduced) {
			return "", fmt.Errorf("publish reports: invalid Google Play reports bucket %q; copy the exact Cloud Storage URI from Google Play Console -> Download reports (e.g. pubsite_prod_rev_<id>)", explicit)
		}
		return reduced, nil
	}
	devID := strings.TrimSpace(devIDFlag)
	if devID == "" {
		devID = strings.TrimSpace(os.Getenv(playDeveloperIDEnvVar))
	}
	if devID != "" {
		candidate := "pubsite_prod_rev_" + devID
		if !gcsBucketNameRe.MatchString(candidate) {
			return "", fmt.Errorf("publish reports: invalid -developer-id %q", devID)
		}
		return candidate, nil
	}
	return "", fmt.Errorf("Google Play reports bucket missing: copy the Cloud Storage URI from Google Play Console -> Download reports (e.g. pubsite_prod_rev_<id>) and pass -bucket or set %s, or set -developer-id / %s", playReportsBucketEnvVar, playDeveloperIDEnvVar)
}

func parseReportMonth(raw string) (month, token string, err error) {
	trimmed := strings.TrimSpace(raw)
	parsed, err := time.Parse("2006-01", trimmed)
	if err != nil {
		return "", "", fmt.Errorf("publish reports: invalid -date %q; expected YYYY-MM (e.g. 2026-02)", raw)
	}
	return parsed.Format("2006-01"), parsed.Format("200601"), nil
}

func playReportPrefix(reportType, pkg string) string {
	switch reportType {
	case "earnings":
		return "earnings/"
	case "sales", "estimated_sales":
		return "sales/"
	case "play_balance":
		return "play_balance/"
	case "reviews":
		if pkg != "" {
			return "reviews/reviews_" + pkg + "_"
		}
		return "reviews/"
	case "subscriptions":
		if pkg != "" {
			return "financial-stats/subscriptions/subscriptions_" + pkg + "_"
		}
		return "financial-stats/subscriptions/"
	default:
		if pkg != "" {
			return fmt.Sprintf("stats/%s/%s_%s_", reportType, reportType, pkg)
		}
		return fmt.Sprintf("stats/%s/", reportType)
	}
}

// nameHasMonthToken checks for YYYYMM as a standalone 6-digit run so merchant/account IDs
// containing the same digits cannot false-match another month.
func nameHasMonthToken(name, token string) bool {
	for i := 0; i <= len(name)-len(token); i++ {
		if name[i:i+len(token)] != token {
			continue
		}
		if i > 0 && name[i-1] >= '0' && name[i-1] <= '9' {
			continue
		}
		end := i + len(token)
		if end < len(name) && name[end] >= '0' && name[end] <= '9' {
			continue
		}
		return true
	}
	return false
}

func extractAvailableMonths(objects []gcsObject) []string {
	seen := map[string]bool{}
	var months []string
	for _, obj := range objects {
		for _, loc := range sixDigitMonthRe.FindAllStringSubmatchIndex(obj.Name, -1) {
			start, end := loc[0], loc[1]
			if start > 0 && obj.Name[start-1] >= '0' && obj.Name[start-1] <= '9' {
				continue
			}
			if end < len(obj.Name) && obj.Name[end] >= '0' && obj.Name[end] <= '9' {
				continue
			}
			m := obj.Name[loc[2]:loc[3]] + "-" + obj.Name[loc[4]:loc[5]]
			if !seen[m] {
				seen[m] = true
				months = append(months, m)
			}
		}
	}
	slices.Sort(months)
	if len(months) > 6 {
		months = months[len(months)-6:]
	}
	return months
}

func playReportsClient(ctx context.Context, client *googlePlayClient) (*googlePlayClient, error) {
	if client != nil {
		return client, nil
	}
	return googlePlayClientFromEnvWithScope(ctx, defaultGoogleStorageBaseURL, googlePlayReportsScope, &http.Client{
		Timeout: 2 * time.Minute,
	})
}

type gcsObject struct {
	Name    string
	Size    int64
	Updated string
}

func listGCSObjects(ctx context.Context, c *googlePlayClient, bucket, prefix string) ([]gcsObject, error) {
	var all []gcsObject
	pageToken := ""
	for range 100 {
		q := url.Values{"prefix": {prefix}}
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		reqURL := fmt.Sprintf("%s/storage/v1/b/%s/o?%s", c.base(), url.PathEscape(bucket), q.Encode())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		if auth, err := c.authorizationHeader(ctx); err != nil {
			return nil, err
		} else if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := c.client().Do(req)
		if err != nil {
			return nil, fmt.Errorf("list Google Play reports bucket %q: %w", bucket, err)
		}
		raw, readErr := readBounded(resp.Body, 32<<20)
		resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("list Google Play reports bucket %q: %w", bucket, readErr)
		}
		if resp.StatusCode != http.StatusOK {
			return nil, formatPlayStorageError(c, bucket, "", resp.StatusCode, raw, true)
		}
		var page struct {
			Items []struct {
				Name    string `json:"name"`
				Size    string `json:"size"`
				Updated string `json:"updated"`
			} `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, fmt.Errorf("decode Google Cloud Storage listing for bucket %q: %w", bucket, err)
		}
		for _, item := range page.Items {
			if item.Name == "" {
				continue
			}
			sz, _ := strconv.ParseInt(item.Size, 10, 64)
			all = append(all, gcsObject{Name: item.Name, Size: sz, Updated: item.Updated})
		}
		if page.NextPageToken == "" {
			break
		}
		pageToken = page.NextPageToken
	}
	return all, nil
}

func downloadGCSObject(ctx context.Context, c *googlePlayClient, bucket, objectName string) ([]byte, error) {
	reqURL := fmt.Sprintf("%s/storage/v1/b/%s/o/%s?alt=media", c.base(), url.PathEscape(bucket), url.PathEscape(objectName))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	if auth, err := c.authorizationHeader(ctx); err != nil {
		return nil, err
	} else if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("download Google Play report %q: %w", objectName, err)
	}
	defer resp.Body.Close()
	if resp.ContentLength > maxReportDownloadBytes {
		return nil, fmt.Errorf("Google Play report %q exceeds the %d-byte limit", objectName, maxReportDownloadBytes)
	}
	raw, err := readBounded(resp.Body, maxReportDownloadBytes)
	if err != nil {
		return nil, fmt.Errorf("download Google Play report %q: %w", objectName, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, formatPlayStorageError(c, bucket, objectName, resp.StatusCode, raw, false)
	}
	return raw, nil
}

func formatPlayStorageError(c *googlePlayClient, bucket, objectName string, status int, raw []byte, listing bool) error {
	who := ""
	if c != nil {
		if id := c.credential.identity(); id != "" {
			who = " for " + id
		}
	}
	switch status {
	case http.StatusUnauthorized:
		return fmt.Errorf("Google Cloud Storage rejected authentication reading Play reports bucket %q%s (HTTP 401): check %s or your Application Default Credentials and system clock", bucket, who, googlePlayServiceAccountEnvVar)
	case http.StatusForbidden:
		return fmt.Errorf("access denied reading Google Play reports bucket %q%s (HTTP 403): grant the service account \"View app information and download bulk reports (read-only)\" in Google Play Console -> Users and permissions -> Account permissions (and wait a few minutes for propagation)", bucket, who)
	case http.StatusNotFound:
		if listing {
			return fmt.Errorf("Google Play reports bucket %q was not found (HTTP 404): copy the exact Cloud Storage URI from Google Play Console -> Download reports (e.g. pubsite_prod_rev_<id>) and pass it with -bucket or %s", bucket, playReportsBucketEnvVar)
		}
		return fmt.Errorf("Google Play report object %q was not found in bucket %q (HTTP 404)", objectName, bucket)
	default:
		body := strings.TrimSpace(string(raw))
		if body != "" {
			return fmt.Errorf("Google Cloud Storage returned HTTP %d for bucket %q: %s", status, bucket, body)
		}
		return fmt.Errorf("Google Cloud Storage returned HTTP %d for bucket %q", status, bucket)
	}
}

func downloadPlayFinancialReport(ctx context.Context, c *googlePlayClient, bucket, reportType, month, token, output string, stdout io.Writer) (reportOutputResult, error) {
	objects, err := listGCSObjects(ctx, c, bucket, playReportPrefix(reportType, ""))
	if err != nil {
		return reportOutputResult{}, err
	}
	var matches []gcsObject
	for _, obj := range objects {
		if nameHasMonthToken(obj.Name, token) {
			matches = append(matches, obj)
		}
	}
	if len(matches) == 0 {
		avail := extractAvailableMonths(objects)
		if len(avail) > 0 {
			return reportOutputResult{}, fmt.Errorf("no Google Play %q report found for %s in bucket %q (available months: %s; current-month reports publish after the month ends)", reportType, month, bucket, strings.Join(avail, ", "))
		}
		return reportOutputResult{}, fmt.Errorf("no Google Play %q report found for %s in bucket %q (current-month reports publish after the month ends)", reportType, month, bucket)
	}
	slices.SortFunc(matches, func(a, b gcsObject) int { return cmp.Compare(a.Name, b.Name) })
	chosen := matches[len(matches)-1]
	raw, err := downloadGCSObject(ctx, c, bucket, chosen.Name)
	if err != nil {
		return reportOutputResult{}, err
	}

	var toWrite []downloadedReportFile
	if isZipBytes(raw) {
		if strings.EqualFold(filepath.Ext(output), ".zip") {
			toWrite = []downloadedReportFile{{
				defaultName: safeReportBaseName(chosen.Name, reportType+"_"+month+".zip"),
				source:      chosen.Name,
				data:        raw,
			}}
		} else {
			entries, zipErr := extractPlayZipCSVs(raw, maxReportDownloadBytes)
			if zipErr != nil {
				return reportOutputResult{}, fmt.Errorf("read Google Play report archive %q: %w (pass -output report.zip to save the raw archive)", chosen.Name, zipErr)
			}
			for _, entry := range entries {
				toWrite = append(toWrite, downloadedReportFile{
					defaultName: safeReportBaseName(entry.name, reportType+"_"+month+".csv"),
					source:      chosen.Name + "#" + entry.name,
					data:        entry.data,
				})
			}
		}
	} else {
		decoded, decErr := decodePlayCSV(raw, maxReportDownloadBytes)
		if decErr != nil {
			return reportOutputResult{}, fmt.Errorf("decode Google Play report %q: %w", chosen.Name, decErr)
		}
		toWrite = []downloadedReportFile{{
			defaultName: strings.TrimSuffix(safeReportBaseName(chosen.Name, reportType+"_"+month+".csv"), ".gz"),
			source:      chosen.Name,
			data:        decoded,
		}}
	}

	files, err := writeReportFiles(output, stdout, toWrite)
	if err != nil {
		return reportOutputResult{}, err
	}
	return reportOutputResult{
		Store:  storeTargetPlay,
		Report: reportType,
		Date:   month,
		Bucket: bucket,
		Files:  files,
	}, nil
}

func downloadPlayStatsReport(ctx context.Context, c *googlePlayClient, bucket, reportType, pkg, month, token, dimension, output string, stdout io.Writer) (reportOutputResult, error) {
	prefix := playReportPrefix(reportType, pkg) + token
	objects, err := listGCSObjects(ctx, c, bucket, prefix)
	if err != nil {
		return reportOutputResult{}, err
	}
	var suffix string
	if reportType == "reviews" {
		suffix = token + ".csv"
	} else {
		suffix = token + "_" + dimension + ".csv"
	}
	var chosen *gcsObject
	for i := range objects {
		if strings.HasSuffix(objects[i].Name, suffix) {
			chosen = &objects[i]
			break
		}
	}
	if chosen == nil {
		if reportType != "reviews" {
			var dims []string
			seen := map[string]bool{}
			marker := token + "_"
			for _, obj := range objects {
				if _, after, ok := strings.CutLast(obj.Name, marker); ok {
					if d, ok := strings.CutSuffix(after, ".csv"); ok && d != "" && !seen[d] {
						seen[d] = true
						dims = append(dims, d)
					}
				}
			}
			slices.Sort(dims)
			if len(dims) > 0 {
				return reportOutputResult{}, fmt.Errorf("no Google Play %q report found for %s (%s, dimension %q) in bucket %q; available dimensions: %s", reportType, pkg, month, dimension, bucket, strings.Join(dims, ", "))
			}
		}
		return reportOutputResult{}, fmt.Errorf("no Google Play %q report found for %s (%s) in bucket %q; verify -package and check that the month has closed", reportType, pkg, month, bucket)
	}

	raw, err := downloadGCSObject(ctx, c, bucket, chosen.Name)
	if err != nil {
		return reportOutputResult{}, err
	}
	decoded, err := decodePlayCSV(raw, maxReportDownloadBytes)
	if err != nil {
		return reportOutputResult{}, fmt.Errorf("decode Google Play report %q: %w", chosen.Name, err)
	}
	files, err := writeReportFiles(output, stdout, []downloadedReportFile{{
		defaultName: strings.TrimSuffix(safeReportBaseName(chosen.Name, fmt.Sprintf("%s_%s_%s.csv", reportType, pkg, month)), ".gz"),
		source:      chosen.Name,
		data:        decoded,
	}})
	if err != nil {
		return reportOutputResult{}, err
	}
	return reportOutputResult{
		Store:  storeTargetPlay,
		Report: reportType,
		Date:   month,
		Bucket: bucket,
		Files:  files,
	}, nil
}

// --- Compression, encoding and file writing helpers ---

func isGzipBytes(b []byte) bool {
	return len(b) >= 2 && b[0] == 0x1f && b[1] == 0x8b
}

func isZipBytes(b []byte) bool {
	return len(b) >= 2 && b[0] == 0x50 && b[1] == 0x4b
}

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response exceeds %d-byte limit", limit)
	}
	return data, nil
}

func gunzipIfNeeded(raw []byte, limit int64) ([]byte, error) {
	if !isGzipBytes(raw) {
		return raw, nil
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	return readBounded(gz, limit)
}

// decodePlayCSV inflates gzip if present and decodes UTF-16LE/BE or UTF-8 BOM text to UTF-8.
func decodePlayCSV(raw []byte, limit int64) ([]byte, error) {
	inflated, err := gunzipIfNeeded(raw, limit)
	if err != nil {
		return nil, err
	}
	return decodeBOMText(inflated), nil
}

func decodeBOMText(b []byte) []byte {
	switch {
	case len(b) >= 2 && b[0] == 0xff && b[1] == 0xfe:
		return decodeUTF16(b[2:], binary.LittleEndian)
	case len(b) >= 2 && b[0] == 0xfe && b[1] == 0xff:
		return decodeUTF16(b[2:], binary.BigEndian)
	case len(b) >= 3 && b[0] == 0xef && b[1] == 0xbb && b[2] == 0xbf:
		return b[3:]
	default:
		return b
	}
}

func decodeUTF16(b []byte, order binary.ByteOrder) []byte {
	pairs := len(b) / 2
	u16 := make([]uint16, pairs)
	for i := range pairs {
		u16[i] = order.Uint16(b[i*2 : i*2+2])
	}
	runes := utf16.Decode(u16)
	var out bytes.Buffer
	out.Grow(len(runes))
	var buf [utf8.UTFMax]byte
	for _, r := range runes {
		n := utf8.EncodeRune(buf[:], r)
		out.Write(buf[:n])
	}
	return out.Bytes()
}

type extractedZipCSV struct {
	name string
	data []byte
}

func extractPlayZipCSVs(raw []byte, limit int64) ([]extractedZipCSV, error) {
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, err
	}
	var entries []extractedZipCSV
	var total int64
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if len(entries) >= maxPlayZipEntries {
			return nil, fmt.Errorf("archive contains more than %d files", maxPlayZipEntries)
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		content, readErr := readBounded(rc, limit)
		rc.Close()
		if readErr != nil {
			return nil, fmt.Errorf("entry %q: %w", f.Name, readErr)
		}
		decoded, decErr := decodePlayCSV(content, limit)
		if decErr != nil {
			return nil, fmt.Errorf("entry %q: %w", f.Name, decErr)
		}
		total += int64(len(decoded))
		if total > limit {
			return nil, fmt.Errorf("archive exceeds %d-byte total limit", limit)
		}
		entries = append(entries, extractedZipCSV{name: f.Name, data: decoded})
	}
	if len(entries) == 0 {
		return nil, errors.New("archive contains no report files")
	}
	return entries, nil
}

func writeReportFiles(output string, stdout io.Writer, items []downloadedReportFile) ([]reportFileResult, error) {
	if len(items) == 0 {
		return nil, nil
	}
	if output == "-" {
		if len(items) != 1 {
			return nil, fmt.Errorf("publish reports: report produced %d files; pass an output directory to -output instead of -", len(items))
		}
		n, err := stdout.Write(items[0].data)
		if err != nil {
			return nil, err
		}
		return []reportFileResult{{Path: "-", Bytes: int64(n), Source: items[0].source}}, nil
	}

	destDir := ""
	singleFilePath := ""
	if output == "" {
		destDir = "."
	} else {
		isDir := strings.HasSuffix(output, "/") || strings.HasSuffix(output, string(filepath.Separator))
		if !isDir {
			if info, err := os.Stat(output); err == nil && info.IsDir() {
				isDir = true
			}
		}
		if isDir {
			destDir = output
		} else if len(items) == 1 {
			singleFilePath = output
		} else if filepath.Ext(output) != "" {
			return nil, fmt.Errorf("publish reports: report produced %d files; pass an output directory to -output instead of %q", len(items), output)
		} else {
			destDir = output
		}
	}

	results := make([]reportFileResult, 0, len(items))
	used := make(map[string]int, len(items))
	for _, item := range items {
		var dst string
		if singleFilePath != "" {
			dst = singleFilePath
		} else {
			name := item.defaultName
			if count := used[name]; count > 0 {
				ext := filepath.Ext(name)
				stem := strings.TrimSuffix(name, ext)
				name = fmt.Sprintf("%s_%d%s", stem, count+1, ext)
			}
			used[item.defaultName]++
			dst = filepath.Join(destDir, name)
		}
		if err := writePrivateFileAtomic(dst, item.data); err != nil {
			return nil, err
		}
		results = append(results, reportFileResult{
			Path:   dst,
			Bytes:  int64(len(item.data)),
			Source: item.source,
		})
	}
	return results, nil
}

func writePrivateFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".nsgo-report-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func safeReportBaseName(objectOrEntry, fallback string) string {
	// Normalize both POSIX and Windows separators before taking Base.
	norm := strings.ReplaceAll(objectOrEntry, "\\", "/")
	base := norm
	if idx := strings.LastIndexByte(norm, '/'); idx >= 0 {
		base = norm[idx+1:]
	}
	base = strings.TrimSpace(base)
	if base == "" || base == "." || base == ".." {
		return fallback
	}
	var b strings.Builder
	b.Grow(len(base))
	for _, r := range base {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	cleaned := strings.Trim(b.String(), "._-")
	if cleaned == "" {
		return fallback
	}
	return cleaned
}

func sanitizeFilenamePart(s string) string {
	var b strings.Builder
	s = strings.TrimSpace(s)
	b.Grow(len(s))
	lastUnderscore := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
			lastUnderscore = false
		} else if !lastUnderscore {
			b.WriteByte('_')
			lastUnderscore = true
		}
	}
	return strings.Trim(b.String(), "_-")
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
