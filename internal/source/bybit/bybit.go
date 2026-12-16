// Package bybit connects a Bybit account through the v5 REST API with a
// Read-Only key. Bybit is treated as one account: the Unified Trading
// account and the Funding account are summed, and transfers between them
// are not activities.
//
// History comes from:
//   - the Unified account's transaction log (GET /v5/account/transaction-log),
//     which lists every balance change of that account: spot trades,
//     converts, interest, bonuses, airdrops, derivatives profit and loss;
//     queried 7 days at a time, as far back as Bybit keeps it (2 years);
//   - deposits and withdrawals (GET /v5/asset/deposit/query-record and
//     /v5/asset/withdraw/query-record), with their chain, hash and fee,
//     queried 30 days at a time over the same 2 years.
//
// Not read: the Funding account's own trades (P2P, some converts), Earn
// positions (coins placed in Earn leave the Unified account and are not
// counted in the balances), sub-accounts.
package bybit

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Alexis-Marcel/fundarr/internal/source"
	"github.com/Alexis-Marcel/fundarr/pkg/model"
	"github.com/shopspring/decimal"
)

const defaultBase = "https://api.bybit.com"

func init() {
	source.Register(source.Definition{
		Kind:        "bybit",
		Name:        "Bybit",
		Category:    "exchange",
		Description: "Crypto exchange.",
		Fields: []source.Field{
			{Name: "api_key", Label: "API key"},
			{Name: "api_secret", Label: "API secret", Secret: true},
		},
		Setup: "In Bybit, open Account → API → Create New Key → System-generated API Keys. " +
			"Choose \"Read-Only\" and leave every box unticked; bind it to your server's IP if you can. " +
			"Fundarr refuses a key that can trade or withdraw.",
		Limits: "Bybit keeps 2 years of history. Coins placed in Earn and the Funding account's own trades " +
			"(P2P, some converts) are not read, so they show as corrections.",
		Beta: true,
		New:  New,
	})
}

// New builds the connector from its settings.
func New(cfg source.Config) (source.Source, error) {
	key := strings.TrimSpace(cfg.Get("api_key"))
	secret := strings.TrimSpace(cfg.Get("api_secret"))
	if key == "" || secret == "" {
		return nil, errors.New("bybit: API key and secret are required")
	}
	c := &client{base: defaultBase, key: key, secret: []byte(secret), http: cfg.HTTP, now: time.Now, sleep: sleepCtx}
	if c.http == nil {
		c.http = &http.Client{Timeout: 60 * time.Second}
	}
	s := &Source{c: c}
	if len(cfg.State) > 0 {
		if err := json.Unmarshal(cfg.State, &s.st); err != nil {
			return nil, fmt.Errorf("bybit: bad saved state: %w", err)
		}
	}
	return s, nil
}

// Source is a configured Bybit connector.
type Source struct {
	c  *client
	st state
}

// state is kept between runs.
type state struct {
	// Last is the time of the newest record processed (Unix ms).
	Last int64 `json:"last,omitempty"`
}

func (s *Source) State() []byte {
	b, _ := json.Marshal(s.st)
	return b
}

// ---- HTTP client

type client struct {
	base, key string
	secret    []byte
	http      *http.Client
	now       func() time.Time
	sleep     func(context.Context, time.Duration) error

	mu   sync.Mutex
	last map[string]time.Time // when each path was last called
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

const recvWindow = "5000"

// sign returns X-BAPI-SIGN for a GET: HMAC-SHA256 (lowercase hex) of
// timestamp + key + recv window + query string.
func sign(secret []byte, ts, key, recv, query string) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(ts + key + recv + query))
	return hex.EncodeToString(m.Sum(nil))
}

// APIError is an error Bybit reports in retCode.
type APIError struct {
	Path string
	Code int
	Msg  string
	Hint string // what to do about it, when known
}

func (e *APIError) Error() string {
	if e.Hint != "" {
		return fmt.Sprintf("bybit %s: %s (%d %s)", e.Path, e.Hint, e.Code, e.Msg)
	}
	return fmt.Sprintf("bybit %s: %d %s", e.Path, e.Code, e.Msg)
}

// interval spaces calls to the endpoints with low limits (per UID: deposit
// records 100 a minute, withdrawal records 300 a minute).
func interval(path string) time.Duration {
	switch path {
	case "/v5/asset/deposit/query-record":
		return 700 * time.Millisecond
	case "/v5/asset/withdraw/query-record":
		return 250 * time.Millisecond
	case "/v5/asset/transfer/query-account-coins-balance":
		return 250 * time.Millisecond
	}
	return 50 * time.Millisecond
}

func (c *client) throttle(ctx context.Context, path string) error {
	c.mu.Lock()
	if c.last == nil {
		c.last = map[string]time.Time{}
	}
	now := c.now()
	var wait time.Duration
	if prev, ok := c.last[path]; ok {
		if d := prev.Add(interval(path)).Sub(now); d > 0 {
			wait = d
		}
	}
	c.last[path] = now.Add(wait)
	c.mu.Unlock()
	if wait > 0 {
		return c.sleep(ctx, wait)
	}
	return nil
}

// get sends a signed GET and decodes "result" into out.
func (c *client) get(ctx context.Context, path string, q url.Values, out any) error {
	query := q.Encode()
	backoff := 2 * time.Second
	for attempt := 0; ; attempt++ {
		if err := c.throttle(ctx, path); err != nil {
			return err
		}
		u := c.base + path
		if query != "" {
			u += "?" + query
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return err
		}
		ts := strconv.FormatInt(c.now().UnixMilli(), 10)
		req.Header.Set("X-BAPI-API-KEY", c.key)
		req.Header.Set("X-BAPI-TIMESTAMP", ts)
		req.Header.Set("X-BAPI-RECV-WINDOW", recvWindow)
		req.Header.Set("X-BAPI-SIGN", sign(c.secret, ts, c.key, recvWindow, query))
		req.Header.Set("Accept", "application/json")
		retry, err := c.send(req, path, out)
		if retry && attempt < 5 {
			if err := c.sleep(ctx, backoff); err != nil {
				return err
			}
			backoff *= 2
			continue
		}
		return err
	}
}

// send runs one request; retry says whether trying again may help.
func (c *client) send(req *http.Request, path string, out any) (retry bool, err error) {
	resp, err := c.http.Do(req)
	if err != nil {
		if req.Context().Err() != nil {
			return false, req.Context().Err()
		}
		return true, fmt.Errorf("bybit %s: %w", path, err)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	resp.Body.Close()
	if err != nil {
		return true, fmt.Errorf("bybit %s: %w", path, err)
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode/100 == 5 {
		return true, fmt.Errorf("bybit %s: HTTP %d: %s", path, resp.StatusCode, snippet(raw))
	}
	var env struct {
		RetCode int             `json:"retCode"`
		RetMsg  string          `json:"retMsg"`
		Result  json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		if resp.StatusCode == http.StatusForbidden {
			return false, fmt.Errorf("bybit %s: HTTP 403: too many calls from this IP, or a region Bybit refuses (wait 10 minutes)", path)
		}
		return false, fmt.Errorf("bybit %s: HTTP %d: %s", path, resp.StatusCode, snippet(raw))
	}
	if env.RetCode != 0 {
		e := &APIError{Path: path, Code: env.RetCode, Msg: env.RetMsg}
		switch env.RetCode {
		case 10006, 10018, 10016:
			return true, e
		case 10003:
			e.Hint = "unknown API key: check it was copied whole"
		case 10004:
			e.Hint = "bad signature: check the secret was copied whole"
		case 10005:
			e.Hint = "this API key lacks a permission"
		case 10010:
			e.Hint = "this API key is bound to other IP addresses: add your server's"
		case 10002:
			e.Hint = "the server's clock is off"
		case 33004, -2015:
			e.Hint = "this API key has expired: create a new one"
		}
		return false, e
	}
	if resp.StatusCode/100 != 2 {
		return false, fmt.Errorf("bybit %s: HTTP %d", path, resp.StatusCode)
	}
	if out == nil {
		return false, nil
	}
	if err := json.Unmarshal(env.Result, out); err != nil {
		return false, fmt.Errorf("bybit %s: unexpected result: %w", path, err)
	}
	return false, nil
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

// ---- small helpers

func dec(s string) decimal.Decimal {
	d, err := decimal.NewFromString(strings.TrimSpace(s))
	if err != nil {
		return decimal.Zero
	}
	return d
}

// msTime reads Bybit's Unix milliseconds, written as a string.
func msTime(s string) time.Time {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || n <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(n).UTC()
}

func progress(f source.Fetch, format string, args ...any) {
	if f.Progress != nil {
		f.Progress(format, args...)
	}
}

// ---- Test

// Test checks the key and refuses one that is not read-only.
func (s *Source) Test(ctx context.Context) error {
	var res struct {
		ReadOnly int `json:"readOnly"`
	}
	if err := s.c.get(ctx, "/v5/user/query-api", nil, &res); err != nil {
		return err
	}
	if res.ReadOnly != 1 {
		return errors.New("bybit: this API key can trade or withdraw: create a Read-Only key for Fundarr")
	}
	return nil
}

// ---- Balances

// Balances sums the Unified Trading account and the Funding account.
func (s *Source) Balances(ctx context.Context) ([]model.Balance, error) {
	total := map[string]decimal.Decimal{}
	var uta struct {
		List []struct {
			Coin []struct {
				Coin          string `json:"coin"`
				WalletBalance string `json:"walletBalance"`
			} `json:"coin"`
		} `json:"list"`
	}
	if err := s.c.get(ctx, "/v5/account/wallet-balance", url.Values{"accountType": {"UNIFIED"}}, &uta); err != nil {
		return nil, err
	}
	for _, l := range uta.List {
		for _, c := range l.Coin {
			if sym := strings.ToUpper(c.Coin); sym != "" {
				total[sym] = total[sym].Add(dec(c.WalletBalance))
			}
		}
	}
	var fund struct {
		Balance []struct {
			Coin          string `json:"coin"`
			WalletBalance string `json:"walletBalance"`
		} `json:"balance"`
	}
	if err := s.c.get(ctx, "/v5/asset/transfer/query-account-coins-balance", url.Values{"accountType": {"FUND"}}, &fund); err != nil {
		return nil, err
	}
	for _, c := range fund.Balance {
		if sym := strings.ToUpper(c.Coin); sym != "" {
			total[sym] = total[sym].Add(dec(c.WalletBalance))
		}
	}
	out := make([]model.Balance, 0, len(total))
	for sym, v := range total {
		if v.IsPositive() {
			out = append(out, model.Balance{Amount: model.Amount{Asset: model.CryptoOrFiat(sym), Qty: v}})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Asset.Symbol < out[j].Asset.Symbol })
	return out, nil
}
