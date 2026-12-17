package trading212

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Alexis-Marcel/fundarr/internal/source"
	"github.com/Alexis-Marcel/fundarr/pkg/model"
	"github.com/shopspring/decimal"
)

// Fixtures shaped like the documented responses (docs.trading212.com/api).

const summaryJSON = `{"id":123456,"currency":"EUR","totalValue":1871.75,
 "cash":{"availableToTrade":200,"inPies":50,"reservedForOrders":21.75},
 "investments":{"currentValue":1600,"realizedProfitLoss":0.15,"totalCost":780.5,"unrealizedProfitLoss":819.5}}`

const positionsJSON = `[
 {"averagePricePaid":93.5,"currentPrice":160,"quantity":3,"quantityAvailableForTrading":3,"quantityInPies":0,"createdAt":"2025-03-03T10:00:00Z",
  "instrument":{"ticker":"AAPL_US_EQ","isin":"US0378331005","name":"Apple","currency":"USD"},
  "walletImpact":{"currency":"EUR","currentValue":440,"fxImpact":null,"totalCost":280.5,"unrealizedProfitLoss":159.5}},
 {"averagePricePaid":50,"currentPrice":116,"quantity":10,"quantityAvailableForTrading":8,"quantityInPies":2,"createdAt":"2025-03-04T10:00:00Z",
  "instrument":{"ticker":"VUSAl_EQ","isin":"IE00B3XXRP09","name":"Vanguard S&P 500","currency":"EUR"},
  "walletImpact":{"currency":"EUR","currentValue":1160,"fxImpact":null,"totalCost":500,"unrealizedProfitLoss":660}}
]`

func fill(id, side, typ, ticker, isin, qty, price, at, net, taxes string) string {
	return fmt.Sprintf(`{"order":{"id":%s,"ticker":%q,"side":%q,"status":"FILLED","type":"MARKET","strategy":"QUANTITY","createdAt":%q,
  "quantity":%s,"filledQuantity":%s,"instrument":{"ticker":%q,"isin":%q,"name":"","currency":"USD"}},
 "fill":{"id":%s,"price":%s,"quantity":%s,"filledAt":%q,"tradingMethod":"TOTV","type":%q,
  "walletImpact":{"currency":"EUR","fxRate":1.08,"netValue":%s,"realisedProfitLoss":0,"taxes":[%s]}}}`,
		id, ticker, side, at, qty, qty, ticker, isin, id, price, qty, at, typ, net, taxes)
}

var orderPages = []string{
	`{"items":[` +
		fill("4", "BUY", "STOCK_SPLIT", "AAPL_US_EQ", "US0378331005", "2", "0", "2025-06-10T00:00:00Z", "0", "") + `,` +
		fill("3", "SELL", "TRADE", "AAPL_US_EQ", "US0378331005", "-1", "162", "2025-05-02T14:00:00Z", "150",
			`{"name":"FINRA_FEE","quantity":0.15,"currency":"EUR","chargedAt":"2025-05-02T14:00:00Z"}`) +
		`],"nextPagePath":"/api/v0/equity/history/orders?limit=50&cursor=3"}`,
	`{"items":[` +
		fill("2", "BUY", "TRADE", "VUSAl_EQ", "IE00B3XXRP09", "10", "50", "2025-03-04T10:00:00Z", "-500", "") + `,` +
		fill("1", "BUY", "TRADE", "AAPL_US_EQ", "US0378331005", "2", "151.2", "2025-03-03T10:00:00Z", "-280.5",
			`{"name":"CURRENCY_CONVERSION_FEE","quantity":0.5,"currency":"EUR","chargedAt":"2025-03-03T10:00:00Z"}`) +
		`],"nextPagePath":null}`,
}

const dividendsJSON = `{"items":[{"ticker":"VUSAl_EQ","reference":"div-1","quantity":10,"amount":3.2,"amountInEuro":3.2,
 "grossAmountPerShare":0.32,"currency":"EUR","tickerCurrency":"EUR","type":"ORDINARY","paidOn":"2025-06-25T00:00:00Z",
 "instrument":{"ticker":"VUSAl_EQ","isin":"IE00B3XXRP09","name":"Vanguard S&P 500","currency":"EUR"}}],"nextPagePath":null}`

const transactionsJSON = `{"items":[
 {"type":"FEE","amount":-2,"currency":"EUR","reference":"t-4","dateTime":"2025-07-01T09:00:00Z"},
 {"type":"WITHDRAW","amount":-100,"currency":"EUR","reference":"t-3","dateTime":"2025-06-30T09:00:00Z"},
 {"type":"INTEREST_ON_FREE_CASH","amount":1.05,"currency":"EUR","reference":"t-2","dateTime":"2025-06-01T00:00:00Z"},
 {"type":"DEPOSIT","amount":1000,"currency":"EUR","reference":"t-1","dateTime":"2025-03-01T09:00:00Z"}
],"nextPagePath":null}`

type fake struct {
	t     *testing.T
	srv   *httptest.Server
	mu    sync.Mutex
	calls []string
	limit int // dividends answer 429 this many times first
}

func newFake(t *testing.T) *fake {
	f := &fake{t: t}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("key:secret"))
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.calls = append(f.calls, r.URL.RequestURI())
		f.mu.Unlock()
		if r.Method != http.MethodGet {
			t.Errorf("%s %s: only reads are allowed", r.Method, r.URL)
		}
		if r.Header.Get("Authorization") != want {
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/api/v0/equity/account/summary":
			fmt.Fprint(w, summaryJSON)
		case "/api/v0/equity/positions":
			fmt.Fprint(w, positionsJSON)
		case "/api/v0/equity/history/orders":
			if r.URL.Query().Get("cursor") == "3" {
				fmt.Fprint(w, orderPages[1])
			} else {
				fmt.Fprint(w, orderPages[0])
			}
		case "/api/v0/equity/history/dividends":
			f.mu.Lock()
			limited := f.limit > 0
			f.limit--
			f.mu.Unlock()
			if limited {
				w.Header().Set("x-ratelimit-reset", "7")
				w.WriteHeader(429)
				return
			}
			fmt.Fprint(w, dividendsJSON)
		case "/api/v0/equity/history/transactions":
			fmt.Fprint(w, transactionsJSON)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) source(t *testing.T, secret string) (*Source, *[]time.Duration) {
	src, err := New(source.Config{Values: map[string]string{"api_key": "key", "api_secret": secret, "base_url": f.srv.URL + "/api/v0"}})
	if err != nil {
		t.Fatal(err)
	}
	s := src.(*Source)
	var slept []time.Duration
	s.c.sleep = func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }
	return s, &slept
}

func collect(t *testing.T, s *Source, since time.Time) []model.Activity {
	t.Helper()
	var acts []model.Activity
	err := s.Activities(context.Background(), source.Fetch{Since: since, Emit: func(a model.Activity) error {
		acts = append(acts, a)
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	return acts
}

func TestHistoryReconciles(t *testing.T) {
	f := newFake(t)
	f.limit = 1
	s, slept := f.source(t, "secret")
	acts := collect(t, s, time.Time{})

	byID := map[string]model.Activity{}
	for _, a := range acts {
		if _, dup := byID[a.NativeID]; dup {
			t.Fatalf("native id %s twice", a.NativeID)
		}
		if a.Time.IsZero() || a.Time.Location() != time.UTC {
			t.Fatalf("%s: time %v", a.NativeID, a.Time)
		}
		byID[a.NativeID] = a
	}
	if len(acts) != 9 {
		t.Fatalf("%d activities: %+v", len(acts), acts)
	}
	buy := byID["fill:1"]
	if buy.Type != model.Trade || buy.Side != model.Buy || buy.Base.Asset.ISIN != "US0378331005" || buy.Base.Asset.Symbol != "AAPL" ||
		!buy.Quote.Qty.Equal(decimal.RequireFromString("280")) || buy.Fee == nil || !buy.Fee.Qty.Equal(decimal.RequireFromString("0.5")) {
		t.Fatalf("buy %+v", buy)
	}
	sell := byID["fill:3"]
	if sell.Side != model.Sell || !sell.Base.Qty.Equal(decimal.NewFromInt(1)) || !sell.Quote.Qty.Equal(decimal.RequireFromString("150.15")) {
		t.Fatalf("sell %+v", sell)
	}
	if split := byID["fill:4"]; split.Type != model.Reward || !split.Base.Qty.Equal(decimal.NewFromInt(2)) {
		t.Fatalf("split %+v", split)
	}
	if d := byID["dividend:div-1"]; d.Type != model.Dividend || d.Quote == nil || d.Quote.Asset.ISIN != "IE00B3XXRP09" {
		t.Fatalf("dividend %+v", d)
	}
	for id, typ := range map[string]model.Type{"tx:t-1": model.Deposit, "tx:t-2": model.Interest, "tx:t-3": model.Withdrawal, "tx:t-4": model.Fee} {
		if byID[id].Type != typ {
			t.Fatalf("%s: %+v", id, byID[id])
		}
	}

	bal, err := s.Balances(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(bal) != 3 {
		t.Fatalf("balances %+v", bal)
	}
	if gaps := model.Reconcile(acts, bal, decimal.Zero); len(gaps) != 0 {
		t.Fatalf("history does not add up to balances: %+v", gaps)
	}

	// The 429 waited what x-ratelimit-reset said.
	found := false
	for _, d := range *slept {
		found = found || d == 7*time.Second
	}
	if !found {
		t.Fatalf("slept %v, want a 7s wait after the 429", *slept)
	}
	// Both order pages were read, the second through nextPagePath.
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, "/api/v0/equity/history/orders") {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("orders read %d times: %v", n, f.calls)
	}
}

// A later sync stops paging once a page is older than the overlap, and
// asks transactions from that time.
func TestIncremental(t *testing.T) {
	f := newFake(t)
	s, _ := f.source(t, "secret")
	acts := collect(t, s, time.Date(2025, 6, 20, 0, 0, 0, 0, time.UTC))
	for _, a := range acts {
		if a.Time.Before(time.Date(2025, 6, 13, 0, 0, 0, 0, time.UTC)) {
			t.Fatalf("emitted %s from %v", a.NativeID, a.Time)
		}
	}
	for _, c := range f.calls {
		if strings.Contains(c, "cursor=3") {
			t.Fatalf("read an older page: %v", f.calls)
		}
		if strings.HasPrefix(c, "/api/v0/equity/history/transactions") && !strings.Contains(c, "time=2025-06-13T00%3A00%3A00Z") {
			t.Fatalf("transactions without time: %s", c)
		}
	}
}

func TestRefusedKey(t *testing.T) {
	f := newFake(t)
	s, _ := f.source(t, "wrong")
	err := s.Test(context.Background())
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("err %v", err)
	}
}

func TestPace(t *testing.T) {
	f := newFake(t)
	s, slept := f.source(t, "secret")
	now := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	s.c.now = func() time.Time { return now }
	for range 3 {
		if err := s.c.throttle(context.Background(), "/equity/history/orders"); err != nil {
			t.Fatal(err)
		}
	}
	if len(*slept) != 2 || (*slept)[0] != 3*time.Second || (*slept)[1] != 6*time.Second {
		t.Fatalf("slept %v", *slept)
	}
}
