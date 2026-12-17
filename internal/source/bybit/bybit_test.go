package bybit

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	testKey    = "XXXXXXXXXX"
	testSecret = "s3cr3t"
)

// Checked with: printf '%s' '1658384314791XXXXXXXXXX5000category=option&symbol=BTC-29JUL22-25000-C' |
// openssl dgst -sha256 -hmac s3cr3t
func TestSignVector(t *testing.T) {
	got := sign([]byte(testSecret), "1658384314791", testKey, "5000", "category=option&symbol=BTC-29JUL22-25000-C")
	if want := "f470d93fecb44f37ca9031f41cf33844e7e3654b11302d8085a3ff2b47a67dbc"; got != want {
		t.Fatalf("sign = %s, want %s", got, want)
	}
}

// ---- fake Bybit

type fake struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	log      []map[string]any // transaction log entries
	deps     []map[string]any
	wds      []map[string]any
	uta      map[string]string
	fund     map[string]string
	readOnly int
	calls    map[string][]url.Values
	fail     func(path string, n int) (status int, body any, ok bool)
}

func newFake(t *testing.T) *fake {
	f := &fake{t: t, calls: map[string][]url.Values{}, uta: map[string]string{}, fund: map[string]string{}, readOnly: 1}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(code int, msg string, result any) {
		json.NewEncoder(w).Encode(map[string]any{"retCode": code, "retMsg": msg, "result": result, "time": 1})
	}
	h := r.Header
	if h.Get("X-BAPI-API-KEY") != testKey ||
		h.Get("X-BAPI-SIGN") != sign([]byte(testSecret), h.Get("X-BAPI-TIMESTAMP"), testKey, h.Get("X-BAPI-RECV-WINDOW"), r.URL.RawQuery) {
		reply(10004, "error sign!", map[string]any{})
		return
	}
	q := r.URL.Query()
	f.calls[r.URL.Path] = append(f.calls[r.URL.Path], q)
	if f.fail != nil {
		if status, b, ok := f.fail(r.URL.Path, len(f.calls[r.URL.Path])); ok {
			w.WriteHeader(status)
			json.NewEncoder(w).Encode(b)
			return
		}
	}
	page := func(rows []map[string]any, timeKey string, maxSpan time.Duration) (list []map[string]any, next string) {
		start, _ := strconv.ParseInt(q.Get("startTime"), 10, 64)
		end, _ := strconv.ParseInt(q.Get("endTime"), 10, 64)
		if end-start > maxSpan.Milliseconds() || end < start {
			f.t.Errorf("%s: window %d..%d too long", r.URL.Path, start, end)
		}
		var in []map[string]any
		for _, e := range rows {
			ms, _ := strconv.ParseInt(e[timeKey].(string), 10, 64)
			if ms >= start && ms <= end {
				in = append(in, e)
			}
		}
		limit, _ := strconv.Atoi(q.Get("limit"))
		if limit < 1 || limit > 50 {
			f.t.Errorf("limit %d", limit)
			limit = 50
		}
		ofs, _ := strconv.Atoi(q.Get("cursor"))
		for i := ofs; i < len(in) && i < ofs+limit; i++ {
			list = append(list, in[i])
		}
		if ofs+limit < len(in) {
			next = strconv.Itoa(ofs + limit)
		}
		if list == nil {
			list = []map[string]any{}
		}
		return list, next
	}
	switch r.URL.Path {
	case "/v5/user/query-api":
		reply(0, "", map[string]any{"id": "13770661", "readOnly": f.readOnly, "permissions": map[string]any{"Wallet": []string{}}})
	case "/v5/account/wallet-balance":
		var coins []map[string]any
		for c, v := range f.uta {
			coins = append(coins, map[string]any{"coin": c, "walletBalance": v, "equity": v, "locked": "0"})
		}
		reply(0, "OK", map[string]any{"list": []any{map[string]any{"accountType": "UNIFIED", "totalEquity": "1", "coin": coins}}})
	case "/v5/asset/transfer/query-account-coins-balance":
		var coins []map[string]any
		for c, v := range f.fund {
			coins = append(coins, map[string]any{"coin": c, "walletBalance": v, "transferBalance": v, "bonus": ""})
		}
		reply(0, "success", map[string]any{"accountType": "FUND", "memberId": "1", "balance": coins})
	case "/v5/account/transaction-log":
		list, next := page(f.log, "transactionTime", logWindow)
		reply(0, "OK", map[string]any{"list": list, "nextPageCursor": next})
	case "/v5/asset/deposit/query-record":
		list, next := page(f.deps, "successAt", 30*24*time.Hour)
		reply(0, "success", map[string]any{"rows": list, "nextPageCursor": next})
	case "/v5/asset/withdraw/query-record":
		list, next := page(f.wds, "createTime", 30*24*time.Hour)
		reply(0, "success", map[string]any{"rows": list, "nextPageCursor": next})
	default:
		reply(10017, "route not found", nil)
	}
}

func ms(t time.Time) string { return strconv.FormatInt(t.UnixMilli(), 10) }

func (f *fake) entry(id, typ, cat, cur, change, fee, trade string, at time.Time) {
	f.log = append(f.log, map[string]any{
		"id": id, "symbol": "", "category": cat, "side": "None", "transactionTime": ms(at), "type": typ,
		"transSubType": "", "qty": "", "size": "", "currency": cur, "tradePrice": "", "funding": "", "fee": fee,
		"cashFlow": "", "change": change, "cashBalance": "0", "feeRate": "", "bonusChange": "",
		"tradeId": trade, "orderId": "", "orderLinkId": "", "extraFees": "",
	})
}

func (f *fake) source(t *testing.T, state []byte, now time.Time) *Source {
	s, err := New(source.Config{Values: map[string]string{"api_key": testKey, "api_secret": testSecret},
		HTTP: f.srv.Client(), State: state})
	if err != nil {
		t.Fatal(err)
	}
	src := s.(*Source)
	src.c.base = f.srv.URL
	src.c.now = func() time.Time { return now }
	src.c.sleep = func(context.Context, time.Duration) error { return nil }
	return src
}

var t0 = time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC)

func day(n int) time.Time { return t0.Add(time.Duration(n) * 24 * time.Hour) }

// scenario wires a consistent account: replaying everything gives the balances.
func scenario(f *fake) {
	f.deps = append(f.deps,
		map[string]any{"id": "D1", "coin": "USDT", "chain": "TRX", "amount": "5000", "txID": "tx-usdt", "status": 3,
			"toAddress": "T1", "depositFee": "", "successAt": ms(day(0)), "confirmations": "20"},
		map[string]any{"id": "D2", "coin": "BTC", "chain": "BTC", "amount": "0.1", "txID": "tx-btc", "status": 3,
			"toAddress": "bc1", "depositFee": "", "successAt": ms(day(1)), "confirmations": "3"},
		map[string]any{"id": "D3", "coin": "BTC", "chain": "BTC", "amount": "9", "txID": "tx-fail", "status": 4,
			"toAddress": "bc1", "depositFee": "", "successAt": ms(day(1)), "confirmations": "0"},
	)
	// Funding → Unified: internal.
	f.entry("L1", "TRANSFER_IN", "", "USDT", "5000", "0", "", day(2))
	f.entry("L2", "TRANSFER_IN", "", "BTC", "0.1", "0", "", day(2))
	// Spot buy: 0.01 BTC for 600 USDT, fee 0.00001 BTC.
	f.entry("L3", "TRADE", "spot", "BTC", "0.00999", "0.00001", "T-BUY", day(3))
	f.entry("L4", "TRADE", "spot", "USDT", "-600", "0", "T-BUY", day(3))
	// Spot sell: 0.005 BTC for 320 USDT, fee 0.32 USDT.
	f.entry("L5", "TRADE", "spot", "BTC", "-0.005", "0", "T-SELL", day(10))
	f.entry("L6", "TRADE", "spot", "USDT", "319.68", "0.32", "T-SELL", day(10))
	// Maker buy with a rebate: 1 ETH for 3000 USDT, 0.3 USDT given back.
	f.entry("L7", "TRADE", "spot", "ETH", "1", "0", "T-ETH", day(12))
	f.entry("L8", "TRADE", "spot", "USDT", "-2999.7", "-0.3", "T-ETH", day(12))
	f.entry("L9", "INTEREST", "", "USDT", "1.5", "0", "", day(13))
	f.entry("L10", "AIRDROP", "", "XYZ", "10", "0", "", day(14))
	// Perpetual: a losing close (3 lost, 2 fee), then funding received.
	f.entry("L11", "TRADE", "linear", "USDT", "-5", "2", "T-PERP", day(15))
	f.entry("L12", "SETTLEMENT", "linear", "USDT", "1.2", "0", "", day(15))
	// Earn: in and back out, both internal.
	f.entry("L13", "FLEXIBLE_STAKING_SUBSCRIPTION", "", "USDT", "-100", "0", "", day(16))
	f.entry("L14", "FLEXIBLE_STAKING_REDEMPTION", "", "USDT", "100", "0", "", day(17))
	// 55 bonuses in one window: more than a page.
	for i := 0; i < 55; i++ {
		f.entry("B"+strconv.Itoa(i), "BONUS", "", "USDT", "0.01", "0", "", day(20).Add(time.Duration(i)*time.Minute))
	}
	// Unified → Funding, then a withdrawal from Funding.
	f.entry("L15", "TRANSFER_OUT", "", "BTC", "-0.0502", "0", "", day(25))
	f.wds = append(f.wds,
		map[string]any{"withdrawId": "W1", "txID": "tx-out", "coin": "BTC", "chain": "BTC", "amount": "0.05",
			"withdrawFee": "0.0002", "status": "success", "toAddress": "bc1qout", "tag": "", "createTime": ms(day(26)),
			"updateTime": ms(day(26)), "withdrawType": 0},
		map[string]any{"withdrawId": "W2", "txID": "", "coin": "BTC", "chain": "BTC", "amount": "1",
			"withdrawFee": "0.0002", "status": "CancelByUser", "toAddress": "bc1qout", "tag": "", "createTime": ms(day(27)),
			"updateTime": ms(day(27)), "withdrawType": 0},
	)
	// USDT 5000 − 600 + 319.68 − 2999.7 + 1.5 − 5 + 1.2 + 0.55 = 1718.23
	f.uta["USDT"] = "1668.23"
	f.fund["USDT"] = "50"
	f.uta["BTC"] = "0.05479" // 0.1 + 0.00999 − 0.005 − 0.0502
	f.fund["BTC"] = "0"
	f.uta["ETH"] = "1"
	f.uta["XYZ"] = "10"
}

func collect(t *testing.T, s *Source, since time.Time) map[string]model.Activity {
	t.Helper()
	out := map[string]model.Activity{}
	err := s.Activities(context.Background(), source.Fetch{Since: since, Emit: func(a model.Activity) error {
		if _, dup := out[a.NativeID]; dup {
			t.Errorf("duplicate %s", a.NativeID)
		}
		out[a.NativeID] = a
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func TestFullHistoryReconciles(t *testing.T) {
	f := newFake(t)
	scenario(f)
	s := f.source(t, nil, day(40))
	acts := collect(t, s, time.Time{})

	check := func(id string, typ model.Type, side model.Side, base, qty string) model.Activity {
		t.Helper()
		a, ok := acts[id]
		if !ok {
			t.Fatalf("missing %s", id)
		}
		if a.Type != typ || a.Side != side || a.Base.Asset.Symbol != base || !a.Base.Qty.Equal(d(qty)) {
			t.Fatalf("%s: %+v", id, a)
		}
		return a
	}
	if a := check("deposit:D1", model.Deposit, "", "USDT", "5000"); a.TxID != "tx-usdt" || a.Network != "TRX" {
		t.Errorf("deposit %+v", a)
	}
	buy := check("trade:T-BUY", model.Trade, model.Buy, "BTC", "0.01")
	if buy.Quote.Asset.Symbol != "USDT" || !buy.Quote.Qty.Equal(d("600")) || buy.Fee.Asset.Symbol != "BTC" || !buy.Fee.Qty.Equal(d("0.00001")) {
		t.Errorf("buy %+v %+v %+v", buy, buy.Quote, buy.Fee)
	}
	sell := check("trade:T-SELL", model.Trade, model.Sell, "BTC", "0.005")
	if !sell.Quote.Qty.Equal(d("320")) || !sell.Fee.Qty.Equal(d("0.32")) {
		t.Errorf("sell %+v %+v", sell.Quote, sell.Fee)
	}
	eth := check("trade:T-ETH", model.Trade, model.Buy, "ETH", "1")
	if !eth.Quote.Qty.Equal(d("3000")) || eth.Fee != nil {
		t.Errorf("eth %+v %+v", eth.Quote, eth.Fee)
	}
	check("trade:T-ETH:fee:USDT", model.Reward, "", "USDT", "0.3")
	check("L9", model.Reward, "", "USDT", "1.5")
	check("L10", model.Reward, "", "XYZ", "10")
	if a := check("L11", model.Fee, "", "USDT", "3"); a.Fee == nil || !a.Fee.Qty.Equal(d("2")) {
		t.Errorf("perp %+v", a)
	}
	check("L12", model.Reward, "", "USDT", "1.2")
	if a := check("withdrawal:W1", model.Withdrawal, "", "BTC", "0.05"); a.TxID != "tx-out" || !a.Fee.Qty.Equal(d("0.0002")) {
		t.Errorf("withdrawal %+v", a)
	}
	for _, id := range []string{"L1", "L2", "L13", "L14", "L15", "deposit:D3", "withdrawal:W2"} {
		if _, ok := acts[id]; ok {
			t.Errorf("%s should not be an activity", id)
		}
	}

	bal, err := s.Balances(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var list []model.Activity
	for _, a := range acts {
		list = append(list, a)
	}
	if gaps := model.Reconcile(list, bal, decimal.Zero); len(gaps) != 0 {
		t.Fatalf("history does not add up to balances: %+v", gaps)
	}
	if n := len(f.calls["/v5/account/transaction-log"]); n < 104 {
		t.Errorf("transaction log read in %d calls, want 2 years of 7-day windows", n)
	}
	var st state
	if err := json.Unmarshal(s.State(), &st); err != nil || st.Last != day(26).UnixMilli() {
		t.Errorf("state %s", s.State())
	}
}

func TestIncremental(t *testing.T) {
	f := newFake(t)
	scenario(f)
	s := f.source(t, nil, day(40))
	collect(t, s, time.Time{})
	f.calls = map[string][]url.Values{}
	f.entry("L20", "INTEREST", "", "USDT", "0.7", "0", "", day(41))
	s2 := f.source(t, s.State(), day(42))
	acts := collect(t, s2, day(30))
	if _, ok := acts["L20"]; !ok {
		t.Fatal("new entry missing")
	}
	first := f.calls["/v5/account/transaction-log"][0]
	if got := first.Get("startTime"); got != ms(day(26).Add(-overlap)) {
		t.Errorf("started at %s, want the last record minus the overlap", got)
	}
	if n := len(f.calls["/v5/account/transaction-log"]); n > 4 {
		t.Errorf("%d calls for a few days", n)
	}
}

func TestRefusesReadWriteKey(t *testing.T) {
	f := newFake(t)
	s := f.source(t, nil, day(0))
	if err := s.Test(context.Background()); err != nil {
		t.Fatalf("read-only key refused: %v", err)
	}
	f.readOnly = 0
	if err := s.Test(context.Background()); err == nil || !strings.Contains(err.Error(), "Read-Only") {
		t.Fatalf("read-write key accepted: %v", err)
	}
}

func TestRateLimitRetry(t *testing.T) {
	f := newFake(t)
	f.uta["BTC"] = "1"
	f.fail = func(path string, n int) (int, any, bool) {
		if path == "/v5/account/wallet-balance" && n == 1 {
			return 200, map[string]any{"retCode": 10006, "retMsg": "Too many visits!", "result": map[string]any{}}, true
		}
		if path == "/v5/asset/transfer/query-account-coins-balance" && n == 1 {
			return 502, map[string]any{}, true
		}
		return 0, nil, false
	}
	s := f.source(t, nil, day(0))
	bal, err := s.Balances(context.Background())
	if err != nil || len(bal) != 1 {
		t.Fatalf("balances %+v %v", bal, err)
	}
}

func TestErrors(t *testing.T) {
	f := newFake(t)
	f.fail = func(path string, n int) (int, any, bool) {
		return 200, map[string]any{"retCode": 10010, "retMsg": "Unmatched IP", "result": map[string]any{}}, true
	}
	s := f.source(t, nil, day(0))
	err := s.Test(context.Background())
	if err == nil || !strings.Contains(err.Error(), "IP") {
		t.Fatalf("err %v", err)
	}
	bad, _ := New(source.Config{Values: map[string]string{"api_key": testKey, "api_secret": "wrong"}, HTTP: f.srv.Client()})
	bad.(*Source).c.base = f.srv.URL
	f.fail = nil
	if err := bad.(*Source).Test(context.Background()); err == nil || !strings.Contains(err.Error(), "secret") {
		t.Fatalf("bad secret: %v", err)
	}
}

func TestDefinition(t *testing.T) {
	def, err := source.Get("bybit")
	if err != nil || !def.Beta || def.Category != "exchange" || !strings.Contains(def.Setup, "Read-Only") {
		t.Fatalf("%+v %v", def, err)
	}
	if _, err := New(source.Config{Values: map[string]string{"api_key": "k"}}); err == nil {
		t.Fatal("missing secret accepted")
	}
}
