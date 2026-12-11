package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

const (
	storeProductsSchemaVersion = 1
	defaultStoreProductsFile   = "products.yaml"
	defaultPlayRegionsVersion  = "2022/02"

	// Official Google Play monetization text and list limits.
	playProductTitleMax          = 55
	playOneTimeDescriptionMax    = 200
	playSubscriptionDescMax      = 80
	playSubscriptionMaxBenefits  = 4
	playSubscriptionBenefitMax   = 40
	playMaxOfferTags             = 20
	playMaxSubOfferPhases        = 2
	playMinGracePlusHoldDays     = 30
	playMaxGracePlusHoldDays     = 60
	playMaxGameRewardRedemptions = 50
)

var (
	// Product IDs: lowercase letter or digit, then lowercase letters, digits, underscores or dots (1-40 chars).
	playProductIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._]{0,39}$`)
	// Base plan, purchase option and offer IDs: RFC-1034 lowercase letters, digits and hyphens (1-63 chars).
	playSubIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	// Offer tags: lowercase letters, digits and hyphens (1-20 chars).
	playOfferTagRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,19}$`)
	// ISO-4217 currency code (e.g. USD, JPY) and ISO-3166-1 alpha-2 region code (e.g. US, JP).
	playCurrencyRe = regexp.MustCompile(`^[A-Z]{3}$`)
	playRegionRe   = regexp.MustCompile(`^[A-Z]{2}$`)
	// ISO-8601 period durations used by Google Play billing and offers.
	playPeriodDurationRe = regexp.MustCompile(`^P([1-9]\d*)([DWMY])$`)
	playRentDurationRe   = regexp.MustCompile(`^(?:P([1-9]\d*)([DWMY])|PT([1-9]\d*)H)$`)
	playDayDurationRe    = regexp.MustCompile(`^P(\d+)D$`)

	validAutoRenewingBillingPeriods = map[string]bool{
		"P1W": true, "P1M": true, "P3M": true, "P6M": true, "P1Y": true,
	}
	validPrepaidBillingPeriods = map[string]bool{
		"P1D": true, "P3D": true, "P1W": true, "P1M": true, "P2M": true, "P3M": true, "P6M": true, "P1Y": true,
	}
	validInstallmentsBillingPeriods = map[string]bool{
		"P1M": true,
	}
)

// storeProductsCatalog is the declarative store/products.yaml catalog shared
// across stores, with Google Play one-time products, purchase options,
// subscriptions, base plans and offers.
type storeProductsCatalog struct {
	Version            int                       `yaml:"version"`
	DefaultLocale      string                    `yaml:"default_locale"`
	BaseTerritory      yaml.Node                 `yaml:"base_territory"`
	AppStore           yaml.Node                 `yaml:"app_store"`
	GooglePlay         playProductsConfig        `yaml:"google_play"`
	Products           yaml.Node                 `yaml:"products"`
	SubscriptionGroups yaml.Node                 `yaml:"subscription_groups"`
	OneTimeProducts    []storeOneTimeProductSpec `yaml:"one_time_products"`
	Subscriptions      []storeSubscriptionSpec   `yaml:"subscriptions"`
}

type playProductsConfig struct {
	PackageName    string `yaml:"package_name"`
	RegionsVersion string `yaml:"regions_version"`
}

type playStorePriceSpec struct {
	Currency string `yaml:"currency"`
	Amount   string `yaml:"amount"`
}

type storeRegionPriceOverride struct {
	Currency  string `yaml:"currency"`
	Amount    string `yaml:"amount"`
	Available *bool  `yaml:"available"`
}

type storeOtherRegionsPriceSpec struct {
	USD       string `yaml:"usd"`
	EUR       string `yaml:"eur"`
	Available *bool  `yaml:"available"`
}

type storeProductLocalizationSpec struct {
	Title       string   `yaml:"title"`
	Description string   `yaml:"description"`
	Benefits    []string `yaml:"benefits"`
}

type storeOneTimeProductSpec struct {
	ID                         string                                  `yaml:"id"`
	Type                       string                                  `yaml:"type"` // optional shared field: consumable | non_consumable
	ReferenceName              string                                  `yaml:"reference_name"`
	ReviewScreenshot           string                                  `yaml:"review_screenshot"`
	ReviewNote                 string                                  `yaml:"review_note"`
	AppStore                   yaml.Node                               `yaml:"app_store"`
	Localizations              map[string]storeProductLocalizationSpec `yaml:"localizations"`
	Price                      *playStorePriceSpec                     `yaml:"price"`
	RegionalPrices             map[string]storeRegionPriceOverride     `yaml:"regional_prices"`
	PurchaseOptions            []playPurchaseOptionSpec                `yaml:"purchase_options"`
	OfferTags                  []string                                `yaml:"offer_tags"`
	TaxAndCompliance           *playTaxComplianceSpec                  `yaml:"tax_and_compliance"`
	RestrictedPaymentCountries []string                                `yaml:"restricted_payment_countries"`
}

type playPurchaseOptionSpec struct {
	ID             string                              `yaml:"id"`
	State          string                              `yaml:"state"` // active (default) | inactive
	Buy            *playBuyOptionSpec                  `yaml:"buy"`
	Rent           *playRentOptionSpec                 `yaml:"rent"`
	Price          *playStorePriceSpec                 `yaml:"price"`
	RegionalPrices map[string]storeRegionPriceOverride `yaml:"regional_prices"`
	OfferTags      []string                            `yaml:"offer_tags"`
	Offers         []playOneTimeOfferSpec              `yaml:"offers"`
}

type playBuyOptionSpec struct {
	LegacyCompatible bool `yaml:"legacy_compatible"`
	MultiQuantity    bool `yaml:"multi_quantity"`
}

type playRentOptionSpec struct {
	RentalPeriod     string `yaml:"rental_period"`
	ExpirationPeriod string `yaml:"expiration_period"`
}

type playOneTimeOfferSpec struct {
	ID                  string                                `yaml:"id"`
	State               string                                `yaml:"state"` // active (default) | inactive
	Type                string                                `yaml:"type"`  // discounted (default) | pre_order | game_reward
	StartTime           string                                `yaml:"start_time"`
	EndTime             string                                `yaml:"end_time"`
	ReleaseTime         string                                `yaml:"release_time"`
	PriceChangeBehavior string                                `yaml:"price_change_behavior"`
	RedemptionLimit     *int                                  `yaml:"redemption_limit"`
	RelativeDiscount    *float64                              `yaml:"relative_discount"`
	AbsoluteDiscount    *playStorePriceSpec                   `yaml:"absolute_discount"`
	NoOverride          bool                                  `yaml:"no_override"`
	RegionalConfigs     map[string]playOneTimeOfferRegionSpec `yaml:"regional_configs"`
	OfferTags           []string                              `yaml:"offer_tags"`
}

type playOneTimeOfferRegionSpec struct {
	Available        *bool               `yaml:"available"`
	RelativeDiscount *float64            `yaml:"relative_discount"`
	AbsoluteDiscount *playStorePriceSpec `yaml:"absolute_discount"`
	NoOverride       bool                `yaml:"no_override"`
}

type storeSubscriptionSpec struct {
	ID                         string                                  `yaml:"id"`
	ReferenceName              string                                  `yaml:"reference_name"`
	Group                      string                                  `yaml:"group"`
	GroupLevel                 int                                     `yaml:"group_level"`
	ReviewScreenshot           string                                  `yaml:"review_screenshot"`
	ReviewNote                 string                                  `yaml:"review_note"`
	AppStore                   yaml.Node                               `yaml:"app_store"`
	Localizations              map[string]storeProductLocalizationSpec `yaml:"localizations"`
	BasePlans                  []playBasePlanSpec                      `yaml:"base_plans"`
	TaxAndCompliance           *playTaxComplianceSpec                  `yaml:"tax_and_compliance"`
	RestrictedPaymentCountries []string                                `yaml:"restricted_payment_countries"`
}

type playBasePlanSpec struct {
	ID                      string                              `yaml:"id"`
	State                   string                              `yaml:"state"` // active (default) | inactive
	Type                    string                              `yaml:"type"`  // auto_renewing (default) | prepaid | installments
	BillingPeriod           string                              `yaml:"billing_period"`
	GracePeriod             string                              `yaml:"grace_period"`
	AccountHoldPeriod       string                              `yaml:"account_hold_period"`
	ProrationMode           string                              `yaml:"proration_mode"`
	ResubscribeState        string                              `yaml:"resubscribe_state"`
	TimeExtension           string                              `yaml:"time_extension"`
	CommittedPaymentsCount  int                                 `yaml:"committed_payments_count"`
	RenewalType             string                              `yaml:"renewal_type"`
	LegacyCompatible        bool                                `yaml:"legacy_compatible"`
	LegacyCompatibleOfferID string                              `yaml:"legacy_compatible_offer_id"`
	Price                   *playStorePriceSpec                 `yaml:"price"`
	RegionalPrices          map[string]storeRegionPriceOverride `yaml:"regional_prices"`
	OtherRegions            *storeOtherRegionsPriceSpec         `yaml:"other_regions"`
	OfferTags               []string                            `yaml:"offer_tags"`
	Offers                  []playSubscriptionOfferSpec         `yaml:"offers"`
}

type playSubscriptionOfferSpec struct {
	ID                    string                       `yaml:"id"`
	State                 string                       `yaml:"state"` // active (default) | inactive
	Eligibility           *playSubOfferEligibilitySpec `yaml:"eligibility"`
	Phases                []playSubscriptionOfferPhase `yaml:"phases"`
	RegionalAvailability  map[string]bool              `yaml:"regional_availability"`
	OtherRegionsAvailable *bool                        `yaml:"other_regions_available"`
	StartTime             string                       `yaml:"start_time"`
	EndTime               string                       `yaml:"end_time"`
	OfferTags             []string                     `yaml:"offer_tags"`
}

type playSubOfferEligibilitySpec struct {
	Acquisition string                   `yaml:"acquisition"` // this_subscription | any_subscription | <product_id>
	Upgrade     *playSubOfferUpgradeSpec `yaml:"upgrade"`
}

type playSubOfferUpgradeSpec struct {
	Scope         string `yaml:"scope"` // this_subscription | <product_id>
	BillingPeriod string `yaml:"billing_period"`
	OncePerUser   bool   `yaml:"once_per_user"`
}

type playSubscriptionOfferPhase struct {
	Duration         string                              `yaml:"duration"`
	RecurrenceCount  int                                 `yaml:"recurrence_count"`
	Free             bool                                `yaml:"free"`
	Price            *playStorePriceSpec                 `yaml:"price"`
	RelativeDiscount *float64                            `yaml:"relative_discount"`
	AbsoluteDiscount *playStorePriceSpec                 `yaml:"absolute_discount"`
	RegionalPrices   map[string]playSubOfferPhaseRegSpec `yaml:"regional_prices"`
	OtherRegions     *playSubOfferPhaseOtherRegionsSpec  `yaml:"other_regions"`
}

type playSubOfferPhaseRegSpec struct {
	Free             bool                `yaml:"free"`
	Price            *playStorePriceSpec `yaml:"price"`
	RelativeDiscount *float64            `yaml:"relative_discount"`
	AbsoluteDiscount *playStorePriceSpec `yaml:"absolute_discount"`
}

type playSubOfferPhaseOtherRegionsSpec struct {
	Free             bool     `yaml:"free"`
	USD              string   `yaml:"usd"`
	EUR              string   `yaml:"eur"`
	RelativeDiscount *float64 `yaml:"relative_discount"`
}

type playTaxComplianceSpec struct {
	WithdrawalRightType       string                `yaml:"withdrawal_right_type"`
	IsTokenizedDigitalAsset   bool                  `yaml:"is_tokenized_digital_asset"`
	RegionalTaxConfigurations []playRegionalTaxSpec `yaml:"regional_tax_configurations"`
}

type playRegionalTaxSpec struct {
	RegionCode                         string `yaml:"region_code"`
	StreamingTaxType                   string `yaml:"streaming_tax_type"`
	TaxTier                            string `yaml:"tax_tier"`
	EligibleForStreamingServiceTaxRate bool   `yaml:"eligible_for_streaming_service_tax_rate"`
}

// Google Play Android Publisher v3 monetization wire types.

type playEmptyObj struct{}

type playMoney struct {
	CurrencyCode string `json:"currencyCode"`
	Units        string `json:"units,omitempty"`
	Nanos        int32  `json:"nanos,omitempty"`
}

type playOfferTag struct {
	Tag string `json:"tag"`
}

type playRegionVersion struct {
	Version string `json:"version"`
}

type playRestrictedCountries struct {
	CountryCodes []string `json:"countryCodes,omitempty"`
}

type playRegionalTaxConfig struct {
	RegionCode                         string `json:"regionCode,omitempty"`
	StreamingTaxType                   string `json:"streamingTaxType,omitempty"`
	TaxTier                            string `json:"taxTier,omitempty"`
	EligibleForStreamingServiceTaxRate bool   `json:"eligibleForStreamingServiceTaxRate,omitempty"`
}

type playTaxComplianceSettings struct {
	WithdrawalRightType       string                  `json:"withdrawalRightType,omitempty"`
	IsTokenizedDigitalAsset   bool                    `json:"isTokenizedDigitalAsset,omitempty"`
	RegionalTaxConfigurations []playRegionalTaxConfig `json:"regionalTaxConfigurations,omitempty"`
}

type playConvertRegionPricesRequest struct {
	Price playMoney `json:"price"`
}

type playConvertedRegionPrice struct {
	RegionCode string    `json:"regionCode"`
	Price      playMoney `json:"price"`
	TaxAmount  playMoney `json:"taxAmount,omitzero"`
}

type playConvertedOtherRegionsPrice struct {
	USDPrice *playMoney `json:"usdPrice,omitempty"`
	EURPrice *playMoney `json:"eurPrice,omitempty"`
}

type playConvertRegionPricesResponse struct {
	ConvertedRegionPrices      map[string]playConvertedRegionPrice `json:"convertedRegionPrices"`
	ConvertedOtherRegionsPrice *playConvertedOtherRegionsPrice     `json:"convertedOtherRegionsPrice,omitempty"`
	RegionVersion              *playRegionVersion                  `json:"regionVersion,omitempty"`
}

type playOneTimeProduct struct {
	PackageName                string                      `json:"packageName,omitempty"`
	ProductID                  string                      `json:"productId,omitempty"`
	Listings                   []playOneTimeProductListing `json:"listings,omitempty"`
	PurchaseOptions            []playOneTimePurchaseOption `json:"purchaseOptions,omitempty"`
	OfferTags                  []playOfferTag              `json:"offerTags,omitempty"`
	TaxAndComplianceSettings   *playTaxComplianceSettings  `json:"taxAndComplianceSettings,omitempty"`
	RestrictedPaymentCountries *playRestrictedCountries    `json:"restrictedPaymentCountries,omitempty"`
	RegionsVersion             *playRegionVersion          `json:"regionsVersion,omitempty"`
}

type playOneTimeProductListing struct {
	LanguageCode string `json:"languageCode"`
	Title        string `json:"title"`
	Description  string `json:"description"`
}

type playOneTimePurchaseOption struct {
	PurchaseOptionID                      string                                    `json:"purchaseOptionId"`
	State                                 string                                    `json:"state,omitempty"`
	BuyOption                             *playOneTimeBuyOption                     `json:"buyOption,omitempty"`
	RentOption                            *playOneTimeRentOption                    `json:"rentOption,omitempty"`
	RegionalPricingAndAvailabilityConfigs []playOneTimePurchaseOptionRegionalConfig `json:"regionalPricingAndAvailabilityConfigs,omitempty"`
	OfferTags                             []playOfferTag                            `json:"offerTags,omitempty"`
}

type playOneTimeBuyOption struct {
	LegacyCompatible     bool `json:"legacyCompatible,omitempty"`
	MultiQuantityEnabled bool `json:"multiQuantityEnabled,omitempty"`
}

type playOneTimeRentOption struct {
	RentalPeriod     string `json:"rentalPeriod"`
	ExpirationPeriod string `json:"expirationPeriod,omitempty"`
}

type playOneTimePurchaseOptionRegionalConfig struct {
	RegionCode   string     `json:"regionCode"`
	Availability string     `json:"availability"`
	Price        *playMoney `json:"price,omitempty"`
}

type playPurchaseOptionStateRequest struct {
	ActivatePurchaseOptionRequest   *playPurchaseOptionStateTarget `json:"activatePurchaseOptionRequest,omitempty"`
	DeactivatePurchaseOptionRequest *playPurchaseOptionStateTarget `json:"deactivatePurchaseOptionRequest,omitempty"`
}

type playPurchaseOptionStateTarget struct {
	PackageName      string `json:"packageName"`
	ProductID        string `json:"productId"`
	PurchaseOptionID string `json:"purchaseOptionId"`
}

type playOneTimeOffer struct {
	PackageName                           string                           `json:"packageName,omitempty"`
	ProductID                             string                           `json:"productId,omitempty"`
	PurchaseOptionID                      string                           `json:"purchaseOptionId,omitempty"`
	OfferID                               string                           `json:"offerId,omitempty"`
	State                                 string                           `json:"state,omitempty"`
	RegionalPricingAndAvailabilityConfigs []playOneTimeOfferRegionalConfig `json:"regionalPricingAndAvailabilityConfigs,omitempty"`
	OfferTags                             []playOfferTag                   `json:"offerTags,omitempty"`
	PreOrderOffer                         *playOneTimePreOrderOffer        `json:"preOrderOffer,omitempty"`
	DiscountedOffer                       *playOneTimeDiscountedOffer      `json:"discountedOffer,omitempty"`
	GameRewardOffer                       *playOneTimeGameRewardOffer      `json:"gameRewardOffer,omitempty"`
}

type playOneTimeOfferRegionalConfig struct {
	RegionCode       string        `json:"regionCode"`
	Availability     string        `json:"availability"`
	AbsoluteDiscount *playMoney    `json:"absoluteDiscount,omitempty"`
	RelativeDiscount *float64      `json:"relativeDiscount,omitempty"`
	NoOverride       *playEmptyObj `json:"noOverride,omitempty"`
}

type playOneTimePreOrderOffer struct {
	StartTime           string `json:"startTime"`
	EndTime             string `json:"endTime"`
	ReleaseTime         string `json:"releaseTime"`
	PriceChangeBehavior string `json:"priceChangeBehavior"`
}

type playOneTimeDiscountedOffer struct {
	StartTime       string `json:"startTime,omitempty"`
	EndTime         string `json:"endTime,omitempty"`
	RedemptionLimit string `json:"redemptionLimit,omitempty"`
}

type playOneTimeGameRewardOffer struct {
	RedemptionLimit string `json:"redemptionLimit,omitempty"`
}

type playOneTimeOffersListResponse struct {
	OneTimeProductOffers []playOneTimeOffer `json:"oneTimeProductOffers,omitempty"`
	OneTimeOffers        []playOneTimeOffer `json:"oneTimeOffers,omitempty"`
	NextPageToken        string             `json:"nextPageToken,omitempty"`
}

type playOneTimeOfferBatchUpdateItem struct {
	OneTimeProductOffer playOneTimeOffer  `json:"oneTimeProductOffer"`
	UpdateMask          string            `json:"updateMask"`
	RegionsVersion      playRegionVersion `json:"regionsVersion"`
	AllowMissing        bool              `json:"allowMissing,omitempty"`
}

type playSubscription struct {
	PackageName                string                     `json:"packageName,omitempty"`
	ProductID                  string                     `json:"productId,omitempty"`
	Listings                   []playSubscriptionListing  `json:"listings,omitempty"`
	BasePlans                  []playBasePlan             `json:"basePlans,omitempty"`
	TaxAndComplianceSettings   *playTaxComplianceSettings `json:"taxAndComplianceSettings,omitempty"`
	RestrictedPaymentCountries *playRestrictedCountries   `json:"restrictedPaymentCountries,omitempty"`
}

type playSubscriptionListing struct {
	LanguageCode string   `json:"languageCode"`
	Title        string   `json:"title"`
	Description  string   `json:"description,omitempty"`
	Benefits     []string `json:"benefits,omitempty"`
}

type playBasePlan struct {
	BasePlanID               string                    `json:"basePlanId"`
	State                    string                    `json:"state,omitempty"`
	AutoRenewingBasePlanType *playAutoRenewingBasePlan `json:"autoRenewingBasePlanType,omitempty"`
	PrepaidBasePlanType      *playPrepaidBasePlan      `json:"prepaidBasePlanType,omitempty"`
	InstallmentsBasePlanType *playInstallmentsBasePlan `json:"installmentsBasePlanType,omitempty"`
	RegionalConfigs          []playRegionalBasePlan    `json:"regionalConfigs,omitempty"`
	OtherRegionsConfig       *playOtherRegionsBasePlan `json:"otherRegionsConfig,omitempty"`
	OfferTags                []playOfferTag            `json:"offerTags,omitempty"`
}

type playAutoRenewingBasePlan struct {
	BillingPeriodDuration               string `json:"billingPeriodDuration"`
	GracePeriodDuration                 string `json:"gracePeriodDuration,omitempty"`
	AccountHoldDuration                 string `json:"accountHoldDuration,omitempty"`
	ProrationMode                       string `json:"prorationMode,omitempty"`
	ResubscribeState                    string `json:"resubscribeState,omitempty"`
	LegacyCompatible                    bool   `json:"legacyCompatible,omitempty"`
	LegacyCompatibleSubscriptionOfferID string `json:"legacyCompatibleSubscriptionOfferId,omitempty"`
}

type playPrepaidBasePlan struct {
	BillingPeriodDuration string `json:"billingPeriodDuration"`
	TimeExtension         string `json:"timeExtension,omitempty"`
}

type playInstallmentsBasePlan struct {
	BillingPeriodDuration  string `json:"billingPeriodDuration"`
	CommittedPaymentsCount int    `json:"committedPaymentsCount"`
	RenewalType            string `json:"renewalType,omitempty"`
	GracePeriodDuration    string `json:"gracePeriodDuration,omitempty"`
	AccountHoldDuration    string `json:"accountHoldDuration,omitempty"`
	ResubscribeState       string `json:"resubscribeState,omitempty"`
	ProrationMode          string `json:"prorationMode,omitempty"`
}

type playRegionalBasePlan struct {
	RegionCode                string    `json:"regionCode"`
	Price                     playMoney `json:"price"`
	NewSubscriberAvailability bool      `json:"newSubscriberAvailability"`
}

type playOtherRegionsBasePlan struct {
	USDPrice                  *playMoney `json:"usdPrice,omitempty"`
	EURPrice                  *playMoney `json:"eurPrice,omitempty"`
	NewSubscriberAvailability bool       `json:"newSubscriberAvailability"`
}

type playSubscriptionOffer struct {
	PackageName        string                       `json:"packageName,omitempty"`
	ProductID          string                       `json:"productId,omitempty"`
	BasePlanID         string                       `json:"basePlanId,omitempty"`
	OfferID            string                       `json:"offerId,omitempty"`
	State              string                       `json:"state,omitempty"`
	OfferTags          []playOfferTag               `json:"offerTags,omitempty"`
	Phases             []playSubOfferPhaseWire      `json:"phases"`
	Targeting          *playSubOfferTargetingWire   `json:"targeting,omitempty"`
	RegionalConfigs    []playSubOfferRegionalConfig `json:"regionalConfigs,omitempty"`
	OtherRegionsConfig *playSubOfferOtherRegions    `json:"otherRegionsConfig,omitempty"`
	StartTime          string                       `json:"startTime,omitempty"`
	EndTime            string                       `json:"endTime,omitempty"`
}

type playSubOfferPhaseWire struct {
	RecurrenceCount    int                            `json:"recurrenceCount"`
	Duration           string                         `json:"duration"`
	RegionalConfigs    []playSubOfferPhaseRegional    `json:"regionalConfigs,omitempty"`
	OtherRegionsConfig *playSubOfferPhaseOtherRegions `json:"otherRegionsConfig,omitempty"`
}

type playSubOfferPhaseRegional struct {
	RegionCode       string        `json:"regionCode"`
	Price            *playMoney    `json:"price,omitempty"`
	AbsoluteDiscount *playMoney    `json:"absoluteDiscount,omitempty"`
	RelativeDiscount *float64      `json:"relativeDiscount,omitempty"`
	Free             *playEmptyObj `json:"free,omitempty"`
}

type playSubOfferPhaseOtherRegions struct {
	OtherRegionsPrices *playConvertedOtherRegionsPrice `json:"otherRegionsPrices,omitempty"`
	RelativeDiscount   *float64                        `json:"relativeDiscount,omitempty"`
	AbsoluteDiscounts  *playConvertedOtherRegionsPrice `json:"absoluteDiscounts,omitempty"`
	Free               *playEmptyObj                   `json:"free,omitempty"`
}

type playSubOfferTargetingWire struct {
	AcquisitionRule *playAcquisitionRuleWire `json:"acquisitionRule,omitempty"`
	UpgradeRule     *playUpgradeRuleWire     `json:"upgradeRule,omitempty"`
}

type playAcquisitionRuleWire struct {
	Scope *playTargetingRuleScopeWire `json:"scope,omitempty"`
}

type playUpgradeRuleWire struct {
	OncePerUser           bool                        `json:"oncePerUser,omitempty"`
	Scope                 *playTargetingRuleScopeWire `json:"scope,omitempty"`
	BillingPeriodDuration string                      `json:"billingPeriodDuration,omitempty"`
}

type playTargetingRuleScopeWire struct {
	ThisSubscription          *playEmptyObj `json:"thisSubscription,omitempty"`
	AnySubscriptionInApp      *playEmptyObj `json:"anySubscriptionInApp,omitempty"`
	SpecificSubscriptionInApp string        `json:"specificSubscriptionInApp,omitempty"`
}

type playSubOfferRegionalConfig struct {
	RegionCode                string `json:"regionCode"`
	NewSubscriberAvailability bool   `json:"newSubscriberAvailability"`
}

type playSubOfferOtherRegions struct {
	OtherRegionsNewSubscriberAvailability bool `json:"otherRegionsNewSubscriberAvailability"`
}

type playSubOffersListResponse struct {
	SubscriptionOffers []playSubscriptionOffer `json:"subscriptionOffers,omitempty"`
	NextPageToken      string                  `json:"nextPageToken,omitempty"`
}

// playProductDiffAction describes one planned or applied change during sync.
type playProductDiffAction struct {
	Kind   string // one_time_product, purchase_option, one_time_offer, subscription, base_plan, subscription_offer
	Target string // e.g. "pro_unlock", "pro_sub/monthly/free-trial"
	Action string // create, update, activate, deactivate, unchanged
	Detail string
}

// playProductsSyncResult summarizes a Google Play catalog sync or dry run.
type playProductsSyncResult struct {
	PackageName string
	DryRun      bool
	Created     int
	Updated     int
	Activated   int
	Deactivated int
	Unchanged   int
	Actions     []playProductDiffAction
}

func (r *playProductsSyncResult) record(kind, target, action, detail string) {
	r.Actions = append(r.Actions, playProductDiffAction{
		Kind:   kind,
		Target: target,
		Action: action,
		Detail: detail,
	})
	switch action {
	case "create":
		r.Created++
	case "update":
		r.Updated++
	case "activate":
		r.Activated++
	case "deactivate":
		r.Deactivated++
	case "unchanged":
		r.Unchanged++
	}
}

func (r *playProductsSyncResult) printDiff() {
	for _, a := range r.Actions {
		symbol := "="
		switch a.Action {
		case "create":
			symbol = "+"
		case "update":
			symbol = "~"
		case "activate":
			symbol = "↑"
		case "deactivate":
			symbol = "↓"
		}
		if a.Detail != "" {
			note("%s %s %s (%s: %s)", symbol, a.Kind, a.Target, a.Action, a.Detail)
		} else {
			note("%s %s %s (%s)", symbol, a.Kind, a.Target, a.Action)
		}
	}
}

// resolveStoreProductsPath locates the products YAML file from an explicit -products
// flag or beside the store listings directory (store/products.yaml).
func resolveStoreProductsPath(flagPath, listingsDir, baseDir string, p *project) string {
	if strings.TrimSpace(flagPath) != "" {
		flagPath = strings.TrimSpace(flagPath)
		if !filepath.IsAbs(flagPath) && p != nil {
			candidate := p.resolve(flagPath)
			if _, err := os.Stat(candidate); err == nil {
				return candidate
			}
			if _, err := os.Stat(flagPath); err != nil {
				return candidate
			}
		}
		return flagPath
	}
	return filepath.Join(listingsDir, defaultStoreProductsFile)
}

// loadStoreProducts reads and strictly decodes a products YAML file.
func loadStoreProducts(filePath string, p *project, listingPkg string) (*storeProductsCatalog, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, err
	}
	var cat storeProductsCatalog
	if err := decodeStrictYAML(data, &cat); err != nil {
		return nil, fmt.Errorf("%s: %w", rel(filePath), err)
	}
	if cat.GooglePlay.PackageName == "" {
		if strings.TrimSpace(listingPkg) != "" {
			cat.GooglePlay.PackageName = strings.TrimSpace(listingPkg)
		} else if p != nil {
			cat.GooglePlay.PackageName = strings.TrimSpace(p.ID)
		}
	}
	return &cat, nil
}

// validatePlayProducts checks the entire catalog before any credential lookup or
// HTTP request is made.
func validatePlayProducts(cat *storeProductsCatalog) error {
	if cat == nil {
		return errors.New("products catalog is nil")
	}
	var errs []string
	addErr := func(format string, args ...any) {
		errs = append(errs, fmt.Sprintf(format, args...))
	}

	if cat.Version != storeProductsSchemaVersion {
		addErr("products.yaml: version must be %d (got %d)", storeProductsSchemaVersion, cat.Version)
	}
	if strings.TrimSpace(cat.GooglePlay.PackageName) == "" {
		addErr("products.yaml: google_play.package_name (or nsgo.yaml id) is required")
	}
	if rv := strings.TrimSpace(cat.GooglePlay.RegionsVersion); rv != "" {
		if !isValidPlayRegionsVersion(rv) {
			addErr("products.yaml: google_play.regions_version %q must be YYYY/MM (e.g. 2022/02)", rv)
		}
	}
	if len(cat.OneTimeProducts) == 0 && len(cat.Subscriptions) == 0 {
		addErr("products.yaml: declare at least one entry in one_time_products or subscriptions")
	}
	if cat.DefaultLocale != "" {
		mapped := mapToGooglePlayLocale(strings.TrimSpace(cat.DefaultLocale))
		if !validGooglePlayLocales[mapped] {
			addErr("products.yaml: unsupported Google Play default_locale %q", cat.DefaultLocale)
		}
	}

	seenProductIDs := make(map[string]string)

	for i, otp := range cat.OneTimeProducts {
		prefix := fmt.Sprintf("one_time_products[%d]", i)
		id := strings.TrimSpace(otp.ID)
		if id != "" {
			prefix = fmt.Sprintf("one_time_products[%s]", id)
		}
		if !playProductIDRe.MatchString(id) {
			addErr("%s: invalid product id %q (must match ^[a-z0-9][a-z0-9._]{0,39}$)", prefix, otp.ID)
		} else if prev, dup := seenProductIDs[id]; dup {
			addErr("%s: duplicate product id %q (already declared in %s)", prefix, id, prev)
		} else {
			seenProductIDs[id] = "one_time_products"
		}

		if otp.Type != "" && otp.Type != "consumable" && otp.Type != "non_consumable" {
			addErr("%s: invalid type %q (must be consumable or non_consumable)", prefix, otp.Type)
		}

		validatePlayProductLocalizations(&errs, prefix, otp.Localizations, false)
		validatePlayOfferTags(&errs, prefix, otp.OfferTags)
		validatePlayRestrictedCountries(&errs, prefix, otp.RestrictedPaymentCountries)
		validatePlayTaxCompliance(&errs, prefix, otp.TaxAndCompliance)

		if len(otp.PurchaseOptions) > 0 {
			if otp.Price != nil || len(otp.RegionalPrices) > 0 {
				addErr("%s: cannot set both top-level price/regional_prices and purchase_options", prefix)
			}
			seenPO := make(map[string]bool)
			for j, po := range otp.PurchaseOptions {
				poPrefix := fmt.Sprintf("%s.purchase_options[%d]", prefix, j)
				if po.ID != "" {
					poPrefix = fmt.Sprintf("%s.purchase_options[%s]", prefix, po.ID)
				}
				if !playSubIDRe.MatchString(po.ID) {
					addErr("%s: invalid purchase_option id %q (must match ^[a-z0-9][a-z0-9-]{0,62}$)", poPrefix, po.ID)
				} else if seenPO[po.ID] {
					addErr("%s: duplicate purchase_option id %q", poPrefix, po.ID)
				} else {
					seenPO[po.ID] = true
				}
				validatePlayPurchaseOption(&errs, poPrefix, po)
			}
		} else {
			validatePlayPricingSpec(&errs, prefix, otp.Price, otp.RegionalPrices, true)
		}
	}

	// Collect all subscription IDs up front for cross-subscription upgrade/acquisition validation.
	for i, sub := range cat.Subscriptions {
		prefix := fmt.Sprintf("subscriptions[%d]", i)
		id := strings.TrimSpace(sub.ID)
		if id != "" {
			prefix = fmt.Sprintf("subscriptions[%s]", id)
		}
		if !playProductIDRe.MatchString(id) {
			addErr("%s: invalid product id %q (must match ^[a-z0-9][a-z0-9._]{0,39}$)", prefix, sub.ID)
		} else if prev, dup := seenProductIDs[id]; dup {
			addErr("%s: duplicate product id %q (already declared in %s)", prefix, id, prev)
		} else {
			seenProductIDs[id] = "subscriptions"
		}

		validatePlayProductLocalizations(&errs, prefix, sub.Localizations, true)
		validatePlayRestrictedCountries(&errs, prefix, sub.RestrictedPaymentCountries)
		validatePlayTaxCompliance(&errs, prefix, sub.TaxAndCompliance)

		if len(sub.BasePlans) == 0 {
			addErr("%s: at least one base_plan is required", prefix)
			continue
		}
		seenBP := make(map[string]bool)
		for j, bp := range sub.BasePlans {
			bpPrefix := fmt.Sprintf("%s.base_plans[%d]", prefix, j)
			if bp.ID != "" {
				bpPrefix = fmt.Sprintf("%s.base_plans[%s]", prefix, bp.ID)
			}
			if !playSubIDRe.MatchString(bp.ID) {
				addErr("%s: invalid base_plan id %q (must match ^[a-z0-9][a-z0-9-]{0,62}$)", bpPrefix, bp.ID)
			} else if seenBP[bp.ID] {
				addErr("%s: duplicate base_plan id %q", bpPrefix, bp.ID)
			} else {
				seenBP[bp.ID] = true
			}
			validatePlayBasePlan(&errs, bpPrefix, bp)
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("Google Play products validation failed:\n  %s", strings.Join(errs, "\n  "))
	}
	return nil
}

func isValidPlayRegionsVersion(v string) bool {
	parts := strings.Split(v, "/")
	if len(parts) != 2 || len(parts[0]) != 4 || len(parts[1]) != 2 {
		return false
	}
	year, err1 := strconv.Atoi(parts[0])
	month, err2 := strconv.Atoi(parts[1])
	return err1 == nil && err2 == nil && year >= 2020 && month >= 1 && month <= 12
}

func validatePlayState(errs *[]string, prefix, state string) {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "", "active", "inactive":
	default:
		*errs = append(*errs, fmt.Sprintf("%s: invalid state %q (must be active or inactive)", prefix, state))
	}
}

func normalizePlayDesiredState(state string) string {
	if strings.EqualFold(strings.TrimSpace(state), "inactive") {
		return "INACTIVE"
	}
	return "ACTIVE"
}

func validatePlayProductLocalizations(errs *[]string, prefix string, locs map[string]storeProductLocalizationSpec, isSubscription bool) {
	if len(locs) == 0 {
		*errs = append(*errs, fmt.Sprintf("%s: at least one localization is required", prefix))
		return
	}
	seenMapped := make(map[string]string, len(locs))
	for _, rawLocale := range sortedMapKeys(locs) {
		loc := locs[rawLocale]
		mapped := mapToGooglePlayLocale(strings.TrimSpace(rawLocale))
		locPrefix := fmt.Sprintf("%s.localizations[%s]", prefix, rawLocale)
		if !validGooglePlayLocales[mapped] {
			*errs = append(*errs, fmt.Sprintf("%s: unsupported Google Play locale %q", locPrefix, rawLocale))
		} else if prev, dup := seenMapped[mapped]; dup {
			*errs = append(*errs, fmt.Sprintf("%s: Google Play locale %q duplicates %q", locPrefix, mapped, prev))
		} else {
			seenMapped[mapped] = rawLocale
		}

		title := strings.TrimSpace(loc.Title)
		validateRequiredLen(errs, locPrefix, "title", title, playProductTitleMax)

		desc := strings.TrimSpace(loc.Description)
		if isSubscription {
			validateOptionalLen(errs, locPrefix, "description", desc, playSubscriptionDescMax)
			if len(loc.Benefits) > playSubscriptionMaxBenefits {
				*errs = append(*errs, fmt.Sprintf("%s: has %d benefits (max %d)", locPrefix, len(loc.Benefits), playSubscriptionMaxBenefits))
			}
			for bi, b := range loc.Benefits {
				b = strings.TrimSpace(b)
				if b == "" {
					*errs = append(*errs, fmt.Sprintf("%s: benefits[%d] must not be empty", locPrefix, bi))
				} else if n := utf8.RuneCountInString(b); n > playSubscriptionBenefitMax {
					*errs = append(*errs, fmt.Sprintf("%s: benefits[%d] is %d characters (max %d)", locPrefix, bi, n, playSubscriptionBenefitMax))
				}
			}
		} else {
			validateRequiredLen(errs, locPrefix, "description", desc, playOneTimeDescriptionMax)
			if len(loc.Benefits) > 0 {
				*errs = append(*errs, fmt.Sprintf("%s: benefits apply only to subscriptions", locPrefix))
			}
		}
	}
}

func validatePlayOfferTags(errs *[]string, prefix string, tags []string) {
	if len(tags) > playMaxOfferTags {
		*errs = append(*errs, fmt.Sprintf("%s: has %d offer_tags (max %d)", prefix, len(tags), playMaxOfferTags))
	}
	seen := make(map[string]bool, len(tags))
	for i, tag := range tags {
		if !playOfferTagRe.MatchString(tag) {
			*errs = append(*errs, fmt.Sprintf("%s: offer_tags[%d] %q must match ^[a-z0-9][a-z0-9-]{0,19}$", prefix, i, tag))
		} else if seen[tag] {
			*errs = append(*errs, fmt.Sprintf("%s: duplicate offer tag %q", prefix, tag))
		}
		seen[tag] = true
	}
}

func validatePlayRestrictedCountries(errs *[]string, prefix string, codes []string) {
	seen := make(map[string]bool, len(codes))
	for i, code := range codes {
		if !playRegionRe.MatchString(code) {
			*errs = append(*errs, fmt.Sprintf("%s: restricted_payment_countries[%d] %q must be a 2-letter uppercase ISO country code", prefix, i, code))
		} else if seen[code] {
			*errs = append(*errs, fmt.Sprintf("%s: duplicate restricted payment country %q", prefix, code))
		}
		seen[code] = true
	}
}

func validatePlayTaxCompliance(errs *[]string, prefix string, tax *playTaxComplianceSpec) {
	if tax == nil {
		return
	}
	seen := make(map[string]bool, len(tax.RegionalTaxConfigurations))
	for i, rc := range tax.RegionalTaxConfigurations {
		if !playRegionRe.MatchString(rc.RegionCode) {
			*errs = append(*errs, fmt.Sprintf("%s: tax_and_compliance.regional_tax_configurations[%d]: invalid region_code %q", prefix, i, rc.RegionCode))
		} else if seen[rc.RegionCode] {
			*errs = append(*errs, fmt.Sprintf("%s: tax_and_compliance: duplicate region_code %q", prefix, rc.RegionCode))
		}
		seen[rc.RegionCode] = true
	}
}

func validatePlayPricingSpec(errs *[]string, prefix string, base *playStorePriceSpec, overrides map[string]storeRegionPriceOverride, requirePrice bool) {
	hasPricedRegion := false
	if base != nil {
		m, err := parsePlayMoney(base.Currency, base.Amount)
		if err != nil {
			*errs = append(*errs, fmt.Sprintf("%s.price: %v", prefix, err))
		} else if moneyIsZero(m) {
			*errs = append(*errs, fmt.Sprintf("%s.price: amount must be greater than zero", prefix))
		} else {
			hasPricedRegion = true
		}
	}
	for _, region := range sortedMapKeys(overrides) {
		ov := overrides[region]
		rPrefix := fmt.Sprintf("%s.regional_prices[%s]", prefix, region)
		if !playRegionRe.MatchString(region) {
			*errs = append(*errs, fmt.Sprintf("%s: invalid region code %q (expected 2-letter uppercase ISO code)", rPrefix, region))
		}
		if ov.Currency != "" || ov.Amount != "" {
			if _, err := parsePlayMoney(ov.Currency, ov.Amount); err != nil {
				*errs = append(*errs, fmt.Sprintf("%s: %v", rPrefix, err))
			} else if ov.Available == nil || *ov.Available {
				hasPricedRegion = true
			}
		} else if ov.Available == nil {
			*errs = append(*errs, fmt.Sprintf("%s: must specify currency and amount, or available", rPrefix))
		} else if *ov.Available && base == nil {
			*errs = append(*errs, fmt.Sprintf("%s: available region requires currency and amount when no base price is set", rPrefix))
		}
	}
	if requirePrice && !hasPricedRegion {
		*errs = append(*errs, fmt.Sprintf("%s: requires a base price or at least one priced entry in regional_prices", prefix))
	}
}

func validatePlayPurchaseOption(errs *[]string, prefix string, po playPurchaseOptionSpec) {
	validatePlayState(errs, prefix, po.State)
	validatePlayOfferTags(errs, prefix, po.OfferTags)
	if po.Buy != nil && po.Rent != nil {
		*errs = append(*errs, fmt.Sprintf("%s: cannot set both buy and rent", prefix))
	}
	if po.Rent != nil {
		if !playRentDurationRe.MatchString(po.Rent.RentalPeriod) {
			*errs = append(*errs, fmt.Sprintf("%s.rent: invalid rental_period %q (expected ISO-8601 duration such as P7D or PT48H)", prefix, po.Rent.RentalPeriod))
		}
		if po.Rent.ExpirationPeriod != "" && !playRentDurationRe.MatchString(po.Rent.ExpirationPeriod) {
			*errs = append(*errs, fmt.Sprintf("%s.rent: invalid expiration_period %q (expected ISO-8601 duration)", prefix, po.Rent.ExpirationPeriod))
		}
	}
	validatePlayPricingSpec(errs, prefix, po.Price, po.RegionalPrices, true)

	seenOffers := make(map[string]bool)
	for i, offer := range po.Offers {
		oPrefix := fmt.Sprintf("%s.offers[%d]", prefix, i)
		if offer.ID != "" {
			oPrefix = fmt.Sprintf("%s.offers[%s]", prefix, offer.ID)
		}
		if !playSubIDRe.MatchString(offer.ID) {
			*errs = append(*errs, fmt.Sprintf("%s: invalid offer id %q (must match ^[a-z0-9][a-z0-9-]{0,62}$)", oPrefix, offer.ID))
		} else if seenOffers[offer.ID] {
			*errs = append(*errs, fmt.Sprintf("%s: duplicate offer id %q", oPrefix, offer.ID))
		} else {
			seenOffers[offer.ID] = true
		}
		validatePlayOneTimeOffer(errs, oPrefix, offer)
	}
}

func validatePlayOneTimeOffer(errs *[]string, prefix string, o playOneTimeOfferSpec) {
	validatePlayState(errs, prefix, o.State)
	validatePlayOfferTags(errs, prefix, o.OfferTags)

	offerType := strings.ToLower(strings.TrimSpace(o.Type))
	if offerType == "" {
		offerType = "discounted"
	}
	switch offerType {
	case "discounted":
		validateTimeRange(errs, prefix, o.StartTime, o.EndTime, false)
		if o.ReleaseTime != "" || o.PriceChangeBehavior != "" {
			*errs = append(*errs, fmt.Sprintf("%s: release_time and price_change_behavior apply only to pre_order offers", prefix))
		}
		if o.RedemptionLimit != nil && *o.RedemptionLimit < 0 {
			*errs = append(*errs, fmt.Sprintf("%s: redemption_limit must be >= 0", prefix))
		}
	case "pre_order":
		if o.RedemptionLimit != nil {
			*errs = append(*errs, fmt.Sprintf("%s: redemption_limit does not apply to pre_order offers", prefix))
		}
		if o.StartTime == "" || o.EndTime == "" || o.ReleaseTime == "" {
			*errs = append(*errs, fmt.Sprintf("%s: pre_order offer requires start_time, end_time and release_time", prefix))
		} else {
			start, errS := time.Parse(time.RFC3339, o.StartTime)
			end, errE := time.Parse(time.RFC3339, o.EndTime)
			relTime, errR := time.Parse(time.RFC3339, o.ReleaseTime)
			if errS != nil {
				*errs = append(*errs, fmt.Sprintf("%s: invalid start_time %q (expected RFC3339)", prefix, o.StartTime))
			}
			if errE != nil {
				*errs = append(*errs, fmt.Sprintf("%s: invalid end_time %q (expected RFC3339)", prefix, o.EndTime))
			}
			if errR != nil {
				*errs = append(*errs, fmt.Sprintf("%s: invalid release_time %q (expected RFC3339)", prefix, o.ReleaseTime))
			}
			if errS == nil && errE == nil && !end.After(start) {
				*errs = append(*errs, fmt.Sprintf("%s: end_time must be after start_time", prefix))
			}
			if errE == nil && errR == nil && relTime.Before(end) {
				*errs = append(*errs, fmt.Sprintf("%s: release_time must not be before end_time", prefix))
			}
		}
		if _, ok := normalizePreOrderPriceChangeBehavior(o.PriceChangeBehavior); !ok {
			*errs = append(*errs, fmt.Sprintf("%s: invalid price_change_behavior %q (use two_point_lowest or new_orders_only)", prefix, o.PriceChangeBehavior))
		}
	case "game_reward":
		if o.StartTime != "" || o.EndTime != "" || o.ReleaseTime != "" || o.PriceChangeBehavior != "" {
			*errs = append(*errs, fmt.Sprintf("%s: game_reward offer does not take start_time, end_time, release_time or price_change_behavior", prefix))
		}
		if o.RedemptionLimit != nil && (*o.RedemptionLimit < 0 || *o.RedemptionLimit > playMaxGameRewardRedemptions) {
			*errs = append(*errs, fmt.Sprintf("%s: game_reward redemption_limit must be 0 (unlimited) or 1..%d", prefix, playMaxGameRewardRedemptions))
		}
	default:
		*errs = append(*errs, fmt.Sprintf("%s: invalid offer type %q (use discounted, pre_order or game_reward)", prefix, o.Type))
	}

	modes := 0
	if o.RelativeDiscount != nil {
		modes++
		if !validRelativeDiscount(*o.RelativeDiscount) {
			*errs = append(*errs, fmt.Sprintf("%s: relative_discount must be strictly between 0 and 1", prefix))
		}
	}
	if o.AbsoluteDiscount != nil {
		modes++
		m, err := parsePlayMoney(o.AbsoluteDiscount.Currency, o.AbsoluteDiscount.Amount)
		if err != nil {
			*errs = append(*errs, fmt.Sprintf("%s.absolute_discount: %v", prefix, err))
		} else if moneyIsZero(m) {
			*errs = append(*errs, fmt.Sprintf("%s.absolute_discount: amount must be greater than zero", prefix))
		}
	}
	if o.NoOverride {
		modes++
	}
	if modes > 1 {
		*errs = append(*errs, fmt.Sprintf("%s: set at most one of relative_discount, absolute_discount or no_override", prefix))
	}
	if modes == 0 && len(o.RegionalConfigs) == 0 {
		*errs = append(*errs, fmt.Sprintf("%s: requires relative_discount, absolute_discount, no_override or regional_configs", prefix))
	}
	for _, region := range sortedMapKeys(o.RegionalConfigs) {
		rc := o.RegionalConfigs[region]
		rPrefix := fmt.Sprintf("%s.regional_configs[%s]", prefix, region)
		if !playRegionRe.MatchString(region) {
			*errs = append(*errs, fmt.Sprintf("%s: invalid region code %q", rPrefix, region))
		}
		rmodes := 0
		if rc.RelativeDiscount != nil {
			rmodes++
			if !validRelativeDiscount(*rc.RelativeDiscount) {
				*errs = append(*errs, fmt.Sprintf("%s: relative_discount must be strictly between 0 and 1", rPrefix))
			}
		}
		if rc.AbsoluteDiscount != nil {
			rmodes++
			m, err := parsePlayMoney(rc.AbsoluteDiscount.Currency, rc.AbsoluteDiscount.Amount)
			if err != nil {
				*errs = append(*errs, fmt.Sprintf("%s.absolute_discount: %v", rPrefix, err))
			} else if moneyIsZero(m) {
				*errs = append(*errs, fmt.Sprintf("%s.absolute_discount: amount must be greater than zero", rPrefix))
			}
		}
		if rc.NoOverride {
			rmodes++
		}
		if rmodes > 1 {
			*errs = append(*errs, fmt.Sprintf("%s: set at most one of relative_discount, absolute_discount or no_override", rPrefix))
		}
	}
}

func validatePlayBasePlan(errs *[]string, prefix string, bp playBasePlanSpec) {
	validatePlayState(errs, prefix, bp.State)
	validatePlayOfferTags(errs, prefix, bp.OfferTags)

	bpType := strings.ToLower(strings.TrimSpace(bp.Type))
	if bpType == "" {
		bpType = "auto_renewing"
	}
	switch bpType {
	case "auto_renewing":
		if !validAutoRenewingBillingPeriods[bp.BillingPeriod] {
			*errs = append(*errs, fmt.Sprintf("%s: invalid auto_renewing billing_period %q (use P1W, P1M, P3M, P6M or P1Y)", prefix, bp.BillingPeriod))
		}
		if bp.TimeExtension != "" {
			*errs = append(*errs, fmt.Sprintf("%s: time_extension applies only to prepaid base plans", prefix))
		}
		if bp.CommittedPaymentsCount != 0 || bp.RenewalType != "" {
			*errs = append(*errs, fmt.Sprintf("%s: committed_payments_count and renewal_type apply only to installments base plans", prefix))
		}
		validatePlayGraceAndHold(errs, prefix, bp.GracePeriod, bp.AccountHoldPeriod)
		if bp.ProrationMode != "" {
			if _, ok := normalizePlayProrationMode(bp.ProrationMode); !ok {
				*errs = append(*errs, fmt.Sprintf("%s: invalid proration_mode %q", prefix, bp.ProrationMode))
			}
		}
		if bp.ResubscribeState != "" {
			if _, ok := normalizePlayResubscribeState(bp.ResubscribeState); !ok {
				*errs = append(*errs, fmt.Sprintf("%s: invalid resubscribe_state %q", prefix, bp.ResubscribeState))
			}
		}
	case "prepaid":
		if !validPrepaidBillingPeriods[bp.BillingPeriod] {
			*errs = append(*errs, fmt.Sprintf("%s: invalid prepaid billing_period %q (use P1D, P3D, P1W, P1M, P2M, P3M, P6M or P1Y)", prefix, bp.BillingPeriod))
		}
		if bp.GracePeriod != "" || bp.AccountHoldPeriod != "" || bp.ProrationMode != "" || bp.ResubscribeState != "" {
			*errs = append(*errs, fmt.Sprintf("%s: grace_period, account_hold_period, proration_mode and resubscribe_state do not apply to prepaid base plans", prefix))
		}
		if bp.CommittedPaymentsCount != 0 || bp.RenewalType != "" {
			*errs = append(*errs, fmt.Sprintf("%s: committed_payments_count and renewal_type apply only to installments base plans", prefix))
		}
		if bp.TimeExtension != "" {
			if _, ok := normalizePlayTimeExtension(bp.TimeExtension); !ok {
				*errs = append(*errs, fmt.Sprintf("%s: invalid time_extension %q (use active or inactive)", prefix, bp.TimeExtension))
			}
		}
		if len(bp.Offers) > 0 {
			*errs = append(*errs, fmt.Sprintf("%s: prepaid base plans do not support subscription offers", prefix))
		}
	case "installments":
		if !validInstallmentsBillingPeriods[bp.BillingPeriod] {
			*errs = append(*errs, fmt.Sprintf("%s: invalid installments billing_period %q (use P1M)", prefix, bp.BillingPeriod))
		}
		if bp.CommittedPaymentsCount < 1 {
			*errs = append(*errs, fmt.Sprintf("%s: installments base plan requires committed_payments_count >= 1", prefix))
		}
		if bp.TimeExtension != "" {
			*errs = append(*errs, fmt.Sprintf("%s: time_extension applies only to prepaid base plans", prefix))
		}
		if bp.RenewalType != "" {
			if _, ok := normalizePlayInstallmentsRenewalType(bp.RenewalType); !ok {
				*errs = append(*errs, fmt.Sprintf("%s: invalid renewal_type %q", prefix, bp.RenewalType))
			}
		}
		validatePlayGraceAndHold(errs, prefix, bp.GracePeriod, bp.AccountHoldPeriod)
		if bp.ProrationMode != "" {
			if _, ok := normalizePlayProrationMode(bp.ProrationMode); !ok {
				*errs = append(*errs, fmt.Sprintf("%s: invalid proration_mode %q", prefix, bp.ProrationMode))
			}
		}
		if bp.ResubscribeState != "" {
			if _, ok := normalizePlayResubscribeState(bp.ResubscribeState); !ok {
				*errs = append(*errs, fmt.Sprintf("%s: invalid resubscribe_state %q", prefix, bp.ResubscribeState))
			}
		}
	default:
		*errs = append(*errs, fmt.Sprintf("%s: invalid base plan type %q (use auto_renewing, prepaid or installments)", prefix, bp.Type))
	}

	validatePlayPricingSpec(errs, prefix, bp.Price, bp.RegionalPrices, true)
	if bp.OtherRegions != nil {
		if bp.OtherRegions.USD != "" {
			if _, err := parsePlayMoney("USD", bp.OtherRegions.USD); err != nil {
				*errs = append(*errs, fmt.Sprintf("%s.other_regions.usd: %v", prefix, err))
			}
		}
		if bp.OtherRegions.EUR != "" {
			if _, err := parsePlayMoney("EUR", bp.OtherRegions.EUR); err != nil {
				*errs = append(*errs, fmt.Sprintf("%s.other_regions.eur: %v", prefix, err))
			}
		}
		if bp.Price == nil && (bp.OtherRegions.Available == nil || *bp.OtherRegions.Available) && (bp.OtherRegions.USD == "" || bp.OtherRegions.EUR == "") {
			*errs = append(*errs, fmt.Sprintf("%s.other_regions: requires both usd and eur when available and no base price is set", prefix))
		}
	}

	seenOffers := make(map[string]bool)
	for i, offer := range bp.Offers {
		oPrefix := fmt.Sprintf("%s.offers[%d]", prefix, i)
		if offer.ID != "" {
			oPrefix = fmt.Sprintf("%s.offers[%s]", prefix, offer.ID)
		}
		if !playSubIDRe.MatchString(offer.ID) {
			*errs = append(*errs, fmt.Sprintf("%s: invalid offer id %q (must match ^[a-z0-9][a-z0-9-]{0,62}$)", oPrefix, offer.ID))
		} else if seenOffers[offer.ID] {
			*errs = append(*errs, fmt.Sprintf("%s: duplicate offer id %q", oPrefix, offer.ID))
		} else {
			seenOffers[offer.ID] = true
		}
		validatePlaySubscriptionOffer(errs, oPrefix, offer)
	}
}

func validatePlayGraceAndHold(errs *[]string, prefix, graceRaw, holdRaw string) {
	var graceDays, holdDays int
	hasGrace := false
	hasHold := false
	if graceRaw != "" {
		d, ok := parsePlayDaysDuration(graceRaw)
		if !ok || d < 3 || d > 30 {
			*errs = append(*errs, fmt.Sprintf("%s: grace_period %q must be between P3D and P30D", prefix, graceRaw))
		} else {
			graceDays = d
			hasGrace = true
		}
	}
	if holdRaw != "" {
		d, ok := parsePlayDaysDuration(holdRaw)
		if !ok || d < 0 || d > 60 {
			*errs = append(*errs, fmt.Sprintf("%s: account_hold_period %q must be between P0D and P60D", prefix, holdRaw))
		} else {
			holdDays = d
			hasHold = true
		}
	}
	if hasGrace && hasHold {
		sum := graceDays + holdDays
		if sum < playMinGracePlusHoldDays || sum > playMaxGracePlusHoldDays {
			*errs = append(*errs, fmt.Sprintf("%s: grace_period (%dd) + account_hold_period (%dd) = %dd (must be %d–%d days)", prefix, graceDays, holdDays, sum, playMinGracePlusHoldDays, playMaxGracePlusHoldDays))
		}
	}
}

func validatePlaySubscriptionOffer(errs *[]string, prefix string, o playSubscriptionOfferSpec) {
	validatePlayState(errs, prefix, o.State)
	validatePlayOfferTags(errs, prefix, o.OfferTags)
	validateTimeRange(errs, prefix, o.StartTime, o.EndTime, false)

	if o.Eligibility != nil {
		if o.Eligibility.Acquisition != "" && o.Eligibility.Upgrade != nil {
			*errs = append(*errs, fmt.Sprintf("%s.eligibility: cannot set both acquisition and upgrade", prefix))
		}
		if o.Eligibility.Acquisition != "" {
			if _, err := parsePlayTargetingScope(o.Eligibility.Acquisition, true); err != nil {
				*errs = append(*errs, fmt.Sprintf("%s.eligibility.acquisition: %v", prefix, err))
			}
		}
		if o.Eligibility.Upgrade != nil {
			if _, err := parsePlayTargetingScope(o.Eligibility.Upgrade.Scope, false); err != nil {
				*errs = append(*errs, fmt.Sprintf("%s.eligibility.upgrade.scope: %v", prefix, err))
			}
			if o.Eligibility.Upgrade.BillingPeriod != "" && !playPeriodDurationRe.MatchString(o.Eligibility.Upgrade.BillingPeriod) {
				*errs = append(*errs, fmt.Sprintf("%s.eligibility.upgrade.billing_period: invalid ISO-8601 duration %q", prefix, o.Eligibility.Upgrade.BillingPeriod))
			}
		}
	}

	for _, region := range sortedMapKeys(o.RegionalAvailability) {
		if !playRegionRe.MatchString(region) {
			*errs = append(*errs, fmt.Sprintf("%s.regional_availability: invalid region code %q", prefix, region))
		}
	}

	if len(o.Phases) == 0 {
		*errs = append(*errs, fmt.Sprintf("%s: at least one phase is required", prefix))
		return
	}
	if len(o.Phases) > playMaxSubOfferPhases {
		*errs = append(*errs, fmt.Sprintf("%s: has %d phases (max %d)", prefix, len(o.Phases), playMaxSubOfferPhases))
	}
	for i, phase := range o.Phases {
		pPrefix := fmt.Sprintf("%s.phases[%d]", prefix, i)
		if !playPeriodDurationRe.MatchString(phase.Duration) {
			*errs = append(*errs, fmt.Sprintf("%s: invalid duration %q (expected ISO-8601 duration such as P7D, P14D, P1M)", pPrefix, phase.Duration))
		}
		modes := 0
		if phase.Free {
			modes++
		}
		if phase.Price != nil {
			modes++
			if _, err := parsePlayMoney(phase.Price.Currency, phase.Price.Amount); err != nil {
				*errs = append(*errs, fmt.Sprintf("%s.price: %v", pPrefix, err))
			}
		}
		if phase.RelativeDiscount != nil {
			modes++
			if !validRelativeDiscount(*phase.RelativeDiscount) {
				*errs = append(*errs, fmt.Sprintf("%s: relative_discount must be strictly between 0 and 1", pPrefix))
			}
		}
		if phase.AbsoluteDiscount != nil {
			modes++
			m, err := parsePlayMoney(phase.AbsoluteDiscount.Currency, phase.AbsoluteDiscount.Amount)
			if err != nil {
				*errs = append(*errs, fmt.Sprintf("%s.absolute_discount: %v", pPrefix, err))
			} else if moneyIsZero(m) {
				*errs = append(*errs, fmt.Sprintf("%s.absolute_discount: amount must be greater than zero", pPrefix))
			}
		}
		if modes > 1 {
			*errs = append(*errs, fmt.Sprintf("%s: set only one of free, price, relative_discount or absolute_discount", pPrefix))
		}
		if modes == 0 && len(phase.RegionalPrices) == 0 {
			*errs = append(*errs, fmt.Sprintf("%s: must set free, price, relative_discount, absolute_discount or regional_prices", pPrefix))
		}
		if phase.Free {
			if phase.RecurrenceCount != 0 && phase.RecurrenceCount != 1 {
				*errs = append(*errs, fmt.Sprintf("%s: free trial phase recurrence_count must be 1 (got %d)", pPrefix, phase.RecurrenceCount))
			}
			if i > 0 {
				*errs = append(*errs, fmt.Sprintf("%s: free trial phase must be the first phase", pPrefix))
			}
		} else {
			if phase.RecurrenceCount < 1 {
				*errs = append(*errs, fmt.Sprintf("%s: paid phase requires recurrence_count >= 1", pPrefix))
			}
		}
		for _, region := range sortedMapKeys(phase.RegionalPrices) {
			rp := phase.RegionalPrices[region]
			rPrefix := fmt.Sprintf("%s.regional_prices[%s]", pPrefix, region)
			if !playRegionRe.MatchString(region) {
				*errs = append(*errs, fmt.Sprintf("%s: invalid region code %q", rPrefix, region))
			}
			rmodes := 0
			if rp.Free {
				rmodes++
			}
			if rp.Price != nil {
				rmodes++
				if _, err := parsePlayMoney(rp.Price.Currency, rp.Price.Amount); err != nil {
					*errs = append(*errs, fmt.Sprintf("%s.price: %v", rPrefix, err))
				}
			}
			if rp.RelativeDiscount != nil {
				rmodes++
				if !validRelativeDiscount(*rp.RelativeDiscount) {
					*errs = append(*errs, fmt.Sprintf("%s: relative_discount must be strictly between 0 and 1", rPrefix))
				}
			}
			if rp.AbsoluteDiscount != nil {
				rmodes++
				m, err := parsePlayMoney(rp.AbsoluteDiscount.Currency, rp.AbsoluteDiscount.Amount)
				if err != nil {
					*errs = append(*errs, fmt.Sprintf("%s.absolute_discount: %v", rPrefix, err))
				} else if moneyIsZero(m) {
					*errs = append(*errs, fmt.Sprintf("%s.absolute_discount: amount must be greater than zero", rPrefix))
				}
			}
			if rmodes != 1 {
				*errs = append(*errs, fmt.Sprintf("%s: set exactly one of free, price, relative_discount or absolute_discount", rPrefix))
			}
		}
		if phase.OtherRegions != nil {
			omodes := 0
			if phase.OtherRegions.Free {
				omodes++
			}
			if phase.OtherRegions.RelativeDiscount != nil {
				omodes++
				if !validRelativeDiscount(*phase.OtherRegions.RelativeDiscount) {
					*errs = append(*errs, fmt.Sprintf("%s.other_regions: relative_discount must be strictly between 0 and 1", pPrefix))
				}
			}
			if phase.OtherRegions.USD != "" || phase.OtherRegions.EUR != "" {
				omodes++
				if phase.OtherRegions.USD != "" {
					if _, err := parsePlayMoney("USD", phase.OtherRegions.USD); err != nil {
						*errs = append(*errs, fmt.Sprintf("%s.other_regions.usd: %v", pPrefix, err))
					}
				}
				if phase.OtherRegions.EUR != "" {
					if _, err := parsePlayMoney("EUR", phase.OtherRegions.EUR); err != nil {
						*errs = append(*errs, fmt.Sprintf("%s.other_regions.eur: %v", pPrefix, err))
					}
				}
			}
			if omodes != 1 {
				*errs = append(*errs, fmt.Sprintf("%s.other_regions: set exactly one of free, relative_discount or usd/eur", pPrefix))
			}
		}
	}
}

func validateTimeRange(errs *[]string, prefix, startRaw, endRaw string, requireBoth bool) {
	var start, end time.Time
	var errS, errE error
	if startRaw != "" {
		start, errS = time.Parse(time.RFC3339, startRaw)
		if errS != nil {
			*errs = append(*errs, fmt.Sprintf("%s: invalid start_time %q (expected RFC3339)", prefix, startRaw))
		}
	} else if requireBoth {
		*errs = append(*errs, fmt.Sprintf("%s: start_time is required", prefix))
	}
	if endRaw != "" {
		end, errE = time.Parse(time.RFC3339, endRaw)
		if errE != nil {
			*errs = append(*errs, fmt.Sprintf("%s: invalid end_time %q (expected RFC3339)", prefix, endRaw))
		}
	} else if requireBoth {
		*errs = append(*errs, fmt.Sprintf("%s: end_time is required", prefix))
	}
	if startRaw != "" && endRaw != "" && errS == nil && errE == nil && !end.After(start) {
		*errs = append(*errs, fmt.Sprintf("%s: end_time must be after start_time", prefix))
	}
}

func validRelativeDiscount(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 && v < 1
}

func parsePlayDaysDuration(raw string) (int, bool) {
	m := playDayDurationRe.FindStringSubmatch(raw)
	if len(m) != 2 {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	return n, err == nil
}

func normalizePlayProrationMode(raw string) (string, bool) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "CHARGE_ON_NEXT_BILLING_DATE", "SUBSCRIPTION_PRORATION_MODE_CHARGE_ON_NEXT_BILLING_DATE":
		return "SUBSCRIPTION_PRORATION_MODE_CHARGE_ON_NEXT_BILLING_DATE", true
	case "CHARGE_FULL_PRICE_IMMEDIATELY", "SUBSCRIPTION_PRORATION_MODE_CHARGE_FULL_PRICE_IMMEDIATELY":
		return "SUBSCRIPTION_PRORATION_MODE_CHARGE_FULL_PRICE_IMMEDIATELY", true
	default:
		return "", false
	}
}

func normalizePlayResubscribeState(raw string) (string, bool) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "ACTIVE", "RESUBSCRIBE_STATE_ACTIVE":
		return "RESUBSCRIBE_STATE_ACTIVE", true
	case "INACTIVE", "RESUBSCRIBE_STATE_INACTIVE":
		return "RESUBSCRIBE_STATE_INACTIVE", true
	default:
		return "", false
	}
}

func normalizePlayTimeExtension(raw string) (string, bool) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "ACTIVE", "TIME_EXTENSION_ACTIVE":
		return "TIME_EXTENSION_ACTIVE", true
	case "INACTIVE", "TIME_EXTENSION_INACTIVE":
		return "TIME_EXTENSION_INACTIVE", true
	default:
		return "", false
	}
}

func normalizePlayInstallmentsRenewalType(raw string) (string, bool) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "RENEWS_WITH_COMMITMENT", "RENEWAL_TYPE_RENEWS_WITH_COMMITMENT":
		return "RENEWAL_TYPE_RENEWS_WITH_COMMITMENT", true
	case "RENEWS_WITHOUT_COMMITMENT", "RENEWAL_TYPE_RENEWS_WITHOUT_COMMITMENT":
		return "RENEWAL_TYPE_RENEWS_WITHOUT_COMMITMENT", true
	default:
		return "", false
	}
}

func normalizePreOrderPriceChangeBehavior(raw string) (string, bool) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "TWO_POINT_LOWEST", "PRE_ORDER_PRICE_CHANGE_BEHAVIOR_TWO_POINT_LOWEST":
		return "PRE_ORDER_PRICE_CHANGE_BEHAVIOR_TWO_POINT_LOWEST", true
	case "NEW_ORDERS_ONLY", "PRE_ORDER_PRICE_CHANGE_BEHAVIOR_NEW_ORDERS_ONLY":
		return "PRE_ORDER_PRICE_CHANGE_BEHAVIOR_NEW_ORDERS_ONLY", true
	default:
		return "", false
	}
}

func parsePlayTargetingScope(raw string, allowAny bool) (*playTargetingRuleScopeWire, error) {
	s := strings.TrimSpace(raw)
	switch strings.ToLower(s) {
	case "this_subscription", "this":
		return &playTargetingRuleScopeWire{ThisSubscription: &playEmptyObj{}}, nil
	case "any_subscription", "any_subscription_in_app", "any":
		if !allowAny {
			return nil, errors.New("upgrade scope must be this_subscription or a specific subscription product ID")
		}
		return &playTargetingRuleScopeWire{AnySubscriptionInApp: &playEmptyObj{}}, nil
	default:
		if playProductIDRe.MatchString(s) {
			return &playTargetingRuleScopeWire{SpecificSubscriptionInApp: s}, nil
		}
		if allowAny {
			return nil, fmt.Errorf("invalid scope %q (use this_subscription, any_subscription or a subscription product ID)", raw)
		}
		return nil, fmt.Errorf("invalid scope %q (use this_subscription or a subscription product ID)", raw)
	}
}

// parsePlayMoney parses a currency code and non-negative decimal amount string
// (e.g. "USD", "9.99") into Google Play's Money representation.
func parsePlayMoney(currency, amount string) (playMoney, error) {
	currency = strings.ToUpper(strings.TrimSpace(currency))
	if !playCurrencyRe.MatchString(currency) {
		return playMoney{}, fmt.Errorf("invalid currency %q (expected 3-letter ISO-4217 code such as USD)", currency)
	}
	amount = strings.TrimSpace(amount)
	if amount == "" {
		return playMoney{}, errors.New("amount is required")
	}
	if strings.HasPrefix(amount, "-") || strings.HasPrefix(amount, "+") {
		return playMoney{}, fmt.Errorf("invalid amount %q (must be non-negative)", amount)
	}
	parts := strings.Split(amount, ".")
	if len(parts) > 2 {
		return playMoney{}, fmt.Errorf("invalid amount %q", amount)
	}
	whole := parts[0]
	frac := ""
	if len(parts) == 2 {
		frac = parts[1]
	}
	if whole == "" && frac == "" {
		return playMoney{}, fmt.Errorf("invalid amount %q", amount)
	}
	if whole == "" {
		whole = "0"
	}
	for i := range len(whole) {
		if whole[i] < '0' || whole[i] > '9' {
			return playMoney{}, fmt.Errorf("invalid amount %q", amount)
		}
	}
	if len(frac) > 9 {
		return playMoney{}, fmt.Errorf("invalid amount %q (at most 9 fractional digits)", amount)
	}
	for i := range len(frac) {
		if frac[i] < '0' || frac[i] > '9' {
			return playMoney{}, fmt.Errorf("invalid amount %q", amount)
		}
	}
	whole = strings.TrimLeft(whole, "0")
	if whole == "" {
		whole = "0"
	}
	if len(whole) > 18 {
		return playMoney{}, fmt.Errorf("amount %q is too large", amount)
	}
	var nanos int32
	if frac != "" {
		padded := frac + strings.Repeat("0", 9-len(frac))
		n, err := strconv.ParseInt(padded, 10, 32)
		if err != nil {
			return playMoney{}, fmt.Errorf("invalid amount %q: %w", amount, err)
		}
		nanos = int32(n)
	}
	return playMoney{
		CurrencyCode: currency,
		Units:        whole,
		Nanos:        nanos,
	}, nil
}

func normPlayMoneyUnits(units string) string {
	u := strings.TrimLeft(strings.TrimSpace(units), "0")
	if u == "" {
		return "0"
	}
	return u
}

func normalizePlayMoney(m playMoney) playMoney {
	return playMoney{
		CurrencyCode: m.CurrencyCode,
		Units:        normPlayMoneyUnits(m.Units),
		Nanos:        m.Nanos,
	}
}

func moneyIsZero(m playMoney) bool {
	return normPlayMoneyUnits(m.Units) == "0" && m.Nanos == 0
}

func moneyKey(m playMoney) string {
	n := normalizePlayMoney(m)
	return fmt.Sprintf("%s:%s.%09d", n.CurrencyCode, n.Units, n.Nanos)
}

func playMoneyEqual(a, b playMoney) bool {
	return normalizePlayMoney(a) == normalizePlayMoney(b)
}

func playMoneyPtrEqual(a, b *playMoney) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return playMoneyEqual(*a, *b)
}

// playPriceConverter caches convertRegionPrices responses within a single sync run.
type playPriceConverter struct {
	client *googlePlayClient
	pkg    string
	cache  map[string]*playConvertRegionPricesResponse
}

func (pc *playPriceConverter) convert(ctx context.Context, base playMoney) (*playConvertRegionPricesResponse, error) {
	key := moneyKey(base)
	if cached, ok := pc.cache[key]; ok {
		return cached, nil
	}
	resp, err := pc.client.convertRegionPrices(ctx, pc.pkg, normalizePlayMoney(base))
	if err != nil {
		return nil, err
	}
	pc.cache[key] = resp
	return resp, nil
}

// syncGooglePlayProducts validates and idempotently reconciles one-time products
// and subscriptions (including purchase options, base plans and offers) against
// the Google Play Android Publisher v3 monetization API.
func syncGooglePlayProducts(ctx context.Context, c *googlePlayClient, cat *storeProductsCatalog, dryRun bool) (*playProductsSyncResult, error) {
	if err := validatePlayProducts(cat); err != nil {
		return nil, err
	}
	pkg := strings.TrimSpace(cat.GooglePlay.PackageName)
	regionsVersion := strings.TrimSpace(cat.GooglePlay.RegionsVersion)
	converter := &playPriceConverter{
		client: c,
		pkg:    pkg,
		cache:  make(map[string]*playConvertRegionPricesResponse),
	}

	res := &playProductsSyncResult{
		PackageName: pkg,
		DryRun:      dryRun,
	}

	for _, spec := range cat.OneTimeProducts {
		if err := syncOneTimeProduct(ctx, c, converter, pkg, regionsVersion, spec, dryRun, res); err != nil {
			return nil, err
		}
	}
	for _, spec := range cat.Subscriptions {
		if err := syncSubscription(ctx, c, converter, pkg, regionsVersion, spec, dryRun, res); err != nil {
			return nil, err
		}
	}
	return res, nil
}

func effectiveRegionsVersion(configured string, conv *playConvertRegionPricesResponse) string {
	if configured != "" {
		return configured
	}
	if conv != nil && conv.RegionVersion != nil && strings.TrimSpace(conv.RegionVersion.Version) != "" {
		return strings.TrimSpace(conv.RegionVersion.Version)
	}
	return defaultPlayRegionsVersion
}

func syncOneTimeProduct(ctx context.Context, c *googlePlayClient, converter *playPriceConverter, pkg, configuredRV string, spec storeOneTimeProductSpec, dryRun bool, res *playProductsSyncResult) error {
	purchaseOptionSpecs := spec.PurchaseOptions
	if len(purchaseOptionSpecs) == 0 {
		buy := &playBuyOptionSpec{}
		if spec.Type == "consumable" {
			buy.MultiQuantity = true
		}
		purchaseOptionSpecs = []playPurchaseOptionSpec{{
			ID:             "default",
			State:          "active",
			Buy:            buy,
			Price:          spec.Price,
			RegionalPrices: spec.RegionalPrices,
		}}
	}

	rv := configuredRV
	desiredOptions := make([]playOneTimePurchaseOption, 0, len(purchaseOptionSpecs))
	optionRegions := make(map[string][]string, len(purchaseOptionSpecs))
	for _, poSpec := range purchaseOptionSpecs {
		regConfigs, conv, err := buildOneTimePurchaseOptionRegions(ctx, converter, poSpec.Price, poSpec.RegionalPrices)
		if err != nil {
			return fmt.Errorf("one-time product %q purchase option %q: %w", spec.ID, poSpec.ID, err)
		}
		rv = effectiveRegionsVersion(rv, conv)
		po := playOneTimePurchaseOption{
			PurchaseOptionID:                      poSpec.ID,
			RegionalPricingAndAvailabilityConfigs: regConfigs,
			OfferTags:                             toPlayOfferTags(poSpec.OfferTags),
		}
		if poSpec.Rent != nil {
			po.RentOption = &playOneTimeRentOption{
				RentalPeriod:     poSpec.Rent.RentalPeriod,
				ExpirationPeriod: poSpec.Rent.ExpirationPeriod,
			}
		} else {
			buy := &playOneTimeBuyOption{}
			if poSpec.Buy != nil {
				buy.LegacyCompatible = poSpec.Buy.LegacyCompatible
				buy.MultiQuantityEnabled = poSpec.Buy.MultiQuantity
			}
			po.BuyOption = buy
		}
		desiredOptions = append(desiredOptions, po)
		regions := make([]string, 0, len(regConfigs))
		for _, rc := range regConfigs {
			if rc.Availability == "AVAILABLE" {
				regions = append(regions, rc.RegionCode)
			}
		}
		optionRegions[poSpec.ID] = regions
	}
	if rv == "" {
		rv = defaultPlayRegionsVersion
	}

	desired := playOneTimeProduct{
		PackageName:                pkg,
		ProductID:                  spec.ID,
		Listings:                   buildOneTimeProductListings(spec.Localizations),
		PurchaseOptions:            desiredOptions,
		OfferTags:                  toPlayOfferTags(spec.OfferTags),
		TaxAndComplianceSettings:   toPlayTaxCompliance(spec.TaxAndCompliance),
		RestrictedPaymentCountries: toPlayRestrictedCountries(spec.RestrictedPaymentCountries),
	}

	remote, exists, err := c.getOneTimeProduct(ctx, pkg, spec.ID)
	if err != nil {
		return err
	}

	var current *playOneTimeProduct
	if !exists {
		res.record("one_time_product", spec.ID, "create", fmt.Sprintf("%d locale(s), %d purchase option(s)", len(desired.Listings), len(desired.PurchaseOptions)))
		if !dryRun {
			created, err := c.createOneTimeProduct(ctx, pkg, desired, rv)
			if err != nil {
				return err
			}
			current = created
		}
	} else {
		payload, changed := mergeAndDiffOneTimeProduct(desired, *remote)
		if !changed {
			res.record("one_time_product", spec.ID, "unchanged", "")
			current = remote
		} else {
			res.record("one_time_product", spec.ID, "update", fmt.Sprintf("%d locale(s), %d purchase option(s)", len(desired.Listings), len(desired.PurchaseOptions)))
			if !dryRun {
				mask := deriveOneTimeProductUpdateMask(payload, *remote)
				updated, err := c.updateOneTimeProduct(ctx, pkg, spec.ID, payload, mask, rv)
				if err != nil {
					return err
				}
				current = updated
			} else {
				current = remote
			}
		}
	}

	// Reconcile purchase option activation states.
	remotePOStates := make(map[string]string)
	if current != nil {
		for _, po := range current.PurchaseOptions {
			remotePOStates[po.PurchaseOptionID] = po.State
		}
	}
	var stateReqs []playPurchaseOptionStateRequest
	for _, poSpec := range purchaseOptionSpecs {
		desiredState := normalizePlayDesiredState(poSpec.State)
		curState := remotePOStates[poSpec.ID]
		target := spec.ID + "/" + poSpec.ID
		switch {
		case desiredState == "ACTIVE" && curState != "ACTIVE":
			res.record("purchase_option", target, "activate", "")
			stateReqs = append(stateReqs, playPurchaseOptionStateRequest{
				ActivatePurchaseOptionRequest: &playPurchaseOptionStateTarget{
					PackageName:      pkg,
					ProductID:        spec.ID,
					PurchaseOptionID: poSpec.ID,
				},
			})
		case desiredState == "INACTIVE" && curState == "ACTIVE":
			res.record("purchase_option", target, "deactivate", "")
			stateReqs = append(stateReqs, playPurchaseOptionStateRequest{
				DeactivatePurchaseOptionRequest: &playPurchaseOptionStateTarget{
					PackageName:      pkg,
					ProductID:        spec.ID,
					PurchaseOptionID: poSpec.ID,
				},
			})
		default:
			res.record("purchase_option", target, "unchanged", strings.ToLower(desiredState))
		}
	}
	if len(stateReqs) > 0 && !dryRun {
		if err := c.batchUpdatePurchaseOptionStates(ctx, pkg, spec.ID, stateReqs); err != nil {
			return err
		}
	}

	// Reconcile one-time product offers per purchase option.
	for _, poSpec := range purchaseOptionSpecs {
		if len(poSpec.Offers) == 0 {
			continue
		}
		remoteOffers := make(map[string]playOneTimeOffer)
		if exists {
			listed, err := c.listOneTimeOffers(ctx, pkg, spec.ID, poSpec.ID)
			if err != nil {
				return err
			}
			for _, o := range listed {
				remoteOffers[o.OfferID] = o
			}
		}
		for _, offerSpec := range poSpec.Offers {
			desiredOffer, offerRV, err := buildOneTimeOffer(ctx, converter, pkg, spec.ID, poSpec.ID, optionRegions[poSpec.ID], rv, offerSpec)
			if err != nil {
				return fmt.Errorf("one-time product %q purchase option %q offer %q: %w", spec.ID, poSpec.ID, offerSpec.ID, err)
			}
			target := spec.ID + "/" + poSpec.ID + "/" + offerSpec.ID
			remoteOffer, offerExists := remoteOffers[offerSpec.ID]
			curOfferState := ""
			if !offerExists {
				res.record("one_time_offer", target, "create", "")
				if !dryRun {
					mask := deriveOneTimeOfferUpdateMask(desiredOffer, nil)
					created, err := c.upsertOneTimeOffer(ctx, pkg, spec.ID, poSpec.ID, desiredOffer, mask, offerRV, true)
					if err != nil {
						return err
					}
					curOfferState = created.State
				}
			} else {
				curOfferState = remoteOffer.State
				if oneTimeOfferEqual(desiredOffer, remoteOffer) {
					res.record("one_time_offer", target, "unchanged", "")
				} else {
					res.record("one_time_offer", target, "update", "")
					if !dryRun {
						mask := deriveOneTimeOfferUpdateMask(desiredOffer, &remoteOffer)
						updated, err := c.upsertOneTimeOffer(ctx, pkg, spec.ID, poSpec.ID, desiredOffer, mask, offerRV, false)
						if err != nil {
							return err
						}
						curOfferState = updated.State
					}
				}
			}
			desiredState := normalizePlayDesiredState(offerSpec.State)
			switch {
			case desiredState == "ACTIVE" && curOfferState != "ACTIVE":
				res.record("one_time_offer", target, "activate", "")
				if !dryRun {
					if err := c.activateOneTimeOffer(ctx, pkg, spec.ID, poSpec.ID, offerSpec.ID); err != nil {
						return err
					}
				}
			case desiredState == "INACTIVE" && curOfferState == "ACTIVE":
				res.record("one_time_offer", target, "deactivate", "")
				if !dryRun {
					if err := c.deactivateOneTimeOffer(ctx, pkg, spec.ID, poSpec.ID, offerSpec.ID); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func syncSubscription(ctx context.Context, c *googlePlayClient, converter *playPriceConverter, pkg, configuredRV string, spec storeSubscriptionSpec, dryRun bool, res *playProductsSyncResult) error {
	rv := configuredRV
	desiredPlans := make([]playBasePlan, 0, len(spec.BasePlans))
	planRegions := make(map[string][]string, len(spec.BasePlans))
	planOtherAvail := make(map[string]bool, len(spec.BasePlans))
	for _, bpSpec := range spec.BasePlans {
		bp, conv, err := buildPlayBasePlan(ctx, converter, bpSpec)
		if err != nil {
			return fmt.Errorf("subscription %q base plan %q: %w", spec.ID, bpSpec.ID, err)
		}
		rv = effectiveRegionsVersion(rv, conv)
		desiredPlans = append(desiredPlans, bp)
		regions := make([]string, 0, len(bp.RegionalConfigs))
		for _, rc := range bp.RegionalConfigs {
			if rc.NewSubscriberAvailability {
				regions = append(regions, rc.RegionCode)
			}
		}
		planRegions[bpSpec.ID] = regions
		if bp.OtherRegionsConfig != nil {
			planOtherAvail[bpSpec.ID] = bp.OtherRegionsConfig.NewSubscriberAvailability
		}
	}
	if rv == "" {
		rv = defaultPlayRegionsVersion
	}

	desired := playSubscription{
		PackageName:                pkg,
		ProductID:                  spec.ID,
		Listings:                   buildSubscriptionListings(spec.Localizations),
		BasePlans:                  desiredPlans,
		TaxAndComplianceSettings:   toPlayTaxCompliance(spec.TaxAndCompliance),
		RestrictedPaymentCountries: toPlayRestrictedCountries(spec.RestrictedPaymentCountries),
	}

	remote, exists, err := c.getSubscription(ctx, pkg, spec.ID)
	if err != nil {
		return err
	}

	var current *playSubscription
	if !exists {
		res.record("subscription", spec.ID, "create", fmt.Sprintf("%d locale(s), %d base plan(s)", len(desired.Listings), len(desired.BasePlans)))
		if !dryRun {
			created, err := c.createSubscription(ctx, pkg, desired, rv)
			if err != nil {
				return err
			}
			current = created
		}
	} else {
		payload, changed := mergeAndDiffSubscription(desired, *remote)
		if !changed {
			res.record("subscription", spec.ID, "unchanged", "")
			current = remote
		} else {
			res.record("subscription", spec.ID, "update", fmt.Sprintf("%d locale(s), %d base plan(s)", len(desired.Listings), len(desired.BasePlans)))
			if !dryRun {
				mask := deriveSubscriptionUpdateMask(payload, *remote)
				updated, err := c.updateSubscription(ctx, pkg, spec.ID, payload, mask, rv)
				if err != nil {
					return err
				}
				current = updated
			} else {
				current = remote
			}
		}
	}

	// Reconcile base plan activation states before touching their offers.
	remoteBPStates := make(map[string]string)
	if current != nil {
		for _, bp := range current.BasePlans {
			remoteBPStates[bp.BasePlanID] = bp.State
		}
	}
	for _, bpSpec := range spec.BasePlans {
		desiredState := normalizePlayDesiredState(bpSpec.State)
		curState := remoteBPStates[bpSpec.ID]
		target := spec.ID + "/" + bpSpec.ID
		switch {
		case desiredState == "ACTIVE" && curState != "ACTIVE":
			res.record("base_plan", target, "activate", "")
			if !dryRun {
				if err := c.activateBasePlan(ctx, pkg, spec.ID, bpSpec.ID); err != nil {
					return err
				}
			}
		case desiredState == "INACTIVE" && curState == "ACTIVE":
			res.record("base_plan", target, "deactivate", "")
			if !dryRun {
				if err := c.deactivateBasePlan(ctx, pkg, spec.ID, bpSpec.ID); err != nil {
					return err
				}
			}
		default:
			res.record("base_plan", target, "unchanged", strings.ToLower(desiredState))
		}
	}

	// Reconcile subscription offers per base plan.
	for _, bpSpec := range spec.BasePlans {
		if len(bpSpec.Offers) == 0 {
			continue
		}
		remoteOffers := make(map[string]playSubscriptionOffer)
		if exists {
			// Check whether the base plan already existed remotely before listing its offers.
			if _, bpExisted := remoteBPStates[bpSpec.ID]; bpExisted {
				listed, err := c.listSubscriptionOffers(ctx, pkg, spec.ID, bpSpec.ID)
				if err != nil {
					return err
				}
				for _, o := range listed {
					remoteOffers[o.OfferID] = o
				}
			}
		}
		for _, offerSpec := range bpSpec.Offers {
			desiredOffer, offerRV, err := buildSubscriptionOffer(ctx, converter, pkg, spec.ID, bpSpec.ID, planRegions[bpSpec.ID], planOtherAvail[bpSpec.ID], rv, offerSpec)
			if err != nil {
				return fmt.Errorf("subscription %q base plan %q offer %q: %w", spec.ID, bpSpec.ID, offerSpec.ID, err)
			}
			target := spec.ID + "/" + bpSpec.ID + "/" + offerSpec.ID
			remoteOffer, offerExists := remoteOffers[offerSpec.ID]
			curOfferState := ""
			if !offerExists {
				res.record("subscription_offer", target, "create", fmt.Sprintf("%d phase(s)", len(desiredOffer.Phases)))
				if !dryRun {
					created, err := c.createSubscriptionOffer(ctx, pkg, spec.ID, bpSpec.ID, desiredOffer, offerRV)
					if err != nil {
						return err
					}
					curOfferState = created.State
				}
			} else {
				curOfferState = remoteOffer.State
				if subscriptionOfferEqual(desiredOffer, remoteOffer) {
					res.record("subscription_offer", target, "unchanged", "")
				} else {
					res.record("subscription_offer", target, "update", fmt.Sprintf("%d phase(s)", len(desiredOffer.Phases)))
					if !dryRun {
						mask := deriveSubscriptionOfferUpdateMask(desiredOffer, remoteOffer)
						updated, err := c.updateSubscriptionOffer(ctx, pkg, spec.ID, bpSpec.ID, offerSpec.ID, desiredOffer, mask, offerRV)
						if err != nil {
							return err
						}
						curOfferState = updated.State
					}
				}
			}
			desiredState := normalizePlayDesiredState(offerSpec.State)
			switch {
			case desiredState == "ACTIVE" && curOfferState != "ACTIVE":
				res.record("subscription_offer", target, "activate", "")
				if !dryRun {
					if err := c.activateSubscriptionOffer(ctx, pkg, spec.ID, bpSpec.ID, offerSpec.ID); err != nil {
						return err
					}
				}
			case desiredState == "INACTIVE" && curOfferState == "ACTIVE":
				res.record("subscription_offer", target, "deactivate", "")
				if !dryRun {
					if err := c.deactivateSubscriptionOffer(ctx, pkg, spec.ID, bpSpec.ID, offerSpec.ID); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// Payload builders.

func buildOneTimeProductListings(locs map[string]storeProductLocalizationSpec) []playOneTimeProductListing {
	out := make([]playOneTimeProductListing, 0, len(locs))
	for rawLocale, loc := range locs {
		out = append(out, playOneTimeProductListing{
			LanguageCode: mapToGooglePlayLocale(strings.TrimSpace(rawLocale)),
			Title:        strings.TrimSpace(loc.Title),
			Description:  strings.TrimSpace(loc.Description),
		})
	}
	slices.SortFunc(out, func(a, b playOneTimeProductListing) int {
		return strings.Compare(a.LanguageCode, b.LanguageCode)
	})
	return out
}

func buildSubscriptionListings(locs map[string]storeProductLocalizationSpec) []playSubscriptionListing {
	out := make([]playSubscriptionListing, 0, len(locs))
	for rawLocale, loc := range locs {
		var benefits []string
		for _, b := range loc.Benefits {
			benefits = append(benefits, strings.TrimSpace(b))
		}
		out = append(out, playSubscriptionListing{
			LanguageCode: mapToGooglePlayLocale(strings.TrimSpace(rawLocale)),
			Title:        strings.TrimSpace(loc.Title),
			Description:  strings.TrimSpace(loc.Description),
			Benefits:     benefits,
		})
	}
	slices.SortFunc(out, func(a, b playSubscriptionListing) int {
		return strings.Compare(a.LanguageCode, b.LanguageCode)
	})
	return out
}

func buildOneTimePurchaseOptionRegions(ctx context.Context, converter *playPriceConverter, base *playStorePriceSpec, overrides map[string]storeRegionPriceOverride) ([]playOneTimePurchaseOptionRegionalConfig, *playConvertRegionPricesResponse, error) {
	byRegion := make(map[string]playOneTimePurchaseOptionRegionalConfig)
	var conv *playConvertRegionPricesResponse
	if base != nil {
		baseMoney, err := parsePlayMoney(base.Currency, base.Amount)
		if err != nil {
			return nil, nil, err
		}
		conv, err = converter.convert(ctx, baseMoney)
		if err != nil {
			return nil, nil, err
		}
		for region, crp := range conv.ConvertedRegionPrices {
			code := region
			if crp.RegionCode != "" {
				code = crp.RegionCode
			}
			p := normalizePlayMoney(crp.Price)
			byRegion[code] = playOneTimePurchaseOptionRegionalConfig{
				RegionCode:   code,
				Availability: "AVAILABLE",
				Price:        &p,
			}
		}
	}
	for _, region := range sortedMapKeys(overrides) {
		ov := overrides[region]
		entry := byRegion[region]
		entry.RegionCode = region
		if ov.Currency != "" || ov.Amount != "" {
			p, err := parsePlayMoney(ov.Currency, ov.Amount)
			if err != nil {
				return nil, nil, err
			}
			entry.Price = &p
			if entry.Availability == "" {
				entry.Availability = "AVAILABLE"
			}
		}
		if ov.Available != nil {
			if *ov.Available {
				entry.Availability = "AVAILABLE"
			} else {
				entry.Availability = "NO_LONGER_AVAILABLE"
			}
		}
		if entry.Availability == "" {
			entry.Availability = "AVAILABLE"
		}
		byRegion[region] = entry
	}
	out := make([]playOneTimePurchaseOptionRegionalConfig, 0, len(byRegion))
	for _, region := range sortedMapKeys(byRegion) {
		out = append(out, byRegion[region])
	}
	return out, conv, nil
}

func buildOneTimeOffer(ctx context.Context, converter *playPriceConverter, pkg, productID, poID string, poRegions []string, defaultRV string, spec playOneTimeOfferSpec) (playOneTimeOffer, string, error) {
	rv := defaultRV
	var absConverted map[string]playMoney
	if spec.AbsoluteDiscount != nil {
		m, err := parsePlayMoney(spec.AbsoluteDiscount.Currency, spec.AbsoluteDiscount.Amount)
		if err != nil {
			return playOneTimeOffer{}, "", err
		}
		conv, err := converter.convert(ctx, m)
		if err != nil {
			return playOneTimeOffer{}, "", err
		}
		rv = effectiveRegionsVersion(rv, conv)
		absConverted = make(map[string]playMoney, len(conv.ConvertedRegionPrices))
		for region, crp := range conv.ConvertedRegionPrices {
			code := region
			if crp.RegionCode != "" {
				code = crp.RegionCode
			}
			absConverted[code] = normalizePlayMoney(crp.Price)
		}
	}

	byRegion := make(map[string]playOneTimeOfferRegionalConfig)
	for _, region := range poRegions {
		rc := playOneTimeOfferRegionalConfig{
			RegionCode:   region,
			Availability: "AVAILABLE",
		}
		switch {
		case spec.RelativeDiscount != nil:
			v := *spec.RelativeDiscount
			rc.RelativeDiscount = &v
		case absConverted != nil:
			if m, ok := absConverted[region]; ok {
				cp := m
				rc.AbsoluteDiscount = &cp
			} else {
				continue
			}
		case spec.NoOverride:
			rc.NoOverride = &playEmptyObj{}
		default:
			continue
		}
		byRegion[region] = rc
	}
	for _, region := range sortedMapKeys(spec.RegionalConfigs) {
		ov := spec.RegionalConfigs[region]
		rc := byRegion[region]
		rc.RegionCode = region
		if rc.Availability == "" {
			rc.Availability = "AVAILABLE"
		}
		if ov.Available != nil {
			if *ov.Available {
				rc.Availability = "AVAILABLE"
			} else {
				rc.Availability = "NO_LONGER_AVAILABLE"
			}
		}
		if ov.RelativeDiscount != nil || ov.AbsoluteDiscount != nil || ov.NoOverride {
			rc.RelativeDiscount = nil
			rc.AbsoluteDiscount = nil
			rc.NoOverride = nil
			switch {
			case ov.RelativeDiscount != nil:
				v := *ov.RelativeDiscount
				rc.RelativeDiscount = &v
			case ov.AbsoluteDiscount != nil:
				m, err := parsePlayMoney(ov.AbsoluteDiscount.Currency, ov.AbsoluteDiscount.Amount)
				if err != nil {
					return playOneTimeOffer{}, "", err
				}
				rc.AbsoluteDiscount = &m
			case ov.NoOverride:
				rc.NoOverride = &playEmptyObj{}
			}
		}
		byRegion[region] = rc
	}
	regConfigs := make([]playOneTimeOfferRegionalConfig, 0, len(byRegion))
	for _, region := range sortedMapKeys(byRegion) {
		regConfigs = append(regConfigs, byRegion[region])
	}

	offer := playOneTimeOffer{
		PackageName:                           pkg,
		ProductID:                             productID,
		PurchaseOptionID:                      poID,
		OfferID:                               spec.ID,
		RegionalPricingAndAvailabilityConfigs: regConfigs,
		OfferTags:                             toPlayOfferTags(spec.OfferTags),
	}

	offerType := strings.ToLower(strings.TrimSpace(spec.Type))
	if offerType == "" {
		offerType = "discounted"
	}
	switch offerType {
	case "discounted":
		d := &playOneTimeDiscountedOffer{
			StartTime: spec.StartTime,
			EndTime:   spec.EndTime,
		}
		if spec.RedemptionLimit != nil {
			d.RedemptionLimit = strconv.Itoa(*spec.RedemptionLimit)
		}
		offer.DiscountedOffer = d
	case "pre_order":
		behavior, _ := normalizePreOrderPriceChangeBehavior(spec.PriceChangeBehavior)
		offer.PreOrderOffer = &playOneTimePreOrderOffer{
			StartTime:           spec.StartTime,
			EndTime:             spec.EndTime,
			ReleaseTime:         spec.ReleaseTime,
			PriceChangeBehavior: behavior,
		}
	case "game_reward":
		g := &playOneTimeGameRewardOffer{}
		if spec.RedemptionLimit != nil {
			g.RedemptionLimit = strconv.Itoa(*spec.RedemptionLimit)
		}
		offer.GameRewardOffer = g
	}
	return offer, rv, nil
}

func buildPlayBasePlan(ctx context.Context, converter *playPriceConverter, spec playBasePlanSpec) (playBasePlan, *playConvertRegionPricesResponse, error) {
	byRegion := make(map[string]playRegionalBasePlan)
	var conv *playConvertRegionPricesResponse
	if spec.Price != nil {
		baseMoney, err := parsePlayMoney(spec.Price.Currency, spec.Price.Amount)
		if err != nil {
			return playBasePlan{}, nil, err
		}
		conv, err = converter.convert(ctx, baseMoney)
		if err != nil {
			return playBasePlan{}, nil, err
		}
		for region, crp := range conv.ConvertedRegionPrices {
			code := region
			if crp.RegionCode != "" {
				code = crp.RegionCode
			}
			byRegion[code] = playRegionalBasePlan{
				RegionCode:                code,
				Price:                     normalizePlayMoney(crp.Price),
				NewSubscriberAvailability: true,
			}
		}
	}
	for _, region := range sortedMapKeys(spec.RegionalPrices) {
		ov := spec.RegionalPrices[region]
		entry, had := byRegion[region]
		entry.RegionCode = region
		if !had {
			entry.NewSubscriberAvailability = true
		}
		if ov.Currency != "" || ov.Amount != "" {
			p, err := parsePlayMoney(ov.Currency, ov.Amount)
			if err != nil {
				return playBasePlan{}, nil, err
			}
			entry.Price = p
		}
		if ov.Available != nil {
			entry.NewSubscriberAvailability = *ov.Available
		}
		byRegion[region] = entry
	}
	regConfigs := make([]playRegionalBasePlan, 0, len(byRegion))
	for _, region := range sortedMapKeys(byRegion) {
		regConfigs = append(regConfigs, byRegion[region])
	}

	var otherRegions *playOtherRegionsBasePlan
	if conv != nil && conv.ConvertedOtherRegionsPrice != nil {
		otherRegions = &playOtherRegionsBasePlan{
			NewSubscriberAvailability: true,
		}
		if conv.ConvertedOtherRegionsPrice.USDPrice != nil {
			m := normalizePlayMoney(*conv.ConvertedOtherRegionsPrice.USDPrice)
			otherRegions.USDPrice = &m
		}
		if conv.ConvertedOtherRegionsPrice.EURPrice != nil {
			m := normalizePlayMoney(*conv.ConvertedOtherRegionsPrice.EURPrice)
			otherRegions.EURPrice = &m
		}
	}
	if spec.OtherRegions != nil {
		if otherRegions == nil {
			otherRegions = &playOtherRegionsBasePlan{NewSubscriberAvailability: true}
		}
		if spec.OtherRegions.USD != "" {
			m, err := parsePlayMoney("USD", spec.OtherRegions.USD)
			if err != nil {
				return playBasePlan{}, nil, err
			}
			otherRegions.USDPrice = &m
		}
		if spec.OtherRegions.EUR != "" {
			m, err := parsePlayMoney("EUR", spec.OtherRegions.EUR)
			if err != nil {
				return playBasePlan{}, nil, err
			}
			otherRegions.EURPrice = &m
		}
		if spec.OtherRegions.Available != nil {
			otherRegions.NewSubscriberAvailability = *spec.OtherRegions.Available
		}
	}

	bp := playBasePlan{
		BasePlanID:         spec.ID,
		RegionalConfigs:    regConfigs,
		OtherRegionsConfig: otherRegions,
		OfferTags:          toPlayOfferTags(spec.OfferTags),
	}

	bpType := strings.ToLower(strings.TrimSpace(spec.Type))
	if bpType == "" {
		bpType = "auto_renewing"
	}
	switch bpType {
	case "auto_renewing":
		auto := &playAutoRenewingBasePlan{
			BillingPeriodDuration:               spec.BillingPeriod,
			GracePeriodDuration:                 spec.GracePeriod,
			AccountHoldDuration:                 spec.AccountHoldPeriod,
			LegacyCompatible:                    spec.LegacyCompatible,
			LegacyCompatibleSubscriptionOfferID: spec.LegacyCompatibleOfferID,
		}
		if spec.ProrationMode != "" {
			auto.ProrationMode, _ = normalizePlayProrationMode(spec.ProrationMode)
		}
		if spec.ResubscribeState != "" {
			auto.ResubscribeState, _ = normalizePlayResubscribeState(spec.ResubscribeState)
		}
		bp.AutoRenewingBasePlanType = auto
	case "prepaid":
		pre := &playPrepaidBasePlan{
			BillingPeriodDuration: spec.BillingPeriod,
		}
		if spec.TimeExtension != "" {
			pre.TimeExtension, _ = normalizePlayTimeExtension(spec.TimeExtension)
		}
		bp.PrepaidBasePlanType = pre
	case "installments":
		inst := &playInstallmentsBasePlan{
			BillingPeriodDuration:  spec.BillingPeriod,
			CommittedPaymentsCount: spec.CommittedPaymentsCount,
			GracePeriodDuration:    spec.GracePeriod,
			AccountHoldDuration:    spec.AccountHoldPeriod,
		}
		if spec.RenewalType != "" {
			inst.RenewalType, _ = normalizePlayInstallmentsRenewalType(spec.RenewalType)
		}
		if spec.ProrationMode != "" {
			inst.ProrationMode, _ = normalizePlayProrationMode(spec.ProrationMode)
		}
		if spec.ResubscribeState != "" {
			inst.ResubscribeState, _ = normalizePlayResubscribeState(spec.ResubscribeState)
		}
		bp.InstallmentsBasePlanType = inst
	}
	return bp, conv, nil
}

func buildSubscriptionOffer(ctx context.Context, converter *playPriceConverter, pkg, productID, basePlanID string, planRegions []string, planOtherAvail bool, defaultRV string, spec playSubscriptionOfferSpec) (playSubscriptionOffer, string, error) {
	rv := defaultRV

	// Build offer regional availability from the base plan's available regions plus overrides.
	availByRegion := make(map[string]bool, len(planRegions))
	for _, r := range planRegions {
		availByRegion[r] = true
	}
	maps.Copy(availByRegion, spec.RegionalAvailability)
	offerRegionList := sortedMapKeys(availByRegion)
	offerRegConfigs := make([]playSubOfferRegionalConfig, 0, len(offerRegionList))
	activeRegions := make([]string, 0, len(offerRegionList))
	for _, r := range offerRegionList {
		offerRegConfigs = append(offerRegConfigs, playSubOfferRegionalConfig{
			RegionCode:                r,
			NewSubscriberAvailability: availByRegion[r],
		})
		if availByRegion[r] {
			activeRegions = append(activeRegions, r)
		}
	}

	otherAvail := planOtherAvail
	if spec.OtherRegionsAvailable != nil {
		otherAvail = *spec.OtherRegionsAvailable
	}

	phases := make([]playSubOfferPhaseWire, 0, len(spec.Phases))
	for _, pSpec := range spec.Phases {
		phase, conv, err := buildSubscriptionOfferPhase(ctx, converter, activeRegions, otherAvail, pSpec)
		if err != nil {
			return playSubscriptionOffer{}, "", err
		}
		rv = effectiveRegionsVersion(rv, conv)
		phases = append(phases, phase)
	}

	var targeting *playSubOfferTargetingWire
	if spec.Eligibility != nil {
		if spec.Eligibility.Acquisition != "" {
			scope, err := parsePlayTargetingScope(spec.Eligibility.Acquisition, true)
			if err != nil {
				return playSubscriptionOffer{}, "", err
			}
			targeting = &playSubOfferTargetingWire{
				AcquisitionRule: &playAcquisitionRuleWire{Scope: scope},
			}
		} else if spec.Eligibility.Upgrade != nil {
			scope, err := parsePlayTargetingScope(spec.Eligibility.Upgrade.Scope, false)
			if err != nil {
				return playSubscriptionOffer{}, "", err
			}
			targeting = &playSubOfferTargetingWire{
				UpgradeRule: &playUpgradeRuleWire{
					OncePerUser:           spec.Eligibility.Upgrade.OncePerUser,
					Scope:                 scope,
					BillingPeriodDuration: spec.Eligibility.Upgrade.BillingPeriod,
				},
			}
		}
	}

	var otherRegionsCfg *playSubOfferOtherRegions
	if otherAvail || spec.OtherRegionsAvailable != nil {
		otherRegionsCfg = &playSubOfferOtherRegions{
			OtherRegionsNewSubscriberAvailability: otherAvail,
		}
	}
	offer := playSubscriptionOffer{
		PackageName:        pkg,
		ProductID:          productID,
		BasePlanID:         basePlanID,
		OfferID:            spec.ID,
		OfferTags:          toPlayOfferTags(spec.OfferTags),
		Phases:             phases,
		Targeting:          targeting,
		RegionalConfigs:    offerRegConfigs,
		OtherRegionsConfig: otherRegionsCfg,
		StartTime:          spec.StartTime,
		EndTime:            spec.EndTime,
	}
	return offer, rv, nil
}

func buildSubscriptionOfferPhase(ctx context.Context, converter *playPriceConverter, activeRegions []string, otherAvail bool, spec playSubscriptionOfferPhase) (playSubOfferPhaseWire, *playConvertRegionPricesResponse, error) {
	recurrence := spec.RecurrenceCount
	if spec.Free && recurrence == 0 {
		recurrence = 1
	}
	var conv *playConvertRegionPricesResponse
	var err error
	if spec.Price != nil {
		m, err := parsePlayMoney(spec.Price.Currency, spec.Price.Amount)
		if err != nil {
			return playSubOfferPhaseWire{}, nil, err
		}
		conv, err = converter.convert(ctx, m)
		if err != nil {
			return playSubOfferPhaseWire{}, nil, err
		}
	} else if spec.AbsoluteDiscount != nil {
		m, err := parsePlayMoney(spec.AbsoluteDiscount.Currency, spec.AbsoluteDiscount.Amount)
		if err != nil {
			return playSubOfferPhaseWire{}, nil, err
		}
		conv, err = converter.convert(ctx, m)
		if err != nil {
			return playSubOfferPhaseWire{}, nil, err
		}
	}

	byRegion := make(map[string]playSubOfferPhaseRegional, len(activeRegions))
	for _, r := range activeRegions {
		switch {
		case spec.Free:
			byRegion[r] = playSubOfferPhaseRegional{
				RegionCode: r,
				Free:       &playEmptyObj{},
			}
		case spec.RelativeDiscount != nil:
			v := *spec.RelativeDiscount
			byRegion[r] = playSubOfferPhaseRegional{
				RegionCode:       r,
				RelativeDiscount: &v,
			}
		case spec.Price != nil && conv != nil:
			if crp, ok := conv.ConvertedRegionPrices[r]; ok {
				m := normalizePlayMoney(crp.Price)
				byRegion[r] = playSubOfferPhaseRegional{
					RegionCode: r,
					Price:      &m,
				}
			}
		case spec.AbsoluteDiscount != nil && conv != nil:
			if crp, ok := conv.ConvertedRegionPrices[r]; ok {
				m := normalizePlayMoney(crp.Price)
				byRegion[r] = playSubOfferPhaseRegional{
					RegionCode:       r,
					AbsoluteDiscount: &m,
				}
			}
		}
	}
	for _, r := range sortedMapKeys(spec.RegionalPrices) {
		ov := spec.RegionalPrices[r]
		rc := playSubOfferPhaseRegional{RegionCode: r}
		switch {
		case ov.Free:
			rc.Free = &playEmptyObj{}
		case ov.RelativeDiscount != nil:
			v := *ov.RelativeDiscount
			rc.RelativeDiscount = &v
		case ov.Price != nil:
			m, err := parsePlayMoney(ov.Price.Currency, ov.Price.Amount)
			if err != nil {
				return playSubOfferPhaseWire{}, nil, err
			}
			rc.Price = &m
		case ov.AbsoluteDiscount != nil:
			m, err := parsePlayMoney(ov.AbsoluteDiscount.Currency, ov.AbsoluteDiscount.Amount)
			if err != nil {
				return playSubOfferPhaseWire{}, nil, err
			}
			rc.AbsoluteDiscount = &m
		}
		byRegion[r] = rc
	}
	regConfigs := make([]playSubOfferPhaseRegional, 0, len(byRegion))
	for _, r := range sortedMapKeys(byRegion) {
		regConfigs = append(regConfigs, byRegion[r])
	}

	var otherCfg *playSubOfferPhaseOtherRegions
	if otherAvail || spec.OtherRegions != nil {
		switch {
		case spec.OtherRegions != nil:
			otherCfg = &playSubOfferPhaseOtherRegions{}
			switch {
			case spec.OtherRegions.Free:
				otherCfg.Free = &playEmptyObj{}
			case spec.OtherRegions.RelativeDiscount != nil:
				v := *spec.OtherRegions.RelativeDiscount
				otherCfg.RelativeDiscount = &v
			default:
				prices := &playConvertedOtherRegionsPrice{}
				if spec.OtherRegions.USD != "" {
					m, err := parsePlayMoney("USD", spec.OtherRegions.USD)
					if err != nil {
						return playSubOfferPhaseWire{}, nil, err
					}
					prices.USDPrice = &m
				}
				if spec.OtherRegions.EUR != "" {
					m, err := parsePlayMoney("EUR", spec.OtherRegions.EUR)
					if err != nil {
						return playSubOfferPhaseWire{}, nil, err
					}
					prices.EURPrice = &m
				}
				if spec.AbsoluteDiscount != nil {
					otherCfg.AbsoluteDiscounts = prices
				} else {
					otherCfg.OtherRegionsPrices = prices
				}
			}
		case spec.Free:
			otherCfg = &playSubOfferPhaseOtherRegions{Free: &playEmptyObj{}}
		case spec.RelativeDiscount != nil:
			v := *spec.RelativeDiscount
			otherCfg = &playSubOfferPhaseOtherRegions{RelativeDiscount: &v}
		case spec.Price != nil && conv != nil && conv.ConvertedOtherRegionsPrice != nil:
			otherCfg = &playSubOfferPhaseOtherRegions{
				OtherRegionsPrices: cloneOtherRegionsPrice(conv.ConvertedOtherRegionsPrice),
			}
		case spec.AbsoluteDiscount != nil && conv != nil && conv.ConvertedOtherRegionsPrice != nil:
			otherCfg = &playSubOfferPhaseOtherRegions{
				AbsoluteDiscounts: cloneOtherRegionsPrice(conv.ConvertedOtherRegionsPrice),
			}
		}
	}

	return playSubOfferPhaseWire{
		RecurrenceCount:    recurrence,
		Duration:           spec.Duration,
		RegionalConfigs:    regConfigs,
		OtherRegionsConfig: otherCfg,
	}, conv, err
}

func cloneOtherRegionsPrice(p *playConvertedOtherRegionsPrice) *playConvertedOtherRegionsPrice {
	if p == nil {
		return nil
	}
	out := &playConvertedOtherRegionsPrice{}
	if p.USDPrice != nil {
		m := normalizePlayMoney(*p.USDPrice)
		out.USDPrice = &m
	}
	if p.EURPrice != nil {
		m := normalizePlayMoney(*p.EURPrice)
		out.EURPrice = &m
	}
	return out
}

func toPlayOfferTags(tags []string) []playOfferTag {
	if len(tags) == 0 {
		return nil
	}
	out := make([]playOfferTag, len(tags))
	for i, t := range tags {
		out[i] = playOfferTag{Tag: t}
	}
	slices.SortFunc(out, func(a, b playOfferTag) int {
		return strings.Compare(a.Tag, b.Tag)
	})
	return out
}

func toPlayRestrictedCountries(codes []string) *playRestrictedCountries {
	if len(codes) == 0 {
		return nil
	}
	cp := slices.Clone(codes)
	slices.Sort(cp)
	return &playRestrictedCountries{CountryCodes: cp}
}

func toPlayTaxCompliance(spec *playTaxComplianceSpec) *playTaxComplianceSettings {
	if spec == nil {
		return nil
	}
	out := &playTaxComplianceSettings{
		WithdrawalRightType:     spec.WithdrawalRightType,
		IsTokenizedDigitalAsset: spec.IsTokenizedDigitalAsset,
	}
	for _, rc := range spec.RegionalTaxConfigurations {
		out.RegionalTaxConfigurations = append(out.RegionalTaxConfigurations, playRegionalTaxConfig{
			RegionCode:                         rc.RegionCode,
			StreamingTaxType:                   rc.StreamingTaxType,
			TaxTier:                            rc.TaxTier,
			EligibleForStreamingServiceTaxRate: rc.EligibleForStreamingServiceTaxRate,
		})
	}
	slices.SortFunc(out.RegionalTaxConfigurations, func(a, b playRegionalTaxConfig) int {
		return strings.Compare(a.RegionCode, b.RegionCode)
	})
	return out
}

// Normalization, merge and equality helpers for idempotent sync.

func mergeAndDiffOneTimeProduct(desired, remote playOneTimeProduct) (playOneTimeProduct, bool) {
	declaredIDs := make(map[string]bool, len(desired.PurchaseOptions))
	for _, po := range desired.PurchaseOptions {
		declaredIDs[po.PurchaseOptionID] = true
	}
	merged := desired
	// Preserve any undeclared remote purchase options so patching does not attempt to delete them.
	for _, rpo := range remote.PurchaseOptions {
		if !declaredIDs[rpo.PurchaseOptionID] {
			cp := rpo
			cp.State = ""
			merged.PurchaseOptions = append(merged.PurchaseOptions, cp)
		}
	}
	changed := !oneTimeProductEqual(merged, remote)
	return merged, changed
}

func oneTimeProductEqual(a, b playOneTimeProduct) bool {
	na := normalizeOneTimeProductForCompare(a)
	nb := normalizeOneTimeProductForCompare(b)
	ja, _ := json.Marshal(na)
	jb, _ := json.Marshal(nb)
	return string(ja) == string(jb)
}

func normalizeOneTimeProductForCompare(p playOneTimeProduct) playOneTimeProduct {
	out := playOneTimeProduct{
		Listings:                   slices.Clone(p.Listings),
		PurchaseOptions:            make([]playOneTimePurchaseOption, len(p.PurchaseOptions)),
		OfferTags:                  slices.Clone(p.OfferTags),
		TaxAndComplianceSettings:   normalizeTaxForCompare(p.TaxAndComplianceSettings),
		RestrictedPaymentCountries: normalizeRestrictedForCompare(p.RestrictedPaymentCountries),
	}
	slices.SortFunc(out.Listings, func(x, y playOneTimeProductListing) int {
		return strings.Compare(x.LanguageCode, y.LanguageCode)
	})
	slices.SortFunc(out.OfferTags, func(x, y playOfferTag) int {
		return strings.Compare(x.Tag, y.Tag)
	})
	for i, po := range p.PurchaseOptions {
		cp := playOneTimePurchaseOption{
			PurchaseOptionID: po.PurchaseOptionID,
			BuyOption:        po.BuyOption,
			RentOption:       po.RentOption,
			OfferTags:        slices.Clone(po.OfferTags),
		}
		slices.SortFunc(cp.OfferTags, func(x, y playOfferTag) int {
			return strings.Compare(x.Tag, y.Tag)
		})
		for _, rc := range po.RegionalPricingAndAvailabilityConfigs {
			nrc := playOneTimePurchaseOptionRegionalConfig{
				RegionCode:   rc.RegionCode,
				Availability: rc.Availability,
			}
			if rc.Price != nil {
				m := normalizePlayMoney(*rc.Price)
				nrc.Price = &m
			}
			cp.RegionalPricingAndAvailabilityConfigs = append(cp.RegionalPricingAndAvailabilityConfigs, nrc)
		}
		slices.SortFunc(cp.RegionalPricingAndAvailabilityConfigs, func(x, y playOneTimePurchaseOptionRegionalConfig) int {
			return strings.Compare(x.RegionCode, y.RegionCode)
		})
		out.PurchaseOptions[i] = cp
	}
	slices.SortFunc(out.PurchaseOptions, func(x, y playOneTimePurchaseOption) int {
		return strings.Compare(x.PurchaseOptionID, y.PurchaseOptionID)
	})
	return out
}

func oneTimeOfferEqual(a, b playOneTimeOffer) bool {
	na := normalizeOneTimeOfferForCompare(a)
	nb := normalizeOneTimeOfferForCompare(b)
	ja, _ := json.Marshal(na)
	jb, _ := json.Marshal(nb)
	return string(ja) == string(jb)
}

func normalizeOneTimeOfferForCompare(o playOneTimeOffer) playOneTimeOffer {
	out := playOneTimeOffer{
		OfferID:         o.OfferID,
		OfferTags:       slices.Clone(o.OfferTags),
		PreOrderOffer:   o.PreOrderOffer,
		DiscountedOffer: o.DiscountedOffer,
		GameRewardOffer: o.GameRewardOffer,
	}
	slices.SortFunc(out.OfferTags, func(x, y playOfferTag) int {
		return strings.Compare(x.Tag, y.Tag)
	})
	for _, rc := range o.RegionalPricingAndAvailabilityConfigs {
		nrc := playOneTimeOfferRegionalConfig{
			RegionCode:       rc.RegionCode,
			Availability:     rc.Availability,
			RelativeDiscount: rc.RelativeDiscount,
			NoOverride:       rc.NoOverride,
		}
		if rc.AbsoluteDiscount != nil {
			m := normalizePlayMoney(*rc.AbsoluteDiscount)
			nrc.AbsoluteDiscount = &m
		}
		out.RegionalPricingAndAvailabilityConfigs = append(out.RegionalPricingAndAvailabilityConfigs, nrc)
	}
	slices.SortFunc(out.RegionalPricingAndAvailabilityConfigs, func(x, y playOneTimeOfferRegionalConfig) int {
		return strings.Compare(x.RegionCode, y.RegionCode)
	})
	return out
}

func mergeAndDiffSubscription(desired, remote playSubscription) (playSubscription, bool) {
	declaredIDs := make(map[string]bool, len(desired.BasePlans))
	for _, bp := range desired.BasePlans {
		declaredIDs[bp.BasePlanID] = true
	}
	merged := desired
	for _, rbp := range remote.BasePlans {
		if !declaredIDs[rbp.BasePlanID] {
			cp := rbp
			cp.State = ""
			merged.BasePlans = append(merged.BasePlans, cp)
		}
	}
	changed := !subscriptionEqual(merged, remote)
	return merged, changed
}

func subscriptionEqual(a, b playSubscription) bool {
	na := normalizeSubscriptionForCompare(a)
	nb := normalizeSubscriptionForCompare(b)
	ja, _ := json.Marshal(na)
	jb, _ := json.Marshal(nb)
	return string(ja) == string(jb)
}

func normalizeSubscriptionForCompare(s playSubscription) playSubscription {
	out := playSubscription{
		Listings:                   slices.Clone(s.Listings),
		BasePlans:                  make([]playBasePlan, len(s.BasePlans)),
		TaxAndComplianceSettings:   normalizeTaxForCompare(s.TaxAndComplianceSettings),
		RestrictedPaymentCountries: normalizeRestrictedForCompare(s.RestrictedPaymentCountries),
	}
	slices.SortFunc(out.Listings, func(x, y playSubscriptionListing) int {
		return strings.Compare(x.LanguageCode, y.LanguageCode)
	})
	for i, bp := range s.BasePlans {
		cp := playBasePlan{
			BasePlanID:               bp.BasePlanID,
			AutoRenewingBasePlanType: bp.AutoRenewingBasePlanType,
			PrepaidBasePlanType:      bp.PrepaidBasePlanType,
			InstallmentsBasePlanType: bp.InstallmentsBasePlanType,
			OfferTags:                slices.Clone(bp.OfferTags),
		}
		slices.SortFunc(cp.OfferTags, func(x, y playOfferTag) int {
			return strings.Compare(x.Tag, y.Tag)
		})
		for _, rc := range bp.RegionalConfigs {
			cp.RegionalConfigs = append(cp.RegionalConfigs, playRegionalBasePlan{
				RegionCode:                rc.RegionCode,
				Price:                     normalizePlayMoney(rc.Price),
				NewSubscriberAvailability: rc.NewSubscriberAvailability,
			})
		}
		slices.SortFunc(cp.RegionalConfigs, func(x, y playRegionalBasePlan) int {
			return strings.Compare(x.RegionCode, y.RegionCode)
		})
		if bp.OtherRegionsConfig != nil {
			oc := &playOtherRegionsBasePlan{
				NewSubscriberAvailability: bp.OtherRegionsConfig.NewSubscriberAvailability,
			}
			if bp.OtherRegionsConfig.USDPrice != nil {
				m := normalizePlayMoney(*bp.OtherRegionsConfig.USDPrice)
				oc.USDPrice = &m
			}
			if bp.OtherRegionsConfig.EURPrice != nil {
				m := normalizePlayMoney(*bp.OtherRegionsConfig.EURPrice)
				oc.EURPrice = &m
			}
			cp.OtherRegionsConfig = oc
		}
		out.BasePlans[i] = cp
	}
	slices.SortFunc(out.BasePlans, func(x, y playBasePlan) int {
		return strings.Compare(x.BasePlanID, y.BasePlanID)
	})
	return out
}

func subscriptionOfferEqual(a, b playSubscriptionOffer) bool {
	na := normalizeSubscriptionOfferForCompare(a)
	nb := normalizeSubscriptionOfferForCompare(b)
	ja, _ := json.Marshal(na)
	jb, _ := json.Marshal(nb)
	return string(ja) == string(jb)
}

func normalizeSubscriptionOfferForCompare(o playSubscriptionOffer) playSubscriptionOffer {
	var normOther *playSubOfferOtherRegions
	if o.OtherRegionsConfig != nil && o.OtherRegionsConfig.OtherRegionsNewSubscriberAvailability {
		normOther = &playSubOfferOtherRegions{OtherRegionsNewSubscriberAvailability: true}
	}
	out := playSubscriptionOffer{
		OfferID:            o.OfferID,
		OfferTags:          slices.Clone(o.OfferTags),
		Phases:             make([]playSubOfferPhaseWire, len(o.Phases)),
		Targeting:          o.Targeting,
		RegionalConfigs:    slices.Clone(o.RegionalConfigs),
		OtherRegionsConfig: normOther,
		StartTime:          o.StartTime,
		EndTime:            o.EndTime,
	}
	slices.SortFunc(out.OfferTags, func(x, y playOfferTag) int {
		return strings.Compare(x.Tag, y.Tag)
	})
	slices.SortFunc(out.RegionalConfigs, func(x, y playSubOfferRegionalConfig) int {
		return strings.Compare(x.RegionCode, y.RegionCode)
	})
	for i, ph := range o.Phases {
		cp := playSubOfferPhaseWire{
			RecurrenceCount: ph.RecurrenceCount,
			Duration:        ph.Duration,
		}
		for _, rc := range ph.RegionalConfigs {
			nrc := playSubOfferPhaseRegional{
				RegionCode:       rc.RegionCode,
				RelativeDiscount: rc.RelativeDiscount,
				Free:             rc.Free,
			}
			if rc.Price != nil {
				m := normalizePlayMoney(*rc.Price)
				nrc.Price = &m
			}
			if rc.AbsoluteDiscount != nil {
				m := normalizePlayMoney(*rc.AbsoluteDiscount)
				nrc.AbsoluteDiscount = &m
			}
			cp.RegionalConfigs = append(cp.RegionalConfigs, nrc)
		}
		slices.SortFunc(cp.RegionalConfigs, func(x, y playSubOfferPhaseRegional) int {
			return strings.Compare(x.RegionCode, y.RegionCode)
		})
		if ph.OtherRegionsConfig != nil {
			cp.OtherRegionsConfig = &playSubOfferPhaseOtherRegions{
				OtherRegionsPrices: cloneOtherRegionsPrice(ph.OtherRegionsConfig.OtherRegionsPrices),
				RelativeDiscount:   ph.OtherRegionsConfig.RelativeDiscount,
				AbsoluteDiscounts:  cloneOtherRegionsPrice(ph.OtherRegionsConfig.AbsoluteDiscounts),
				Free:               ph.OtherRegionsConfig.Free,
			}
		}
		out.Phases[i] = cp
	}
	return out
}

func normalizeTaxForCompare(t *playTaxComplianceSettings) *playTaxComplianceSettings {
	if t == nil {
		return nil
	}
	out := &playTaxComplianceSettings{
		WithdrawalRightType:       t.WithdrawalRightType,
		IsTokenizedDigitalAsset:   t.IsTokenizedDigitalAsset,
		RegionalTaxConfigurations: slices.Clone(t.RegionalTaxConfigurations),
	}
	slices.SortFunc(out.RegionalTaxConfigurations, func(a, b playRegionalTaxConfig) int {
		return strings.Compare(a.RegionCode, b.RegionCode)
	})
	return out
}

func normalizeRestrictedForCompare(r *playRestrictedCountries) *playRestrictedCountries {
	if r == nil || len(r.CountryCodes) == 0 {
		return nil
	}
	cp := slices.Clone(r.CountryCodes)
	slices.Sort(cp)
	return &playRestrictedCountries{CountryCodes: cp}
}

func deriveOneTimeProductUpdateMask(desired, remote playOneTimeProduct) string {
	fields := []string{"listings", "purchaseOptions"}
	if len(desired.OfferTags) > 0 || len(remote.OfferTags) > 0 {
		fields = append(fields, "offerTags")
	}
	if desired.TaxAndComplianceSettings != nil || remote.TaxAndComplianceSettings != nil {
		fields = append(fields, "taxAndComplianceSettings")
	}
	if desired.RestrictedPaymentCountries != nil || remote.RestrictedPaymentCountries != nil {
		fields = append(fields, "restrictedPaymentCountries")
	}
	return strings.Join(fields, ",")
}

func deriveOneTimeOfferUpdateMask(desired playOneTimeOffer, remote *playOneTimeOffer) string {
	fields := []string{"regionalPricingAndAvailabilityConfigs"}
	if len(desired.OfferTags) > 0 || (remote != nil && len(remote.OfferTags) > 0) {
		fields = append(fields, "offerTags")
	}
	if desired.PreOrderOffer != nil || (remote != nil && remote.PreOrderOffer != nil) {
		fields = append(fields, "preOrderOffer")
	}
	if desired.DiscountedOffer != nil || (remote != nil && remote.DiscountedOffer != nil) {
		fields = append(fields, "discountedOffer")
	}
	if desired.GameRewardOffer != nil || (remote != nil && remote.GameRewardOffer != nil) {
		fields = append(fields, "gameRewardOffer")
	}
	return strings.Join(fields, ",")
}

func deriveSubscriptionUpdateMask(desired, remote playSubscription) string {
	fields := []string{"listings", "basePlans"}
	if desired.TaxAndComplianceSettings != nil || remote.TaxAndComplianceSettings != nil {
		fields = append(fields, "taxAndComplianceSettings")
	}
	if desired.RestrictedPaymentCountries != nil || remote.RestrictedPaymentCountries != nil {
		fields = append(fields, "restrictedPaymentCountries")
	}
	return strings.Join(fields, ",")
}

func deriveSubscriptionOfferUpdateMask(desired, remote playSubscriptionOffer) string {
	fields := []string{"phases", "regionalConfigs"}
	if len(desired.OfferTags) > 0 || len(remote.OfferTags) > 0 {
		fields = append(fields, "offerTags")
	}
	if desired.Targeting != nil || remote.Targeting != nil {
		fields = append(fields, "targeting")
	}
	if desired.OtherRegionsConfig != nil || remote.OtherRegionsConfig != nil {
		fields = append(fields, "otherRegionsConfig")
	}
	if desired.StartTime != "" || remote.StartTime != "" {
		fields = append(fields, "startTime")
	}
	if desired.EndTime != "" || remote.EndTime != "" {
		fields = append(fields, "endTime")
	}
	return strings.Join(fields, ",")
}

// Google Play Android Publisher v3 monetization client methods.

func playAppMonetizationBase(pkg string) string {
	return "/androidpublisher/v3/applications/" + url.PathEscape(pkg)
}

func isPlayNotFound(err error) bool {
	if playErr, ok := errors.AsType[*googlePlayError](err); ok && playErr.StatusCode == http.StatusNotFound {
		return true
	}
	return false
}

func (c *googlePlayClient) convertRegionPrices(ctx context.Context, pkg string, price playMoney) (*playConvertRegionPricesResponse, error) {
	path := playAppMonetizationBase(pkg) + "/pricing:convertRegionPrices"
	var resp playConvertRegionPricesResponse
	if err := c.doJSON(ctx, http.MethodPost, path, playConvertRegionPricesRequest{Price: price}, &resp); err != nil {
		return nil, fmt.Errorf("convert regional prices (%s): %w", moneyKey(price), err)
	}
	return &resp, nil
}

func (c *googlePlayClient) getOneTimeProduct(ctx context.Context, pkg, productID string) (*playOneTimeProduct, bool, error) {
	path := playAppMonetizationBase(pkg) + "/oneTimeProducts/" + url.PathEscape(productID)
	var out playOneTimeProduct
	err := c.doJSON(ctx, http.MethodGet, path, nil, &out)
	if isPlayNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read one-time product %q: %w", productID, err)
	}
	return &out, true, nil
}

func (c *googlePlayClient) createOneTimeProduct(ctx context.Context, pkg string, product playOneTimeProduct, regionsVersion string) (*playOneTimeProduct, error) {
	// Android Publisher discovery rev 20260826: PATCH onetimeproducts is lowercase and creates with allowMissing=true.
	params := url.Values{
		"allowMissing":           {"true"},
		"regionsVersion.version": {regionsVersion},
		"updateMask":             {deriveOneTimeProductUpdateMask(product, playOneTimeProduct{})},
	}
	path := playAppMonetizationBase(pkg) + "/onetimeproducts/" + url.PathEscape(product.ProductID) + "?" + params.Encode()
	var out playOneTimeProduct
	if err := c.doJSON(ctx, http.MethodPatch, path, product, &out); err != nil {
		return nil, fmt.Errorf("create one-time product %q: %w", product.ProductID, err)
	}
	return &out, nil
}

func (c *googlePlayClient) updateOneTimeProduct(ctx context.Context, pkg, productID string, product playOneTimeProduct, updateMask, regionsVersion string) (*playOneTimeProduct, error) {
	params := url.Values{
		"regionsVersion.version": {regionsVersion},
	}
	if updateMask != "" {
		params.Set("updateMask", updateMask)
	}
	path := playAppMonetizationBase(pkg) + "/onetimeproducts/" + url.PathEscape(productID) + "?" + params.Encode()
	var out playOneTimeProduct
	if err := c.doJSON(ctx, http.MethodPatch, path, product, &out); err != nil {
		return nil, fmt.Errorf("update one-time product %q: %w", productID, err)
	}
	return &out, nil
}

func (c *googlePlayClient) batchUpdatePurchaseOptionStates(ctx context.Context, pkg, productID string, requests []playPurchaseOptionStateRequest) error {
	path := playAppMonetizationBase(pkg) + "/oneTimeProducts/" + url.PathEscape(productID) + "/purchaseOptions:batchUpdateStates"
	body := struct {
		Requests []playPurchaseOptionStateRequest `json:"requests"`
	}{Requests: requests}
	if err := c.doJSON(ctx, http.MethodPost, path, body, nil); err != nil {
		return fmt.Errorf("update purchase option states for %q: %w", productID, err)
	}
	return nil
}

func (c *googlePlayClient) listOneTimeOffers(ctx context.Context, pkg, productID, purchaseOptionID string) ([]playOneTimeOffer, error) {
	basePath := fmt.Sprintf("%s/oneTimeProducts/%s/purchaseOptions/%s/offers",
		playAppMonetizationBase(pkg), url.PathEscape(productID), url.PathEscape(purchaseOptionID))
	var all []playOneTimeOffer
	pageToken := ""
	seenTokens := map[string]bool{}
	for {
		path := basePath
		if pageToken != "" {
			path += "?" + url.Values{"pageToken": {pageToken}}.Encode()
		}
		var resp playOneTimeOffersListResponse
		err := c.doJSON(ctx, http.MethodGet, path, nil, &resp)
		if isPlayNotFound(err) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("list one-time offers for %q/%q: %w", productID, purchaseOptionID, err)
		}
		if len(resp.OneTimeProductOffers) > 0 {
			all = append(all, resp.OneTimeProductOffers...)
		} else {
			all = append(all, resp.OneTimeOffers...)
		}
		if resp.NextPageToken == "" {
			break
		}
		if seenTokens[resp.NextPageToken] {
			return nil, fmt.Errorf("list one-time offers for %q/%q: repeated pagination token %q", productID, purchaseOptionID, resp.NextPageToken)
		}
		seenTokens[resp.NextPageToken] = true
		pageToken = resp.NextPageToken
	}
	return all, nil
}

func (c *googlePlayClient) upsertOneTimeOffer(ctx context.Context, pkg, productID, purchaseOptionID string, offer playOneTimeOffer, updateMask, regionsVersion string, allowMissing bool) (*playOneTimeOffer, error) {
	path := fmt.Sprintf("%s/oneTimeProducts/%s/purchaseOptions/%s/offers:batchUpdate",
		playAppMonetizationBase(pkg), url.PathEscape(productID), url.PathEscape(purchaseOptionID))
	body := struct {
		Requests []playOneTimeOfferBatchUpdateItem `json:"requests"`
	}{
		Requests: []playOneTimeOfferBatchUpdateItem{{
			OneTimeProductOffer: offer,
			UpdateMask:          updateMask,
			RegionsVersion:      playRegionVersion{Version: regionsVersion},
			AllowMissing:        allowMissing,
		}},
	}
	var resp struct {
		OneTimeProductOffers []playOneTimeOffer `json:"oneTimeProductOffers"`
	}
	if err := c.doJSON(ctx, http.MethodPost, path, body, &resp); err != nil {
		return nil, fmt.Errorf("upsert one-time offer %q/%q/%q: %w", productID, purchaseOptionID, offer.OfferID, err)
	}
	if len(resp.OneTimeProductOffers) > 0 {
		return &resp.OneTimeProductOffers[0], nil
	}
	return &offer, nil
}

func (c *googlePlayClient) activateOneTimeOffer(ctx context.Context, pkg, productID, purchaseOptionID, offerID string) error {
	path := fmt.Sprintf("%s/oneTimeProducts/%s/purchaseOptions/%s/offers/%s:activate",
		playAppMonetizationBase(pkg), url.PathEscape(productID), url.PathEscape(purchaseOptionID), url.PathEscape(offerID))
	if err := c.doJSON(ctx, http.MethodPost, path, struct{}{}, nil); err != nil {
		return fmt.Errorf("activate one-time offer %q/%q/%q: %w", productID, purchaseOptionID, offerID, err)
	}
	return nil
}

func (c *googlePlayClient) deactivateOneTimeOffer(ctx context.Context, pkg, productID, purchaseOptionID, offerID string) error {
	path := fmt.Sprintf("%s/oneTimeProducts/%s/purchaseOptions/%s/offers/%s:deactivate",
		playAppMonetizationBase(pkg), url.PathEscape(productID), url.PathEscape(purchaseOptionID), url.PathEscape(offerID))
	if err := c.doJSON(ctx, http.MethodPost, path, struct{}{}, nil); err != nil {
		return fmt.Errorf("deactivate one-time offer %q/%q/%q: %w", productID, purchaseOptionID, offerID, err)
	}
	return nil
}

func (c *googlePlayClient) getSubscription(ctx context.Context, pkg, productID string) (*playSubscription, bool, error) {
	path := playAppMonetizationBase(pkg) + "/subscriptions/" + url.PathEscape(productID)
	var out playSubscription
	err := c.doJSON(ctx, http.MethodGet, path, nil, &out)
	if isPlayNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read subscription %q: %w", productID, err)
	}
	return &out, true, nil
}

func (c *googlePlayClient) createSubscription(ctx context.Context, pkg string, sub playSubscription, regionsVersion string) (*playSubscription, error) {
	params := url.Values{
		"productId":              {sub.ProductID},
		"regionsVersion.version": {regionsVersion},
	}
	path := playAppMonetizationBase(pkg) + "/subscriptions?" + params.Encode()
	var out playSubscription
	if err := c.doJSON(ctx, http.MethodPost, path, sub, &out); err != nil {
		return nil, fmt.Errorf("create subscription %q: %w", sub.ProductID, err)
	}
	return &out, nil
}

func (c *googlePlayClient) updateSubscription(ctx context.Context, pkg, productID string, sub playSubscription, updateMask, regionsVersion string) (*playSubscription, error) {
	params := url.Values{
		"regionsVersion.version": {regionsVersion},
	}
	if updateMask != "" {
		params.Set("updateMask", updateMask)
	}
	path := playAppMonetizationBase(pkg) + "/subscriptions/" + url.PathEscape(productID) + "?" + params.Encode()
	var out playSubscription
	if err := c.doJSON(ctx, http.MethodPatch, path, sub, &out); err != nil {
		return nil, fmt.Errorf("update subscription %q: %w", productID, err)
	}
	return &out, nil
}

func (c *googlePlayClient) activateBasePlan(ctx context.Context, pkg, productID, basePlanID string) error {
	path := fmt.Sprintf("%s/subscriptions/%s/basePlans/%s:activate",
		playAppMonetizationBase(pkg), url.PathEscape(productID), url.PathEscape(basePlanID))
	if err := c.doJSON(ctx, http.MethodPost, path, struct{}{}, nil); err != nil {
		return fmt.Errorf("activate base plan %q/%q: %w", productID, basePlanID, err)
	}
	return nil
}

func (c *googlePlayClient) deactivateBasePlan(ctx context.Context, pkg, productID, basePlanID string) error {
	path := fmt.Sprintf("%s/subscriptions/%s/basePlans/%s:deactivate",
		playAppMonetizationBase(pkg), url.PathEscape(productID), url.PathEscape(basePlanID))
	if err := c.doJSON(ctx, http.MethodPost, path, struct{}{}, nil); err != nil {
		return fmt.Errorf("deactivate base plan %q/%q: %w", productID, basePlanID, err)
	}
	return nil
}

func (c *googlePlayClient) listSubscriptionOffers(ctx context.Context, pkg, productID, basePlanID string) ([]playSubscriptionOffer, error) {
	basePath := fmt.Sprintf("%s/subscriptions/%s/basePlans/%s/offers",
		playAppMonetizationBase(pkg), url.PathEscape(productID), url.PathEscape(basePlanID))
	var all []playSubscriptionOffer
	pageToken := ""
	seenTokens := map[string]bool{}
	for {
		path := basePath
		if pageToken != "" {
			path += "?" + url.Values{"pageToken": {pageToken}}.Encode()
		}
		var resp playSubOffersListResponse
		err := c.doJSON(ctx, http.MethodGet, path, nil, &resp)
		if isPlayNotFound(err) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("list subscription offers for %q/%q: %w", productID, basePlanID, err)
		}
		all = append(all, resp.SubscriptionOffers...)
		if resp.NextPageToken == "" {
			break
		}
		if seenTokens[resp.NextPageToken] {
			return nil, fmt.Errorf("list subscription offers for %q/%q: repeated pagination token %q", productID, basePlanID, resp.NextPageToken)
		}
		seenTokens[resp.NextPageToken] = true
		pageToken = resp.NextPageToken
	}
	return all, nil
}

func (c *googlePlayClient) createSubscriptionOffer(ctx context.Context, pkg, productID, basePlanID string, offer playSubscriptionOffer, regionsVersion string) (*playSubscriptionOffer, error) {
	params := url.Values{
		"offerId":                {offer.OfferID},
		"regionsVersion.version": {regionsVersion},
	}
	path := fmt.Sprintf("%s/subscriptions/%s/basePlans/%s/offers?%s",
		playAppMonetizationBase(pkg), url.PathEscape(productID), url.PathEscape(basePlanID), params.Encode())
	var out playSubscriptionOffer
	if err := c.doJSON(ctx, http.MethodPost, path, offer, &out); err != nil {
		return nil, fmt.Errorf("create subscription offer %q/%q/%q: %w", productID, basePlanID, offer.OfferID, err)
	}
	return &out, nil
}

func (c *googlePlayClient) updateSubscriptionOffer(ctx context.Context, pkg, productID, basePlanID, offerID string, offer playSubscriptionOffer, updateMask, regionsVersion string) (*playSubscriptionOffer, error) {
	params := url.Values{
		"regionsVersion.version": {regionsVersion},
	}
	if updateMask != "" {
		params.Set("updateMask", updateMask)
	}
	path := fmt.Sprintf("%s/subscriptions/%s/basePlans/%s/offers/%s?%s",
		playAppMonetizationBase(pkg), url.PathEscape(productID), url.PathEscape(basePlanID), url.PathEscape(offerID), params.Encode())
	var out playSubscriptionOffer
	if err := c.doJSON(ctx, http.MethodPatch, path, offer, &out); err != nil {
		return nil, fmt.Errorf("update subscription offer %q/%q/%q: %w", productID, basePlanID, offerID, err)
	}
	return &out, nil
}

func (c *googlePlayClient) activateSubscriptionOffer(ctx context.Context, pkg, productID, basePlanID, offerID string) error {
	path := fmt.Sprintf("%s/subscriptions/%s/basePlans/%s/offers/%s:activate",
		playAppMonetizationBase(pkg), url.PathEscape(productID), url.PathEscape(basePlanID), url.PathEscape(offerID))
	if err := c.doJSON(ctx, http.MethodPost, path, struct{}{}, nil); err != nil {
		return fmt.Errorf("activate subscription offer %q/%q/%q: %w", productID, basePlanID, offerID, err)
	}
	return nil
}

func (c *googlePlayClient) deactivateSubscriptionOffer(ctx context.Context, pkg, productID, basePlanID, offerID string) error {
	path := fmt.Sprintf("%s/subscriptions/%s/basePlans/%s/offers/%s:deactivate",
		playAppMonetizationBase(pkg), url.PathEscape(productID), url.PathEscape(basePlanID), url.PathEscape(offerID))
	if err := c.doJSON(ctx, http.MethodPost, path, struct{}{}, nil); err != nil {
		return fmt.Errorf("deactivate subscription offer %q/%q/%q: %w", productID, basePlanID, offerID, err)
	}
	return nil
}

// publishPlayProducts loads, validates, and syncs a products YAML file to Google Play.
// In dry-run mode, if Google Play credentials are available (or a client is injected),
// it queries the API read-only to print the exact diff; if no credentials are configured
// in the environment, it reports local validation success without making network calls.
func publishPlayProducts(ctx context.Context, productsPath string, p *project, listingPkg string, dryRun bool, client *googlePlayClient) (*playProductsSyncResult, error) {
	cat, err := loadStoreProducts(productsPath, p, listingPkg)
	if err != nil {
		return nil, err
	}
	if err := validatePlayProducts(cat); err != nil {
		return nil, err
	}
	if client == nil {
		var err error
		client, err = newGooglePlayClientFromEnv(ctx)
		if err != nil {
			if dryRun && isMissingGooglePlayEnvCredentials(err) {
				note("Google Play credentials not configured; validated %s locally without comparing remote state", rel(productsPath))
				done("validated %d one-time product(s) and %d subscription(s) for Google Play (%s)",
					len(cat.OneTimeProducts), len(cat.Subscriptions), cat.GooglePlay.PackageName)
				return &playProductsSyncResult{
					PackageName: cat.GooglePlay.PackageName,
					DryRun:      true,
				}, nil
			}
			return nil, err
		}
		if cred := client.credentialSummary(); cred != "" {
			note("Google Play auth: %s", cred)
		}
	}
	res, err := syncGooglePlayProducts(ctx, client, cat, dryRun)
	if err != nil {
		return nil, err
	}
	if dryRun {
		res.printDiff()
		done("dry-run Google Play products for %s: %d to create, %d to update, %d to activate, %d to deactivate, %d unchanged",
			res.PackageName, res.Created, res.Updated, res.Activated, res.Deactivated, res.Unchanged)
	} else {
		done("synced Google Play products for %s: %d created, %d updated, %d activated, %d deactivated, %d unchanged",
			res.PackageName, res.Created, res.Updated, res.Activated, res.Deactivated, res.Unchanged)
	}
	return res, nil
}

func isMissingGooglePlayEnvCredentials(err error) bool {
	if err == nil {
		return false
	}
	if strings.TrimSpace(os.Getenv(googlePlayServiceAccountEnvVar)) != "" || strings.TrimSpace(os.Getenv(googleAppCredentialsEnvVar)) != "" {
		return false
	}
	return strings.Contains(err.Error(), "Google Play credentials missing")
}
