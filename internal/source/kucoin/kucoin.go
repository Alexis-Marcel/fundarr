// Package kucoin connects a KuCoin account through the REST API with a key
// that has only the "General" permission (read-only).
//
// History comes from the account ledgers (GET /api/v1/accounts/ledgers),
// which list every balance change of the funding (main) and trading
// accounts. KuCoin serves them in windows of 24 hours at most and only for
// the last year: older history stays visible as a balance correction.
// KuCoin is treated as one account: moves between its own accounts (main ↔
// trade ↔ margin) are not activities. Deposits and withdrawals get their
// transaction hash from /api/v1/deposits and /api/v1/withdrawals when it can
// be matched.
//
// Not read: the high-frequency trading account's own ledger
// (/api/v1/hf/accounts/ledgers), Earn and staking positions, futures.
package kucoin

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Alexis-Marcel/fundarr/internal/source"
	"github.com/Alexis-Marcel/fundarr/pkg/model"
	"github.com/shopspring/decimal"
)

const defaultBase = "https://api.kucoin.com"

func init() {
	source.Register(source.Definition{
		Kind:        "kucoin",
		Name:        "KuCoin",
		Category:    "exchange",
		Description: "Crypto exchange.",
		Fields: []source.Field{
			{Name: "api_key", Label: "API key"},
			{Name: "api_secret", Label: "API secret", Secret: true},
			{Name: "passphrase", Label: "API passphrase", Secret: true, Help: "The passphrase you chose when creating the key."},
			{Name: "key_version", Label: "Key version", Optional: true, Advanced: true,
				Help: "Shown in KuCoin's API Management page: 3 for new keys (the default), 2 for older ones."},
		},
		Setup: "In KuCoin, open Account → API Management → Create API. " +
			"Keep only the \"General\" permission (read-only): leave Spot, Margin, Futures, Earn, Transfer and Withdrawal off. " +
			"Restrict it to your server's IP if you can.",
		Limits: "KuCoin's API gives the last year of ledger history only, " +
			"and does not list coins held in Earn or staking or what the high-frequency trading account did.",
		Beta: true,
		New:  New,
	})
}

// New builds the connector from its settings.
func New(cfg source.Config) (source.Source, error) {
	key := strings.TrimSpace(cfg.Get("api_key"))
	secret := strings.TrimSpace(cfg.Get("api_secret"))
	pass := strings.TrimSpace(cfg.Get("passphrase"))
	if key == "" || secret == "" || pass == "" {
		return nil, errors.New("kucoin: API key, secret and passphrase are required")
	}
	version := strings.TrimSpace(cfg.Get("key_version"))
	switch version {
	case "":
		version = "3"
	case "2", "3":
	default:
		return nil, fmt.Errorf("kucoin: key version %q: 2 or 3 (version 1 keys no longer work)", version)
	}
	c := &client{base: defaultBase, key: key, secret: []byte(secret), pass: pass, version: version,
		http: cfg.HTTP, now: time.Now, sleep: sleepCtx}
	if c.http == nil {
		c.http = &http.Client{Timeout: 60 * time.Second}
	}
	s := &Source{c: c}
	if len(cfg.State) > 0 {
		if err := json.Unmarshal(cfg.State, &s.st); err != nil {
			return nil, fmt.Errorf("kucoin: bad saved state: %w", err)
		}
	}
	return s, nil
}

// Source is a configured KuCoin connector.
type Source struct {
	c  *client
	st state
}

// state is kept between runs.
type state struct {
	// Last is the time of the newest ledger entry processed (Unix ms).
	Last int64 `json:"last,omitempty"`
}

func (s *Source) State() []byte {
	b, _ := json.Marshal(s.st)
	return b
}

// ---- HTTP client

type client struct {
	base, key, pass, version string
	secret                   []byte
	http                     *http.Client
	now                      func() time.Time
	sleep                    func(context.Context, time.Duration) error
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

// sign is base64(HMAC-SHA256(secret, msg)): the request signature over
// timestamp + METHOD + endpoint (with its query) + body, and the passphrase.
func sign(secret []byte, msg string) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(msg))
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

// APIError is an error KuCoin reported.
type APIError struct {
	Path, Code, Msg string
	Hint            string // what to do about it, when known
}

func (e *APIError) Error() string {
	if e.Hint != "" {
		return fmt.Sprintf("kucoin %s: %s (%s %s)", e.Path, e.Hint, e.Code, e.Msg)
	}
	return fmt.Sprintf("kucoin %s: %s %s", e.Path, e.Code, e.Msg)
}

var hints = map[string]string{
	"400001": "authentication headers missing",
	"400002": "the server's clock is off: check its time",
	"400003": "unknown API key: check it was copied whole",
	"400004": "wrong passphrase: give the one chosen when creating the key",
	"400005": "bad signature: check the secret was copied whole",
	"400006": "this server's IP is not in the key's IP list",
	"400007": "this API key lacks the General permission",
	"400008": "version 1 keys no longer work: create a new key",
	"400009": "wrong key version: set the one KuCoin's API page shows",
}

// get sends a signed GET of path with query q and decodes "data" into out.
func (c *client) get(ctx context.Context, path string, q url.Values, out any) error {
	endpoint := path
	if len(q) > 0 {
		endpoint += "?" + q.Encode()
	}
	backoff := 2 * time.Second
	for attempt := 0; ; attempt++ {
		ts := strconv.FormatInt(c.now().UnixMilli(), 10)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+endpoint, nil)
		if err != nil {
			return err
		}
		// The signature covers the query as sent, decoded (KuCoin's rule).
		signed, _ := url.PathUnescape(endpoint)
		req.Header.Set("KC-API-KEY", c.key)
		req.Header.Set("KC-API-SIGN", sign(c.secret, ts+http.MethodGet+signed))
		req.Header.Set("KC-API-TIMESTAMP", ts)
		req.Header.Set("KC-API-PASSPHRASE", sign(c.secret, c.pass))
		req.Header.Set("KC-API-KEY-VERSION", c.version)
		req.Header.Set("Accept", "application/json")
		wait, err := c.send(req, path, out)
		if wait > 0 && attempt < 5 {
			if err := c.sleep(ctx, max(wait, backoff)); err != nil {
				return err
			}
			backoff *= 2
			continue
		}
		return err
	}
}

// send runs one request; wait > 0 says trying again after it may help (rate
// limit, server busy, network trouble).
func (c *client) send(req *http.Request, path string, out any) (wait time.Duration, err error) {
	resp, err := c.http.Do(req)
	if err != nil {
		if req.Context().Err() != nil {
			return 0, req.Context().Err()
		}
		return time.Second, fmt.Errorf("kucoin %s: %w", path, err)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	resp.Body.Close()
	if err != nil {
		return time.Second, fmt.Errorf("kucoin %s: %w", path, err)
	}
	var env struct {
		Code string          `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	jsonErr := json.Unmarshal(raw, &env)
	if resp.StatusCode == http.StatusTooManyRequests || env.Code == "429000" {
		wait = time.Second
		if ms, err := strconv.ParseInt(resp.Header.Get("gw-ratelimit-reset"), 10, 64); err == nil && ms > 0 {
			wait = time.Duration(ms) * time.Millisecond
		}
		return wait, fmt.Errorf("kucoin %s: rate limited", path)
	}
	if resp.StatusCode/100 == 5 || env.Code == "500000" {
		return time.Second, fmt.Errorf("kucoin %s: HTTP %d: %s", path, resp.StatusCode, snippet(raw))
	}
	if jsonErr != nil {
		return 0, fmt.Errorf("kucoin %s: HTTP %d: %s", path, resp.StatusCode, snippet(raw))
	}
	if env.Code != "200000" {
		return 0, &APIError{Path: path, Code: env.Code, Msg: env.Msg, Hint: hints[env.Code]}
	}
	if out == nil {
		return 0, nil
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return 0, fmt.Errorf("kucoin %s: unexpected data: %w", path, err)
	}
	return 0, nil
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

func msTime(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

func progress(f source.Fetch, format string, args ...any) {
	if f.Progress != nil {
		f.Progress(format, args...)
	}
}

// ---- Test

// Test reads the key's own description and refuses any permission beyond
// General (reading).
func (s *Source) Test(ctx context.Context) error {
	var info struct {
		Permission string `json:"permission"`
	}
	if err := s.c.get(ctx, "/api/v1/user/api-key", nil, &info); err != nil {
		return err
	}
	var extra []string
	for _, p := range strings.Split(info.Permission, ",") {
		if p = strings.TrimSpace(p); p != "" && !strings.EqualFold(p, "General") {
			extra = append(extra, p)
		}
	}
	if len(extra) > 0 {
		return fmt.Errorf("kucoin: this API key can also use %s; create a key with only the General permission",
			strings.Join(extra, ", "))
	}
	return nil
}

// ---- Balances

// Balances sums every account KuCoin lists (main, trade, margin…) per coin.
func (s *Source) Balances(ctx context.Context) ([]model.Balance, error) {
	var accts []struct {
		Currency string `json:"currency"`
		Type     string `json:"type"`
		Balance  string `json:"balance"`
	}
	if err := s.c.get(ctx, "/api/v1/accounts", nil, &accts); err != nil {
		return nil, err
	}
	total := map[string]decimal.Decimal{}
	for _, a := range accts {
		sym := strings.ToUpper(strings.TrimSpace(a.Currency))
		if sym == "" {
			continue
		}
		total[sym] = total[sym].Add(dec(a.Balance))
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
