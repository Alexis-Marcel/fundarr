// Package trading212 reads a Trading 212 Invest or Stocks ISA account
// through Trading 212's public API (v0, in beta), with a key that only has
// read permissions.
//
// History comes from three lists, newest first, paged with nextPagePath:
//   - GET /equity/history/orders: filled orders become trades, their
//     taxes and charges (stamp duty, French transaction tax, currency
//     conversion fee…) the trade's fee;
//   - GET /equity/history/dividends;
//   - GET /equity/history/transactions: deposits, withdrawals, fees,
//     interest on free cash and share lending interest.
//
// Balances are the open positions (by ISIN) and the cash of the account
// summary. Trading 212 gives every value in the account's primary currency.
//
// Not read: CFD accounts (not offered by the API), pies as such (their
// shares and cash are counted in the account), the instrument currency of
// a fill (the account currency is used).
package trading212

import (
	"context"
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

const defaultBase = "https://live.trading212.com/api/v0"

func init() {
	source.Register(source.Definition{
		Kind:        "trading212",
		Name:        "Trading 212",
		Category:    "broker",
		Beta:        true,
		Description: "Stocks and ETFs (Invest and Stocks ISA accounts).",
		Fields: []source.Field{
			{Name: "api_key", Label: "API key"},
			{Name: "api_secret", Label: "API secret", Secret: true},
			{Name: "base_url", Label: "API URL", Optional: true, Advanced: true,
				Help: "leave empty; https://demo.trading212.com/api/v0 for a practice account"},
		},
		Setup: "In Trading 212, open Settings → API (Beta) → Generate API key, on the Invest or Stocks ISA account. " +
			"Give it only the read permissions (account, portfolio, history of orders, dividends and transactions, metadata) " +
			"and leave order placement off: Trading 212 does not let Fundarr see a key's permissions, so it cannot refuse one that trades. " +
			"Restrict it to your server's IP if you can. The secret is shown only once.",
		Limits: "Trading 212 gives values in the account's currency only, and no CFD account. " +
			"The API is in beta: a corporate action it reports oddly shows up as a correction.",
		New: New,
	})
}

// New builds the connector from its settings.
func New(cfg source.Config) (source.Source, error) {
	key := strings.TrimSpace(cfg.Get("api_key"))
	secret := strings.TrimSpace(cfg.Get("api_secret"))
	if key == "" || secret == "" {
		return nil, errors.New("trading212: the API key and its secret are required")
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.Get("base_url")), "/")
	if base == "" {
		base = defaultBase
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, errors.New("trading212: the API URL is not valid")
	}
	c := &client{base: base, root: u.Scheme + "://" + u.Host, auth: "Basic " + base64.StdEncoding.EncodeToString([]byte(key+":"+secret)),
		http: cfg.HTTP, now: time.Now, sleep: sleepCtx, last: map[string]time.Time{}}
	if c.http == nil {
		c.http = source.NewHTTP()
	}
	return &Source{c: c}, nil
}

// Source is a configured Trading 212 connector.
type Source struct {
	c *client
}

// State implements source.Source: the engine's last sync time is enough.
func (s *Source) State() []byte { return nil }

// ---- HTTP client

type client struct {
	base, root, auth string
	http             *http.Client
	now              func() time.Time
	sleep            func(context.Context, time.Duration) error

	mu   sync.Mutex
	last map[string]time.Time // last call per endpoint, for pacing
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

// pace is the documented limit of each endpoint read, as the time between
// two calls (history lists: 20 a minute).
var pace = map[string]time.Duration{
	"/equity/account/summary":      5 * time.Second,
	"/equity/positions":            time.Second,
	"/equity/history/orders":       3 * time.Second,
	"/equity/history/dividends":    3 * time.Second,
	"/equity/history/transactions": 3 * time.Second,
}

// scopes says which permission each endpoint needs, for errors.
var scopes = map[string]string{
	"/equity/account/summary":      "account",
	"/equity/positions":            "portfolio",
	"/equity/history/orders":       "history of orders",
	"/equity/history/dividends":    "history of dividends",
	"/equity/history/transactions": "history of transactions",
}

// endpoint is the path of a request, without the API prefix and query.
func endpoint(path string) string {
	p, _, _ := strings.Cut(path, "?")
	return strings.TrimPrefix(p, "/api/v0")
}

// throttle waits so calls to one endpoint keep to its pace.
func (c *client) throttle(ctx context.Context, ep string) error {
	gap := pace[ep]
	if gap == 0 {
		gap = time.Second
	}
	c.mu.Lock()
	now := c.now()
	var wait time.Duration
	if l, ok := c.last[ep]; ok {
		wait = l.Add(gap).Sub(now)
	}
	if wait < 0 {
		wait = 0
	}
	c.last[ep] = now.Add(wait)
	c.mu.Unlock()
	if wait > 0 {
		return c.sleep(ctx, wait)
	}
	return nil
}

// HTTPError is a refusal from Trading 212.
type HTTPError struct {
	Path   string
	Status int
	Body   string
	Msg    string // what to do about it, when known
}

func (e *HTTPError) Error() string {
	if e.Msg != "" {
		return fmt.Sprintf("trading212 %s: %s (HTTP %d)", e.Path, e.Msg, e.Status)
	}
	return fmt.Sprintf("trading212 %s: HTTP %d: %s", e.Path, e.Status, e.Body)
}

// get reads path (relative to the API, or a nextPagePath) into out.
func (c *client) get(ctx context.Context, path string, out any) error {
	ep := endpoint(path)
	target := c.base + path
	switch {
	case strings.HasPrefix(path, "http://"), strings.HasPrefix(path, "https://"):
		target = path
	case strings.HasPrefix(path, "/api/"):
		target = c.root + path
	}
	backoff := 5 * time.Second
	for attempt := 0; ; attempt++ {
		if err := c.throttle(ctx, ep); err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", c.auth)
		req.Header.Set("Accept", "application/json")
		wait, err := c.send(req, ep, out)
		if wait < 0 || attempt >= 5 {
			return err
		}
		if wait == 0 {
			wait = backoff
			backoff *= 2
		}
		if err := c.sleep(ctx, wait); err != nil {
			return err
		}
	}
}

// send runs one request. wait < 0: done (err says how); otherwise retry
// after wait (0: the caller's backoff).
func (c *client) send(req *http.Request, ep string, out any) (wait time.Duration, err error) {
	resp, err := c.http.Do(req)
	if err != nil {
		if req.Context().Err() != nil {
			return -1, req.Context().Err()
		}
		return 0, fmt.Errorf("trading212 %s: %w", ep, err)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	resp.Body.Close()
	if err != nil {
		return 0, fmt.Errorf("trading212 %s: %w", ep, err)
	}
	e := &HTTPError{Path: ep, Status: resp.StatusCode, Body: snippet(raw)}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return c.resetIn(resp.Header.Get("x-ratelimit-reset")), e
	case resp.StatusCode/100 == 5:
		return 0, e
	case resp.StatusCode == http.StatusUnauthorized:
		e.Msg = "key or secret refused: check both were copied whole"
		return -1, e
	case resp.StatusCode == http.StatusForbidden:
		e.Msg = "this API key lacks a permission"
		if s := scopes[ep]; s != "" {
			e.Msg = fmt.Sprintf("this API key lacks the %q permission", s)
		}
		return -1, e
	case resp.StatusCode/100 != 2:
		return -1, e
	}
	if out == nil {
		return -1, nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return -1, fmt.Errorf("trading212 %s: unexpected answer: %w", ep, err)
	}
	return -1, nil
}

// resetIn reads x-ratelimit-reset: when the limit resets, as a Unix time
// (seconds), or a number of seconds from now.
func (c *client) resetIn(v string) time.Duration {
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	d := time.Duration(n) * time.Second
	if n > 1e9 {
		d = time.Unix(n, 0).Sub(c.now()) + time.Second
	}
	return min(max(d, time.Second), 2*time.Minute)
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

func progress(f source.Fetch, format string, args ...any) {
	if f.Progress != nil {
		f.Progress(format, args...)
	}
}

// ---- Test

// Test reads the account summary: the key and secret work. Whether the key
// may also place orders cannot be read.
func (s *Source) Test(ctx context.Context) error {
	_, err := s.summary(ctx)
	return err
}

// ---- Balances

type instrument struct {
	Ticker   string `json:"ticker"`
	ISIN     string `json:"isin"`
	Name     string `json:"name"`
	Currency string `json:"currency"`
}

// asset is the security; its symbol is the ticker without Trading 212's
// suffix ("AAPL_US_EQ" → AAPL).
func (in instrument) asset(ticker string) model.Asset {
	t := in.Ticker
	if t == "" {
		t = ticker
	}
	sym, _, _ := strings.Cut(strings.TrimSpace(t), "_")
	return model.Asset{Kind: model.Security, Symbol: strings.ToUpper(sym),
		ISIN: strings.ToUpper(strings.TrimSpace(in.ISIN)), Name: strings.TrimSpace(in.Name)}
}

type summary struct {
	Currency string `json:"currency"`
	Cash     struct {
		AvailableToTrade  num `json:"availableToTrade"`
		InPies            num `json:"inPies"`
		ReservedForOrders num `json:"reservedForOrders"`
	} `json:"cash"`
}

func (s *Source) summary(ctx context.Context) (*summary, error) {
	var sum summary
	if err := s.c.get(ctx, "/equity/account/summary", &sum); err != nil {
		return nil, err
	}
	return &sum, nil
}

type position struct {
	Quantity   num        `json:"quantity"`
	Instrument instrument `json:"instrument"`
}

func (s *Source) Balances(ctx context.Context) ([]model.Balance, error) {
	sum, err := s.summary(ctx)
	if err != nil {
		return nil, err
	}
	var pos []position
	if err := s.c.get(ctx, "/equity/positions", &pos); err != nil {
		return nil, err
	}
	var out []model.Balance
	cash := dec(sum.Cash.AvailableToTrade).Add(dec(sum.Cash.InPies)).Add(dec(sum.Cash.ReservedForOrders))
	if sum.Currency != "" {
		out = append(out, model.Balance{Amount: model.Amount{Asset: model.CryptoOrFiat(sum.Currency), Qty: cash}})
	}
	held := map[string]model.Amount{}
	for _, p := range pos {
		a := p.Instrument.asset("")
		q := dec(p.Quantity)
		if !q.IsPositive() {
			continue
		}
		cur := held[a.Key()]
		cur.Asset, cur.Qty = a, cur.Qty.Add(q)
		held[a.Key()] = cur
	}
	for _, h := range held {
		out = append(out, model.Balance{Amount: h})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Asset.Key() < out[j].Asset.Key() })
	return out, nil
}

// ---- small helpers

// num is a number as Trading 212 writes it (a JSON number, or a string),
// kept as text so it never goes through float64.
type num string

func (n *num) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		*n = ""
		return nil
	}
	*n = num(strings.Trim(string(b), `"`))
	return nil
}

// dec reads a num ("" is zero).
func dec(n num) decimal.Decimal {
	d, err := decimal.NewFromString(strings.TrimSpace(string(n)))
	if err != nil {
		return decimal.Zero
	}
	return d
}

// parseTime reads an ISO 8601 date-time, as UTC.
func parseTime(s string) time.Time {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02"} {
		if t, err := time.Parse(layout, strings.TrimSpace(s)); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}
