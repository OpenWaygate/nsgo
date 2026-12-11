package miniprogram

import (
	"errors"
	"fmt"
	"testing"

	"github.com/nsgo-dev/nsgo/core"
)

// fakeHost stands in for host.js, recording what it is asked and answering with what the test sets.
type fakeHost struct {
	launched Launch
	shows    []func(Launch)
	offs     int
	shared   []ShareCard
	card     *ShareCard
	cards    int
	ticket   bool
	kv       map[string]string
	ranked   []Ranking
	ratio    float64
	paid     []Payment
	payErr   error
	ads      []*fakeAd
	statuses map[string]SubscribeStatus
	clubTap  func()
	club     *fakeButton
	fail     error
}

type fakeAd struct {
	kind              adKind
	unit              string
	frame             BannerFrame
	ev                adEvents
	loads, shows      int
	hidden, destroyed bool
}

func (a *fakeAd) load(done func(error)) { a.loads++; done(nil) }
func (a *fakeAd) show(done func(error)) { a.shows++; done(nil) }
func (a *fakeAd) hide()                 { a.hidden = true }
func (a *fakeAd) destroy()              { a.destroyed = true }

type fakeButton struct{ shown, hidden, destroyed int }

func (b *fakeButton) show()    { b.shown++ }
func (b *fakeButton) hide()    { b.hidden++ }
func (b *fakeButton) destroy() { b.destroyed++ }

func (h *fakeHost) launch() Launch { return h.launched }
func (h *fakeHost) onShow(fn func(Launch)) func() {
	h.shows = append(h.shows, fn)
	return func() { h.offs++ }
}
func (h *fakeHost) share(c ShareCard, done func(error)) { h.shared = append(h.shared, c); done(h.fail) }
func (h *fakeHost) setShareCard(c *ShareCard)           { h.card = c; h.cards++ }
func (h *fakeHost) showShareMenu(withShareTicket bool, done func(error)) {
	h.ticket = withShareTicket
	done(h.fail)
}
func (h *fakeHost) shareInfo(ticket string, done func(ShareInfo, error)) {
	done(ShareInfo{EncryptedData: "enc:" + ticket, IV: "iv"}, nil)
}
func (h *fakeHost) setCloudStorage(kv map[string]string, done func(error)) { h.kv = kv; done(h.fail) }
func (h *fakeHost) ranking(r Ranking, ratio float64)                       { h.ranked = append(h.ranked, r); h.ratio = ratio }
func (h *fakeHost) ad(kind adKind, unitID string, frame BannerFrame, ev adEvents) (hostAd, error) {
	a := &fakeAd{kind: kind, unit: unitID, frame: frame, ev: ev}
	h.ads = append(h.ads, a)
	return a, nil
}
func (h *fakeHost) pay(p Payment, done func(error)) { h.paid = append(h.paid, p); done(h.payErr) }
func (h *fakeHost) subscribe(ids []string, done func(map[string]SubscribeStatus, error)) {
	done(h.statuses, nil)
}
func (h *fakeHost) gameClub(o GameClubOptions, tap func()) (hostButton, error) {
	h.clubTap = tap
	h.club = &fakeButton{}
	return h.club, nil
}

const allAPIs = core.MiniProgramLaunch | core.MiniProgramShare | core.MiniProgramShareMenu | core.MiniProgramShareTicket | core.MiniProgramCloudStorage |
	core.MiniProgramRanking | core.MiniProgramRewardedAd | core.MiniProgramInterstitialAd | core.MiniProgramBannerAd | core.MiniProgramPayment |
	core.MiniProgramSubscribe | core.MiniProgramGameClub

type testApp struct {
	root   *core.Scope
	tree   *core.Tree
	posted []func()
}

func (a *testApp) Settle() {
	for len(a.posted) > 0 {
		batch := a.posted
		a.posted = nil
		for _, fn := range batch {
			fn()
		}
	}
	a.tree.Commit()
}

// start runs an app whose environment has apis and whose host is h.
func start(t *testing.T, apis core.MiniProgramAPI, h host) (*testApp, *core.Scope) {
	t.Helper()
	saved := platform
	platform = func() host { return h }
	t.Cleanup(func() { platform = saved })
	a := &testApp{}
	a.root = core.NewRoot(core.RootOptions{
		Post: func(fn func()) { a.posted = append(a.posted, fn) },
	})
	t.Cleanup(a.root.Dispose)
	a.tree = core.NewTree(a.root, core.ApproxTextEngine{})
	a.tree.SetEnvironment(core.Environment{MiniProgramAPIs: apis, PixelRatio: 2})
	var scope *core.Scope
	a.tree.Mount(func(cx *core.Scope) core.Node {
		scope = cx
		return core.View{}
	})
	a.Settle()
	return a, scope
}

func TestEveryCallIsUnsupportedWithoutItsAPI(t *testing.T) {
	h := &fakeHost{}
	app, cx := start(t, 0, h)
	var errs []error
	collect := func(err error) { errs = append(errs, err) }
	if _, err := LaunchOptions(cx); !errors.Is(err, ErrUnsupported) || !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("LaunchOptions = %v", err)
	}
	Share(cx, ShareCard{}, collect)
	ShowShareMenu(cx, true, collect)
	ShareTicketInfo(cx, "t", func(_ ShareInfo, err error) { collect(err) })
	SetCloudStorage(cx, map[string]string{"k": "v"}, collect)
	RequestPayment(cx, Payment{}, collect)
	RequestSubscribeMessage(cx, []string{"t"}, func(_ map[string]SubscribeStatus, err error) { collect(err) })
	NewRewardedAd(cx, "u").Show(collect)
	NewInterstitialAd(cx, "u").Load(collect)
	NewBannerAd(cx, "u", BannerFrame{}).Show(collect)
	OnShow(cx, func(Launch) {})
	OnShareRequest(cx, func() ShareCard { return ShareCard{} })
	if err := ShowRanking(cx, Ranking{Key: "score"}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("ShowRanking = %v", err)
	}
	if _, err := NewGameClubButton(cx, GameClubOptions{}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("NewGameClubButton = %v", err)
	}
	app.Settle()
	if len(errs) != 9 {
		t.Fatalf("%d answers, want 9: %v", len(errs), errs)
	}
	for i, err := range errs {
		if !errors.Is(err, ErrUnsupported) {
			t.Errorf("answer %d = %v", i, err)
		}
	}
	if !errors.Is(errs[4], core.PurchasesUnavailable) {
		t.Errorf("an unsupported payment = %v, want PurchasesUnavailable too", errs[4])
	}
	if len(h.shows) != 0 || h.cards != 0 || len(h.ads) != 0 {
		t.Fatalf("the host was asked without the API: %+v", h)
	}
}

func TestLaunchShowAndShare(t *testing.T) {
	h := &fakeHost{launched: Launch{Scene: "1007", Query: map[string]string{"level": "3"}, ShareTicket: "T"}}
	app, cx := start(t, allAPIs, h)
	l, err := LaunchOptions(cx)
	if err != nil || l.Query["level"] != "3" || l.Scene != "1007" {
		t.Fatalf("LaunchOptions = %+v, %v", l, err)
	}
	var shown []Launch
	OnShow(cx, func(l Launch) { shown = append(shown, l) })
	h.shows[0](Launch{Query: map[string]string{"level": "5"}})
	app.Settle()
	if len(shown) != 1 || shown[0].Query["level"] != "5" {
		t.Fatalf("OnShow got %+v", shown)
	}

	level := core.NewSignal(cx, 1)
	OnShareRequest(cx, func() ShareCard { return ShareCard{Title: "Level", Query: "level=" + string(rune('0'+level.Get()))} })
	app.Settle()
	if h.card == nil || h.card.Query != "level=1" {
		t.Fatalf("share card = %+v", h.card)
	}
	level.Set(4)
	app.Settle()
	if h.card.Query != "level=4" {
		t.Fatalf("the share card did not follow its signal: %+v", h.card)
	}

	var shareErr error = errors.New("unanswered")
	Share(cx, ShareCard{Title: "x"}, func(err error) { shareErr = err })
	app.Settle()
	if shareErr != nil || len(h.shared) != 1 {
		t.Fatalf("Share = %v, %v", shareErr, h.shared)
	}
	h.fail = &HostError{API: "showShareMenu", Code: 1, Message: "no"}
	var menuErr error
	ShowShareMenu(cx, true, func(err error) { menuErr = err })
	app.Settle()
	if he, ok := errors.AsType[*HostError](menuErr); !h.ticket || !ok || he.Code != 1 {
		t.Fatalf("ShowShareMenu = %v, ticket %v", menuErr, h.ticket)
	}
	var info ShareInfo
	ShareTicketInfo(cx, "G", func(i ShareInfo, _ error) { info = i })
	app.Settle()
	if info.EncryptedData != "enc:G" {
		t.Fatalf("ShareTicketInfo = %+v", info)
	}
}

func TestCloudStorageAndRanking(t *testing.T) {
	h := &fakeHost{}
	app, cx := start(t, allAPIs, h)
	var errs []error
	SetCloudStorage(cx, map[string]string{"score": `{"wxgame":{"score":9,"update_time":1}}`}, func(err error) { errs = append(errs, err) })
	long := make([]byte, 1020)
	SetCloudStorage(cx, map[string]string{"score": string(long)}, func(err error) { errs = append(errs, err) })
	app.Settle()
	if len(errs) != 2 || errs[0] != nil || errs[1] == nil || h.kv["score"] == "" {
		t.Fatalf("SetCloudStorage = %v, stored %v", errs, h.kv)
	}
	if err := ShowRanking(cx, Ranking{}); err == nil {
		t.Fatal("ShowRanking without a key succeeded")
	}
	if err := ShowRanking(cx, Ranking{Key: "score", Width: 300, Height: 400}); err != nil || len(h.ranked) != 1 || h.ratio != 2 {
		t.Fatalf("ShowRanking = %v, %+v at %v", err, h.ranked, h.ratio)
	}
}

func TestAdsReportAndDestroyWithTheScope(t *testing.T) {
	h := &fakeHost{}
	app, cx := start(t, allAPIs, h)
	r := NewRewardedAd(cx, "unit-r")
	var closes []bool
	var adErr error
	r.OnClose(func(completed bool) { closes = append(closes, completed) })
	r.OnError(func(err error) { adErr = err })
	var shown error = errors.New("unanswered")
	r.Show(func(err error) { shown = err })
	r.Load(nil)
	h.ads[0].ev.close(true)
	h.ads[0].ev.close(false)
	h.ads[0].ev.error(&HostError{API: "createRewardedVideoAd", Code: 1004, Message: "no ad"})
	app.Settle()
	if shown != nil || len(h.ads) != 1 || h.ads[0].unit != "unit-r" || h.ads[0].shows != 1 || h.ads[0].loads != 1 {
		t.Fatalf("rewarded ad: %v %+v", shown, h.ads)
	}
	if len(closes) != 2 || !closes[0] || closes[1] || adErr == nil {
		t.Fatalf("closes %v, error %v", closes, adErr)
	}
	b := NewBannerAd(cx, "unit-b", BannerFrame{Left: 1, Top: 2, Width: 300})
	b.Show(nil)
	b.Hide()
	if h.ads[1].frame.Width != 300 || !h.ads[1].hidden {
		t.Fatalf("banner %+v", h.ads[1])
	}
	r.Destroy()
	h.ads[0].ev.close(true)
	var after error
	r.Show(func(err error) { after = err })
	app.Settle()
	if !h.ads[0].destroyed || len(closes) != 2 || after == nil {
		t.Fatalf("a destroyed ad: destroyed %v, closes %v, show %v", h.ads[0].destroyed, closes, after)
	}
}

func TestPaymentErrorsArePurchaseErrors(t *testing.T) {
	if err := paymentError("requestMidasPayment", 1, "cancel", true, false); !errors.Is(err, core.PurchaseCancelled) || !errors.Is(err, ErrCancelled) {
		t.Fatalf("cancelled = %v", err)
	}
	err := paymentError("requestGamePayment", -15001, "failed", false, false)
	var he *HostError
	if !errors.Is(err, core.PurchaseFailed) || !errors.As(err, &he) || he.Code != -15001 {
		t.Fatalf("failed = %v", err)
	}
	if err := paymentError("x", 0, "", false, true); !errors.Is(err, core.PurchasesUnavailable) || !errors.Is(err, ErrUnsupported) {
		t.Fatalf("unsupported = %v", err)
	}
	h := &fakeHost{payErr: paymentError("requestMidasPayment", -2, "cancel", true, false)}
	app, cx := start(t, allAPIs, h)
	var got error
	RequestPayment(cx, Payment{Params: map[string]any{"buyQuantity": 10}}, func(err error) { got = err })
	app.Settle()
	if !errors.Is(got, core.PurchaseCancelled) || len(h.paid) != 1 || h.paid[0].Params["buyQuantity"] != 10 {
		t.Fatalf("RequestPayment = %v, paid %+v", got, h.paid)
	}
}

func TestSubscribeAndGameClub(t *testing.T) {
	h := &fakeHost{statuses: map[string]SubscribeStatus{"t1": SubscribeAccept, "t2": SubscribeReject}}
	app, cx := start(t, allAPIs, h)
	var got map[string]SubscribeStatus
	RequestSubscribeMessage(cx, []string{"t1", "t2"}, func(m map[string]SubscribeStatus, _ error) { got = m })
	var none error
	RequestSubscribeMessage(cx, nil, func(_ map[string]SubscribeStatus, err error) { none = err })
	app.Settle()
	if !got["t1"].Accepted() || got["t2"].Accepted() || none == nil {
		t.Fatalf("subscribe = %v, empty %v", got, none)
	}
	if !SubscribeAcceptWithAlert.Accepted() || SubscribeFail.Accepted() {
		t.Fatal("Accepted")
	}
	b, err := NewGameClubButton(cx, GameClubOptions{Icon: "white", Width: 40, Height: 40})
	if err != nil {
		t.Fatal(err)
	}
	taps := 0
	b.OnTap(func() { taps++ })
	h.clubTap()
	app.Settle()
	b.Show()
	b.Destroy()
	b.Destroy()
	b.Hide()
	h.clubTap()
	app.Settle()
	if taps != 1 || h.club.shown != 1 || h.club.destroyed != 1 || h.club.hidden != 0 {
		t.Fatalf("game club: taps %d, %+v", taps, h.club)
	}
}

func TestRequestPaymentWithoutHostOrTestHook(t *testing.T) {
	// Even when MiniProgramPayment is advertised in the environment, calling RequestPayment without a platform host or bound nsgotest hook must return PurchasesUnavailable joined with ErrUnsupported.
	app, cx := start(t, allAPIs, nil)
	var got error
	calls := 0
	RequestPayment(cx, Payment{Params: map[string]any{"buyQuantity": 10}}, func(err error) {
		calls++
		got = err
	})
	app.Settle()
	if calls != 1 || !errors.Is(got, core.PurchasesUnavailable) || !errors.Is(got, ErrUnsupported) || !errors.Is(got, errors.ErrUnsupported) {
		t.Fatalf("RequestPayment without host/hook = %v (calls=%d), want PurchasesUnavailable + ErrUnsupported", got, calls)
	}
}

func TestNormalizePaymentError(t *testing.T) {
	if got := normalizePaymentError(nil); got != nil {
		t.Fatalf("nil = %v", got)
	}
	for _, err := range []error{ErrCancelled, core.PurchaseCancelled, errors.Join(core.PurchaseCancelled, ErrCancelled)} {
		got := normalizePaymentError(err)
		if !errors.Is(got, core.PurchaseCancelled) || !errors.Is(got, ErrCancelled) {
			t.Errorf("normalize(%v) = %v, want PurchaseCancelled + ErrCancelled", err, got)
		}
	}
	for _, err := range []error{ErrUnsupported, core.PurchasesUnavailable, errors.Join(core.PurchasesUnavailable, ErrUnsupported)} {
		got := normalizePaymentError(err)
		if !errors.Is(got, core.PurchasesUnavailable) || !errors.Is(got, ErrUnsupported) || !errors.Is(got, errors.ErrUnsupported) {
			t.Errorf("normalize(%v) = %v, want PurchasesUnavailable + ErrUnsupported", err, got)
		}
	}
	rawHost := &HostError{API: "requestMidasPayment", Code: -15009, Message: "spend cap"}
	for _, err := range []error{rawHost, fmt.Errorf("%w: %w", core.PurchaseFailed, rawHost)} {
		got := normalizePaymentError(err)
		if he, ok := errors.AsType[*HostError](got); !errors.Is(got, core.PurchaseFailed) || !ok || he.Code != -15009 || he.API != "requestMidasPayment" {
			t.Errorf("normalize(%v) = %v, want PurchaseFailed wrapping -15009 HostError", err, got)
		}
	}
	plain := errors.New("network timeout")
	got := normalizePaymentError(plain)
	if !errors.Is(got, core.PurchaseFailed) || !errors.Is(got, plain) {
		t.Errorf("normalize(plain) = %v, want PurchaseFailed wrapping plain", got)
	}
}
