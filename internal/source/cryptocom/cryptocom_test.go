package cryptocom

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	testKey    = "key-1"
	testSecret = "secret-1"
)

var now = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func day(n int) time.Time { return now.AddDate(0, 0, n) }

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func TestSign(t *testing.T) {
	params := map[string]string{"limit": "100", "instrument_name": "BTC_USDT"}
	if got := paramString(params); got != "instrument_nameBTC_USDTlimit100" {
		t.Fatalf("params string %q", got)
	}
	if paramString(nil) != "" {
		t.Fatal("empty params must give an empty string")
	}
	m := hmac.New(sha256.New, []byte(testSecret))
	m.Write([]byte("private/get-trades" + "11" + testKey + "instrument_nameBTC_USDTlimit100" + "1587846358253"))
	if got := sign([]byte(testSecret), "private/get-trades", 11, testKey, params, 1587846358253); got != hex.EncodeToString(m.Sum(nil)) {
		t.Fatalf("sig %s", got)
	}
}

// ---- fake Crypto.com Exchange

type fakeTrade struct {
	id, instrument, side, qty, price, fees, feeAsset string
	at                                               time.Time
}

type fakeMove struct {
	id, currency, amount, fee, status, txid string
	at                                      time.Time
}

type fake struct {
	t       *testing.T
	srv     *httptest.Server
	mu      sync.Mutex
	trades  []fakeTrade
	deps    []fakeMove
	wds     []fakeMove
	balance map[string]string
	calls   map[string][]map[string]string
	code    int // error code to answer with
}

func newFake(t *testing.T) *fake {
	f := &fake{t: t, calls: map[string][]map[string]string{}, balance: map[string]string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     int64             `json:"id"`
		Method string            `json:"method"`
		APIKey string            `json:"api_key"`
		Params map[string]string `json:"params"`
		Nonce  int64             `json:"nonce"`
		Sig    string            `json:"sig"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		f.t.Errorf("bad body: %v", err)
	}
	method := strings.TrimPrefix(r.URL.Path, "/")
	if method != req.Method {
		f.t.Errorf("path %s, method %s", method, req.Method)
	}
	answer := func(result any, code int) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": req.ID, "method": req.Method, "code": code, "result": result})
	}
	if req.APIKey != testKey || req.Sig != sign([]byte(testSecret), req.Method, req.ID, req.APIKey, req.Params, req.Nonce) {
		w.WriteHeader(401)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": req.ID, "code": 40101, "message": "UNAUTHORIZED"})
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[method] = append(f.calls[method], req.Params)
	if f.code != 0 {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": req.ID, "code": f.code, "message": "ERR"})
		return
	}
	p := req.Params
	switch method {
	case "private/user-balance":
		var pos []map[string]string
		for sym, q := range f.balance {
			pos = append(pos, map[string]string{"instrument_name": sym, "quantity": q, "market_value": "0", "reserved_qty": "0"})
		}
		answer(map[string]any{"data": []any{map[string]any{"instrument_name": "USD", "total_available_balance": "0", "position_balances": pos}}}, 0)
	case "private/get-trades":
		start, _ := strconv.ParseInt(p["start_time"], 10, 64)
		end, _ := strconv.ParseInt(p["end_time"], 10, 64)
		limit, _ := strconv.Atoi(p["limit"])
		var in []fakeTrade
		for _, tr := range f.trades {
			if ns := tr.at.UnixNano(); ns >= start && ns < end {
				in = append(in, tr)
			}
		}
		sort.Slice(in, func(i, j int) bool { return in[i].at.After(in[j].at) })
		if len(in) > limit {
			in = in[:limit]
		}
		data := []map[string]any{}
		for _, tr := range in {
			data = append(data, map[string]any{
				"account_id": "acc", "event_date": tr.at.Format("2006-01-02"), "journal_type": "TRADING",
				"side": tr.side, "instrument_name": tr.instrument, "fees": tr.fees, "trade_id": tr.id,
				"trade_match_id": "m" + tr.id, "create_time": tr.at.UnixMilli(), "traded_price": tr.price,
				"traded_quantity": tr.qty, "fee_instrument_name": tr.feeAsset, "client_oid": "",
				"taker_side": "TAKER", "order_id": "o" + tr.id, "create_time_ns": strconv.FormatInt(tr.at.UnixNano(), 10),
			})
		}
		answer(map[string]any{"data": data}, 0)
	case "private/get-deposit-history", "private/get-withdrawal-history":
		start, _ := strconv.ParseInt(p["start_ts"], 10, 64)
		end, _ := strconv.ParseInt(p["end_ts"], 10, 64)
		size, _ := strconv.Atoi(p["page_size"])
		page, _ := strconv.Atoi(p["page"])
		list, key := f.deps, "deposit_list"
		if method == "private/get-withdrawal-history" {
			list, key = f.wds, "withdrawal_list"
		}
		var in []map[string]any
		for _, m := range list {
			if ms := m.at.UnixMilli(); ms >= start && ms <= end {
				row := map[string]any{"id": m.id, "currency": m.currency, "amount": json.Number(m.amount), "fee": json.Number(m.fee),
					"address": "addr-" + m.id, "create_time": m.at.UnixMilli(), "update_time": m.at.UnixMilli(), "status": m.status}
				if key == "withdrawal_list" {
					row["txid"], row["network_id"], row["client_wid"] = m.txid, "BTC", ""
				}
				in = append(in, row)
			}
		}
		lo, hi := min(page*size, len(in)), min((page+1)*size, len(in))
		answer(map[string]any{key: in[lo:hi]}, 0)
	default:
		f.t.Errorf("unexpected method %s", method)
		w.WriteHeader(404)
	}
}

func (f *fake) source(t *testing.T, st []byte) *Source {
	src, err := New(source.Config{Values: map[string]string{"api_key": testKey, "api_secret": testSecret}, State: st})
	if err != nil {
		t.Fatal(err)
	}
	s := src.(*Source)
	s.c.base = f.srv.URL + "/"
	s.c.http = f.srv.Client()
	s.c.now = func() time.Time { return now }
	s.c.sleep = func(context.Context, time.Duration) error { return nil }
	return s
}

func collect(t *testing.T, s *Source, since time.Time) map[string]model.Activity {
	t.Helper()
	out := map[string]model.Activity{}
	err := s.Activities(context.Background(), source.Fetch{Since: since, Emit: func(a model.Activity) error {
		if _, dup := out[a.NativeID]; dup {
			t.Errorf("emitted twice: %s", a.NativeID)
		}
		out[a.NativeID] = a
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func scenario(f *fake) {
	f.deps = []fakeMove{
		{id: "D1", currency: "USDT", amount: "1000", fee: "0", status: "1", at: day(-100)},
		{id: "D2", currency: "BTC", amount: "0.1", fee: "0", status: "1", at: day(-50)},
		{id: "D3", currency: "ETH", amount: "1", fee: "0", status: "2", at: day(-40)}, // failed
	}
	f.wds = []fakeMove{
		{id: "W1", currency: "BTC", amount: "0.05", fee: "0.0005", status: "5", txid: "0xabc", at: day(-5)},
		{id: "W2", currency: "BTC", amount: "0.01", fee: "0.0005", status: "6", at: day(-4)}, // cancelled
	}
	f.trades = []fakeTrade{
		{id: "T1", instrument: "BTC_USDT", side: "BUY", qty: "0.02", price: "50000", fees: "-0.00002", feeAsset: "BTC", at: day(-30)},
		{id: "T2", instrument: "BTC_USDT", side: "SELL", qty: "0.01", price: "51000", fees: "-0.51", feeAsset: "USDT", at: day(-20)},
		{id: "P1", instrument: "BTCUSD-PERP", side: "BUY", qty: "1", price: "50000", fees: "-0.1", feeAsset: "USD", at: day(-20).Add(time.Hour)},
	}
	// 150 small buys within one day: two pages.
	base := day(-10)
	for i := range 150 {
		f.trades = append(f.trades, fakeTrade{id: fmt.Sprintf("C%03d", i), instrument: "CRO_USDT", side: "BUY", qty: "1", price: "0.1",
			fees: "-0.001", feeAsset: "USDT", at: base.Add(time.Duration(i) * time.Minute)})
	}
	// USDT: 1000 - 1000 + 510 - 0.51 - 15 - 0.15
	f.balance = map[string]string{"USDT": "494.34", "BTC": "0.05948", "CRO": "150"}
}

func TestFullHistoryReconciles(t *testing.T) {
	f := newFake(t)
	scenario(f)
	s := f.source(t, nil)
	acts := collect(t, s, time.Time{})

	buy := acts["trade:T1"]
	if buy.Type != model.Trade || buy.Side != model.Buy || buy.Base.Asset.Symbol != "BTC" || !buy.Base.Qty.Equal(d("0.02")) ||
		buy.Quote == nil || buy.Quote.Asset.Symbol != "USDT" || !buy.Quote.Qty.Equal(d("1000")) ||
		buy.Fee == nil || buy.Fee.Asset.Symbol != "BTC" || !buy.Fee.Qty.Equal(d("0.00002")) || !buy.Time.Equal(day(-30)) {
		t.Errorf("buy %+v", buy)
	}
	sell := acts["trade:T2"]
	if sell.Side != model.Sell || !sell.Quote.Qty.Equal(d("510")) || sell.Fee.Asset.Symbol != "USDT" {
		t.Errorf("sell %+v", sell)
	}
	wd := acts["wd:W1"]
	if wd.Type != model.Withdrawal || wd.TxID != "0xabc" || wd.Network != "BTC" || wd.Fee == nil || !wd.Fee.Qty.Equal(d("0.0005")) {
		t.Errorf("withdrawal %+v", wd)
	}
	if dep := acts["dep:D1"]; dep.Type != model.Deposit || !dep.Base.Qty.Equal(d("1000")) || dep.Fee != nil {
		t.Errorf("deposit %+v", dep)
	}
	for _, id := range []string{"trade:P1", "dep:D3", "wd:W2"} {
		if _, ok := acts[id]; ok {
			t.Errorf("%s must be skipped", id)
		}
	}
	if len(acts) != 2+150+2+1 {
		t.Errorf("got %d activities", len(acts))
	}
	// The day with 150 trades took two pages, the second ending at the
	// oldest trade of the first.
	var pages int
	for _, p := range f.calls["private/get-trades"] {
		if start, _ := strconv.ParseInt(p["start_time"], 10, 64); start <= day(-10).UnixNano() && p["end_time"] != "" {
			end, _ := strconv.ParseInt(p["end_time"], 10, 64)
			if end > day(-10).UnixNano() && end < day(-10).Add(150*time.Minute).UnixNano() {
				pages++
			}
		}
	}
	if pages != 1 {
		t.Errorf("second page calls = %d", pages)
	}
	// The first run reads 6 months back, no further.
	first := f.calls["private/get-trades"][0]["start_time"]
	if start, _ := strconv.ParseInt(first, 10, 64); start != now.Add(-kept).UnixNano() {
		t.Errorf("first trades query starts at %s", first)
	}

	bal, err := s.Balances(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	list := make([]model.Activity, 0, len(acts))
	for _, a := range acts {
		list = append(list, a)
	}
	if gaps := model.Reconcile(list, bal, decimal.Zero); len(gaps) != 0 {
		t.Fatalf("history does not add up to balances: %+v", gaps)
	}

	var st state
	if err := json.Unmarshal(s.State(), &st); err != nil || st.Last != day(-5).UnixMilli() {
		t.Errorf("state %s", s.State())
	}

	// The next run starts 72 hours before the newest record.
	f.calls = map[string][]map[string]string{}
	s2 := f.source(t, s.State())
	again := collect(t, s2, day(-1))
	if len(again) != 1 || again["wd:W1"].NativeID == "" {
		t.Errorf("second run %d activities", len(again))
	}
	if start, _ := strconv.ParseInt(f.calls["private/get-trades"][0]["start_time"], 10, 64); start != day(-5).Add(-overlap).UnixNano() {
		t.Errorf("second run starts at %v", time.Unix(0, start).UTC())
	}
}

func TestErrors(t *testing.T) {
	f := newFake(t)
	s := f.source(t, nil)
	if err := s.Test(context.Background()); err != nil {
		t.Fatalf("test: %v", err)
	}
	f.code = 40103
	err := s.Test(context.Background())
	var ae *APIError
	if !errors.As(err, &ae) || ae.Code != 40103 || !strings.Contains(err.Error(), "whitelist") {
		t.Fatalf("err %v", err)
	}
	f.code = 0
	s.c.secret = []byte("wrong")
	if err := s.Test(context.Background()); err == nil || !strings.Contains(err.Error(), "copied whole") {
		t.Fatalf("bad secret: %v", err)
	}
	if _, err := New(source.Config{Values: map[string]string{"api_key": "k"}}); err == nil {
		t.Fatal("missing secret accepted")
	}
}

func TestRetriesRateLimit(t *testing.T) {
	f := newFake(t)
	s := f.source(t, nil)
	n := 0
	inner := f.srv.Config.Handler
	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n++; n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		inner.ServeHTTP(w, r)
	})
	if _, err := s.Balances(context.Background()); err != nil || n != 2 {
		t.Fatalf("err %v after %d calls", err, n)
	}
}
