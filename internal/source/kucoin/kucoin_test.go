package kucoin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Alexis-Marcel/fundarr/internal/source"
	"github.com/Alexis-Marcel/fundarr/pkg/model"
	"github.com/shopspring/decimal"
)

const (
	testKey    = "kc-key"
	testSecret = "kc-secret"
	testPass   = "kc-pass"
)

// KuCoin's rule: base64(HMAC-SHA256(secret, timestamp+METHOD+endpoint+body)).
// Computed independently with
// printf '1700000000000GET/api/v1/accounts?currency=BTC' | openssl dgst -sha256 -hmac kc-secret -binary | base64
func TestSign(t *testing.T) {
	got := sign([]byte(testSecret), "1700000000000GET/api/v1/accounts?currency=BTC")
	want := "S4U/wYp+E6ZWaS3D1m/VAQYx1bxBDMwSMjSsPwSEi/0="
	if got != want {
		t.Fatalf("sign = %s, want %s", got, want)
	}
}

// ---- fake KuCoin

type fake struct {
	t       *testing.T
	srv     *httptest.Server
	mu      sync.Mutex
	ledger  []map[string]any
	deps    []map[string]any
	wds     []map[string]any
	accts   []map[string]any
	perm    string
	calls   map[string][]url.Values
	limited int // answer this many ledger calls with a rate limit first
}

func newFake(t *testing.T) *fake {
	f := &fake{t: t, calls: map[string][]url.Values{}, perm: "General"}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(status int, code string, data any) {
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]any{"code": code, "data": data, "msg": ""})
	}
	ts := r.Header.Get("KC-API-TIMESTAMP")
	endpoint := r.URL.Path
	if r.URL.RawQuery != "" {
		endpoint += "?" + r.URL.RawQuery
	}
	switch {
	case r.Header.Get("KC-API-KEY") != testKey:
		reply(401, "400003", nil)
		return
	case r.Header.Get("KC-API-PASSPHRASE") != sign([]byte(testSecret), testPass):
		reply(401, "400004", nil)
		return
	case r.Header.Get("KC-API-KEY-VERSION") != "3":
		reply(401, "400009", nil)
		return
	case r.Header.Get("KC-API-SIGN") != sign([]byte(testSecret), ts+r.Method+endpoint):
		reply(401, "400005", nil)
		return
	}
	q := r.URL.Query()
	f.calls[r.URL.Path] = append(f.calls[r.URL.Path], q)
	num := func(k string) int64 { n, _ := strconv.ParseInt(q.Get(k), 10, 64); return n }
	pageOf := func(items []map[string]any, size int) map[string]any {
		page := int(max(num("currentPage"), 1))
		total := len(items)
		pages := (total + size - 1) / size
		lo, hi := min((page-1)*size, total), min(page*size, total)
		return map[string]any{"currentPage": page, "pageSize": size, "totalNum": total, "totalPage": pages, "items": items[lo:hi]}
	}
	inRange := func(list []map[string]any) []map[string]any {
		var out []map[string]any
		for _, e := range list {
			at := e["createdAt"].(int64)
			if at >= num("startAt") && at <= num("endAt") && (q.Get("currency") == "" || q.Get("currency") == e["currency"]) {
				out = append(out, e)
			}
		}
		sort.SliceStable(out, func(i, j int) bool { return out[i]["createdAt"].(int64) > out[j]["createdAt"].(int64) })
		return out
	}
	switch r.URL.Path {
	case "/api/v1/user/api-key":
		reply(200, "200000", map[string]any{"remark": "fundarr", "apiKey": "kc-k***", "apiVersion": 3, "permission": f.perm,
			"createdAt": 1700000000000, "uid": 1, "isMaster": true})
	case "/api/v1/accounts":
		reply(200, "200000", f.accts)
	case "/api/v1/accounts/ledgers":
		if end, start := num("endAt"), num("startAt"); end-start >= int64(window/time.Millisecond) {
			f.t.Errorf("ledger window too long: %d → %d", start, end)
		}
		if f.limited > 0 {
			f.limited--
			w.Header().Set("gw-ratelimit-reset", "1500")
			reply(429, "429000", nil)
			return
		}
		size := int(num("pageSize"))
		if size > 500 {
			f.t.Errorf("pageSize %d", size)
		}
		reply(200, "200000", pageOf(inRange(f.ledger), size))
	case "/api/v1/deposits":
		reply(200, "200000", pageOf(inRange(f.deps), int(num("pageSize"))))
	case "/api/v1/withdrawals":
		reply(200, "200000", pageOf(inRange(f.wds), int(num("pageSize"))))
	default:
		reply(404, "404000", nil)
	}
}

var t0 = time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

func at(h int) time.Time { return t0.Add(time.Duration(h) * time.Hour) }

// add records a ledger entry; ctx is the trade context ("" for none).
func (f *fake) add(id, ccy, amount, fee, acct, biz, dir string, when time.Time, ctx string) {
	f.ledger = append(f.ledger, map[string]any{"id": id, "currency": ccy, "amount": amount, "fee": fee, "balance": "0",
		"accountType": acct, "bizType": biz, "direction": dir, "createdAt": when.UnixMilli(), "context": ctx})
}

func tradeCtx(order, trade string) string {
	return fmt.Sprintf(`{"symbol":"BTC-USDT","orderId":"%s","tradeId":"%s"}`, order, trade)
}

// scenario wires a consistent account: replaying everything must give the
// balances.
func scenario(f *fake) {
	f.add("L01", "USDT", "1000", "0", "MAIN", "Deposit", "in", at(0), "")
	f.add("L02", "BTC", "0.1", "0", "MAIN", "DEPOSIT", "in", at(1), "")
	// Moves between own accounts: not activities.
	f.add("L03", "USDT", "600", "0", "MAIN", "Transfer", "out", at(2), "")
	f.add("L04", "USDT", "600", "0", "TRADE", "Transfer", "in", at(2), "")
	// Buy 0.01 BTC for 500 USDT, fee 0.5 USDT counted in the USDT record.
	f.add("L05", "USDT", "500.5", "0.5", "TRADE", "Exchange", "out", at(30), tradeCtx("O1", "T1"))
	f.add("L06", "BTC", "0.01", "0", "TRADE", "Exchange", "in", at(30), tradeCtx("O1", "T1"))
	// Sell 0.005 BTC for 300 USDT, fee 0.3 USDT on the USDT received; the
	// context comes as an object this time.
	f.add("L07", "BTC", "0.005", "0", "TRADE", "TRADE_EXCHANGE", "out", at(55), "")
	f.ledger[len(f.ledger)-1]["context"] = map[string]any{"orderId": "O2", "tradeId": "T2", "symbol": "BTC-USDT"}
	f.add("L08", "USDT", "299.7", "0.3", "TRADE", "TRADE_EXCHANGE", "in", at(55), "")
	f.ledger[len(f.ledger)-1]["context"] = map[string]any{"orderId": "O2", "tradeId": "T2", "symbol": "BTC-USDT"}
	// Rewards, a staking subscription (internal), a referral bonus.
	f.add("L09", "KCS", "0.25", "0", "MAIN", "KuCoin Bonus", "in", at(60), "")
	f.add("L10", "USDT", "50", "0", "MAIN", "Staking", "out", at(61), "")
	f.add("L11", "USDT", "50", "0", "MAIN", "Staking", "in", at(62), "")
	f.add("L12", "USDT", "0.12", "0", "MAIN", "Staking Profits", "in", at(62), "")
	// Withdrawal of 0.05 BTC with a 0.0005 fee counted in the record.
	f.add("L13", "BTC", "0.0505", "0.0005", "MAIN", "Withdrawal", "out", at(80), "")
	// Sent to a sub-account: leaves this account.
	f.add("L14", "USDT", "100", "0", "MAIN", "Sub Account Transfer", "out", at(90), "")

	f.deps = []map[string]any{
		{"currency": "BTC", "chain": "btc", "status": "SUCCESS", "address": "bc1qdeposit", "amount": "0.1", "fee": "0",
			"walletTxId": "aaaa1111@0", "isInner": false, "createdAt": at(1).Add(-20 * time.Minute).UnixMilli(), "updatedAt": at(1).UnixMilli()},
		{"currency": "USDT", "chain": "trx", "status": "SUCCESS", "address": "TDeposit", "amount": "1000", "fee": "0",
			"walletTxId": "bbbb2222", "isInner": false, "createdAt": at(0).UnixMilli(), "updatedAt": at(0).UnixMilli()},
	}
	f.wds = []map[string]any{
		{"currency": "BTC", "chain": "btc", "status": "SUCCESS", "address": "bc1qmine", "amount": "0.05", "fee": "0.0005",
			"walletTxId": "cccc3333", "isInner": false, "createdAt": at(80).UnixMilli(), "updatedAt": at(81).UnixMilli()},
	}
	f.accts = []map[string]any{
		{"id": "a1", "currency": "BTC", "type": "main", "balance": "0", "available": "0", "holds": "0"},
		{"id": "a2", "currency": "BTC", "type": "trade", "balance": "0.0545", "available": "0.0545", "holds": "0"},
		{"id": "a3", "currency": "USDT", "type": "main", "balance": "300.12", "available": "300.12", "holds": "0"},
		{"id": "a4", "currency": "USDT", "type": "trade", "balance": "399.2", "available": "399.2", "holds": "0"},
		{"id": "a5", "currency": "KCS", "type": "main", "balance": "0.25", "available": "0.25", "holds": "0"},
	}
}

func (f *fake) source(t *testing.T, state []byte, now time.Time) (*Source, *[]time.Duration) {
	s, err := New(source.Config{Values: map[string]string{"api_key": testKey, "api_secret": testSecret, "passphrase": testPass},
		HTTP: f.srv.Client(), State: state})
	if err != nil {
		t.Fatal(err)
	}
	src := s.(*Source)
	src.c.base = f.srv.URL
	src.c.now = func() time.Time { return now }
	var sleeps []time.Duration
	src.c.sleep = func(_ context.Context, d time.Duration) error { sleeps = append(sleeps, d); return nil }
	return src, &sleeps
}

func collect(t *testing.T, s *Source, since time.Time) []model.Activity {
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

func TestScenarioReconciles(t *testing.T) {
	f := newFake(t)
	scenario(f)
	f.limited = 1
	now := at(100)
	s, sleeps := f.source(t, nil, now)
	acts := collect(t, s, time.Time{})
	bal, err := s.Balances(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if gaps := model.Reconcile(acts, bal, decimal.New(1, -8)); len(gaps) != 0 {
		for _, a := range acts {
			t.Logf("%s %s %s %s %v %v", a.NativeID, a.Type, a.Side, a.Base.Qty, a.Quote, a.Fee)
		}
		t.Fatalf("gaps %+v", gaps)
	}
	if len(*sleeps) != 1 || (*sleeps)[0] < 1500*time.Millisecond {
		t.Fatalf("rate limit waits %v", *sleeps)
	}

	byID := map[string]model.Activity{}
	for _, a := range acts {
		if _, dup := byID[a.NativeID]; dup {
			t.Fatalf("duplicate %s", a.NativeID)
		}
		byID[a.NativeID] = a
	}
	buy := byID["trade:O1:T1"]
	if buy.Type != model.Trade || buy.Side != model.Buy || buy.Base.Asset.Symbol != "BTC" || !buy.Base.Qty.Equal(dec("0.01")) ||
		!buy.Quote.Qty.Equal(dec("500")) || buy.Fee == nil || !buy.Fee.Qty.Equal(dec("0.5")) || buy.Fee.Asset.Symbol != "USDT" {
		t.Fatalf("buy %+v", buy)
	}
	sell := byID["trade:O2:T2"]
	if sell.Side != model.Sell || !sell.Base.Qty.Equal(dec("0.005")) || !sell.Quote.Qty.Equal(dec("300")) || !sell.Fee.Qty.Equal(dec("0.3")) {
		t.Fatalf("sell %+v", sell)
	}
	wd := byID["L13"]
	if wd.Type != model.Withdrawal || !wd.Base.Qty.Equal(dec("0.05")) || !wd.Fee.Qty.Equal(dec("0.0005")) ||
		wd.TxID != "cccc3333" || wd.Network != "btc" || wd.Address != "bc1qmine" {
		t.Fatalf("withdrawal %+v", wd)
	}
	if d := byID["L02"]; d.Type != model.Deposit || d.TxID != "aaaa1111" {
		t.Fatalf("deposit %+v", d)
	}
	if d := byID["L01"]; d.TxID != "bbbb2222" || d.Network != "trx" {
		t.Fatalf("USDT deposit %+v", d)
	}
	if r := byID["L09"]; r.Type != model.Reward || r.Base.Asset.Symbol != "KCS" {
		t.Fatalf("bonus %+v", r)
	}
	if r := byID["L12"]; r.Type != model.Reward {
		t.Fatalf("staking profit %+v", r)
	}
	if m := byID["L14"]; m.Type != model.Withdrawal || m.TxID != "" {
		t.Fatalf("sub-account transfer %+v", m)
	}
	for _, id := range []string{"L03", "L04", "L10", "L11"} {
		if _, ok := byID[id]; ok {
			t.Fatalf("internal move %s became an activity", id)
		}
	}
	for _, a := range acts {
		if a.Time.Location() != time.UTC {
			t.Fatalf("%s not UTC", a.NativeID)
		}
	}

	// The first run walks back a year, a day at a time.
	calls := f.calls["/api/v1/accounts/ledgers"]
	first, _ := strconv.ParseInt(calls[0].Get("startAt"), 10, 64)
	if got := now.Sub(msTime(first)); got != lookback {
		t.Fatalf("first window starts %v before now", got)
	}
	if n := len(calls); n < 365 || n > 368 {
		t.Fatalf("%d ledger calls", n)
	}

	// The next run reads from the last entry minus the overlap, and gives
	// the same ids.
	f.calls = map[string][]url.Values{}
	s2, _ := f.source(t, s.State(), now.Add(time.Hour))
	again := collect(t, s2, now)
	calls = f.calls["/api/v1/accounts/ledgers"]
	first, _ = strconv.ParseInt(calls[0].Get("startAt"), 10, 64)
	if want := at(90).Add(-overlap); !msTime(first).Equal(want) {
		t.Fatalf("second run starts %v, want %v", msTime(first), want)
	}
	for _, a := range again {
		if _, ok := byID[a.NativeID]; !ok {
			t.Fatalf("new id %s on the second run", a.NativeID)
		}
	}
}

// A window with more records than a page is read page by page.
func TestLedgerPages(t *testing.T) {
	f := newFake(t)
	for i := range 1203 {
		f.add(fmt.Sprintf("R%04d", i), "USDT", "0.01", "0", "MAIN", "Rewards", "in", at(0).Add(time.Duration(i)*time.Second), "")
	}
	f.accts = []map[string]any{{"currency": "USDT", "type": "main", "balance": "12.03"}}
	s, _ := f.source(t, nil, at(2))
	acts := collect(t, s, time.Time{})
	if len(acts) != 1203 {
		t.Fatalf("%d activities", len(acts))
	}
	pages := 0
	for _, q := range f.calls["/api/v1/accounts/ledgers"] {
		if q.Get("currentPage") != "1" {
			pages++
		}
	}
	if pages != 2 {
		t.Fatalf("%d extra pages", pages)
	}
	bal, _ := s.Balances(context.Background())
	if gaps := model.Reconcile(acts, bal, decimal.New(1, -8)); len(gaps) != 0 {
		t.Fatalf("gaps %+v", gaps)
	}
}

func TestTestRefusesTradingKey(t *testing.T) {
	f := newFake(t)
	s, _ := f.source(t, nil, at(0))
	if err := s.Test(context.Background()); err != nil {
		t.Fatalf("General only: %v", err)
	}
	f.perm = "General,Spot,Withdrawal"
	err := s.Test(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Spot, Withdrawal") {
		t.Fatalf("trading key: %v", err)
	}
}

func TestErrors(t *testing.T) {
	f := newFake(t)
	s, err := New(source.Config{Values: map[string]string{"api_key": testKey, "api_secret": testSecret, "passphrase": "wrong"},
		HTTP: f.srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	s.(*Source).c.base = f.srv.URL
	err = s.(*Source).Test(context.Background())
	if err == nil || !strings.Contains(err.Error(), "wrong passphrase") {
		t.Fatalf("bad passphrase: %v", err)
	}
	if _, err := New(source.Config{Values: map[string]string{"api_key": "k", "api_secret": "s", "passphrase": "p", "key_version": "1"}}); err == nil {
		t.Fatal("version 1 accepted")
	}
	if _, err := New(source.Config{Values: map[string]string{"api_key": "k"}}); err == nil {
		t.Fatal("missing secret accepted")
	}
}

func TestCategory(t *testing.T) {
	for biz, want := range map[string]string{
		"Deposit": "deposit", "DEPOSIT": "deposit", "Withdrawal": "withdrawal", "WITHDRAW": "withdrawal",
		"Transfer": "internal", "TRANSFER": "internal", "Sub Account Transfer": "move", "SUB_TRANSFER": "move",
		"BROKER_TRANSFER": "move", "Trade_Exchange": "exchange", "TRADE_EXCHANGE": "exchange", "Instant Exchange": "exchange",
		"Convert to KCS": "exchange", "KuCoin Bonus": "reward", "KUCOIN_BONUS": "reward", "Referral Bonus": "reward",
		"Rewards": "reward", "Airdrop/Fork": "reward", "Fee Rebate": "reward", "Staking": "internal",
		"Staking Profits": "reward", "Liquidation Fees": "fee",
	} {
		if got := category(biz); got != want {
			t.Errorf("category(%q) = %s, want %s", biz, got, want)
		}
	}
}
