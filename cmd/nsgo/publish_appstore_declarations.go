package main

// App Store Connect age rating, content rights, encryption declaration and EULA
// schemas and request flows follow rorkai/App-Store-Connect-CLI,
// https://github.com/rorkai/App-Store-Connect-CLI, Copyright (c) 2026 Rudrank
// Riyam, licensed under the MIT License (NOTICE).

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const appStoreDeclarationsSchemaVersion = 1

// appStoreDeclarationsFile is store/app_store/declarations.yaml.
type appStoreDeclarationsFile struct {
	Version       int                       `yaml:"version"`
	AgeRating     *appStoreAgeRatingConfig  `yaml:"age_rating"`
	ContentRights string                    `yaml:"content_rights"`
	Encryption    *appStoreEncryptionConfig `yaml:"encryption"`
	EULA          *appStoreEULAConfig       `yaml:"eula"`
}

// appStoreAgeRatingConfig holds Apple's App Store Connect age rating questionnaire.
type appStoreAgeRatingConfig struct {
	// Boolean content descriptors.
	Advertising              *bool `yaml:"advertising"`
	AgeAssurance             *bool `yaml:"age_assurance"`
	DatingAndRelationships   *bool `yaml:"dating_and_relationships"`
	Gambling                 *bool `yaml:"gambling"`
	HealthOrWellnessTopics   *bool `yaml:"health_or_wellness_topics"`
	LootBox                  *bool `yaml:"loot_box"`
	MessagingAndChat         *bool `yaml:"messaging_and_chat"`
	ParentalControls         *bool `yaml:"parental_controls"`
	SharedLocation           *bool `yaml:"shared_location"`
	SocialMedia              *bool `yaml:"social_media"`
	SocialMediaAgeRestricted *bool `yaml:"social_media_age_restricted"`
	UnrestrictedWebAccess    *bool `yaml:"unrestricted_web_access"`
	UserGeneratedContent     *bool `yaml:"user_generated_content"`

	// Enum content descriptors.
	AlcoholTobaccoOrDrugUseOrReferences         string `yaml:"alcohol_tobacco_or_drug_use_or_references"`
	Contests                                    string `yaml:"contests"`
	GamblingSimulated                           string `yaml:"gambling_simulated"`
	GunsOrOtherWeapons                          string `yaml:"guns_or_other_weapons"`
	HorrorOrFearThemes                          string `yaml:"horror_or_fear_themes"`
	MatureOrSuggestiveThemes                    string `yaml:"mature_or_suggestive_themes"`
	MedicalOrTreatmentInformation               string `yaml:"medical_or_treatment_information"`
	ProfanityOrCrudeHumor                       string `yaml:"profanity_or_crude_humor"`
	SexualContentGraphicAndNudity               string `yaml:"sexual_content_graphic_and_nudity"`
	SexualContentOrNudity                       string `yaml:"sexual_content_or_nudity"`
	ViolenceCartoonOrFantasy                    string `yaml:"violence_cartoon_or_fantasy"`
	ViolenceRealistic                           string `yaml:"violence_realistic"`
	ViolenceRealisticProlongedGraphicOrSadistic string `yaml:"violence_realistic_prolonged_graphic_or_sadistic"`

	// Optional overrides and metadata.
	KidsAgeBand                    string  `yaml:"kids_age_band"`
	AgeRatingOverride              string  `yaml:"age_rating_override"`
	AgeRatingOverrideV2            string  `yaml:"age_rating_override_v2"`
	KoreaAgeRatingOverride         string  `yaml:"korea_age_rating_override"`
	GracRatingClassificationNumber *string `yaml:"grac_rating_classification_number"`
	DeveloperAgeRatingInfoURL      string  `yaml:"developer_age_rating_info_url"`
}

// appStoreEncryptionConfig declares a non-exempt encryption declaration,
// optional export compliance document, and optional build assignments.
type appStoreEncryptionConfig struct {
	AppDescription                  string   `yaml:"app_description"`
	ContainsProprietaryCryptography *bool    `yaml:"contains_proprietary_cryptography"`
	ContainsThirdPartyCryptography  *bool    `yaml:"contains_third_party_cryptography"`
	AvailableOnFrenchStore          *bool    `yaml:"available_on_french_store"`
	Document                        string   `yaml:"document"`
	Builds                          []string `yaml:"builds"`
}

// appStoreEULAConfig declares a custom End User License Agreement and its territories.
type appStoreEULAConfig struct {
	Text        string   `yaml:"text"`
	File        string   `yaml:"file"`
	Territories []string `yaml:"territories"`
}

// appStoreDeclarations holds parsed, resolved App Store declarations ready for validation and sync.
type appStoreDeclarations struct {
	Path            string
	ListingsDir     string
	File            appStoreDeclarationsFile
	DocumentPath    string
	EULAText        string
	EULATerritories []string
}

var (
	validDeclarationAgeRatingLevels = []string{
		"NONE",
		"INFREQUENT_OR_MILD",
		"FREQUENT_OR_INTENSE",
		"INFREQUENT",
		"FREQUENT",
	}
	validKidsAgeBands = []string{
		"FIVE_AND_UNDER",
		"SIX_TO_EIGHT",
		"NINE_TO_ELEVEN",
	}
	validAgeRatingOverrides = []string{
		"NONE",
		"NINE_PLUS",
		"THIRTEEN_PLUS",
		"SIXTEEN_PLUS",
		"SEVENTEEN_PLUS",
		"UNRATED",
	}
	validAgeRatingOverridesV2 = []string{
		"NONE",
		"NINE_PLUS",
		"THIRTEEN_PLUS",
		"SIXTEEN_PLUS",
		"EIGHTEEN_PLUS",
		"UNRATED",
	}
	validKoreaAgeRatingOverrides = []string{
		"NONE",
		"ALL",
		"TWELVE_PLUS",
		"FIFTEEN_PLUS",
		"NINETEEN_PLUS",
	}
	validContentRightsValues = []string{
		"DOES_NOT_USE_THIRD_PARTY_CONTENT",
		"USES_THIRD_PARTY_CONTENT",
	}
)

func appStoreDeclarationsPath(listingsDir string) string {
	return filepath.Join(listingsDir, "app_store", "declarations.yaml")
}

// loadOptionalAppStoreDeclarations loads and validates store/app_store/declarations.yaml
// when present. If the file does not exist, it returns (nil, nil).
func loadOptionalAppStoreDeclarations(listingsDir string) (*appStoreDeclarations, error) {
	absListings, err := filepath.Abs(listingsDir)
	if err != nil {
		return nil, err
	}
	declPath := appStoreDeclarationsPath(absListings)
	data, err := os.ReadFile(declPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("%s: %w", rel(declPath), err)
	}
	var file appStoreDeclarationsFile
	if err := decodeStrictYAML(data, &file); err != nil {
		return nil, fmt.Errorf("%s: %w", rel(declPath), err)
	}
	decl := &appStoreDeclarations{
		Path:        declPath,
		ListingsDir: absListings,
		File:        file,
	}
	if err := decl.resolveAndValidate(); err != nil {
		return nil, err
	}
	return decl, nil
}

func (d *appStoreDeclarations) resolveAndValidate() error {
	prefix := rel(d.Path)
	var errs []string
	addErr := func(key, format string, args ...any) {
		errs = append(errs, fmt.Sprintf("%s: %s: %s", prefix, key, fmt.Sprintf(format, args...)))
	}

	if d.File.Version != appStoreDeclarationsSchemaVersion {
		addErr("version", "must be %d (got %d)", appStoreDeclarationsSchemaVersion, d.File.Version)
	}

	if d.File.AgeRating == nil && strings.TrimSpace(d.File.ContentRights) == "" && d.File.Encryption == nil && d.File.EULA == nil {
		errs = append(errs, fmt.Sprintf("%s: declare at least one of age_rating, content_rights, encryption or eula", prefix))
	}

	if ar := d.File.AgeRating; ar != nil {
		validateAgeRatingConfig(ar, addErr)
	}

	if cr := strings.TrimSpace(d.File.ContentRights); cr != "" {
		if !slices.Contains(validContentRightsValues, cr) {
			addErr("content_rights", "unknown value %q (allowed: %s)", cr, strings.Join(validContentRightsValues, ", "))
		}
		d.File.ContentRights = cr
	}

	declDir := filepath.Dir(d.Path)

	if enc := d.File.Encryption; enc != nil {
		enc.AppDescription = strings.TrimSpace(enc.AppDescription)
		if enc.AppDescription == "" {
			addErr("encryption.app_description", "is required")
		}
		if enc.ContainsProprietaryCryptography == nil {
			addErr("encryption.contains_proprietary_cryptography", "is required")
		}
		if enc.ContainsThirdPartyCryptography == nil {
			addErr("encryption.contains_third_party_cryptography", "is required")
		}
		if enc.AvailableOnFrenchStore == nil {
			addErr("encryption.available_on_french_store", "is required")
		}
		if enc.ContainsProprietaryCryptography != nil && enc.ContainsThirdPartyCryptography != nil &&
			!*enc.ContainsProprietaryCryptography && !*enc.ContainsThirdPartyCryptography {
			addErr("encryption", "at least one of contains_proprietary_cryptography or contains_third_party_cryptography must be true (exempt apps should set apple.info.ITSAppUsesNonExemptEncryption: false in nsgo.yaml)")
		}
		if doc := strings.TrimSpace(enc.Document); doc != "" {
			resolved, err := resolveDeclarationFile(d.ListingsDir, declDir, doc)
			if err != nil {
				addErr("encryption.document", "%v", err)
			} else {
				d.DocumentPath = resolved
			}
		}
		seenBuilds := map[string]bool{}
		for i, rawID := range enc.Builds {
			id := strings.TrimSpace(rawID)
			if id == "" {
				addErr(fmt.Sprintf("encryption.builds[%d]", i), "must not be empty")
				continue
			}
			if seenBuilds[id] {
				addErr(fmt.Sprintf("encryption.builds[%d]", i), "duplicate build ID %q", id)
				continue
			}
			seenBuilds[id] = true
			enc.Builds[i] = id
		}
	}

	if eula := d.File.EULA; eula != nil {
		inlineText := normalizeListingText(eula.Text)
		fileRef := strings.TrimSpace(eula.File)
		switch {
		case inlineText != "" && fileRef != "":
			addErr("eula", "cannot specify both text and file")
		case inlineText == "" && fileRef == "":
			addErr("eula.text", "either text or file is required")
		case fileRef != "":
			resolved, err := resolveDeclarationFile(d.ListingsDir, declDir, fileRef)
			if err != nil {
				addErr("eula.file", "%v", err)
			} else {
				raw, err := os.ReadFile(resolved)
				if err != nil {
					addErr("eula.file", "%v", err)
				} else {
					text := normalizeListingText(string(raw))
					if text == "" {
						addErr("eula.file", "%s is empty", rel(resolved))
					} else {
						d.EULAText = text
					}
				}
			}
		default:
			d.EULAText = inlineText
		}

		if len(eula.Territories) == 0 {
			addErr("eula.territories", "at least one territory is required")
		} else {
			seen := map[string]bool{}
			territories := make([]string, 0, len(eula.Territories))
			for i, raw := range eula.Territories {
				code := strings.TrimSpace(raw)
				if !isValidASCTerritoryCode(code) {
					addErr(fmt.Sprintf("eula.territories[%d]", i), "invalid territory code %q (expected 3-letter uppercase ISO 3166-1 alpha-3 code, e.g. USA)", raw)
					continue
				}
				if seen[code] {
					addErr(fmt.Sprintf("eula.territories[%d]", i), "duplicate territory %q", code)
					continue
				}
				seen[code] = true
				territories = append(territories, code)
			}
			slices.Sort(territories)
			d.EULATerritories = territories
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("App Store declarations validation failed:\n  %s", strings.Join(errs, "\n  "))
	}
	return nil
}

func validateAgeRatingConfig(ar *appStoreAgeRatingConfig, addErr func(key, format string, args ...any)) {
	for _, f := range ageRatingBoolFields(ar) {
		if f.required && f.value == nil {
			addErr("age_rating."+f.yamlKey, "is required")
		}
	}
	if ar.SocialMedia != nil && *ar.SocialMedia && ar.SocialMediaAgeRestricted == nil {
		addErr("age_rating.social_media_age_restricted", "is required when social_media is true")
	}
	if ar.SocialMedia != nil && *ar.SocialMedia && ar.UserGeneratedContent != nil && !*ar.UserGeneratedContent {
		addErr("age_rating.social_media", "true requires age_rating.user_generated_content to be true")
	}
	if ar.SocialMediaAgeRestricted != nil && *ar.SocialMediaAgeRestricted {
		if ar.SocialMedia != nil && !*ar.SocialMedia {
			addErr("age_rating.social_media_age_restricted", "true requires age_rating.social_media to be true")
		}
		if ar.AgeAssurance != nil && !*ar.AgeAssurance {
			addErr("age_rating.social_media_age_restricted", "true requires age_rating.age_assurance to be true")
		}
		if ar.UserGeneratedContent != nil && !*ar.UserGeneratedContent {
			addErr("age_rating.social_media_age_restricted", "true requires age_rating.user_generated_content to be true")
		}
	}

	for _, f := range ageRatingEnumFields(ar) {
		val := strings.TrimSpace(*f.value)
		*f.value = val
		if val == "" {
			if f.required {
				addErr("age_rating."+f.yamlKey, "is required (allowed: %s)", strings.Join(f.allowed, ", "))
			}
			continue
		}
		if !slices.Contains(f.allowed, val) {
			addErr("age_rating."+f.yamlKey, "unknown value %q (allowed: %s)", val, strings.Join(f.allowed, ", "))
		}
	}

	if ar.GracRatingClassificationNumber != nil {
		trimmed := strings.TrimSpace(*ar.GracRatingClassificationNumber)
		*ar.GracRatingClassificationNumber = trimmed
	}

	if rawURL := strings.TrimSpace(ar.DeveloperAgeRatingInfoURL); rawURL != "" {
		ar.DeveloperAgeRatingInfoURL = rawURL
		if err := validateHTTPURL(rawURL); err != nil {
			addErr("age_rating.developer_age_rating_info_url", "%v", err)
		}
	}
}

type ageRatingBoolField struct {
	yamlKey  string
	apiKey   string
	value    *bool
	required bool
}

func ageRatingBoolFields(ar *appStoreAgeRatingConfig) []ageRatingBoolField {
	return []ageRatingBoolField{
		{"advertising", "advertising", ar.Advertising, true},
		{"age_assurance", "ageAssurance", ar.AgeAssurance, true},
		{"dating_and_relationships", "datingAndRelationships", ar.DatingAndRelationships, true},
		{"gambling", "gambling", ar.Gambling, true},
		{"health_or_wellness_topics", "healthOrWellnessTopics", ar.HealthOrWellnessTopics, true},
		{"loot_box", "lootBox", ar.LootBox, true},
		{"messaging_and_chat", "messagingAndChat", ar.MessagingAndChat, true},
		{"parental_controls", "parentalControls", ar.ParentalControls, true},
		{"shared_location", "sharedLocation", ar.SharedLocation, true},
		{"social_media", "socialMedia", ar.SocialMedia, true},
		{"social_media_age_restricted", "socialMediaAgeRestricted", ar.SocialMediaAgeRestricted, false},
		{"unrestricted_web_access", "unrestrictedWebAccess", ar.UnrestrictedWebAccess, true},
		{"user_generated_content", "userGeneratedContent", ar.UserGeneratedContent, true},
	}
}

type ageRatingEnumField struct {
	yamlKey  string
	apiKey   string
	value    *string
	allowed  []string
	required bool
}

func ageRatingEnumFields(ar *appStoreAgeRatingConfig) []ageRatingEnumField {
	return []ageRatingEnumField{
		{"alcohol_tobacco_or_drug_use_or_references", "alcoholTobaccoOrDrugUseOrReferences", &ar.AlcoholTobaccoOrDrugUseOrReferences, validDeclarationAgeRatingLevels, true},
		{"contests", "contests", &ar.Contests, validDeclarationAgeRatingLevels, true},
		{"gambling_simulated", "gamblingSimulated", &ar.GamblingSimulated, validDeclarationAgeRatingLevels, true},
		{"guns_or_other_weapons", "gunsOrOtherWeapons", &ar.GunsOrOtherWeapons, validDeclarationAgeRatingLevels, true},
		{"horror_or_fear_themes", "horrorOrFearThemes", &ar.HorrorOrFearThemes, validDeclarationAgeRatingLevels, true},
		{"mature_or_suggestive_themes", "matureOrSuggestiveThemes", &ar.MatureOrSuggestiveThemes, validDeclarationAgeRatingLevels, true},
		{"medical_or_treatment_information", "medicalOrTreatmentInformation", &ar.MedicalOrTreatmentInformation, validDeclarationAgeRatingLevels, true},
		{"profanity_or_crude_humor", "profanityOrCrudeHumor", &ar.ProfanityOrCrudeHumor, validDeclarationAgeRatingLevels, true},
		{"sexual_content_graphic_and_nudity", "sexualContentGraphicAndNudity", &ar.SexualContentGraphicAndNudity, validDeclarationAgeRatingLevels, true},
		{"sexual_content_or_nudity", "sexualContentOrNudity", &ar.SexualContentOrNudity, validDeclarationAgeRatingLevels, true},
		{"violence_cartoon_or_fantasy", "violenceCartoonOrFantasy", &ar.ViolenceCartoonOrFantasy, validDeclarationAgeRatingLevels, true},
		{"violence_realistic", "violenceRealistic", &ar.ViolenceRealistic, validDeclarationAgeRatingLevels, true},
		{"violence_realistic_prolonged_graphic_or_sadistic", "violenceRealisticProlongedGraphicOrSadistic", &ar.ViolenceRealisticProlongedGraphicOrSadistic, validDeclarationAgeRatingLevels, true},
		{"kids_age_band", "kidsAgeBand", &ar.KidsAgeBand, validKidsAgeBands, false},
		{"age_rating_override", "ageRatingOverride", &ar.AgeRatingOverride, validAgeRatingOverrides, false},
		{"age_rating_override_v2", "ageRatingOverrideV2", &ar.AgeRatingOverrideV2, validAgeRatingOverridesV2, false},
		{"korea_age_rating_override", "koreaAgeRatingOverride", &ar.KoreaAgeRatingOverride, validKoreaAgeRatingOverrides, false},
	}
}

func resolveDeclarationFile(listingsDir, declDir, rawPath string) (string, error) {
	resolved, err := resolveSafeMediaPath(listingsDir, declDir, rawPath)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(resolved)
	if err != nil {
		return "", fmt.Errorf("%s: %w", rel(resolved), err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%s: symlinks are not allowed", rel(resolved))
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s is a directory, expected a file", rel(resolved))
	}
	if info.Size() == 0 {
		return "", fmt.Errorf("%s is empty", rel(resolved))
	}
	return resolved, nil
}

func isValidASCTerritoryCode(code string) bool {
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

// hasAppStoreAgeRatingDeclaration reports whether the project's store/app_store/declarations.yaml
// exists and declares a valid age_rating section.
func (p *project) hasAppStoreAgeRatingDeclaration() (bool, error) {
	if p.Dir == "" && p.Store.Dir == "" {
		return false, nil
	}
	listingsDir := p.Store.Dir
	if listingsDir == "" {
		listingsDir = p.resolve(defaultStoreListingsDir)
	}
	decl, err := loadOptionalAppStoreDeclarations(listingsDir)
	if err != nil {
		return false, err
	}
	return decl != nil && decl.File.AgeRating != nil, nil
}

// syncAppStoreDeclarations reads live App Store Connect declarations, diffs them
// against decl, and applies only the differing fields unless dryRun is true.
func syncAppStoreDeclarations(ctx context.Context, client *appStoreClient, appID, bundleID, appInfoID string, decl *appStoreDeclarations, dryRun bool) ([]string, error) {
	if decl == nil {
		return nil, nil
	}
	if client == nil {
		var err error
		client, err = newAppStoreClientFromEnv()
		if err != nil {
			return nil, err
		}
	}
	resolvedAppID, err := client.resolveAppID(ctx, appID, bundleID)
	if err != nil {
		return nil, err
	}

	var changes []string

	if decl.File.AgeRating != nil {
		if appInfoID == "" {
			appInfoID, err = client.resolveAppInfoID(ctx, resolvedAppID)
			if err != nil {
				return nil, err
			}
		}
		ageChanges, err := client.syncAgeRatingDeclaration(ctx, appInfoID, decl.File.AgeRating, dryRun)
		if err != nil {
			return nil, err
		}
		changes = append(changes, ageChanges...)
	}

	if decl.File.ContentRights != "" {
		crChanges, err := client.syncContentRightsDeclaration(ctx, resolvedAppID, decl.File.ContentRights, dryRun)
		if err != nil {
			return nil, err
		}
		changes = append(changes, crChanges...)
	}

	if decl.File.Encryption != nil {
		encChanges, err := client.syncEncryptionDeclaration(ctx, resolvedAppID, decl.File.Encryption, decl.DocumentPath, dryRun)
		if err != nil {
			return nil, err
		}
		changes = append(changes, encChanges...)
	}

	if decl.File.EULA != nil {
		eulaChanges, err := client.syncEULA(ctx, resolvedAppID, decl.EULAText, decl.EULATerritories, dryRun)
		if err != nil {
			return nil, err
		}
		changes = append(changes, eulaChanges...)
	}

	return changes, nil
}

func (c *appStoreClient) syncAgeRatingDeclaration(ctx context.Context, appInfoID string, desired *appStoreAgeRatingConfig, dryRun bool) ([]string, error) {
	var resp ascSingleResponse
	if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/appInfos/%s/ageRatingDeclaration", url.PathEscape(appInfoID)), nil, &resp); err != nil {
		return nil, err
	}
	declID := strings.TrimSpace(resp.Data.ID)
	if declID == "" {
		return nil, fmt.Errorf("App Store Connect: appInfo %s returned no ageRatingDeclaration ID", appInfoID)
	}

	live := resp.Data.Attributes
	patch := map[string]any{}
	var changes []string

	for _, f := range ageRatingBoolFields(desired) {
		val := f.value
		if val == nil {
			// If social_media is explicitly false and social_media_age_restricted was omitted,
			// clear a live true value so Apple does not reject the PATCH.
			if f.yamlKey == "social_media_age_restricted" && desired.SocialMedia != nil && !*desired.SocialMedia {
				if liveVal, ok := live[f.apiKey].(bool); ok && liveVal {
					patch[f.apiKey] = false
					changes = append(changes, fmt.Sprintf("age_rating.%s: true -> false", f.yamlKey))
				}
			}
			continue
		}
		liveVal, liveOK := live[f.apiKey].(bool)
		if !liveOK || liveVal != *val {
			patch[f.apiKey] = *val
			oldStr := "<unset>"
			if liveOK {
				oldStr = strconv.FormatBool(liveVal)
			}
			changes = append(changes, fmt.Sprintf("age_rating.%s: %s -> %t", f.yamlKey, oldStr, *val))
		}
	}

	for _, f := range ageRatingEnumFields(desired) {
		val := *f.value
		if val == "" {
			continue
		}
		liveVal, liveOK := live[f.apiKey].(string)
		if !liveOK || liveVal != val {
			patch[f.apiKey] = val
			oldStr := "<unset>"
			if liveOK && liveVal != "" {
				oldStr = liveVal
			}
			changes = append(changes, fmt.Sprintf("age_rating.%s: %s -> %s", f.yamlKey, oldStr, val))
		}
	}

	if desired.GracRatingClassificationNumber != nil {
		val := *desired.GracRatingClassificationNumber
		liveVal, liveOK := live["gracRatingClassificationNumber"].(string)
		if val == "" {
			if liveOK && liveVal != "" {
				patch["gracRatingClassificationNumber"] = nil
				changes = append(changes, fmt.Sprintf("age_rating.grac_rating_classification_number: %q -> <unset>", liveVal))
			}
		} else if !liveOK || liveVal != val {
			patch["gracRatingClassificationNumber"] = val
			oldStr := "<unset>"
			if liveOK && liveVal != "" {
				oldStr = fmt.Sprintf("%q", liveVal)
			}
			changes = append(changes, fmt.Sprintf("age_rating.grac_rating_classification_number: %s -> %q", oldStr, val))
		}
	}

	if desired.DeveloperAgeRatingInfoURL != "" {
		liveVal, liveOK := live["developerAgeRatingInfoUrl"].(string)
		if !liveOK || liveVal != desired.DeveloperAgeRatingInfoURL {
			patch["developerAgeRatingInfoUrl"] = desired.DeveloperAgeRatingInfoURL
			oldStr := "<unset>"
			if liveOK && liveVal != "" {
				oldStr = liveVal
			}
			changes = append(changes, fmt.Sprintf("age_rating.developer_age_rating_info_url: %s -> %s", oldStr, desired.DeveloperAgeRatingInfoURL))
		}
	}

	if len(patch) == 0 || dryRun {
		return changes, nil
	}

	body := map[string]any{
		"data": map[string]any{
			"type":       "ageRatingDeclarations",
			"id":         declID,
			"attributes": patch,
		},
	}
	if err := c.doJSON(ctx, http.MethodPatch, "/v1/ageRatingDeclarations/"+url.PathEscape(declID), body, nil); err != nil {
		return nil, err
	}
	return changes, nil
}

func (c *appStoreClient) syncContentRightsDeclaration(ctx context.Context, appID, desired string, dryRun bool) ([]string, error) {
	var resp ascSingleResponse
	if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/apps/%s?fields[apps]=contentRightsDeclaration", url.PathEscape(appID)), nil, &resp); err != nil {
		return nil, err
	}
	live, _ := resp.Data.Attributes["contentRightsDeclaration"].(string)
	if live == desired {
		return nil, nil
	}
	oldStr := "<unset>"
	if live != "" {
		oldStr = live
	}
	changes := []string{fmt.Sprintf("content_rights: %s -> %s", oldStr, desired)}
	if dryRun {
		return changes, nil
	}
	body := map[string]any{
		"data": map[string]any{
			"type": "apps",
			"id":   appID,
			"attributes": map[string]any{
				"contentRightsDeclaration": desired,
			},
		},
	}
	if err := c.doJSON(ctx, http.MethodPatch, "/v1/apps/"+url.PathEscape(appID), body, nil); err != nil {
		return nil, err
	}
	return changes, nil
}

func (c *appStoreClient) syncEncryptionDeclaration(ctx context.Context, appID string, desired *appStoreEncryptionConfig, docPath string, dryRun bool) ([]string, error) {
	var listResp ascListResponse
	if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/apps/%s/appEncryptionDeclarations", url.PathEscape(appID)), nil, &listResp); err != nil {
		return nil, err
	}

	var declID string
	for _, item := range listResp.Data {
		if encryptionDeclarationMatches(item.Attributes, desired) {
			declID = item.ID
			break
		}
	}

	var changes []string
	if declID == "" {
		changes = append(changes, fmt.Sprintf("encryption: create declaration (proprietary=%t, third_party=%t, french_store=%t)",
			*desired.ContainsProprietaryCryptography, *desired.ContainsThirdPartyCryptography, *desired.AvailableOnFrenchStore))
		if !dryRun {
			body := map[string]any{
				"data": map[string]any{
					"type": "appEncryptionDeclarations",
					"attributes": map[string]any{
						"appDescription":                  desired.AppDescription,
						"containsProprietaryCryptography": *desired.ContainsProprietaryCryptography,
						"containsThirdPartyCryptography":  *desired.ContainsThirdPartyCryptography,
						"availableOnFrenchStore":          *desired.AvailableOnFrenchStore,
					},
					"relationships": map[string]any{
						"app": map[string]any{
							"data": map[string]string{"type": "apps", "id": appID},
						},
					},
				},
			}
			var created ascSingleResponse
			if err := c.doJSON(ctx, http.MethodPost, "/v1/appEncryptionDeclarations", body, &created); err != nil {
				return nil, err
			}
			declID = strings.TrimSpace(created.Data.ID)
			if declID == "" {
				return nil, errors.New("App Store Connect: created appEncryptionDeclaration returned no ID")
			}
		}
	}

	if docPath != "" {
		needUpload := true
		data, err := os.ReadFile(docPath)
		if err != nil {
			return nil, err
		}
		sum := md5.Sum(data)
		wantMD5 := hex.EncodeToString(sum[:])
		wantName := filepath.Base(docPath)
		wantSize := int64(len(data))

		if declID != "" {
			var docResp ascSingleResponse
			err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/appEncryptionDeclarations/%s/appEncryptionDeclarationDocument", url.PathEscape(declID)), nil, &docResp)
			if err != nil {
				if !isAppStoreNotFound(err) {
					return nil, err
				}
			} else if docResp.Data.ID != "" {
				liveName, _ := docResp.Data.Attributes["fileName"].(string)
				liveChecksum, _ := docResp.Data.Attributes["sourceFileChecksum"].(string)
				liveSize, hasSize := jsonNumberInt64(docResp.Data.Attributes["fileSize"])
				if liveName == wantName && ((liveChecksum != "" && strings.EqualFold(liveChecksum, wantMD5)) || (liveChecksum == "" && hasSize && liveSize == wantSize)) {
					needUpload = false
				}
			}
		}
		if needUpload {
			changes = append(changes, fmt.Sprintf("encryption.document: upload %s", wantName))
			if !dryRun {
				if _, err := c.uploadMediaAsset(ctx,
					"appEncryptionDeclarationDocuments",
					"/v1/appEncryptionDeclarationDocuments",
					"appEncryptionDeclaration",
					"appEncryptionDeclarations",
					declID,
					docPath,
					"",
				); err != nil {
					return nil, err
				}
			}
		}
	}

	for _, buildID := range desired.Builds {
		needAssign := true
		if declID != "" {
			var cur ascSingleResponse
			err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/builds/%s/appEncryptionDeclaration", url.PathEscape(buildID)), nil, &cur)
			if err != nil {
				if !isAppStoreNotFound(err) {
					return nil, err
				}
			} else if cur.Data.ID == declID {
				needAssign = false
			}
		}
		if needAssign {
			targetLabel := declID
			if targetLabel == "" {
				targetLabel = "<new>"
			}
			changes = append(changes, fmt.Sprintf("encryption.builds: assign %s -> %s", buildID, targetLabel))
			if !dryRun {
				body := map[string]any{
					"data": map[string]string{
						"type": "appEncryptionDeclarations",
						"id":   declID,
					},
				}
				if err := c.doJSON(ctx, http.MethodPatch, fmt.Sprintf("/v1/builds/%s/relationships/appEncryptionDeclaration", url.PathEscape(buildID)), body, nil); err != nil {
					return nil, err
				}
			}
		}
	}

	return changes, nil
}

func encryptionDeclarationMatches(attrs map[string]any, desired *appStoreEncryptionConfig) bool {
	if state, _ := attrs["appEncryptionDeclarationState"].(string); state == "EXPIRED" || state == "INVALID" {
		return false
	}
	desc, _ := attrs["appDescription"].(string)
	prop, propOK := attrs["containsProprietaryCryptography"].(bool)
	third, thirdOK := attrs["containsThirdPartyCryptography"].(bool)
	french, frenchOK := attrs["availableOnFrenchStore"].(bool)
	return strings.TrimSpace(desc) == desired.AppDescription &&
		propOK && prop == *desired.ContainsProprietaryCryptography &&
		thirdOK && third == *desired.ContainsThirdPartyCryptography &&
		frenchOK && french == *desired.AvailableOnFrenchStore
}

func jsonNumberInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	default:
		return 0, false
	}
}

func (c *appStoreClient) syncEULA(ctx context.Context, appID, desiredText string, desiredTerritories []string, dryRun bool) ([]string, error) {
	var existing ascSingleResponse
	err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/apps/%s/endUserLicenseAgreement", url.PathEscape(appID)), nil, &existing)
	if err != nil && !isAppStoreNotFound(err) {
		return nil, err
	}

	eulaID := ""
	if err == nil {
		eulaID = strings.TrimSpace(existing.Data.ID)
	}

	territoryData := make([]map[string]string, 0, len(desiredTerritories))
	for _, id := range desiredTerritories {
		territoryData = append(territoryData, map[string]string{"type": "territories", "id": id})
	}

	if eulaID == "" {
		changes := []string{fmt.Sprintf("eula: create (territories: %s)", strings.Join(desiredTerritories, ", "))}
		if dryRun {
			return changes, nil
		}
		body := map[string]any{
			"data": map[string]any{
				"type": "endUserLicenseAgreements",
				"attributes": map[string]any{
					"agreementText": desiredText,
				},
				"relationships": map[string]any{
					"app": map[string]any{
						"data": map[string]string{"type": "apps", "id": appID},
					},
					"territories": map[string]any{
						"data": territoryData,
					},
				},
			},
		}
		if err := c.doJSON(ctx, http.MethodPost, "/v1/endUserLicenseAgreements", body, nil); err != nil {
			return nil, err
		}
		return changes, nil
	}

	liveText, _ := existing.Data.Attributes["agreementText"].(string)
	liveTerritories, err := c.listEULATerritories(ctx, eulaID)
	if err != nil {
		return nil, err
	}

	textChanged := normalizeListingText(liveText) != desiredText
	territoriesChanged := !slices.Equal(liveTerritories, desiredTerritories)
	if !textChanged && !territoriesChanged {
		return nil, nil
	}

	var changes []string
	data := map[string]any{
		"type": "endUserLicenseAgreements",
		"id":   eulaID,
	}
	if textChanged {
		changes = append(changes, "eula.text: update")
		data["attributes"] = map[string]any{"agreementText": desiredText}
	}
	if territoriesChanged {
		changes = append(changes, fmt.Sprintf("eula.territories: [%s] -> [%s]", strings.Join(liveTerritories, ", "), strings.Join(desiredTerritories, ", ")))
		data["relationships"] = map[string]any{
			"territories": map[string]any{"data": territoryData},
		}
	}
	if dryRun {
		return changes, nil
	}
	if err := c.doJSON(ctx, http.MethodPatch, "/v1/endUserLicenseAgreements/"+url.PathEscape(eulaID), map[string]any{"data": data}, nil); err != nil {
		return nil, err
	}
	return changes, nil
}

func (c *appStoreClient) listEULATerritories(ctx context.Context, eulaID string) ([]string, error) {
	path := fmt.Sprintf("/v1/endUserLicenseAgreements/%s/territories?limit=200", url.PathEscape(eulaID))
	seen := map[string]bool{}
	var territories []string
	seenPages := map[string]bool{}
	for path != "" {
		if seenPages[path] {
			break
		}
		seenPages[path] = true
		var resp struct {
			Data  []ascResource `json:"data"`
			Links struct {
				Next string `json:"next"`
			} `json:"links"`
		}
		if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
			return nil, err
		}
		for _, item := range resp.Data {
			id := strings.TrimSpace(item.ID)
			if id != "" && !seen[id] {
				seen[id] = true
				territories = append(territories, id)
			}
		}
		next := strings.TrimSpace(resp.Links.Next)
		if next == "" {
			break
		}
		if after, ok := strings.CutPrefix(next, c.base()); ok {
			next = after
		} else if u, err := url.Parse(next); err == nil && u.Scheme != "" {
			next = u.RequestURI()
		}
		path = next
	}
	slices.Sort(territories)
	return territories, nil
}

func reportAppStoreDeclarationsSync(declPath string, changes []string, dryRun bool) {
	for _, change := range changes {
		detail("%s", change)
	}
	if len(changes) == 0 {
		done("App Store declarations already match (%s)", rel(declPath))
		return
	}
	if dryRun {
		done("App Store declarations dry-run: %d change(s) pending (%s)", len(changes), rel(declPath))
		return
	}
	done("updated App Store declarations (%d change(s), %s)", len(changes), rel(declPath))
}
