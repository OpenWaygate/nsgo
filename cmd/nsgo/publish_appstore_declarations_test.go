package main

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

const validFullAgeRatingYAML = `  advertising: false
  age_assurance: true
  dating_and_relationships: false
  gambling: false
  health_or_wellness_topics: false
  loot_box: false
  messaging_and_chat: true
  parental_controls: true
  shared_location: false
  social_media: true
  social_media_age_restricted: true
  unrestricted_web_access: false
  user_generated_content: true
  alcohol_tobacco_or_drug_use_or_references: NONE
  contests: INFREQUENT_OR_MILD
  gambling_simulated: NONE
  guns_or_other_weapons: NONE
  horror_or_fear_themes: NONE
  mature_or_suggestive_themes: NONE
  medical_or_treatment_information: NONE
  profanity_or_crude_humor: INFREQUENT
  sexual_content_graphic_and_nudity: NONE
  sexual_content_or_nudity: NONE
  violence_cartoon_or_fantasy: INFREQUENT_OR_MILD
  violence_realistic: NONE
  violence_realistic_prolonged_graphic_or_sadistic: NONE
  age_rating_override_v2: SIXTEEN_PLUS
  korea_age_rating_override: NONE
  developer_age_rating_info_url: https://example.com/age-rating
`

type fakeASCDeclarationsServer struct {
	t      *testing.T
	server *httptest.Server

	mu sync.Mutex

	appID           string
	bundleID        string
	appInfoID       string
	ageRatingID     string
	ageRatingAttrs  map[string]any
	contentRights   string
	encryptionDecls []ascResource
	encryptionDocs  map[string]ascResource
	uploadedBytes   map[string][]byte
	buildEncDecl    map[string]string
	eulaID          string
	eulaText        string
	eulaTerritories []string

	writes           []string
	lastAgePatch     map[string]any
	lastEULAPatch    map[string]any
	nextEncDeclIndex int
	nextEncDocIndex  int
}

func newFakeASCDeclarationsServer(t *testing.T, bundleID string) *fakeASCDeclarationsServer {
	t.Helper()
	f := &fakeASCDeclarationsServer{
		t:              t,
		appID:          "app-42",
		bundleID:       bundleID,
		appInfoID:      "info-42",
		ageRatingID:    "age-42",
		ageRatingAttrs: map[string]any{},
		encryptionDocs: map[string]ascResource{},
		uploadedBytes:  map[string][]byte{},
		buildEncDecl:   map[string]string{},
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeASCDeclarationsServer) client() *appStoreClient {
	return &appStoreClient{
		baseURL:    f.server.URL,
		httpClient: f.server.Client(),
	}
}

func (f *fakeASCDeclarationsServer) writeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.writes)
}

func (f *fakeASCDeclarationsServer) resetWrites() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = nil
	f.lastAgePatch = nil
	f.lastEULAPatch = nil
}

func (f *fakeASCDeclarationsServer) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if r.Method != http.MethodGet {
		f.writes = append(f.writes, r.Method+" "+r.URL.Path)
	}

	if docID, ok := strings.CutPrefix(r.URL.Path, "/upload/"); ok {
		data, _ := io.ReadAll(r.Body)
		f.uploadedBytes[docID] = append(f.uploadedBytes[docID], data...)
		w.WriteHeader(http.StatusOK)
		return
	}

	w.Header().Set("Content-Type", "application/json")

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/apps":
		if got := r.URL.Query().Get("filter[bundleId]"); got != f.bundleID {
			f.t.Errorf("filter[bundleId] = %q, want %q", got, f.bundleID)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"id": f.appID, "type": "apps"}},
		})

	case r.Method == http.MethodGet && r.URL.Path == "/v1/apps/"+f.appID:
		attrs := map[string]any{"bundleId": f.bundleID}
		if f.contentRights != "" {
			attrs["contentRightsDeclaration"] = f.contentRights
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"id": f.appID, "type": "apps", "attributes": attrs},
		})

	case r.Method == http.MethodPatch && r.URL.Path == "/v1/apps/"+f.appID:
		var body struct {
			Data struct {
				Attributes map[string]any `json:"attributes"`
			} `json:"data"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if v, ok := body.Data.Attributes["contentRightsDeclaration"].(string); ok {
			f.contentRights = v
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"id": f.appID, "type": "apps"},
		})

	case r.Method == http.MethodGet && r.URL.Path == "/v1/apps/"+f.appID+"/appInfos":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": f.appInfoID, "type": "appInfos", "attributes": map[string]any{"appStoreState": "PREPARE_FOR_SUBMISSION"}},
			},
		})

	case r.Method == http.MethodGet && r.URL.Path == "/v1/appInfos/"+f.appInfoID+"/ageRatingDeclaration":
		attrsCopy := map[string]any{}
		maps.Copy(attrsCopy, f.ageRatingAttrs)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"id":         f.ageRatingID,
				"type":       "ageRatingDeclarations",
				"attributes": attrsCopy,
			},
		})

	case r.Method == http.MethodPatch && r.URL.Path == "/v1/ageRatingDeclarations/"+f.ageRatingID:
		var body struct {
			Data struct {
				Attributes map[string]any `json:"attributes"`
			} `json:"data"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.lastAgePatch = map[string]any{}
		maps.Copy(f.lastAgePatch, body.Data.Attributes)
		for k, v := range body.Data.Attributes {
			if v == nil {
				delete(f.ageRatingAttrs, k)
			} else {
				f.ageRatingAttrs[k] = v
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"id": f.ageRatingID, "type": "ageRatingDeclarations"},
		})

	case r.Method == http.MethodGet && r.URL.Path == "/v1/apps/"+f.appID+"/appEncryptionDeclarations":
		_ = json.NewEncoder(w).Encode(map[string]any{"data": f.encryptionDecls})

	case r.Method == http.MethodPost && r.URL.Path == "/v1/appEncryptionDeclarations":
		var body struct {
			Data struct {
				Attributes map[string]any `json:"attributes"`
			} `json:"data"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.nextEncDeclIndex++
		id := "enc-" + string(rune('0'+f.nextEncDeclIndex))
		res := ascResource{
			Type:       "appEncryptionDeclarations",
			ID:         id,
			Attributes: body.Data.Attributes,
		}
		f.encryptionDecls = append(f.encryptionDecls, res)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": res})

	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/appEncryptionDeclarations/") && strings.HasSuffix(r.URL.Path, "/appEncryptionDeclarationDocument"):
		declID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/appEncryptionDeclarations/"), "/appEncryptionDeclarationDocument")
		doc, ok := f.encryptionDocs[declID]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errors": []map[string]any{{"status": "404", "code": "NOT_FOUND", "title": "Not Found"}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": doc})

	case r.Method == http.MethodPost && r.URL.Path == "/v1/appEncryptionDeclarationDocuments":
		var body struct {
			Data struct {
				Attributes struct {
					FileName string `json:"fileName"`
					FileSize int64  `json:"fileSize"`
				} `json:"attributes"`
				Relationships struct {
					AppEncryptionDeclaration struct {
						Data struct {
							ID string `json:"id"`
						} `json:"data"`
					} `json:"appEncryptionDeclaration"`
				} `json:"relationships"`
			} `json:"data"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.nextEncDocIndex++
		docID := "encdoc-" + string(rune('0'+f.nextEncDocIndex))
		declID := body.Data.Relationships.AppEncryptionDeclaration.Data.ID
		f.encryptionDocs[declID] = ascResource{
			Type: "appEncryptionDeclarationDocuments",
			ID:   docID,
			Attributes: map[string]any{
				"fileName": body.Data.Attributes.FileName,
				"fileSize": body.Data.Attributes.FileSize,
			},
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"id":   docID,
				"type": "appEncryptionDeclarationDocuments",
				"attributes": map[string]any{
					"uploadOperations": []map[string]any{
						{
							"method": http.MethodPut,
							"url":    f.server.URL + "/upload/" + docID,
							"offset": 0,
							"length": body.Data.Attributes.FileSize,
						},
					},
				},
			},
		})

	case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/v1/appEncryptionDeclarationDocuments/"):
		docID := strings.TrimPrefix(r.URL.Path, "/v1/appEncryptionDeclarationDocuments/")
		var body struct {
			Data struct {
				Attributes map[string]any `json:"attributes"`
			} `json:"data"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for declID, doc := range f.encryptionDocs {
			if doc.ID == docID {
				if sum, ok := body.Data.Attributes["sourceFileChecksum"].(string); ok {
					doc.Attributes["sourceFileChecksum"] = sum
				}
				f.encryptionDocs[declID] = doc
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": docID, "type": "appEncryptionDeclarationDocuments"}})

	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/builds/") && strings.HasSuffix(r.URL.Path, "/appEncryptionDeclaration"):
		buildID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/builds/"), "/appEncryptionDeclaration")
		declID := f.buildEncDecl[buildID]
		if declID == "" {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errors": []map[string]any{{"status": "404", "code": "NOT_FOUND", "title": "Not Found"}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"id": declID, "type": "appEncryptionDeclarations"},
		})

	case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/v1/builds/") && strings.HasSuffix(r.URL.Path, "/relationships/appEncryptionDeclaration"):
		buildID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/builds/"), "/relationships/appEncryptionDeclaration")
		var body struct {
			Data struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.buildEncDecl[buildID] = body.Data.ID
		w.WriteHeader(http.StatusNoContent)

	case r.Method == http.MethodGet && r.URL.Path == "/v1/apps/"+f.appID+"/endUserLicenseAgreement":
		if f.eulaID == "" {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errors": []map[string]any{{"status": "404", "code": "NOT_FOUND", "title": "Not Found"}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"id":         f.eulaID,
				"type":       "endUserLicenseAgreements",
				"attributes": map[string]any{"agreementText": f.eulaText},
			},
		})

	case r.Method == http.MethodGet && f.eulaID != "" && r.URL.Path == "/v1/endUserLicenseAgreements/"+f.eulaID+"/territories":
		items := make([]map[string]any, 0, len(f.eulaTerritories))
		for _, id := range f.eulaTerritories {
			items = append(items, map[string]any{"id": id, "type": "territories"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": items})

	case r.Method == http.MethodPost && r.URL.Path == "/v1/endUserLicenseAgreements":
		var body struct {
			Data struct {
				Attributes struct {
					AgreementText string `json:"agreementText"`
				} `json:"attributes"`
				Relationships struct {
					Territories struct {
						Data []struct {
							ID string `json:"id"`
						} `json:"data"`
					} `json:"territories"`
				} `json:"relationships"`
			} `json:"data"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.eulaID = "eula-1"
		f.eulaText = body.Data.Attributes.AgreementText
		f.eulaTerritories = nil
		for _, item := range body.Data.Relationships.Territories.Data {
			f.eulaTerritories = append(f.eulaTerritories, item.ID)
		}
		slices.Sort(f.eulaTerritories)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"id": f.eulaID, "type": "endUserLicenseAgreements"},
		})

	case r.Method == http.MethodPatch && f.eulaID != "" && r.URL.Path == "/v1/endUserLicenseAgreements/"+f.eulaID:
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		data, _ := body["data"].(map[string]any)
		f.lastEULAPatch = data
		if attrs, ok := data["attributes"].(map[string]any); ok {
			if text, ok := attrs["agreementText"].(string); ok {
				f.eulaText = text
			}
		}
		if rels, ok := data["relationships"].(map[string]any); ok {
			if terrs, ok := rels["territories"].(map[string]any); ok {
				if list, ok := terrs["data"].([]any); ok {
					f.eulaTerritories = nil
					for _, raw := range list {
						if m, ok := raw.(map[string]any); ok {
							if id, ok := m["id"].(string); ok {
								f.eulaTerritories = append(f.eulaTerritories, id)
							}
						}
					}
					slices.Sort(f.eulaTerritories)
				}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"id": f.eulaID, "type": "endUserLicenseAgreements"},
		})

	default:
		f.t.Errorf("unexpected App Store Connect request: %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestAppStoreDeclarationsSyncAndIdempotency(t *testing.T) {
	appDir := t.TempDir()
	docBytes := []byte("%PDF-1.7 export compliance filing")
	writeFiles(t, appDir, map[string]string{
		"nsgo.yaml": "name: Orbit Notes\nid: dev.example.orbit\nversion: 1.4.0\n",
		"store/app_store/declarations.yaml": "version: 1\n" +
			"age_rating:\n" + validFullAgeRatingYAML +
			"content_rights: DOES_NOT_USE_THIRD_PARTY_CONTENT\n" +
			"encryption:\n" +
			"  app_description: Uses custom end-to-end encryption for synced notebooks.\n" +
			"  contains_proprietary_cryptography: false\n" +
			"  contains_third_party_cryptography: true\n" +
			"  available_on_french_store: true\n" +
			"  document: export-compliance.pdf\n" +
			"  builds:\n" +
			"    - build-101\n" +
			"    - build-102\n" +
			"eula:\n" +
			"  file: eula.txt\n" +
			"  territories:\n" +
			"    - USA\n" +
			"    - CAN\n",
		"store/app_store/export-compliance.pdf": string(docBytes),
		"store/app_store/eula.txt":              "Custom License Terms\n\nAll rights reserved.\n",
	})

	fake := newFakeASCDeclarationsServer(t, "dev.example.orbit")

	// Dry-run first: prints diff and sends zero write requests.
	dryOut := captureStderr(t, func() {
		if err := publishWithContext(t.Context(), publishOptions{
			store:          "appstore",
			dryRun:         true,
			appStoreClient: fake.client(),
		}, appDir); err != nil {
			t.Fatalf("dry-run failed: %v", err)
		}
	})
	if fake.writeCount() != 0 {
		t.Fatalf("dry-run sent write requests: %v", fake.writes)
	}
	for _, want := range []string{
		"age_rating.age_assurance: <unset> -> true",
		"age_rating.social_media_age_restricted: <unset> -> true",
		"content_rights: <unset> -> DOES_NOT_USE_THIRD_PARTY_CONTENT",
		"encryption: create declaration",
		"encryption.document: upload export-compliance.pdf",
		"encryption.builds: assign build-101 -> <new>",
		"eula: create (territories: CAN, USA)",
	} {
		if !strings.Contains(dryOut, want) {
			t.Errorf("dry-run output missing %q:\n%s", want, dryOut)
		}
	}

	// First real publish: creates/patches all declarations.
	if err := publishWithContext(t.Context(), publishOptions{
		store:          "appstore",
		appStoreClient: fake.client(),
	}, appDir); err != nil {
		t.Fatalf("first publish failed: %v", err)
	}

	if fake.contentRights != "DOES_NOT_USE_THIRD_PARTY_CONTENT" {
		t.Errorf("contentRights = %q", fake.contentRights)
	}
	if fake.ageRatingAttrs["ageAssurance"] != true || fake.ageRatingAttrs["socialMediaAgeRestricted"] != true {
		t.Errorf("age rating new fields not applied: %+v", fake.ageRatingAttrs)
	}
	if fake.ageRatingAttrs["ageRatingOverrideV2"] != "SIXTEEN_PLUS" {
		t.Errorf("ageRatingOverrideV2 = %v", fake.ageRatingAttrs["ageRatingOverrideV2"])
	}
	if fake.ageRatingAttrs["developerAgeRatingInfoUrl"] != "https://example.com/age-rating" {
		t.Errorf("developerAgeRatingInfoUrl = %v", fake.ageRatingAttrs["developerAgeRatingInfoUrl"])
	}
	if len(fake.encryptionDecls) != 1 {
		t.Fatalf("encryptionDecls = %d, want 1", len(fake.encryptionDecls))
	}
	wantMD5 := md5.Sum(docBytes)
	doc := fake.encryptionDocs[fake.encryptionDecls[0].ID]
	if doc.Attributes["sourceFileChecksum"] != hex.EncodeToString(wantMD5[:]) {
		t.Errorf("uploaded doc checksum = %v, want %s", doc.Attributes["sourceFileChecksum"], hex.EncodeToString(wantMD5[:]))
	}
	if string(fake.uploadedBytes[doc.ID]) != string(docBytes) {
		t.Errorf("uploaded doc bytes = %q, want %q", fake.uploadedBytes[doc.ID], docBytes)
	}
	if fake.buildEncDecl["build-101"] != fake.encryptionDecls[0].ID || fake.buildEncDecl["build-102"] != fake.encryptionDecls[0].ID {
		t.Errorf("build encryption assignments = %+v", fake.buildEncDecl)
	}
	if fake.eulaText != "Custom License Terms\n\nAll rights reserved." {
		t.Errorf("eulaText = %q", fake.eulaText)
	}
	if !slices.Equal(fake.eulaTerritories, []string{"CAN", "USA"}) {
		t.Errorf("eulaTerritories = %v", fake.eulaTerritories)
	}

	// Second real publish: completely idempotent — zero write requests!
	fake.resetWrites()
	if err := publishWithContext(t.Context(), publishOptions{
		store:          "appstore",
		appStoreClient: fake.client(),
	}, appDir); err != nil {
		t.Fatalf("second publish failed: %v", err)
	}
	if fake.writeCount() != 0 {
		t.Fatalf("second publish sent unexpected write requests: %v", fake.writes)
	}

	// Partial update: change only one age rating field and EULA territories.
	replaceInFile(t, filepath.Join(appDir, "store/app_store/declarations.yaml"),
		"  gambling: false\n", "  gambling: true\n")
	replaceInFile(t, filepath.Join(appDir, "store/app_store/declarations.yaml"),
		"    - CAN\n", "    - CAN\n    - GBR\n")

	fake.resetWrites()
	if err := publishWithContext(t.Context(), publishOptions{
		store:          "appstore",
		appStoreClient: fake.client(),
	}, appDir); err != nil {
		t.Fatalf("partial update publish failed: %v", err)
	}
	wantWrites := []string{
		"PATCH /v1/ageRatingDeclarations/age-42",
		"PATCH /v1/endUserLicenseAgreements/eula-1",
	}
	if !slices.Equal(fake.writes, wantWrites) {
		t.Fatalf("partial update writes = %v, want %v", fake.writes, wantWrites)
	}
	if len(fake.lastAgePatch) != 1 || fake.lastAgePatch["gambling"] != true {
		t.Errorf("age rating patch should only contain gambling:true, got %+v", fake.lastAgePatch)
	}
	if _, hasAttrs := fake.lastEULAPatch["attributes"]; hasAttrs {
		t.Errorf("EULA patch should not re-send unchanged attributes: %+v", fake.lastEULAPatch)
	}
	if !slices.Equal(fake.eulaTerritories, []string{"CAN", "GBR", "USA"}) {
		t.Errorf("updated eulaTerritories = %v", fake.eulaTerritories)
	}
}

func TestAppStoreDeclarationsValidationFailsBeforeAnyRequest(t *testing.T) {
	tests := []struct {
		name     string
		yaml     string
		extra    map[string]string
		wantKeys []string
	}{
		{
			name: "unknown YAML key",
			yaml: "version: 1\ncontent_rights: DOES_NOT_USE_THIRD_PARTY_CONTENT\nmade_up_field: true\n",
			wantKeys: []string{
				"declarations.yaml",
				"made_up_field",
			},
		},
		{
			name: "wrong schema version",
			yaml: "version: 2\ncontent_rights: DOES_NOT_USE_THIRD_PARTY_CONTENT\n",
			wantKeys: []string{
				"declarations.yaml",
				"version",
			},
		},
		{
			name: "unknown age rating enum value",
			yaml: "version: 1\nage_rating:\n" + strings.Replace(validFullAgeRatingYAML, "violence_realistic: NONE", "violence_realistic: EXTREME", 1),
			wantKeys: []string{
				"declarations.yaml",
				"age_rating.violence_realistic",
				"EXTREME",
			},
		},
		{
			name: "missing required age rating question",
			yaml: "version: 1\nage_rating:\n" + strings.Replace(validFullAgeRatingYAML, "  age_assurance: true\n", "", 1),
			wantKeys: []string{
				"declarations.yaml",
				"age_rating.age_assurance",
			},
		},
		{
			name: "social media dependency violation",
			yaml: "version: 1\nage_rating:\n" + strings.Replace(validFullAgeRatingYAML, "  user_generated_content: true\n", "  user_generated_content: false\n", 1),
			wantKeys: []string{
				"declarations.yaml",
				"age_rating.social_media",
				"user_generated_content",
			},
		},
		{
			name: "unknown content rights value",
			yaml: "version: 1\ncontent_rights: MAYBE\n",
			wantKeys: []string{
				"declarations.yaml",
				"content_rights",
				"MAYBE",
			},
		},
		{
			name: "exempt encryption in declarations file",
			yaml: "version: 1\nencryption:\n  app_description: HTTPS only\n  contains_proprietary_cryptography: false\n  contains_third_party_cryptography: false\n  available_on_french_store: true\n",
			wantKeys: []string{
				"declarations.yaml",
				"encryption",
				"ITSAppUsesNonExemptEncryption",
			},
		},
		{
			name: "missing encryption document file",
			yaml: "version: 1\nencryption:\n  app_description: Custom cipher\n  contains_proprietary_cryptography: true\n  contains_third_party_cryptography: false\n  available_on_french_store: false\n  document: missing.pdf\n",
			wantKeys: []string{
				"declarations.yaml",
				"encryption.document",
			},
		},
		{
			name: "invalid EULA territory code",
			yaml: "version: 1\neula:\n  text: Custom terms\n  territories:\n    - US\n",
			wantKeys: []string{
				"declarations.yaml",
				"eula.territories[0]",
				"US",
			},
		},
		{
			name: "both EULA text and file",
			yaml: "version: 1\neula:\n  text: Inline\n  file: eula.txt\n  territories:\n    - USA\n",
			extra: map[string]string{
				"store/app_store/eula.txt": "File terms",
			},
			wantKeys: []string{
				"declarations.yaml",
				"eula",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			appDir := t.TempDir()
			files := map[string]string{
				"nsgo.yaml":                         "name: Demo\nid: dev.example.demo\nversion: 1.0.0\n",
				"store/app_store/declarations.yaml": tc.yaml,
			}
			maps.Copy(files, tc.extra)
			writeFiles(t, appDir, files)

			var hitServer bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hitServer = true
				t.Errorf("HTTP request %s %s sent despite validation error", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer srv.Close()

			err := publishWithContext(t.Context(), publishOptions{
				store:          "appstore",
				appStoreClient: &appStoreClient{baseURL: srv.URL, httpClient: srv.Client()},
			}, appDir)
			if err == nil {
				t.Fatalf("expected validation error, got nil")
			}
			if hitServer {
				t.Fatalf("server was hit before validation failed")
			}
			for _, want := range tc.wantKeys {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err.Error(), want)
				}
			}
		})
	}
}

func TestAppStoreDeclarationsOfflineDryRunNeedsNoCredentials(t *testing.T) {
	appDir := writeValidTwoLanguageListings(t, t.TempDir())
	writeFiles(t, appDir, map[string]string{
		"store/app_store/declarations.yaml": "version: 1\nage_rating:\n" + validFullAgeRatingYAML + "content_rights: DOES_NOT_USE_THIRD_PARTY_CONTENT\n",
	})
	t.Setenv("NSGO_APP_STORE_KEY", "")
	t.Setenv("NSGO_APP_STORE_KEY_ID", "")
	t.Setenv("NSGO_APP_STORE_ISSUER", "")
	t.Setenv("NSGO_NOTARY_KEY", "")
	t.Setenv("NSGO_NOTARY_KEY_ID", "")
	t.Setenv("NSGO_NOTARY_ISSUER", "")

	out := captureStderr(t, func() {
		if err := publishWithContext(t.Context(), publishOptions{
			store:  "appstore",
			dryRun: true,
		}, appDir); err != nil {
			t.Fatalf("offline dry-run with listings + declarations failed: %v", err)
		}
	})
	if !strings.Contains(out, "validated App Store declarations") {
		t.Errorf("expected declarations validation summary in output:\n%s", out)
	}
}

func TestComplianceAgeRatingReminderSuppressedByDeclarationsFile(t *testing.T) {
	appDir := t.TempDir()
	writeFiles(t, appDir, map[string]string{
		"nsgo.yaml": `name: Demo
id: dev.example.demo
version: 1.0.0
updates:
  channel: store
compliance:
  app_store:
    age_rating: false
`,
	})

	p, err := load(appDir)
	if err != nil {
		t.Fatal(err)
	}

	// Without declarations.yaml: reminder fires.
	out := captureStderr(t, func() {
		if err := p.checkStoreCompliance([]string{"ios"}); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "compliance.app_store.age_rating") {
		t.Fatalf("expected age_rating reminder without declarations.yaml, got %q", out)
	}

	// With declarations.yaml containing only content_rights: reminder still fires.
	writeFiles(t, appDir, map[string]string{
		"store/app_store/declarations.yaml": "version: 1\ncontent_rights: DOES_NOT_USE_THIRD_PARTY_CONTENT\n",
	})
	out = captureStderr(t, func() {
		if err := p.checkStoreCompliance([]string{"ios"}); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "compliance.app_store.age_rating") {
		t.Fatalf("expected age_rating reminder when age_rating is omitted, got %q", out)
	}

	// With declarations.yaml declaring age_rating: reminder no longer fires.
	writeFiles(t, appDir, map[string]string{
		"store/app_store/declarations.yaml": "version: 1\nage_rating:\n" + validFullAgeRatingYAML,
	})
	out = captureStderr(t, func() {
		if err := p.checkStoreCompliance([]string{"ios"}); err != nil {
			t.Fatal(err)
		}
	})
	if strings.Contains(out, "compliance.app_store.age_rating") {
		t.Fatalf("expected age_rating reminder to be suppressed, got %q", out)
	}

	// Invalid declarations.yaml fails compliance check.
	if err := os.WriteFile(filepath.Join(appDir, "store/app_store/declarations.yaml"), []byte("version: 1\ncontent_rights: INVALID\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := p.checkStoreCompliance([]string{"ios"}); err == nil || !strings.Contains(err.Error(), "content_rights") {
		t.Fatalf("expected invalid declarations.yaml error, got %v", err)
	}
}

func TestAppStoreDeclarationsEdgeCases(t *testing.T) {
	t.Run("ignores expired encryption declaration and updates EULA text only", func(t *testing.T) {
		appDir := t.TempDir()
		writeFiles(t, appDir, map[string]string{
			"nsgo.yaml": "name: Orbit\nid: dev.example.orbit\nversion: 1.0.0\n",
			"store/app_store/declarations.yaml": `version: 1
encryption:
  app_description: Custom cipher
  contains_proprietary_cryptography: true
  contains_third_party_cryptography: false
  available_on_french_store: false
eula:
  text: Updated EULA v2
  territories:
    - USA
`,
		})
		fake := newFakeASCDeclarationsServer(t, "dev.example.orbit")
		fake.encryptionDecls = []ascResource{
			{
				Type: "appEncryptionDeclarations",
				ID:   "enc-expired",
				Attributes: map[string]any{
					"appDescription":                  "Custom cipher",
					"containsProprietaryCryptography": true,
					"containsThirdPartyCryptography":  false,
					"availableOnFrenchStore":          false,
					"appEncryptionDeclarationState":   "EXPIRED",
				},
			},
		}
		fake.eulaID = "eula-1"
		fake.eulaText = "Old EULA v1"
		fake.eulaTerritories = []string{"USA"}

		if err := publishWithContext(t.Context(), publishOptions{
			store:          "appstore",
			appStoreClient: fake.client(),
		}, appDir); err != nil {
			t.Fatalf("publish failed: %v", err)
		}
		if len(fake.encryptionDecls) != 2 {
			t.Fatalf("expected new encryption declaration alongside expired one, got %d", len(fake.encryptionDecls))
		}
		if fake.eulaText != "Updated EULA v2" {
			t.Errorf("eulaText = %q", fake.eulaText)
		}
		if _, hasRels := fake.lastEULAPatch["relationships"]; hasRels {
			t.Errorf("EULA text-only patch should not re-send unchanged territories: %+v", fake.lastEULAPatch)
		}
	})

	t.Run("clears social_media_age_restricted when social_media flips to false", func(t *testing.T) {
		appDir := t.TempDir()
		noSocialYAML := strings.Replace(validFullAgeRatingYAML, "  social_media: true\n", "  social_media: false\n", 1)
		noSocialYAML = strings.Replace(noSocialYAML, "  social_media_age_restricted: true\n", "", 1)
		writeFiles(t, appDir, map[string]string{
			"nsgo.yaml":                         "name: Orbit\nid: dev.example.orbit\nversion: 1.0.0\n",
			"store/app_store/declarations.yaml": "version: 1\nage_rating:\n" + noSocialYAML,
		})
		fake := newFakeASCDeclarationsServer(t, "dev.example.orbit")
		fake.ageRatingAttrs["socialMedia"] = true
		fake.ageRatingAttrs["socialMediaAgeRestricted"] = true

		if err := publishWithContext(t.Context(), publishOptions{
			store:          "appstore",
			appStoreClient: fake.client(),
		}, appDir); err != nil {
			t.Fatalf("publish failed: %v", err)
		}
		if fake.ageRatingAttrs["socialMedia"] != false || fake.ageRatingAttrs["socialMediaAgeRestricted"] != false {
			t.Errorf("expected socialMedia and socialMediaAgeRestricted to be false, got %+v", fake.ageRatingAttrs)
		}
	})
}
