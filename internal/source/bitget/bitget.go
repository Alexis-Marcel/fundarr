// Package bitget connects a Bitget account through the v2 ("Classic") REST
// API with a read-only key.
//
// History comes from the spot account's bills (GET
// /api/v2/spot/account/bills), which list every balance change of the spot
// account: trades, converts, deposits, withdrawals, Earn interest, rewards.
// Bills are read in 90-day windows (the most the API allows) back to 2018,
// when Bitget opened. Deposits and withdrawals get their chain and
// transaction hash from the wallet records when the API gives them.
//
// The spot account and Earn are treated as one account: moves between them
// are not activities, and Earn holdings are added to the balances. Futures,
// copy trading and bots are separate accounts that are not read: coins moved
// there leave the spot history as a correction.
//
// Bitget does not document the sign of a bill's size and fees. Fundarr reads
// size as the signed change of the balance and fees as charged on top of it
// (whatever its sign); when a bill's balance shows the fee was already in the
// size, that is used instead.
package bitget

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
	"sync"
	"time"

	"github.com/Alexis-Marcel/fundarr/internal/source"
	"github.com/Alexis-Marcel/fundarr/pkg/model"
	"github.com/shopspring/decimal"
)

const defaultBase = "https://api.bitget.com"

func init() {
	source.Register(source.Definition{
		Kind:        "bitget",
		Name:        "Bitget",
		Category:    "exchange",
		Description: "Crypto exchange.",
		Fields: []source.Field{
			{Name: "api_key", Label: "API key"},
			{Name: "api_secret", Label: "Secret key", Secret: true},
			{Name: "passphrase", Label: "Passphrase", Secret: true},
		},
		Setup: "In Bitget, open Profile → API keys → Create API key (system-generated). " +
			"Choose \"Read-only\", set a passphrase, and bind the key to your server's IP if you can.",
		Limits: "Bitget's API reads the spot account and Earn only: futures, copy trading and bots are not read. " +
			"It gives no transaction hash for some deposits and withdrawals.",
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
		return nil, errors.New("bitget: API key, secret key and passphrase are required")
	}
	c := &client{base: defaultBase, key: key, secret: secret, pass: pass, http: cfg.HTTP, now: time.Now, sleep: sleepCtx}
	if c.http == nil {
		c.http = source.NewHTTP()
	}
	s := &Source{c: c}
	if len(cfg.State) > 0 {
		if err := json.Unmarshal(cfg.State, &s.st); err != nil {
			return nil, fmt.Errorf("bitget: bad saved state: %w", err)
		}
	}
	return s, nil
}

// Source is a configured Bitget connector.
type Source struct {
	c  *client
	st state
}

// state is kept between runs.
type state struct {
	// Last is the time of the newest bill processed (Unix milliseconds).
	Last int64 `json:"last,omitempty"`
}

func (s *Source) State() []byte {
	b, _ := json.Marshal(s.st)
	return b
}

// ---- HTTP client

type client struct {
	base, key, secret, pass string
	http                    *http.Client
	now                     func() time.Time
	sleep                   func(context.Context, time.Duration) error

	mu   sync.Mutex
	last time.Time // when the last call was sent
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

// APIError is an error reported by Bitget.
type APIError struct {
	Path, Code, Text string
	Msg              string // what to do about it, when known
}

func (e *APIError) Error() string {
	if e.Msg != "" {
		return fmt.Sprintf("bitget %s: %s (%s %s)", e.Path, e.Msg, e.Code, e.Text)
	}
	return fmt.Sprintf("bitget %s: %s %s", e.Path, e.Code, e.Text)
}

// sign returns ACCESS-SIGN: base64 of HMAC-SHA256 over timestamp, method,
// path (with "?" and the query when there is one) and body.
func sign(secret, ts, method, path, query, body string) string {
	pre := ts + strings.ToUpper(method) + path
	if query != "" {
		pre += "?" + query
	}
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(pre + body))
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

// gap between calls: the strictest endpoint used allows 5 per second.
const gap = 220 * time.Millisecond

func (c *client) throttle(ctx context.Context) error {
	c.mu.Lock()
	now := c.now()
	wait := c.last.Add(gap).Sub(now)
	if wait < 0 {
		wait = 0
	}
	c.last = now.Add(wait)
	c.mu.Unlock()
	if wait > 0 {
		return c.sleep(ctx, wait)
	}
	return nil
}

// get sends a signed GET and decodes "data" into out.
func (c *client) get(ctx context.Context, path string, q url.Values, out any) error {
	query := q.Encode()
	backoff := 2 * time.Second
	for attempt := 0; ; attempt++ {
		if err := c.throttle(ctx); err != nil {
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
		req.Header.Set("ACCESS-KEY", c.key)
		req.Header.Set("ACCESS-SIGN", sign(c.secret, ts, http.MethodGet, path, query, ""))
		req.Header.Set("ACCESS-TIMESTAMP", ts)
		req.Header.Set("ACCESS-PASSPHRASE", c.pass)
		req.Header.Set("locale", "en-US")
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
		return true, fmt.Errorf("bitget %s: %w", path, err)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	resp.Body.Close()
	if err != nil {
		return true, fmt.Errorf("bitget %s: %w", path, err)
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode/100 == 5 {
		return true, fmt.Errorf("bitget %s: HTTP %d: %s", path, resp.StatusCode, snippet(raw))
	}
	var env struct {
		Code    string          `json:"code"`
		Msg     string          `json:"msg"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return false, fmt.Errorf("bitget %s: HTTP %d: %s", path, resp.StatusCode, snippet(raw))
	}
	if env.Code != "00000" {
		e := &APIError{Path: path, Code: env.Code, Text: env.Msg}
		if e.Text == "" {
			e.Text = env.Message
		}
		switch env.Code {
		case "429":
			return true, e
		case "40006", "40037", "40041":
			e.Msg = "unknown API key: check it was copied whole"
		case "40009":
			e.Msg = "bad signature: check the secret key was copied whole"
		case "40012":
			e.Msg = "wrong API key or passphrase"
		case "40014", "40025", "40040":
			e.Msg = "this API key lacks a permission"
		case "40018", "40038":
			e.Msg = "this server's IP is not allowed for the key: add it to the key's IP list"
		case "40008", "40005":
			e.Msg = "the request time was refused: check the server's clock"
		}
		return false, e
	}
	if resp.StatusCode/100 != 2 {
		return false, fmt.Errorf("bitget %s: HTTP %d", path, resp.StatusCode)
	}
	if out == nil {
		return false, nil
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return false, fmt.Errorf("bitget %s: unexpected data: %w", path, err)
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

// writeAuthorities are what a read-only key must not hold: the read ones
// end in "r" (stor, wtor, taxr…).
func writeAuthority(a string) bool {
	a = strings.ToLower(strings.TrimSpace(a))
	return strings.HasSuffix(a, "w") || a == "p2p"
}

// Test checks the key and refuses one that can trade, transfer or withdraw.
func (s *Source) Test(ctx context.Context) error {
	var info struct {
		Authorities []string `json:"authorities"`
	}
	if err := s.c.get(ctx, "/api/v2/spot/account/info", nil, &info); err != nil {
		return err
	}
	var bad []string
	for _, a := range info.Authorities {
		if writeAuthority(a) {
			bad = append(bad, a)
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("bitget: this key can do more than read (%s): create a \"Read-only\" key", strings.Join(bad, ", "))
	}
	return nil
}

// ---- Balances

func (s *Source) Balances(ctx context.Context) ([]model.Balance, error) {
	var spot []struct {
		Coin      string `json:"coin"`
		Available string `json:"available"`
		Frozen    string `json:"frozen"`
		Locked    string `json:"locked"`
	}
	if err := s.c.get(ctx, "/api/v2/spot/account/assets", url.Values{"assetType": {"all"}}, &spot); err != nil {
		return nil, err
	}
	total := map[string]decimal.Decimal{}
	for _, b := range spot {
		sym := strings.ToUpper(b.Coin)
		total[sym] = total[sym].Add(dec(b.Available)).Add(dec(b.Frozen)).Add(dec(b.Locked))
	}
	var earn []struct {
		Coin   string `json:"coin"`
		Amount string `json:"amount"`
	}
	if err := s.c.get(ctx, "/api/v2/earn/account/assets", nil, &earn); err != nil {
		// Earn is not offered to every account (sub-accounts): what it would
		// hold then shows as a gap rather than stopping the check.
		var ae *APIError
		if !errors.As(err, &ae) {
			return nil, err
		}
	}
	for _, b := range earn {
		sym := strings.ToUpper(b.Coin)
		total[sym] = total[sym].Add(dec(b.Amount))
	}
	out := make([]model.Balance, 0, len(total))
	for sym, v := range total {
		if sym != "" && v.IsPositive() {
			out = append(out, model.Balance{Amount: model.Amount{Asset: model.CryptoOrFiat(sym), Qty: v}})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Asset.Symbol < out[j].Asset.Symbol })
	return out, nil
}
