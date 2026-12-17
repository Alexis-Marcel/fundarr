// Package cryptocom connects a Crypto.com Exchange account through the
// Exchange API v1 with a read-only key ("Can Read", the default of a new
// key). The Crypto.com App has no API: its history comes only as a CSV
// export, which this source does not read.
//
// History comes from:
//   - private/get-trades: spot trades, with their fee in its own asset;
//   - private/get-deposit-history and private/get-withdrawal-history:
//     completed deposits and withdrawals (withdrawals carry the hash).
//
// The API keeps only the last 6 months: anything older shows up as balance
// corrections. Derivatives trades (instruments without a base_quote pair,
// like BTCUSD-PERP) are not read.
package cryptocom

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Alexis-Marcel/fundarr/internal/source"
	"github.com/Alexis-Marcel/fundarr/pkg/model"
	"github.com/shopspring/decimal"
)

const defaultBase = "https://api.crypto.com/exchange/v1/"

func init() {
	source.Register(source.Definition{
		Kind:        "cryptocom",
		Name:        "Crypto.com Exchange",
		Category:    "exchange",
		Description: "Crypto exchange (the Exchange, not the Crypto.com App).",
		Beta:        true,
		Fields: []source.Field{
			{Name: "api_key", Label: "API key"},
			{Name: "api_secret", Label: "Secret key", Secret: true},
		},
		Setup: "This reads the Crypto.com Exchange, not the Crypto.com App (the App has no API, only a CSV export). " +
			"On the Exchange website, open User Center → API → Create a new API key. " +
			"A new key can only read (\"Can Read\"): leave trading and withdrawal off.",
		Limits: "Crypto.com's API keeps only the last 6 months of history: what is older shows up as balance corrections. " +
			"It cannot tell whether a key may trade or withdraw, so check the key only reads. Derivatives trades are not read.",
		New: New,
	})
}

// New builds the connector from its settings.
func New(cfg source.Config) (source.Source, error) {
	key := strings.TrimSpace(cfg.Get("api_key"))
	secret := strings.TrimSpace(cfg.Get("api_secret"))
	if key == "" || secret == "" {
		return nil, errors.New("crypto.com: API key and secret key are required")
	}
	c := &client{base: defaultBase, key: key, secret: []byte(secret), http: cfg.HTTP, now: time.Now, sleep: sleepCtx}
	if c.http == nil {
		c.http = &http.Client{Timeout: 60 * time.Second}
	}
	s := &Source{c: c}
	if len(cfg.State) > 0 {
		if err := json.Unmarshal(cfg.State, &s.st); err != nil {
			return nil, fmt.Errorf("crypto.com: bad saved state: %w", err)
		}
	}
	return s, nil
}

// Source is a configured Crypto.com Exchange connector.
type Source struct {
	c  *client
	st state
}

// state is kept between runs.
type state struct {
	// Last is the time of the newest record read (Unix milliseconds).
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
	id   int64
	last map[string]time.Time // last call per method, for the rate limits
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

// APIError is an error reported by Crypto.com in the response body.
type APIError struct {
	Method  string
	Code    int
	Message string
	Msg     string // what to do about it, when known
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("crypto.com %s: %d %s", e.Method, e.Code, e.Message)
	if e.Msg != "" {
		s = fmt.Sprintf("crypto.com %s: %s (%d %s)", e.Method, e.Msg, e.Code, e.Message)
	}
	return s
}

// paramString joins params as the signature needs them: keys in ascending
// order, each followed by its value, no separators. Fundarr only sends
// flat string values.
func paramString(params map[string]string) string {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteString(params[k])
	}
	return b.String()
}

// sign returns sig: hex HMAC-SHA256 of method + id + api_key + params + nonce.
func sign(secret []byte, method string, id int64, key string, params map[string]string, nonce int64) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(method + strconv.FormatInt(id, 10) + key + paramString(params) + strconv.FormatInt(nonce, 10)))
	return hex.EncodeToString(m.Sum(nil))
}

// minGap is the time between two calls of a method: get-trades allows 1
// per second, other private methods 3 per 100 ms.
func minGap(method string) time.Duration {
	if method == "private/get-trades" {
		return 1100 * time.Millisecond
	}
	return 50 * time.Millisecond
}

func (c *client) throttle(ctx context.Context, method string) error {
	c.mu.Lock()
	if c.last == nil {
		c.last = map[string]time.Time{}
	}
	now := c.now()
	var wait time.Duration
	if prev, ok := c.last[method]; ok {
		wait = prev.Add(minGap(method)).Sub(now)
	}
	if wait < 0 {
		wait = 0
	}
	c.last[method] = now.Add(wait)
	c.mu.Unlock()
	if wait > 0 {
		return c.sleep(ctx, wait)
	}
	return nil
}

// Error codes worth a clear message.
var messages = map[int]string{
	40101: "unknown API key or bad signature: check both keys were copied whole",
	40102: "the server's clock is off by more than a minute: sync it (NTP)",
	40103: "this server's IP is not on the key's whitelist",
	40104: "this API key is disabled",
	40107: "this API key lacks a permission",
}

// call sends a signed request and decodes "result" into out.
func (c *client) call(ctx context.Context, method string, params map[string]string, out any) error {
	if params == nil {
		params = map[string]string{}
	}
	backoff := 2 * time.Second
	for attempt := 0; ; attempt++ {
		if err := c.throttle(ctx, method); err != nil {
			return err
		}
		c.mu.Lock()
		c.id++
		id := c.id
		c.mu.Unlock()
		nonce := c.now().UnixMilli()
		body, _ := json.Marshal(map[string]any{
			"id": id, "method": method, "api_key": c.key, "params": params, "nonce": nonce,
			"sig": sign(c.secret, method, id, c.key, params, nonce),
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+method, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		retry, err := c.send(req, method, out)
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
func (c *client) send(req *http.Request, method string, out any) (retry bool, err error) {
	resp, err := c.http.Do(req)
	if err != nil {
		if req.Context().Err() != nil {
			return false, req.Context().Err()
		}
		return true, fmt.Errorf("crypto.com %s: %w", method, err)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	resp.Body.Close()
	if err != nil {
		return true, fmt.Errorf("crypto.com %s: %w", method, err)
	}
	var env struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Result  json.RawMessage `json:"result"`
	}
	jsonErr := json.Unmarshal(raw, &env)
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode/100 == 5 || env.Code == 42901 {
		return true, fmt.Errorf("crypto.com %s: HTTP %d: %s", method, resp.StatusCode, snippet(raw))
	}
	if jsonErr != nil {
		return false, fmt.Errorf("crypto.com %s: HTTP %d: %s", method, resp.StatusCode, snippet(raw))
	}
	if env.Code != 0 {
		return false, &APIError{Method: method, Code: env.Code, Message: env.Message, Msg: messages[env.Code]}
	}
	if resp.StatusCode/100 != 2 {
		return false, fmt.Errorf("crypto.com %s: HTTP %d", method, resp.StatusCode)
	}
	if out == nil {
		return false, nil
	}
	if err := json.Unmarshal(env.Result, out); err != nil {
		return false, fmt.Errorf("crypto.com %s: unexpected result: %w", method, err)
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

// num is a value Crypto.com writes either as a string or as a number.
type num string

func (n *num) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "null" {
		s = ""
	}
	*n = num(s)
	return nil
}

func (n num) dec() decimal.Decimal {
	d, err := decimal.NewFromString(strings.TrimSpace(string(n)))
	if err != nil {
		return decimal.Zero
	}
	return d
}

func (n num) int() int64 {
	v, _ := strconv.ParseInt(strings.TrimSpace(string(n)), 10, 64)
	return v
}

func msTime(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

func progress(f source.Fetch, format string, args ...any) {
	if f.Progress != nil {
		f.Progress(format, args...)
	}
}

// ---- Test

// Test checks the key with the balances (every key can read them).
func (s *Source) Test(ctx context.Context) error {
	return s.c.call(ctx, "private/user-balance", nil, nil)
}

// ---- Balances

func (s *Source) Balances(ctx context.Context) ([]model.Balance, error) {
	var res struct {
		Data []struct {
			Positions []struct {
				Instrument string `json:"instrument_name"`
				Quantity   num    `json:"quantity"`
			} `json:"position_balances"`
		} `json:"data"`
	}
	if err := s.c.call(ctx, "private/user-balance", nil, &res); err != nil {
		return nil, err
	}
	total := map[string]decimal.Decimal{}
	for _, d := range res.Data {
		for _, p := range d.Positions {
			sym := strings.ToUpper(strings.TrimSpace(p.Instrument))
			if sym == "" {
				continue
			}
			total[sym] = total[sym].Add(p.Quantity.dec())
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
