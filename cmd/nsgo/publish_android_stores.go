package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo/cmd/nsgo/apk"
)

const (
	defaultAppGalleryBaseURL = "https://connect-api.cloud.huawei.com/api"
	defaultXiaomiBaseURL     = "https://api.developer.xiaomi.com"
	defaultOPPOBaseURL       = "https://oop-openapi-cn.heytapmobi.com"
	defaultVivoBaseURL       = "https://developer-api.vivo.com.cn/router/rest"
	tapTapConsoleURL         = "https://developer.taptap.cn"
)

type androidStorePublishOptions struct {
	stores       []string
	channel      string
	listingsDir  string
	releaseNotes string
	dryRun       bool
	skipSubmit   bool
	clients      map[string]androidStorePublisher
}

type androidStoreReleaseNotes struct {
	Default   string
	Localized map[string]string
}

type androidStorePublishRequest struct {
	Store        string
	Channel      string
	APKPath      string
	Identity     apk.APKIdentity
	AppName      string
	AppID        string
	ReleaseNotes androidStoreReleaseNotes
	SkipSubmit   bool
}

type androidStorePublishResult struct {
	Store      string
	Status     string
	Manual     bool
	APKPath    string
	ConsoleURL string
}

type androidStorePublisher interface {
	publish(ctx context.Context, req androidStorePublishRequest) (androidStorePublishResult, error)
}

func isAndroidChannelStore(store string) bool {
	switch store {
	case storeTargetAppGallery, storeTargetXiaomi, storeTargetOPPO, storeTargetVivo, storeTargetTapTap:
		return true
	}
	return false
}

func isManualAndroidStore(store string) bool {
	return store == storeTargetTapTap
}

// publishAndroidChannelStores validates channel APKs and release notes, then
// uploads each APK to its target store or reports manual upload instructions.
// All local validation completes before credentials are read or HTTP calls run.
func publishAndroidChannelStores(ctx context.Context, o androidStorePublishOptions, path string) error {
	if len(o.stores) == 0 {
		return errors.New("publish: no Android channel stores selected")
	}
	if o.channel != "" && len(o.stores) > 1 {
		return errors.New("publish: -android-channel can only be used with a single -store")
	}
	if o.skipSubmit {
		for _, s := range o.stores {
			if s != storeTargetAppGallery {
				return fmt.Errorf("publish: -changes-not-sent-for-review is not supported for %s", s)
			}
		}
	}
	explicitAPK := strings.EqualFold(filepath.Ext(path), ".apk")
	if explicitAPK && len(o.stores) > 1 {
		return errors.New("publish: pass a project directory, not a single .apk file, when publishing to multiple stores")
	}
	if strings.EqualFold(filepath.Ext(path), ".aab") {
		return errors.New("publish: Android channel stores require signed .apk files, not an App Bundle (.aab)")
	}

	var p *project
	if !explicitAPK {
		loaded, err := load(path)
		if err != nil {
			return err
		}
		p = loaded
	}

	notes, err := loadAndroidStoreReleaseNotes(o.releaseNotes, o.listingsDir, p)
	if err != nil {
		return err
	}

	plans := make([]androidStorePublishRequest, 0, len(o.stores))
	for _, store := range o.stores {
		channel := store
		if o.channel != "" {
			channel = strings.ToLower(strings.TrimSpace(o.channel))
		}
		var apkPath string
		if explicitAPK {
			apkPath = path
		} else {
			apkPath, err = resolveChannelAPKPath(p, channel)
			if err != nil {
				return err
			}
		}
		identity, err := inspectChannelAPK(apkPath, p, channel)
		if err != nil {
			return err
		}
		appName := identity.Package
		appID := ""
		if p != nil {
			appName = p.Name
			if ch, ok := p.Android.Channels[channel]; ok {
				appID = ch.AppID
			}
		}
		plans = append(plans, androidStorePublishRequest{
			Store:        store,
			Channel:      channel,
			APKPath:      apkPath,
			Identity:     identity,
			AppName:      appName,
			AppID:        appID,
			ReleaseNotes: notes,
			SkipSubmit:   o.skipSubmit,
		})
	}

	if o.dryRun {
		for _, req := range plans {
			if isManualAndroidStore(req.Store) {
				done("dry-run %s: manual upload required for %s (%s %s code %d, channel %q) at %s",
					req.Store, rel(req.APKPath), req.Identity.Package, req.Identity.VersionName, req.Identity.VersionCode, req.Channel, tapTapConsoleURL)
			} else {
				done("dry-run %s: would upload %s (%s %s code %d, channel %q)",
					req.Store, rel(req.APKPath), req.Identity.Package, req.Identity.VersionName, req.Identity.VersionCode, req.Channel)
			}
		}
		return nil
	}

	publishers := make([]androidStorePublisher, len(plans))
	for i, req := range plans {
		pub := o.clients[req.Store]
		if pub == nil {
			pub, err = newAndroidStorePublisherFromEnv(req.Store)
			if err != nil {
				return err
			}
		}
		publishers[i] = pub
	}

	for i, req := range plans {
		res, err := publishers[i].publish(ctx, req)
		if err != nil {
			return err
		}
		if res.Manual {
			note("%s: manual upload required — upload %s at %s", req.Store, rel(res.APKPath), res.ConsoleURL)
		} else {
			done("published %s (%s %s code %d) to %s: %s",
				rel(req.APKPath), req.Identity.Package, req.Identity.VersionName, req.Identity.VersionCode, req.Store, res.Status)
		}
	}
	return nil
}

func resolveChannelAPKPath(p *project, channel string) (string, error) {
	var found string
	for _, target := range []string{"android_arm64", "android_x64"} {
		candidate := filepath.Join(p.releaseDir(), p.releaseName(target, "-"+channel+".apk"))
		info, err := os.Stat(candidate)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if found != "" {
			return "", fmt.Errorf("multiple channel %q APKs in %s; pass the .apk file to publish", channel, rel(p.releaseDir()))
		}
		found = candidate
	}
	if found == "" {
		return "", fmt.Errorf("no channel %q APK in %s for %s %s; run nsgo build -target android_arm64 -android-channel %s",
			channel, rel(p.releaseDir()), p.Name, p.Version, channel)
	}
	return found, nil
}

func inspectChannelAPK(path string, p *project, expectedChannel string) (apk.APKIdentity, error) {
	f, err := os.Open(path)
	if err != nil {
		return apk.APKIdentity{}, fmt.Errorf("open APK %s: %w", rel(path), err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return apk.APKIdentity{}, err
	}
	if !info.Mode().IsRegular() {
		return apk.APKIdentity{}, fmt.Errorf("expected an APK file at %s", rel(path))
	}
	id, err := apk.ReadAPKIdentity(f, info.Size())
	if err != nil {
		return apk.APKIdentity{}, fmt.Errorf("read APK %s: %w", rel(path), err)
	}
	if p != nil && id.Package != p.ID {
		return apk.APKIdentity{}, fmt.Errorf("APK package %q differs from the project's ID %q", id.Package, p.ID)
	}
	if id.Channel != "" && id.Channel != expectedChannel {
		return apk.APKIdentity{}, fmt.Errorf("APK %s is stamped for channel %q, not %q", rel(path), id.Channel, expectedChannel)
	}
	return id, nil
}

func loadAndroidStoreReleaseNotes(notesFile, listingsDir string, p *project) (androidStoreReleaseNotes, error) {
	if notesFile != "" {
		data, err := os.ReadFile(notesFile)
		if err != nil {
			return androidStoreReleaseNotes{}, fmt.Errorf("read release notes %s: %w", rel(notesFile), err)
		}
		text := normalizeListingText(string(data))
		if text == "" {
			return androidStoreReleaseNotes{}, fmt.Errorf("release notes file %s is empty", rel(notesFile))
		}
		locale := "zh-CN"
		if p != nil && p.I18n.Source != "" {
			locale = mapToAppGalleryLocale(p.I18n.Source)
		}
		return androidStoreReleaseNotes{
			Default:   text,
			Localized: map[string]string{locale: text},
		}, nil
	}
	if listingsDir == "" && p == nil {
		return androidStoreReleaseNotes{}, nil
	}
	optional := listingsDir == "" && (p == nil || p.Store.Dir == "")
	dir := resolveStoreListingsDir(listingsDir, ".", p)
	listings, err := loadStoreListings(dir, p)
	if err != nil {
		if optional && errors.Is(err, os.ErrNotExist) {
			if pathErr, ok := errors.AsType[*os.PathError](err); ok && pathErr.Path == filepath.Join(dir, "listing.yaml") {
				return androidStoreReleaseNotes{}, nil
			}
		}
		return androidStoreReleaseNotes{}, err
	}
	localized := map[string]string{}
	var zhDefault, manifestDefault, firstNote string
	for _, loc := range listings.Locales {
		text := firstNonEmpty(loc.GooglePlay.ReleaseNotes, loc.AppStore.ReleaseNotes)
		if text == "" {
			continue
		}
		agLocale := mapToAppGalleryLocale(loc.Locale)
		localized[agLocale] = text
		if agLocale == "zh-CN" && zhDefault == "" {
			zhDefault = text
		}
		if loc.Locale == listings.Manifest.DefaultLocale && manifestDefault == "" {
			manifestDefault = text
		}
		if firstNote == "" {
			firstNote = text
		}
	}
	return androidStoreReleaseNotes{
		Default:   firstNonEmpty(zhDefault, manifestDefault, firstNote),
		Localized: localized,
	}, nil
}

func mapToAppGalleryLocale(locale string) string {
	switch strings.ToLower(strings.TrimSpace(locale)) {
	case "zh", "zh-cn", "zh-hans", "zh-hans-cn":
		return "zh-CN"
	case "zh-tw", "zh-hant", "zh-hant-tw":
		return "zh-TW"
	case "zh-hk", "zh-hant-hk":
		return "zh-HK"
	case "en", "en-us":
		return "en-US"
	case "en-gb":
		return "en-GB"
	case "ja", "ja-jp":
		return "ja-JP"
	case "ko", "ko-kr":
		return "ko-KR"
	default:
		return strings.TrimSpace(locale)
	}
}

func androidStoreHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 5 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func newAndroidStorePublisherFromEnv(store string) (androidStorePublisher, error) {
	switch store {
	case storeTargetAppGallery:
		return newAppGalleryClientFromEnv(androidStoreHTTPClient())
	case storeTargetXiaomi:
		return newXiaomiStoreClientFromEnv(androidStoreHTTPClient())
	case storeTargetOPPO:
		return newOPPOStoreClientFromEnv(androidStoreHTTPClient())
	case storeTargetVivo:
		return newVivoStoreClientFromEnv(androidStoreHTTPClient())
	case storeTargetTapTap:
		return manualStorePublisher{consoleURL: tapTapConsoleURL}, nil
	default:
		return nil, fmt.Errorf("publish: unsupported Android channel store %q", store)
	}
}

type manualStorePublisher struct {
	consoleURL string
}

func (m manualStorePublisher) publish(_ context.Context, req androidStorePublishRequest) (androidStorePublishResult, error) {
	return androidStorePublishResult{
		Store:      req.Store,
		Status:     "manual",
		Manual:     true,
		APKPath:    req.APKPath,
		ConsoleURL: m.consoleURL,
	}, nil
}

// --- Huawei AppGallery Connect Publishing API v2 ---

type appGalleryClient struct {
	baseURL      string
	clientID     string
	clientSecret string
	appID        string
	httpClient   *http.Client
}

func newAppGalleryClientFromEnv(httpClient *http.Client) (*appGalleryClient, error) {
	clientID := strings.TrimSpace(os.Getenv("NSGO_APPGALLERY_CLIENT_ID"))
	clientSecret := strings.TrimSpace(os.Getenv("NSGO_APPGALLERY_CLIENT_SECRET"))
	if clientID == "" || clientSecret == "" {
		return nil, errors.New("AppGallery Connect credentials missing: set NSGO_APPGALLERY_CLIENT_ID and NSGO_APPGALLERY_CLIENT_SECRET")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("NSGO_APPGALLERY_API_URL")), "/")
	if baseURL == "" {
		baseURL = defaultAppGalleryBaseURL
	}
	if httpClient == nil {
		httpClient = androidStoreHTTPClient()
	}
	return &appGalleryClient{
		baseURL:      baseURL,
		clientID:     clientID,
		clientSecret: clientSecret,
		appID:        strings.TrimSpace(os.Getenv("NSGO_APPGALLERY_APP_ID")),
		httpClient:   httpClient,
	}, nil
}

func (c *appGalleryClient) publish(ctx context.Context, req androidStorePublishRequest) (androidStorePublishResult, error) {
	token, err := c.fetchToken(ctx)
	if err != nil {
		return androidStorePublishResult{}, err
	}
	appID := firstNonEmpty(c.appID, req.AppID)
	if appID == "" {
		appID, err = c.lookupAppID(ctx, token, req.Identity.Package)
		if err != nil {
			return androidStorePublishResult{}, err
		}
	}
	uploadURL, authCode, err := c.getUploadURL(ctx, token, appID)
	if err != nil {
		return androidStorePublishResult{}, err
	}
	fileDestURL, err := c.uploadAPK(ctx, uploadURL, authCode, req.APKPath)
	if err != nil {
		return androidStorePublishResult{}, err
	}
	if err := c.updateAppFileInfo(ctx, token, appID, filepath.Base(req.APKPath), fileDestURL); err != nil {
		return androidStorePublishResult{}, err
	}
	langs := make([]string, 0, len(req.ReleaseNotes.Localized))
	for lang := range req.ReleaseNotes.Localized {
		langs = append(langs, lang)
	}
	slices.Sort(langs)
	for _, lang := range langs {
		if text := req.ReleaseNotes.Localized[lang]; text != "" {
			if err := c.updateLanguageNotes(ctx, token, appID, lang, text); err != nil {
				return androidStorePublishResult{}, err
			}
		}
	}
	if req.SkipSubmit {
		return androidStorePublishResult{
			Store:   storeTargetAppGallery,
			Status:  "draft (not submitted for review)",
			APKPath: req.APKPath,
		}, nil
	}
	if err := c.submitForReview(ctx, token, appID); err != nil {
		return androidStorePublishResult{}, err
	}
	return androidStorePublishResult{
		Store:   storeTargetAppGallery,
		Status:  "submitted for review",
		APKPath: req.APKPath,
	}, nil
}

func (c *appGalleryClient) fetchToken(ctx context.Context) (string, error) {
	body, _ := json.Marshal(map[string]string{
		"grant_type":    "client_credentials",
		"client_id":     c.clientID,
		"client_secret": c.clientSecret,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/oauth2/v1/token", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	var resp struct {
		AccessToken string `json:"access_token"`
		Ret         *struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		} `json:"ret"`
	}
	if err := doStoreJSON(c.httpClient, req, "AppGallery Connect token", &resp); err != nil {
		return "", err
	}
	if resp.Ret != nil && resp.Ret.Code != 0 {
		return "", fmt.Errorf("AppGallery Connect token failed (%d): %s", resp.Ret.Code, resp.Ret.Msg)
	}
	if resp.AccessToken == "" {
		return "", errors.New("AppGallery Connect returned an empty access token")
	}
	return resp.AccessToken, nil
}

func (c *appGalleryClient) doAuthedJSON(ctx context.Context, token, method, path string, payload any, out any, op string) error {
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("client_id", c.clientID)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return doStoreJSON(c.httpClient, req, op, out)
}

func (c *appGalleryClient) lookupAppID(ctx context.Context, token, pkg string) (string, error) {
	var resp struct {
		Ret struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		} `json:"ret"`
		AppIDs []struct {
			Value string `json:"value"`
			Key   string `json:"key"`
		} `json:"appids"`
	}
	path := "/publish/v2/appid-list?packageName=" + url.QueryEscape(pkg)
	if err := c.doAuthedJSON(ctx, token, http.MethodGet, path, nil, &resp, "AppGallery Connect appid-list"); err != nil {
		return "", err
	}
	if resp.Ret.Code != 0 {
		return "", fmt.Errorf("AppGallery Connect appid-list failed (%d): %s", resp.Ret.Code, resp.Ret.Msg)
	}
	for _, entry := range resp.AppIDs {
		if strings.TrimSpace(entry.Value) != "" {
			return strings.TrimSpace(entry.Value), nil
		}
	}
	return "", fmt.Errorf("AppGallery Connect returned no appId for package %q; set NSGO_APPGALLERY_APP_ID or android.channels.appgallery.app_id", pkg)
}

func (c *appGalleryClient) getUploadURL(ctx context.Context, token, appID string) (string, string, error) {
	var resp struct {
		Ret struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		} `json:"ret"`
		UploadURL string `json:"uploadUrl"`
		AuthCode  string `json:"authCode"`
	}
	path := "/publish/v2/upload-url?appId=" + url.QueryEscape(appID) + "&suffix=apk"
	if err := c.doAuthedJSON(ctx, token, http.MethodGet, path, nil, &resp, "AppGallery Connect upload-url"); err != nil {
		return "", "", err
	}
	if resp.Ret.Code != 0 {
		return "", "", fmt.Errorf("AppGallery Connect upload-url failed (%d): %s", resp.Ret.Code, resp.Ret.Msg)
	}
	if err := validateHTTPURL(resp.UploadURL); err != nil {
		return "", "", fmt.Errorf("AppGallery Connect upload-url: %w", err)
	}
	if resp.AuthCode == "" {
		return "", "", errors.New("AppGallery Connect upload-url returned empty authCode")
	}
	return resp.UploadURL, resp.AuthCode, nil
}

func (c *appGalleryClient) uploadAPK(ctx context.Context, uploadURL, authCode, apkPath string) (string, error) {
	data, err := os.ReadFile(apkPath)
	if err != nil {
		return "", err
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("authCode", authCode)
	_ = mw.WriteField("fileCount", "1")
	_ = mw.WriteField("parseType", "1")
	part, err := mw.CreateFormFile("file", filepath.Base(apkPath))
	if err != nil {
		return "", err
	}
	if _, err := part.Write(data); err != nil {
		return "", err
	}
	if err := mw.Close(); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	var resp struct {
		Result struct {
			UploadFileRsp struct {
				IfSuccess    int `json:"ifSuccess"`
				FileInfoList []struct {
					FileDestUlr string `json:"fileDestUlr"`
					FileDestUrl string `json:"fileDestUrl"`
				} `json:"fileInfoList"`
			} `json:"UploadFileRsp"`
		} `json:"result"`
	}
	if err := doStoreJSON(c.httpClient, req, "AppGallery Connect APK upload", &resp); err != nil {
		return "", err
	}
	rsp := resp.Result.UploadFileRsp
	if rsp.IfSuccess != 1 || len(rsp.FileInfoList) == 0 {
		return "", errors.New("AppGallery Connect APK upload did not succeed")
	}
	dest := firstNonEmpty(rsp.FileInfoList[0].FileDestUlr, rsp.FileInfoList[0].FileDestUrl)
	if dest == "" {
		return "", errors.New("AppGallery Connect APK upload returned empty fileDestUrl")
	}
	return dest, nil
}

func (c *appGalleryClient) updateAppFileInfo(ctx context.Context, token, appID, fileName, fileDestURL string) error {
	payload := map[string]any{
		"fileType": 5,
		"files": []map[string]string{
			{
				"fileName":    fileName,
				"fileDestUrl": fileDestURL,
			},
		},
	}
	var resp struct {
		Ret struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		} `json:"ret"`
	}
	path := "/publish/v2/app-file-info?appId=" + url.QueryEscape(appID)
	if err := c.doAuthedJSON(ctx, token, http.MethodPut, path, payload, &resp, "AppGallery Connect app-file-info"); err != nil {
		return err
	}
	if resp.Ret.Code != 0 {
		return fmt.Errorf("AppGallery Connect app-file-info failed (%d): %s", resp.Ret.Code, resp.Ret.Msg)
	}
	return nil
}

func (c *appGalleryClient) updateLanguageNotes(ctx context.Context, token, appID, lang, notes string) error {
	payload := map[string]string{
		"lang":        lang,
		"newFeatures": notes,
	}
	var resp struct {
		Ret struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		} `json:"ret"`
	}
	path := "/publish/v2/app-language-info?appId=" + url.QueryEscape(appID)
	if err := c.doAuthedJSON(ctx, token, http.MethodPut, path, payload, &resp, "AppGallery Connect app-language-info"); err != nil {
		return err
	}
	if resp.Ret.Code != 0 {
		return fmt.Errorf("AppGallery Connect app-language-info (%s) failed (%d): %s", lang, resp.Ret.Code, resp.Ret.Msg)
	}
	return nil
}

func (c *appGalleryClient) submitForReview(ctx context.Context, token, appID string) error {
	var resp struct {
		Ret struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		} `json:"ret"`
	}
	path := "/publish/v2/app-submit?appId=" + url.QueryEscape(appID)
	if err := c.doAuthedJSON(ctx, token, http.MethodPost, path, nil, &resp, "AppGallery Connect app-submit"); err != nil {
		return err
	}
	if resp.Ret.Code != 0 {
		return fmt.Errorf("AppGallery Connect app-submit failed (%d): %s", resp.Ret.Code, resp.Ret.Msg)
	}
	return nil
}

// --- Xiaomi Mi Market Developer Push API ---

type xiaomiStoreClient struct {
	baseURL    string
	user       string
	password   string
	publicKey  *rsa.PublicKey
	httpClient *http.Client
}

func newXiaomiStoreClientFromEnv(httpClient *http.Client) (*xiaomiStoreClient, error) {
	user := strings.TrimSpace(os.Getenv("NSGO_XIAOMI_USER"))
	password := strings.TrimSpace(os.Getenv("NSGO_XIAOMI_PASSWORD"))
	pubKeyRaw := strings.TrimSpace(os.Getenv("NSGO_XIAOMI_PUBLIC_KEY"))
	if user == "" || password == "" || pubKeyRaw == "" {
		return nil, errors.New("Xiaomi store credentials missing: set NSGO_XIAOMI_USER, NSGO_XIAOMI_PASSWORD and NSGO_XIAOMI_PUBLIC_KEY")
	}
	pubKey, err := loadRSAPublicKey(pubKeyRaw)
	if err != nil {
		return nil, fmt.Errorf("Xiaomi public key: %w", err)
	}
	baseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("NSGO_XIAOMI_API_URL")), "/")
	if baseURL == "" {
		baseURL = defaultXiaomiBaseURL
	}
	if httpClient == nil {
		httpClient = androidStoreHTTPClient()
	}
	return &xiaomiStoreClient{
		baseURL:    baseURL,
		user:       user,
		password:   password,
		publicKey:  pubKey,
		httpClient: httpClient,
	}, nil
}

func loadRSAPublicKey(rawOrPath string) (*rsa.PublicKey, error) {
	var data []byte
	if strings.Contains(rawOrPath, "-----BEGIN") {
		data = []byte(rawOrPath)
	} else {
		var err error
		data, err = os.ReadFile(rawOrPath)
		if err != nil {
			return nil, err
		}
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("not a valid PEM public key or certificate")
	}
	if pub, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
		rsaPub, ok := pub.(*rsa.PublicKey)
		if !ok {
			return nil, errors.New("expected an RSA public key")
		}
		return rsaPub, nil
	}
	if cert, err := x509.ParseCertificate(block.Bytes); err == nil {
		rsaPub, ok := cert.PublicKey.(*rsa.PublicKey)
		if !ok {
			return nil, errors.New("certificate does not hold an RSA public key")
		}
		return rsaPub, nil
	}
	return nil, errors.New("unsupported PEM key format")
}

func encryptRSAChunked(pub *rsa.PublicKey, plaintext []byte) ([]byte, error) {
	maxChunk := pub.Size() - 11
	if maxChunk <= 0 {
		return nil, errors.New("RSA key too small")
	}
	var out []byte
	for len(plaintext) > 0 {
		n := min(len(plaintext), maxChunk)
		enc, err := rsa.EncryptPKCS1v15(rand.Reader, pub, plaintext[:n])
		if err != nil {
			return nil, err
		}
		out = append(out, enc...)
		plaintext = plaintext[n:]
	}
	return out, nil
}

func (c *xiaomiStoreClient) publish(ctx context.Context, req androidStorePublishRequest) (androidStorePublishResult, error) {
	apkBytes, err := os.ReadFile(req.APKPath)
	if err != nil {
		return androidStorePublishResult{}, err
	}
	appInfo := map[string]string{
		"appName":     req.AppName,
		"packageName": req.Identity.Package,
	}
	if req.ReleaseNotes.Default != "" {
		appInfo["updateDesc"] = req.ReleaseNotes.Default
	}
	reqDataBytes, err := json.Marshal(map[string]any{
		"userName":    c.user,
		"synchroType": 1,
		"appInfo":     appInfo,
	})
	if err != nil {
		return androidStorePublishResult{}, err
	}
	reqMD5 := md5.Sum(reqDataBytes)
	apkMD5 := md5.Sum(apkBytes)
	sigJSON, err := json.Marshal(map[string]any{
		"sig": []map[string]string{
			{"name": "RequestData", "hash": hex.EncodeToString(reqMD5[:])},
			{"name": "apk", "hash": hex.EncodeToString(apkMD5[:])},
		},
		"password": c.password,
	})
	if err != nil {
		return androidStorePublishResult{}, err
	}
	sigEncrypted, err := encryptRSAChunked(c.publicKey, sigJSON)
	if err != nil {
		return androidStorePublishResult{}, fmt.Errorf("Xiaomi encrypt signature: %w", err)
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("RequestData", string(reqDataBytes))
	_ = mw.WriteField("SIG", hex.EncodeToString(sigEncrypted))
	part, err := mw.CreateFormFile("apk", filepath.Base(req.APKPath))
	if err != nil {
		return androidStorePublishResult{}, err
	}
	if _, err := part.Write(apkBytes); err != nil {
		return androidStorePublishResult{}, err
	}
	if err := mw.Close(); err != nil {
		return androidStorePublishResult{}, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/devupload/dev/push", &body)
	if err != nil {
		return androidStorePublishResult{}, err
	}
	httpReq.Header.Set("Content-Type", mw.FormDataContentType())
	var resp struct {
		Result  int    `json:"result"`
		Message string `json:"message"`
	}
	if err := doStoreJSON(c.httpClient, httpReq, "Xiaomi dev push", &resp); err != nil {
		return androidStorePublishResult{}, err
	}
	if resp.Result != 0 {
		return androidStorePublishResult{}, fmt.Errorf("Xiaomi dev push failed (%d): %s", resp.Result, resp.Message)
	}
	return androidStorePublishResult{
		Store:   storeTargetXiaomi,
		Status:  "submitted for review",
		APKPath: req.APKPath,
	}, nil
}

// --- OPPO Open Platform Publishing API ---

type oppoStoreClient struct {
	baseURL      string
	clientID     string
	clientSecret string
	httpClient   *http.Client
	now          func() time.Time
}

func newOPPOStoreClientFromEnv(httpClient *http.Client) (*oppoStoreClient, error) {
	clientID := strings.TrimSpace(os.Getenv("NSGO_OPPO_CLIENT_ID"))
	clientSecret := strings.TrimSpace(os.Getenv("NSGO_OPPO_CLIENT_SECRET"))
	if clientID == "" || clientSecret == "" {
		return nil, errors.New("OPPO Open Platform credentials missing: set NSGO_OPPO_CLIENT_ID and NSGO_OPPO_CLIENT_SECRET")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("NSGO_OPPO_API_URL")), "/")
	if baseURL == "" {
		baseURL = defaultOPPOBaseURL
	}
	if httpClient == nil {
		httpClient = androidStoreHTTPClient()
	}
	return &oppoStoreClient{
		baseURL:      baseURL,
		clientID:     clientID,
		clientSecret: clientSecret,
		httpClient:   httpClient,
		now:          time.Now,
	}, nil
}

func (c *oppoStoreClient) timestamp() string {
	now := time.Now
	if c.now != nil {
		now = c.now
	}
	return strconv.FormatInt(now().Unix(), 10)
}

func (c *oppoStoreClient) publish(ctx context.Context, req androidStorePublishRequest) (androidStorePublishResult, error) {
	token, err := c.fetchToken(ctx)
	if err != nil {
		return androidStorePublishResult{}, err
	}
	uploadURL, uploadSign, err := c.getUploadURL(ctx, token)
	if err != nil {
		return androidStorePublishResult{}, err
	}
	fileURL, fileMD5, err := c.uploadAPK(ctx, uploadURL, uploadSign, req.APKPath)
	if err != nil {
		return androidStorePublishResult{}, err
	}
	if err := c.updateApp(ctx, token, req, fileURL, fileMD5); err != nil {
		return androidStorePublishResult{}, err
	}
	return androidStorePublishResult{
		Store:   storeTargetOPPO,
		Status:  "submitted for review",
		APKPath: req.APKPath,
	}, nil
}

func (c *oppoStoreClient) fetchToken(ctx context.Context) (string, error) {
	q := url.Values{
		"client_id":     {c.clientID},
		"client_secret": {c.clientSecret},
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/developer/v1/token?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	var resp struct {
		Errno int `json:"errno"`
		Data  struct {
			AccessToken string `json:"access_token"`
			Message     string `json:"message"`
		} `json:"data"`
	}
	if err := doStoreJSON(c.httpClient, httpReq, "OPPO token", &resp); err != nil {
		return "", err
	}
	if resp.Errno != 0 {
		return "", fmt.Errorf("OPPO token failed (%d): %s", resp.Errno, resp.Data.Message)
	}
	if resp.Data.AccessToken == "" {
		return "", errors.New("OPPO returned an empty access_token")
	}
	return resp.Data.AccessToken, nil
}

func (c *oppoStoreClient) getUploadURL(ctx context.Context, token string) (string, string, error) {
	params := map[string]string{
		"access_token": token,
		"timestamp":    c.timestamp(),
	}
	params["api_sign"] = hmacSHA256Params(params, c.clientSecret)
	q := mapToURLValues(params)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/resource/v1/upload/get-upload-url?"+q.Encode(), nil)
	if err != nil {
		return "", "", err
	}
	var resp struct {
		Errno int `json:"errno"`
		Data  struct {
			UploadURL string `json:"upload_url"`
			Sign      string `json:"sign"`
			Message   string `json:"message"`
		} `json:"data"`
	}
	if err := doStoreJSON(c.httpClient, httpReq, "OPPO get-upload-url", &resp); err != nil {
		return "", "", err
	}
	if resp.Errno != 0 {
		return "", "", fmt.Errorf("OPPO get-upload-url failed (%d): %s", resp.Errno, resp.Data.Message)
	}
	if err := validateHTTPURL(resp.Data.UploadURL); err != nil {
		return "", "", fmt.Errorf("OPPO get-upload-url: %w", err)
	}
	return resp.Data.UploadURL, resp.Data.Sign, nil
}

func (c *oppoStoreClient) uploadAPK(ctx context.Context, uploadURL, uploadSign, apkPath string) (string, string, error) {
	data, err := os.ReadFile(apkPath)
	if err != nil {
		return "", "", err
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("type", "apk")
	_ = mw.WriteField("sign", uploadSign)
	part, err := mw.CreateFormFile("file", filepath.Base(apkPath))
	if err != nil {
		return "", "", err
	}
	if _, err := part.Write(data); err != nil {
		return "", "", err
	}
	if err := mw.Close(); err != nil {
		return "", "", err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, &body)
	if err != nil {
		return "", "", err
	}
	httpReq.Header.Set("Content-Type", mw.FormDataContentType())
	var resp struct {
		Errno int `json:"errno"`
		Data  struct {
			URL     string `json:"url"`
			MD5     string `json:"md5"`
			Message string `json:"message"`
		} `json:"data"`
	}
	if err := doStoreJSON(c.httpClient, httpReq, "OPPO APK upload", &resp); err != nil {
		return "", "", err
	}
	if resp.Errno != 0 {
		return "", "", fmt.Errorf("OPPO APK upload failed (%d): %s", resp.Errno, resp.Data.Message)
	}
	if resp.Data.URL == "" {
		return "", "", errors.New("OPPO APK upload returned an empty url")
	}
	return resp.Data.URL, resp.Data.MD5, nil
}

func (c *oppoStoreClient) updateApp(ctx context.Context, token string, req androidStorePublishRequest, fileURL, fileMD5 string) error {
	apkList, _ := json.Marshal([]map[string]any{
		{
			"url":      fileURL,
			"md5":      fileMD5,
			"cpu_code": 64,
		},
	})
	params := map[string]string{
		"access_token": token,
		"timestamp":    c.timestamp(),
		"pkg_name":     req.Identity.Package,
		"version_code": strconv.FormatInt(req.Identity.VersionCode, 10),
		"apk_url":      string(apkList),
		"online_type":  "1",
	}
	if req.ReleaseNotes.Default != "" {
		params["update_desc"] = req.ReleaseNotes.Default
	}
	params["api_sign"] = hmacSHA256Params(params, c.clientSecret)
	form := mapToURLValues(params)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/resource/v1/app/upd", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var resp struct {
		Errno int `json:"errno"`
		Data  struct {
			Message string `json:"message"`
		} `json:"data"`
	}
	if err := doStoreJSON(c.httpClient, httpReq, "OPPO app update", &resp); err != nil {
		return err
	}
	if resp.Errno != 0 {
		return fmt.Errorf("OPPO app update failed (%d): %s", resp.Errno, resp.Data.Message)
	}
	return nil
}

// --- vivo Open Platform Publishing API ---

type vivoStoreClient struct {
	baseURL      string
	accessKey    string
	accessSecret string
	httpClient   *http.Client
	now          func() time.Time
}

func newVivoStoreClientFromEnv(httpClient *http.Client) (*vivoStoreClient, error) {
	accessKey := strings.TrimSpace(os.Getenv("NSGO_VIVO_ACCESS_KEY"))
	accessSecret := strings.TrimSpace(os.Getenv("NSGO_VIVO_ACCESS_SECRET"))
	if accessKey == "" || accessSecret == "" {
		return nil, errors.New("vivo Open Platform credentials missing: set NSGO_VIVO_ACCESS_KEY and NSGO_VIVO_ACCESS_SECRET")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("NSGO_VIVO_API_URL")), "/")
	if baseURL == "" {
		baseURL = defaultVivoBaseURL
	}
	if httpClient == nil {
		httpClient = androidStoreHTTPClient()
	}
	return &vivoStoreClient{
		baseURL:      baseURL,
		accessKey:    accessKey,
		accessSecret: accessSecret,
		httpClient:   httpClient,
		now:          time.Now,
	}, nil
}

func (c *vivoStoreClient) timestamp() string {
	now := time.Now
	if c.now != nil {
		now = c.now
	}
	return strconv.FormatInt(now().UnixMilli(), 10)
}

func (c *vivoStoreClient) baseParams(method string) map[string]string {
	return map[string]string{
		"method":         method,
		"access_key":     c.accessKey,
		"timestamp":      c.timestamp(),
		"format":         "json",
		"v":              "1.0",
		"sign_method":    "hmac",
		"target_app_key": "developer",
	}
}

func (c *vivoStoreClient) publish(ctx context.Context, req androidStorePublishRequest) (androidStorePublishResult, error) {
	apkBytes, err := os.ReadFile(req.APKPath)
	if err != nil {
		return androidStorePublishResult{}, err
	}
	sum := md5.Sum(apkBytes)
	fileMD5 := hex.EncodeToString(sum[:])

	uploadParams := c.baseParams("app.upload.apk.app")
	uploadParams["packageName"] = req.Identity.Package
	uploadParams["fileMd5"] = fileMD5
	uploadParams["sign"] = hmacSHA256Params(uploadParams, c.accessSecret)

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for _, k := range sortedMapKeys(uploadParams) {
		_ = mw.WriteField(k, uploadParams[k])
	}
	part, err := mw.CreateFormFile("file", filepath.Base(req.APKPath))
	if err != nil {
		return androidStorePublishResult{}, err
	}
	if _, err := part.Write(apkBytes); err != nil {
		return androidStorePublishResult{}, err
	}
	if err := mw.Close(); err != nil {
		return androidStorePublishResult{}, err
	}

	uploadReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL, &body)
	if err != nil {
		return androidStorePublishResult{}, err
	}
	uploadReq.Header.Set("Content-Type", mw.FormDataContentType())
	var uploadResp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			SerialNumber string `json:"serialnumber"`
			FileMD5      string `json:"fileMd5"`
		} `json:"data"`
	}
	if err := doStoreJSON(c.httpClient, uploadReq, "vivo APK upload", &uploadResp); err != nil {
		return androidStorePublishResult{}, err
	}
	if uploadResp.Code != 0 {
		return androidStorePublishResult{}, fmt.Errorf("vivo APK upload failed (%d): %s", uploadResp.Code, uploadResp.Msg)
	}
	if uploadResp.Data.SerialNumber == "" {
		return androidStorePublishResult{}, errors.New("vivo APK upload returned empty serialnumber")
	}

	updateParams := c.baseParams("app.sync.update.app")
	updateParams["packageName"] = req.Identity.Package
	updateParams["versionCode"] = strconv.FormatInt(req.Identity.VersionCode, 10)
	updateParams["apk"] = uploadResp.Data.SerialNumber
	updateParams["fileMd5"] = firstNonEmpty(uploadResp.Data.FileMD5, fileMD5)
	updateParams["onlineType"] = "1"
	if req.ReleaseNotes.Default != "" {
		updateParams["updateDesc"] = req.ReleaseNotes.Default
	}
	updateParams["sign"] = hmacSHA256Params(updateParams, c.accessSecret)

	form := mapToURLValues(updateParams)
	updateReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL, strings.NewReader(form.Encode()))
	if err != nil {
		return androidStorePublishResult{}, err
	}
	updateReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var updateResp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := doStoreJSON(c.httpClient, updateReq, "vivo app update", &updateResp); err != nil {
		return androidStorePublishResult{}, err
	}
	if updateResp.Code != 0 {
		return androidStorePublishResult{}, fmt.Errorf("vivo app update failed (%d): %s", updateResp.Code, updateResp.Msg)
	}
	return androidStorePublishResult{
		Store:   storeTargetVivo,
		Status:  "submitted for review",
		APKPath: req.APKPath,
	}, nil
}

// --- Shared HTTP / signing helpers ---

func hmacSHA256Params(params map[string]string, secret string) string {
	keys := sortedMapKeys(params)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+params[k])
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strings.Join(parts, "&")))
	return hex.EncodeToString(mac.Sum(nil))
}

func mapToURLValues(m map[string]string) url.Values {
	v := url.Values{}
	for _, k := range sortedMapKeys(m) {
		v.Set(k, m[k])
	}
	return v
}

func doStoreJSON(client *http.Client, req *http.Request, op string, dst any) error {
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", op, scrubStoreURLError(err))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("%s: read response: %w", op, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(data))
		if len(msg) > 256 {
			msg = msg[:256] + "..."
		}
		return fmt.Errorf("%s: HTTP %d: %s", op, resp.StatusCode, msg)
	}
	if dst != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, dst); err != nil {
			return fmt.Errorf("%s: decode response: %w", op, err)
		}
	}
	return nil
}

func scrubStoreURLError(err error) error {
	urlErr, ok := errors.AsType[*url.Error](err)
	if !ok || urlErr.URL == "" {
		return err
	}
	parsed, parseErr := url.Parse(urlErr.URL)
	if parseErr != nil {
		return &url.Error{Op: urlErr.Op, URL: "<redacted>", Err: urlErr.Err}
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return &url.Error{Op: urlErr.Op, URL: parsed.String(), Err: urlErr.Err}
}
