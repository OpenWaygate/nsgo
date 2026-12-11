// App Store Connect territory availability, price schedules and pre-orders.
//
// Portions of the App Store Connect availability, price-point, price-schedule
// and pre-order workflows are adapted from rorkai/App-Store-Connect-CLI
// (https://github.com/rorkai/App-Store-Connect-CLI), licensed under the MIT
// License (Copyright (c) 2026 Rudrank Riyam; full text in NOTICE).
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	appStorePricingDateLayout  = "2006-01-02"
	googlePlayPricingRejectMsg = "Google Play's API does not set a paid app's price or countries (only in-app products); configure them in Google Play Console"
)

// rejectedYAMLField accepts any YAML value so validation can emit a specific
// rejection error instead of a generic unknown-field error.
type rejectedYAMLField struct {
	Set bool
}

func (r *rejectedYAMLField) UnmarshalYAML(*yaml.Node) error {
	r.Set = true
	return nil
}

// appStorePricingConfig holds the parsed store/app_store/pricing.yaml file.
type appStorePricingConfig struct {
	Path                      string
	Version                   int                     `yaml:"version"`
	Territories               appStoreTerritoryList   `yaml:"territories"`
	AvailableInNewTerritories *bool                   `yaml:"available_in_new_territories"`
	BaseTerritory             string                  `yaml:"base_territory"`
	Price                     storePriceSpec          `yaml:"price"`
	PricePoint                string                  `yaml:"price_point"`
	Schedule                  []appStorePriceChange   `yaml:"schedule"`
	PreOrder                  *appStorePreOrderConfig `yaml:"pre_order"`
	GooglePlay                rejectedYAMLField       `yaml:"google_play"`
}

// appStoreTerritoryList accepts either "all" or a YAML sequence of territory codes.
type appStoreTerritoryList struct {
	All    bool
	Values []string
	Raw    []string
	Set    bool
}

func (t *appStoreTerritoryList) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		var s string
		if err := node.Decode(&s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if strings.EqualFold(s, "all") {
			t.All = true
			t.Set = true
			return nil
		}
		return fmt.Errorf("territories must be \"all\" or a list of territory codes (got %q)", s)
	case yaml.SequenceNode:
		var list []string
		if err := node.Decode(&list); err != nil {
			return err
		}
		t.Raw = list
		t.Set = true
		return nil
	default:
		return errors.New("territories must be \"all\" or a list of territory codes")
	}
}

// storePriceSpec accepts "free", "0", or a non-negative decimal customer price.
type storePriceSpec struct {
	Raw    string
	Free   bool
	Amount float64
	Set    bool
}

func (p *storePriceSpec) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode {
		return errors.New("price must be \"free\" or a non-negative number")
	}
	raw := strings.TrimSpace(node.Value)
	if raw == "" {
		return errors.New("price must not be empty")
	}
	p.Raw = raw
	p.Set = true
	if strings.EqualFold(raw, "free") {
		p.Free = true
		p.Amount = 0
		return nil
	}
	v, err := parseFinitePrice(raw)
	if err != nil {
		return fmt.Errorf("price %q must be \"free\" or a finite non-negative number", raw)
	}
	if v < 0 {
		return fmt.Errorf("price %q must not be negative", raw)
	}
	p.Amount = v
	p.Free = v == 0
	return nil
}

type appStorePriceChange struct {
	StartDate  string         `yaml:"start_date"`
	EndDate    string         `yaml:"end_date"`
	Price      storePriceSpec `yaml:"price"`
	PricePoint string         `yaml:"price_point"`
}

type appStorePreOrderConfig struct {
	Enabled     *bool                                `yaml:"enabled"`
	ReleaseDate string                               `yaml:"release_date"`
	Territories map[string]appStoreTerritoryPreOrder `yaml:"territories"`
}

type appStoreTerritoryPreOrder struct {
	Enabled     *bool  `yaml:"enabled"`
	ReleaseDate string `yaml:"release_date"`
}

func loadAppStorePricing(path string) (*appStorePricingConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", rel(path), err)
	}
	var cfg appStorePricingConfig
	if err := decodeStrictYAML(data, &cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", rel(path), err)
	}
	cfg.Path = path
	if cfg.Version != storeListingSchemaVersion {
		return nil, fmt.Errorf("%s: version must be %d (got %d)", rel(path), storeListingSchemaVersion, cfg.Version)
	}
	return &cfg, nil
}

func (c *appStorePricingConfig) hasAvailability() bool {
	return c.Territories.Set || c.AvailableInNewTerritories != nil || c.PreOrder != nil
}

func (c *appStorePricingConfig) hasPricing() bool {
	return strings.TrimSpace(c.BaseTerritory) != "" || c.Price.Set || strings.TrimSpace(c.PricePoint) != "" || len(c.Schedule) > 0
}

func (c *appStorePricingConfig) validate(errs *[]string) {
	prefix := "app_store/pricing.yaml"
	addErr := func(format string, args ...any) {
		*errs = append(*errs, fmt.Sprintf(format, args...))
	}

	if c.GooglePlay.Set {
		addErr("%s: google_play: %s", prefix, googlePlayPricingRejectMsg)
	}

	hasAvail := c.hasAvailability()
	hasPrice := c.hasPricing()
	if !hasAvail && !hasPrice {
		addErr("%s: must configure territories, price or pre_order", prefix)
		return
	}

	// Validate and normalize territories.
	selectedSet := map[string]bool{}
	if c.Territories.Set && !c.Territories.All {
		if len(c.Territories.Raw) == 0 {
			addErr("%s: territories list must not be empty", prefix)
		}
		normalized := make([]string, 0, len(c.Territories.Raw))
		for i, raw := range c.Territories.Raw {
			code, err := normalizeAppStoreTerritory(raw)
			if err != nil {
				addErr("%s: territories[%d]: %v", prefix, i, err)
				continue
			}
			if selectedSet[code] {
				addErr("%s: territories[%d]: duplicate territory %s", prefix, i, code)
				continue
			}
			selectedSet[code] = true
			normalized = append(normalized, code)
		}
		slices.Sort(normalized)
		c.Territories.Values = normalized
	}
	if c.AvailableInNewTerritories != nil && !c.Territories.Set {
		addErr("%s: available_in_new_territories requires territories", prefix)
	}

	// Validate pre-order settings.
	if c.PreOrder != nil {
		po := c.PreOrder
		if !c.Territories.Set {
			addErr("%s: pre_order requires territories", prefix)
		}
		topDate := strings.TrimSpace(po.ReleaseDate)
		if topDate != "" {
			if _, ok := parseAppPriceDate(topDate); !ok {
				addErr("%s: pre_order.release_date %q must be in YYYY-MM-DD format", prefix, po.ReleaseDate)
			}
		}
		if po.Enabled == nil && topDate == "" && len(po.Territories) == 0 {
			addErr("%s: pre_order must set enabled, release_date or territories", prefix)
		}
		if po.Enabled != nil {
			if *po.Enabled && topDate == "" {
				addErr("%s: pre_order.release_date is required when pre_order.enabled is true", prefix)
			}
			if !*po.Enabled && topDate != "" {
				addErr("%s: pre_order.release_date cannot be set when pre_order.enabled is false", prefix)
			}
		}
		if len(po.Territories) > 0 {
			normalizedPO := make(map[string]appStoreTerritoryPreOrder, len(po.Territories))
			for _, rawKey := range sortedMapKeys(po.Territories) {
				entry := po.Territories[rawKey]
				code, err := normalizeAppStoreTerritory(rawKey)
				if err != nil {
					addErr("%s: pre_order.territories[%q]: %v", prefix, rawKey, err)
					continue
				}
				if _, dup := normalizedPO[code]; dup {
					addErr("%s: pre_order.territories[%q]: duplicate territory %s", prefix, rawKey, code)
					continue
				}
				entryDate := strings.TrimSpace(entry.ReleaseDate)
				if entryDate != "" {
					if _, ok := parseAppPriceDate(entryDate); !ok {
						addErr("%s: pre_order.territories[%s].release_date %q must be in YYYY-MM-DD format", prefix, code, entry.ReleaseDate)
					}
				}
				if entry.Enabled == nil && entryDate == "" {
					addErr("%s: pre_order.territories[%s] must set enabled or release_date", prefix, code)
					continue
				}
				enabled := entryDate != ""
				if entry.Enabled != nil {
					enabled = *entry.Enabled
				}
				if enabled {
					effDate := cmp.Or(entryDate, topDate)
					if effDate == "" {
						addErr("%s: pre_order.territories[%s].release_date is required when enabled is true", prefix, code)
					}
					if c.Territories.Set && !c.Territories.All && !selectedSet[code] {
						addErr("%s: pre_order.territories[%s] must be listed in territories", prefix, code)
					}
				} else if entryDate != "" {
					addErr("%s: pre_order.territories[%s].release_date cannot be set when enabled is false", prefix, code)
				}
				entry.ReleaseDate = entryDate
				normalizedPO[code] = entry
			}
			po.Territories = normalizedPO
		}
		po.ReleaseDate = topDate
	}

	// Validate pricing and scheduled changes.
	if hasPrice {
		baseRaw := strings.TrimSpace(c.BaseTerritory)
		if baseRaw == "" {
			addErr("%s: base_territory is required when configuring price", prefix)
		} else if code, err := normalizeAppStoreTerritory(baseRaw); err != nil {
			addErr("%s: base_territory: %v", prefix, err)
		} else {
			c.BaseTerritory = code
		}

		c.PricePoint = strings.TrimSpace(c.PricePoint)
		if c.Price.Set && c.PricePoint != "" {
			addErr("%s: price and price_point are mutually exclusive", prefix)
		}
		if !c.Price.Set && c.PricePoint == "" {
			addErr("%s: price or price_point is required", prefix)
		}

		type schedSpan struct {
			idx   int
			start string
			end   string
		}
		spans := make([]schedSpan, 0, len(c.Schedule))
		for i := range c.Schedule {
			ch := &c.Schedule[i]
			ch.StartDate = strings.TrimSpace(ch.StartDate)
			ch.EndDate = strings.TrimSpace(ch.EndDate)
			ch.PricePoint = strings.TrimSpace(ch.PricePoint)
			if ch.StartDate == "" {
				addErr("%s: schedule[%d].start_date is required", prefix, i)
			} else if _, ok := parseAppPriceDate(ch.StartDate); !ok {
				addErr("%s: schedule[%d].start_date %q must be in YYYY-MM-DD format", prefix, i, ch.StartDate)
			}
			if ch.EndDate != "" {
				if _, ok := parseAppPriceDate(ch.EndDate); !ok {
					addErr("%s: schedule[%d].end_date %q must be in YYYY-MM-DD format", prefix, i, ch.EndDate)
				} else if ch.StartDate != "" && ch.EndDate <= ch.StartDate {
					addErr("%s: schedule[%d].end_date (%s) must be after start_date (%s)", prefix, i, ch.EndDate, ch.StartDate)
				}
			}
			if ch.Price.Set && ch.PricePoint != "" {
				addErr("%s: schedule[%d]: price and price_point are mutually exclusive", prefix, i)
			}
			if !ch.Price.Set && ch.PricePoint == "" {
				addErr("%s: schedule[%d]: price or price_point is required", prefix, i)
			}
			if ch.StartDate != "" {
				spans = append(spans, schedSpan{idx: i, start: ch.StartDate, end: ch.EndDate})
			}
		}
		slices.SortFunc(spans, func(a, b schedSpan) int {
			return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(a.idx, b.idx))
		})
		for i := 1; i < len(spans); i++ {
			prev, cur := spans[i-1], spans[i]
			if cur.start == prev.start {
				addErr("%s: schedule[%d] and schedule[%d] share start_date %s", prefix, prev.idx, cur.idx, cur.start)
			} else if prev.end != "" && cur.start < prev.end {
				addErr("%s: schedule[%d] (%s..%s) overlaps schedule[%d] (%s)", prefix, prev.idx, prev.start, prev.end, cur.idx, cur.start)
			}
		}
	}
}

func (c *appStorePricingConfig) desiredPreOrder(territoryID string) (managed bool, enabled bool, releaseDate string) {
	if c.PreOrder == nil {
		return false, false, ""
	}
	po := c.PreOrder
	if entry, ok := po.Territories[territoryID]; ok {
		en := entry.ReleaseDate != ""
		if entry.Enabled != nil {
			en = *entry.Enabled
		}
		if !en {
			return true, false, ""
		}
		date := entry.ReleaseDate
		if date == "" {
			date = po.ReleaseDate
		}
		return true, true, date
	}
	if po.Enabled == nil && po.ReleaseDate == "" {
		return false, false, ""
	}
	en := po.ReleaseDate != ""
	if po.Enabled != nil {
		en = *po.Enabled
	}
	if !en {
		return true, false, ""
	}
	return true, true, po.ReleaseDate
}

// --- App Store Connect API models and pagination ---

type ascJSONResource struct {
	Type          string                 `json:"type"`
	ID            string                 `json:"id"`
	Attributes    map[string]any         `json:"attributes,omitempty"`
	Relationships map[string]ascRelation `json:"relationships,omitempty"`
}

type ascRelation struct {
	Data json.RawMessage `json:"data"`
}

type ascPagedResponse struct {
	Data     []ascJSONResource `json:"data"`
	Included []ascJSONResource `json:"included"`
	Links    struct {
		Next string `json:"next"`
	} `json:"links"`
}

type ascSingleFullResponse struct {
	Data     ascJSONResource   `json:"data"`
	Included []ascJSONResource `json:"included"`
}

func relationSingleID(rels map[string]ascRelation, name string) string {
	rel, ok := rels[name]
	if !ok || len(rel.Data) == 0 {
		return ""
	}
	var ref struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rel.Data, &ref); err != nil {
		return ""
	}
	return strings.TrimSpace(ref.ID)
}

func (c *appStoreClient) nextPath(nextURL string) (string, error) {
	nextURL = strings.TrimSpace(nextURL)
	if nextURL == "" {
		return "", nil
	}
	if strings.HasPrefix(nextURL, "/") {
		return nextURL, nil
	}
	u, err := url.Parse(nextURL)
	if err != nil {
		return "", fmt.Errorf("invalid pagination link %q: %w", nextURL, err)
	}
	base, err := url.Parse(c.base())
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(u.Scheme, base.Scheme) || !strings.EqualFold(u.Host, base.Host) {
		return "", fmt.Errorf("refusing pagination link to another host %q", u.Host)
	}
	return u.RequestURI(), nil
}

func (c *appStoreClient) getAllPages(ctx context.Context, firstPath string) ([]ascJSONResource, []ascJSONResource, error) {
	var allData []ascJSONResource
	var allIncluded []ascJSONResource
	seen := map[string]bool{}
	path := firstPath
	for path != "" {
		if seen[path] {
			return nil, nil, fmt.Errorf("App Store Connect pagination loop at %s", path)
		}
		seen[path] = true
		var page ascPagedResponse
		if err := c.doJSON(ctx, http.MethodGet, path, nil, &page); err != nil {
			return nil, nil, err
		}
		allData = append(allData, page.Data...)
		allIncluded = append(allIncluded, page.Included...)
		next, err := c.nextPath(page.Links.Next)
		if err != nil {
			return nil, nil, err
		}
		path = next
	}
	return allData, allIncluded, nil
}

// --- ASC Availability, Price Points and Schedule Reads ---

type ascTerritoryCatalog struct {
	IDs        []string
	Currencies map[string]string
}

func (c *appStoreClient) listTerritories(ctx context.Context) (*ascTerritoryCatalog, error) {
	data, _, err := c.getAllPages(ctx, "/v1/territories?fields[territories]=currency&limit=200")
	if err != nil {
		return nil, err
	}
	cat := &ascTerritoryCatalog{
		IDs:        make([]string, 0, len(data)),
		Currencies: make(map[string]string, len(data)),
	}
	seen := map[string]bool{}
	for _, item := range data {
		id := strings.ToUpper(strings.TrimSpace(item.ID))
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		cat.IDs = append(cat.IDs, id)
		if cur, _ := item.Attributes["currency"].(string); cur != "" {
			cat.Currencies[id] = strings.TrimSpace(cur)
		}
	}
	slices.Sort(cat.IDs)
	return cat, nil
}

type ascAppAvailability struct {
	ID                        string
	AvailableInNewTerritories bool
}

func (c *appStoreClient) getAppAvailability(ctx context.Context, appID string) (*ascAppAvailability, bool, error) {
	var resp ascSingleFullResponse
	path := fmt.Sprintf("/v1/apps/%s/appAvailabilityV2", url.PathEscape(appID))
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		if isAppStoreNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if strings.TrimSpace(resp.Data.ID) == "" {
		return nil, false, nil
	}
	availNew, _ := resp.Data.Attributes["availableInNewTerritories"].(bool)
	return &ascAppAvailability{
		ID:                        strings.TrimSpace(resp.Data.ID),
		AvailableInNewTerritories: availNew,
	}, true, nil
}

type ascTerritoryAvailability struct {
	ID              string
	TerritoryID     string
	Available       bool
	PreOrderEnabled bool
	ReleaseDate     string
}

func (c *appStoreClient) listTerritoryAvailabilities(ctx context.Context, availabilityID string) ([]ascTerritoryAvailability, error) {
	q := url.Values{
		"fields[territoryAvailabilities]": {"available,releaseDate,preOrderEnabled,preOrderPublishDate,contentStatuses,territory"},
		"include":                         {"territory"},
		"limit":                           {"200"},
	}
	path := fmt.Sprintf("/v2/appAvailabilities/%s/territoryAvailabilities?%s", url.PathEscape(availabilityID), q.Encode())
	data, _, err := c.getAllPages(ctx, path)
	if err != nil {
		return nil, err
	}
	out := make([]ascTerritoryAvailability, 0, len(data))
	for _, item := range data {
		terrID := strings.ToUpper(relationSingleID(item.Relationships, "territory"))
		if terrID == "" {
			continue
		}
		avail, _ := item.Attributes["available"].(bool)
		preOrder, _ := item.Attributes["preOrderEnabled"].(bool)
		relDate, _ := item.Attributes["releaseDate"].(string)
		out = append(out, ascTerritoryAvailability{
			ID:              strings.TrimSpace(item.ID),
			TerritoryID:     terrID,
			Available:       avail,
			PreOrderEnabled: preOrder,
			ReleaseDate:     strings.TrimSpace(relDate),
		})
	}
	slices.SortFunc(out, func(a, b ascTerritoryAvailability) int { return cmp.Compare(a.TerritoryID, b.TerritoryID) })
	return out, nil
}

type ascPricePoint struct {
	ID            string
	TerritoryID   string
	CustomerPrice string
	Proceeds      string
	Currency      string
	Amount        float64
	HasAmount     bool
}

func (c *appStoreClient) listAppPricePoints(ctx context.Context, appID, territory string) ([]ascPricePoint, error) {
	q := url.Values{
		"filter[territory]":      {territory},
		"fields[appPricePoints]": {"customerPrice,proceeds,territory"},
		"fields[territories]":    {"currency"},
		"include":                {"territory"},
		"limit":                  {"200"},
	}
	path := fmt.Sprintf("/v1/apps/%s/appPricePoints?%s", url.PathEscape(appID), q.Encode())
	data, included, err := c.getAllPages(ctx, path)
	if err != nil {
		return nil, err
	}
	return decodeASCPricePoints(data, included, territory), nil
}

func (c *appStoreClient) listPricePointEqualizations(ctx context.Context, pricePointID string) ([]ascPricePoint, error) {
	q := url.Values{
		"fields[appPricePoints]": {"customerPrice,proceeds,territory"},
		"fields[territories]":    {"currency"},
		"include":                {"territory"},
		"limit":                  {"200"},
	}
	path := fmt.Sprintf("/v3/appPricePoints/%s/equalizations?%s", url.PathEscape(pricePointID), q.Encode())
	data, included, err := c.getAllPages(ctx, path)
	if err != nil {
		return nil, err
	}
	return decodeASCPricePoints(data, included, ""), nil
}

func decodeASCPricePoints(data, included []ascJSONResource, fallbackTerritory string) []ascPricePoint {
	currencies := map[string]string{}
	for _, inc := range included {
		if inc.Type == "territories" {
			id := strings.ToUpper(strings.TrimSpace(inc.ID))
			if cur, _ := inc.Attributes["currency"].(string); id != "" && cur != "" {
				currencies[id] = strings.TrimSpace(cur)
			}
		}
	}
	out := make([]ascPricePoint, 0, len(data))
	for _, item := range data {
		terrID := strings.ToUpper(relationSingleID(item.Relationships, "territory"))
		if terrID == "" {
			terrID = strings.ToUpper(fallbackTerritory)
		}
		customerPrice, _ := item.Attributes["customerPrice"].(string)
		proceeds, _ := item.Attributes["proceeds"].(string)
		customerPrice = strings.TrimSpace(customerPrice)
		proceeds = strings.TrimSpace(proceeds)
		pt := ascPricePoint{
			ID:            strings.TrimSpace(item.ID),
			TerritoryID:   terrID,
			CustomerPrice: customerPrice,
			Proceeds:      proceeds,
			Currency:      currencies[terrID],
		}
		if v, err := parseFinitePrice(customerPrice); err == nil {
			pt.Amount = v
			pt.HasAmount = true
		}
		out = append(out, pt)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TerritoryID != out[j].TerritoryID {
			return out[i].TerritoryID < out[j].TerritoryID
		}
		if out[i].HasAmount && out[j].HasAmount && out[i].Amount != out[j].Amount {
			return out[i].Amount < out[j].Amount
		}
		return out[i].ID < out[j].ID
	})
	return out
}

type appStoreManualPrice struct {
	TerritoryID  string
	PricePointID string
	StartDate    string
	EndDate      string
}

type ascPriceScheduleState struct {
	ID            string
	BaseTerritory string
	ManualPrices  []appStoreManualPrice
}

func (c *appStoreClient) getAppPriceSchedule(ctx context.Context, appID string) (*ascPriceScheduleState, bool, error) {
	var schedResp ascSingleFullResponse
	if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/apps/%s/appPriceSchedule", url.PathEscape(appID)), nil, &schedResp); err != nil {
		if isAppStoreNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	schedID := strings.TrimSpace(schedResp.Data.ID)
	if schedID == "" {
		return nil, false, nil
	}

	var baseResp ascSingleFullResponse
	if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/appPriceSchedules/%s/baseTerritory", url.PathEscape(schedID)), nil, &baseResp); err != nil {
		if isAppStoreNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	baseTerritory := strings.ToUpper(strings.TrimSpace(baseResp.Data.ID))
	if baseTerritory == "" {
		return nil, false, fmt.Errorf("App Store Connect: price schedule %s has no base territory", schedID)
	}

	q := url.Values{
		"include":                {"appPricePoint,territory"},
		"fields[appPrices]":      {"startDate,endDate,manual,appPricePoint,territory"},
		"fields[appPricePoints]": {"customerPrice,proceeds,territory"},
		"fields[territories]":    {"currency"},
		"limit":                  {"200"},
	}
	data, included, err := c.getAllPages(ctx, fmt.Sprintf("/v1/appPriceSchedules/%s/manualPrices?%s", url.PathEscape(schedID), q.Encode()))
	if err != nil {
		if isAppStoreNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	pointTerritories := map[string]string{}
	for _, inc := range included {
		if inc.Type == "appPricePoints" {
			if t := strings.ToUpper(relationSingleID(inc.Relationships, "territory")); t != "" {
				pointTerritories[strings.TrimSpace(inc.ID)] = t
			}
		}
	}
	prices := make([]appStoreManualPrice, 0, len(data))
	for _, item := range data {
		pointID := relationSingleID(item.Relationships, "appPricePoint")
		terrID := cmp.Or(
			strings.ToUpper(relationSingleID(item.Relationships, "territory")),
			pointTerritories[pointID],
			baseTerritory,
		)
		startDate, _ := item.Attributes["startDate"].(string)
		endDate, _ := item.Attributes["endDate"].(string)
		prices = append(prices, appStoreManualPrice{
			TerritoryID:  terrID,
			PricePointID: pointID,
			StartDate:    strings.TrimSpace(startDate),
			EndDate:      strings.TrimSpace(endDate),
		})
	}
	return &ascPriceScheduleState{
		ID:            schedID,
		BaseTerritory: baseTerritory,
		ManualPrices:  prices,
	}, true, nil
}

// --- Planning and Idempotent Application ---

type appStorePricingPlan struct {
	AppID        string
	Availability *appStoreAvailabilityPlan
	Schedule     *appStoreSchedulePlan
}

type appStoreAvailabilityPlan struct {
	Create                    bool
	AvailableInNewTerritories bool
	SelectedCount             int
	SelectedTerritories       []string // sorted, non-empty when not All
	AllTerritories            bool
	PreOrderSummary           string
	CreateEntries             []ascTerritoryAvailabilityCreate
	Patches                   []ascTerritoryAvailabilityPatch
}

type ascTerritoryAvailabilityCreate struct {
	TerritoryID     string
	Available       bool
	PreOrderEnabled *bool
	ReleaseDate     string
}

type ascTerritoryAvailabilityPatch struct {
	ID               string
	TerritoryID      string
	Available        *bool
	PreOrderEnabled  *bool
	ReleaseDate      *string
	ClearReleaseDate bool
}

type appStoreSchedulePlan struct {
	Changed       bool
	Create        bool
	BaseTerritory string
	BasePoint     ascPricePoint
	Intervals     []appStoreResolvedInterval
}

type appStoreResolvedInterval struct {
	PricePoint    ascPricePoint
	StartDate     string
	EndDate       string
	Equalizations []ascPricePoint
}

// planAppStorePricing performs all read-only App Store Connect queries,
// resolves every configured price to a valid Apple price point, checks
// territory validity, and computes the exact minimal writes required.
// Any error returned here happens before a single write request is sent.
func (c *appStoreClient) planAppStorePricing(ctx context.Context, appID string, cfg *appStorePricingConfig, includeEqualizations bool) (*appStorePricingPlan, error) {
	plan := &appStorePricingPlan{AppID: appID}
	var catalog *ascTerritoryCatalog
	loadCatalog := func() (*ascTerritoryCatalog, error) {
		if catalog != nil {
			return catalog, nil
		}
		var err error
		catalog, err = c.listTerritories(ctx)
		return catalog, err
	}

	if cfg.hasAvailability() {
		availPlan, err := c.planAppStoreAvailability(ctx, appID, cfg, loadCatalog)
		if err != nil {
			return nil, err
		}
		plan.Availability = availPlan
	}

	if cfg.hasPricing() {
		schedPlan, err := c.planAppStoreSchedule(ctx, appID, cfg, includeEqualizations, loadCatalog)
		if err != nil {
			return nil, err
		}
		plan.Schedule = schedPlan
	}

	return plan, nil
}

func (c *appStoreClient) planAppStoreAvailability(ctx context.Context, appID string, cfg *appStorePricingConfig, loadCatalog func() (*ascTerritoryCatalog, error)) (*appStoreAvailabilityPlan, error) {
	existing, found, err := c.getAppAvailability(ctx, appID)
	if err != nil {
		return nil, fmt.Errorf("App Store availability: %w", err)
	}

	selectedSet := map[string]bool{}
	for _, code := range cfg.Territories.Values {
		selectedSet[code] = true
	}

	ap := &appStoreAvailabilityPlan{
		AllTerritories:      cfg.Territories.All,
		SelectedTerritories: slices.Clone(cfg.Territories.Values),
		PreOrderSummary:     summarizePreOrderConfig(cfg.PreOrder),
	}

	if !found {
		cat, err := loadCatalog()
		if err != nil {
			return nil, fmt.Errorf("App Store availability: list territories: %w", err)
		}
		if len(cat.IDs) == 0 {
			return nil, errors.New("App Store availability: App Store Connect returned an empty territory catalog")
		}
		known := make(map[string]bool, len(cat.IDs))
		for _, id := range cat.IDs {
			known[id] = true
		}
		if !cfg.Territories.All {
			for _, id := range cfg.Territories.Values {
				if !known[id] {
					return nil, fmt.Errorf("App Store availability: territory %q is not in Apple's territory catalog", id)
				}
			}
		}
		if cfg.PreOrder != nil {
			for id := range cfg.PreOrder.Territories {
				if !known[id] {
					return nil, fmt.Errorf("App Store availability: pre_order territory %q is not in Apple's territory catalog", id)
				}
			}
		}
		availNew := false
		if cfg.AvailableInNewTerritories != nil {
			availNew = *cfg.AvailableInNewTerritories
		}
		ap.Create = true
		ap.AvailableInNewTerritories = availNew
		ap.CreateEntries = make([]ascTerritoryAvailabilityCreate, 0, len(cat.IDs))
		for _, id := range cat.IDs {
			avail := cfg.Territories.All || selectedSet[id]
			entry := ascTerritoryAvailabilityCreate{
				TerritoryID: id,
				Available:   avail,
			}
			if avail {
				ap.SelectedCount++
				managed, poEnabled, poDate := cfg.desiredPreOrder(id)
				if managed {
					v := poEnabled
					entry.PreOrderEnabled = &v
					if poEnabled {
						entry.ReleaseDate = poDate
					}
				}
			}
			ap.CreateEntries = append(ap.CreateEntries, entry)
		}
		return ap, nil
	}

	// Existing availability: Apple's API cannot modify availableInNewTerritories.
	if cfg.AvailableInNewTerritories != nil && *cfg.AvailableInNewTerritories != existing.AvailableInNewTerritories {
		return nil, fmt.Errorf("App Store availability: available_in_new_territories is %t on App Store Connect, but pricing.yaml requests %t (Apple's API cannot change this after initial creation; update it in App Store Connect)",
			existing.AvailableInNewTerritories, *cfg.AvailableInNewTerritories)
	}
	ap.AvailableInNewTerritories = existing.AvailableInNewTerritories

	current, err := c.listTerritoryAvailabilities(ctx, existing.ID)
	if err != nil {
		return nil, fmt.Errorf("App Store availability: list territory availabilities: %w", err)
	}
	byTerritory := make(map[string]ascTerritoryAvailability, len(current))
	for _, ta := range current {
		byTerritory[ta.TerritoryID] = ta
	}
	if !cfg.Territories.All {
		for _, id := range cfg.Territories.Values {
			if _, ok := byTerritory[id]; !ok {
				return nil, fmt.Errorf("App Store availability: territory %q was not found in the app's territory availabilities", id)
			}
		}
	}
	if cfg.PreOrder != nil {
		for id := range cfg.PreOrder.Territories {
			if _, ok := byTerritory[id]; !ok {
				return nil, fmt.Errorf("App Store availability: pre_order territory %q was not found in the app's territory availabilities", id)
			}
		}
	}

	for _, ta := range current {
		desiredAvail := cfg.Territories.All || selectedSet[ta.TerritoryID]
		if desiredAvail {
			ap.SelectedCount++
		}
		var patch ascTerritoryAvailabilityPatch
		patch.ID = ta.ID
		patch.TerritoryID = ta.TerritoryID
		changed := false

		if desiredAvail != ta.Available {
			v := desiredAvail
			patch.Available = &v
			changed = true
		}

		if desiredAvail {
			managed, poEnabled, poDate := cfg.desiredPreOrder(ta.TerritoryID)
			if managed {
				if poEnabled != ta.PreOrderEnabled || (poEnabled && poDate != ta.ReleaseDate) {
					v := true
					patch.Available = &v
					pe := poEnabled
					patch.PreOrderEnabled = &pe
					if poEnabled {
						d := poDate
						patch.ReleaseDate = &d
					} else {
						patch.ClearReleaseDate = true
					}
					changed = true
				}
			}
		} else if ta.PreOrderEnabled {
			// Removing availability from a pre-order territory must also clear pre-order.
			pe := false
			patch.PreOrderEnabled = &pe
			patch.ClearReleaseDate = true
			changed = true
		}

		if changed {
			ap.Patches = append(ap.Patches, patch)
		}
	}
	return ap, nil
}

func (c *appStoreClient) planAppStoreSchedule(ctx context.Context, appID string, cfg *appStorePricingConfig, includeEqualizations bool, loadCatalog func() (*ascTerritoryCatalog, error)) (*appStoreSchedulePlan, error) {
	points, err := c.listAppPricePoints(ctx, appID, cfg.BaseTerritory)
	if err != nil {
		return nil, fmt.Errorf("App Store pricing: list price points for %s: %w", cfg.BaseTerritory, err)
	}
	if len(points) == 0 {
		return nil, fmt.Errorf("App Store pricing: no price points returned for territory %s", cfg.BaseTerritory)
	}

	basePt, err := resolvePricePoint(points, cfg.BaseTerritory, cfg.Price, cfg.PricePoint)
	if err != nil {
		return nil, fmt.Errorf("App Store pricing: %w", err)
	}

	resolvedChanges := make([]resolvedPriceChange, 0, len(cfg.Schedule))
	for i, ch := range cfg.Schedule {
		pt, err := resolvePricePoint(points, cfg.BaseTerritory, ch.Price, ch.PricePoint)
		if err != nil {
			return nil, fmt.Errorf("App Store pricing: schedule[%d]: %w", i, err)
		}
		resolvedChanges = append(resolvedChanges, resolvedPriceChange{
			start: ch.StartDate,
			end:   ch.EndDate,
			point: pt,
		})
	}

	today := pricingDate(c.currentTime()).Format(appStorePricingDateLayout)
	desiredIntervals := compileAppStorePriceIntervals(basePt, resolvedChanges, today)

	existing, found, err := c.getAppPriceSchedule(ctx, appID)
	if err != nil {
		return nil, fmt.Errorf("App Store pricing: get current schedule: %w", err)
	}

	changed := true
	if found && existing.BaseTerritory == cfg.BaseTerritory {
		changed = !priceScheduleMatches(existing.ManualPrices, cfg.BaseTerritory, desiredIntervals, today)
	}

	sp := &appStoreSchedulePlan{
		Changed:       changed,
		Create:        !found,
		BaseTerritory: cfg.BaseTerritory,
		BasePoint:     basePt,
		Intervals:     make([]appStoreResolvedInterval, len(desiredIntervals)),
	}

	// Cache equalizations per unique price point ID when previewing in -dry-run.
	eqCache := map[string][]ascPricePoint{}
	var catalogCurrencies map[string]string
	var filterTerritories map[string]bool
	if includeEqualizations && cfg.Territories.Set && !cfg.Territories.All {
		filterTerritories = make(map[string]bool, len(cfg.Territories.Values))
		for _, t := range cfg.Territories.Values {
			filterTerritories[t] = true
		}
	}

	for i, iv := range desiredIntervals {
		resolved := appStoreResolvedInterval{
			PricePoint: iv.point,
			StartDate:  iv.start,
			EndDate:    iv.end,
		}
		if includeEqualizations {
			eqs, ok := eqCache[iv.point.ID]
			if !ok {
				fetched, err := c.listPricePointEqualizations(ctx, iv.point.ID)
				if err != nil {
					return nil, fmt.Errorf("App Store pricing: equalizations for %s: %w", iv.point.ID, err)
				}
				// Backfill missing currency from territory catalog if needed.
				needCatalog := false
				for _, pt := range fetched {
					if pt.Currency == "" {
						needCatalog = true
						break
					}
				}
				if needCatalog && catalogCurrencies == nil {
					if cat, err := loadCatalog(); err == nil {
						catalogCurrencies = cat.Currencies
					}
				}
				eqs = make([]ascPricePoint, 0, len(fetched))
				for _, pt := range fetched {
					if pt.TerritoryID == cfg.BaseTerritory {
						continue
					}
					if filterTerritories != nil && !filterTerritories[pt.TerritoryID] {
						continue
					}
					if pt.Currency == "" && catalogCurrencies != nil {
						pt.Currency = catalogCurrencies[pt.TerritoryID]
					}
					eqs = append(eqs, pt)
				}
				eqCache[iv.point.ID] = eqs
			}
			resolved.Equalizations = eqs
		}
		sp.Intervals[i] = resolved
	}

	return sp, nil
}

type resolvedPriceChange struct {
	start string
	end   string
	point ascPricePoint
}

type compiledPriceInterval struct {
	point ascPricePoint
	start string
	end   string
}

// compileAppStorePriceIntervals builds the canonical, contiguous,
// non-overlapping sequence of active and future manual price intervals for
// App Store Connect from the base price and optional scheduled changes.
func compileAppStorePriceIntervals(base ascPricePoint, changes []resolvedPriceChange, today string) []compiledPriceInterval {
	if len(changes) == 0 {
		return []compiledPriceInterval{{point: base}}
	}
	sorted := slices.Clone(changes)
	slices.SortFunc(sorted, func(a, b resolvedPriceChange) int { return cmp.Compare(a.start, b.start) })
	// An omitted end_date on a non-final change ends when the next change begins.
	for i := range len(sorted) - 1 {
		if sorted[i].end == "" {
			sorted[i].end = sorted[i+1].start
		}
	}

	// Keep only active and future changes (end == "" or end > today).
	active := sorted[:0]
	for _, ch := range sorted {
		if ch.end != "" && ch.end <= today {
			continue
		}
		active = append(active, ch)
	}
	if len(active) == 0 {
		return []compiledPriceInterval{{point: base}}
	}

	var out []compiledPriceInterval
	cursor := "" // "" means today (unbounded start)
	for _, ch := range active {
		if ch.start <= today {
			// Covers today: Apple expects the active interval to omit startDate.
			out = append(out, compiledPriceInterval{point: ch.point, start: "", end: ch.end})
			cursor = ch.end
			continue
		}
		if len(out) == 0 || (cursor != "" && cursor < ch.start) {
			out = append(out, compiledPriceInterval{point: base, start: cursor, end: ch.start})
		}
		out = append(out, compiledPriceInterval{point: ch.point, start: ch.start, end: ch.end})
		cursor = ch.end
	}
	if cursor != "" {
		out = append(out, compiledPriceInterval{point: base, start: cursor, end: ""})
	}
	return coalesceCompiledIntervals(out)
}

func coalesceCompiledIntervals(in []compiledPriceInterval) []compiledPriceInterval {
	if len(in) <= 1 {
		return in
	}
	out := make([]compiledPriceInterval, 0, len(in))
	for _, iv := range in {
		if n := len(out); n > 0 && out[n-1].point.ID == iv.point.ID && out[n-1].end == iv.start {
			out[n-1].end = iv.end
			continue
		}
		out = append(out, iv)
	}
	return out
}

func priceScheduleMatches(existing []appStoreManualPrice, baseTerritory string, desired []compiledPriceInterval, today string) bool {
	var baseActive []appStoreManualPrice
	for _, item := range existing {
		if item.EndDate != "" && item.EndDate <= today {
			continue
		}
		if item.TerritoryID != baseTerritory {
			// Existing schedule has active/future manual overrides in another territory.
			return false
		}
		start := item.StartDate
		if start != "" && start <= today {
			start = ""
		}
		baseActive = append(baseActive, appStoreManualPrice{
			TerritoryID:  baseTerritory,
			PricePointID: item.PricePointID,
			StartDate:    start,
			EndDate:      item.EndDate,
		})
	}
	slices.SortFunc(baseActive, func(a, b appStoreManualPrice) int { return cmp.Compare(a.StartDate, b.StartDate) })
	// Coalesce adjacent existing intervals with the same price point.
	canonical := make([]appStoreManualPrice, 0, len(baseActive))
	for _, iv := range baseActive {
		if n := len(canonical); n > 0 && canonical[n-1].PricePointID == iv.PricePointID && canonical[n-1].EndDate == iv.StartDate {
			canonical[n-1].EndDate = iv.EndDate
			continue
		}
		canonical = append(canonical, iv)
	}
	if len(canonical) != len(desired) {
		return false
	}
	for i := range canonical {
		if canonical[i].PricePointID != desired[i].point.ID ||
			canonical[i].StartDate != desired[i].start ||
			canonical[i].EndDate != desired[i].end {
			return false
		}
	}
	return true
}

func resolvePricePoint(points []ascPricePoint, territory string, spec storePriceSpec, explicitID string) (ascPricePoint, error) {
	if explicitID != "" {
		for _, pt := range points {
			if pt.ID == explicitID {
				return pt, nil
			}
		}
		return ascPricePoint{}, fmt.Errorf("price_point %q was not found in territory %s", explicitID, territory)
	}
	target := spec.Amount
	if spec.Free {
		target = 0
	}
	for _, pt := range points {
		if pt.HasAmount && math.Abs(pt.Amount-target) < 1e-6 {
			return pt, nil
		}
	}
	nearest := nearestPricePoints(points, target)
	if len(nearest) > 0 {
		return ascPricePoint{}, fmt.Errorf("price %q matches no App Store price point in %s (nearest: %s)", spec.Raw, territory, strings.Join(nearest, ", "))
	}
	return ascPricePoint{}, fmt.Errorf("price %q matches no App Store price point in %s", spec.Raw, territory)
}

func nearestPricePoints(points []ascPricePoint, target float64) []string {
	var below, above *ascPricePoint
	for i := range points {
		pt := &points[i]
		if !pt.HasAmount {
			continue
		}
		if pt.Amount < target && (below == nil || pt.Amount > below.Amount) {
			below = pt
		}
		if pt.Amount > target && (above == nil || pt.Amount < above.Amount) {
			above = pt
		}
	}
	var out []string
	if below != nil {
		out = append(out, below.CustomerPrice)
	}
	if above != nil {
		out = append(out, above.CustomerPrice)
	}
	return out
}

// applyAppStorePricing executes the minimal writes planned by planAppStorePricing.
func (c *appStoreClient) applyAppStorePricing(ctx context.Context, plan *appStorePricingPlan) error {
	if plan == nil {
		return nil
	}
	if ap := plan.Availability; ap != nil {
		if ap.Create {
			if err := c.createAppAvailability(ctx, plan.AppID, ap.AvailableInNewTerritories, ap.CreateEntries); err != nil {
				return fmt.Errorf("App Store availability: %w", err)
			}
		} else {
			for _, p := range ap.Patches {
				if err := c.updateTerritoryAvailability(ctx, p); err != nil {
					return fmt.Errorf("App Store availability (%s): %w", p.TerritoryID, err)
				}
			}
		}
	}
	if sp := plan.Schedule; sp != nil && sp.Changed {
		manual := make([]appStoreManualPrice, len(sp.Intervals))
		for i, iv := range sp.Intervals {
			manual[i] = appStoreManualPrice{
				PricePointID: iv.PricePoint.ID,
				StartDate:    iv.StartDate,
				EndDate:      iv.EndDate,
			}
		}
		if err := c.createAppPriceSchedule(ctx, plan.AppID, sp.BaseTerritory, manual); err != nil {
			return fmt.Errorf("App Store pricing: %w", err)
		}
	}
	return nil
}

func (c *appStoreClient) createAppAvailability(ctx context.Context, appID string, availableInNewTerritories bool, entries []ascTerritoryAvailabilityCreate) error {
	relData := make([]map[string]string, 0, len(entries))
	included := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		localID := "${local-" + strings.ToLower(entry.TerritoryID) + "}"
		relData = append(relData, map[string]string{
			"type": "territoryAvailabilities",
			"id":   localID,
		})
		attrs := map[string]any{
			"available": entry.Available,
		}
		if entry.PreOrderEnabled != nil {
			attrs["preOrderEnabled"] = *entry.PreOrderEnabled
		}
		if entry.ReleaseDate != "" {
			attrs["releaseDate"] = entry.ReleaseDate
		}
		included = append(included, map[string]any{
			"type":       "territoryAvailabilities",
			"id":         localID,
			"attributes": attrs,
			"relationships": map[string]any{
				"territory": map[string]any{
					"data": map[string]string{"type": "territories", "id": entry.TerritoryID},
				},
			},
		})
	}
	body := map[string]any{
		"data": map[string]any{
			"type": "appAvailabilities",
			"attributes": map[string]any{
				"availableInNewTerritories": availableInNewTerritories,
			},
			"relationships": map[string]any{
				"app": map[string]any{
					"data": map[string]string{"type": "apps", "id": appID},
				},
				"territoryAvailabilities": map[string]any{
					"data": relData,
				},
			},
		},
		"included": included,
	}
	return c.doJSON(ctx, http.MethodPost, "/v2/appAvailabilities", body, nil)
}

func (c *appStoreClient) updateTerritoryAvailability(ctx context.Context, p ascTerritoryAvailabilityPatch) error {
	attrs := map[string]any{}
	if p.Available != nil {
		attrs["available"] = *p.Available
	}
	if p.PreOrderEnabled != nil {
		attrs["preOrderEnabled"] = *p.PreOrderEnabled
	}
	if p.ReleaseDate != nil {
		attrs["releaseDate"] = *p.ReleaseDate
	} else if p.ClearReleaseDate {
		attrs["releaseDate"] = nil
	}
	body := map[string]any{
		"data": map[string]any{
			"type":       "territoryAvailabilities",
			"id":         p.ID,
			"attributes": attrs,
		},
	}
	return c.doJSON(ctx, http.MethodPatch, "/v1/territoryAvailabilities/"+url.PathEscape(p.ID), body, nil)
}

func (c *appStoreClient) createAppPriceSchedule(ctx context.Context, appID, baseTerritory string, prices []appStoreManualPrice) error {
	manualRefs := make([]map[string]string, 0, len(prices))
	included := make([]map[string]any, 0, len(prices))
	for i, p := range prices {
		localID := fmt.Sprintf("${local-manual-price-%d}", i+1)
		manualRefs = append(manualRefs, map[string]string{
			"type": "appPrices",
			"id":   localID,
		})
		attrs := map[string]any{}
		if p.StartDate != "" {
			attrs["startDate"] = p.StartDate
		}
		if p.EndDate != "" {
			attrs["endDate"] = p.EndDate
		}
		included = append(included, map[string]any{
			"type":       "appPrices",
			"id":         localID,
			"attributes": attrs,
			"relationships": map[string]any{
				"appPricePoint": map[string]any{
					"data": map[string]string{"type": "appPricePoints", "id": p.PricePointID},
				},
			},
		})
	}
	body := map[string]any{
		"data": map[string]any{
			"type": "appPriceSchedules",
			"relationships": map[string]any{
				"app": map[string]any{
					"data": map[string]string{"type": "apps", "id": appID},
				},
				"baseTerritory": map[string]any{
					"data": map[string]string{"type": "territories", "id": baseTerritory},
				},
				"manualPrices": map[string]any{
					"data": manualRefs,
				},
			},
		},
		"included": included,
	}
	return c.doJSON(ctx, http.MethodPost, "/v1/appPriceSchedules", body, nil)
}

// --- Dry-run preview ---

func dryRunAppStorePricing(ctx context.Context, listings *storeListings, client *appStoreClient) error {
	if client == nil {
		if _, _, _, err := appStoreCredentialsFromEnv(); err != nil {
			warn("App Store Connect credentials not set; skipped live price point and territory preview")
			return nil
		}
		var err error
		client, err = newAppStoreClientFromEnv()
		if err != nil {
			return err
		}
	}
	appID, err := client.resolveAppID(ctx, listings.Manifest.AppStore.AppID, listings.Manifest.AppStore.BundleID)
	if err != nil {
		return err
	}
	plan, err := client.planAppStorePricing(ctx, appID, listings.AppStorePricing, true)
	if err != nil {
		return err
	}
	printAppStorePricingPlan(plan)
	return nil
}

func printAppStorePricingPlan(plan *appStorePricingPlan) {
	if plan == nil {
		return
	}
	if ap := plan.Availability; ap != nil {
		switch {
		case ap.Create:
			scope := fmt.Sprintf("all %d territories", ap.SelectedCount)
			if !ap.AllTerritories {
				scope = fmt.Sprintf("%d territories (%s)", len(ap.SelectedTerritories), strings.Join(ap.SelectedTerritories, ", "))
			}
			event("App Store availability: create (%s; new territories: %t)", scope, ap.AvailableInNewTerritories)
		case len(ap.Patches) > 0:
			codes := make([]string, len(ap.Patches))
			for i, p := range ap.Patches {
				codes[i] = p.TerritoryID
			}
			event("App Store availability: update %d territory(ies) (%s)", len(ap.Patches), strings.Join(codes, ", "))
		default:
			event("App Store availability: unchanged (%d territory(ies) available)", ap.SelectedCount)
		}
		if ap.PreOrderSummary != "" {
			detail("pre-order: %s", ap.PreOrderSummary)
		}
	}

	if sp := plan.Schedule; sp != nil {
		action := "unchanged"
		if sp.Create {
			action = "create schedule"
		} else if sp.Changed {
			action = "update schedule"
		}
		event("App Store pricing: %s (base %s: %s [%s])", action, sp.BaseTerritory, formatPricePointAmount(sp.BasePoint), sp.BasePoint.ID)
		for _, iv := range sp.Intervals {
			if len(sp.Intervals) > 1 {
				detail("interval %s: %s %s [%s]", formatIntervalWindow(iv.StartDate, iv.EndDate), sp.BaseTerritory, formatPricePointAmount(iv.PricePoint), iv.PricePoint.ID)
			}
			for _, eq := range iv.Equalizations {
				detail("%s: %s", eq.TerritoryID, formatPricePointAmount(eq))
			}
		}
	}
}

func formatPricePointAmount(pt ascPricePoint) string {
	price := pt.CustomerPrice
	if pt.HasAmount && pt.Amount == 0 {
		price = "free"
	}
	if pt.Currency != "" && price != "free" {
		return price + " " + pt.Currency
	}
	return price
}

func formatIntervalWindow(start, end string) string {
	if start == "" {
		start = "now"
	}
	if end == "" {
		return start + ".."
	}
	return start + ".." + end
}

func summarizePreOrderConfig(po *appStorePreOrderConfig) string {
	if po == nil {
		return ""
	}
	var parts []string
	if po.Enabled != nil || po.ReleaseDate != "" {
		en := po.ReleaseDate != ""
		if po.Enabled != nil {
			en = *po.Enabled
		}
		if en {
			parts = append(parts, fmt.Sprintf("enabled (release %s)", po.ReleaseDate))
		} else {
			parts = append(parts, "disabled")
		}
	}
	for _, code := range sortedMapKeys(po.Territories) {
		entry := po.Territories[code]
		en := entry.ReleaseDate != ""
		if entry.Enabled != nil {
			en = *entry.Enabled
		}
		if en {
			d := entry.ReleaseDate
			if d == "" {
				d = po.ReleaseDate
			}
			parts = append(parts, fmt.Sprintf("%s=%s", code, d))
		} else {
			parts = append(parts, fmt.Sprintf("%s=disabled", code))
		}
	}
	return strings.Join(parts, ", ")
}

// --- Date, Price, and Territory Helpers ---

func parseFinitePrice(raw string) (float64, error) {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return 0, err
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, errors.New("non-finite price")
	}
	return v, nil
}

func parseAppPriceDate(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if len(value) != len(appStorePricingDateLayout) {
		return time.Time{}, false
	}
	parsed, err := time.Parse(appStorePricingDateLayout, value)
	if err != nil {
		return time.Time{}, false
	}
	return parsed, true
}

// pricingDate returns the calendar date in US Pacific time, which App Store
// Connect uses for app price schedule effective dates.
func pricingDate(now time.Time) time.Time {
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		loc = time.UTC
	}
	local := now.In(loc)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
}

func normalizeAppStoreTerritory(raw string) (string, error) {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if s == "" {
		return "", errors.New("territory code must not be empty")
	}
	if len(s) == 2 {
		if alpha3, ok := isoAlpha2ToAlpha3[s]; ok {
			return alpha3, nil
		}
		return "", fmt.Errorf("unknown 2-letter territory code %q (use ISO 3166-1 alpha-3, e.g. USA)", raw)
	}
	if len(s) == 3 && isASCIIUpperString(s) {
		return s, nil
	}
	return "", fmt.Errorf("invalid territory code %q (use ISO 3166-1 alpha-3 or alpha-2, e.g. USA or US)", raw)
}

func isASCIIUpperString(s string) bool {
	for i := range len(s) {
		if s[i] < 'A' || s[i] > 'Z' {
			return false
		}
	}
	return true
}

// ISO 3166-1 alpha-2 to alpha-3 codes used by App Store Connect territories.
var isoAlpha2ToAlpha3 = map[string]string{
	"AD": "AND", "AE": "ARE", "AF": "AFG", "AG": "ATG", "AI": "AIA", "AL": "ALB", "AM": "ARM", "AO": "AGO",
	"AR": "ARG", "AS": "ASM", "AT": "AUT", "AU": "AUS", "AW": "ABW", "AZ": "AZE", "BA": "BIH", "BB": "BRB",
	"BD": "BGD", "BE": "BEL", "BF": "BFA", "BG": "BGR", "BH": "BHR", "BI": "BDI", "BJ": "BEN", "BM": "BMU",
	"BN": "BRN", "BO": "BOL", "BR": "BRA", "BS": "BHS", "BT": "BTN", "BW": "BWA", "BY": "BLR", "BZ": "BLZ",
	"CA": "CAN", "CD": "COD", "CF": "CAF", "CG": "COG", "CH": "CHE", "CI": "CIV", "CK": "COK", "CL": "CHL",
	"CM": "CMR", "CN": "CHN", "CO": "COL", "CR": "CRI", "CV": "CPV", "CY": "CYP", "CZ": "CZE", "DE": "DEU",
	"DJ": "DJI", "DK": "DNK", "DM": "DMA", "DO": "DOM", "DZ": "DZA", "EC": "ECU", "EE": "EST", "EG": "EGY",
	"ER": "ERI", "ES": "ESP", "ET": "ETH", "FI": "FIN", "FJ": "FJI", "FM": "FSM", "FR": "FRA", "GA": "GAB",
	"GB": "GBR", "GD": "GRD", "GE": "GEO", "GH": "GHA", "GI": "GIB", "GM": "GMB", "GN": "GIN", "GQ": "GNQ",
	"GR": "GRC", "GT": "GTM", "GU": "GUM", "GW": "GNB", "GY": "GUY", "HK": "HKG", "HN": "HND", "HR": "HRV",
	"HT": "HTI", "HU": "HUN", "ID": "IDN", "IE": "IRL", "IL": "ISR", "IN": "IND", "IQ": "IRQ", "IS": "ISL",
	"IT": "ITA", "JM": "JAM", "JO": "JOR", "JP": "JPN", "KE": "KEN", "KG": "KGZ", "KH": "KHM", "KI": "KIR",
	"KM": "COM", "KN": "KNA", "KR": "KOR", "KW": "KWT", "KY": "CYM", "KZ": "KAZ", "LA": "LAO", "LB": "LBN",
	"LC": "LCA", "LI": "LIE", "LK": "LKA", "LR": "LBR", "LS": "LSO", "LT": "LTU", "LU": "LUX", "LV": "LVA",
	"LY": "LBY", "MA": "MAR", "MC": "MCO", "MD": "MDA", "ME": "MNE", "MG": "MDG", "MH": "MHL", "MK": "MKD",
	"ML": "MLI", "MM": "MMR", "MN": "MNG", "MO": "MAC", "MP": "MNP", "MR": "MRT", "MS": "MSR", "MT": "MLT",
	"MU": "MUS", "MV": "MDV", "MW": "MWI", "MX": "MEX", "MY": "MYS", "MZ": "MOZ", "NA": "NAM", "NC": "NCL",
	"NE": "NER", "NG": "NGA", "NI": "NIC", "NL": "NLD", "NO": "NOR", "NP": "NPL", "NR": "NRU", "NZ": "NZL",
	"OM": "OMN", "PA": "PAN", "PE": "PER", "PF": "PYF", "PG": "PNG", "PH": "PHL", "PK": "PAK", "PL": "POL",
	"PR": "PRI", "PS": "PSE", "PT": "PRT", "PW": "PLW", "PY": "PRY", "QA": "QAT", "RO": "ROU", "RS": "SRB",
	"RU": "RUS", "RW": "RWA", "SA": "SAU", "SB": "SLB", "SC": "SYC", "SE": "SWE", "SG": "SGP", "SI": "SVN",
	"SK": "SVK", "SL": "SLE", "SM": "SMR", "SN": "SEN", "SO": "SOM", "SR": "SUR", "ST": "STP", "SV": "SLV",
	"SZ": "SWZ", "TC": "TCA", "TD": "TCD", "TG": "TGO", "TH": "THA", "TJ": "TJK", "TL": "TLS", "TM": "TKM",
	"TN": "TUN", "TO": "TON", "TR": "TUR", "TT": "TTO", "TV": "TUV", "TW": "TWN", "TZ": "TZA", "UA": "UKR",
	"UG": "UGA", "UK": "GBR", "US": "USA", "UY": "URY", "UZ": "UZB", "VC": "VCT", "VE": "VEN", "VG": "VGB",
	"VI": "VIR", "VN": "VNM", "VU": "VUT", "WS": "WSM", "XK": "XKS", "YE": "YEM", "ZA": "ZAF", "ZM": "ZMB",
	"ZW": "ZWE",
}
