package core_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/nsgotest"
)

var purchases = nsgotest.Environment(core.Environment{Purchases: true})

var (
	coins   = core.Product{ID: "coins.100", Type: core.ProductConsumable, Title: "100 coins", DisplayPrice: "¥160", Price: "160", CurrencyCode: "JPY"}
	monthly = core.Product{ID: "pro.monthly", Type: core.ProductAutoRenewable, Title: "Pro", DisplayPrice: "$4.99", Price: "4.99", CurrencyCode: "USD",
		Subscription: &core.Subscription{GroupID: "pro", Period: core.SubscriptionPeriod{Unit: core.PeriodMonth, Value: 1}}}
)

const token = "6F9619FF-8B86-D011-B42D-00C04FC964FF"

// scoped starts a view whose scope the test calls the services on.
func scoped(t *testing.T, opts ...nsgotest.Option) (*nsgotest.App, *core.Scope) {
	var scope *core.Scope
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		scope = cx
		return core.View{}
	}, opts...)
	return app, scope
}

func TestProductsAnswersWhatTheStoreSells(t *testing.T) {
	app, scope := scoped(t, purchases)
	app.Products = []core.Product{coins, monthly}
	var got []core.Product
	scope.Products([]string{"pro.monthly", "", "gone", "coins.100"}, func(p []core.Product, err error) {
		if err != nil {
			t.Error(err)
		}
		got = p
	})
	app.Settle()
	if len(got) != 2 || got[0].ID != "pro.monthly" || got[0].DisplayPrice != "$4.99" || got[0].Subscription.Period.Unit != core.PeriodMonth || got[1].ID != "coins.100" {
		t.Fatalf("products %+v", got)
	}
	if r := app.PurchaseRequests; len(r) != 1 || r[0].Action != nsgotest.PurchaseProducts || !slices.Equal(r[0].IDs, []string{"pro.monthly", "gone", "coins.100"}) {
		t.Fatalf("requests %+v", r)
	}
	called := false
	scope.Products(nil, func(p []core.Product, err error) { called = p == nil && err == nil })
	if !called || len(app.PurchaseRequests) != 1 {
		t.Fatalf("no IDs: answered %v, requests %d", called, len(app.PurchaseRequests))
	}
}

func TestPurchaseAnswersTheTransactionToFinish(t *testing.T) {
	app, scope := scoped(t, purchases)
	app.Products = []core.Product{coins, monthly}
	var got core.Transaction
	scope.Purchase("pro.monthly", core.PurchaseOptions{AccountToken: token}, func(tr core.Transaction, err error) {
		if err != nil {
			t.Error(err)
		}
		got = tr
	})
	app.Settle()
	if got.ID == "" || got.ProductID != "pro.monthly" || got.ProductType != core.ProductAutoRenewable || got.Signed == "" || got.ExpirationDate.Sub(got.PurchaseDate) < 28*24*60*60*1e9 {
		t.Fatalf("transaction %+v", got)
	}
	if r := app.PurchaseRequests[0]; r.Action != nsgotest.PurchaseBuy || r.AccountToken != "6f9619ff-8b86-d011-b42d-00c04fc964ff" || r.Quantity != 1 {
		t.Fatalf("request %+v", r)
	}
	if len(app.Unfinished) != 1 || len(app.Entitlements) != 1 {
		t.Fatalf("unfinished %v, entitlements %v", app.Unfinished, app.Entitlements)
	}
	var entitled []core.Transaction
	scope.CurrentEntitlements(func(tr []core.Transaction, err error) { entitled = tr })
	var finished, again error = errors.New("unanswered"), nil
	scope.FinishTransaction(got.ID, func(err error) { finished = err })
	scope.FinishTransaction(got.ID, func(err error) { again = err })
	app.Settle()
	if requests := app.PurchaseRequests; len(requests) != 4 ||
		requests[1].Action != nsgotest.PurchaseEntitlements ||
		requests[2].Action != nsgotest.PurchaseFinish || requests[2].Transaction != got.ID ||
		requests[3].Action != nsgotest.PurchaseFinish || requests[3].Transaction != got.ID {
		t.Fatalf("requests %+v", requests)
	}
	if len(entitled) != 1 || entitled[0].ID != got.ID {
		t.Fatalf("entitlements %+v", entitled)
	}
	if finished != nil || !errors.Is(again, core.PurchaseNotFound) || len(app.Unfinished) != 0 || !slices.Equal(app.Finished, []string{got.ID}) {
		t.Fatalf("finish %v, again %v, unfinished %v", finished, again, app.Unfinished)
	}
}

// A cancel and a purchase waiting for approval are told apart from a failure, which carries the store's words.
func TestPurchaseTellsItsOutcomesApart(t *testing.T) {
	app, scope := scoped(t, purchases)
	app.Products = []core.Product{coins}
	var errs []error
	record := func(tr core.Transaction, err error) {
		if tr != (core.Transaction{}) {
			t.Errorf("a transaction with %v: %+v", err, tr)
		}
		errs = append(errs, err)
	}
	for _, answer := range []error{core.PurchaseCancelled, core.PurchasePending, errors.New("no network")} {
		app.PurchaseAnswer = func(nsgotest.PurchaseRequest) (core.Transaction, error) { return core.Transaction{}, answer }
		scope.Purchase("coins.100", core.PurchaseOptions{Quantity: 3}, record)
		app.Settle()
	}
	app.PurchaseAnswer = nil
	scope.Purchase("gone", core.PurchaseOptions{}, record)
	scope.Purchase("coins.100", core.PurchaseOptions{AccountToken: "user-7"}, record)
	scope.Purchase("", core.PurchaseOptions{}, record)
	app.Settle()
	want := []error{core.PurchaseCancelled, core.PurchasePending, core.PurchaseFailed, core.PurchaseFailed, core.PurchaseFailed, core.PurchaseFailed}
	if len(errs) != len(want) {
		t.Fatalf("answers %v", errs)
	}
	for i, err := range errs {
		if !errors.Is(err, want[i]) {
			t.Errorf("answer %d: %v, want %v", i, err, want[i])
		}
	}
	if errs[2].Error() != "nsgo: purchase: failed: no network" {
		t.Errorf("a failure says %q", errs[2])
	}
	if errors.Is(errs[0], core.PurchaseFailed) || errors.Is(errs[1], core.PurchaseFailed) {
		t.Errorf("a cancel or a pending purchase fails: %v", errs[:2])
	}
	// The token that is no UUID and the empty product never reach the store.
	if n := len(app.PurchaseRequests); n != 4 || app.PurchaseRequests[0].Quantity != 3 {
		t.Fatalf("requests %+v", app.PurchaseRequests)
	}
	if len(app.Unfinished) != 0 {
		t.Fatalf("unfinished %v", app.Unfinished)
	}
}

func TestPurchaseSendsAPromotionalOffer(t *testing.T) {
	app, scope := scoped(t, purchases)
	app.Products = []core.Product{monthly}
	offer := &core.PromotionalOffer{ID: "winback", KeyID: "KEY1", Nonce: token, Signature: []byte{1, 2}, Timestamp: 1767225600000}
	scope.Purchase("pro.monthly", core.PurchaseOptions{Offer: offer}, nil)
	var err error
	scope.Purchase("pro.monthly", core.PurchaseOptions{Offer: &core.PromotionalOffer{ID: "winback"}}, func(_ core.Transaction, e error) { err = e })
	app.Settle()
	if len(app.PurchaseRequests) != 1 {
		t.Fatalf("requests %+v", app.PurchaseRequests)
	}
	offer.Signature[0] = 9
	if o := app.PurchaseRequests[0].Offer; o == nil || o.ID != "winback" || o.Nonce != "6f9619ff-8b86-d011-b42d-00c04fc964ff" || !slices.Equal(o.Signature, []byte{1, 2}) {
		t.Fatalf("offer %+v", o)
	}
	if offer.Nonce != token {
		t.Error("the app's offer was changed")
	}
	if !errors.Is(err, core.PurchaseFailed) {
		t.Fatalf("an offer without a nonce: %v", err)
	}
}

// Updates that come before any handler, as an unfinished transaction does at launch, go to the first one.
func TestPurchaseUpdatesKeptForTheFirstHandler(t *testing.T) {
	approved := core.Transaction{ID: "7", ProductID: "coins.100", ProductType: core.ProductConsumable}
	var scope *core.Scope
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		scope = cx
		return core.View{}
	}, purchases, nsgotest.UnfinishedTransactions(approved))
	app.Products = []core.Product{coins}
	var heard, second []string
	scope.OnPurchaseUpdate(func(tr core.Transaction) { heard = append(heard, tr.ID) })
	app.Settle()
	if !slices.Equal(heard, []string{"7"}) {
		t.Fatalf("heard %v at launch", heard)
	}
	scope.OnPurchaseUpdate(func(tr core.Transaction) { second = append(second, tr.ID) })
	app.UpdatePurchase(core.Transaction{ID: "8", ProductID: "coins.100"})
	if !slices.Equal(heard, []string{"7", "8"}) || !slices.Equal(second, []string{"8"}) {
		t.Fatalf("heard %v and %v", heard, second)
	}
	if len(app.Unfinished) != 2 || app.Unfinished[1].ProductType != core.ProductConsumable || len(app.Entitlements) != 0 {
		t.Fatalf("unfinished %+v, entitlements %+v", app.Unfinished, app.Entitlements)
	}
}

func TestSyncPurchases(t *testing.T) {
	app, scope := scoped(t, purchases)
	var errs []error
	scope.SyncPurchases(func(err error) { errs = append(errs, err) })
	app.Settle()
	app.SyncAnswer = core.PurchaseCancelled
	scope.SyncPurchases(func(err error) { errs = append(errs, err) })
	app.Settle()
	if len(errs) != 2 || errs[0] != nil || !errors.Is(errs[1], core.PurchaseCancelled) {
		t.Fatalf("answers %v", errs)
	}
	if requests := app.PurchaseRequests; len(requests) != 2 ||
		requests[0].Action != nsgotest.PurchaseSync || requests[1].Action != nsgotest.PurchaseSync {
		t.Fatalf("requests %+v", requests)
	}
}

func TestManageSubscriptionsAndRefund(t *testing.T) {
	app, scope := scoped(t, purchases)
	var manageErr error
	scope.ManageSubscriptions(func(err error) { manageErr = err })
	var status core.RefundStatus
	var refundErr error
	scope.RequestRefund("42", func(s core.RefundStatus, err error) { status, refundErr = s, err })
	app.Settle()
	if manageErr != nil || refundErr != nil || status != core.RefundSuccess {
		t.Fatalf("manage=%v refund=%v/%v", manageErr, status, refundErr)
	}
	if len(app.PurchaseRequests) != 2 || app.PurchaseRequests[0].Action != nsgotest.PurchaseManageSubscriptions || app.PurchaseRequests[1].Action != nsgotest.PurchaseRefund || app.PurchaseRequests[1].Transaction != "42" {
		t.Fatalf("requests %+v", app.PurchaseRequests)
	}
	app.ManageSubscriptionsError = core.PurchaseCancelled
	var cancelled error
	scope.ManageSubscriptions(func(err error) { cancelled = err })
	app.RefundStatus = core.RefundCancelled
	var cancelledStatus core.RefundStatus
	var cancelledRefundErr error
	scope.RequestRefund("42", func(s core.RefundStatus, err error) { cancelledStatus, cancelledRefundErr = s, err })
	app.Settle()
	if !errors.Is(cancelled, core.PurchaseCancelled) {
		t.Fatalf("cancelled manage error %v", cancelled)
	}
	if cancelledRefundErr != nil || cancelledStatus != core.RefundCancelled {
		t.Fatalf("cancelled refund=%q/%v", cancelledStatus, cancelledRefundErr)
	}
	app.ManageSubscriptionsError = errors.New("could not open subscriptions")
	var manageFailed error
	scope.ManageSubscriptions(func(err error) { manageFailed = err })
	app.RefundError = errors.New("duplicate request")
	var failedStatus core.RefundStatus
	var failedRefundErr error
	scope.RequestRefund("42", func(s core.RefundStatus, err error) { failedStatus, failedRefundErr = s, err })
	var emptyIDStatus core.RefundStatus
	var emptyIDErr error
	scope.RequestRefund("", func(s core.RefundStatus, err error) { emptyIDStatus, emptyIDErr = s, err })
	app.Settle()
	if !errors.Is(manageFailed, core.PurchaseFailed) || manageFailed.Error() != "nsgo: purchase: failed: could not open subscriptions" {
		t.Fatalf("failed manage error %v", manageFailed)
	}
	if failedStatus != "" || !errors.Is(failedRefundErr, core.PurchaseFailed) || failedRefundErr.Error() != "nsgo: purchase: failed: duplicate request" {
		t.Fatalf("failed refund=%q/%v", failedStatus, failedRefundErr)
	}
	// An empty transaction ID fails locally without reaching the store.
	if emptyIDStatus != "" || !errors.Is(emptyIDErr, core.PurchaseFailed) || len(app.PurchaseRequests) != 6 {
		t.Fatalf("empty transaction refund=%q/%v, requests=%d", emptyIDStatus, emptyIDErr, len(app.PurchaseRequests))
	}
}

func TestPurchasesUnavailableWithoutAStore(t *testing.T) {
	app, scope := scoped(t)
	app.Products = []core.Product{coins}
	var errs []error
	scope.Products([]string{"coins.100"}, func(_ []core.Product, err error) { errs = append(errs, err) })
	scope.Purchase("coins.100", core.PurchaseOptions{}, func(_ core.Transaction, err error) { errs = append(errs, err) })
	scope.FinishTransaction("1", func(err error) { errs = append(errs, err) })
	scope.CurrentEntitlements(func(_ []core.Transaction, err error) { errs = append(errs, err) })
	scope.SyncPurchases(func(err error) { errs = append(errs, err) })
	scope.ManageSubscriptions(func(err error) { errs = append(errs, err) })
	scope.RequestRefund("42", func(_ core.RefundStatus, err error) { errs = append(errs, err) })
	scope.SubscriptionStatus("pro", func(_ []core.SubscriptionStatus, err error) { errs = append(errs, err) })
	app.Settle()
	if len(errs) != 8 || len(app.PurchaseRequests) != 0 {
		t.Fatalf("answers %v, requests %v", errs, app.PurchaseRequests)
	}
	for _, err := range errs {
		if !errors.Is(err, core.PurchasesUnavailable) {
			t.Errorf("answer %v", err)
		}
	}
}

func TestPurchasesHeldToAccess(t *testing.T) {
	var scope *core.Scope
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		scope = cx
		cx.ProvideAccess(denyAll{})
		return core.View{}
	}, purchases)
	app.Products = []core.Product{coins}
	var errs []error
	scope.Products([]string{"coins.100"}, func(_ []core.Product, err error) { errs = append(errs, err) })
	scope.Purchase("coins.100", core.PurchaseOptions{}, func(_ core.Transaction, err error) { errs = append(errs, err) })
	scope.FinishTransaction("1", func(err error) { errs = append(errs, err) })
	scope.CurrentEntitlements(func(_ []core.Transaction, err error) { errs = append(errs, err) })
	scope.SyncPurchases(func(err error) { errs = append(errs, err) })
	scope.ManageSubscriptions(func(err error) { errs = append(errs, err) })
	scope.RequestRefund("42", func(_ core.RefundStatus, err error) { errs = append(errs, err) })
	scope.SubscriptionStatus("pro", func(_ []core.SubscriptionStatus, err error) { errs = append(errs, err) })
	heard := false
	scope.OnPurchaseUpdate(func(core.Transaction) { heard = true })
	app.UpdatePurchase(core.Transaction{ID: "9", ProductID: "coins.100"})
	if len(errs) != 8 || len(app.PurchaseRequests) != 0 || heard {
		t.Fatalf("answers %v, requests %v, heard %v", errs, app.PurchaseRequests, heard)
	}
	for _, err := range errs {
		if core.ErrorCode(err) != core.CodeAccessDenied {
			t.Errorf("refused answer %v", err)
		}
	}
}

func TestUnverifiedEntitlementsAndUpdates(t *testing.T) {
	unverified := core.Transaction{
		ID:          "100",
		ProductID:   "pro.monthly",
		ProductType: core.ProductAutoRenewable,
		Signed:      "forged.jws.payload",
		Verified:    false,
	}
	verified := core.Transaction{
		ID:          "101",
		ProductID:   "pro.yearly",
		ProductType: core.ProductAutoRenewable,
		Signed:      "valid.jws.payload",
		Verified:    true,
	}
	app, scope := scoped(t, purchases, nsgotest.Entitlements(unverified, verified))
	var got []core.Transaction
	scope.CurrentEntitlements(func(txs []core.Transaction, err error) {
		if err != nil {
			t.Error(err)
		}
		got = txs
	})
	var updates []core.Transaction
	scope.OnPurchaseUpdate(func(tr core.Transaction) { updates = append(updates, tr) })
	app.Settle()
	if len(got) != 2 || got[0].ID != "100" || got[0].Verified || got[0].Signed != "forged.jws.payload" || got[1].ID != "101" || !got[1].Verified {
		t.Fatalf("entitlements %+v", got)
	}
	app.UpdatePurchase(core.Transaction{
		ID:          "102",
		ProductID:   "pro.monthly",
		ProductType: core.ProductAutoRenewable,
		Signed:      "unverified.update.jws",
		Verified:    false,
	})
	if len(updates) != 1 || updates[0].ID != "102" || updates[0].Verified || updates[0].Signed != "unverified.update.jws" {
		t.Fatalf("updates %+v", updates)
	}
}

func TestSubscriptionStatusAndTransactionOffer(t *testing.T) {
	expires := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	graceEnd := time.Date(2026, 2, 16, 0, 0, 0, 0, time.UTC)
	introTx := core.Transaction{
		ID:             "301",
		OriginalID:     "300",
		ProductID:      "pro.monthly",
		ProductType:    core.ProductAutoRenewable,
		PurchaseDate:   time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		ExpirationDate: expires,
		Offer: &core.TransactionOffer{
			Type:        core.OfferIntroductory,
			PaymentMode: core.OfferFreeTrial,
		},
		Signed:   "jws.tx.301",
		Verified: true,
	}
	cancelledActive := core.SubscriptionStatus{
		State:             core.RenewalSubscribed,
		WillAutoRenew:     false,
		RenewsToProductID: "pro.monthly",
		ExpirationReason:  "autoRenewDisabled",
		Transaction:       introTx,
		SignedRenewalInfo: "jws.rn.301",
		Verified:          true,
	}
	billingRetry := core.SubscriptionStatus{
		State:             core.RenewalInBillingRetry,
		WillAutoRenew:     true,
		RenewsToProductID: "pro.monthly",
		GracePeriodEnd:    graceEnd,
		Transaction: core.Transaction{
			ID:             "302",
			ProductID:      "pro.monthly",
			ProductType:    core.ProductAutoRenewable,
			ExpirationDate: expires,
			Signed:         "jws.tx.302",
			Verified:       true,
		},
		SignedRenewalInfo: "jws.rn.302",
		Verified:          true,
	}

	app, scope := scoped(t, purchases,
		nsgotest.Entitlements(introTx),
		nsgotest.SubscriptionStatuses("pro", cancelledActive, billingRetry),
	)

	var entitled []core.Transaction
	scope.CurrentEntitlements(func(txs []core.Transaction, err error) {
		if err != nil {
			t.Error(err)
		}
		entitled = txs
	})
	var statuses []core.SubscriptionStatus
	scope.SubscriptionStatus("pro", func(s []core.SubscriptionStatus, err error) {
		if err != nil {
			t.Error(err)
		}
		statuses = s
	})
	var emptyErr error
	scope.SubscriptionStatus("", func(_ []core.SubscriptionStatus, err error) { emptyErr = err })
	app.Settle()

	if len(entitled) != 1 || entitled[0].Offer == nil || entitled[0].Offer.Type != core.OfferIntroductory || entitled[0].Offer.PaymentMode != core.OfferFreeTrial {
		t.Fatalf("entitled %+v", entitled)
	}
	if len(statuses) != 2 {
		t.Fatalf("statuses %+v", statuses)
	}
	if statuses[0].State != core.RenewalSubscribed || statuses[0].WillAutoRenew || statuses[0].SignedRenewalInfo != "jws.rn.301" || !statuses[0].Verified ||
		statuses[0].Transaction.Offer == nil || statuses[0].Transaction.Offer.Type != core.OfferIntroductory || statuses[0].Transaction.Offer.PaymentMode != core.OfferFreeTrial {
		t.Errorf("cancelledActive %+v", statuses[0])
	}
	if statuses[1].State != core.RenewalInBillingRetry || !statuses[1].WillAutoRenew || !statuses[1].GracePeriodEnd.Equal(graceEnd) || statuses[1].SignedRenewalInfo != "jws.rn.302" {
		t.Errorf("billingRetry %+v", statuses[1])
	}
	if !errors.Is(emptyErr, core.PurchaseFailed) {
		t.Fatalf("empty groupID err %v", emptyErr)
	}
	// Empty groupID must fail locally without reaching the store.
	if len(app.PurchaseRequests) != 2 || app.PurchaseRequests[1].Action != nsgotest.PurchaseSubscriptionStatus || app.PurchaseRequests[1].GroupID != "pro" {
		t.Fatalf("requests %+v", app.PurchaseRequests)
	}

	app.SubscriptionStatusError = errors.New("store offline")
	var statusErr error
	scope.SubscriptionStatus("pro", func(_ []core.SubscriptionStatus, err error) { statusErr = err })
	app.Settle()
	if !errors.Is(statusErr, core.PurchaseFailed) || statusErr.Error() != "nsgo: purchase: failed: store offline" {
		t.Fatalf("statusErr %v", statusErr)
	}
}
