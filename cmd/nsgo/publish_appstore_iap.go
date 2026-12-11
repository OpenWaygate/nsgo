package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io/fs"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	defaultProductsFileName = "products.yaml"
	defaultBaseTerritory    = "USA"

	// App Store Connect character limits for in-app purchases and subscriptions.
	ascProductRefNameMax      = 64
	ascProductDisplayNameMax  = 30
	ascProductDescriptionMax  = 55
	ascProductReviewNoteMax   = 4000
	ascSubGroupRefNameMax     = 64
	ascSubGroupDisplayNameMax = 64
	ascSubGroupCustomAppMax   = 64
	ascOfferRefNameMax        = 64
	ascOfferCodeCustomMax     = 64
	ascProductIDMinLen        = 2
	ascProductIDMaxLen        = 100
)

// productsCatalogFile is store/products.yaml (shared catalog schema with #2630).
type productsCatalogFile struct {
	Version            int                       `yaml:"version"`
	DefaultLocale      string                    `yaml:"default_locale"`
	BaseTerritory      string                    `yaml:"base_territory"`
	AppStore           appStoreProductsConfig    `yaml:"app_store"`
	GooglePlay         *googlePlayProductsConfig `yaml:"google_play"`
	Products           []productSpec             `yaml:"products"`
	SubscriptionGroups []subscriptionGroupSpec   `yaml:"subscription_groups"`
	OneTimeProducts    yaml.Node                 `yaml:"one_time_products"`
	Subscriptions      yaml.Node                 `yaml:"subscriptions"`
}

type appStoreProductsConfig struct {
	BundleID         string `yaml:"bundle_id"`
	AppID            string `yaml:"app_id"`
	Platform         string `yaml:"platform"`
	Version          string `yaml:"version"`
	ReviewSubmission *bool  `yaml:"review_submission"`
}

// googlePlayProductsConfig holds Google Play catalog metadata so one products.yaml
// can describe both App Store and Google Play catalogs without unknown-field errors.
type googlePlayProductsConfig struct {
	PackageName     string `yaml:"package_name"`
	DefaultLanguage string `yaml:"default_language"`
	BaseRegion      string `yaml:"base_region"`
	RegionsVersion  string `yaml:"regions_version"`
}

type productSpec struct {
	ID               string                             `yaml:"id"`
	Type             string                             `yaml:"type"`
	ReferenceName    string                             `yaml:"reference_name"`
	FamilySharable   bool                               `yaml:"family_sharable"`
	ContentHosting   bool                               `yaml:"content_hosting"`
	ReviewNote       string                             `yaml:"review_note"`
	ReviewScreenshot string                             `yaml:"review_screenshot"`
	Price            *productPriceSpec                  `yaml:"price"`
	Availability     *productAvailabilitySpec           `yaml:"availability"`
	Localizations    map[string]productLocalizationSpec `yaml:"localizations"`
	OfferCodes       []iapOfferCodeSpec                 `yaml:"offer_codes"`
	GooglePlay       map[string]any                     `yaml:"google_play"`
}

type productPriceSpec struct {
	Territory  string            `yaml:"territory"`
	Amount     string            `yaml:"amount"`
	PricePoint string            `yaml:"price_point"`
	StartDate  string            `yaml:"start_date"`
	Preserved  *bool             `yaml:"preserved"`
	Overrides  map[string]string `yaml:"overrides"`
}

type productAvailabilitySpec struct {
	AvailableInNewTerritories *bool    `yaml:"available_in_new_territories"`
	Territories               []string `yaml:"territories"`
}

type productLocalizationSpec struct {
	Name        string `yaml:"name"`
	DisplayName string `yaml:"display_name"`
	Description string `yaml:"description"`
}

type iapOfferCodeSpec struct {
	Name                  string                    `yaml:"name"`
	CustomerEligibilities []string                  `yaml:"customer_eligibilities"`
	Active                *bool                     `yaml:"active"`
	Price                 string                    `yaml:"price"`
	Prices                map[string]string         `yaml:"prices"`
	CustomCodes           []offerCustomCodeSpec     `yaml:"custom_codes"`
	OneTimeUseCodes       []offerOneTimeUseCodeSpec `yaml:"one_time_use_codes"`
}

type offerCustomCodeSpec struct {
	Code           string `yaml:"code"`
	NumberOfCodes  int    `yaml:"number_of_codes"`
	ExpirationDate string `yaml:"expiration_date"`
}

type offerOneTimeUseCodeSpec struct {
	NumberOfCodes  int    `yaml:"number_of_codes"`
	ExpirationDate string `yaml:"expiration_date"`
}

type subscriptionGroupSpec struct {
	ReferenceName string                                       `yaml:"reference_name"`
	Localizations map[string]subscriptionGroupLocalizationSpec `yaml:"localizations"`
	Subscriptions []subscriptionSpec                           `yaml:"subscriptions"`
}

type subscriptionGroupLocalizationSpec struct {
	Name          string `yaml:"name"`
	CustomAppName string `yaml:"custom_app_name"`
}

type subscriptionSpec struct {
	ID                 string                             `yaml:"id"`
	ReferenceName      string                             `yaml:"reference_name"`
	Period             string                             `yaml:"period"`
	GroupLevel         int                                `yaml:"group_level"`
	FamilySharable     bool                               `yaml:"family_sharable"`
	ReviewNote         string                             `yaml:"review_note"`
	ReviewScreenshot   string                             `yaml:"review_screenshot"`
	Price              *productPriceSpec                  `yaml:"price"`
	Availability       *productAvailabilitySpec           `yaml:"availability"`
	Localizations      map[string]productLocalizationSpec `yaml:"localizations"`
	IntroductoryOffers []subscriptionIntroOfferSpec       `yaml:"introductory_offers"`
	PromotionalOffers  []subscriptionPromoOfferSpec       `yaml:"promotional_offers"`
	OfferCodes         []subscriptionOfferCodeSpec        `yaml:"offer_codes"`
	GooglePlay         map[string]any                     `yaml:"google_play"`
}

type subscriptionIntroOfferSpec struct {
	Mode            string `yaml:"mode"`
	Duration        string `yaml:"duration"`
	NumberOfPeriods int    `yaml:"number_of_periods"`
	Territory       string `yaml:"territory"`
	Price           string `yaml:"price"`
	PricePoint      string `yaml:"price_point"`
	StartDate       string `yaml:"start_date"`
	EndDate         string `yaml:"end_date"`
}

type subscriptionPromoOfferSpec struct {
	Name            string            `yaml:"name"`
	OfferCode       string            `yaml:"offer_code"`
	Mode            string            `yaml:"mode"`
	Duration        string            `yaml:"duration"`
	NumberOfPeriods int               `yaml:"number_of_periods"`
	Price           string            `yaml:"price"`
	Prices          map[string]string `yaml:"prices"`
}

type subscriptionOfferCodeSpec struct {
	Name                  string                    `yaml:"name"`
	CustomerEligibilities []string                  `yaml:"customer_eligibilities"`
	OfferEligibility      string                    `yaml:"offer_eligibility"`
	Duration              string                    `yaml:"duration"`
	OfferMode             string                    `yaml:"offer_mode"`
	NumberOfPeriods       int                       `yaml:"number_of_periods"`
	Active                *bool                     `yaml:"active"`
	Price                 string                    `yaml:"price"`
	Prices                map[string]string         `yaml:"prices"`
	CustomCodes           []offerCustomCodeSpec     `yaml:"custom_codes"`
	OneTimeUseCodes       []offerOneTimeUseCodeSpec `yaml:"one_time_use_codes"`
}

// localeProductsFile is an optional per-locale store/<locale>/products.yaml file
// placed beside store/<locale>/listing.yaml.
type localeProductsFile struct {
	Version            int                                          `yaml:"version"`
	Products           map[string]productLocalizationSpec           `yaml:"products"`
	SubscriptionGroups map[string]subscriptionGroupLocalizationSpec `yaml:"subscription_groups"`
}

// Resolved in-memory catalog ready for validation, sync, and StoreKit export.
type resolvedProductsCatalog struct {
	File               string
	StoreDir           string
	AppDir             string
	PrimaryLocale      string
	BaseTerritory      string
	BundleID           string
	AppID              string
	Platform           string
	Version            string
	ReviewSubmission   bool
	Products           []resolvedProduct
	SubscriptionGroups []resolvedSubscriptionGroup
	unknownLocaleRefs  []string
	conflictErrors     []string
}

type resolvedProduct struct {
	ID               string
	Type             string // CONSUMABLE, NON_CONSUMABLE, NON_RENEWING_SUBSCRIPTION
	ReferenceName    string
	FamilySharable   bool
	ContentHosting   bool
	ReviewNote       string
	ReviewScreenshot string // absolute path
	ScreenshotRaw    string
	Price            resolvedPrice
	Availability     *resolvedAvailability
	Localizations    map[string]resolvedProductLocalization // ASC locale -> loc
	OfferCodes       []resolvedIAPOfferCode
}

type resolvedPrice struct {
	Set        bool
	Territory  string
	Amount     string
	PricePoint string
	StartDate  string
	Preserved  *bool
	Overrides  map[string]string // uppercase territory -> amount or explicit price point ID
}

type resolvedAvailability struct {
	AvailableInNewTerritories bool
	Territories               []string // sorted unique uppercase ISO-3 codes; empty means ALL
	AllTerritories            bool
}

type resolvedProductLocalization struct {
	Name        string
	Description string
}

type resolvedIAPOfferCode struct {
	Name                  string
	CustomerEligibilities []string
	Active                bool
	Prices                map[string]string
	CustomCodes           []offerCustomCodeSpec
	OneTimeUseCodes       []offerOneTimeUseCodeSpec
}

type resolvedSubscriptionGroup struct {
	ReferenceName string
	Localizations map[string]subscriptionGroupLocalizationSpec // ASC locale -> loc
	Subscriptions []resolvedSubscription
}

type resolvedSubscription struct {
	ID                 string
	ReferenceName      string
	Period             string // ONE_WEEK, ONE_MONTH, ...
	GroupLevel         int
	FamilySharable     bool
	ReviewNote         string
	ReviewScreenshot   string // absolute path
	ScreenshotRaw      string
	Price              resolvedPrice
	Availability       *resolvedAvailability
	Localizations      map[string]resolvedProductLocalization
	IntroductoryOffers []resolvedIntroOffer
	PromotionalOffers  []resolvedPromoOffer
	OfferCodes         []resolvedSubOfferCode
}

type resolvedIntroOffer struct {
	Mode            string // FREE_TRIAL, PAY_AS_YOU_GO, PAY_UP_FRONT
	Duration        string // THREE_DAYS, ONE_WEEK, ...
	NumberOfPeriods int
	Territory       string
	Price           string
	PricePoint      string
	StartDate       string
	EndDate         string
}

type resolvedPromoOffer struct {
	Name            string
	OfferCode       string
	Mode            string
	Duration        string
	NumberOfPeriods int
	Prices          map[string]string
}

type resolvedSubOfferCode struct {
	Name                  string
	CustomerEligibilities []string
	OfferEligibility      string
	Duration              string
	OfferMode             string
	NumberOfPeriods       int
	Active                bool
	Prices                map[string]string
	CustomCodes           []offerCustomCodeSpec
	OneTimeUseCodes       []offerOneTimeUseCodeSpec
}

// appStoreProductChange records one planned or applied catalog operation.
type appStoreProductChange struct {
	Action   string // "create", "update", "unchanged"
	Resource string // e.g. "product:com.example.coins"
	Summary  string
}

// appStoreProductState records the review state reported by App Store Connect.
type appStoreProductState struct {
	Kind      string // "product" or "subscription"
	ProductID string
	ID        string
	State     string
}

// appStoreProductsSyncReport summarizes a sync or dry-run.
type appStoreProductsSyncReport struct {
	DryRun             bool
	Offline            bool
	Changes            []appStoreProductChange
	States             []appStoreProductState
	ReviewSubmissionID string
	SubmittedItems     []string
}

func (r *appStoreProductsSyncReport) record(action, resource, summary string) {
	r.Changes = append(r.Changes, appStoreProductChange{
		Action:   action,
		Resource: resource,
		Summary:  summary,
	})
}

func (r *appStoreProductsSyncReport) hasMutations() bool {
	for _, c := range r.Changes {
		if c.Action == "create" || c.Action == "update" {
			return true
		}
	}
	return false
}

// resolveProductsFilePath finds products.yaml from -products or the store listings directory.
func resolveProductsFilePath(explicitPath, listingsDir string, p *project) (string, bool, error) {
	if strings.TrimSpace(explicitPath) != "" {
		cand := explicitPath
		if !filepath.IsAbs(cand) && p != nil {
			joined := p.resolve(cand)
			if _, err := os.Stat(joined); err == nil {
				cand = joined
			} else if _, err := os.Stat(cand); err != nil {
				cand = joined
			}
		}
		abs, err := filepath.Abs(cand)
		if err != nil {
			return "", false, err
		}
		return abs, true, nil
	}
	cand := filepath.Join(listingsDir, defaultProductsFileName)
	abs, err := filepath.Abs(cand)
	if err != nil {
		return "", false, err
	}
	if _, err := os.Stat(abs); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	return abs, true, nil
}

// loadProductsCatalog reads store/products.yaml and optional per-locale <locale>/products.yaml files.
func loadProductsCatalog(filePath, storeDir, appDir string, p *project, manifest *storeManifest) (*resolvedProductsCatalog, error) {
	absFile, err := filepath.Abs(filePath)
	if err != nil {
		return nil, err
	}
	if storeDir == "" {
		storeDir = filepath.Dir(absFile)
	}
	absStoreDir, err := filepath.Abs(storeDir)
	if err != nil {
		return nil, err
	}

	raw, err := os.ReadFile(absFile)
	if err != nil {
		return nil, fmt.Errorf("products catalog: %w", err)
	}
	var spec productsCatalogFile
	if err := decodeStrictYAML(raw, &spec); err != nil {
		return nil, fmt.Errorf("%s: %w", rel(absFile), err)
	}
	if spec.Version != storeProductsSchemaVersion {
		return nil, fmt.Errorf("%s: version must be %d (got %d)", rel(absFile), storeProductsSchemaVersion, spec.Version)
	}

	cat := &resolvedProductsCatalog{
		File:             absFile,
		StoreDir:         absStoreDir,
		AppDir:           appDir,
		BaseTerritory:    strings.ToUpper(strings.TrimSpace(spec.BaseTerritory)),
		BundleID:         strings.TrimSpace(spec.AppStore.BundleID),
		AppID:            strings.TrimSpace(spec.AppStore.AppID),
		Platform:         strings.TrimSpace(spec.AppStore.Platform),
		Version:          strings.TrimSpace(spec.AppStore.Version),
		ReviewSubmission: true,
	}
	if spec.AppStore.ReviewSubmission != nil {
		cat.ReviewSubmission = *spec.AppStore.ReviewSubmission
	}
	if cat.BaseTerritory == "" {
		cat.BaseTerritory = defaultBaseTerritory
	}

	// Inherit metadata defaults from listing.yaml (when present) and nsgo.yaml.
	if manifest == nil {
		if m, err := tryLoadStoreManifest(absStoreDir); err == nil {
			manifest = m
		}
	}
	if manifest != nil {
		if cat.BundleID == "" {
			cat.BundleID = strings.TrimSpace(manifest.AppStore.BundleID)
		}
		if cat.AppID == "" {
			cat.AppID = strings.TrimSpace(manifest.AppStore.AppID)
		}
		if cat.Platform == "" {
			cat.Platform = strings.TrimSpace(manifest.AppStore.Platform)
		}
		if cat.Version == "" {
			cat.Version = strings.TrimSpace(manifest.AppStore.Version)
		}
		if strings.TrimSpace(spec.DefaultLocale) == "" && strings.TrimSpace(manifest.DefaultLocale) != "" {
			spec.DefaultLocale = manifest.DefaultLocale
		}
	}
	if p != nil {
		if cat.BundleID == "" {
			cat.BundleID = strings.TrimSpace(p.ID)
		}
		if cat.Version == "" {
			cat.Version = strings.TrimSpace(p.Version)
		}
		if strings.TrimSpace(spec.DefaultLocale) == "" && strings.TrimSpace(p.I18n.Source) != "" {
			spec.DefaultLocale = p.I18n.Source
		}
	}
	if cat.Platform == "" {
		cat.Platform = "ios"
	}
	primaryRaw := strings.TrimSpace(spec.DefaultLocale)
	if primaryRaw == "" {
		primaryRaw = "en-US"
	}
	cat.PrimaryLocale = mapToAppStoreProductLocale(primaryRaw)

	// Resolve products.
	productByID := map[string]int{}
	for _, prod := range spec.Products {
		rp := resolvedProduct{
			ID:             strings.TrimSpace(prod.ID),
			Type:           normalizeIAPType(prod.Type),
			ReferenceName:  normalizeListingText(prod.ReferenceName),
			FamilySharable: prod.FamilySharable,
			ContentHosting: prod.ContentHosting,
			ReviewNote:     normalizeListingText(prod.ReviewNote),
			ScreenshotRaw:  strings.TrimSpace(prod.ReviewScreenshot),
			Localizations:  map[string]resolvedProductLocalization{},
		}
		if rp.ScreenshotRaw != "" {
			absPath, err := resolveSafeMediaPath(absStoreDir, filepath.Dir(absFile), rp.ScreenshotRaw)
			if err != nil {
				cat.conflictErrors = append(cat.conflictErrors, fmt.Sprintf("product %q: review_screenshot: %v", rp.ID, err))
			} else {
				rp.ReviewScreenshot = absPath
			}
		}
		rp.Price = resolvePriceSpec(prod.Price, cat.BaseTerritory)
		rp.Availability = resolveAvailabilitySpec(prod.Availability)
		for _, rawLoc := range sortedMapKeys(prod.Localizations) {
			locSpec := prod.Localizations[rawLoc]
			ascLoc := mapToAppStoreProductLocale(rawLoc)
			name, err := resolveLocalizationName(locSpec)
			if err != nil {
				cat.conflictErrors = append(cat.conflictErrors, fmt.Sprintf("product %q localization %q: %v", rp.ID, rawLoc, err))
				continue
			}
			if _, dup := rp.Localizations[ascLoc]; dup {
				cat.conflictErrors = append(cat.conflictErrors, fmt.Sprintf("product %q: duplicate App Store locale %q", rp.ID, ascLoc))
				continue
			}
			rp.Localizations[ascLoc] = resolvedProductLocalization{
				Name:        name,
				Description: normalizeListingText(locSpec.Description),
			}
		}
		for _, oc := range prod.OfferCodes {
			rp.OfferCodes = append(rp.OfferCodes, resolveIAPOfferCodeSpec(oc, rp.Price.Territory))
		}
		if rp.ID != "" {
			if _, exists := productByID[rp.ID]; !exists {
				productByID[rp.ID] = len(cat.Products)
			}
		}
		cat.Products = append(cat.Products, rp)
	}

	// Resolve subscription groups and subscriptions.
	groupByName := map[string]int{}
	subByID := map[string][2]int{}
	for _, grp := range spec.SubscriptionGroups {
		rg := resolvedSubscriptionGroup{
			ReferenceName: normalizeListingText(grp.ReferenceName),
			Localizations: map[string]subscriptionGroupLocalizationSpec{},
		}
		for _, rawLoc := range sortedMapKeys(grp.Localizations) {
			locSpec := grp.Localizations[rawLoc]
			ascLoc := mapToAppStoreProductLocale(rawLoc)
			if _, dup := rg.Localizations[ascLoc]; dup {
				cat.conflictErrors = append(cat.conflictErrors, fmt.Sprintf("subscription_group %q: duplicate App Store locale %q", rg.ReferenceName, ascLoc))
				continue
			}
			rg.Localizations[ascLoc] = subscriptionGroupLocalizationSpec{
				Name:          normalizeListingText(locSpec.Name),
				CustomAppName: normalizeListingText(locSpec.CustomAppName),
			}
		}
		groupIdx := len(cat.SubscriptionGroups)
		if rg.ReferenceName != "" {
			if _, exists := groupByName[rg.ReferenceName]; !exists {
				groupByName[rg.ReferenceName] = groupIdx
			}
		}
		for subIdx, sub := range grp.Subscriptions {
			level := sub.GroupLevel
			if level == 0 {
				level = subIdx + 1
			}
			rs := resolvedSubscription{
				ID:             strings.TrimSpace(sub.ID),
				ReferenceName:  normalizeListingText(sub.ReferenceName),
				Period:         normalizeSubscriptionPeriod(sub.Period),
				GroupLevel:     level,
				FamilySharable: sub.FamilySharable,
				ReviewNote:     normalizeListingText(sub.ReviewNote),
				ScreenshotRaw:  strings.TrimSpace(sub.ReviewScreenshot),
				Localizations:  map[string]resolvedProductLocalization{},
			}
			if rs.ScreenshotRaw != "" {
				absPath, err := resolveSafeMediaPath(absStoreDir, filepath.Dir(absFile), rs.ScreenshotRaw)
				if err != nil {
					cat.conflictErrors = append(cat.conflictErrors, fmt.Sprintf("subscription %q: review_screenshot: %v", rs.ID, err))
				} else {
					rs.ReviewScreenshot = absPath
				}
			}
			rs.Price = resolvePriceSpec(sub.Price, cat.BaseTerritory)
			rs.Availability = resolveAvailabilitySpec(sub.Availability)
			for _, rawLoc := range sortedMapKeys(sub.Localizations) {
				locSpec := sub.Localizations[rawLoc]
				ascLoc := mapToAppStoreProductLocale(rawLoc)
				name, err := resolveLocalizationName(locSpec)
				if err != nil {
					cat.conflictErrors = append(cat.conflictErrors, fmt.Sprintf("subscription %q localization %q: %v", rs.ID, rawLoc, err))
					continue
				}
				if _, dup := rs.Localizations[ascLoc]; dup {
					cat.conflictErrors = append(cat.conflictErrors, fmt.Sprintf("subscription %q: duplicate App Store locale %q", rs.ID, ascLoc))
					continue
				}
				rs.Localizations[ascLoc] = resolvedProductLocalization{
					Name:        name,
					Description: normalizeListingText(locSpec.Description),
				}
			}
			for _, ioSpec := range sub.IntroductoryOffers {
				rs.IntroductoryOffers = append(rs.IntroductoryOffers, resolvedIntroOffer{
					Mode:            normalizeOfferMode(ioSpec.Mode),
					Duration:        normalizeOfferDuration(ioSpec.Duration),
					NumberOfPeriods: ioSpec.NumberOfPeriods,
					Territory:       strings.ToUpper(strings.TrimSpace(ioSpec.Territory)),
					Price:           strings.TrimSpace(ioSpec.Price),
					PricePoint:      strings.TrimSpace(ioSpec.PricePoint),
					StartDate:       strings.TrimSpace(ioSpec.StartDate),
					EndDate:         strings.TrimSpace(ioSpec.EndDate),
				})
			}
			for _, poSpec := range sub.PromotionalOffers {
				prices := cloneOfferPrices(poSpec.Price, poSpec.Prices, rs.Price.Territory)
				rs.PromotionalOffers = append(rs.PromotionalOffers, resolvedPromoOffer{
					Name:            normalizeListingText(poSpec.Name),
					OfferCode:       strings.TrimSpace(poSpec.OfferCode),
					Mode:            normalizeOfferMode(poSpec.Mode),
					Duration:        normalizeOfferDuration(poSpec.Duration),
					NumberOfPeriods: poSpec.NumberOfPeriods,
					Prices:          prices,
				})
			}
			for _, ocSpec := range sub.OfferCodes {
				rs.OfferCodes = append(rs.OfferCodes, resolveSubOfferCodeSpec(ocSpec, rs.Price.Territory))
			}
			if rs.ID != "" {
				if _, exists := subByID[rs.ID]; !exists {
					subByID[rs.ID] = [2]int{groupIdx, len(rg.Subscriptions)}
				}
			}
			rg.Subscriptions = append(rg.Subscriptions, rs)
		}
		cat.SubscriptionGroups = append(cat.SubscriptionGroups, rg)
	}

	// Merge optional per-locale store/<locale>/products.yaml files beside listing.yaml.
	entries, err := os.ReadDir(absStoreDir)
	if err == nil {
		for _, entry := range entries {
			if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			localeDir := filepath.Join(absStoreDir, entry.Name())
			locFile := filepath.Join(localeDir, defaultProductsFileName)
			data, readErr := os.ReadFile(locFile)
			if readErr != nil {
				if errors.Is(readErr, os.ErrNotExist) {
					continue
				}
				return nil, fmt.Errorf("%s: %w", rel(locFile), readErr)
			}
			var lpf localeProductsFile
			if err := decodeStrictYAML(data, &lpf); err != nil {
				return nil, fmt.Errorf("%s: %w", rel(locFile), err)
			}
			if lpf.Version != storeProductsSchemaVersion {
				return nil, fmt.Errorf("%s: version must be %d (got %d)", rel(locFile), storeProductsSchemaVersion, lpf.Version)
			}
			ascLoc := mapToAppStoreProductLocale(entry.Name())
			for _, prodID := range sortedMapKeys(lpf.Products) {
				locSpec := lpf.Products[prodID]
				name, err := resolveLocalizationName(locSpec)
				if err != nil {
					cat.conflictErrors = append(cat.conflictErrors, fmt.Sprintf("%s/products.yaml: product %q: %v", entry.Name(), prodID, err))
					continue
				}
				loc := resolvedProductLocalization{
					Name:        name,
					Description: normalizeListingText(locSpec.Description),
				}
				if idx, ok := productByID[prodID]; ok {
					if prev, exists := cat.Products[idx].Localizations[ascLoc]; exists && prev != loc {
						cat.conflictErrors = append(cat.conflictErrors, fmt.Sprintf("%s/products.yaml: product %q locale %q conflicts with %s", entry.Name(), prodID, ascLoc, rel(absFile)))
						continue
					}
					cat.Products[idx].Localizations[ascLoc] = loc
				} else if coord, ok := subByID[prodID]; ok {
					sub := &cat.SubscriptionGroups[coord[0]].Subscriptions[coord[1]]
					if prev, exists := sub.Localizations[ascLoc]; exists && prev != loc {
						cat.conflictErrors = append(cat.conflictErrors, fmt.Sprintf("%s/products.yaml: subscription %q locale %q conflicts with %s", entry.Name(), prodID, ascLoc, rel(absFile)))
						continue
					}
					sub.Localizations[ascLoc] = loc
				} else {
					cat.unknownLocaleRefs = append(cat.unknownLocaleRefs, fmt.Sprintf("%s/products.yaml: unknown product ID %q", entry.Name(), prodID))
				}
			}
			for _, grpName := range sortedMapKeys(lpf.SubscriptionGroups) {
				locSpec := lpf.SubscriptionGroups[grpName]
				loc := subscriptionGroupLocalizationSpec{
					Name:          normalizeListingText(locSpec.Name),
					CustomAppName: normalizeListingText(locSpec.CustomAppName),
				}
				if idx, ok := groupByName[grpName]; ok {
					if prev, exists := cat.SubscriptionGroups[idx].Localizations[ascLoc]; exists && prev != loc {
						cat.conflictErrors = append(cat.conflictErrors, fmt.Sprintf("%s/products.yaml: subscription_group %q locale %q conflicts with %s", entry.Name(), grpName, ascLoc, rel(absFile)))
						continue
					}
					cat.SubscriptionGroups[idx].Localizations[ascLoc] = loc
				} else {
					cat.unknownLocaleRefs = append(cat.unknownLocaleRefs, fmt.Sprintf("%s/products.yaml: unknown subscription_group %q", entry.Name(), grpName))
				}
			}
		}
	}

	return cat, nil
}

func tryLoadStoreManifest(storeDir string) (*storeManifest, error) {
	data, err := os.ReadFile(filepath.Join(storeDir, "listing.yaml"))
	if err != nil {
		return nil, err
	}
	var m storeManifest
	if err := decodeStrictYAML(data, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func resolveLocalizationName(spec productLocalizationSpec) (string, error) {
	n := normalizeListingText(spec.Name)
	d := normalizeListingText(spec.DisplayName)
	if n != "" && d != "" && n != d {
		return "", errors.New("cannot set both name and display_name to different values")
	}
	if n != "" {
		return n, nil
	}
	return d, nil
}

func resolvePriceSpec(spec *productPriceSpec, defaultTerritory string) resolvedPrice {
	if spec == nil {
		return resolvedPrice{Territory: defaultTerritory}
	}
	terr := strings.ToUpper(strings.TrimSpace(spec.Territory))
	if terr == "" {
		terr = defaultTerritory
	}
	overrides := make(map[string]string, len(spec.Overrides))
	for k, v := range spec.Overrides {
		overrides[strings.ToUpper(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	return resolvedPrice{
		Set:        true,
		Territory:  terr,
		Amount:     strings.TrimSpace(spec.Amount),
		PricePoint: strings.TrimSpace(spec.PricePoint),
		StartDate:  strings.TrimSpace(spec.StartDate),
		Preserved:  spec.Preserved,
		Overrides:  overrides,
	}
}

func resolveAvailabilitySpec(spec *productAvailabilitySpec) *resolvedAvailability {
	if spec == nil {
		return nil
	}
	availNew := true
	if spec.AvailableInNewTerritories != nil {
		availNew = *spec.AvailableInNewTerritories
	}
	ra := &resolvedAvailability{
		AvailableInNewTerritories: availNew,
	}
	seen := map[string]bool{}
	for _, t := range spec.Territories {
		code := strings.ToUpper(strings.TrimSpace(t))
		if code == "" {
			continue
		}
		if code == "ALL" {
			ra.AllTerritories = true
			continue
		}
		if !seen[code] {
			seen[code] = true
			ra.Territories = append(ra.Territories, code)
		}
	}
	slices.Sort(ra.Territories)
	if len(ra.Territories) == 0 {
		ra.AllTerritories = true
	}
	return ra
}

func cloneOfferPrices(single string, m map[string]string, baseTerritory string) map[string]string {
	out := make(map[string]string, len(m)+1)
	if s := strings.TrimSpace(single); s != "" && baseTerritory != "" {
		out[baseTerritory] = s
	}
	for k, v := range m {
		out[strings.ToUpper(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	return out
}

func resolveIAPOfferCodeSpec(oc iapOfferCodeSpec, baseTerritory string) resolvedIAPOfferCode {
	active := true
	if oc.Active != nil {
		active = *oc.Active
	}
	eligs := make([]string, 0, len(oc.CustomerEligibilities))
	for _, e := range oc.CustomerEligibilities {
		eligs = append(eligs, strings.ToUpper(strings.TrimSpace(e)))
	}
	return resolvedIAPOfferCode{
		Name:                  normalizeListingText(oc.Name),
		CustomerEligibilities: eligs,
		Active:                active,
		Prices:                cloneOfferPrices(oc.Price, oc.Prices, baseTerritory),
		CustomCodes:           oc.CustomCodes,
		OneTimeUseCodes:       oc.OneTimeUseCodes,
	}
}

func resolveSubOfferCodeSpec(oc subscriptionOfferCodeSpec, baseTerritory string) resolvedSubOfferCode {
	active := true
	if oc.Active != nil {
		active = *oc.Active
	}
	eligs := make([]string, 0, len(oc.CustomerEligibilities))
	for _, e := range oc.CustomerEligibilities {
		eligs = append(eligs, strings.ToUpper(strings.TrimSpace(e)))
	}
	return resolvedSubOfferCode{
		Name:                  normalizeListingText(oc.Name),
		CustomerEligibilities: eligs,
		OfferEligibility:      normalizeOfferEligibility(oc.OfferEligibility),
		Duration:              normalizeOfferDuration(oc.Duration),
		OfferMode:             normalizeOfferMode(oc.OfferMode),
		NumberOfPeriods:       oc.NumberOfPeriods,
		Active:                active,
		Prices:                cloneOfferPrices(oc.Price, oc.Prices, baseTerritory),
		CustomCodes:           oc.CustomCodes,
		OneTimeUseCodes:       oc.OneTimeUseCodes,
	}
}

func mapToAppStoreProductLocale(raw string) string {
	s := strings.TrimSpace(raw)
	switch s {
	case "en":
		return "en-US"
	case "fr":
		return "fr-FR"
	case "de":
		return "de-DE"
	case "es":
		return "es-ES"
	case "nl":
		return "nl-NL"
	case "pt":
		return "pt-BR"
	default:
		return mapToAppStoreLocale(s)
	}
}

func normalizeIAPType(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(strings.ReplaceAll(raw, "-", "_"))) {
	case "CONSUMABLE":
		return "CONSUMABLE"
	case "NON_CONSUMABLE", "NONCONSUMABLE":
		return "NON_CONSUMABLE"
	case "NON_RENEWING_SUBSCRIPTION", "NON_RENEWABLE", "NONRENEWINGSUBSCRIPTION":
		return "NON_RENEWING_SUBSCRIPTION"
	default:
		return strings.ToUpper(strings.TrimSpace(raw))
	}
}

func normalizeSubscriptionPeriod(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(strings.ReplaceAll(raw, "-", "_"))) {
	case "1W", "P1W", "WEEK", "WEEKLY", "ONE_WEEK":
		return "ONE_WEEK"
	case "1M", "P1M", "MONTH", "MONTHLY", "ONE_MONTH":
		return "ONE_MONTH"
	case "2M", "P2M", "TWO_MONTHS":
		return "TWO_MONTHS"
	case "3M", "P3M", "QUARTER", "QUARTERLY", "THREE_MONTHS":
		return "THREE_MONTHS"
	case "6M", "P6M", "SIX_MONTHS":
		return "SIX_MONTHS"
	case "1Y", "P1Y", "YEAR", "YEARLY", "ANNUAL", "ONE_YEAR":
		return "ONE_YEAR"
	default:
		return strings.ToUpper(strings.TrimSpace(raw))
	}
}

func normalizeOfferMode(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(strings.ReplaceAll(raw, "-", "_"))) {
	case "FREE_TRIAL", "FREETRIAL":
		return "FREE_TRIAL"
	case "PAY_AS_YOU_GO", "PAYASYOUGO":
		return "PAY_AS_YOU_GO"
	case "PAY_UP_FRONT", "PAYUPFRONT":
		return "PAY_UP_FRONT"
	default:
		return strings.ToUpper(strings.TrimSpace(raw))
	}
}

func normalizeOfferDuration(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(strings.ReplaceAll(raw, "-", "_"))) {
	case "3D", "P3D", "THREE_DAYS":
		return "THREE_DAYS"
	case "1W", "P1W", "ONE_WEEK":
		return "ONE_WEEK"
	case "2W", "P2W", "TWO_WEEKS":
		return "TWO_WEEKS"
	case "1M", "P1M", "ONE_MONTH":
		return "ONE_MONTH"
	case "2M", "P2M", "TWO_MONTHS":
		return "TWO_MONTHS"
	case "3M", "P3M", "THREE_MONTHS":
		return "THREE_MONTHS"
	case "6M", "P6M", "SIX_MONTHS":
		return "SIX_MONTHS"
	case "1Y", "P1Y", "ONE_YEAR":
		return "ONE_YEAR"
	default:
		return strings.ToUpper(strings.TrimSpace(raw))
	}
}

func normalizeOfferEligibility(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(strings.ReplaceAll(raw, "-", "_"))) {
	case "", "STACK_WITH_INTRO_OFFERS", "STACK":
		return "STACK_WITH_INTRO_OFFERS"
	case "REPLACE_INTRO_OFFERS", "REPLACE":
		return "REPLACE_INTRO_OFFERS"
	default:
		return strings.ToUpper(strings.TrimSpace(raw))
	}
}

// validate checks every App Store product, subscription, localization, screenshot,
// pricing, offer, and app-code ID rule before reading credentials or sending HTTP requests.
func (c *resolvedProductsCatalog) validate() error {
	var errs []string
	addErr := func(format string, args ...any) {
		errs = append(errs, fmt.Sprintf(format, args...))
	}

	errs = append(errs, c.conflictErrors...)
	errs = append(errs, c.unknownLocaleRefs...)

	if c.BundleID == "" && c.AppID == "" {
		addErr("products.yaml: app_store.bundle_id (or app_store.app_id) is required")
	}
	if _, ok := normalizeAppStorePlatform(c.Platform); !ok {
		addErr("products.yaml: app_store.platform %q is invalid; use ios, macos, tvos or visionos", c.Platform)
	}
	if !validAppStoreLocales[c.PrimaryLocale] {
		addErr("products.yaml: default_locale %q is not a supported App Store locale", c.PrimaryLocale)
	}
	if !isValidTerritoryCode(c.BaseTerritory) {
		addErr("products.yaml: base_territory %q must be a 3-letter ISO territory code (e.g. USA)", c.BaseTerritory)
	}
	if len(c.Products) == 0 && len(c.SubscriptionGroups) == 0 {
		addErr("products.yaml: must declare at least one product or subscription_group")
	}

	seenProductIDs := map[string]string{}
	declaredIDs := map[string]bool{}

	for i, prod := range c.Products {
		prefix := fmt.Sprintf("products[%d]", i)
		if prod.ID != "" {
			prefix = fmt.Sprintf("product %q", prod.ID)
		}
		if err := validateProductID(prod.ID); err != nil {
			addErr("%s: %v", prefix, err)
		} else if prev, dup := seenProductIDs[prod.ID]; dup {
			addErr("%s: duplicate product ID %q (already declared by %s)", prefix, prod.ID, prev)
		} else {
			seenProductIDs[prod.ID] = prefix
			declaredIDs[prod.ID] = true
		}

		switch prod.Type {
		case "CONSUMABLE", "NON_CONSUMABLE", "NON_RENEWING_SUBSCRIPTION":
		default:
			addErr("%s: unsupported product type %q (use consumable, non_consumable or non_renewing_subscription)", prefix, prod.Type)
		}
		if prod.FamilySharable && prod.Type == "CONSUMABLE" {
			addErr("%s: consumable products cannot enable family_sharable", prefix)
		}

		validateRequiredLen(&errs, prefix, "reference_name", prod.ReferenceName, ascProductRefNameMax)
		validateOptionalLen(&errs, prefix, "review_note", prod.ReviewNote, ascProductReviewNoteMax)
		validateProductLocalizations(&errs, prefix, prod.Localizations, c.PrimaryLocale)
		validateReviewScreenshot(&errs, prefix, prod.ScreenshotRaw, prod.ReviewScreenshot)
		validatePrice(&errs, prefix, prod.Price, false)
		validateAvailability(&errs, prefix, prod.Availability)
		validateIAPOfferCodes(&errs, prefix, prod.OfferCodes)
	}

	seenGroups := map[string]bool{}
	for gi, grp := range c.SubscriptionGroups {
		gPrefix := fmt.Sprintf("subscription_groups[%d]", gi)
		if grp.ReferenceName != "" {
			gPrefix = fmt.Sprintf("subscription_group %q", grp.ReferenceName)
		}
		validateRequiredLen(&errs, gPrefix, "reference_name", grp.ReferenceName, ascSubGroupRefNameMax)
		if grp.ReferenceName != "" {
			if seenGroups[grp.ReferenceName] {
				addErr("%s: duplicate subscription group reference_name %q", gPrefix, grp.ReferenceName)
			}
			seenGroups[grp.ReferenceName] = true
		}
		validateGroupLocalizations(&errs, gPrefix, grp.Localizations, c.PrimaryLocale)
		if len(grp.Subscriptions) == 0 {
			addErr("%s: must declare at least one subscription", gPrefix)
		}

		for si, sub := range grp.Subscriptions {
			sPrefix := fmt.Sprintf("%s.subscriptions[%d]", gPrefix, si)
			if sub.ID != "" {
				sPrefix = fmt.Sprintf("subscription %q", sub.ID)
			}
			if err := validateProductID(sub.ID); err != nil {
				addErr("%s: %v", sPrefix, err)
			} else if prev, dup := seenProductIDs[sub.ID]; dup {
				addErr("%s: duplicate product ID %q (already declared by %s)", sPrefix, sub.ID, prev)
			} else {
				seenProductIDs[sub.ID] = sPrefix
				declaredIDs[sub.ID] = true
			}

			if !validSubscriptionPeriods[sub.Period] {
				addErr("%s: unsupported subscription period %q (use 1w, 1m, 2m, 3m, 6m or 1y)", sPrefix, sub.Period)
			}
			if sub.GroupLevel < 1 {
				addErr("%s: group_level must be >= 1 (got %d)", sPrefix, sub.GroupLevel)
			}
			validateRequiredLen(&errs, sPrefix, "reference_name", sub.ReferenceName, ascProductRefNameMax)
			validateOptionalLen(&errs, sPrefix, "review_note", sub.ReviewNote, ascProductReviewNoteMax)
			validateProductLocalizations(&errs, sPrefix, sub.Localizations, c.PrimaryLocale)
			validateReviewScreenshot(&errs, sPrefix, sub.ScreenshotRaw, sub.ReviewScreenshot)
			validatePrice(&errs, sPrefix, sub.Price, true)
			validateAvailability(&errs, sPrefix, sub.Availability)
			validateIntroOffers(&errs, sPrefix, sub.IntroductoryOffers)
			validatePromoOffers(&errs, sPrefix, sub.PromotionalOffers)
			validateSubOfferCodes(&errs, sPrefix, sub.OfferCodes)
		}
	}

	// Cross-check literal product IDs referenced by the app's Go code where statically visible.
	if c.AppDir != "" {
		for _, ref := range scanAppProductIDReferences(c.AppDir) {
			if !declaredIDs[ref.ProductID] {
				addErr("%s:%d: app requests product ID %q which is not declared in %s", rel(ref.File), ref.Line, ref.ProductID, rel(c.File))
			}
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("App Store products validation failed:\n  %s", strings.Join(errs, "\n  "))
	}
	return nil
}

var validSubscriptionPeriods = map[string]bool{
	"ONE_WEEK":     true,
	"ONE_MONTH":    true,
	"TWO_MONTHS":   true,
	"THREE_MONTHS": true,
	"SIX_MONTHS":   true,
	"ONE_YEAR":     true,
}

var validOfferModes = map[string]bool{
	"FREE_TRIAL":    true,
	"PAY_AS_YOU_GO": true,
	"PAY_UP_FRONT":  true,
}

var validOfferDurations = map[string]bool{
	"THREE_DAYS":   true,
	"ONE_WEEK":     true,
	"TWO_WEEKS":    true,
	"ONE_MONTH":    true,
	"TWO_MONTHS":   true,
	"THREE_MONTHS": true,
	"SIX_MONTHS":   true,
	"ONE_YEAR":     true,
}

var validOfferCustomerEligibilities = map[string]bool{
	"NEW":      true,
	"EXISTING": true,
	"EXPIRED":  true,
}

var validIAPOfferCustomerEligibilities = map[string]bool{
	"NON_SPENDER":     true,
	"ACTIVE_SPENDER":  true,
	"CHURNED_SPENDER": true,
}

var validOfferEligibilities = map[string]bool{
	"STACK_WITH_INTRO_OFFERS": true,
	"REPLACE_INTRO_OFFERS":    true,
}

func validateProductID(id string) error {
	if id == "" {
		return errors.New("id is required")
	}
	if len(id) < ascProductIDMinLen || len(id) > ascProductIDMaxLen {
		return fmt.Errorf("id %q must be %d–%d characters", id, ascProductIDMinLen, ascProductIDMaxLen)
	}
	for i := range len(id) {
		ch := id[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '.' || ch == '_' {
			continue
		}
		return fmt.Errorf("id %q contains unsupported character %q (allowed: letters, digits, '.', '_')", id, ch)
	}
	return nil
}

func validateProductLocalizations(errs *[]string, prefix string, locs map[string]resolvedProductLocalization, primaryLocale string) {
	if len(locs) == 0 {
		*errs = append(*errs, fmt.Sprintf("%s: at least one localization is required (including primary locale %q)", prefix, primaryLocale))
		return
	}
	if _, ok := locs[primaryLocale]; !ok {
		*errs = append(*errs, fmt.Sprintf("%s: missing localization for app primary locale %q", prefix, primaryLocale))
	}
	for _, locale := range sortedMapKeys(locs) {
		loc := locs[locale]
		locPrefix := fmt.Sprintf("%s localization %q", prefix, locale)
		if !validAppStoreLocales[locale] {
			*errs = append(*errs, fmt.Sprintf("%s: unsupported App Store locale %q", prefix, locale))
		}
		validateRequiredLen(errs, locPrefix, "name", loc.Name, ascProductDisplayNameMax)
		validateRequiredLen(errs, locPrefix, "description", loc.Description, ascProductDescriptionMax)
	}
}

func validateGroupLocalizations(errs *[]string, prefix string, locs map[string]subscriptionGroupLocalizationSpec, primaryLocale string) {
	if len(locs) == 0 {
		*errs = append(*errs, fmt.Sprintf("%s: at least one localization is required (including primary locale %q)", prefix, primaryLocale))
		return
	}
	if _, ok := locs[primaryLocale]; !ok {
		*errs = append(*errs, fmt.Sprintf("%s: missing localization for app primary locale %q", prefix, primaryLocale))
	}
	for _, locale := range sortedMapKeys(locs) {
		loc := locs[locale]
		locPrefix := fmt.Sprintf("%s localization %q", prefix, locale)
		if !validAppStoreLocales[locale] {
			*errs = append(*errs, fmt.Sprintf("%s: unsupported App Store locale %q", prefix, locale))
		}
		validateRequiredLen(errs, locPrefix, "name", loc.Name, ascSubGroupDisplayNameMax)
		validateOptionalLen(errs, locPrefix, "custom_app_name", loc.CustomAppName, ascSubGroupCustomAppMax)
	}
}

// Accepted App Store review screenshot dimensions (width x height), ported from
// Apple's App Store Connect screenshot specifications and rorkai/App-Store-Connect-CLI.
type reviewScreenshotSize struct{ w, h int }

var validReviewScreenshotSizes = func() map[reviewScreenshotSize]bool {
	pairs := [][2]int{
		// iPhone (portrait and landscape)
		{640, 920}, {960, 600}, {640, 960}, {960, 640},
		{640, 1096}, {1136, 600}, {640, 1136}, {1136, 640},
		{750, 1334}, {1334, 750},
		{1080, 1920}, {1920, 1080},
		{1125, 2436}, {2436, 1125},
		{1170, 2532}, {2532, 1170},
		{1179, 2556}, {2556, 1179},
		{1242, 2208}, {2208, 1242},
		{1242, 2688}, {2688, 1242},
		{1260, 2736}, {2736, 1260},
		{1284, 2778}, {2778, 1284},
		{1290, 2796}, {2796, 1290},
		{1320, 2868}, {2868, 1320},
		// iPad (portrait and landscape)
		{768, 1004}, {1024, 748}, {768, 1024}, {1024, 768},
		{1536, 2008}, {2048, 1496}, {1536, 2048}, {2048, 1536},
		{1488, 2266}, {2266, 1488},
		{1640, 2360}, {2360, 1640},
		{1668, 2224}, {2224, 1668},
		{1668, 2388}, {2388, 1668},
		{1668, 2420}, {2420, 1668},
		{2048, 2732}, {2732, 2048},
		{2064, 2752}, {2752, 2064},
		// macOS
		{1280, 800}, {1440, 900}, {2560, 1600}, {2880, 1800},
		// Apple TV & Vision Pro
		{1920, 1080}, {3840, 2160},
		// Apple Watch
		{312, 390}, {368, 448}, {396, 484}, {410, 502}, {416, 496}, {422, 514},
	}
	m := make(map[reviewScreenshotSize]bool, len(pairs))
	for _, p := range pairs {
		m[reviewScreenshotSize{p[0], p[1]}] = true
	}
	return m
}()

func validateReviewScreenshot(errs *[]string, prefix, raw, absPath string) {
	if raw == "" {
		*errs = append(*errs, fmt.Sprintf("%s: review_screenshot is required", prefix))
		return
	}
	if absPath == "" {
		return // path resolution error already recorded
	}
	if err := validateMediaFile(absPath, []string{".png", ".jpg", ".jpeg"}); err != nil {
		*errs = append(*errs, fmt.Sprintf("%s: review_screenshot: %v", prefix, err))
		return
	}
	f, err := os.Open(absPath)
	if err != nil {
		*errs = append(*errs, fmt.Sprintf("%s: review_screenshot: %v", prefix, err))
		return
	}
	defer f.Close()
	cfg, format, err := image.DecodeConfig(f)
	if err != nil {
		*errs = append(*errs, fmt.Sprintf("%s: review_screenshot %s is not a valid PNG or JPEG image: %v", prefix, rel(absPath), err))
		return
	}
	if format != "png" && format != "jpeg" {
		*errs = append(*errs, fmt.Sprintf("%s: review_screenshot %s has unsupported image format %q (expected png or jpeg)", prefix, rel(absPath), format))
		return
	}
	ext := strings.ToLower(filepath.Ext(absPath))
	if (format == "png" && ext != ".png") || (format == "jpeg" && ext != ".jpg" && ext != ".jpeg") {
		*errs = append(*errs, fmt.Sprintf("%s: review_screenshot %s is %s data with mismatched extension %q", prefix, rel(absPath), strings.ToUpper(format), ext))
		return
	}
	if !validReviewScreenshotSizes[reviewScreenshotSize{cfg.Width, cfg.Height}] {
		*errs = append(*errs, fmt.Sprintf("%s: review_screenshot %s has unsupported dimensions %dx%d (must match an App Store screenshot size such as 640x920, 1290x2796 or 1280x800)", prefix, rel(absPath), cfg.Width, cfg.Height))
	}
}

func validatePrice(errs *[]string, prefix string, price resolvedPrice, allowPreserved bool) {
	if !price.Set {
		*errs = append(*errs, fmt.Sprintf("%s: price is required", prefix))
		return
	}
	if !isValidTerritoryCode(price.Territory) {
		*errs = append(*errs, fmt.Sprintf("%s: price.territory %q must be a 3-letter ISO territory code", prefix, price.Territory))
	}
	if price.Amount == "" && price.PricePoint == "" {
		*errs = append(*errs, fmt.Sprintf("%s: price requires amount or price_point", prefix))
	}
	if price.Amount != "" && price.PricePoint != "" {
		*errs = append(*errs, fmt.Sprintf("%s: price cannot set both amount and price_point", prefix))
	}
	if price.Amount != "" {
		if _, ok := parseDecimalPrice(price.Amount); !ok {
			*errs = append(*errs, fmt.Sprintf("%s: price.amount %q must be a non-negative decimal number (e.g. 4.99)", prefix, price.Amount))
		}
	}
	if price.StartDate != "" && !isValidISODate(price.StartDate) {
		*errs = append(*errs, fmt.Sprintf("%s: price.start_date %q must be YYYY-MM-DD", prefix, price.StartDate))
	}
	if !allowPreserved && price.Preserved != nil {
		*errs = append(*errs, fmt.Sprintf("%s: price.preserved applies only to subscriptions", prefix))
	}
	for _, terr := range sortedMapKeys(price.Overrides) {
		val := price.Overrides[terr]
		if !isValidTerritoryCode(terr) {
			*errs = append(*errs, fmt.Sprintf("%s: price.overrides territory %q must be a 3-letter ISO territory code", prefix, terr))
		}
		if val == "" {
			*errs = append(*errs, fmt.Sprintf("%s: price.overrides[%s] must not be empty", prefix, terr))
		}
	}
}

func validateAvailability(errs *[]string, prefix string, avail *resolvedAvailability) {
	if avail == nil {
		return
	}
	for _, terr := range avail.Territories {
		if !isValidTerritoryCode(terr) {
			*errs = append(*errs, fmt.Sprintf("%s: availability territory %q must be a 3-letter ISO territory code", prefix, terr))
		}
	}
}

func validateIntroOffers(errs *[]string, prefix string, offers []resolvedIntroOffer) {
	for i, offer := range offers {
		op := fmt.Sprintf("%s introductory_offers[%d]", prefix, i)
		if !validOfferModes[offer.Mode] {
			*errs = append(*errs, fmt.Sprintf("%s: unsupported mode %q (use free_trial, pay_as_you_go or pay_up_front)", op, offer.Mode))
		}
		if !validOfferDurations[offer.Duration] {
			*errs = append(*errs, fmt.Sprintf("%s: unsupported duration %q (use 3d, 1w, 2w, 1m, 2m, 3m, 6m or 1y)", op, offer.Duration))
		}
		if offer.NumberOfPeriods < 1 {
			*errs = append(*errs, fmt.Sprintf("%s: number_of_periods must be >= 1", op))
		}
		if offer.Territory != "" && !isValidTerritoryCode(offer.Territory) {
			*errs = append(*errs, fmt.Sprintf("%s: territory %q must be a 3-letter ISO territory code", op, offer.Territory))
		}
		if offer.Mode == "FREE_TRIAL" {
			if offer.Price != "" || offer.PricePoint != "" {
				*errs = append(*errs, fmt.Sprintf("%s: free_trial offer must not specify price or price_point", op))
			}
		} else if validOfferModes[offer.Mode] {
			if offer.Price == "" && offer.PricePoint == "" {
				*errs = append(*errs, fmt.Sprintf("%s: %s offer requires price or price_point", op, offer.Mode))
			}
			if offer.Price != "" {
				if v, ok := parseDecimalPrice(offer.Price); !ok || v.Sign() <= 0 {
					*errs = append(*errs, fmt.Sprintf("%s: price %q must be a positive decimal number", op, offer.Price))
				}
			}
		}
		if offer.StartDate != "" && !isValidISODate(offer.StartDate) {
			*errs = append(*errs, fmt.Sprintf("%s: start_date %q must be YYYY-MM-DD", op, offer.StartDate))
		}
		if offer.EndDate != "" && !isValidISODate(offer.EndDate) {
			*errs = append(*errs, fmt.Sprintf("%s: end_date %q must be YYYY-MM-DD", op, offer.EndDate))
		}
	}
}

func validatePromoOffers(errs *[]string, prefix string, offers []resolvedPromoOffer) {
	seen := map[string]bool{}
	for i, offer := range offers {
		op := fmt.Sprintf("%s promotional_offers[%d]", prefix, i)
		validateRequiredLen(errs, op, "name", offer.Name, ascOfferRefNameMax)
		if offer.OfferCode == "" {
			*errs = append(*errs, fmt.Sprintf("%s: offer_code is required", op))
		} else if seen[offer.OfferCode] {
			*errs = append(*errs, fmt.Sprintf("%s: duplicate offer_code %q", op, offer.OfferCode))
		} else {
			seen[offer.OfferCode] = true
		}
		if !validOfferModes[offer.Mode] {
			*errs = append(*errs, fmt.Sprintf("%s: unsupported mode %q", op, offer.Mode))
		}
		if !validOfferDurations[offer.Duration] {
			*errs = append(*errs, fmt.Sprintf("%s: unsupported duration %q", op, offer.Duration))
		}
		if offer.NumberOfPeriods < 1 {
			*errs = append(*errs, fmt.Sprintf("%s: number_of_periods must be >= 1", op))
		}
		if offer.Mode != "FREE_TRIAL" && validOfferModes[offer.Mode] && len(offer.Prices) == 0 {
			*errs = append(*errs, fmt.Sprintf("%s: %s promotional offer requires price or prices", op, offer.Mode))
		}
		for _, terr := range sortedMapKeys(offer.Prices) {
			if !isValidTerritoryCode(terr) {
				*errs = append(*errs, fmt.Sprintf("%s: prices territory %q must be a 3-letter ISO territory code", op, terr))
			}
			if offer.Prices[terr] == "" {
				*errs = append(*errs, fmt.Sprintf("%s: prices[%s] must not be empty", op, terr))
			}
		}
	}
}

func validateIAPOfferCodes(errs *[]string, prefix string, codes []resolvedIAPOfferCode) {
	seen := map[string]bool{}
	for i, code := range codes {
		cp := fmt.Sprintf("%s offer_codes[%d]", prefix, i)
		validateRequiredLen(errs, cp, "name", code.Name, ascOfferRefNameMax)
		if code.Name != "" {
			if seen[code.Name] {
				*errs = append(*errs, fmt.Sprintf("%s: duplicate offer_code name %q", cp, code.Name))
			}
			seen[code.Name] = true
		}
		if len(code.CustomerEligibilities) == 0 {
			*errs = append(*errs, fmt.Sprintf("%s: customer_eligibilities is required", cp))
		}
		for _, e := range code.CustomerEligibilities {
			if !validIAPOfferCustomerEligibilities[e] {
				*errs = append(*errs, fmt.Sprintf("%s: unsupported customer_eligibility %q (use NON_SPENDER, ACTIVE_SPENDER or CHURNED_SPENDER)", cp, e))
			}
		}
		if len(code.Prices) == 0 {
			*errs = append(*errs, fmt.Sprintf("%s: price or prices is required", cp))
		}
		for _, terr := range sortedMapKeys(code.Prices) {
			if !isValidTerritoryCode(terr) {
				*errs = append(*errs, fmt.Sprintf("%s: prices territory %q must be a 3-letter ISO territory code", cp, terr))
			}
		}
		validateOfferCodeBatches(errs, cp, code.CustomCodes, code.OneTimeUseCodes)
	}
}

func validateSubOfferCodes(errs *[]string, prefix string, codes []resolvedSubOfferCode) {
	seen := map[string]bool{}
	for i, code := range codes {
		cp := fmt.Sprintf("%s offer_codes[%d]", prefix, i)
		validateRequiredLen(errs, cp, "name", code.Name, ascOfferRefNameMax)
		if code.Name != "" {
			if seen[code.Name] {
				*errs = append(*errs, fmt.Sprintf("%s: duplicate offer_code name %q", cp, code.Name))
			}
			seen[code.Name] = true
		}
		if len(code.CustomerEligibilities) == 0 {
			*errs = append(*errs, fmt.Sprintf("%s: customer_eligibilities is required", cp))
		}
		for _, e := range code.CustomerEligibilities {
			if !validOfferCustomerEligibilities[e] {
				*errs = append(*errs, fmt.Sprintf("%s: unsupported customer_eligibility %q", cp, e))
			}
		}
		if !validOfferEligibilities[code.OfferEligibility] {
			*errs = append(*errs, fmt.Sprintf("%s: unsupported offer_eligibility %q", cp, code.OfferEligibility))
		}
		if !validOfferDurations[code.Duration] {
			*errs = append(*errs, fmt.Sprintf("%s: unsupported duration %q", cp, code.Duration))
		}
		if !validOfferModes[code.OfferMode] {
			*errs = append(*errs, fmt.Sprintf("%s: unsupported offer_mode %q", cp, code.OfferMode))
		}
		if code.NumberOfPeriods < 1 {
			*errs = append(*errs, fmt.Sprintf("%s: number_of_periods must be >= 1", cp))
		}
		if code.OfferMode != "FREE_TRIAL" && validOfferModes[code.OfferMode] && len(code.Prices) == 0 {
			*errs = append(*errs, fmt.Sprintf("%s: %s offer_code requires price or prices", cp, code.OfferMode))
		}
		for _, terr := range sortedMapKeys(code.Prices) {
			if !isValidTerritoryCode(terr) {
				*errs = append(*errs, fmt.Sprintf("%s: prices territory %q must be a 3-letter ISO territory code", cp, terr))
			}
		}
		validateOfferCodeBatches(errs, cp, code.CustomCodes, code.OneTimeUseCodes)
	}
}

func validateOfferCodeBatches(errs *[]string, prefix string, custom []offerCustomCodeSpec, oneTime []offerOneTimeUseCodeSpec) {
	for i, c := range custom {
		p := fmt.Sprintf("%s custom_codes[%d]", prefix, i)
		validateRequiredLen(errs, p, "code", strings.TrimSpace(c.Code), ascOfferCodeCustomMax)
		if c.NumberOfCodes <= 0 {
			*errs = append(*errs, fmt.Sprintf("%s: number_of_codes must be > 0", p))
		}
		if c.ExpirationDate != "" && !isValidISODate(c.ExpirationDate) {
			*errs = append(*errs, fmt.Sprintf("%s: expiration_date %q must be YYYY-MM-DD", p, c.ExpirationDate))
		}
	}
	for i, ot := range oneTime {
		p := fmt.Sprintf("%s one_time_use_codes[%d]", prefix, i)
		if ot.NumberOfCodes <= 0 {
			*errs = append(*errs, fmt.Sprintf("%s: number_of_codes must be > 0", p))
		}
		if !isValidISODate(ot.ExpirationDate) {
			*errs = append(*errs, fmt.Sprintf("%s: expiration_date %q must be YYYY-MM-DD", p, ot.ExpirationDate))
		}
	}
}

func isValidTerritoryCode(code string) bool {
	if len(code) != 3 {
		return false
	}
	for i := range 3 {
		if code[i] < 'A' || code[i] > 'Z' {
			return false
		}
	}
	return true
}

func isValidISODate(s string) bool {
	if len(s) != 10 {
		return false
	}
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}

func parseDecimalPrice(s string) (*big.Rat, bool) {
	s = strings.TrimSpace(s)
	if s == "" || strings.HasPrefix(s, "-") || strings.HasPrefix(s, "+") {
		return nil, false
	}
	// Accept only digits and at most one decimal point.
	dots := 0
	digits := 0
	for i := range len(s) {
		ch := s[i]
		if ch == '.' {
			dots++
			if dots > 1 {
				return nil, false
			}
			continue
		}
		if ch < '0' || ch > '9' {
			return nil, false
		}
		digits++
	}
	if digits == 0 {
		return nil, false
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok || r.Sign() < 0 {
		return nil, false
	}
	return r, true
}

type appProductIDRef struct {
	File      string
	Line      int
	ProductID string
}

// scanAppProductIDReferences parses non-test Go files in appDir that import
// github.com/nsgo-dev/nsgo/core to find literal product IDs passed to
// Scope.Products([]string{...}, ...) or Scope.Purchase("...", ...).
func scanAppProductIDReferences(appDir string) []appProductIDRef {
	info, err := os.Stat(appDir)
	if err != nil || !info.IsDir() {
		return nil
	}
	fset := token.NewFileSet()
	constsByPkg := map[string]map[string]string{}
	type parsedFile struct {
		path   string
		pkgDir string
		file   *ast.File
		isCore bool
	}
	var parsed []parsedFile
	_ = filepath.WalkDir(appDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if path != appDir && (strings.HasPrefix(name, ".") || name == "vendor" || name == "dist" || name == "testdata" || name == "store") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return nil
		}
		pkgDir := filepath.Dir(path)
		if constsByPkg[pkgDir] == nil {
			constsByPkg[pkgDir] = map[string]string{}
		}
		importsCore := false
		for _, imp := range f.Imports {
			if imp.Path != nil && strings.Trim(imp.Path.Value, `"`) == "github.com/nsgo-dev/nsgo/core" {
				importsCore = true
				break
			}
		}
		parsed = append(parsed, parsedFile{path: path, pkgDir: pkgDir, file: f, isCore: importsCore})
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, ident := range vs.Names {
					if i < len(vs.Values) {
						if lit, ok := stringLiteral(vs.Values[i]); ok {
							constsByPkg[pkgDir][ident.Name] = lit
						}
					}
				}
			}
		}
		return nil
	})

	var refs []appProductIDRef
	seen := map[string]bool{}
	for _, pf := range parsed {
		if !pf.isCore {
			continue
		}
		pkgConsts := constsByPkg[pf.pkgDir]
		resolveExpr := func(expr ast.Expr) (string, bool) {
			if s, ok := stringLiteral(expr); ok {
				return s, true
			}
			if id, ok := expr.(*ast.Ident); ok {
				s, exists := pkgConsts[id.Name]
				return s, exists
			}
			return "", false
		}
		ast.Inspect(pf.file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch sel.Sel.Name {
			case "Products":
				if len(call.Args) != 2 {
					return true
				}
				comp, ok := call.Args[0].(*ast.CompositeLit)
				if !ok {
					return true
				}
				for _, elt := range comp.Elts {
					if id, ok := resolveExpr(elt); ok && id != "" {
						pos := fset.Position(elt.Pos())
						key := fmt.Sprintf("%s:%d:%s", pf.path, pos.Line, id)
						if !seen[key] {
							seen[key] = true
							refs = append(refs, appProductIDRef{File: pf.path, Line: pos.Line, ProductID: id})
						}
					}
				}
			case "Purchase":
				if len(call.Args) != 3 {
					return true
				}
				if id, ok := resolveExpr(call.Args[0]); ok && id != "" {
					pos := fset.Position(call.Args[0].Pos())
					key := fmt.Sprintf("%s:%d:%s", pf.path, pos.Line, id)
					if !seen[key] {
						seen[key] = true
						refs = append(refs, appProductIDRef{File: pf.path, Line: pos.Line, ProductID: id})
					}
				}
			}
			return true
		})
	}
	slices.SortFunc(refs, func(a, b appProductIDRef) int {
		return cmp.Or(
			cmp.Compare(a.File, b.File),
			cmp.Compare(a.Line, b.Line),
			cmp.Compare(a.ProductID, b.ProductID),
		)
	})
	return refs
}

func stringLiteral(expr ast.Expr) (string, bool) {
	bl, ok := expr.(*ast.BasicLit)
	if !ok || bl.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(bl.Value)
	if err != nil {
		return "", false
	}
	return s, true
}

// Rich JSON:API resource types for App Store Connect IAP, subscription, pricing and review submission endpoints.
type ascRelID struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

type ascRelSingle struct {
	Data *ascRelID `json:"data"`
}

type ascRelMany struct {
	Data []ascRelID `json:"data"`
}

type ascRichResource struct {
	Type          string                     `json:"type"`
	ID            string                     `json:"id,omitempty"`
	Attributes    map[string]any             `json:"attributes,omitempty"`
	Relationships map[string]ascRelationship `json:"relationships,omitempty"`
}

type ascRelationship struct {
	Data any `json:"data"`
}

func (r ascRelationship) singleID() (string, string) {
	m, ok := r.Data.(map[string]any)
	if !ok {
		return "", ""
	}
	t, _ := m["type"].(string)
	id, _ := m["id"].(string)
	return t, id
}

func (r ascRelationship) manyIDs() []ascRelID {
	arr, ok := r.Data.([]any)
	if !ok {
		return nil
	}
	out := make([]ascRelID, 0, len(arr))
	for _, elem := range arr {
		m, ok := elem.(map[string]any)
		if !ok {
			continue
		}
		t, _ := m["type"].(string)
		id, _ := m["id"].(string)
		if id != "" {
			out = append(out, ascRelID{Type: t, ID: id})
		}
	}
	return out
}

type ascRichListResponse struct {
	Data     []ascRichResource `json:"data"`
	Included []ascRichResource `json:"included"`
	Links    struct {
		Next string `json:"next"`
	} `json:"links"`
}

type ascRichSingleResponse struct {
	Data     *ascRichResource  `json:"data"`
	Included []ascRichResource `json:"included"`
}

func (c *appStoreClient) listAllRich(ctx context.Context, path string) ([]ascRichResource, []ascRichResource, error) {
	const maxPages = 100
	baseURL, err := url.Parse(c.base())
	if err != nil {
		return nil, nil, err
	}
	var allData []ascRichResource
	var allIncluded []ascRichResource
	nextPath := path
	seen := map[string]bool{}
	for range maxPages {
		if nextPath == "" {
			return allData, allIncluded, nil
		}
		if seen[nextPath] {
			return nil, nil, fmt.Errorf("App Store Connect %s returned a pagination cycle at %q", path, nextPath)
		}
		seen[nextPath] = true
		var page ascRichListResponse
		if err := c.doJSON(ctx, http.MethodGet, nextPath, nil, &page); err != nil {
			return nil, nil, err
		}
		allData = append(allData, page.Data...)
		allIncluded = append(allIncluded, page.Included...)
		if strings.TrimSpace(page.Links.Next) == "" {
			return allData, allIncluded, nil
		}
		resolved, err := resolveASCNextPath(baseURL, page.Links.Next)
		if err != nil {
			return nil, nil, err
		}
		nextPath = resolved
	}
	return nil, nil, fmt.Errorf("App Store Connect %s exceeded %d pagination pages", path, maxPages)
}

func strAttr(r ascRichResource, key string) string {
	v, _ := r.Attributes[key].(string)
	return v
}

func richBoolAttr(r ascRichResource, key string) bool {
	v, _ := r.Attributes[key].(bool)
	return v
}

func intAttr(r ascRichResource, key string) int {
	switch v := r.Attributes[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	}
	return 0
}

// syncAppStoreProducts validates and idempotently synchronizes products and
// subscriptions from cat to App Store Connect. When dryRun is true, no write
// requests are sent and the planned diff is returned.
func syncAppStoreProducts(ctx context.Context, cat *resolvedProductsCatalog, client *appStoreClient, dryRun bool) (*appStoreProductsSyncReport, error) {
	if err := cat.validate(); err != nil {
		return nil, err
	}
	report := &appStoreProductsSyncReport{DryRun: dryRun}

	if client == nil {
		var err error
		client, err = newAppStoreClientFromEnv()
		if err != nil {
			if dryRun {
				// Offline dry-run: report the validated catalog plan without network access.
				report.Offline = true
				recordOfflineProductPlan(cat, report)
				return report, nil
			}
			return nil, err
		}
	}

	platform, ok := normalizeAppStorePlatform(cat.Platform)
	if !ok {
		return nil, fmt.Errorf("unsupported App Store platform %q", cat.Platform)
	}

	// Resolve app ID (and check primaryLocale when returned by ASC).
	appID := cat.AppID
	if appID == "" {
		var apps ascRichListResponse
		q := "/v1/apps?filter[bundleId]=" + url.QueryEscape(cat.BundleID)
		if err := client.doJSON(ctx, http.MethodGet, q, nil, &apps); err != nil {
			return nil, err
		}
		if len(apps.Data) == 0 {
			return nil, fmt.Errorf("App Store Connect: no app found for bundle ID %q", cat.BundleID)
		}
		appID = apps.Data[0].ID
	}

	// 1. Sync in-app purchases (consumable, non-consumable, non-renewing).
	existingIAPs, _, err := client.listAllRich(ctx, fmt.Sprintf("/v1/apps/%s/inAppPurchasesV2?limit=200", url.PathEscape(appID)))
	if err != nil {
		return nil, err
	}
	iapByProductID := make(map[string]ascRichResource, len(existingIAPs))
	for _, item := range existingIAPs {
		if pid := strAttr(item, "productId"); pid != "" {
			iapByProductID[pid] = item
		}
	}

	var iapsForReview []appStoreProductState
	for _, prod := range cat.Products {
		st, err := syncSingleIAP(ctx, client, appID, prod, iapByProductID, dryRun, report)
		if err != nil {
			return nil, fmt.Errorf("product %q: %w", prod.ID, err)
		}
		report.States = append(report.States, st)
		if needsReviewSubmission(st.State) {
			iapsForReview = append(iapsForReview, st)
		}
	}

	// 2. Sync subscription groups and auto-renewable subscriptions.
	existingGroups, _, err := client.listAllRich(ctx, fmt.Sprintf("/v1/apps/%s/subscriptionGroups?limit=200", url.PathEscape(appID)))
	if err != nil {
		return nil, err
	}
	groupByName := make(map[string]ascRichResource, len(existingGroups))
	for _, g := range existingGroups {
		if name := strAttr(g, "referenceName"); name != "" {
			groupByName[name] = g
		}
	}

	var subsForReview []appStoreProductState
	for _, grp := range cat.SubscriptionGroups {
		grpStates, err := syncSubscriptionGroup(ctx, client, appID, grp, groupByName, dryRun, report)
		if err != nil {
			return nil, fmt.Errorf("subscription group %q: %w", grp.ReferenceName, err)
		}
		for _, st := range grpStates {
			report.States = append(report.States, st)
			if needsReviewSubmission(st.State) {
				subsForReview = append(subsForReview, st)
			}
		}
	}

	// 3. Include new/unsubmitted products & subscriptions in the version's review submission.
	if cat.ReviewSubmission && (len(iapsForReview) > 0 || len(subsForReview) > 0) {
		if err := syncProductsReviewSubmission(ctx, client, appID, platform, cat.Version, iapsForReview, subsForReview, dryRun, report); err != nil {
			return nil, fmt.Errorf("review submission: %w", err)
		}
	}

	return report, nil
}

func recordOfflineProductPlan(cat *resolvedProductsCatalog, report *appStoreProductsSyncReport) {
	for _, prod := range cat.Products {
		report.record("create", "product:"+prod.ID, fmt.Sprintf("create %s %q (%d locale(s), base %s %s)", prod.Type, prod.ReferenceName, len(prod.Localizations), prod.Price.Territory, firstNonEmpty(prod.Price.Amount, prod.Price.PricePoint)))
	}
	for _, grp := range cat.SubscriptionGroups {
		report.record("create", "subscription_group:"+grp.ReferenceName, fmt.Sprintf("create subscription group %q (%d locale(s))", grp.ReferenceName, len(grp.Localizations)))
		for _, sub := range grp.Subscriptions {
			report.record("create", "subscription:"+sub.ID, fmt.Sprintf("create subscription %q (%s, level %d, %d locale(s), %d intro offer(s))", sub.ReferenceName, sub.Period, sub.GroupLevel, len(sub.Localizations), len(sub.IntroductoryOffers)))
		}
	}
}

func needsReviewSubmission(state string) bool {
	switch strings.ToUpper(strings.TrimSpace(state)) {
	case "APPROVED", "WAITING_FOR_REVIEW", "IN_REVIEW":
		return false
	default:
		return true
	}
}

func syncSingleIAP(
	ctx context.Context,
	client *appStoreClient,
	appID string,
	prod resolvedProduct,
	existing map[string]ascRichResource,
	dryRun bool,
	report *appStoreProductsSyncReport,
) (appStoreProductState, error) {
	resKey := "product:" + prod.ID
	item, found := existing[prod.ID]
	var iapID string
	var state string

	if !found {
		report.record("create", resKey, fmt.Sprintf("create %s %q", prod.Type, prod.ReferenceName))
		if dryRun {
			return appStoreProductState{Kind: "product", ProductID: prod.ID, State: "NEW"}, nil
		}
		attrs := map[string]any{
			"name":              prod.ReferenceName,
			"productId":         prod.ID,
			"inAppPurchaseType": prod.Type,
		}
		if prod.FamilySharable && prod.Type != "CONSUMABLE" {
			attrs["familySharable"] = true
		}
		if prod.ReviewNote != "" {
			attrs["reviewNote"] = prod.ReviewNote
		}
		body := map[string]any{
			"data": map[string]any{
				"type":       "inAppPurchases",
				"attributes": attrs,
				"relationships": map[string]any{
					"app": map[string]any{
						"data": map[string]string{"type": "apps", "id": appID},
					},
				},
			},
		}
		var created ascRichSingleResponse
		if err := client.doJSON(ctx, http.MethodPost, "/v2/inAppPurchases", body, &created); err != nil {
			return appStoreProductState{}, err
		}
		if created.Data == nil || created.Data.ID == "" {
			return appStoreProductState{}, errors.New("App Store Connect returned empty inAppPurchase ID")
		}
		iapID = created.Data.ID
		state = strAttr(*created.Data, "state")
	} else {
		iapID = item.ID
		state = strAttr(item, "state")
		if gotType := strAttr(item, "inAppPurchaseType"); gotType != "" && gotType != prod.Type {
			return appStoreProductState{}, fmt.Errorf("existing product type is %s; cannot change to %s", gotType, prod.Type)
		}
		patchAttrs := map[string]any{}
		if strAttr(item, "name") != prod.ReferenceName {
			patchAttrs["name"] = prod.ReferenceName
		}
		if strAttr(item, "reviewNote") != prod.ReviewNote {
			patchAttrs["reviewNote"] = prod.ReviewNote
		}
		if prod.FamilySharable && prod.Type != "CONSUMABLE" && !richBoolAttr(item, "familySharable") {
			patchAttrs["familySharable"] = true
		}
		if len(patchAttrs) > 0 {
			report.record("update", resKey, fmt.Sprintf("update %q (%s)", prod.ReferenceName, strings.Join(sortedMapKeys(patchAttrs), ", ")))
			if !dryRun {
				body := map[string]any{
					"data": map[string]any{
						"type":       "inAppPurchases",
						"id":         iapID,
						"attributes": patchAttrs,
					},
				}
				var updated ascRichSingleResponse
				if err := client.doJSON(ctx, http.MethodPatch, "/v2/inAppPurchases/"+url.PathEscape(iapID), body, &updated); err != nil {
					return appStoreProductState{}, err
				}
				if updated.Data != nil && strAttr(*updated.Data, "state") != "" {
					state = strAttr(*updated.Data, "state")
				}
			}
		} else {
			report.record("unchanged", resKey, fmt.Sprintf("unchanged %q", prod.ReferenceName))
		}
	}

	// Localizations.
	if err := syncIAPLocalizations(ctx, client, iapID, prod, dryRun, report); err != nil {
		return appStoreProductState{}, fmt.Errorf("localizations: %w", err)
	}
	// Price schedule.
	if err := syncIAPPriceSchedule(ctx, client, iapID, prod, dryRun, report); err != nil {
		return appStoreProductState{}, fmt.Errorf("pricing: %w", err)
	}
	// Availability.
	if prod.Availability != nil {
		if err := syncIAPAvailability(ctx, client, iapID, prod.ID, *prod.Availability, dryRun, report); err != nil {
			return appStoreProductState{}, fmt.Errorf("availability: %w", err)
		}
	}
	// Review screenshot.
	if err := syncIAPReviewScreenshot(ctx, client, iapID, prod.ID, prod.ReviewScreenshot, dryRun, report); err != nil {
		return appStoreProductState{}, fmt.Errorf("review screenshot: %w", err)
	}
	// Offer codes.
	if len(prod.OfferCodes) > 0 {
		if err := syncIAPOfferCodes(ctx, client, iapID, prod, dryRun, report); err != nil {
			return appStoreProductState{}, fmt.Errorf("offer codes: %w", err)
		}
	}

	// Refresh current state if not dry-run so review state reflects uploaded metadata/screenshots.
	if !dryRun {
		var refreshed ascRichSingleResponse
		if err := client.doJSON(ctx, http.MethodGet, "/v2/inAppPurchases/"+url.PathEscape(iapID), nil, &refreshed); err == nil && refreshed.Data != nil {
			if s := strAttr(*refreshed.Data, "state"); s != "" {
				state = s
			}
		}
	}

	return appStoreProductState{Kind: "product", ProductID: prod.ID, ID: iapID, State: state}, nil
}

func syncIAPLocalizations(ctx context.Context, client *appStoreClient, iapID string, prod resolvedProduct, dryRun bool, report *appStoreProductsSyncReport) error {
	existing, _, err := client.listAllRich(ctx, fmt.Sprintf("/v2/inAppPurchases/%s/inAppPurchaseLocalizations?limit=200", url.PathEscape(iapID)))
	if err != nil {
		return err
	}
	byLocale := make(map[string]ascRichResource, len(existing))
	for _, loc := range existing {
		if l := strAttr(loc, "locale"); l != "" {
			byLocale[l] = loc
		}
	}
	for _, locale := range sortedMapKeys(prod.Localizations) {
		want := prod.Localizations[locale]
		resKey := fmt.Sprintf("product:%s:locale:%s", prod.ID, locale)
		cur, ok := byLocale[locale]
		if !ok {
			report.record("create", resKey, fmt.Sprintf("create localization %s (%q)", locale, want.Name))
			if dryRun {
				continue
			}
			body := map[string]any{
				"data": map[string]any{
					"type": "inAppPurchaseLocalizations",
					"attributes": map[string]any{
						"locale":      locale,
						"name":        want.Name,
						"description": want.Description,
					},
					"relationships": map[string]any{
						"inAppPurchaseV2": map[string]any{
							"data": map[string]string{"type": "inAppPurchases", "id": iapID},
						},
					},
				},
			}
			if err := client.doJSON(ctx, http.MethodPost, "/v1/inAppPurchaseLocalizations", body, nil); err != nil {
				return err
			}
			continue
		}
		if strAttr(cur, "name") == want.Name && strAttr(cur, "description") == want.Description {
			report.record("unchanged", resKey, fmt.Sprintf("localization %s unchanged", locale))
			continue
		}
		report.record("update", resKey, fmt.Sprintf("update localization %s (%q)", locale, want.Name))
		if dryRun {
			continue
		}
		body := map[string]any{
			"data": map[string]any{
				"type": "inAppPurchaseLocalizations",
				"id":   cur.ID,
				"attributes": map[string]any{
					"name":        want.Name,
					"description": want.Description,
				},
			},
		}
		if err := client.doJSON(ctx, http.MethodPatch, "/v1/inAppPurchaseLocalizations/"+url.PathEscape(cur.ID), body, nil); err != nil {
			return err
		}
	}
	return nil
}

func resolveIAPPricePoint(ctx context.Context, client *appStoreClient, iapID, territory, amountOrID string) (string, error) {
	if _, isNum := parseDecimalPrice(amountOrID); !isNum {
		return amountOrID, nil
	}
	wantRat, _ := parseDecimalPrice(amountOrID)
	q := fmt.Sprintf("/v2/inAppPurchases/%s/pricePoints?filter[territory]=%s&limit=200", url.PathEscape(iapID), url.QueryEscape(territory))
	points, _, err := client.listAllRich(ctx, q)
	if err != nil {
		return "", err
	}
	for _, pt := range points {
		if got, ok := parseDecimalPrice(strAttr(pt, "customerPrice")); ok && got.Cmp(wantRat) == 0 {
			return pt.ID, nil
		}
	}
	return "", fmt.Errorf("no App Store price point for %s %s", territory, amountOrID)
}

func syncIAPPriceSchedule(ctx context.Context, client *appStoreClient, iapID string, prod resolvedProduct, dryRun bool, report *appStoreProductsSyncReport) error {
	basePP := prod.Price.PricePoint
	if basePP == "" {
		var err error
		basePP, err = resolveIAPPricePoint(ctx, client, iapID, prod.Price.Territory, prod.Price.Amount)
		if err != nil {
			return err
		}
	}
	desired := map[string]string{prod.Price.Territory: basePP}
	for _, terr := range sortedMapKeys(prod.Price.Overrides) {
		ppID, err := resolveIAPPricePoint(ctx, client, iapID, terr, prod.Price.Overrides[terr])
		if err != nil {
			return err
		}
		desired[terr] = ppID
	}

	// Inspect current price schedule for idempotency.
	resKey := "product:" + prod.ID + ":pricing"
	same := false
	var sched ascRichSingleResponse
	err := client.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v2/inAppPurchases/%s/iapPriceSchedule?include=baseTerritory", url.PathEscape(iapID)), nil, &sched)
	if err != nil && !isAppStoreNotFound(err) {
		return err
	}
	if err == nil && sched.Data != nil && sched.Data.ID != "" {
		_, curBaseTerr := sched.Data.Relationships["baseTerritory"].singleID()
		manualPrices, included, mpErr := client.listAllRich(ctx, fmt.Sprintf("/v1/inAppPurchasePriceSchedules/%s/manualPrices?include=inAppPurchasePricePoint,territory&limit=200", url.PathEscape(sched.Data.ID)))
		if mpErr != nil && !isAppStoreNotFound(mpErr) {
			return mpErr
		}
		if curBaseTerr == prod.Price.Territory && len(manualPrices) == len(desired) {
			ppTerr := map[string]string{}
			for _, inc := range included {
				if inc.Type == "inAppPurchasePricePoints" {
					if _, t := inc.Relationships["territory"].singleID(); t != "" {
						ppTerr[inc.ID] = t
					}
				}
			}
			curPoints := map[string]string{}
			allMatched := true
			for _, mp := range manualPrices {
				_, ppID := mp.Relationships["inAppPurchasePricePoint"].singleID()
				_, terr := mp.Relationships["territory"].singleID()
				if terr == "" {
					terr = ppTerr[ppID]
				}
				if strAttr(mp, "startDate") != prod.Price.StartDate {
					allMatched = false
					break
				}
				if terr != "" && ppID != "" {
					curPoints[terr] = ppID
				}
			}
			if allMatched && len(curPoints) == len(desired) {
				same = true
				for terr, wantPP := range desired {
					if curPoints[terr] != wantPP {
						same = false
						break
					}
				}
			}
		}
	}

	if same {
		report.record("unchanged", resKey, fmt.Sprintf("price schedule unchanged (%s %s)", prod.Price.Territory, firstNonEmpty(prod.Price.Amount, basePP)))
		return nil
	}
	action := "create"
	if sched.Data != nil && sched.Data.ID != "" {
		action = "update"
	}
	report.record(action, resKey, fmt.Sprintf("set price schedule (base %s=%s, %d override(s))", prod.Price.Territory, firstNonEmpty(prod.Price.Amount, basePP), len(prod.Price.Overrides)))
	if dryRun {
		return nil
	}

	terrs := sortedMapKeys(desired)
	manualRels := make([]map[string]string, 0, len(terrs))
	included := make([]map[string]any, 0, len(terrs))
	for i, terr := range terrs {
		inlineID := fmt.Sprintf("${local-manual-price-%d}", i+1)
		manualRels = append(manualRels, map[string]string{"type": "inAppPurchasePrices", "id": inlineID})
		attrs := map[string]any{}
		if prod.Price.StartDate != "" {
			attrs["startDate"] = prod.Price.StartDate
		}
		item := map[string]any{
			"type": "inAppPurchasePrices",
			"id":   inlineID,
			"relationships": map[string]any{
				"inAppPurchaseV2": map[string]any{
					"data": map[string]string{"type": "inAppPurchases", "id": iapID},
				},
				"inAppPurchasePricePoint": map[string]any{
					"data": map[string]string{"type": "inAppPurchasePricePoints", "id": desired[terr]},
				},
			},
		}
		if len(attrs) > 0 {
			item["attributes"] = attrs
		}
		included = append(included, item)
	}
	body := map[string]any{
		"data": map[string]any{
			"type": "inAppPurchasePriceSchedules",
			"relationships": map[string]any{
				"inAppPurchase": map[string]any{
					"data": map[string]string{"type": "inAppPurchases", "id": iapID},
				},
				"baseTerritory": map[string]any{
					"data": map[string]string{"type": "territories", "id": prod.Price.Territory},
				},
				"manualPrices": map[string]any{
					"data": manualRels,
				},
			},
		},
		"included": included,
	}
	return client.doJSON(ctx, http.MethodPost, "/v1/inAppPurchasePriceSchedules", body, nil)
}

func resolveTerritoryList(ctx context.Context, client *appStoreClient, avail resolvedAvailability) ([]string, error) {
	if !avail.AllTerritories {
		return avail.Territories, nil
	}
	terrs, _, err := client.listAllRich(ctx, "/v1/territories?limit=200")
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(terrs))
	for _, t := range terrs {
		if t.ID != "" {
			out = append(out, t.ID)
		}
	}
	slices.Sort(out)
	return out, nil
}

func syncIAPAvailability(ctx context.Context, client *appStoreClient, iapID, productID string, avail resolvedAvailability, dryRun bool, report *appStoreProductsSyncReport) error {
	wantTerrs, err := resolveTerritoryList(ctx, client, avail)
	if err != nil {
		return err
	}
	resKey := "product:" + productID + ":availability"
	var cur ascRichSingleResponse
	err = client.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v2/inAppPurchases/%s/inAppPurchaseAvailability?include=availableTerritories", url.PathEscape(iapID)), nil, &cur)
	if err != nil && !isAppStoreNotFound(err) {
		return err
	}
	if err == nil && cur.Data != nil {
		curNew := richBoolAttr(*cur.Data, "availableInNewTerritories")
		curTerrs := extractTerritoryIDs(cur.Data.Relationships["availableTerritories"], cur.Included)
		if curNew == avail.AvailableInNewTerritories && slices.Equal(curTerrs, wantTerrs) {
			report.record("unchanged", resKey, fmt.Sprintf("availability unchanged (%d territory/territories)", len(wantTerrs)))
			return nil
		}
	}
	action := "create"
	if cur.Data != nil {
		action = "update"
	}
	report.record(action, resKey, fmt.Sprintf("set availability (%d territory/territories, new=%t)", len(wantTerrs), avail.AvailableInNewTerritories))
	if dryRun {
		return nil
	}
	relTerrs := make([]map[string]string, 0, len(wantTerrs))
	for _, t := range wantTerrs {
		relTerrs = append(relTerrs, map[string]string{"type": "territories", "id": t})
	}
	body := map[string]any{
		"data": map[string]any{
			"type": "inAppPurchaseAvailabilities",
			"attributes": map[string]any{
				"availableInNewTerritories": avail.AvailableInNewTerritories,
			},
			"relationships": map[string]any{
				"inAppPurchase": map[string]any{
					"data": map[string]string{"type": "inAppPurchases", "id": iapID},
				},
				"availableTerritories": map[string]any{
					"data": relTerrs,
				},
			},
		},
	}
	return client.doJSON(ctx, http.MethodPost, "/v1/inAppPurchaseAvailabilities", body, nil)
}

func extractTerritoryIDs(rel ascRelationship, included []ascRichResource) []string {
	seen := map[string]bool{}
	var out []string
	for _, ref := range rel.manyIDs() {
		if ref.ID != "" && !seen[ref.ID] {
			seen[ref.ID] = true
			out = append(out, ref.ID)
		}
	}
	if len(out) == 0 {
		for _, inc := range included {
			if inc.Type == "territories" && inc.ID != "" && !seen[inc.ID] {
				seen[inc.ID] = true
				out = append(out, inc.ID)
			}
		}
	}
	slices.Sort(out)
	return out
}

func syncIAPReviewScreenshot(ctx context.Context, client *appStoreClient, iapID, productID, filePath string, dryRun bool, report *appStoreProductsSyncReport) error {
	return syncReviewScreenshotAsset(
		ctx,
		client,
		"product:"+productID+":review_screenshot",
		fmt.Sprintf("/v2/inAppPurchases/%s/appStoreReviewScreenshot", url.PathEscape(iapID)),
		"inAppPurchaseAppStoreReviewScreenshots",
		"/v1/inAppPurchaseAppStoreReviewScreenshots",
		"inAppPurchaseV2",
		"inAppPurchases",
		iapID,
		filePath,
		dryRun,
		report,
	)
}

func syncSubscriptionReviewScreenshot(ctx context.Context, client *appStoreClient, subID, productID, filePath string, dryRun bool, report *appStoreProductsSyncReport) error {
	return syncReviewScreenshotAsset(
		ctx,
		client,
		"subscription:"+productID+":review_screenshot",
		fmt.Sprintf("/v1/subscriptions/%s/appStoreReviewScreenshot", url.PathEscape(subID)),
		"subscriptionAppStoreReviewScreenshots",
		"/v1/subscriptionAppStoreReviewScreenshots",
		"subscription",
		"subscriptions",
		subID,
		filePath,
		dryRun,
		report,
	)
}

func syncReviewScreenshotAsset(
	ctx context.Context,
	client *appStoreClient,
	resKey, getPath, resType, endpoint, relName, relType, parentID, filePath string,
	dryRun bool,
	report *appStoreProductsSyncReport,
) error {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return err
	}
	sum := md5.Sum(data)
	checksum := hex.EncodeToString(sum[:])
	fileName := filepath.Base(filePath)

	var existing ascRichSingleResponse
	err = client.doJSON(ctx, http.MethodGet, getPath, nil, &existing)
	if err != nil && !isAppStoreNotFound(err) {
		return err
	}
	if err == nil && existing.Data != nil && existing.Data.ID != "" {
		curChecksum := strAttr(*existing.Data, "sourceFileChecksum")
		curName := strAttr(*existing.Data, "fileName")
		curSize := intAttr(*existing.Data, "fileSize")
		if (curChecksum != "" && strings.EqualFold(curChecksum, checksum)) ||
			(curChecksum == "" && curName == fileName && curSize == len(data)) {
			report.record("unchanged", resKey, fmt.Sprintf("review screenshot %s unchanged", fileName))
			return nil
		}
		report.record("update", resKey, fmt.Sprintf("replace review screenshot with %s", fileName))
		if dryRun {
			return nil
		}
		if err := client.doJSON(ctx, http.MethodDelete, endpoint+"/"+url.PathEscape(existing.Data.ID), nil, nil); err != nil {
			return err
		}
	} else {
		report.record("create", resKey, fmt.Sprintf("upload review screenshot %s", fileName))
		if dryRun {
			return nil
		}
	}
	_, err = client.uploadMediaAsset(ctx, resType, endpoint, relName, relType, parentID, filePath, "")
	return err
}

func syncIAPOfferCodes(ctx context.Context, client *appStoreClient, iapID string, prod resolvedProduct, dryRun bool, report *appStoreProductsSyncReport) error {
	existing, _, err := client.listAllRich(ctx, fmt.Sprintf("/v2/inAppPurchases/%s/offerCodes?limit=200", url.PathEscape(iapID)))
	if err != nil && !isAppStoreNotFound(err) {
		return err
	}
	byName := map[string]ascRichResource{}
	for _, oc := range existing {
		if n := strAttr(oc, "name"); n != "" {
			byName[n] = oc
		}
	}
	for _, want := range prod.OfferCodes {
		resKey := fmt.Sprintf("product:%s:offer_code:%s", prod.ID, want.Name)
		cur, ok := byName[want.Name]
		var codeID string
		if !ok {
			report.record("create", resKey, fmt.Sprintf("create IAP offer code %q", want.Name))
			if dryRun {
				continue
			}
			priceRels := make([]map[string]string, 0, len(want.Prices))
			included := make([]map[string]any, 0, len(want.Prices))
			for idx, terr := range sortedMapKeys(want.Prices) {
				ppID, err := resolveIAPPricePoint(ctx, client, iapID, terr, want.Prices[terr])
				if err != nil {
					return err
				}
				inlineID := fmt.Sprintf("${iap-offer-price-%d}", idx+1)
				priceRels = append(priceRels, map[string]string{"type": "inAppPurchaseOfferCodePrices", "id": inlineID})
				included = append(included, map[string]any{
					"type": "inAppPurchaseOfferCodePrices",
					"id":   inlineID,
					"relationships": map[string]any{
						"territory": map[string]any{
							"data": map[string]string{"type": "territories", "id": terr},
						},
						"inAppPurchasePricePoint": map[string]any{
							"data": map[string]string{"type": "inAppPurchasePricePoints", "id": ppID},
						},
					},
				})
			}
			body := map[string]any{
				"data": map[string]any{
					"type": "inAppPurchaseOfferCodes",
					"attributes": map[string]any{
						"name":                  want.Name,
						"customerEligibilities": want.CustomerEligibilities,
					},
					"relationships": map[string]any{
						"inAppPurchase": map[string]any{
							"data": map[string]string{"type": "inAppPurchases", "id": iapID},
						},
						"prices": map[string]any{
							"data": priceRels,
						},
					},
				},
				"included": included,
			}
			var created ascRichSingleResponse
			if err := client.doJSON(ctx, http.MethodPost, "/v1/inAppPurchaseOfferCodes", body, &created); err != nil {
				return err
			}
			if created.Data != nil {
				codeID = created.Data.ID
			}
		} else {
			codeID = cur.ID
			if richBoolAttr(cur, "active") != want.Active {
				report.record("update", resKey, fmt.Sprintf("set IAP offer code %q active=%t", want.Name, want.Active))
				if !dryRun {
					body := map[string]any{
						"data": map[string]any{
							"type":       "inAppPurchaseOfferCodes",
							"id":         codeID,
							"attributes": map[string]any{"active": want.Active},
						},
					}
					if err := client.doJSON(ctx, http.MethodPatch, "/v1/inAppPurchaseOfferCodes/"+url.PathEscape(codeID), body, nil); err != nil {
						return err
					}
				}
			} else {
				report.record("unchanged", resKey, fmt.Sprintf("IAP offer code %q unchanged", want.Name))
			}
		}
		if codeID != "" {
			if err := syncOfferCodeBatches(ctx, client, resKey, "inAppPurchaseOfferCodes", codeID,
				fmt.Sprintf("/v1/inAppPurchaseOfferCodes/%s/customCodes", url.PathEscape(codeID)),
				"/v1/inAppPurchaseOfferCodeCustomCodes", "inAppPurchaseOfferCodeCustomCodes",
				fmt.Sprintf("/v1/inAppPurchaseOfferCodes/%s/oneTimeUseCodes", url.PathEscape(codeID)),
				"/v1/inAppPurchaseOfferCodeOneTimeUseCodes", "inAppPurchaseOfferCodeOneTimeUseCodes",
				want.CustomCodes, want.OneTimeUseCodes, dryRun, report); err != nil {
				return err
			}
		}
	}
	return nil
}

func syncOfferCodeBatches(
	ctx context.Context,
	client *appStoreClient,
	resPrefix, offerCodeType, offerCodeID string,
	customListPath, customPostPath, customResType string,
	oneTimeListPath, oneTimePostPath, oneTimeResType string,
	customSpecs []offerCustomCodeSpec,
	oneTimeSpecs []offerOneTimeUseCodeSpec,
	dryRun bool,
	report *appStoreProductsSyncReport,
) error {
	if len(customSpecs) > 0 {
		existingCustom, _, err := client.listAllRich(ctx, customListPath)
		if err != nil && !isAppStoreNotFound(err) {
			return err
		}
		have := map[string]bool{}
		for _, c := range existingCustom {
			have[strings.ToUpper(strAttr(c, "customCode"))] = true
		}
		for _, cs := range customSpecs {
			code := strings.ToUpper(strings.TrimSpace(cs.Code))
			if have[code] {
				continue
			}
			report.record("create", resPrefix+":custom:"+code, fmt.Sprintf("create custom code %s (%d)", code, cs.NumberOfCodes))
			if dryRun {
				continue
			}
			attrs := map[string]any{
				"customCode":    code,
				"numberOfCodes": cs.NumberOfCodes,
			}
			if cs.ExpirationDate != "" {
				attrs["expirationDate"] = cs.ExpirationDate
			}
			body := map[string]any{
				"data": map[string]any{
					"type":       customResType,
					"attributes": attrs,
					"relationships": map[string]any{
						"offerCode": map[string]any{
							"data": map[string]string{"type": offerCodeType, "id": offerCodeID},
						},
					},
				},
			}
			if err := client.doJSON(ctx, http.MethodPost, customPostPath, body, nil); err != nil {
				return err
			}
		}
	}
	if len(oneTimeSpecs) > 0 {
		existingOT, _, err := client.listAllRich(ctx, oneTimeListPath)
		if err != nil && !isAppStoreNotFound(err) {
			return err
		}
		type otKey struct {
			count int
			exp   string
		}
		have := map[otKey]bool{}
		for _, ot := range existingOT {
			have[otKey{count: intAttr(ot, "numberOfCodes"), exp: strAttr(ot, "expirationDate")}] = true
		}
		for _, spec := range oneTimeSpecs {
			k := otKey{count: spec.NumberOfCodes, exp: spec.ExpirationDate}
			if have[k] {
				continue
			}
			report.record("create", fmt.Sprintf("%s:one_time:%d:%s", resPrefix, spec.NumberOfCodes, spec.ExpirationDate), fmt.Sprintf("create %d one-time codes (expires %s)", spec.NumberOfCodes, spec.ExpirationDate))
			if dryRun {
				continue
			}
			body := map[string]any{
				"data": map[string]any{
					"type": oneTimeResType,
					"attributes": map[string]any{
						"numberOfCodes":  spec.NumberOfCodes,
						"expirationDate": spec.ExpirationDate,
					},
					"relationships": map[string]any{
						"offerCode": map[string]any{
							"data": map[string]string{"type": offerCodeType, "id": offerCodeID},
						},
					},
				},
			}
			if err := client.doJSON(ctx, http.MethodPost, oneTimePostPath, body, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func syncSubscriptionGroup(
	ctx context.Context,
	client *appStoreClient,
	appID string,
	grp resolvedSubscriptionGroup,
	existingGroups map[string]ascRichResource,
	dryRun bool,
	report *appStoreProductsSyncReport,
) ([]appStoreProductState, error) {
	resKey := "subscription_group:" + grp.ReferenceName
	cur, found := existingGroups[grp.ReferenceName]
	var groupID string
	if !found {
		report.record("create", resKey, fmt.Sprintf("create subscription group %q", grp.ReferenceName))
		if dryRun {
			states := make([]appStoreProductState, 0, len(grp.Subscriptions))
			for _, sub := range grp.Subscriptions {
				report.record("create", "subscription:"+sub.ID, fmt.Sprintf("create subscription %q (%s)", sub.ReferenceName, sub.Period))
				states = append(states, appStoreProductState{Kind: "subscription", ProductID: sub.ID, State: "NEW"})
			}
			return states, nil
		}
		body := map[string]any{
			"data": map[string]any{
				"type": "subscriptionGroups",
				"attributes": map[string]any{
					"referenceName": grp.ReferenceName,
				},
				"relationships": map[string]any{
					"app": map[string]any{
						"data": map[string]string{"type": "apps", "id": appID},
					},
				},
			},
		}
		var created ascRichSingleResponse
		if err := client.doJSON(ctx, http.MethodPost, "/v1/subscriptionGroups", body, &created); err != nil {
			return nil, err
		}
		if created.Data == nil || created.Data.ID == "" {
			return nil, errors.New("App Store Connect returned empty subscriptionGroup ID")
		}
		groupID = created.Data.ID
	} else {
		groupID = cur.ID
		report.record("unchanged", resKey, fmt.Sprintf("subscription group %q unchanged", grp.ReferenceName))
	}

	// Group localizations.
	if err := syncSubscriptionGroupLocalizations(ctx, client, groupID, grp, dryRun, report); err != nil {
		return nil, fmt.Errorf("localizations: %w", err)
	}

	// Subscriptions inside this group.
	existingSubs, _, err := client.listAllRich(ctx, fmt.Sprintf("/v1/subscriptionGroups/%s/subscriptions?limit=200", url.PathEscape(groupID)))
	if err != nil {
		return nil, err
	}
	subByProductID := make(map[string]ascRichResource, len(existingSubs))
	for _, s := range existingSubs {
		if pid := strAttr(s, "productId"); pid != "" {
			subByProductID[pid] = s
		}
	}

	states := make([]appStoreProductState, 0, len(grp.Subscriptions))
	for _, sub := range grp.Subscriptions {
		st, err := syncSingleSubscription(ctx, client, groupID, sub, subByProductID, dryRun, report)
		if err != nil {
			return nil, fmt.Errorf("subscription %q: %w", sub.ID, err)
		}
		states = append(states, st)
	}
	return states, nil
}

func syncSubscriptionGroupLocalizations(ctx context.Context, client *appStoreClient, groupID string, grp resolvedSubscriptionGroup, dryRun bool, report *appStoreProductsSyncReport) error {
	existing, _, err := client.listAllRich(ctx, fmt.Sprintf("/v1/subscriptionGroups/%s/subscriptionGroupLocalizations?limit=200", url.PathEscape(groupID)))
	if err != nil {
		return err
	}
	byLocale := make(map[string]ascRichResource, len(existing))
	for _, loc := range existing {
		if l := strAttr(loc, "locale"); l != "" {
			byLocale[l] = loc
		}
	}
	for _, locale := range sortedMapKeys(grp.Localizations) {
		want := grp.Localizations[locale]
		resKey := fmt.Sprintf("subscription_group:%s:locale:%s", grp.ReferenceName, locale)
		cur, ok := byLocale[locale]
		if !ok {
			report.record("create", resKey, fmt.Sprintf("create group localization %s (%q)", locale, want.Name))
			if dryRun {
				continue
			}
			attrs := map[string]any{
				"locale": locale,
				"name":   want.Name,
			}
			if want.CustomAppName != "" {
				attrs["customAppName"] = want.CustomAppName
			}
			body := map[string]any{
				"data": map[string]any{
					"type":       "subscriptionGroupLocalizations",
					"attributes": attrs,
					"relationships": map[string]any{
						"subscriptionGroup": map[string]any{
							"data": map[string]string{"type": "subscriptionGroups", "id": groupID},
						},
					},
				},
			}
			if err := client.doJSON(ctx, http.MethodPost, "/v1/subscriptionGroupLocalizations", body, nil); err != nil {
				return err
			}
			continue
		}
		if strAttr(cur, "name") == want.Name && strAttr(cur, "customAppName") == want.CustomAppName {
			report.record("unchanged", resKey, fmt.Sprintf("group localization %s unchanged", locale))
			continue
		}
		report.record("update", resKey, fmt.Sprintf("update group localization %s (%q)", locale, want.Name))
		if dryRun {
			continue
		}
		attrs := map[string]any{"name": want.Name}
		if want.CustomAppName != "" {
			attrs["customAppName"] = want.CustomAppName
		}
		body := map[string]any{
			"data": map[string]any{
				"type":       "subscriptionGroupLocalizations",
				"id":         cur.ID,
				"attributes": attrs,
			},
		}
		if err := client.doJSON(ctx, http.MethodPatch, "/v1/subscriptionGroupLocalizations/"+url.PathEscape(cur.ID), body, nil); err != nil {
			return err
		}
	}
	return nil
}

func syncSingleSubscription(
	ctx context.Context,
	client *appStoreClient,
	groupID string,
	sub resolvedSubscription,
	existing map[string]ascRichResource,
	dryRun bool,
	report *appStoreProductsSyncReport,
) (appStoreProductState, error) {
	resKey := "subscription:" + sub.ID
	item, found := existing[sub.ID]
	var subID string
	var state string

	if !found {
		report.record("create", resKey, fmt.Sprintf("create subscription %q (%s, level %d)", sub.ReferenceName, sub.Period, sub.GroupLevel))
		if dryRun {
			return appStoreProductState{Kind: "subscription", ProductID: sub.ID, State: "NEW"}, nil
		}
		attrs := map[string]any{
			"name":               sub.ReferenceName,
			"productId":          sub.ID,
			"subscriptionPeriod": sub.Period,
			"groupLevel":         sub.GroupLevel,
		}
		if sub.FamilySharable {
			attrs["familySharable"] = true
		}
		if sub.ReviewNote != "" {
			attrs["reviewNote"] = sub.ReviewNote
		}
		body := map[string]any{
			"data": map[string]any{
				"type":       "subscriptions",
				"attributes": attrs,
				"relationships": map[string]any{
					"group": map[string]any{
						"data": map[string]string{"type": "subscriptionGroups", "id": groupID},
					},
				},
			},
		}
		var created ascRichSingleResponse
		if err := client.doJSON(ctx, http.MethodPost, "/v1/subscriptions", body, &created); err != nil {
			return appStoreProductState{}, err
		}
		if created.Data == nil || created.Data.ID == "" {
			return appStoreProductState{}, errors.New("App Store Connect returned empty subscription ID")
		}
		subID = created.Data.ID
		state = strAttr(*created.Data, "state")
	} else {
		subID = item.ID
		state = strAttr(item, "state")
		patchAttrs := map[string]any{}
		if strAttr(item, "name") != sub.ReferenceName {
			patchAttrs["name"] = sub.ReferenceName
		}
		if strAttr(item, "subscriptionPeriod") != sub.Period {
			patchAttrs["subscriptionPeriod"] = sub.Period
		}
		if intAttr(item, "groupLevel") != sub.GroupLevel {
			patchAttrs["groupLevel"] = sub.GroupLevel
		}
		if sub.FamilySharable && !richBoolAttr(item, "familySharable") {
			patchAttrs["familySharable"] = true
		}
		if strAttr(item, "reviewNote") != sub.ReviewNote {
			patchAttrs["reviewNote"] = sub.ReviewNote
		}
		if len(patchAttrs) > 0 {
			report.record("update", resKey, fmt.Sprintf("update subscription %q (%s)", sub.ReferenceName, strings.Join(sortedMapKeys(patchAttrs), ", ")))
			if !dryRun {
				body := map[string]any{
					"data": map[string]any{
						"type":       "subscriptions",
						"id":         subID,
						"attributes": patchAttrs,
					},
				}
				var updated ascRichSingleResponse
				if err := client.doJSON(ctx, http.MethodPatch, "/v1/subscriptions/"+url.PathEscape(subID), body, &updated); err != nil {
					return appStoreProductState{}, err
				}
				if updated.Data != nil && strAttr(*updated.Data, "state") != "" {
					state = strAttr(*updated.Data, "state")
				}
			}
		} else {
			report.record("unchanged", resKey, fmt.Sprintf("subscription %q unchanged", sub.ReferenceName))
		}
	}

	// Localizations.
	if err := syncSubscriptionLocalizations(ctx, client, subID, sub, dryRun, report); err != nil {
		return appStoreProductState{}, fmt.Errorf("localizations: %w", err)
	}
	// Pricing (base territory resolved to price point, other territories equalized unless overridden).
	if err := syncSubscriptionPricing(ctx, client, subID, sub, dryRun, report); err != nil {
		return appStoreProductState{}, fmt.Errorf("pricing: %w", err)
	}
	// Availability.
	if sub.Availability != nil {
		if err := syncSubscriptionAvailability(ctx, client, subID, sub.ID, *sub.Availability, dryRun, report); err != nil {
			return appStoreProductState{}, fmt.Errorf("availability: %w", err)
		}
	}
	// Review screenshot.
	if err := syncSubscriptionReviewScreenshot(ctx, client, subID, sub.ID, sub.ReviewScreenshot, dryRun, report); err != nil {
		return appStoreProductState{}, fmt.Errorf("review screenshot: %w", err)
	}
	// Introductory offers.
	if len(sub.IntroductoryOffers) > 0 {
		if err := syncSubscriptionIntroOffers(ctx, client, subID, sub, dryRun, report); err != nil {
			return appStoreProductState{}, fmt.Errorf("introductory offers: %w", err)
		}
	}
	// Promotional offers.
	if len(sub.PromotionalOffers) > 0 {
		if err := syncSubscriptionPromoOffers(ctx, client, subID, sub, dryRun, report); err != nil {
			return appStoreProductState{}, fmt.Errorf("promotional offers: %w", err)
		}
	}
	// Offer codes.
	if len(sub.OfferCodes) > 0 {
		if err := syncSubscriptionOfferCodes(ctx, client, subID, sub, dryRun, report); err != nil {
			return appStoreProductState{}, fmt.Errorf("offer codes: %w", err)
		}
	}

	// Refresh state.
	if !dryRun {
		var refreshed ascRichSingleResponse
		if err := client.doJSON(ctx, http.MethodGet, "/v1/subscriptions/"+url.PathEscape(subID), nil, &refreshed); err == nil && refreshed.Data != nil {
			if s := strAttr(*refreshed.Data, "state"); s != "" {
				state = s
			}
		}
	}

	return appStoreProductState{Kind: "subscription", ProductID: sub.ID, ID: subID, State: state}, nil
}

func syncSubscriptionLocalizations(ctx context.Context, client *appStoreClient, subID string, sub resolvedSubscription, dryRun bool, report *appStoreProductsSyncReport) error {
	existing, _, err := client.listAllRich(ctx, fmt.Sprintf("/v1/subscriptions/%s/subscriptionLocalizations?limit=200", url.PathEscape(subID)))
	if err != nil {
		return err
	}
	byLocale := make(map[string]ascRichResource, len(existing))
	for _, loc := range existing {
		if l := strAttr(loc, "locale"); l != "" {
			byLocale[l] = loc
		}
	}
	for _, locale := range sortedMapKeys(sub.Localizations) {
		want := sub.Localizations[locale]
		resKey := fmt.Sprintf("subscription:%s:locale:%s", sub.ID, locale)
		cur, ok := byLocale[locale]
		if !ok {
			report.record("create", resKey, fmt.Sprintf("create subscription localization %s (%q)", locale, want.Name))
			if dryRun {
				continue
			}
			body := map[string]any{
				"data": map[string]any{
					"type": "subscriptionLocalizations",
					"attributes": map[string]any{
						"locale":      locale,
						"name":        want.Name,
						"description": want.Description,
					},
					"relationships": map[string]any{
						"subscription": map[string]any{
							"data": map[string]string{"type": "subscriptions", "id": subID},
						},
					},
				},
			}
			if err := client.doJSON(ctx, http.MethodPost, "/v1/subscriptionLocalizations", body, nil); err != nil {
				return err
			}
			continue
		}
		if strAttr(cur, "name") == want.Name && strAttr(cur, "description") == want.Description {
			report.record("unchanged", resKey, fmt.Sprintf("subscription localization %s unchanged", locale))
			continue
		}
		report.record("update", resKey, fmt.Sprintf("update subscription localization %s (%q)", locale, want.Name))
		if dryRun {
			continue
		}
		body := map[string]any{
			"data": map[string]any{
				"type": "subscriptionLocalizations",
				"id":   cur.ID,
				"attributes": map[string]any{
					"name":        want.Name,
					"description": want.Description,
				},
			},
		}
		if err := client.doJSON(ctx, http.MethodPatch, "/v1/subscriptionLocalizations/"+url.PathEscape(cur.ID), body, nil); err != nil {
			return err
		}
	}
	return nil
}

func resolveSubscriptionPricePoint(ctx context.Context, client *appStoreClient, subID, territory, amountOrID string) (string, error) {
	if _, isNum := parseDecimalPrice(amountOrID); !isNum {
		return amountOrID, nil
	}
	wantRat, _ := parseDecimalPrice(amountOrID)
	q := fmt.Sprintf("/v1/subscriptions/%s/pricePoints?filter[territory]=%s&limit=200", url.PathEscape(subID), url.QueryEscape(territory))
	points, _, err := client.listAllRich(ctx, q)
	if err != nil {
		return "", err
	}
	for _, pt := range points {
		if got, ok := parseDecimalPrice(strAttr(pt, "customerPrice")); ok && got.Cmp(wantRat) == 0 {
			return pt.ID, nil
		}
	}
	return "", fmt.Errorf("no subscription price point for %s %s", territory, amountOrID)
}

func syncSubscriptionPricing(ctx context.Context, client *appStoreClient, subID string, sub resolvedSubscription, dryRun bool, report *appStoreProductsSyncReport) error {
	basePP := sub.Price.PricePoint
	if basePP == "" {
		var err error
		basePP, err = resolveSubscriptionPricePoint(ctx, client, subID, sub.Price.Territory, sub.Price.Amount)
		if err != nil {
			return err
		}
	}
	desired := map[string]string{sub.Price.Territory: basePP}

	// Equalize other territories from base territory price point.
	eqPoints, _, eqErr := client.listAllRich(ctx, fmt.Sprintf("/v1/subscriptionPricePoints/%s/equalizations?include=territory&limit=200", url.PathEscape(basePP)))
	if eqErr != nil && !isAppStoreNotFound(eqErr) {
		return eqErr
	}
	for _, pt := range eqPoints {
		if _, terr := pt.Relationships["territory"].singleID(); terr != "" && pt.ID != "" {
			desired[terr] = pt.ID
		}
	}
	// Apply explicit territory overrides on top of equalized prices.
	for _, terr := range sortedMapKeys(sub.Price.Overrides) {
		ppID, err := resolveSubscriptionPricePoint(ctx, client, subID, terr, sub.Price.Overrides[terr])
		if err != nil {
			return err
		}
		desired[terr] = ppID
	}

	// Read existing subscription prices.
	existingPrices, included, err := client.listAllRich(ctx, fmt.Sprintf("/v1/subscriptions/%s/prices?include=subscriptionPricePoint,territory&limit=200", url.PathEscape(subID)))
	if err != nil && !isAppStoreNotFound(err) {
		return err
	}
	ppTerr := map[string]string{}
	for _, inc := range included {
		if inc.Type == "subscriptionPricePoints" {
			if _, t := inc.Relationships["territory"].singleID(); t != "" {
				ppTerr[inc.ID] = t
			}
		}
	}
	curByTerr := map[string]string{}
	for _, p := range existingPrices {
		_, ppID := p.Relationships["subscriptionPricePoint"].singleID()
		_, terr := p.Relationships["territory"].singleID()
		if terr == "" {
			terr = ppTerr[ppID]
		}
		if terr != "" && ppID != "" {
			curByTerr[terr] = ppID
		}
	}

	resKey := "subscription:" + sub.ID + ":pricing"
	var changedTerrs []string
	for _, terr := range sortedMapKeys(desired) {
		if curByTerr[terr] != desired[terr] {
			changedTerrs = append(changedTerrs, terr)
		}
	}
	if len(changedTerrs) == 0 {
		report.record("unchanged", resKey, fmt.Sprintf("subscription prices unchanged (%d territory/territories)", len(desired)))
		return nil
	}

	if len(existingPrices) == 0 {
		report.record("create", resKey, fmt.Sprintf("set initial subscription prices (%d territory/territories, base %s=%s)", len(desired), sub.Price.Territory, firstNonEmpty(sub.Price.Amount, basePP)))
		if dryRun {
			return nil
		}
		// Apple requires initial subscription prices via PATCH /v1/subscriptions/{id} with inline subscriptionPrices.
		terrs := sortedMapKeys(desired)
		relData := make([]map[string]string, 0, len(terrs))
		incData := make([]map[string]any, 0, len(terrs))
		for i, terr := range terrs {
			inlineID := fmt.Sprintf("${price-%d}", i+1)
			relData = append(relData, map[string]string{"type": "subscriptionPrices", "id": inlineID})
			entry := map[string]any{
				"type": "subscriptionPrices",
				"id":   inlineID,
				"relationships": map[string]any{
					"subscriptionPricePoint": map[string]any{
						"data": map[string]string{"type": "subscriptionPricePoints", "id": desired[terr]},
					},
					"territory": map[string]any{
						"data": map[string]string{"type": "territories", "id": terr},
					},
				},
			}
			attrs := map[string]any{}
			if sub.Price.StartDate != "" {
				attrs["startDate"] = sub.Price.StartDate
			}
			if sub.Price.Preserved != nil {
				attrs["preserveCurrentPrice"] = *sub.Price.Preserved
			}
			if len(attrs) > 0 {
				entry["attributes"] = attrs
			}
			incData = append(incData, entry)
		}
		body := map[string]any{
			"data": map[string]any{
				"type": "subscriptions",
				"id":   subID,
				"relationships": map[string]any{
					"prices": map[string]any{
						"data": relData,
					},
				},
			},
			"included": incData,
		}
		return client.doJSON(ctx, http.MethodPatch, "/v1/subscriptions/"+url.PathEscape(subID), body, nil)
	}

	report.record("update", resKey, fmt.Sprintf("update subscription prices in %d territory/territories", len(changedTerrs)))
	if dryRun {
		return nil
	}
	for _, terr := range changedTerrs {
		attrs := map[string]any{}
		if sub.Price.StartDate != "" {
			attrs["startDate"] = sub.Price.StartDate
		}
		if sub.Price.Preserved != nil {
			attrs["preserveCurrentPrice"] = *sub.Price.Preserved
		}
		data := map[string]any{
			"type": "subscriptionPrices",
			"relationships": map[string]any{
				"subscription": map[string]any{
					"data": map[string]string{"type": "subscriptions", "id": subID},
				},
				"subscriptionPricePoint": map[string]any{
					"data": map[string]string{"type": "subscriptionPricePoints", "id": desired[terr]},
				},
				"territory": map[string]any{
					"data": map[string]string{"type": "territories", "id": terr},
				},
			},
		}
		if len(attrs) > 0 {
			data["attributes"] = attrs
		}
		if err := client.doJSON(ctx, http.MethodPost, "/v1/subscriptionPrices", map[string]any{"data": data}, nil); err != nil {
			return err
		}
	}
	return nil
}

func syncSubscriptionAvailability(ctx context.Context, client *appStoreClient, subID, productID string, avail resolvedAvailability, dryRun bool, report *appStoreProductsSyncReport) error {
	wantTerrs, err := resolveTerritoryList(ctx, client, avail)
	if err != nil {
		return err
	}
	resKey := "subscription:" + productID + ":availability"
	var cur ascRichSingleResponse
	err = client.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/subscriptions/%s/subscriptionAvailability?include=availableTerritories", url.PathEscape(subID)), nil, &cur)
	if err != nil && !isAppStoreNotFound(err) {
		return err
	}
	if err == nil && cur.Data != nil {
		curNew := richBoolAttr(*cur.Data, "availableInNewTerritories")
		curTerrs := extractTerritoryIDs(cur.Data.Relationships["availableTerritories"], cur.Included)
		if curNew == avail.AvailableInNewTerritories && slices.Equal(curTerrs, wantTerrs) {
			report.record("unchanged", resKey, fmt.Sprintf("subscription availability unchanged (%d territory/territories)", len(wantTerrs)))
			return nil
		}
	}
	action := "create"
	if cur.Data != nil {
		action = "update"
	}
	report.record(action, resKey, fmt.Sprintf("set subscription availability (%d territory/territories, new=%t)", len(wantTerrs), avail.AvailableInNewTerritories))
	if dryRun {
		return nil
	}
	relTerrs := make([]map[string]string, 0, len(wantTerrs))
	for _, t := range wantTerrs {
		relTerrs = append(relTerrs, map[string]string{"type": "territories", "id": t})
	}
	body := map[string]any{
		"data": map[string]any{
			"type": "subscriptionAvailabilities",
			"attributes": map[string]any{
				"availableInNewTerritories": avail.AvailableInNewTerritories,
			},
			"relationships": map[string]any{
				"subscription": map[string]any{
					"data": map[string]string{"type": "subscriptions", "id": subID},
				},
				"availableTerritories": map[string]any{
					"data": relTerrs,
				},
			},
		},
	}
	return client.doJSON(ctx, http.MethodPost, "/v1/subscriptionAvailabilities", body, nil)
}

func syncSubscriptionIntroOffers(ctx context.Context, client *appStoreClient, subID string, sub resolvedSubscription, dryRun bool, report *appStoreProductsSyncReport) error {
	existing, _, err := client.listAllRich(ctx, fmt.Sprintf("/v1/subscriptions/%s/introductoryOffers?include=territory,subscriptionPricePoint&limit=200", url.PathEscape(subID)))
	if err != nil && !isAppStoreNotFound(err) {
		return err
	}
	type introKey struct {
		mode      string
		duration  string
		periods   int
		territory string
		ppID      string
		startDate string
		endDate   string
	}
	have := map[introKey]bool{}
	for _, o := range existing {
		_, terr := o.Relationships["territory"].singleID()
		_, ppID := o.Relationships["subscriptionPricePoint"].singleID()
		have[introKey{
			mode:      strAttr(o, "offerMode"),
			duration:  strAttr(o, "duration"),
			periods:   intAttr(o, "numberOfPeriods"),
			territory: terr,
			ppID:      ppID,
			startDate: strAttr(o, "startDate"),
			endDate:   strAttr(o, "endDate"),
		}] = true
	}

	for i, offer := range sub.IntroductoryOffers {
		ppID := offer.PricePoint
		if offer.Mode != "FREE_TRIAL" && ppID == "" {
			terr := firstNonEmpty(offer.Territory, sub.Price.Territory)
			var err error
			ppID, err = resolveSubscriptionPricePoint(ctx, client, subID, terr, offer.Price)
			if err != nil {
				return err
			}
		}
		k := introKey{
			mode:      offer.Mode,
			duration:  offer.Duration,
			periods:   offer.NumberOfPeriods,
			territory: offer.Territory,
			ppID:      ppID,
			startDate: offer.StartDate,
			endDate:   offer.EndDate,
		}
		resKey := fmt.Sprintf("subscription:%s:intro_offer:%d", sub.ID, i)
		if have[k] {
			report.record("unchanged", resKey, fmt.Sprintf("introductory offer %s %s x%d unchanged", offer.Mode, offer.Duration, offer.NumberOfPeriods))
			continue
		}
		report.record("create", resKey, fmt.Sprintf("create introductory offer %s %s x%d", offer.Mode, offer.Duration, offer.NumberOfPeriods))
		if dryRun {
			continue
		}
		attrs := map[string]any{
			"offerMode":       offer.Mode,
			"duration":        offer.Duration,
			"numberOfPeriods": offer.NumberOfPeriods,
		}
		if offer.StartDate != "" {
			attrs["startDate"] = offer.StartDate
		}
		if offer.EndDate != "" {
			attrs["endDate"] = offer.EndDate
		}
		rels := map[string]any{
			"subscription": map[string]any{
				"data": map[string]string{"type": "subscriptions", "id": subID},
			},
		}
		if offer.Territory != "" {
			rels["territory"] = map[string]any{
				"data": map[string]string{"type": "territories", "id": offer.Territory},
			}
		}
		if ppID != "" {
			rels["subscriptionPricePoint"] = map[string]any{
				"data": map[string]string{"type": "subscriptionPricePoints", "id": ppID},
			}
		}
		body := map[string]any{
			"data": map[string]any{
				"type":          "subscriptionIntroductoryOffers",
				"attributes":    attrs,
				"relationships": rels,
			},
		}
		if err := client.doJSON(ctx, http.MethodPost, "/v1/subscriptionIntroductoryOffers", body, nil); err != nil {
			return err
		}
	}
	return nil
}

func syncSubscriptionPromoOffers(ctx context.Context, client *appStoreClient, subID string, sub resolvedSubscription, dryRun bool, report *appStoreProductsSyncReport) error {
	existing, _, err := client.listAllRich(ctx, fmt.Sprintf("/v1/subscriptions/%s/promotionalOffers?limit=200", url.PathEscape(subID)))
	if err != nil && !isAppStoreNotFound(err) {
		return err
	}
	byCode := map[string]ascRichResource{}
	for _, po := range existing {
		if c := strAttr(po, "offerCode"); c != "" {
			byCode[c] = po
		}
	}
	for _, want := range sub.PromotionalOffers {
		resKey := fmt.Sprintf("subscription:%s:promo_offer:%s", sub.ID, want.OfferCode)
		if _, ok := byCode[want.OfferCode]; ok {
			report.record("unchanged", resKey, fmt.Sprintf("promotional offer %q unchanged", want.OfferCode))
			continue
		}
		report.record("create", resKey, fmt.Sprintf("create promotional offer %q (%s %s x%d)", want.OfferCode, want.Mode, want.Duration, want.NumberOfPeriods))
		if dryRun {
			continue
		}
		priceRels := make([]map[string]string, 0, len(want.Prices))
		included := make([]map[string]any, 0, len(want.Prices))
		for idx, terr := range sortedMapKeys(want.Prices) {
			ppID, err := resolveSubscriptionPricePoint(ctx, client, subID, terr, want.Prices[terr])
			if err != nil {
				return err
			}
			inlineID := fmt.Sprintf("${promo-price-%d}", idx+1)
			priceRels = append(priceRels, map[string]string{"type": "subscriptionPromotionalOfferPrices", "id": inlineID})
			included = append(included, map[string]any{
				"type": "subscriptionPromotionalOfferPrices",
				"id":   inlineID,
				"relationships": map[string]any{
					"territory": map[string]any{
						"data": map[string]string{"type": "territories", "id": terr},
					},
					"subscriptionPricePoint": map[string]any{
						"data": map[string]string{"type": "subscriptionPricePoints", "id": ppID},
					},
				},
			})
		}
		rels := map[string]any{
			"subscription": map[string]any{
				"data": map[string]string{"type": "subscriptions", "id": subID},
			},
		}
		if len(priceRels) > 0 {
			rels["prices"] = map[string]any{"data": priceRels}
		}
		body := map[string]any{
			"data": map[string]any{
				"type": "subscriptionPromotionalOffers",
				"attributes": map[string]any{
					"name":            want.Name,
					"offerCode":       want.OfferCode,
					"offerMode":       want.Mode,
					"duration":        want.Duration,
					"numberOfPeriods": want.NumberOfPeriods,
				},
				"relationships": rels,
			},
		}
		if len(included) > 0 {
			body["included"] = included
		}
		if err := client.doJSON(ctx, http.MethodPost, "/v1/subscriptionPromotionalOffers", body, nil); err != nil {
			return err
		}
	}
	return nil
}

func syncSubscriptionOfferCodes(ctx context.Context, client *appStoreClient, subID string, sub resolvedSubscription, dryRun bool, report *appStoreProductsSyncReport) error {
	existing, _, err := client.listAllRich(ctx, fmt.Sprintf("/v1/subscriptions/%s/offerCodes?limit=200", url.PathEscape(subID)))
	if err != nil && !isAppStoreNotFound(err) {
		return err
	}
	byName := map[string]ascRichResource{}
	for _, oc := range existing {
		if n := strAttr(oc, "name"); n != "" {
			byName[n] = oc
		}
	}
	for _, want := range sub.OfferCodes {
		resKey := fmt.Sprintf("subscription:%s:offer_code:%s", sub.ID, want.Name)
		cur, ok := byName[want.Name]
		var codeID string
		if !ok {
			report.record("create", resKey, fmt.Sprintf("create subscription offer code %q", want.Name))
			if dryRun {
				continue
			}
			priceRels := make([]map[string]string, 0, len(want.Prices))
			included := make([]map[string]any, 0, len(want.Prices))
			for idx, terr := range sortedMapKeys(want.Prices) {
				ppID, err := resolveSubscriptionPricePoint(ctx, client, subID, terr, want.Prices[terr])
				if err != nil {
					return err
				}
				inlineID := fmt.Sprintf("${sub-offer-price-%d}", idx+1)
				priceRels = append(priceRels, map[string]string{"type": "subscriptionOfferCodePrices", "id": inlineID})
				included = append(included, map[string]any{
					"type": "subscriptionOfferCodePrices",
					"id":   inlineID,
					"relationships": map[string]any{
						"territory": map[string]any{
							"data": map[string]string{"type": "territories", "id": terr},
						},
						"subscriptionPricePoint": map[string]any{
							"data": map[string]string{"type": "subscriptionPricePoints", "id": ppID},
						},
					},
				})
			}
			rels := map[string]any{
				"subscription": map[string]any{
					"data": map[string]string{"type": "subscriptions", "id": subID},
				},
			}
			if len(priceRels) > 0 {
				rels["prices"] = map[string]any{"data": priceRels}
			}
			body := map[string]any{
				"data": map[string]any{
					"type": "subscriptionOfferCodes",
					"attributes": map[string]any{
						"name":                  want.Name,
						"customerEligibilities": want.CustomerEligibilities,
						"offerEligibility":      want.OfferEligibility,
						"duration":              want.Duration,
						"offerMode":             want.OfferMode,
						"numberOfPeriods":       want.NumberOfPeriods,
					},
					"relationships": rels,
				},
			}
			if len(included) > 0 {
				body["included"] = included
			}
			var created ascRichSingleResponse
			if err := client.doJSON(ctx, http.MethodPost, "/v1/subscriptionOfferCodes", body, &created); err != nil {
				return err
			}
			if created.Data != nil {
				codeID = created.Data.ID
			}
		} else {
			codeID = cur.ID
			if richBoolAttr(cur, "active") != want.Active {
				report.record("update", resKey, fmt.Sprintf("set subscription offer code %q active=%t", want.Name, want.Active))
				if !dryRun {
					body := map[string]any{
						"data": map[string]any{
							"type":       "subscriptionOfferCodes",
							"id":         codeID,
							"attributes": map[string]any{"active": want.Active},
						},
					}
					if err := client.doJSON(ctx, http.MethodPatch, "/v1/subscriptionOfferCodes/"+url.PathEscape(codeID), body, nil); err != nil {
						return err
					}
				}
			} else {
				report.record("unchanged", resKey, fmt.Sprintf("subscription offer code %q unchanged", want.Name))
			}
		}
		if codeID != "" {
			if err := syncOfferCodeBatches(ctx, client, resKey, "subscriptionOfferCodes", codeID,
				fmt.Sprintf("/v1/subscriptionOfferCodes/%s/customCodes", url.PathEscape(codeID)),
				"/v1/subscriptionOfferCodeCustomCodes", "subscriptionOfferCodeCustomCodes",
				fmt.Sprintf("/v1/subscriptionOfferCodes/%s/oneTimeUseCodes", url.PathEscape(codeID)),
				"/v1/subscriptionOfferCodeOneTimeUseCodes", "subscriptionOfferCodeOneTimeUseCodes",
				want.CustomCodes, want.OneTimeUseCodes, dryRun, report); err != nil {
				return err
			}
		}
	}
	return nil
}

// syncProductsReviewSubmission submits new or unsubmitted IAPs and subscriptions
// via App Store Connect's inAppPurchaseSubmissions and subscriptionSubmissions
// endpoints. Already submitted or approved items are skipped by the caller.
func syncProductsReviewSubmission(
	ctx context.Context,
	client *appStoreClient,
	_ string, _ string, _ string,
	iaps []appStoreProductState,
	subs []appStoreProductState,
	dryRun bool,
	report *appStoreProductsSyncReport,
) error {
	for _, p := range iaps {
		resKey := "review_submission:" + p.ProductID
		report.record("create", resKey, fmt.Sprintf("submit product %s for review", p.ProductID))
		if dryRun || p.ID == "" {
			continue
		}
		body := map[string]any{
			"data": map[string]any{
				"type": "inAppPurchaseSubmissions",
				"relationships": map[string]any{
					"inAppPurchaseV2": map[string]any{
						"data": map[string]string{"type": "inAppPurchases", "id": p.ID},
					},
				},
			},
		}
		var created ascRichSingleResponse
		if err := client.doJSON(ctx, http.MethodPost, "/v1/inAppPurchaseSubmissions", body, &created); err != nil {
			return fmt.Errorf("submit product %s: %w", p.ProductID, err)
		}
		subID := p.ID
		if created.Data != nil && created.Data.ID != "" {
			subID = created.Data.ID
		}
		report.SubmittedItems = append(report.SubmittedItems, "inAppPurchaseSubmission:"+subID)
	}

	for _, s := range subs {
		resKey := "review_submission:" + s.ProductID
		report.record("create", resKey, fmt.Sprintf("submit subscription %s for review", s.ProductID))
		if dryRun || s.ID == "" {
			continue
		}
		body := map[string]any{
			"data": map[string]any{
				"type": "subscriptionSubmissions",
				"relationships": map[string]any{
					"subscription": map[string]any{
						"data": map[string]string{"type": "subscriptions", "id": s.ID},
					},
				},
			},
		}
		var created ascRichSingleResponse
		if err := client.doJSON(ctx, http.MethodPost, "/v1/subscriptionSubmissions", body, &created); err != nil {
			return fmt.Errorf("submit subscription %s: %w", s.ProductID, err)
		}
		subID := s.ID
		if created.Data != nil && created.Data.ID != "" {
			subID = created.Data.ID
		}
		report.SubmittedItems = append(report.SubmittedItems, "subscriptionSubmission:"+subID)
	}

	return nil
}

func printProductsSyncReport(cat *resolvedProductsCatalog, rep *appStoreProductsSyncReport) {
	if rep.DryRun {
		for _, ch := range rep.Changes {
			switch ch.Action {
			case "create":
				detail("+ %s: %s", ch.Resource, ch.Summary)
			case "update":
				detail("~ %s: %s", ch.Resource, ch.Summary)
			case "unchanged":
				detail("= %s: %s", ch.Resource, ch.Summary)
			}
		}
		if rep.Offline {
			done("validated %d product(s) and %d subscription group(s) offline (%s)", len(cat.Products), len(cat.SubscriptionGroups), rel(cat.File))
		} else {
			done("dry-run complete for %d product(s) and %d subscription group(s) (%s)", len(cat.Products), len(cat.SubscriptionGroups), rel(cat.File))
		}
		return
	}
	var creates, updates int
	for _, ch := range rep.Changes {
		switch ch.Action {
		case "create":
			creates++
		case "update":
			updates++
		}
	}
	for _, st := range rep.States {
		stateLabel := st.State
		if stateLabel == "" {
			stateLabel = "UNKNOWN"
		}
		event("%s %s: review state %s", st.Kind, st.ProductID, stateLabel)
	}
	if rep.ReviewSubmissionID != "" && len(rep.SubmittedItems) > 0 {
		event("included %d item(s) in App Store review submission %s", len(rep.SubmittedItems), rep.ReviewSubmissionID)
	}
	done("synced %d product(s) and %d subscription group(s) to App Store Connect (%d created, %d updated)",
		len(cat.Products), len(cat.SubscriptionGroups), creates, updates)
}

// buildStoreKitConfiguration builds an Xcode StoreKit Configuration v3 JSON document
// from a validated products catalog, matching SKTestSession's simulator format.
func buildStoreKitConfiguration(cat *resolvedProductsCatalog) (map[string]any, error) {
	if err := cat.validate(); err != nil {
		return nil, err
	}
	products := make([]any, 0, len(cat.Products))
	nonRenewing := make([]any, 0)
	for _, prod := range cat.Products {
		locs := make([]any, 0, len(prod.Localizations))
		for _, locale := range sortedMapKeys(prod.Localizations) {
			l := prod.Localizations[locale]
			locs = append(locs, map[string]any{
				"description": l.Description,
				"displayName": l.Name,
				"locale":      storeKitLocale(locale),
			})
		}
		displayPrice := prod.Price.Amount
		if displayPrice == "" {
			displayPrice = "0.00"
		}
		entry := map[string]any{
			"displayPrice":    displayPrice,
			"familyShareable": prod.FamilySharable,
			"internalID":      deterministicInternalID("product:" + prod.ID),
			"localizations":   locs,
			"productID":       prod.ID,
			"referenceName":   prod.ReferenceName,
			"type":            storeKitProductType(prod.Type),
		}
		if prod.Type == "NON_RENEWING_SUBSCRIPTION" {
			nonRenewing = append(nonRenewing, entry)
		} else {
			products = append(products, entry)
		}
	}

	groups := make([]any, 0, len(cat.SubscriptionGroups))
	for _, grp := range cat.SubscriptionGroups {
		groupID := deterministicInternalID("group:" + grp.ReferenceName)
		grpLocs := make([]any, 0, len(grp.Localizations))
		for _, locale := range sortedMapKeys(grp.Localizations) {
			l := grp.Localizations[locale]
			m := map[string]any{
				"displayName": l.Name,
				"locale":      storeKitLocale(locale),
			}
			if l.CustomAppName != "" {
				m["customAppName"] = l.CustomAppName
			}
			grpLocs = append(grpLocs, m)
		}
		subs := make([]any, 0, len(grp.Subscriptions))
		for _, sub := range grp.Subscriptions {
			subLocs := make([]any, 0, len(sub.Localizations))
			for _, locale := range sortedMapKeys(sub.Localizations) {
				l := sub.Localizations[locale]
				subLocs = append(subLocs, map[string]any{
					"description": l.Description,
					"displayName": l.Name,
					"locale":      storeKitLocale(locale),
				})
			}
			displayPrice := sub.Price.Amount
			if displayPrice == "" {
				displayPrice = "0.00"
			}
			subEntry := map[string]any{
				"adHocOffers":                 []any{},
				"codeOffers":                  buildStoreKitCodeOffers(sub),
				"displayPrice":                displayPrice,
				"familyShareable":             sub.FamilySharable,
				"groupNumber":                 sub.GroupLevel,
				"internalID":                  deterministicInternalID("sub:" + sub.ID),
				"localizations":               subLocs,
				"productID":                   sub.ID,
				"recurringSubscriptionPeriod": storeKitISO8601Period(sub.Period),
				"referenceName":               sub.ReferenceName,
				"subscriptionGroupID":         groupID,
				"type":                        "RecurringSubscription",
			}
			if len(sub.IntroductoryOffers) > 0 {
				io := sub.IntroductoryOffers[0]
				intro := map[string]any{
					"internalID":         deterministicInternalID("intro:" + sub.ID),
					"numberOfPeriods":    io.NumberOfPeriods,
					"paymentMode":        storeKitPaymentMode(io.Mode),
					"subscriptionPeriod": storeKitISO8601Duration(io.Duration),
				}
				if io.Mode != "FREE_TRIAL" && io.Price != "" {
					intro["displayPrice"] = io.Price
				}
				subEntry["introductoryOffer"] = intro
			}
			if len(sub.PromotionalOffers) > 0 {
				promos := make([]any, 0, len(sub.PromotionalOffers))
				for _, po := range sub.PromotionalOffers {
					pm := map[string]any{
						"internalID":         deterministicInternalID("promo:" + sub.ID + ":" + po.OfferCode),
						"numberOfPeriods":    po.NumberOfPeriods,
						"offerID":            po.OfferCode,
						"paymentMode":        storeKitPaymentMode(po.Mode),
						"referenceName":      po.Name,
						"subscriptionPeriod": storeKitISO8601Duration(po.Duration),
					}
					if p := po.Prices[sub.Price.Territory]; p != "" {
						pm["displayPrice"] = p
					}
					promos = append(promos, pm)
				}
				subEntry["adHocOffers"] = promos
			}
			subs = append(subs, subEntry)
		}
		groups = append(groups, map[string]any{
			"id":            groupID,
			"localizations": grpLocs,
			"name":          grp.ReferenceName,
			"subscriptions": subs,
		})
	}

	return map[string]any{
		"identifier":               deterministicUUID("storekit:" + firstNonEmpty(cat.BundleID, cat.AppID, cat.File)),
		"nonRenewingSubscriptions": nonRenewing,
		"products":                 products,
		"settings": map[string]any{
			"_applicationInternalID":   deterministicInternalID("app:" + firstNonEmpty(cat.BundleID, cat.AppID)),
			"_failTransactionsEnabled": false,
			"_locale":                  storeKitLocale(cat.PrimaryLocale),
			"_storefront":              cat.BaseTerritory,
			"_storeKitErrors":          []any{},
		},
		"subscriptionGroups": groups,
		"version": map[string]any{
			"major": 3,
			"minor": 0,
		},
	}, nil
}

func buildStoreKitCodeOffers(sub resolvedSubscription) []any {
	out := make([]any, 0, len(sub.OfferCodes))
	for _, oc := range sub.OfferCodes {
		eligs := make([]string, len(oc.CustomerEligibilities))
		for i, e := range oc.CustomerEligibilities {
			eligs[i] = strings.ToLower(e)
		}
		entry := map[string]any{
			"displayPrice":       oc.Prices[sub.Price.Territory],
			"eligibility":        eligs,
			"internalID":         deterministicInternalID("code:" + sub.ID + ":" + oc.Name),
			"isStackable":        oc.OfferEligibility == "STACK_WITH_INTRO_OFFERS",
			"numberOfPeriods":    oc.NumberOfPeriods,
			"paymentMode":        storeKitPaymentMode(oc.OfferMode),
			"referenceName":      oc.Name,
			"subscriptionPeriod": storeKitISO8601Duration(oc.Duration),
		}
		out = append(out, entry)
	}
	return out
}

func storeKitLocale(ascLocale string) string {
	return strings.ReplaceAll(ascLocale, "-", "_")
}

func storeKitProductType(ascType string) string {
	switch ascType {
	case "CONSUMABLE":
		return "Consumable"
	case "NON_CONSUMABLE":
		return "NonConsumable"
	case "NON_RENEWING_SUBSCRIPTION":
		return "NonRenewingSubscription"
	default:
		return ascType
	}
}

func storeKitPaymentMode(ascMode string) string {
	switch ascMode {
	case "FREE_TRIAL":
		return "free"
	case "PAY_AS_YOU_GO":
		return "payAsYouGo"
	case "PAY_UP_FRONT":
		return "payUpFront"
	default:
		return "none"
	}
}

func storeKitISO8601Period(period string) string {
	switch period {
	case "ONE_WEEK":
		return "P1W"
	case "ONE_MONTH":
		return "P1M"
	case "TWO_MONTHS":
		return "P2M"
	case "THREE_MONTHS":
		return "P3M"
	case "SIX_MONTHS":
		return "P6M"
	case "ONE_YEAR":
		return "P1Y"
	default:
		return period
	}
}

func storeKitISO8601Duration(dur string) string {
	switch dur {
	case "THREE_DAYS":
		return "P3D"
	case "ONE_WEEK":
		return "P1W"
	case "TWO_WEEKS":
		return "P2W"
	default:
		return storeKitISO8601Period(dur)
	}
}

func deterministicInternalID(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	// 8-digit hex uppercase matching Xcode's StoreKit internalID convention.
	return strings.ToUpper(hex.EncodeToString(sum[:4]))
}

func deterministicUUID(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	b := sum[:16]
	b[6] = (b[6] & 0x0f) | 0x50
	b[8] = (b[8] & 0x3f) | 0x80
	return strings.ToUpper(fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]))
}

func writeStoreKitConfiguration(cat *resolvedProductsCatalog, outPath string) error {
	doc, err := buildStoreKitConfiguration(cat)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(outPath, buf.Bytes(), 0o644)
}
