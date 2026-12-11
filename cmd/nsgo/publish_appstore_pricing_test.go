package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeASCTerritoryState struct {
	ID              string
	TerritoryID     string
	Available       bool
	PreOrderEnabled bool
	ReleaseDate     string
}

type fakeASCPriceSchedule struct {
	ID            string
	BaseTerritory string
	ManualPrices  []appStoreManualPrice
}

type fakeASCPricingServer struct {
	t      *testing.T
	server *httptest.Server
	key    *ecdsa.PrivateKey
	keyID  string
	issuer string

	mu sync.Mutex

	appID    string
	bundleID string

	territories   []string
	currencies    map[string]string
	pricePoints   map[string][]ascPricePoint // territory -> points
	equalizations map[string][]ascPricePoint // pricePointID -> equalized points

	hasAvailability           bool
	availabilityID            string
	availableInNewTerritories bool
	territoryAvailabilities   map[string]*fakeASCTerritoryState // territoryID -> state

	schedule *fakeASCPriceSchedule

	// Write counters for strict idempotency and fail-before-write assertions.
	availabilityCreates int
	territoryPatches    int
	scheduleCreates     int
	totalWrites         int
	equalizationReads   int
	patchedTerritories  []string
}

func newFakeASCPricingServer(t *testing.T) *fakeASCPricingServer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeASCPricingServer{
		t:           t,
		key:         key,
		keyID:       "TESTKEY001",
		issuer:      "issuer-pricing-test",
		appID:       "app-42",
		bundleID:    "dev.example.orbit",
		territories: []string{"CAN", "DEU", "GBR", "JPN", "USA"},
		currencies: map[string]string{
			"CAN": "CAD",
			"DEU": "EUR",
			"GBR": "GBP",
			"JPN": "JPY",
			"USA": "USD",
		},
		pricePoints: map[string][]ascPricePoint{
			"USA": {
				{ID: "pp-usa-free", TerritoryID: "USA", CustomerPrice: "0.0", Proceeds: "0.0", Currency: "USD"},
				{ID: "pp-usa-099", TerritoryID: "USA", CustomerPrice: "0.99", Proceeds: "0.70", Currency: "USD"},
				{ID: "pp-usa-299", TerritoryID: "USA", CustomerPrice: "2.99", Proceeds: "2.10", Currency: "USD"},
				{ID: "pp-usa-499", TerritoryID: "USA", CustomerPrice: "4.99", Proceeds: "3.50", Currency: "USD"},
				{ID: "pp-usa-999", TerritoryID: "USA", CustomerPrice: "9.99", Proceeds: "7.00", Currency: "USD"},
			},
			"JPN": {
				{ID: "pp-jpn-free", TerritoryID: "JPN", CustomerPrice: "0", Proceeds: "0", Currency: "JPY"},
				{ID: "pp-jpn-800", TerritoryID: "JPN", CustomerPrice: "800", Proceeds: "560", Currency: "JPY"},
			},
		},
		equalizations: map[string][]ascPricePoint{
			"pp-usa-free": {
				{ID: "pp-can-free", TerritoryID: "CAN", CustomerPrice: "0.0", Proceeds: "0.0", Currency: "CAD"},
				{ID: "pp-deu-free", TerritoryID: "DEU", CustomerPrice: "0.0", Proceeds: "0.0", Currency: "EUR"},
				{ID: "pp-gbr-free", TerritoryID: "GBR", CustomerPrice: "0.0", Proceeds: "0.0", Currency: "GBP"},
				{ID: "pp-jpn-free", TerritoryID: "JPN", CustomerPrice: "0", Proceeds: "0", Currency: "JPY"},
			},
			"pp-usa-299": {
				{ID: "pp-can-399", TerritoryID: "CAN", CustomerPrice: "3.99", Proceeds: "2.80", Currency: "CAD"},
				{ID: "pp-deu-299", TerritoryID: "DEU", CustomerPrice: "2.99", Proceeds: "2.10", Currency: "EUR"},
				{ID: "pp-gbr-299", TerritoryID: "GBR", CustomerPrice: "2.99", Proceeds: "2.10", Currency: "GBP"},
				{ID: "pp-jpn-500", TerritoryID: "JPN", CustomerPrice: "500", Proceeds: "350", Currency: "JPY"},
			},
			"pp-usa-499": {
				{ID: "pp-can-699", TerritoryID: "CAN", CustomerPrice: "6.99", Proceeds: "4.90", Currency: "CAD"},
				{ID: "pp-deu-599", TerritoryID: "DEU", CustomerPrice: "5.99", Proceeds: "4.20", Currency: "EUR"},
				{ID: "pp-gbr-499", TerritoryID: "GBR", CustomerPrice: "4.99", Proceeds: "3.50", Currency: "GBP"},
				{ID: "pp-jpn-800", TerritoryID: "JPN", CustomerPrice: "800", Proceeds: "560", Currency: "JPY"},
			},
			"pp-usa-999": {
				{ID: "pp-can-1299", TerritoryID: "CAN", CustomerPrice: "12.99", Proceeds: "9.10", Currency: "CAD"},
				{ID: "pp-deu-999", TerritoryID: "DEU", CustomerPrice: "9.99", Proceeds: "7.00", Currency: "EUR"},
				{ID: "pp-gbr-999", TerritoryID: "GBR", CustomerPrice: "9.99", Proceeds: "7.00", Currency: "GBP"},
				{ID: "pp-jpn-1500", TerritoryID: "JPN", CustomerPrice: "1500", Proceeds: "1050", Currency: "JPY"},
			},
		},
		territoryAvailabilities: map[string]*fakeASCTerritoryState{},
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeASCPricingServer) client(now time.Time) *appStoreClient {
	return &appStoreClient{
		baseURL:    f.server.URL,
		httpClient: f.server.Client(),
		tokenFunc: func(context.Context) (string, error) {
			return signAppStoreJWT(f.key, f.keyID, f.issuer, time.Now())
		},
		now: func() time.Time { return now },
	}
}

func (f *fakeASCPricingServer) writeNotFound(w http.ResponseWriter, detail string) {
	w.WriteHeader(http.StatusNotFound)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"errors": []map[string]string{{"status": "404", "code": "NOT_FOUND", "title": "Not Found", "detail": detail}},
	})
}

func (f *fakeASCPricingServer) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if strings.HasPrefix(r.URL.Path, "/upload/") {
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		return
	}

	verifyES256JWT(f.t, r.Header.Get("Authorization"), &f.key.PublicKey, f.keyID, f.issuer)
	w.Header().Set("Content-Type", "application/json")

	if r.Method == http.MethodPost || r.Method == http.MethodPatch || r.Method == http.MethodDelete {
		f.totalWrites++
	}

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/apps":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"id": f.appID, "type": "apps", "attributes": map[string]any{"bundleId": f.bundleID}}},
		})

	case r.Method == http.MethodGet && r.URL.Path == "/v1/territories":
		// Split across two pages to exercise links.next pagination.
		cursor := r.URL.Query().Get("cursor")
		split := min(2, len(f.territories))
		var slice []string
		var next string
		if cursor == "" {
			slice = f.territories[:split]
			if split < len(f.territories) {
				next = f.server.URL + "/v1/territories?cursor=page2"
			}
		} else {
			slice = f.territories[split:]
		}
		data := make([]map[string]any, 0, len(slice))
		for _, id := range slice {
			data = append(data, map[string]any{
				"type":       "territories",
				"id":         id,
				"attributes": map[string]any{"currency": f.currencies[id]},
			})
		}
		resp := map[string]any{"data": data}
		if next != "" {
			resp["links"] = map[string]string{"next": next}
		}
		_ = json.NewEncoder(w).Encode(resp)

	case r.Method == http.MethodGet && r.URL.Path == "/v1/apps/"+f.appID+"/appAvailabilityV2":
		if !f.hasAvailability {
			f.writeNotFound(w, "app availability not configured")
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"type": "appAvailabilities",
				"id":   f.availabilityID,
				"attributes": map[string]any{
					"availableInNewTerritories": f.availableInNewTerritories,
				},
			},
		})

	case r.Method == http.MethodPost && r.URL.Path == "/v2/appAvailabilities":
		if f.hasAvailability {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errors": []map[string]string{{"status": "409", "code": "ENTITY_ERROR.ATTRIBUTE.INVALID.ALREADY_EXISTS", "detail": "already exists"}},
			})
			return
		}
		var body struct {
			Data struct {
				Type       string `json:"type"`
				Attributes struct {
					AvailableInNewTerritories bool `json:"availableInNewTerritories"`
				} `json:"attributes"`
				Relationships struct {
					App struct {
						Data struct {
							ID string `json:"id"`
						} `json:"data"`
					} `json:"app"`
					TerritoryAvailabilities struct {
						Data []struct {
							Type string `json:"type"`
							ID   string `json:"id"`
						} `json:"data"`
					} `json:"territoryAvailabilities"`
				} `json:"relationships"`
			} `json:"data"`
			Included []struct {
				Type       string `json:"type"`
				ID         string `json:"id"`
				Attributes struct {
					Available       bool   `json:"available"`
					PreOrderEnabled bool   `json:"preOrderEnabled"`
					ReleaseDate     string `json:"releaseDate"`
				} `json:"attributes"`
				Relationships struct {
					Territory struct {
						Data struct {
							ID string `json:"id"`
						} `json:"data"`
					} `json:"territory"`
				} `json:"relationships"`
			} `json:"included"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			f.t.Errorf("decode POST /v2/appAvailabilities: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if body.Data.Type != "appAvailabilities" || body.Data.Relationships.App.Data.ID != f.appID {
			f.t.Errorf("unexpected POST /v2/appAvailabilities data: %+v", body.Data)
		}
		if len(body.Included) != len(f.territories) {
			f.t.Errorf("POST /v2/appAvailabilities included %d territories, want %d", len(body.Included), len(f.territories))
		}
		f.hasAvailability = true
		f.availabilityID = "avail-1"
		f.availableInNewTerritories = body.Data.Attributes.AvailableInNewTerritories
		f.territoryAvailabilities = map[string]*fakeASCTerritoryState{}
		for _, inc := range body.Included {
			tid := inc.Relationships.Territory.Data.ID
			f.territoryAvailabilities[tid] = &fakeASCTerritoryState{
				ID:              "ta-" + strings.ToLower(tid),
				TerritoryID:     tid,
				Available:       inc.Attributes.Available,
				PreOrderEnabled: inc.Attributes.PreOrderEnabled,
				ReleaseDate:     inc.Attributes.ReleaseDate,
			}
		}
		f.availabilityCreates++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"type": "appAvailabilities",
				"id":   f.availabilityID,
				"attributes": map[string]any{
					"availableInNewTerritories": f.availableInNewTerritories,
				},
			},
		})

	case r.Method == http.MethodGet && r.URL.Path == "/v2/appAvailabilities/"+f.availabilityID+"/territoryAvailabilities":
		keys := make([]string, 0, len(f.territoryAvailabilities))
		for k := range f.territoryAvailabilities {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		data := make([]map[string]any, 0, len(keys))
		for _, k := range keys {
			ta := f.territoryAvailabilities[k]
			attrs := map[string]any{
				"available":       ta.Available,
				"preOrderEnabled": ta.PreOrderEnabled,
			}
			if ta.ReleaseDate != "" {
				attrs["releaseDate"] = ta.ReleaseDate
			}
			data = append(data, map[string]any{
				"type":       "territoryAvailabilities",
				"id":         ta.ID,
				"attributes": attrs,
				"relationships": map[string]any{
					"territory": map[string]any{
						"data": map[string]string{"type": "territories", "id": ta.TerritoryID},
					},
				},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})

	case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/v1/territoryAvailabilities/"):
		taID := strings.TrimPrefix(r.URL.Path, "/v1/territoryAvailabilities/")
		var target *fakeASCTerritoryState
		for _, ta := range f.territoryAvailabilities {
			if ta.ID == taID {
				target = ta
				break
			}
		}
		if target == nil {
			f.writeNotFound(w, "unknown territory availability "+taID)
			return
		}
		var body struct {
			Data struct {
				ID         string         `json:"id"`
				Attributes map[string]any `json:"attributes"`
			} `json:"data"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			f.t.Errorf("decode PATCH territoryAvailability: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if v, ok := body.Data.Attributes["available"].(bool); ok {
			target.Available = v
		}
		if v, ok := body.Data.Attributes["preOrderEnabled"].(bool); ok {
			target.PreOrderEnabled = v
		}
		if rawDate, exists := body.Data.Attributes["releaseDate"]; exists {
			if rawDate == nil {
				target.ReleaseDate = ""
			} else if s, ok := rawDate.(string); ok {
				target.ReleaseDate = s
			}
		}
		f.territoryPatches++
		f.patchedTerritories = append(f.patchedTerritories, target.TerritoryID)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"type": "territoryAvailabilities",
				"id":   target.ID,
				"attributes": map[string]any{
					"available":       target.Available,
					"preOrderEnabled": target.PreOrderEnabled,
					"releaseDate":     target.ReleaseDate,
				},
			},
		})

	case r.Method == http.MethodGet && r.URL.Path == "/v1/apps/"+f.appID+"/appPricePoints":
		terr := r.URL.Query().Get("filter[territory]")
		pts := f.pricePoints[terr]
		cursor := r.URL.Query().Get("cursor")
		split := min(2, len(pts))
		var slice []ascPricePoint
		var next string
		if cursor == "" {
			slice = pts[:split]
			if split < len(pts) {
				next = fmt.Sprintf("%s/v1/apps/%s/appPricePoints?filter[territory]=%s&cursor=page2", f.server.URL, f.appID, terr)
			}
		} else {
			slice = pts[split:]
		}
		data := make([]map[string]any, 0, len(slice))
		for _, pt := range slice {
			data = append(data, map[string]any{
				"type": "appPricePoints",
				"id":   pt.ID,
				"attributes": map[string]any{
					"customerPrice": pt.CustomerPrice,
					"proceeds":      pt.Proceeds,
				},
				"relationships": map[string]any{
					"territory": map[string]any{
						"data": map[string]string{"type": "territories", "id": pt.TerritoryID},
					},
				},
			})
		}
		resp := map[string]any{
			"data": data,
			"included": []map[string]any{
				{"type": "territories", "id": terr, "attributes": map[string]any{"currency": f.currencies[terr]}},
			},
		}
		if next != "" {
			resp["links"] = map[string]string{"next": next}
		}
		_ = json.NewEncoder(w).Encode(resp)

	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/appPricePoints/") && strings.HasSuffix(r.URL.Path, "/equalizations"):
		f.equalizationReads++
		ppID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v3/appPricePoints/"), "/equalizations")
		eqs := f.equalizations[ppID]
		data := make([]map[string]any, 0, len(eqs))
		inc := make([]map[string]any, 0, len(eqs))
		for _, pt := range eqs {
			data = append(data, map[string]any{
				"type": "appPricePoints",
				"id":   pt.ID,
				"attributes": map[string]any{
					"customerPrice": pt.CustomerPrice,
					"proceeds":      pt.Proceeds,
				},
				"relationships": map[string]any{
					"territory": map[string]any{
						"data": map[string]string{"type": "territories", "id": pt.TerritoryID},
					},
				},
			})
			inc = append(inc, map[string]any{
				"type":       "territories",
				"id":         pt.TerritoryID,
				"attributes": map[string]any{"currency": pt.Currency},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "included": inc})

	case r.Method == http.MethodGet && r.URL.Path == "/v1/apps/"+f.appID+"/appPriceSchedule":
		if f.schedule == nil {
			f.writeNotFound(w, "price schedule not configured")
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"type": "appPriceSchedules", "id": f.schedule.ID},
		})

	case r.Method == http.MethodGet && f.schedule != nil && r.URL.Path == "/v1/appPriceSchedules/"+f.schedule.ID+"/baseTerritory":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"type": "territories", "id": f.schedule.BaseTerritory},
		})

	case r.Method == http.MethodGet && f.schedule != nil && r.URL.Path == "/v1/appPriceSchedules/"+f.schedule.ID+"/manualPrices":
		data := make([]map[string]any, 0, len(f.schedule.ManualPrices))
		for i, mp := range f.schedule.ManualPrices {
			attrs := map[string]any{"manual": true}
			if mp.StartDate != "" {
				attrs["startDate"] = mp.StartDate
			}
			if mp.EndDate != "" {
				attrs["endDate"] = mp.EndDate
			}
			data = append(data, map[string]any{
				"type":       "appPrices",
				"id":         fmt.Sprintf("ap-%d", i+1),
				"attributes": attrs,
				"relationships": map[string]any{
					"appPricePoint": map[string]any{"data": map[string]string{"type": "appPricePoints", "id": mp.PricePointID}},
					"territory":     map[string]any{"data": map[string]string{"type": "territories", "id": mp.TerritoryID}},
				},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})

	case r.Method == http.MethodPost && r.URL.Path == "/v1/appPriceSchedules":
		var body struct {
			Data struct {
				Type          string `json:"type"`
				Relationships struct {
					App struct {
						Data struct{ ID string } `json:"data"`
					} `json:"app"`
					BaseTerritory struct {
						Data struct{ ID string } `json:"data"`
					} `json:"baseTerritory"`
					ManualPrices struct {
						Data []struct{ ID string } `json:"data"`
					} `json:"manualPrices"`
				} `json:"relationships"`
			} `json:"data"`
			Included []struct {
				Type       string `json:"type"`
				ID         string `json:"id"`
				Attributes struct {
					StartDate string `json:"startDate"`
					EndDate   string `json:"endDate"`
				} `json:"attributes"`
				Relationships struct {
					AppPricePoint struct {
						Data struct{ ID string } `json:"data"`
					} `json:"appPricePoint"`
				} `json:"relationships"`
			} `json:"included"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			f.t.Errorf("decode POST /v1/appPriceSchedules: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		base := body.Data.Relationships.BaseTerritory.Data.ID
		var manual []appStoreManualPrice
		for _, inc := range body.Included {
			manual = append(manual, appStoreManualPrice{
				TerritoryID:  base,
				PricePointID: inc.Relationships.AppPricePoint.Data.ID,
				StartDate:    inc.Attributes.StartDate,
				EndDate:      inc.Attributes.EndDate,
			})
		}
		f.schedule = &fakeASCPriceSchedule{
			ID:            "sched-1",
			BaseTerritory: base,
			ManualPrices:  manual,
		}
		f.scheduleCreates++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"type": "appPriceSchedules", "id": f.schedule.ID},
		})

	// Minimal listings endpoints so full publishWithContext runs end to end.
	case r.Method == http.MethodGet && r.URL.Path == "/v1/apps/"+f.appID+"/appInfos":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"id": "info-1", "type": "appInfos", "attributes": map[string]any{"appStoreState": "PREPARE_FOR_SUBMISSION"}}},
		})
	case r.Method == http.MethodPatch && r.URL.Path == "/v1/appInfos/info-1":
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "info-1", "type": "appInfos"}})
	case r.Method == http.MethodGet && r.URL.Path == "/v1/appInfos/info-1/appInfoLocalizations":
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{}})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/appInfoLocalizations":
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "infoloc-1", "type": "appInfoLocalizations"}})
	case r.Method == http.MethodGet && r.URL.Path == "/v1/apps/"+f.appID+"/appStoreVersions":
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "ver-1", "type": "appStoreVersions"}}})
	case r.Method == http.MethodPatch && r.URL.Path == "/v1/appStoreVersions/ver-1":
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "ver-1", "type": "appStoreVersions"}})
	case r.Method == http.MethodGet && r.URL.Path == "/v1/appStoreVersions/ver-1/appStoreVersionLocalizations":
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{}})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/appStoreVersionLocalizations":
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "verloc-1", "type": "appStoreVersionLocalizations"}})
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/appScreenshotSets"):
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{}})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/appScreenshotSets":
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "sset-1", "type": "appScreenshotSets"}})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/appScreenshots":
		var req struct {
			Data struct {
				Attributes struct {
					FileSize int64 `json:"fileSize"`
				} `json:"attributes"`
			} `json:"data"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "ss-1", "attributes": map[string]any{"uploadOperations": []map[string]any{{
			"method": http.MethodPut,
			"url":    f.server.URL + "/upload/asset",
			"offset": 0,
			"length": req.Data.Attributes.FileSize,
		}}}}})
	case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/v1/appScreenshots/"):
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "ss-1"}})
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/appPreviewSets"):
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{}})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/appPreviewSets":
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "pset-1", "type": "appPreviewSets"}})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/appPreviews":
		var req struct {
			Data struct {
				Attributes struct {
					FileSize int64 `json:"fileSize"`
				} `json:"attributes"`
			} `json:"data"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "pv-1", "attributes": map[string]any{"uploadOperations": []map[string]any{{
			"method": http.MethodPut,
			"url":    f.server.URL + "/upload/asset",
			"offset": 0,
			"length": req.Data.Attributes.FileSize,
		}}}}})
	case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/v1/appPreviews/"):
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "pv-1"}})
	case r.Method == http.MethodPut && r.URL.Path == "/upload":
		w.WriteHeader(http.StatusOK)

	default:
		f.t.Errorf("unexpected fake ASC request: %s %s", r.Method, r.URL.String())
		w.WriteHeader(http.StatusNotFound)
	}
}

func writePricingYAML(t *testing.T, root, content string) {
	t.Helper()
	p := filepath.Join(root, "store", "app_store", "pricing.yaml")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAppStorePricingNewAppAndIdempotentSecondRun(t *testing.T) {
	appDir := writeValidTwoLanguageListings(t, t.TempDir())
	writePricingYAML(t, appDir, `version: 1
territories:
  - US
  - GBR
  - JPN
available_in_new_territories: true
base_territory: US
price: "4.99"
`)

	fake := newFakeASCPricingServer(t)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	opts := publishOptions{
		store:          "appstore",
		appStoreClient: fake.client(now),
	}

	// First publish run sets availability and paid price on the new app.
	if err := publishWithContext(context.Background(), opts, appDir); err != nil {
		t.Fatalf("first publish failed: %v", err)
	}
	if fake.availabilityCreates != 1 {
		t.Fatalf("availabilityCreates = %d, want 1", fake.availabilityCreates)
	}
	if !fake.availableInNewTerritories {
		t.Fatalf("availableInNewTerritories = false, want true")
	}
	for _, wantAvail := range []string{"USA", "GBR", "JPN"} {
		if ta := fake.territoryAvailabilities[wantAvail]; ta == nil || !ta.Available {
			t.Errorf("territory %s available = %v, want true", wantAvail, ta)
		}
	}
	for _, wantUnavail := range []string{"CAN", "DEU"} {
		if ta := fake.territoryAvailabilities[wantUnavail]; ta == nil || ta.Available {
			t.Errorf("territory %s available = %v, want false", wantUnavail, ta)
		}
	}
	if fake.scheduleCreates != 1 {
		t.Fatalf("scheduleCreates = %d, want 1", fake.scheduleCreates)
	}
	if fake.schedule == nil || fake.schedule.BaseTerritory != "USA" || len(fake.schedule.ManualPrices) != 1 || fake.schedule.ManualPrices[0].PricePointID != "pp-usa-499" {
		t.Fatalf("unexpected schedule after first run: %+v", fake.schedule)
	}

	// Second publish run must perform zero pricing or availability writes.
	if err := publishWithContext(context.Background(), opts, appDir); err != nil {
		t.Fatalf("second publish failed: %v", err)
	}
	if fake.availabilityCreates != 1 {
		t.Errorf("availabilityCreates after second run = %d, want 1", fake.availabilityCreates)
	}
	if fake.territoryPatches != 0 {
		t.Errorf("territoryPatches after second run = %d, want 0", fake.territoryPatches)
	}
	if fake.scheduleCreates != 1 {
		t.Errorf("scheduleCreates after second run = %d, want 1", fake.scheduleCreates)
	}
}

func TestAppStorePricingUnmatchedPriceFailsBeforeAnyWrite(t *testing.T) {
	appDir := writeValidTwoLanguageListings(t, t.TempDir())
	writePricingYAML(t, appDir, `version: 1
territories: all
base_territory: USA
price: "4.50"
`)

	fake := newFakeASCPricingServer(t)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	err := publishWithContext(context.Background(), publishOptions{
		store:          "appstore",
		appStoreClient: fake.client(now),
	}, appDir)
	if err == nil {
		t.Fatal("expected error for unmatched price, got nil")
	}
	if !strings.Contains(err.Error(), `price "4.50" matches no App Store price point in USA`) {
		t.Errorf("unexpected error: %v", err)
	}
	if !strings.Contains(err.Error(), "2.99, 4.99") {
		t.Errorf("expected nearest price points hint in error, got: %v", err)
	}
	if fake.totalWrites != 0 {
		t.Fatalf("totalWrites = %d, want 0 (must fail before any write)", fake.totalWrites)
	}
}

func TestAppStorePricingUnknownTerritoryFailsBeforeAnyWrite(t *testing.T) {
	appDir := writeValidTwoLanguageListings(t, t.TempDir())
	writePricingYAML(t, appDir, `version: 1
territories:
  - USA
  - ZZZ
base_territory: USA
price: "4.99"
`)

	fake := newFakeASCPricingServer(t)
	err := publishWithContext(context.Background(), publishOptions{
		store:          "appstore",
		appStoreClient: fake.client(time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)),
	}, appDir)
	if err == nil {
		t.Fatal("expected error for unknown territory ZZZ, got nil")
	}
	if !strings.Contains(err.Error(), `territory "ZZZ" is not in Apple's territory catalog`) {
		t.Errorf("unexpected error: %v", err)
	}
	if fake.totalWrites != 0 {
		t.Fatalf("totalWrites = %d, want 0", fake.totalWrites)
	}
}

func TestAppStorePricingDryRunShowsEqualizationsAndWritesNothing(t *testing.T) {
	appDir := writeValidTwoLanguageListings(t, t.TempDir())
	writePricingYAML(t, appDir, `version: 1
territories:
  - USA
  - CAN
  - JPN
available_in_new_territories: false
base_territory: USA
price: "4.99"
schedule:
  - start_date: "2026-12-20"
    end_date: "2026-12-27"
    price: "2.99"
`)

	fake := newFakeASCPricingServer(t)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	var runErr error
	output := captureStderr(t, func() {
		runErr = publishWithContext(context.Background(), publishOptions{
			store:          "appstore",
			dryRun:         true,
			appStoreClient: fake.client(now),
		}, appDir)
	})
	if runErr != nil {
		t.Fatalf("dry-run failed: %v", runErr)
	}
	if fake.totalWrites != 0 {
		t.Fatalf("dry-run sent %d writes, want 0", fake.totalWrites)
	}
	if fake.equalizationReads == 0 {
		t.Fatalf("expected dry-run to query price point equalizations")
	}
	for _, want := range []string{
		"App Store availability: create",
		"App Store pricing: create schedule (base USA: 4.99 USD [pp-usa-499])",
		"CAN: 6.99 CAD",
		"JPN: 800 JPY",
		"2026-12-20..2026-12-27",
		"CAN: 3.99 CAD",
		"JPN: 500 JPY",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("dry-run output missing %q:\n%s", want, output)
		}
	}
	// Territories excluded from pricing.yaml should not clutter dry-run output.
	if strings.Contains(output, "DEU: 5.99 EUR") {
		t.Errorf("dry-run output should filter equalizations to configured territories:\n%s", output)
	}
}

func TestAppStorePricingScheduledChangesAndIdempotency(t *testing.T) {
	appDir := writeValidTwoLanguageListings(t, t.TempDir())
	writePricingYAML(t, appDir, `version: 1
territories: all
base_territory: USA
price: "4.99"
schedule:
  - start_date: "2026-11-01"
    end_date: "2026-11-10"
    price: "0.99"
  - start_date: "2026-12-20"
    end_date: "2026-12-27"
    price: "2.99"
  - start_date: "2027-01-15"
    price_point: pp-usa-999
`)

	fake := newFakeASCPricingServer(t)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	opts := publishOptions{
		store:          "appstore",
		appStoreClient: fake.client(now),
	}

	if err := publishWithContext(context.Background(), opts, appDir); err != nil {
		t.Fatalf("first publish failed: %v", err)
	}
	if fake.schedule == nil {
		t.Fatal("expected schedule to be created")
	}
	wantIntervals := []appStoreManualPrice{
		{TerritoryID: "USA", PricePointID: "pp-usa-499", StartDate: "", EndDate: "2026-12-20"},
		{TerritoryID: "USA", PricePointID: "pp-usa-299", StartDate: "2026-12-20", EndDate: "2026-12-27"},
		{TerritoryID: "USA", PricePointID: "pp-usa-499", StartDate: "2026-12-27", EndDate: "2027-01-15"},
		{TerritoryID: "USA", PricePointID: "pp-usa-999", StartDate: "2027-01-15", EndDate: ""},
	}
	if len(fake.schedule.ManualPrices) != len(wantIntervals) {
		t.Fatalf("manual prices = %+v, want %+v", fake.schedule.ManualPrices, wantIntervals)
	}
	for i := range wantIntervals {
		if fake.schedule.ManualPrices[i] != wantIntervals[i] {
			t.Errorf("interval[%d] = %+v, want %+v", i, fake.schedule.ManualPrices[i], wantIntervals[i])
		}
	}

	// Simulate Apple returning today's start date on the first active interval;
	// a second run must still recognize it as unchanged.
	fake.schedule.ManualPrices[0].StartDate = "2026-12-09"
	if err := publishWithContext(context.Background(), opts, appDir); err != nil {
		t.Fatalf("second publish failed: %v", err)
	}
	if fake.scheduleCreates != 1 {
		t.Errorf("scheduleCreates after second run = %d, want 1", fake.scheduleCreates)
	}
}

func TestAppStorePricingFreeAppAndPreOrdersLifecycle(t *testing.T) {
	appDir := writeValidTwoLanguageListings(t, t.TempDir())
	writePricingYAML(t, appDir, `version: 1
territories:
  - USA
  - JPN
available_in_new_territories: false
base_territory: USA
price: free
pre_order:
  enabled: true
  release_date: "2027-02-01"
  territories:
    JPN:
      release_date: "2027-02-15"
`)

	fake := newFakeASCPricingServer(t)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	opts := publishOptions{
		store:          "appstore",
		appStoreClient: fake.client(now),
	}

	// 1. Initial creation with pre-orders and free price point.
	if err := publishWithContext(context.Background(), opts, appDir); err != nil {
		t.Fatalf("initial publish failed: %v", err)
	}
	if fake.schedule == nil || fake.schedule.ManualPrices[0].PricePointID != "pp-usa-free" {
		t.Fatalf("expected free price point pp-usa-free, got %+v", fake.schedule)
	}
	if ta := fake.territoryAvailabilities["USA"]; !ta.Available || !ta.PreOrderEnabled || ta.ReleaseDate != "2027-02-01" {
		t.Errorf("unexpected USA availability: %+v", ta)
	}
	if ta := fake.territoryAvailabilities["JPN"]; !ta.Available || !ta.PreOrderEnabled || ta.ReleaseDate != "2027-02-15" {
		t.Errorf("unexpected JPN availability: %+v", ta)
	}
	if ta := fake.territoryAvailabilities["GBR"]; ta.Available || ta.PreOrderEnabled {
		t.Errorf("unexpected GBR availability: %+v", ta)
	}

	// 2. Second run is a no-op.
	if err := publishWithContext(context.Background(), opts, appDir); err != nil {
		t.Fatalf("second publish failed: %v", err)
	}
	if fake.territoryPatches != 0 || fake.availabilityCreates != 1 || fake.scheduleCreates != 1 {
		t.Fatalf("expected no writes on second run: creates=%d patches=%d sched=%d", fake.availabilityCreates, fake.territoryPatches, fake.scheduleCreates)
	}

	// 3. Add GBR and disable pre-order in JPN: only GBR and JPN should be patched.
	writePricingYAML(t, appDir, `version: 1
territories:
  - USA
  - JPN
  - GBR
available_in_new_territories: false
base_territory: USA
price: free
pre_order:
  enabled: true
  release_date: "2027-02-01"
  territories:
    JPN:
      enabled: false
`)
	if err := publishWithContext(context.Background(), opts, appDir); err != nil {
		t.Fatalf("third publish failed: %v", err)
	}
	if fake.territoryPatches != 2 {
		t.Fatalf("territoryPatches = %d (%v), want 2 (GBR, JPN)", fake.territoryPatches, fake.patchedTerritories)
	}
	if ta := fake.territoryAvailabilities["GBR"]; !ta.Available || !ta.PreOrderEnabled || ta.ReleaseDate != "2027-02-01" {
		t.Errorf("unexpected GBR availability after patch: %+v", ta)
	}
	if ta := fake.territoryAvailabilities["JPN"]; !ta.Available || ta.PreOrderEnabled || ta.ReleaseDate != "" {
		t.Errorf("expected JPN pre-order disabled with cleared releaseDate, got %+v", ta)
	}

	// 4. Changing available_in_new_territories on existing availability must fail before any write.
	writePricingYAML(t, appDir, `version: 1
territories:
  - USA
  - JPN
  - GBR
available_in_new_territories: true
base_territory: USA
price: free
`)
	writesBefore := fake.totalWrites
	err := publishWithContext(context.Background(), opts, appDir)
	if err == nil {
		t.Fatal("expected error when available_in_new_territories differs from existing App Store Connect setting")
	}
	if !strings.Contains(err.Error(), "available_in_new_territories") {
		t.Errorf("unexpected error: %v", err)
	}
	if fake.totalWrites != writesBefore {
		t.Errorf("expected zero writes on available_in_new_territories mismatch, got %d new writes", fake.totalWrites-writesBefore)
	}
}

func TestGooglePlayPricingRejectedByValidation(t *testing.T) {
	t.Run("google_play section in app_store/pricing.yaml", func(t *testing.T) {
		appDir := writeValidTwoLanguageListings(t, t.TempDir())
		writePricingYAML(t, appDir, `version: 1
territories: all
base_territory: USA
price: "4.99"
google_play:
  price: "4.99"
`)
		err := publishWithContext(context.Background(), publishOptions{store: "all", dryRun: true}, appDir)
		if err == nil {
			t.Fatal("expected validation error for google_play inside app_store/pricing.yaml")
		}
		if !strings.Contains(err.Error(), "Google Play's API does not set a paid app's price or countries") {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("store/google_play/pricing.yaml file", func(t *testing.T) {
		appDir := writeValidTwoLanguageListings(t, t.TempDir())
		p := filepath.Join(appDir, "store", "google_play", "pricing.yaml")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("version: 1\nprice: \"4.99\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		err := publishWithContext(context.Background(), publishOptions{store: "play", dryRun: true}, appDir)
		if err == nil {
			t.Fatal("expected validation error for store/google_play/pricing.yaml")
		}
		if !strings.Contains(err.Error(), "google_play/pricing.yaml") || !strings.Contains(err.Error(), "Google Play's API does not set a paid app's price or countries") {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("google_play.price in store/listing.yaml", func(t *testing.T) {
		appDir := writeValidTwoLanguageListings(t, t.TempDir())
		manifestPath := filepath.Join(appDir, "store", "listing.yaml")
		raw, err := os.ReadFile(manifestPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(manifestPath, append(raw, []byte("  price: \"4.99\"\n")...), 0o644); err != nil {
			t.Fatal(err)
		}
		err = publishWithContext(context.Background(), publishOptions{store: "play", dryRun: true}, appDir)
		if err == nil {
			t.Fatal("expected validation error for google_play.price in listing.yaml")
		}
		if !strings.Contains(err.Error(), "google_play.price") || !strings.Contains(err.Error(), "Google Play's API does not set a paid app's price or countries") {
			t.Errorf("unexpected error: %v", err)
		}
	})
}

func TestAppStorePricingYAMLValidation(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name:    "duplicate territories after alpha-2 normalization",
			yaml:    "version: 1\nterritories: [US, USA]\n",
			wantErr: "duplicate territory USA",
		},
		{
			name:    "negative price",
			yaml:    "version: 1\nbase_territory: USA\nprice: \"-1.99\"\n",
			wantErr: "must not be negative",
		},
		{
			name:    "overlapping schedule intervals",
			yaml:    "version: 1\nbase_territory: USA\nprice: \"4.99\"\nschedule:\n  - start_date: \"2027-01-01\"\n    end_date: \"2027-01-10\"\n    price: \"2.99\"\n  - start_date: \"2027-01-05\"\n    price: \"0.99\"\n",
			wantErr: "overlaps",
		},
		{
			name:    "pre_order disabled with release_date",
			yaml:    "version: 1\nterritories: [USA]\npre_order:\n  enabled: false\n  release_date: \"2027-03-01\"\n",
			wantErr: "release_date cannot be set when pre_order.enabled is false",
		},
		{
			name:    "pre_order territory outside territories list",
			yaml:    "version: 1\nterritories: [USA]\npre_order:\n  territories:\n    JPN:\n      release_date: \"2027-03-01\"\n",
			wantErr: "must be listed in territories",
		},
		{
			name:    "missing base_territory for price",
			yaml:    "version: 1\nprice: \"4.99\"\n",
			wantErr: "base_territory is required",
		},
		{
			name:    "price and price_point mutually exclusive",
			yaml:    "version: 1\nbase_territory: USA\nprice: \"4.99\"\nprice_point: pp-usa-499\n",
			wantErr: "mutually exclusive",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			appDir := writeValidTwoLanguageListings(t, t.TempDir())
			writePricingYAML(t, appDir, tc.yaml)
			err := publishWithContext(context.Background(), publishOptions{store: "appstore", dryRun: true}, appDir)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("got error %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestAppStorePricingEdgeCases(t *testing.T) {
	t.Run("mid-sale schedule clamps active start date and resumes base price", func(t *testing.T) {
		appDir := writeValidTwoLanguageListings(t, t.TempDir())
		writePricingYAML(t, appDir, `version: 1
base_territory: USA
price: "4.99"
schedule:
  - start_date: "2026-12-01"
    end_date: "2026-12-15"
    price: "2.99"
`)
		fake := newFakeASCPricingServer(t)
		now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
		if err := publishWithContext(context.Background(), publishOptions{
			store:          "appstore",
			appStoreClient: fake.client(now),
		}, appDir); err != nil {
			t.Fatalf("publish failed: %v", err)
		}
		want := []appStoreManualPrice{
			{TerritoryID: "USA", PricePointID: "pp-usa-299", StartDate: "", EndDate: "2026-12-15"},
			{TerritoryID: "USA", PricePointID: "pp-usa-499", StartDate: "2026-12-15", EndDate: ""},
		}
		if len(fake.schedule.ManualPrices) != len(want) {
			t.Fatalf("manual prices = %+v, want %+v", fake.schedule.ManualPrices, want)
		}
		for i := range want {
			if fake.schedule.ManualPrices[i] != want[i] {
				t.Errorf("interval[%d] = %+v, want %+v", i, fake.schedule.ManualPrices[i], want[i])
			}
		}
	})

	t.Run("unknown explicit price_point fails before any write", func(t *testing.T) {
		appDir := writeValidTwoLanguageListings(t, t.TempDir())
		writePricingYAML(t, appDir, `version: 1
territories: all
base_territory: USA
price_point: pp-does-not-exist
`)
		fake := newFakeASCPricingServer(t)
		err := publishWithContext(context.Background(), publishOptions{
			store:          "appstore",
			appStoreClient: fake.client(time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)),
		}, appDir)
		if err == nil || !strings.Contains(err.Error(), `price_point "pp-does-not-exist" was not found in territory USA`) {
			t.Fatalf("unexpected error: %v", err)
		}
		if fake.totalWrites != 0 {
			t.Fatalf("totalWrites = %d, want 0", fake.totalWrites)
		}
	})

	t.Run("dry-run fails on unmatched price without writing", func(t *testing.T) {
		appDir := writeValidTwoLanguageListings(t, t.TempDir())
		writePricingYAML(t, appDir, `version: 1
base_territory: USA
price: "7.77"
`)
		fake := newFakeASCPricingServer(t)
		err := publishWithContext(context.Background(), publishOptions{
			store:          "appstore",
			dryRun:         true,
			appStoreClient: fake.client(time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)),
		}, appDir)
		if err == nil || !strings.Contains(err.Error(), `price "7.77" matches no App Store price point`) {
			t.Fatalf("unexpected error: %v", err)
		}
		if fake.totalWrites != 0 {
			t.Fatalf("totalWrites = %d, want 0", fake.totalWrites)
		}
	})

	t.Run("dry-run without credentials validates offline and warns", func(t *testing.T) {
		for _, k := range append(appStoreKeyEnv[:], notaryKeyEnv[:]...) {
			t.Setenv(k, "")
		}
		appDir := writeValidTwoLanguageListings(t, t.TempDir())
		writePricingYAML(t, appDir, `version: 1
territories: all
base_territory: USA
price: "4.99"
`)
		var runErr error
		output := captureStderr(t, func() {
			runErr = publishWithContext(context.Background(), publishOptions{
				store:  "appstore",
				dryRun: true,
			}, appDir)
		})
		if runErr != nil {
			t.Fatalf("offline dry-run failed: %v", runErr)
		}
		if !strings.Contains(output, "App Store Connect credentials not set") {
			t.Errorf("expected missing-credentials warning in output:\n%s", output)
		}
	})
}
