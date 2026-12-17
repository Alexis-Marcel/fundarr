package bitget

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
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
	testKey    = "bg_key"
	testSecret = "bg_secret"
	testPass   = "bg_pass"
)

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func TestSign(t *testing.T) {
	m := hmac.New(sha256.New, []byte("s"))
	m.Write([]byte("16273667805456GET/api/mix/v2/market/depth?limit=20&symbol=BTCUSDT"))
	want := base64.StdEncoding.EncodeToString(m.Sum(nil))
	if got := sign("s", "16273667805456", "get", "/api/mix/v2/market/depth", "limit=20&symbol=BTCUSDT", ""); got != want {
		t.Fatalf("sign = %s, want %s", got, want)
	}
	m = hmac.New(sha256.New, []byte("s"))
	m.Write([]byte("1GET/api/v2/spot/account/info"))
	if got := sign("s", "1", "GET", "/api/v2/spot/account/info", "", ""); got != base64.StdEncoding.EncodeToString(m.Sum(nil)) {
		t.Fatal("no \"?\" without a query")
	}
}

// ---- fake Bitget

type fake struct {
	t           *testing.T
	srv         *httptest.Server
	mu          sync.Mutex
	bills       []bill
	deposits    []record
	withdrawals []record
	spot        []map[string]string
	earn        []map[string]string
	authorities []string
	calls       map[string][]url.Values
}

func newFake(t *testing.T) *fake {
	f := &fake{t: t, calls: map[string][]url.Values{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	q := r.URL.Query()
	f.calls[r.URL.Path] = append(f.calls[r.URL.Path], q)
	want := sign(testSecret, r.Header.Get("ACCESS-TIMESTAMP"), r.Method, r.URL.Path, r.URL.RawQuery, "")
	if r.Header.Get("ACCESS-KEY") != testKey || r.Header.Get("ACCESS-PASSPHRASE") != testPass || r.Header.Get("ACCESS-SIGN") != want {
		writeEnv(w, "40009", nil)
		return
	}
	switch r.URL.Path {
	case "/api/v2/spot/account/info":
		writeEnv(w, "00000", map[string]any{"userId": "1", "authorities": f.authorities, "ips": ""})
	case "/api/v2/spot/account/assets":
		writeEnv(w, "00000", f.spot)
	case "/api/v2/earn/account/assets":
		writeEnv(w, "00000", f.earn)
	case "/api/v2/spot/account/bills":
		start, _ := strconv.ParseInt(q.Get("startTime"), 10, 64)
		end, _ := strconv.ParseInt(q.Get("endTime"), 10, 64)
		if end-start > int64(window/time.Millisecond) {
			writeEnv(w, "40705", nil)
			return
		}
		var out []bill
		for _, b := range f.bills {
			ms, _ := strconv.ParseInt(b.CTime, 10, 64)
			if ms >= start && ms <= end && (q.Get("idLessThan") == "" || idLess(b.BillID, q.Get("idLessThan"))) {
				out = append(out, b)
			}
		}
		sort.Slice(out, func(i, j int) bool { return idLess(out[j].BillID, out[i].BillID) })
		lim, _ := strconv.Atoi(q.Get("limit"))
		if len(out) > lim {
			out = out[:lim]
		}
		writeEnv(w, "00000", out)
	case "/api/v2/spot/wallet/deposit-records":
		writeEnv(w, "00000", f.deposits)
	case "/api/v2/spot/wallet/withdrawal-records":
		writeEnv(w, "00000", f.withdrawals)
	default:
		http.NotFound(w, r)
	}
}

func writeEnv(w http.ResponseWriter, code string, data any) {
	msg := "success"
	if code != "00000" {
		msg = "error"
		w.WriteHeader(400)
	}
	json.NewEncoder(w).Encode(map[string]any{"code": code, "msg": msg, "requestTime": 1, "data": data})
}

var now = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func (f *fake) source(t *testing.T, st []byte) *Source {
	src, err := New(source.Config{Values: map[string]string{"api_key": testKey, "api_secret": testSecret, "passphrase": testPass}, State: st})
	if err != nil {
		t.Fatal(err)
	}
	s := src.(*Source)
	s.c.base = f.srv.URL
	s.c.now = func() time.Time { return now }
	s.c.sleep = func(context.Context, time.Duration) error { return nil }
	return s
}

func ms(t time.Time) string { return strconv.FormatInt(t.UnixMilli(), 10) }

// scenario: an old deposit and convert (2019), then this year a buy with
// its fee, a withdrawal, an Earn subscription and its interest, a transfer
// to futures and back.
func scenario(f *fake) {
	y19 := time.Date(2019, 3, 1, 10, 0, 0, 0, time.UTC)
	y26 := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	b := func(id, order, coin, group, biz, size, bal, fee string, at time.Time) bill {
		return bill{BillID: id, BizOrderID: order, Coin: coin, GroupType: group, BusinessType: biz, Size: size, Balance: bal, Fees: fee, CTime: ms(at)}
	}
	f.bills = []bill{
		b("100", "D1", "USDT", "deposit", "DEPOSIT", "1000", "1000", "0", y19),
		b("101", "C1", "USDT", "convert", "SELL", "-100", "900", "0", y19.Add(time.Hour)),
		b("102", "C1", "ETH", "convert", "BUY", "0.05", "0.05", "0", y19.Add(time.Hour)),
		// A buy of BTC in two fills, the fee in BTC apart from the size.
		b("200", "O1", "USDT", "transaction", "BUY", "-300", "600", "0", y26),
		b("201", "O1", "BTC", "transaction", "BUY", "0.006", "0.005994", "-0.000006", y26),
		b("202", "O1", "USDT", "transaction", "BUY", "-200", "400", "0", y26.Add(time.Second)),
		b("203", "O1", "BTC", "transaction", "BUY", "0.004", "0.00999", "-0.000004", y26.Add(time.Second)),
		// The withdrawal fee is already in the size (the balance says so).
		b("210", "W1", "BTC", "withdraw", "WITHDRAW", "-0.0051", "0.00489", "-0.0001", y26.Add(24*time.Hour)),
		b("220", "E1", "USDT", "financial", "SAVINGS_SUBSCRIBE", "-200", "200", "0", y26.Add(48*time.Hour)),
		b("221", "E2", "USDT", "financial", "BATCH_INTEREST_USER_IN", "0.5", "200.5", "0", y26.Add(72*time.Hour)),
		b("230", "T1", "USDT", "transfer", "TRANSFER_OUT", "-50", "150.5", "0", y26.Add(96*time.Hour)),
		b("231", "T2", "USDT", "transfer", "TRANSFER_IN", "50", "200.5", "0", y26.Add(97*time.Hour)),
		b("240", "", "BGB", "other", "AIRDROP_REWARDS", "1.5", "1.5", "0", y26.Add(98*time.Hour)),
	}
	f.deposits = []record{{OrderID: "D1", TradeID: "0xdeposit", Coin: "USDT", Chain: "ERC20", Dest: "on_chain"}}
	f.withdrawals = []record{{OrderID: "W1", TradeID: "btctxhash", Coin: "BTC", Chain: "BTC", Dest: "on_chain", ToAddress: "bc1qdest"}}
	f.spot = []map[string]string{
		{"coin": "USDT", "available": "190.5", "frozen": "10", "locked": "0", "limitAvailable": "0", "uTime": "1"},
		{"coin": "BTC", "available": "0.00489", "frozen": "0", "locked": "0"},
		{"coin": "ETH", "available": "0.05", "frozen": "0", "locked": "0"},
		{"coin": "BGB", "available": "1", "frozen": "0", "locked": "0.5"},
	}
	f.earn = []map[string]string{{"coin": "USDT", "amount": "200"}}
}

func collect(t *testing.T, s *Source, since time.Time) map[string]model.Activity {
	t.Helper()
	acts := map[string]model.Activity{}
	err := s.Activities(context.Background(), source.Fetch{Since: since, Emit: func(a model.Activity) error {
		if _, dup := acts[a.NativeID]; dup {
			t.Errorf("duplicate native id %s", a.NativeID)
		}
		acts[a.NativeID] = a
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	return acts
}

func TestFullHistoryReconciles(t *testing.T) {
	billPage = 2
	t.Cleanup(func() { billPage = 500 })
	f := newFake(t)
	scenario(f)
	s := f.source(t, nil)
	acts := collect(t, s, time.Time{})

	get := func(id string, typ model.Type, side model.Side, sym, qty string) model.Activity {
		t.Helper()
		a, ok := acts[id]
		if !ok {
			t.Fatalf("missing %s", id)
		}
		if a.Type != typ || a.Side != side || a.Base.Asset.Symbol != sym || !a.Base.Qty.Equal(d(qty)) {
			t.Errorf("%s = %s %s %s %s, want %s %s %s %s", id, a.Type, a.Side, a.Base.Qty, a.Base.Asset.Symbol, typ, side, qty, sym)
		}
		return a
	}
	if a := get("bill:100", model.Deposit, "", "USDT", "1000"); a.TxID != "0xdeposit" || a.Network != "ERC20" {
		t.Errorf("deposit %+v", a)
	}
	if a := get("order:C1", model.Trade, model.Buy, "ETH", "0.05"); a.Quote.Asset.Symbol != "USDT" || !a.Quote.Qty.Equal(d("100")) {
		t.Errorf("convert %+v", a)
	}
	buy := get("order:O1", model.Trade, model.Buy, "BTC", "0.01")
	if !buy.Quote.Qty.Equal(d("500")) || buy.Fee == nil || buy.Fee.Asset.Symbol != "BTC" || !buy.Fee.Qty.Equal(d("0.00001")) {
		t.Errorf("buy quote %+v fee %+v", buy.Quote, buy.Fee)
	}
	wd := get("bill:210", model.Withdrawal, "", "BTC", "0.005")
	if wd.Fee == nil || !wd.Fee.Qty.Equal(d("0.0001")) || wd.TxID != "btctxhash" || wd.Address != "bc1qdest" {
		t.Errorf("withdrawal %+v", wd)
	}
	get("bill:221", model.Reward, "", "USDT", "0.5")
	get("bill:240", model.Reward, "", "BGB", "1.5")
	if len(acts) != 6 {
		t.Errorf("got %d activities: %v", len(acts), acts)
	}
	if acts["bill:220"].NativeID != "" || acts["bill:230"].NativeID != "" {
		t.Error("internal moves emitted")
	}

	// Windows of 90 days back to 2018, the busy one in pages.
	calls := f.calls["/api/v2/spot/account/bills"]
	first := calls[len(calls)-1].Get("startTime")
	if first != ms(opened) {
		t.Errorf("oldest window starts at %s", first)
	}
	paged := 0
	for _, q := range calls {
		if q.Get("idLessThan") != "" {
			paged++
		}
	}
	if paged == 0 {
		t.Error("no page asked with idLessThan")
	}

	bal, err := s.Balances(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]string{}
	for _, b := range bal {
		have[b.Asset.Symbol] = b.Qty.String()
	}
	if fmt.Sprint(have) != fmt.Sprint(map[string]string{"BGB": "1.5", "BTC": "0.00489", "ETH": "0.05", "USDT": "400.5"}) {
		t.Errorf("balances %v", have)
	}
	list := make([]model.Activity, 0, len(acts))
	for _, a := range acts {
		list = append(list, a)
	}
	if gaps := model.Reconcile(list, bal, decimal.Zero); len(gaps) != 0 {
		t.Fatalf("history does not add up to balances: %+v", gaps)
	}

	// Next run starts from the newest bill, minus the overlap.
	var st state
	json.Unmarshal(s.State(), &st)
	if newest, _ := strconv.ParseInt(f.bills[len(f.bills)-1].CTime, 10, 64); st.Last != newest {
		t.Fatalf("state %s", s.State())
	}
	f.calls = map[string][]url.Values{}
	s2 := f.source(t, s.State())
	again := collect(t, s2, now.Add(-time.Hour))
	if _, ok := again["bill:240"]; !ok || len(f.calls["/api/v2/spot/account/bills"]) > 3 {
		t.Errorf("incremental run: %d activities, %d calls", len(again), len(f.calls["/api/v2/spot/account/bills"]))
	}
	for _, q := range f.calls["/api/v2/spot/account/bills"] {
		from, _ := strconv.ParseInt(q.Get("startTime"), 10, 64)
		if time.UnixMilli(from).Before(time.UnixMilli(f.lastMs()).Add(-overlap - time.Second)) {
			t.Errorf("incremental run reads from %v", time.UnixMilli(from))
		}
	}
}

func (f *fake) lastMs() int64 {
	n, _ := strconv.ParseInt(f.bills[len(f.bills)-1].CTime, 10, 64)
	return n
}

func TestTestRefusesWriteKey(t *testing.T) {
	f := newFake(t)
	s := f.source(t, nil)
	f.authorities = []string{"stor", "wtor", "taxr", "cpor"}
	if err := s.Test(context.Background()); err != nil {
		t.Fatalf("read-only key refused: %v", err)
	}
	for _, auth := range [][]string{{"stor", "stow"}, {"wwow"}, {"p2p"}} {
		f.authorities = auth
		if err := s.Test(context.Background()); err == nil || !strings.Contains(err.Error(), "Read-only") {
			t.Errorf("%v accepted: %v", auth, err)
		}
	}
}

func TestBadSignature(t *testing.T) {
	f := newFake(t)
	src, _ := New(source.Config{Values: map[string]string{"api_key": testKey, "api_secret": "wrong", "passphrase": testPass}})
	s := src.(*Source)
	s.c.base = f.srv.URL
	s.c.sleep = func(context.Context, time.Duration) error { return nil }
	err := s.Test(context.Background())
	if err == nil || !strings.Contains(err.Error(), "secret key") {
		t.Fatalf("err = %v", err)
	}
}

func TestRequiredFields(t *testing.T) {
	if _, err := New(source.Config{Values: map[string]string{"api_key": "k", "api_secret": "s"}}); err == nil {
		t.Fatal("passphrase missing but accepted")
	}
}
