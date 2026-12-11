package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func writeValidGameServicesFixture(t *testing.T, root string) string {
	t.Helper()
	writeFiles(t, root, map[string]string{
		"nsgo.yaml": `name: Star Drift
id: dev.example.stardrift
version: 1.0.0
game: true
store:
  dir: store
`,
		"store/games.yaml": `version: 1
default_locale: en-US
google_play:
  game_id: "123456789012"
achievements:
  - id: first_win
    reference_name: First Win
    points: 10
    image: icons/first-win.png
    locales:
      en-US:
        name: First Victory
        before_earned: Win your first match.
        after_earned: You won your first match!
      zh-Hans:
        name: 首次胜利
        before_earned: 赢得你的第一场比赛。
        after_earned: 你赢得了第一场比赛！
  - id: collector_100
    reference_name: Star Collector
    points: 25
    hidden: true
    repeatable: true
    incremental: true
    steps: 100
    locales:
      en-US:
        name: Star Collector
        before_earned: Collect 100 stars.
        after_earned: Collected 100 stars!
      zh-Hans:
        name: 星星收藏家
        before_earned: 收集 100 颗星星。
        after_earned: 已收集 100 颗星星！
leaderboards:
  - id: high_scores
    reference_name: High Scores
    sort_order: desc
    score_format: integer
    submission_type: best
    min_score: 0
    max_score: 999999
    visibility: show_for_all
    image: icons/high-scores.png
    locales:
      en-US:
        name: High Scores
        description: All-time top scores.
        suffix: points
        suffix_singular: point
      zh-Hans:
        name: 最高分
        description: 历史最高分榜。
        suffix: 分
        suffix_singular: 分
  - id: speed_run
    reference_name: Speed Run
    sort_order: asc
    score_format: elapsed_time_second
    submission_type: best
    locales:
      en-US:
        name: Fastest Finish
      zh-Hans:
        name: 最快通关
leaderboard_sets:
  - id: season_1
    reference_name: Season 1
    leaderboards: [high_scores, speed_run]
    locales:
      en-US:
        name: Season 1
      zh-Hans:
        name: 第一赛季
`,
	})
	for relPath, content := range map[string][]byte{
		"store/icons/first-win.png":   []byte("\x89PNG\r\n\x1a\nfirst-win-icon"),
		"store/icons/high-scores.png": []byte("\x89PNG\r\n\x1a\nhigh-scores-icon"),
	} {
		full := filepath.Join(root, filepath.FromSlash(relPath))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// fakeAppStoreGameCenterServer models App Store Connect's Game Center v1 API
// statefully to verify creation, updates, image uploads, releases and idempotency.
type fakeAppStoreGameCenterServer struct {
	mu           sync.Mutex
	server       *httptest.Server
	appID        string
	bundleID     string
	detailID     string
	seq          int
	mutations    []string
	achievements map[string]ascGameResource
	achLocs      map[string]map[string]ascGameResource // achID -> locID -> resource
	achImages    map[string]ascGameResource            // locID -> image resource
	achImageByID map[string]string                     // imgID -> locID
	achReleases  map[string]ascGameResource            // relID -> release
	leaderboards map[string]ascGameResource
	lbLocs       map[string]map[string]ascGameResource
	lbImages     map[string]ascGameResource
	lbImageByID  map[string]string
	lbReleases   map[string]ascGameResource
	sets         map[string]ascGameResource
	setMembers   map[string][]string
	setLocs      map[string]map[string]ascGameResource
	setImages    map[string]ascGameResource
	setImageByID map[string]string
	setReleases  map[string]ascGameResource
	uploadedData map[string][]byte
	pageSize     int
}

func newFakeAppStoreGameCenterServer(t *testing.T, bundleID string) *fakeAppStoreGameCenterServer {
	t.Helper()
	f := &fakeAppStoreGameCenterServer{
		appID:        "app-star-1",
		bundleID:     bundleID,
		achievements: map[string]ascGameResource{},
		achLocs:      map[string]map[string]ascGameResource{},
		achImages:    map[string]ascGameResource{},
		achImageByID: map[string]string{},
		achReleases:  map[string]ascGameResource{},
		leaderboards: map[string]ascGameResource{},
		lbLocs:       map[string]map[string]ascGameResource{},
		lbImages:     map[string]ascGameResource{},
		lbImageByID:  map[string]string{},
		lbReleases:   map[string]ascGameResource{},
		sets:         map[string]ascGameResource{},
		setMembers:   map[string][]string{},
		setLocs:      map[string]map[string]ascGameResource{},
		setImages:    map[string]ascGameResource{},
		setImageByID: map[string]string{},
		setReleases:  map[string]ascGameResource{},
		uploadedData: map[string][]byte{},
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeAppStoreGameCenterServer) client() *appStoreClient {
	return &appStoreClient{
		baseURL:    f.server.URL,
		httpClient: f.server.Client(),
	}
}

func (f *fakeAppStoreGameCenterServer) resetMutations() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mutations = nil
}

func (f *fakeAppStoreGameCenterServer) mutationLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.mutations))
	copy(out, f.mutations)
	return out
}

func (f *fakeAppStoreGameCenterServer) nextID(prefix string) string {
	f.seq++
	return fmt.Sprintf("%s-%d", prefix, f.seq)
}

func (f *fakeAppStoreGameCenterServer) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if r.Method != http.MethodGet {
		f.mutations = append(f.mutations, r.Method+" "+r.URL.Path)
	}

	if after, ok := strings.CutPrefix(r.URL.Path, "/upload/"); ok {
		id := after
		data, _ := io.ReadAll(r.Body)
		f.uploadedData[id] = append(f.uploadedData[id], data...)
		w.WriteHeader(http.StatusOK)
		return
	}

	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && path == "/v1/apps":
		if r.URL.Query().Get("filter[bundleId]") == f.bundleID {
			writeFakeJSON(w, http.StatusOK, ascListResponse{
				Data: []ascResource{{Type: "apps", ID: f.appID, Attributes: map[string]any{"bundleId": f.bundleID}}},
			})
			return
		}
		writeFakeJSON(w, http.StatusOK, ascListResponse{})
		return

	case r.Method == http.MethodGet && path == "/v1/apps/"+f.appID+"/gameCenterDetail":
		if f.detailID == "" {
			writeFakeJSON(w, http.StatusNotFound, map[string]any{"errors": []map[string]string{{"code": "NOT_FOUND", "title": "Not Found"}}})
			return
		}
		writeFakeJSON(w, http.StatusOK, ascGameSingleResponse{
			Data: ascGameResource{Type: "gameCenterDetails", ID: f.detailID},
		})
		return

	case r.Method == http.MethodPost && path == "/v1/gameCenterDetails":
		f.detailID = f.nextID("gcd")
		writeFakeJSON(w, http.StatusCreated, ascGameSingleResponse{
			Data: ascGameResource{Type: "gameCenterDetails", ID: f.detailID},
		})
		return

	case r.Method == http.MethodGet && path == "/v1/gameCenterDetails/"+f.detailID+"/gameCenterAchievements":
		f.writePagedResources(w, r, mapValuesSorted(f.achievements))
		return

	case r.Method == http.MethodPost && path == "/v1/gameCenterAchievements":
		req := decodeASCReq(w, r)
		if req == nil {
			return
		}
		id := f.nextID("ach")
		res := ascGameResource{Type: "gameCenterAchievements", ID: id, Attributes: cloneMap(req.Data.Attributes)}
		f.achievements[id] = res
		f.achLocs[id] = map[string]ascGameResource{}
		writeFakeJSON(w, http.StatusCreated, ascGameSingleResponse{Data: res})
		return

	case r.Method == http.MethodPatch && strings.HasPrefix(path, "/v1/gameCenterAchievements/"):
		id := strings.TrimPrefix(path, "/v1/gameCenterAchievements/")
		req := decodeASCReq(w, r)
		if req == nil {
			return
		}
		cur := f.achievements[id]
		mergeMap(cur.Attributes, req.Data.Attributes)
		f.achievements[id] = cur
		writeFakeJSON(w, http.StatusOK, ascGameSingleResponse{Data: cur})
		return

	case r.Method == http.MethodGet && strings.HasPrefix(path, "/v1/gameCenterAchievements/") && strings.HasSuffix(path, "/localizations"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/v1/gameCenterAchievements/"), "/localizations")
		f.writePagedResources(w, r, mapValuesSorted(f.achLocs[id]))
		return

	case r.Method == http.MethodPost && path == "/v1/gameCenterAchievementLocalizations":
		req := decodeASCReq(w, r)
		if req == nil {
			return
		}
		parentID := req.relID("gameCenterAchievement")
		id := f.nextID("achloc")
		res := ascGameResource{Type: "gameCenterAchievementLocalizations", ID: id, Attributes: cloneMap(req.Data.Attributes)}
		if f.achLocs[parentID] == nil {
			f.achLocs[parentID] = map[string]ascGameResource{}
		}
		f.achLocs[parentID][id] = res
		writeFakeJSON(w, http.StatusCreated, ascGameSingleResponse{Data: res})
		return

	case r.Method == http.MethodPatch && strings.HasPrefix(path, "/v1/gameCenterAchievementLocalizations/"):
		id := strings.TrimPrefix(path, "/v1/gameCenterAchievementLocalizations/")
		req := decodeASCReq(w, r)
		if req == nil {
			return
		}
		for parentID, locs := range f.achLocs {
			if cur, ok := locs[id]; ok {
				mergeMap(cur.Attributes, req.Data.Attributes)
				f.achLocs[parentID][id] = cur
				writeFakeJSON(w, http.StatusOK, ascGameSingleResponse{Data: cur})
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
		return

	case r.Method == http.MethodGet && strings.HasPrefix(path, "/v1/gameCenterAchievementLocalizations/") && strings.HasSuffix(path, "/gameCenterAchievementImage"):
		locID := strings.TrimSuffix(strings.TrimPrefix(path, "/v1/gameCenterAchievementLocalizations/"), "/gameCenterAchievementImage")
		img, ok := f.achImages[locID]
		if !ok {
			writeFakeJSON(w, http.StatusNotFound, map[string]any{"errors": []map[string]string{{"code": "NOT_FOUND"}}})
			return
		}
		writeFakeJSON(w, http.StatusOK, ascGameSingleResponse{Data: img})
		return

	case r.Method == http.MethodPost && path == "/v1/gameCenterAchievementImages":
		f.handleImageReserve(w, r, "gameCenterAchievementImages", "gameCenterAchievementLocalization", f.achImages, f.achImageByID)
		return

	case r.Method == http.MethodPatch && strings.HasPrefix(path, "/v1/gameCenterAchievementImages/"):
		f.handleImageCommit(w, r, strings.TrimPrefix(path, "/v1/gameCenterAchievementImages/"), f.achImages, f.achImageByID)
		return

	case r.Method == http.MethodDelete && strings.HasPrefix(path, "/v1/gameCenterAchievementImages/"):
		id := strings.TrimPrefix(path, "/v1/gameCenterAchievementImages/")
		if locID, ok := f.achImageByID[id]; ok {
			delete(f.achImages, locID)
			delete(f.achImageByID, id)
		}
		w.WriteHeader(http.StatusNoContent)
		return

	case r.Method == http.MethodGet && path == "/v1/gameCenterDetails/"+f.detailID+"/gameCenterLeaderboards":
		f.writePagedResources(w, r, mapValuesSorted(f.leaderboards))
		return

	case r.Method == http.MethodPost && path == "/v1/gameCenterLeaderboards":
		req := decodeASCReq(w, r)
		if req == nil {
			return
		}
		id := f.nextID("lb")
		res := ascGameResource{Type: "gameCenterLeaderboards", ID: id, Attributes: cloneMap(req.Data.Attributes)}
		f.leaderboards[id] = res
		f.lbLocs[id] = map[string]ascGameResource{}
		writeFakeJSON(w, http.StatusCreated, ascGameSingleResponse{Data: res})
		return

	case r.Method == http.MethodPatch && strings.HasPrefix(path, "/v1/gameCenterLeaderboards/"):
		id := strings.TrimPrefix(path, "/v1/gameCenterLeaderboards/")
		req := decodeASCReq(w, r)
		if req == nil {
			return
		}
		cur := f.leaderboards[id]
		mergeMap(cur.Attributes, req.Data.Attributes)
		f.leaderboards[id] = cur
		writeFakeJSON(w, http.StatusOK, ascGameSingleResponse{Data: cur})
		return

	case r.Method == http.MethodGet && strings.HasPrefix(path, "/v1/gameCenterLeaderboards/") && strings.HasSuffix(path, "/localizations"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/v1/gameCenterLeaderboards/"), "/localizations")
		f.writePagedResources(w, r, mapValuesSorted(f.lbLocs[id]))
		return

	case r.Method == http.MethodPost && path == "/v1/gameCenterLeaderboardLocalizations":
		req := decodeASCReq(w, r)
		if req == nil {
			return
		}
		parentID := req.relID("gameCenterLeaderboard")
		id := f.nextID("lbloc")
		res := ascGameResource{Type: "gameCenterLeaderboardLocalizations", ID: id, Attributes: cloneMap(req.Data.Attributes)}
		if f.lbLocs[parentID] == nil {
			f.lbLocs[parentID] = map[string]ascGameResource{}
		}
		f.lbLocs[parentID][id] = res
		writeFakeJSON(w, http.StatusCreated, ascGameSingleResponse{Data: res})
		return

	case r.Method == http.MethodPatch && strings.HasPrefix(path, "/v1/gameCenterLeaderboardLocalizations/"):
		id := strings.TrimPrefix(path, "/v1/gameCenterLeaderboardLocalizations/")
		req := decodeASCReq(w, r)
		if req == nil {
			return
		}
		for parentID, locs := range f.lbLocs {
			if cur, ok := locs[id]; ok {
				mergeMap(cur.Attributes, req.Data.Attributes)
				f.lbLocs[parentID][id] = cur
				writeFakeJSON(w, http.StatusOK, ascGameSingleResponse{Data: cur})
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
		return

	case r.Method == http.MethodGet && strings.HasPrefix(path, "/v1/gameCenterLeaderboardLocalizations/") && strings.HasSuffix(path, "/gameCenterLeaderboardImage"):
		locID := strings.TrimSuffix(strings.TrimPrefix(path, "/v1/gameCenterLeaderboardLocalizations/"), "/gameCenterLeaderboardImage")
		img, ok := f.lbImages[locID]
		if !ok {
			writeFakeJSON(w, http.StatusNotFound, map[string]any{"errors": []map[string]string{{"code": "NOT_FOUND"}}})
			return
		}
		writeFakeJSON(w, http.StatusOK, ascGameSingleResponse{Data: img})
		return

	case r.Method == http.MethodPost && path == "/v1/gameCenterLeaderboardImages":
		f.handleImageReserve(w, r, "gameCenterLeaderboardImages", "gameCenterLeaderboardLocalization", f.lbImages, f.lbImageByID)
		return

	case r.Method == http.MethodPatch && strings.HasPrefix(path, "/v1/gameCenterLeaderboardImages/"):
		f.handleImageCommit(w, r, strings.TrimPrefix(path, "/v1/gameCenterLeaderboardImages/"), f.lbImages, f.lbImageByID)
		return

	case r.Method == http.MethodDelete && strings.HasPrefix(path, "/v1/gameCenterLeaderboardImages/"):
		id := strings.TrimPrefix(path, "/v1/gameCenterLeaderboardImages/")
		if locID, ok := f.lbImageByID[id]; ok {
			delete(f.lbImages, locID)
			delete(f.lbImageByID, id)
		}
		w.WriteHeader(http.StatusNoContent)
		return

	case r.Method == http.MethodGet && path == "/v1/gameCenterDetails/"+f.detailID+"/gameCenterLeaderboardSets":
		f.writePagedResources(w, r, mapValuesSorted(f.sets))
		return

	case r.Method == http.MethodPost && path == "/v1/gameCenterLeaderboardSets":
		req := decodeASCReq(w, r)
		if req == nil {
			return
		}
		id := f.nextID("set")
		res := ascGameResource{Type: "gameCenterLeaderboardSets", ID: id, Attributes: cloneMap(req.Data.Attributes)}
		f.sets[id] = res
		f.setLocs[id] = map[string]ascGameResource{}
		f.setMembers[id] = req.relListIDs("gameCenterLeaderboards")
		writeFakeJSON(w, http.StatusCreated, ascGameSingleResponse{Data: res})
		return

	case r.Method == http.MethodGet && strings.HasPrefix(path, "/v1/gameCenterLeaderboardSets/") && strings.HasSuffix(path, "/gameCenterLeaderboards"):
		setID := strings.TrimSuffix(strings.TrimPrefix(path, "/v1/gameCenterLeaderboardSets/"), "/gameCenterLeaderboards")
		var items []ascGameResource
		for _, id := range f.setMembers[setID] {
			items = append(items, ascGameResource{Type: "gameCenterLeaderboards", ID: id})
		}
		f.writePagedResources(w, r, items)
		return

	case r.Method == http.MethodPatch && strings.HasPrefix(path, "/v1/gameCenterLeaderboardSets/") && strings.HasSuffix(path, "/relationships/gameCenterLeaderboards"):
		setID := strings.TrimSuffix(strings.TrimPrefix(path, "/v1/gameCenterLeaderboardSets/"), "/relationships/gameCenterLeaderboards")
		var body struct {
			Data []ascGameRelationshipData `json:"data"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		ids := make([]string, 0, len(body.Data))
		for _, d := range body.Data {
			ids = append(ids, d.ID)
		}
		f.setMembers[setID] = ids
		w.WriteHeader(http.StatusNoContent)
		return

	case r.Method == http.MethodGet && strings.HasPrefix(path, "/v1/gameCenterLeaderboardSets/") && strings.HasSuffix(path, "/localizations"):
		setID := strings.TrimSuffix(strings.TrimPrefix(path, "/v1/gameCenterLeaderboardSets/"), "/localizations")
		f.writePagedResources(w, r, mapValuesSorted(f.setLocs[setID]))
		return

	case r.Method == http.MethodPost && path == "/v1/gameCenterLeaderboardSetLocalizations":
		req := decodeASCReq(w, r)
		if req == nil {
			return
		}
		parentID := req.relID("gameCenterLeaderboardSet")
		id := f.nextID("setloc")
		res := ascGameResource{Type: "gameCenterLeaderboardSetLocalizations", ID: id, Attributes: cloneMap(req.Data.Attributes)}
		if f.setLocs[parentID] == nil {
			f.setLocs[parentID] = map[string]ascGameResource{}
		}
		f.setLocs[parentID][id] = res
		writeFakeJSON(w, http.StatusCreated, ascGameSingleResponse{Data: res})
		return

	case r.Method == http.MethodGet && path == "/v1/gameCenterDetails/"+f.detailID+"/achievementReleases":
		f.writePagedResources(w, r, mapValuesSorted(f.achReleases))
		return

	case r.Method == http.MethodPost && path == "/v1/gameCenterAchievementReleases":
		req := decodeASCReq(w, r)
		if req == nil {
			return
		}
		achID := req.relID("gameCenterAchievement")
		id := f.nextID("achrel")
		res := ascGameResource{
			Type:       "gameCenterAchievementReleases",
			ID:         id,
			Attributes: map[string]any{"live": false},
			Relationships: map[string]ascGameRelationship{
				"gameCenterAchievement": {Data: &ascGameRelationshipData{Type: "gameCenterAchievements", ID: achID}},
			},
		}
		f.achReleases[id] = res
		writeFakeJSON(w, http.StatusCreated, ascGameSingleResponse{Data: res})
		return

	case r.Method == http.MethodGet && path == "/v1/gameCenterDetails/"+f.detailID+"/leaderboardReleases":
		f.writePagedResources(w, r, mapValuesSorted(f.lbReleases))
		return

	case r.Method == http.MethodPost && path == "/v1/gameCenterLeaderboardReleases":
		req := decodeASCReq(w, r)
		if req == nil {
			return
		}
		lbID := req.relID("gameCenterLeaderboard")
		id := f.nextID("lbrel")
		res := ascGameResource{
			Type:       "gameCenterLeaderboardReleases",
			ID:         id,
			Attributes: map[string]any{"live": false},
			Relationships: map[string]ascGameRelationship{
				"gameCenterLeaderboard": {Data: &ascGameRelationshipData{Type: "gameCenterLeaderboards", ID: lbID}},
			},
		}
		f.lbReleases[id] = res
		writeFakeJSON(w, http.StatusCreated, ascGameSingleResponse{Data: res})
		return

	case r.Method == http.MethodGet && path == "/v1/gameCenterDetails/"+f.detailID+"/leaderboardSetReleases":
		f.writePagedResources(w, r, mapValuesSorted(f.setReleases))
		return

	case r.Method == http.MethodPost && path == "/v1/gameCenterLeaderboardSetReleases":
		req := decodeASCReq(w, r)
		if req == nil {
			return
		}
		setID := req.relID("gameCenterLeaderboardSet")
		id := f.nextID("setrel")
		res := ascGameResource{
			Type:       "gameCenterLeaderboardSetReleases",
			ID:         id,
			Attributes: map[string]any{"live": false},
			Relationships: map[string]ascGameRelationship{
				"gameCenterLeaderboardSet": {Data: &ascGameRelationshipData{Type: "gameCenterLeaderboardSets", ID: setID}},
			},
		}
		f.setReleases[id] = res
		writeFakeJSON(w, http.StatusCreated, ascGameSingleResponse{Data: res})
		return

	default:
		writeFakeJSON(w, http.StatusNotFound, map[string]any{"errors": []map[string]string{{"code": "NOT_FOUND", "detail": r.Method + " " + path}}})
	}
}

func (f *fakeAppStoreGameCenterServer) handleImageReserve(w http.ResponseWriter, r *http.Request, resType, relName string, store map[string]ascGameResource, byID map[string]string) {
	req := decodeASCReq(w, r)
	if req == nil {
		return
	}
	locID := req.relID(relName)
	id := f.nextID("img")
	fileSize := int64(ascAttrInt(req.Data.Attributes, "fileSize"))
	res := ascGameResource{
		Type: resType,
		ID:   id,
		Attributes: map[string]any{
			"fileName":           ascAttrString(req.Data.Attributes, "fileName"),
			"fileSize":           fileSize,
			"assetDeliveryState": map[string]any{"state": "AWAITING_UPLOAD"},
			"uploadOperations": []ascUploadOperation{{
				Method: http.MethodPut,
				URL:    f.server.URL + "/upload/" + id,
				Offset: 0,
				Length: fileSize,
			}},
		},
	}
	store[locID] = res
	byID[id] = locID
	writeFakeJSON(w, http.StatusCreated, ascGameSingleResponse{Data: res})
}

func (f *fakeAppStoreGameCenterServer) handleImageCommit(w http.ResponseWriter, r *http.Request, id string, store map[string]ascGameResource, byID map[string]string) {
	req := decodeASCReq(w, r)
	if req == nil {
		return
	}
	// Verify Game Center image commit never sends sourceFileChecksum (invalid in Apple's schema).
	if _, bad := req.Data.Attributes["sourceFileChecksum"]; bad {
		writeFakeJSON(w, http.StatusUnprocessableEntity, map[string]any{"errors": []map[string]string{{"code": "ENTITY_ERROR.ATTRIBUTE.UNKNOWN", "detail": "sourceFileChecksum is not allowed"}}})
		return
	}
	locID := byID[id]
	cur := store[locID]
	cur.Attributes["assetDeliveryState"] = map[string]any{"state": "COMPLETE"}
	delete(cur.Attributes, "uploadOperations")
	store[locID] = cur
	writeFakeJSON(w, http.StatusOK, ascGameSingleResponse{Data: cur})
}

func (f *fakeAppStoreGameCenterServer) writePagedResources(w http.ResponseWriter, r *http.Request, items []ascGameResource) {
	start := 0
	if c := r.URL.Query().Get("cursor"); c != "" {
		_, _ = fmt.Sscanf(c, "%d", &start)
	}
	if start > len(items) {
		start = len(items)
	}
	end := len(items)
	var nextURL string
	if f.pageSize > 0 && start+f.pageSize < len(items) {
		end = start + f.pageSize
		q := r.URL.Query()
		q.Set("cursor", fmt.Sprintf("%d", end))
		nextURL = f.server.URL + r.URL.Path + "?" + q.Encode()
	}
	resp := ascGameListResponse{Data: items[start:end]}
	resp.Links.Next = nextURL
	writeFakeJSON(w, http.StatusOK, resp)
}

type fakeASCReq struct {
	Data struct {
		Type          string                     `json:"type"`
		ID            string                     `json:"id"`
		Attributes    map[string]any             `json:"attributes"`
		Relationships map[string]json.RawMessage `json:"relationships"`
	} `json:"data"`
}

func (r *fakeASCReq) relID(name string) string {
	raw, ok := r.Data.Relationships[name]
	if !ok {
		return ""
	}
	var single struct {
		Data ascGameRelationshipData `json:"data"`
	}
	_ = json.Unmarshal(raw, &single)
	return single.Data.ID
}

func (r *fakeASCReq) relListIDs(name string) []string {
	raw, ok := r.Data.Relationships[name]
	if !ok {
		return nil
	}
	var list struct {
		Data []ascGameRelationshipData `json:"data"`
	}
	_ = json.Unmarshal(raw, &list)
	out := make([]string, 0, len(list.Data))
	for _, d := range list.Data {
		out = append(out, d.ID)
	}
	return out
}

func decodeASCReq(w http.ResponseWriter, r *http.Request) *fakeASCReq {
	var req fakeASCReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeFakeJSON(w, http.StatusBadRequest, map[string]any{"errors": []map[string]string{{"detail": err.Error()}}})
		return nil
	}
	return &req
}

func mapValuesSorted(m map[string]ascGameResource) []ascGameResource {
	keys := sortedMapKeys(m)
	out := make([]ascGameResource, 0, len(keys))
	for _, k := range keys {
		out = append(out, m[k])
	}
	return out
}

func cloneMap(src map[string]any) map[string]any {
	dst := make(map[string]any, len(src))
	maps.Copy(dst, src)
	return dst
}

func mergeMap(dst, patch map[string]any) {
	maps.Copy(dst, patch)
}

func writeFakeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// fakeGooglePlayGamesServer models Google's gamesConfiguration v1configuration
// API statefully, including server-assigned IDs, tokens, sortRanks and paging.
type fakeGooglePlayGamesServer struct {
	mu           sync.Mutex
	server       *httptest.Server
	gameID       string
	seq          int
	mutations    []string
	achievements map[string]playAchievementConfig
	leaderboards map[string]playLeaderboardConfig
	pageSize     int
}

func newFakeGooglePlayGamesServer(t *testing.T, gameID string) *fakeGooglePlayGamesServer {
	t.Helper()
	f := &fakeGooglePlayGamesServer{
		gameID:       gameID,
		achievements: map[string]playAchievementConfig{},
		leaderboards: map[string]playLeaderboardConfig{},
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeGooglePlayGamesServer) client() *googlePlayClient {
	return &googlePlayClient{
		baseURL:       f.server.URL,
		uploadBaseURL: f.server.URL,
		httpClient:    f.server.Client(),
	}
}

func (f *fakeGooglePlayGamesServer) resetMutations() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mutations = nil
}

func (f *fakeGooglePlayGamesServer) mutationLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.mutations))
	copy(out, f.mutations)
	return out
}

func (f *fakeGooglePlayGamesServer) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if r.Method != http.MethodGet {
		f.mutations = append(f.mutations, r.Method+" "+r.URL.Path)
	}

	appAchPath := "/games/v1configuration/applications/" + url.PathEscape(f.gameID) + "/achievements"
	appLBPath := "/games/v1configuration/applications/" + url.PathEscape(f.gameID) + "/leaderboards"

	switch {
	case r.Method == http.MethodGet && r.URL.Path == appAchPath:
		keys := sortedMapKeys(f.achievements)
		items := make([]playAchievementConfig, 0, len(keys))
		for _, k := range keys {
			items = append(items, f.achievements[k])
		}
		start, end, nextToken := slicePlayPage(r.URL.Query().Get("pageToken"), len(items), f.pageSize)
		writeFakeJSON(w, http.StatusOK, playAchievementConfigListResponse{
			Items:         items[start:end],
			NextPageToken: nextToken,
		})
		return

	case r.Method == http.MethodPost && r.URL.Path == appAchPath:
		var req playAchievementConfig
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeFakeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": err.Error()}})
			return
		}
		f.seq++
		req.ID = fmt.Sprintf("CgkI_ach_%d", f.seq)
		req.Token = fmt.Sprintf("tok-ach-%d", f.seq)
		if req.Draft.SortRank == 0 {
			req.Draft.SortRank = f.seq
		}
		if req.Draft.IconURL == "" {
			req.Draft.IconURL = "https://play.example.com/icon/" + req.ID
		}
		f.achievements[req.ID] = req
		writeFakeJSON(w, http.StatusOK, req)
		return

	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/games/v1configuration/achievements/"):
		id := strings.TrimPrefix(r.URL.Path, "/games/v1configuration/achievements/")
		if _, ok := f.achievements[id]; !ok {
			writeFakeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"message": "not found"}})
			return
		}
		var req playAchievementConfig
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeFakeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": err.Error()}})
			return
		}
		req.ID = id
		f.achievements[id] = req
		writeFakeJSON(w, http.StatusOK, req)
		return

	case r.Method == http.MethodGet && r.URL.Path == appLBPath:
		keys := sortedMapKeys(f.leaderboards)
		items := make([]playLeaderboardConfig, 0, len(keys))
		for _, k := range keys {
			items = append(items, f.leaderboards[k])
		}
		start, end, nextToken := slicePlayPage(r.URL.Query().Get("pageToken"), len(items), f.pageSize)
		writeFakeJSON(w, http.StatusOK, playLeaderboardConfigListResponse{
			Items:         items[start:end],
			NextPageToken: nextToken,
		})
		return

	case r.Method == http.MethodPost && r.URL.Path == appLBPath:
		var req playLeaderboardConfig
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeFakeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": err.Error()}})
			return
		}
		f.seq++
		req.ID = fmt.Sprintf("CgkI_lb_%d", f.seq)
		req.Token = fmt.Sprintf("tok-lb-%d", f.seq)
		if req.Draft.SortRank == 0 {
			req.Draft.SortRank = f.seq
		}
		if req.Draft.IconURL == "" {
			req.Draft.IconURL = "https://play.example.com/icon/" + req.ID
		}
		f.leaderboards[req.ID] = req
		writeFakeJSON(w, http.StatusOK, req)
		return

	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/games/v1configuration/leaderboards/"):
		id := strings.TrimPrefix(r.URL.Path, "/games/v1configuration/leaderboards/")
		if _, ok := f.leaderboards[id]; !ok {
			writeFakeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"message": "not found"}})
			return
		}
		var req playLeaderboardConfig
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeFakeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": err.Error()}})
			return
		}
		req.ID = id
		f.leaderboards[id] = req
		writeFakeJSON(w, http.StatusOK, req)
		return

	default:
		writeFakeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"message": "unexpected " + r.Method + " " + r.URL.Path}})
	}
}

func slicePlayPage(token string, total, pageSize int) (start, end int, next string) {
	if token != "" {
		_, _ = fmt.Sscanf(token, "%d", &start)
	}
	start = min(start, total)
	end = total
	if pageSize > 0 && start+pageSize < total {
		end = start + pageSize
		next = fmt.Sprintf("%d", end)
	}
	return start, end, next
}

func TestPublishGameServicesBothStoresIdempotentAndUpdate(t *testing.T) {
	appDir := writeValidGameServicesFixture(t, t.TempDir())
	asc := newFakeAppStoreGameCenterServer(t, "dev.example.stardrift")
	play := newFakeGooglePlayGamesServer(t, "123456789012")

	// Run 1: create everything in both stores from one file.
	res1, err := publishGameServices(t.Context(), gameServicesPublishOptions{
		store:            "all",
		appStoreClient:   asc.client(),
		googlePlayClient: play.client(),
	}, appDir)
	if err != nil {
		t.Fatalf("run 1 failed: %v", err)
	}

	ascRes := res1[storeTargetAppStore]
	if ascRes.AchievementsCreated != 2 || ascRes.LeaderboardsCreated != 2 || ascRes.SetsCreated != 1 {
		t.Fatalf("run 1 App Store created = %+v, want 2 achievements, 2 leaderboards, 1 set", ascRes)
	}
	if ascRes.LocalizationsCreated != 10 {
		t.Fatalf("run 1 App Store localizations created = %d, want 10 (2 ach*2 + 2 lb*2 + 1 set*2)", ascRes.LocalizationsCreated)
	}
	if ascRes.ImagesUploaded != 4 {
		t.Fatalf("run 1 App Store images uploaded = %d, want 4 (2 locales*first_win + 2 locales*high_scores)", ascRes.ImagesUploaded)
	}
	if ascRes.ReleasesCreated != 5 {
		t.Fatalf("run 1 App Store releases staged = %d, want 5 (2 ach + 2 lb + 1 set)", ascRes.ReleasesCreated)
	}

	playRes := res1[storeTargetPlay]
	if playRes.AchievementsCreated != 2 || playRes.LeaderboardsCreated != 2 {
		t.Fatalf("run 1 Play Games created = %+v, want 2 achievements, 2 leaderboards", playRes)
	}
	if !playRes.PlayIconNotice {
		t.Fatalf("expected PlayIconNotice=true when icons are configured")
	}

	// Verify Play Games stored both locales (with zh-Hans -> zh-CN), incremental steps, and score formats.
	if len(play.achievements) != 2 || len(play.leaderboards) != 2 {
		t.Fatalf("Play Games stored %d achievements and %d leaderboards", len(play.achievements), len(play.leaderboards))
	}
	var gotIncremental bool
	for _, a := range play.achievements {
		names := playBundleMap(a.Draft.Name)
		if names["en-US"] == "Star Collector" {
			gotIncremental = true
			if a.AchievementType != "INCREMENTAL" || a.StepsToUnlock != 100 || a.InitialState != "HIDDEN" || a.Draft.PointValue != 25 {
				t.Fatalf("unexpected incremental achievement: %+v", a)
			}
			if names["zh-CN"] != "星星收藏家" {
				t.Fatalf("expected zh-Hans mapped to zh-CN, got %v", names)
			}
		}
	}
	if !gotIncremental {
		t.Fatalf("incremental achievement not found in Play Games state")
	}
	var gotNumeric, gotTime bool
	for _, lb := range play.leaderboards {
		names := playBundleMap(lb.Draft.Name)
		switch names["en-US"] {
		case "High Scores":
			gotNumeric = true
			if lb.ScoreOrder != "LARGER_IS_BETTER" || lb.ScoreMin != "0" || lb.ScoreMax != "999999" {
				t.Fatalf("unexpected high_scores leaderboard: %+v", lb)
			}
			if lb.Draft.ScoreFormat.NumberFormatType != "NUMERIC" || lb.Draft.ScoreFormat.Suffix == nil || playBundleMap(*lb.Draft.ScoreFormat.Suffix.Other)["en-US"] != "points" {
				t.Fatalf("unexpected high_scores scoreFormat: %+v", lb.Draft.ScoreFormat)
			}
		case "Fastest Finish":
			gotTime = true
			if lb.ScoreOrder != "SMALLER_IS_BETTER" || lb.Draft.ScoreFormat.NumberFormatType != "TIME_DURATION" || names["zh-CN"] != "最快通关" {
				t.Fatalf("unexpected speed_run leaderboard: %+v", lb)
			}
		}
	}
	if !gotNumeric || !gotTime {
		t.Fatalf("expected both numeric and time leaderboards in Play Games")
	}

	// Run 2: second run with the exact same file MUST change nothing in either store!
	asc.resetMutations()
	play.resetMutations()

	res2, err := publishGameServices(t.Context(), gameServicesPublishOptions{
		store:            "all",
		appStoreClient:   asc.client(),
		googlePlayClient: play.client(),
	}, appDir)
	if err != nil {
		t.Fatalf("run 2 failed: %v", err)
	}
	if got := asc.mutationLog(); len(got) != 0 {
		t.Fatalf("run 2 sent App Store mutations: %v", got)
	}
	if got := play.mutationLog(); len(got) != 0 {
		t.Fatalf("run 2 sent Play Games mutations: %v", got)
	}
	if res2[storeTargetAppStore].mutations() != 0 {
		t.Fatalf("run 2 App Store result reported mutations: %+v", res2[storeTargetAppStore])
	}
	if res2[storeTargetPlay].mutations() != 0 {
		t.Fatalf("run 2 Play Games result reported mutations: %+v", res2[storeTargetPlay])
	}
	if res2[storeTargetAppStore].ReleasesUnchanged != 5 || res2[storeTargetAppStore].ImagesUnchanged != 4 {
		t.Fatalf("run 2 App Store unchanged counts = %+v", res2[storeTargetAppStore])
	}

	// Run 3: edit achievement points, description and icon bytes -> only changed items mutate.
	origBytes, err := os.ReadFile(filepath.Join(appDir, "store", "games.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	updatedYAML := strings.Replace(string(origBytes), "points: 10", "points: 20", 1)
	updatedYAML = strings.Replace(updatedYAML, "赢得你的第一场比赛。", "赢得首场对局。", 1)
	if err := os.WriteFile(filepath.Join(appDir, "store", "games.yaml"), []byte(updatedYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	// Grow first-win.png so fileSize changes and triggers re-upload on App Store.
	if err := os.WriteFile(filepath.Join(appDir, "store", "icons", "first-win.png"), []byte("\x89PNG\r\n\x1a\nfirst-win-icon-v2-longer"), 0o644); err != nil {
		t.Fatal(err)
	}

	asc.resetMutations()
	play.resetMutations()

	res3, err := publishGameServices(t.Context(), gameServicesPublishOptions{
		store:            "all",
		appStoreClient:   asc.client(),
		googlePlayClient: play.client(),
	}, appDir)
	if err != nil {
		t.Fatalf("run 3 failed: %v", err)
	}
	if res3[storeTargetAppStore].AchievementsUpdated != 1 || res3[storeTargetAppStore].AchievementsUnchanged != 1 {
		t.Fatalf("run 3 App Store achievements = %+v", res3[storeTargetAppStore])
	}
	if res3[storeTargetAppStore].LocalizationsUpdated != 1 || res3[storeTargetAppStore].ImagesUploaded != 2 || res3[storeTargetAppStore].ImagesUnchanged != 2 {
		t.Fatalf("run 3 App Store loc/img updates = %+v", res3[storeTargetAppStore])
	}
	if res3[storeTargetAppStore].ReleasesCreated != 0 {
		t.Fatalf("run 3 should not re-stage existing releases: %+v", res3[storeTargetAppStore])
	}
	if res3[storeTargetPlay].AchievementsUpdated != 1 || res3[storeTargetPlay].AchievementsUnchanged != 1 || res3[storeTargetPlay].LeaderboardsUpdated != 0 {
		t.Fatalf("run 3 Play Games updates = %+v", res3[storeTargetPlay])
	}
	// Verify Play Games PUT preserved server-assigned token, iconUrl and sortRank.
	for _, a := range play.achievements {
		if playBundleMap(a.Draft.Name)["en-US"] == "First Victory" {
			if a.Draft.PointValue != 20 || a.Token == "" || a.Draft.IconURL == "" || a.Draft.SortRank == 0 {
				t.Fatalf("Play Games update did not preserve server fields: %+v", a)
			}
			if playBundleMap(a.Draft.Description)["zh-CN"] != "赢得首场对局。" {
				t.Fatalf("Play Games description not updated: %+v", a.Draft.Description)
			}
		}
	}
}

func TestPublishGameServicesDryRunNeedsNoCredentialsOrNetwork(t *testing.T) {
	appDir := writeValidGameServicesFixture(t, t.TempDir())
	t.Setenv("NSGO_APP_STORE_KEY", "")
	t.Setenv("NSGO_APP_STORE_KEY_ID", "")
	t.Setenv("NSGO_APP_STORE_ISSUER", "")
	t.Setenv("NSGO_NOTARY_KEY", "")
	t.Setenv("NSGO_NOTARY_KEY_ID", "")
	t.Setenv("NSGO_NOTARY_ISSUER", "")
	t.Setenv("NSGO_PLAY_SERVICE_ACCOUNT", "")

	called := false
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(failSrv.Close)

	if _, err := publishGameServices(t.Context(), gameServicesPublishOptions{
		store:            "all",
		dryRun:           true,
		appStoreClient:   &appStoreClient{baseURL: failSrv.URL, httpClient: failSrv.Client()},
		googlePlayClient: &googlePlayClient{baseURL: failSrv.URL, httpClient: failSrv.Client()},
	}, appDir); err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if called {
		t.Fatal("dry-run must not make HTTP requests")
	}
}

func TestPublishGameServicesValidationBeforeNetwork(t *testing.T) {
	cases := []struct {
		name  string
		store string
		yaml  string
		want  string
	}{
		{
			name:  "wrong schema version",
			store: "all",
			yaml:  "version: 2\n",
			want:  "version must be 1",
		},
		{
			name:  "unknown YAML field rejected",
			store: "all",
			yaml:  "version: 1\nunknown_key: true\n",
			want:  "unknown_key",
		},
		{
			name:  "empty items rejected",
			store: "all",
			yaml:  "version: 1\ngoogle_play: {game_id: '123'}\n",
			want:  "at least one achievement or leaderboard",
		},
		{
			name:  "play game_id must be numeric",
			store: "play",
			yaml: `version: 1
google_play: {game_id: not-a-number}
achievements:
  - id: win
    points: 10
    locales:
      en-US: {name: Win, before_earned: Win, after_earned: Won}
`,
			want: "must be a numeric Play Games application ID",
		},
		{
			name:  "play points must be multiple of 5",
			store: "play",
			yaml: `version: 1
google_play: {game_id: "12345"}
achievements:
  - id: win
    points: 7
    locales:
      en-US: {name: Win, before_earned: Win, after_earned: Won}
`,
			want: "multiple of 5 between 5 and 200",
		},
		{
			name:  "appstore points max 100 and total 1000",
			store: "appstore",
			yaml: `version: 1
app_store: {bundle_id: dev.example.g}
achievements:
  - id: huge
    points: 150
    locales:
      en-US: {name: Huge, before_earned: Do it, after_earned: Done}
`,
			want: "app_store points must be between 1 and 100",
		},
		{
			name:  "incremental steps bounds",
			store: "play",
			yaml: `version: 1
google_play: {game_id: "12345"}
achievements:
  - id: inc
    points: 10
    incremental: true
    steps: 1
    locales:
      en-US: {name: Inc, description: Do it}
`,
			want: "incremental achievement steps must be between 2 and 10000",
		},
		{
			name:  "invalid vendor id characters",
			store: "appstore",
			yaml: `version: 1
app_store: {bundle_id: dev.example.g}
achievements:
  - id: "has spaces!"
    points: 10
    locales:
      en-US: {name: Bad, before_earned: A, after_earned: B}
`,
			want: "ASCII letters, digits, dots, underscores and hyphens",
		},
		{
			name:  "duplicate mapped locale",
			store: "all",
			yaml: `version: 1
app_store: {bundle_id: dev.example.g}
google_play: {game_id: "12345"}
achievements:
  - id: dup_loc
    points: 10
    locales:
      zh-Hans: {name: 一, before_earned: 一, after_earned: 一}
      zh-CN: {name: 二, before_earned: 二, after_earned: 二}
`,
			want: `App Store locale "zh-Hans" duplicates`,
		},
		{
			name:  "leaderboard min_score exceeds max_score",
			store: "all",
			yaml: `version: 1
app_store: {bundle_id: dev.example.g}
google_play: {game_id: "12345"}
leaderboards:
  - id: lb
    min_score: 100
    max_score: 50
    locales:
      en-US: {name: LB}
`,
			want: "min_score (100) must not exceed max_score (50)",
		},
		{
			name:  "suffix forbidden on Play time duration leaderboard",
			store: "play",
			yaml: `version: 1
google_play: {game_id: "12345"}
leaderboards:
  - id: lb
    score_format: elapsed_time_second
    locales:
      en-US: {name: LB, suffix: sec}
`,
			want: "only supported on numeric Google Play leaderboards",
		},
		{
			name:  "image path escaping config dir rejected",
			store: "appstore",
			yaml: `version: 1
app_store: {bundle_id: dev.example.g}
achievements:
  - id: esc
    points: 10
    image: ../outside.png
    locales:
      en-US: {name: Esc, before_earned: A, after_earned: B}
`,
			want: "escapes the listings directory",
		},
		{
			name:  "leaderboard set references unknown leaderboard",
			store: "appstore",
			yaml: `version: 1
app_store: {bundle_id: dev.example.g}
leaderboard_sets:
  - id: s1
    leaderboards: [missing_lb]
    locales:
      en-US: {name: Set 1}
`,
			want: `leaderboard "missing_lb" is not declared`,
		},
	}

	called := false
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(failSrv.Close)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFiles(t, dir, map[string]string{"store/games.yaml": tc.yaml})
			_, err := publishGameServices(t.Context(), gameServicesPublishOptions{
				store:            tc.store,
				appStoreClient:   &appStoreClient{baseURL: failSrv.URL, httpClient: failSrv.Client()},
				googlePlayClient: &googlePlayClient{baseURL: failSrv.URL, httpClient: failSrv.Client()},
			}, dir)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got error %v, want substring %q", err, tc.want)
			}
		})
	}
	if called {
		t.Fatal("validation failures must never send HTTP requests")
	}
}

func TestPublishGameServicesPaginationPlayIDAndFileArg(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"nsgo.yaml": `name: Paged Game
id: dev.example.paged
version: 1.0.0
`,
		"store/games.yaml": `version: 1
app_store:
  stage_releases: false
achievements:
  - id: a1
    points: 10
    google_play: {id: CgkI_existing_1}
    locales:
      en-US: {name: Renamed Achievement, before_earned: Before 1, after_earned: After 1}
      ja: {name: 実績1, before_earned: 達成前1, after_earned: 達成後1}
  - id: a2
    points: 15
    locales:
      en-US: {name: Second Achievement, before_earned: Before 2, after_earned: After 2}
      ja: {name: 実績2, before_earned: 達成前2, after_earned: 達成後2}
leaderboards:
  - id: lb1
    score_format: currency
    currency: USD
    decimal_places: 2
    locales:
      en-US: {name: Earnings}
      ja: {name: 獲得額}
`,
	})

	asc := newFakeAppStoreGameCenterServer(t, "dev.example.paged")
	asc.pageSize = 1
	play := newFakeGooglePlayGamesServer(t, "987654321")
	play.pageSize = 1
	// Pre-seed an existing Play achievement with a different name to prove explicit google_play.id matches it on rename.
	play.achievements["CgkI_existing_1"] = playAchievementConfig{
		ID:              "CgkI_existing_1",
		Token:           "tok-pre",
		AchievementType: "STANDARD",
		InitialState:    "REVEALED",
		Draft: playAchievementConfigDetail{
			Name:        playLocalizedStringBundle{Translations: []playLocalizedString{{Locale: "en-US", Value: "Old Name"}}},
			Description: playLocalizedStringBundle{Translations: []playLocalizedString{{Locale: "en-US", Value: "Old Desc"}}},
			PointValue:  5,
			SortRank:    1,
		},
	}

	t.Setenv(playGameIDEnvVar, "987654321")

	// Pass the YAML file directly as the positional argument (verifies parent nsgo.yaml lookup).
	yamlPath := filepath.Join(dir, "store", "games.yaml")
	res1, err := publishGameServices(t.Context(), gameServicesPublishOptions{
		store:            "all",
		appStoreClient:   asc.client(),
		googlePlayClient: play.client(),
	}, yamlPath)
	if err != nil {
		t.Fatalf("run 1 failed: %v", err)
	}
	if res1[storeTargetAppStore].ReleasesCreated != 0 {
		t.Fatalf("stage_releases=false should stage 0 releases, got %d", res1[storeTargetAppStore].ReleasesCreated)
	}
	if res1[storeTargetPlay].AchievementsUpdated != 1 || res1[storeTargetPlay].AchievementsCreated != 1 || res1[storeTargetPlay].LeaderboardsCreated != 1 {
		t.Fatalf("unexpected Play Games sync result: %+v", res1[storeTargetPlay])
	}
	if playBundleMap(play.achievements["CgkI_existing_1"].Draft.Name)["en-US"] != "Renamed Achievement" {
		t.Fatalf("explicit google_play.id achievement was not renamed: %+v", play.achievements["CgkI_existing_1"])
	}
	// Verify currency formatter mapping on both stores.
	for _, lb := range asc.leaderboards {
		if ascAttrString(lb.Attributes, "defaultFormatter") != "MONEY_DOLLAR_DECIMAL" {
			t.Fatalf("expected MONEY_DOLLAR_DECIMAL, got %q", ascAttrString(lb.Attributes, "defaultFormatter"))
		}
	}
	for _, lb := range play.leaderboards {
		if lb.Draft.ScoreFormat.NumberFormatType != "CURRENCY" || lb.Draft.ScoreFormat.CurrencyCode != "USD" {
			t.Fatalf("expected CURRENCY/USD, got %+v", lb.Draft.ScoreFormat)
		}
	}

	// Second run across paginated lists changes nothing.
	asc.resetMutations()
	play.resetMutations()
	res2, err := publishGameServices(t.Context(), gameServicesPublishOptions{
		store:            "all",
		appStoreClient:   asc.client(),
		googlePlayClient: play.client(),
	}, yamlPath)
	if err != nil {
		t.Fatalf("run 2 failed: %v", err)
	}
	if len(asc.mutationLog()) != 0 || len(play.mutationLog()) != 0 || res2[storeTargetAppStore].mutations() != 0 || res2[storeTargetPlay].mutations() != 0 {
		t.Fatalf("paginated run 2 mutated state: asc=%v play=%v", asc.mutationLog(), play.mutationLog())
	}
}

func TestPublishGameServicesPlayMissingExplicitIDAndAmbiguousName(t *testing.T) {
	t.Run("missing explicit google_play.id fails", func(t *testing.T) {
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{
			"store/games.yaml": `version: 1
google_play: {game_id: "111"}
achievements:
  - id: a1
    points: 10
    google_play: {id: CgkI_missing}
    locales:
      en-US: {name: Missing, description: Desc}
`,
		})
		play := newFakeGooglePlayGamesServer(t, "111")
		_, err := publishGameServices(t.Context(), gameServicesPublishOptions{
			store:            "play",
			googlePlayClient: play.client(),
		}, dir)
		if err == nil || !strings.Contains(err.Error(), "CgkI_missing") {
			t.Fatalf("got %v, want error naming CgkI_missing", err)
		}
	})

	t.Run("ambiguous remote name requires google_play.id", func(t *testing.T) {
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{
			"store/games.yaml": `version: 1
google_play: {game_id: "111"}
achievements:
  - id: a1
    points: 10
    locales:
      en-US: {name: Duplicate Name, description: Desc}
`,
		})
		play := newFakeGooglePlayGamesServer(t, "111")
		for _, id := range []string{"CgkI_1", "CgkI_2"} {
			play.achievements[id] = playAchievementConfig{
				ID:              id,
				AchievementType: "STANDARD",
				InitialState:    "REVEALED",
				Draft: playAchievementConfigDetail{
					Name:        playLocalizedStringBundle{Translations: []playLocalizedString{{Locale: "en-US", Value: "Duplicate Name"}}},
					Description: playLocalizedStringBundle{Translations: []playLocalizedString{{Locale: "en-US", Value: "Desc"}}},
					PointValue:  10,
				},
			}
		}
		_, err := publishGameServices(t.Context(), gameServicesPublishOptions{
			store:            "play",
			googlePlayClient: play.client(),
		}, dir)
		if err == nil || !strings.Contains(err.Error(), "set google_play.id to disambiguate") {
			t.Fatalf("got %v, want disambiguation error", err)
		}
	})
}

func TestPublishGamesCommandFlagsTotalPointsAndAPIErrors(t *testing.T) {
	t.Run("CLI flags dry-run with game-id override", func(t *testing.T) {
		dir := writeValidGameServicesFixture(t, t.TempDir())
		if err := publishGamesCommand(t.Context(), []string{"-store", "all", "-dry-run", "-game-id", "555666", "-app-id", "app-99", dir}); err != nil {
			t.Fatalf("publishGamesCommand dry-run failed: %v", err)
		}
	})

	t.Run("CLI rejects unknown store", func(t *testing.T) {
		dir := writeValidGameServicesFixture(t, t.TempDir())
		err := publishGamesCommand(t.Context(), []string{"-store", "epic", "-dry-run", dir})
		if err == nil || !strings.Contains(err.Error(), "unknown -store") {
			t.Fatalf("got %v, want unknown -store error", err)
		}
	})

	t.Run("App Store total achievement points cap", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("version: 1\napp_store: {bundle_id: dev.example.cap}\nachievements:\n")
		for i := 1; i <= 11; i++ {
			fmt.Fprintf(&b, "  - id: ach_%d\n    points: 100\n    locales:\n      en-US: {name: Ach %d, before_earned: Before %d, after_earned: After %d}\n", i, i, i, i)
		}
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{"store/games.yaml": b.String()})
		_, err := publishGameServices(t.Context(), gameServicesPublishOptions{store: "appstore", dryRun: true}, dir)
		if err == nil || !strings.Contains(err.Error(), "total achievement points 1100 exceeds Game Center's maximum of 1000") {
			t.Fatalf("got %v, want total points cap error", err)
		}
	})

	t.Run("App Store API error surfaces detail without creating detail on 500", func(t *testing.T) {
		dir := writeValidGameServicesFixture(t, t.TempDir())
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/apps" {
				writeFakeJSON(w, http.StatusOK, ascListResponse{
					Data: []ascResource{{Type: "apps", ID: "app-1"}},
				})
				return
			}
			writeFakeJSON(w, http.StatusInternalServerError, map[string]any{
				"errors": []map[string]string{{"code": "UNEXPECTED_ERROR", "detail": "game center backend down"}},
			})
		}))
		t.Cleanup(srv.Close)

		_, err := publishGameServices(t.Context(), gameServicesPublishOptions{
			store:          "appstore",
			appStoreClient: &appStoreClient{baseURL: srv.URL, httpClient: srv.Client()},
		}, dir)
		if err == nil || !strings.Contains(err.Error(), "game center backend down") {
			t.Fatalf("got %v, want surfaced API error detail", err)
		}
	})
}
