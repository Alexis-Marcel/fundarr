package gemini

import (
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Alexis-Marcel/fundarr/internal/source"
	"github.com/Alexis-Marcel/fundarr/pkg/model"
	"github.com/shopspring/decimal"
)

const (
	testKey    = "account-abc123"
	testSecret = "secret-xyz"
)

// ---- fake Gemini, shaped like developer.gemini.com's examples

type fakeTrade struct {
	sym  string
	at   int64
	tid  int64
	typ  string
	amt  string
	px   string
	fee  string
	fcur string
}

type fake struct {
	t         *testing.T
	srv       *httptest.Server
	mu        sync.Mutex
	roles     map[string]bool
	trades    []fakeTrade
	transfers []map[string]any
	staking   []map[string]any // each with "_at" (ms)
	balances  []map[string]any
	staked    []map[string]any
	symbols   map[string][2]string // symbol → base, quote
	calls     map[string][]map[string]any
	lastNonce int64
}

func newFake(t *testing.T) *fake {
	f := &fake{t: t, calls: map[string][]map[string]any{},
		roles: map[string]bool{"isAuditor": true, "isFundManager": false, "isTrader": false}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(v any) { json.NewEncoder(w).Encode(v) }
	fail := func(status int, reason string) {
		w.WriteHeader(status)
		reply(map[string]any{"result": "error", "reason": reason, "message": reason})
	}
	if r.Method == http.MethodGet {
		f.calls[r.URL.Path] = append(f.calls[r.URL.Path], nil)
		if r.URL.Path == "/v1/symbols" {
			var list []string
			for s := range f.symbols {
				list = append(list, s)
			}
			sort.Strings(list)
			reply(list)
			return
		}
		if sym, ok := strings.CutPrefix(r.URL.Path, "/v1/symbols/details/"); ok {
			p := f.symbols[sym]
			reply(map[string]any{"symbol": strings.ToUpper(sym), "base_currency": p[0], "quote_currency": p[1],
				"tick_size": 1e-8, "quote_increment": 0.01, "min_order_size": "0.00001", "status": "open", "product_type": "spot"})
			return
		}
		fail(404, "EndpointNotFound")
		return
	}
	payload := r.Header.Get("X-GEMINI-PAYLOAD")
	m := hmac.New(sha512.New384, []byte(testSecret))
	m.Write([]byte(payload))
	if r.Header.Get("X-GEMINI-APIKEY") != testKey {
		fail(403, "InvalidApiKey")
		return
	}
	if r.Header.Get("X-GEMINI-SIGNATURE") != hex.EncodeToString(m.Sum(nil)) {
		fail(400, "InvalidSignature")
		return
	}
	raw, _ := base64.StdEncoding.DecodeString(payload)
	var p map[string]any
	if err := json.Unmarshal(raw, &p); err != nil || p["request"] != r.URL.Path {
		f.t.Errorf("bad payload %s", raw)
		fail(400, "InvalidJson")
		return
	}
	n := int64(p["nonce"].(float64))
	if n <= f.lastNonce {
		fail(400, "InvalidNonce")
		return
	}
	f.lastNonce = n
	f.calls[r.URL.Path] = append(f.calls[r.URL.Path], p)
	num := func(k string, def int64) int64 {
		if v, ok := p[k].(float64); ok {
			return int64(v)
		}
		return def
	}
	switch r.URL.Path {
	case "/v1/roles":
		reply(f.roles)
	case "/v1/balances":
		reply(f.balances)
	case "/v1/balances/staking":
		if f.staked == nil {
			fail(404, "EndpointNotFound")
			return
		}
		reply(f.staked)
	case "/v1/mytrades":
		// The oldest limit_trades on or after timestamp, newest first.
		sym, ts, lim := p["symbol"].(string), num("timestamp", 0), num("limit_trades", 50)
		var list []fakeTrade
		for _, t := range f.trades {
			if t.sym == sym && t.at >= ts {
				list = append(list, t)
			}
		}
		sort.Slice(list, func(i, j int) bool { return list[i].at < list[j].at })
		if int64(len(list)) > lim {
			list = list[:lim]
		}
		out := []map[string]any{}
		for i := len(list) - 1; i >= 0; i-- {
			t := list[i]
			out = append(out, map[string]any{"price": t.px, "amount": t.amt, "timestamp": t.at / 1000, "timestampms": t.at,
				"type": t.typ, "aggressor": true, "fee_currency": t.fcur, "fee_amount": t.fee, "tid": t.tid,
				"order_id": fmt.Sprint(t.tid * 10), "exchange": "gemini", "is_auction_fill": false})
		}
		reply(out)
	case "/v2/transfers":
		ts, lim := num("timestamp", 0), num("limit_transfers", 10)
		var list []map[string]any
		for _, t := range f.transfers {
			if t["timestampms"].(int64) > ts {
				list = append(list, t)
			}
		}
		sort.Slice(list, func(i, j int) bool { return list[i]["timestampms"].(int64) < list[j]["timestampms"].(int64) })
		if int64(len(list)) > lim {
			list = list[:lim]
		}
		sort.Slice(list, func(i, j int) bool { return list[i]["timestampms"].(int64) > list[j]["timestampms"].(int64) })
		if list == nil {
			list = []map[string]any{}
		}
		reply(list)
	case "/v1/staking/history":
		since, until := time.Time{}, time.Now().Add(1000*time.Hour)
		if s, ok := p["since"].(string); ok {
			since, _ = time.Parse(time.RFC3339Nano, s)
		}
		if s, ok := p["until"].(string); ok {
			until, _ = time.Parse(time.RFC3339Nano, s)
		}
		var list []map[string]any
		for _, t := range f.staking {
			at := ms(t["_at"].(int64))
			if !at.Before(since) && !at.After(until) {
				c := map[string]any{}
				for k, v := range t {
					if k != "_at" {
						c[k] = v
					}
				}
				c["dateTime"] = at.Format(time.RFC3339Nano)
				list = append(list, c)
			}
		}
		sort.Slice(list, func(i, j int) bool { return list[i]["dateTime"].(string) > list[j]["dateTime"].(string) })
		if lim := num("limit", 50); int64(len(list)) > lim {
			list = list[:lim]
		}
		reply([]map[string]any{{"providerId": "62b21e17-2534-4b9f-afcf-b7edb609dd8d", "transactions": list}})
	default:
		fail(404, "EndpointNotFound")
	}
}

func (f *fake) source(t *testing.T, state []byte) (*Source, *[]time.Duration) {
	s, err := New(source.Config{Values: map[string]string{"api_key": testKey, "api_secret": testSecret},
		HTTP: f.srv.Client(), State: state})
	if err != nil {
		t.Fatal(err)
	}
	src := s.(*Source)
	src.c.base = f.srv.URL
	clock := t0.Add(1000 * time.Hour)
	src.c.now = func() time.Time { clock = clock.Add(time.Millisecond); return clock }
	var sleeps []time.Duration
	src.c.sleep = func(_ context.Context, d time.Duration) error { sleeps = append(sleeps, d); return nil }
	return src, &sleeps
}

var t0 = time.Date(2024, 3, 1, 9, 0, 0, 0, time.UTC)

func at(h int) int64 { return t0.Add(time.Duration(h) * time.Hour).UnixMilli() }

func xfer(eid int64, typ, status, cur, amt string, ts int64, extra map[string]any) map[string]any {
	m := map[string]any{"type": typ, "status": status, "timestampms": ts, "eid": eid, "currency": cur, "amount": amt}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

// scenario: replaying everything must give the balances.
func scenario(f *fake) {
	f.symbols = map[string][2]string{
		"btcusd": {"BTC", "USD"}, "ethusd": {"ETH", "USD"}, "ltcbtc": {"LTC", "BTC"}, "solusd": {"SOL", "USD"},
		"dogeeur": {"DOGE", "EUR"},
	}
	f.transfers = []map[string]any{
		xfer(1, "Deposit", "Complete", "USD", "1000", at(0), map[string]any{"method": "ACH", "purpose": "Transfer"}),
		xfer(2, "Deposit", "Complete", "BTC", "0.5", at(1), map[string]any{"network": "bitcoin", "txHash": "aaa111"}),
		xfer(3, "Withdrawal", "Complete", "BTC", "0.1", at(2000), map[string]any{"network": "bitcoin", "txHash": "bbb222",
			"feeAmount": "0.0001", "feeCurrency": "BTC", "destination": "bc1qxyz", "withdrawalId": "w-1"}),
		xfer(4, "Reward", "Complete", "ETH", "0.001", at(2001), nil),
		xfer(5, "Deposit", "Pending", "BTC", "9", at(2002), nil),
	}
	for i := range 60 { // more than one page of transfers
		f.transfers = append(f.transfers, xfer(int64(100+i), "Deposit", "Complete", "USD", "1", at(10+i), nil))
	}
	// 600 small buys: two pages of trades.
	for i := range 600 {
		f.trades = append(f.trades, fakeTrade{"btcusd", at(100 + i), int64(1000 + i), "Buy", "0.001", "100", "0.01", "USD"})
	}
	f.trades = append(f.trades,
		fakeTrade{"btcusd", at(1500), 5001, "Sell", "0.1", "40000", "4", "USD"},
		fakeTrade{"ethusd", at(1600), 5002, "Buy", "1", "2000", "2", "USD"},
		fakeTrade{"solusd", at(1700), 5003, "Buy", "1", "100", "0", "USD"}, // read: USD is held
	)
	f.staking = []map[string]any{
		{"_at": at(1700), "transactionId": "s1", "transactionType": "Deposit", "amountCurrency": "ETH", "amount": 0.5},
		{"_at": at(1800), "transactionId": "s2", "transactionType": "Interest", "amountCurrency": "ETH", "amount": 0.01,
			"priceCurrency": "USD", "priceAmount": 2000},
		{"_at": at(1900), "transactionId": "s3", "transactionType": "Redeem", "amountCurrency": "ETH", "amount": 0.2},
	}
	f.balances = []map[string]any{
		{"type": "exchange", "currency": "USD", "amount": "2888", "available": "2888", "availableForWithdrawal": "2888"},
		{"type": "exchange", "currency": "SOL", "amount": "1", "available": "1", "availableForWithdrawal": "1"},
		{"type": "exchange", "currency": "BTC", "amount": "0.8999", "available": "0.8999", "availableForWithdrawal": "0.8999"},
		{"type": "exchange", "currency": "ETH", "amount": "0.711", "available": "0.711", "availableForWithdrawal": "0.711"},
	}
	f.staked = []map[string]any{{"type": "Staking", "currency": "ETH", "balance": 0.3, "available": 0.3}}
}

func collect(t *testing.T, s *Source, since time.Time) map[string]model.Activity {
	t.Helper()
	got := map[string]model.Activity{}
	err := s.Activities(context.Background(), source.Fetch{Since: since, Emit: func(a model.Activity) error {
		if _, dup := got[a.NativeID]; dup {
			t.Errorf("duplicate native id %s", a.NativeID)
		}
		if a.Time.IsZero() || a.Time.Location() != time.UTC {
			t.Errorf("%s: time %v", a.NativeID, a.Time)
		}
		got[a.NativeID] = a
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func TestSignature(t *testing.T) {
	// hex(HMAC-SHA384(base64 payload, secret)), checked independently.
	payload := base64.StdEncoding.EncodeToString([]byte(`{"request":"/v1/balances","nonce":1}`))
	m := hmac.New(sha512.New384, []byte("1234abcd"))
	m.Write([]byte(payload))
	if got := sign([]byte("1234abcd"), payload); got != hex.EncodeToString(m.Sum(nil)) || len(got) != 96 {
		t.Fatalf("sign = %s", got)
	}
}

func TestTestRole(t *testing.T) {
	f := newFake(t)
	scenario(f)
	s, _ := f.source(t, nil)
	if err := s.Test(context.Background()); err != nil {
		t.Fatalf("auditor key refused: %v", err)
	}
	f.roles = map[string]bool{"isAuditor": false, "isFundManager": true, "isTrader": true}
	if err := s.Test(context.Background()); err == nil || !strings.Contains(err.Error(), "Auditor") {
		t.Fatalf("trader key accepted: %v", err)
	}
	s.c.key = "other"
	var ae *APIError
	if err := s.Test(context.Background()); !errors.As(err, &ae) || ae.Reason != "InvalidApiKey" || !strings.Contains(err.Error(), "copied whole") {
		t.Fatalf("bad key: %v", err)
	}
}

func TestFullHistoryReconciles(t *testing.T) {
	f := newFake(t)
	scenario(f)
	s, sleeps := f.source(t, nil)
	acts := collect(t, s, time.Time{})

	check := func(id string, typ model.Type, side model.Side, sym, qty string) model.Activity {
		t.Helper()
		a, ok := acts[id]
		if !ok {
			t.Fatalf("missing %s", id)
		}
		if a.Type != typ || a.Side != side || a.Base.Asset.Symbol != sym || !a.Base.Qty.Equal(d(qty)) {
			t.Errorf("%s = %s %s %s %s", id, a.Type, a.Side, a.Base.Qty, a.Base.Asset.Symbol)
		}
		return a
	}
	if a := check("transfer:1", model.Deposit, "", "USD", "1000"); a.Base.Asset.Kind != model.Fiat {
		t.Errorf("USD kind %v", a.Base.Asset.Kind)
	}
	if a := check("transfer:2", model.Deposit, "", "BTC", "0.5"); a.TxID != "aaa111" || a.Network != "BITCOIN" {
		t.Errorf("deposit %+v", a)
	}
	if a := check("transfer:3", model.Withdrawal, "", "BTC", "0.1"); a.Fee == nil || !a.Fee.Qty.Equal(d("0.0001")) || a.Address != "bc1qxyz" {
		t.Errorf("withdrawal %+v", a)
	}
	check("transfer:4", model.Reward, "", "ETH", "0.001")
	if _, ok := acts["transfer:5"]; ok {
		t.Error("pending deposit emitted")
	}
	sell := check("trade:5001", model.Trade, model.Sell, "BTC", "0.1")
	if sell.Quote.Asset.Symbol != "USD" || !sell.Quote.Qty.Equal(d("4000")) || !sell.Fee.Qty.Equal(d("4")) || sell.Note != "BTCUSD" {
		t.Errorf("sell %+v", sell)
	}
	check("trade:5002", model.Trade, model.Buy, "ETH", "1")
	check("staking:s2", model.Reward, "", "ETH", "0.01")
	check("trade:5003", model.Trade, model.Buy, "SOL", "1")
	for _, id := range []string{"staking:s1", "staking:s3"} {
		if _, ok := acts[id]; ok {
			t.Errorf("%s emitted", id)
		}
	}
	if len(acts) != 4+60+600+3+1 {
		t.Errorf("got %d activities", len(acts))
	}

	// Paging: two pages of btcusd trades; DOGE/EUR never asked for.
	asked := map[string]int{}
	for _, p := range f.calls["/v1/mytrades"] {
		asked[p["symbol"].(string)]++
	}
	if asked["btcusd"] != 2 || asked["ethusd"] != 1 || asked["ltcbtc"] != 1 || asked["solusd"] != 1 || asked["dogeeur"] != 0 {
		t.Errorf("mytrades calls %v", asked)
	}
	if n := len(f.calls["/v1/symbols/details/dogeeur"]); n != 0 {
		t.Errorf("details asked for unheld pairs")
	}
	if n := len(f.calls["/v2/transfers"]); n != 2 {
		t.Errorf("transfer pages = %d", n)
	}
	waited := 0
	for _, w := range *sleeps {
		if w >= 4*time.Second && w <= 5*time.Second {
			waited++
		}
	}
	if waited < 1 {
		t.Errorf("no 5 s wait between transfer pages: %v", *sleeps)
	}

	list := make([]model.Activity, 0, len(acts))
	for _, a := range acts {
		list = append(list, a)
	}
	bal, err := s.Balances(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if gaps := model.Reconcile(list, bal, decimal.New(1, -8)); len(gaps) != 0 {
		t.Fatalf("history does not match balances: %+v (balances %+v)", gaps, bal)
	}

	// Next run: only from the cursors, symbol details not asked again.
	details := len(f.calls["/v1/symbols/details/btcusd"])
	f.lastNonce = 0 // a new run, as if later
	s2, _ := f.source(t, s.State())
	f.calls = map[string][]map[string]any{}
	again := collect(t, s2, ms(at(3000)))
	if len(again) >= len(acts) || len(f.calls["/v1/symbols/details/btcusd"]) != 0 || details != 1 {
		t.Errorf("incremental run re-read %d activities, details %d", len(again), len(f.calls["/v1/symbols/details/btcusd"]))
	}
	if n := len(f.calls["/v1/mytrades"]); n != 4 {
		t.Errorf("incremental mytrades calls %d", n)
	}
}

func TestStakingBalanceMissing(t *testing.T) {
	f := newFake(t)
	scenario(f)
	f.staked = nil
	s, _ := f.source(t, nil)
	bal, err := s.Balances(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range bal {
		if b.Asset.Symbol == "ETH" && !b.Qty.Equal(d("0.711")) {
			t.Errorf("ETH %s", b.Qty)
		}
	}
}

func TestRetryOnRateLimit(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		if n == 1 {
			w.WriteHeader(429)
			w.Write([]byte(`{"result":"error","reason":"RateLimit","message":"slow down"}`))
			return
		}
		w.Write([]byte(`{"isAuditor":true,"isFundManager":false,"isTrader":false}`))
	}))
	defer srv.Close()
	s, _ := New(source.Config{Values: map[string]string{"api_key": "k", "api_secret": "s"}, HTTP: srv.Client()})
	src := s.(*Source)
	src.c.base = srv.URL
	src.c.sleep = func(context.Context, time.Duration) error { return nil }
	var r roles
	if err := src.c.private(context.Background(), "/v1/roles", nil, &r); err != nil || !r.IsAuditor || n != 2 {
		t.Fatalf("err %v, calls %d", err, n)
	}
}
