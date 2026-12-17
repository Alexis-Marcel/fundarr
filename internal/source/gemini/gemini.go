// Package gemini connects a Gemini account through the REST API with a key
// of the Auditor role, which is read-only (developer.gemini.com/roles).
//
// History comes from three lists:
//   - trades: POST /v1/mytrades, one symbol at a time (Gemini has no call
//     for every symbol), 500 per page, paged forward by timestamp;
//   - transfers: POST /v2/transfers (deposits, withdrawals, rewards, admin
//     credits and debits), 50 per page, at most one call every 5 seconds;
//   - staking: POST /v1/staking/history; interest is a reward, deposits to
//     and redemptions from staking are moves within Gemini, not activities.
//
// Which symbols are read: those whose base or quote currency the account
// holds now, moved in or out, or staked (from balances, transfers and
// staking), so a key is not asked about the hundreds of pairs it never
// traded. A coin bought and entirely sold again without ever being
// deposited, withdrawn or held is missed, and the balance check shows it.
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
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Alexis-Marcel/fundarr/internal/source"
	"github.com/Alexis-Marcel/fundarr/pkg/model"
	"github.com/shopspring/decimal"
)

const defaultBase = "https://api.gemini.com"

func init() {
	source.Register(source.Definition{
		Kind:        "gemini",
		Name:        "Gemini",
		Category:    "exchange",
		Description: "Crypto exchange.",
		Fields: []source.Field{
			{Name: "api_key", Label: "API key"},
			{Name: "api_secret", Label: "API secret", Secret: true},
			{Name: "account", Label: "Account", Optional: true, Advanced: true,
				Help: "Only for a master key (master-…): the account's short name, e.g. primary."},
		},
		Setup: "In Gemini, open Settings → API → Create API key, scoped to the account (not a master key). " +
			"Give it only the Auditor role, which is read-only. Fundarr refuses a key with the Trader or Fund Manager role.",
		Limits: "Gemini lists trades one pair at a time: Fundarr reads the pairs of coins the account holds, " +
			"moved in or out or staked; a coin bought and sold again without ever leaving Gemini can be missed.",
		Beta: true,
		New:  New,
	})
}

// New builds the connector from its settings.
func New(cfg source.Config) (source.Source, error) {
	key := strings.TrimSpace(cfg.Get("api_key"))
	secret := strings.TrimSpace(cfg.Get("api_secret"))
	if key == "" || secret == "" {
		return nil, errors.New("gemini: API key and secret are required")
	}
	c := &client{base: defaultBase, key: key, secret: []byte(secret), account: strings.TrimSpace(cfg.Get("account")),
		http: cfg.HTTP, now: time.Now, sleep: sleepCtx}
	if c.http == nil {
		c.http = &http.Client{Timeout: 60 * time.Second}
	}
	s := &Source{c: c}
	if len(cfg.State) > 0 {
		if err := json.Unmarshal(cfg.State, &s.st); err != nil {
			return nil, fmt.Errorf("gemini: bad saved state: %w", err)
		}
	}
	return s, nil
}

// Source is a configured Gemini connector.
type Source struct {
	c  *client
	st state
}

// state is kept between runs.
type state struct {
	// Trades: newest trade seen per symbol (ms).
	Trades map[string]int64 `json:"trades,omitempty"`
	// Transfers, Staking: newest transfer and staking entry seen (ms).
	Transfers int64 `json:"transfers,omitempty"`
	Staking   int64 `json:"staking,omitempty"`
	// Pairs: base and quote of each symbol already looked up.
	Pairs map[string][2]string `json:"pairs,omitempty"`
}

func (s *Source) State() []byte {
	b, _ := json.Marshal(s.st)
	return b
}

// overlap re-reads a little before the newest entry seen: the engine
// deduplicates by native id.
const overlap = 72 * time.Hour

// ---- HTTP client

type client struct {
	base, key, account string
	secret             []byte
	http               *http.Client
	now                func() time.Time
	sleep              func(context.Context, time.Duration) error

	mu           sync.Mutex
	nonce        int64
	lastCall     time.Time // private calls: Gemini asks for at most 5 a second
	lastTransfer time.Time // /v2/transfers: one call every 5 seconds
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

// APIError is an error Gemini reports: {"result":"error","reason":…,"message":…}.
type APIError struct {
	Path, Reason, Message string
	Status                int
	Msg                   string // what to do about it, when known
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("gemini %s: %s", e.Path, e.Reason)
	if e.Message != "" {
		s += ": " + e.Message
	}
	if e.Msg != "" {
		s += " (" + e.Msg + ")"
	}
	return s
}

// sign is X-GEMINI-SIGNATURE: hex HMAC-SHA384 of the base64 payload.
func sign(secret []byte, payload string) string {
	m := hmac.New(sha512.New384, secret)
	m.Write([]byte(payload))
	return hex.EncodeToString(m.Sum(nil))
}

func (c *client) nextNonce() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := c.now().UnixMilli()
	if n <= c.nonce {
		n = c.nonce + 1
	}
	c.nonce = n
	return n
}

// private sends a signed POST: the request is in the payload header, the
// body is empty.
func (c *client) private(ctx context.Context, path string, params map[string]any, out any) error {
	if path == "/v2/transfers" {
		c.mu.Lock()
		wait := time.Duration(0)
		if !c.lastTransfer.IsZero() {
			wait = 5*time.Second - c.now().Sub(c.lastTransfer)
		}
		c.mu.Unlock()
		if wait > 0 {
			if err := c.sleep(ctx, wait); err != nil {
				return err
			}
		}
		defer func() { c.mu.Lock(); c.lastTransfer = c.now(); c.mu.Unlock() }()
	}
	c.mu.Lock()
	wait := time.Duration(0)
	if !c.lastCall.IsZero() {
		wait = 200*time.Millisecond - c.now().Sub(c.lastCall)
	}
	c.lastCall = c.now().Add(max(wait, 0))
	c.mu.Unlock()
	if wait > 0 {
		if err := c.sleep(ctx, wait); err != nil {
			return err
		}
	}
	backoff := 2 * time.Second
	for attempt := 0; ; attempt++ {
		p := map[string]any{"request": path, "nonce": c.nextNonce()}
		for k, v := range params {
			p[k] = v
		}
		if c.account != "" {
			p["account"] = c.account
		}
		raw, _ := json.Marshal(p)
		payload := base64.StdEncoding.EncodeToString(raw)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "text/plain")
		req.Header.Set("Content-Length", "0")
		req.Header.Set("Cache-Control", "no-cache")
		req.Header.Set("X-GEMINI-APIKEY", c.key)
		req.Header.Set("X-GEMINI-PAYLOAD", payload)
		req.Header.Set("X-GEMINI-SIGNATURE", sign(c.secret, payload))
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

// public sends an unsigned GET.
func (c *client) public(ctx context.Context, path string, out any) error {
	backoff := 2 * time.Second
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
		if err != nil {
			return err
		}
		retry, err := c.send(req, path, out)
		if retry && attempt < 3 {
			if err := c.sleep(ctx, backoff); err != nil {
				return err
			}
			backoff *= 2
			continue
		}
		return err
	}
}

func (c *client) send(req *http.Request, path string, out any) (retry bool, err error) {
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		if req.Context().Err() != nil {
			return false, req.Context().Err()
		}
		return true, fmt.Errorf("gemini %s: %w", path, err)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	resp.Body.Close()
	if err != nil {
		return true, fmt.Errorf("gemini %s: %w", path, err)
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode/100 == 5 {
		return true, fmt.Errorf("gemini %s: HTTP %d: %s", path, resp.StatusCode, snippet(raw))
	}
	if resp.StatusCode/100 != 2 {
		var e struct {
			Result, Reason, Message string
		}
		if json.Unmarshal(raw, &e) != nil || e.Reason == "" {
			return false, fmt.Errorf("gemini %s: HTTP %d: %s", path, resp.StatusCode, snippet(raw))
		}
		ae := &APIError{Path: path, Reason: e.Reason, Message: e.Message, Status: resp.StatusCode}
		switch e.Reason {
		case "InvalidApiKey":
			ae.Msg = "unknown or disabled API key: check it was copied whole"
		case "InvalidSignature":
			ae.Msg = "bad signature: check the API secret was copied whole"
		case "InvalidNonce":
			ae.Msg = "nonce refused: check the server clock, and give Fundarr a key used nowhere else"
		case "MissingRole":
			ae.Msg = "the key lacks the Auditor role"
		case "MissingAccountName", "InvalidAccountName", "MissingAccounts", "MoreThanOneAccount":
			ae.Msg = "a master key needs the account's short name; better, use a key scoped to the account"
		case "RateLimit":
			return true, ae
		}
		return false, ae
	}
	if out == nil {
		return false, nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return false, fmt.Errorf("gemini %s: unexpected response: %w", path, err)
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

// ---- helpers

// num is a decimal Gemini writes either as a string or as a number.
type num string

func (n *num) UnmarshalJSON(b []byte) error {
	*n = num(strings.Trim(string(b), `"`))
	return nil
}

func (n num) dec() decimal.Decimal {
	d, err := decimal.NewFromString(strings.TrimSpace(string(n)))
	if err != nil || string(n) == "null" {
		return decimal.Zero
	}
	return d
}

func ms(v int64) time.Time { return time.UnixMilli(v).UTC() }

func progress(f source.Fetch, format string, args ...any) {
	if f.Progress != nil {
		f.Progress(format, args...)
	}
}

func asset(code string) model.Asset { return model.CryptoOrFiat(code) }

// ---- Test

type roles struct {
	IsAuditor     bool `json:"isAuditor"`
	IsFundManager bool `json:"isFundManager"`
	IsTrader      bool `json:"isTrader"`
}

// Test checks the key's role: only Auditor, read-only, is accepted.
func (s *Source) Test(ctx context.Context) error {
	var r roles
	if err := s.c.private(ctx, "/v1/roles", nil, &r); err != nil {
		return err
	}
	if r.IsTrader || r.IsFundManager || !r.IsAuditor {
		return errors.New("gemini: this key can trade or move funds: create one with only the Auditor role (read-only)")
	}
	return s.c.private(ctx, "/v1/balances", nil, nil)
}

// ---- Balances

type balance struct {
	Type     string `json:"type"`
	Currency string `json:"currency"`
	Amount   num    `json:"amount"`
	Balance  num    `json:"balance"` // staking balances
}

func (s *Source) Balances(ctx context.Context) ([]model.Balance, error) {
	var ex []balance
	if err := s.c.private(ctx, "/v1/balances", nil, &ex); err != nil {
		return nil, err
	}
	total := map[string]decimal.Decimal{}
	for _, b := range ex {
		total[strings.ToUpper(b.Currency)] = total[strings.ToUpper(b.Currency)].Add(b.Amount.dec())
	}
	stk, err := s.staked(ctx)
	if err != nil {
		return nil, err
	}
	for cur, v := range stk {
		total[cur] = total[cur].Add(v)
	}
	out := make([]model.Balance, 0, len(total))
	for sym, v := range total {
		if v.IsPositive() {
			out = append(out, model.Balance{Amount: model.Amount{Asset: asset(sym), Qty: v}})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Asset.Symbol < out[j].Asset.Symbol })
	return out, nil
}

// staked reads what is staked (POST /v1/balances/staking); an account
// without staking, or a key it is closed to, gives nothing.
func (s *Source) staked(ctx context.Context) (map[string]decimal.Decimal, error) {
	var list []balance
	err := s.c.private(ctx, "/v1/balances/staking", nil, &list)
	var ae *APIError
	if errors.As(err, &ae) && ae.Status != http.StatusUnauthorized && ae.Reason != "InvalidApiKey" && ae.Reason != "InvalidSignature" {
		return nil, nil
	}
	if err != nil {
		if strings.Contains(err.Error(), "HTTP 404") {
			return nil, nil
		}
		return nil, err
	}
	out := map[string]decimal.Decimal{}
	for _, b := range list {
		v := b.Balance.dec()
		if v.IsZero() {
			v = b.Amount.dec()
		}
		out[strings.ToUpper(b.Currency)] = out[strings.ToUpper(b.Currency)].Add(v)
	}
	return out, nil
}
