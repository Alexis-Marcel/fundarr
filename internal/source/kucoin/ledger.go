package kucoin

import (
	"context"
	"encoding/json"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Alexis-Marcel/fundarr/internal/source"
	"github.com/Alexis-Marcel/fundarr/pkg/model"
	"github.com/shopspring/decimal"
)

// overlap re-reads a little before the last entry seen: records can appear
// late, and both legs of a trade must be read together.
const overlap = 72 * time.Hour

// KuCoin's limits on the ledger: one window covers 24 hours at most, the
// history reaches back one year, a window holds 10,000 records at most, and
// a page 500.
const (
	window   = 24 * time.Hour
	lookback = 365 * 24 * time.Hour
	maxInWin = 10000
	pageSize = 500
)

// entry is one ledger record, as KuCoin writes it.
type entry struct {
	ID          string          `json:"id"`
	Currency    string          `json:"currency"`
	Amount      string          `json:"amount"`
	Fee         string          `json:"fee"`
	AccountType string          `json:"accountType"`
	BizType     string          `json:"bizType"`
	Direction   string          `json:"direction"`
	CreatedAt   int64           `json:"createdAt"`
	Context     json.RawMessage `json:"context"`
}

// trade reads the order and trade ids of a trade's context, which KuCoin
// gives as a JSON object, or as a string holding one ("" otherwise).
func (e entry) trade() (orderID, tradeID string) {
	raw := e.Context
	var s string
	if json.Unmarshal(raw, &s) == nil {
		raw = json.RawMessage(s)
	}
	var c struct {
		OrderID string `json:"orderId"`
		TradeID string `json:"tradeId"`
	}
	if json.Unmarshal(raw, &c) != nil {
		return "", ""
	}
	return c.OrderID, c.TradeID
}

func (s *Source) Activities(ctx context.Context, f source.Fetch) error {
	now := s.c.now().UTC()
	from := now.Add(-lookback)
	if !f.Since.IsZero() {
		last := f.Since
		if s.st.Last > 0 {
			last = msTime(s.st.Last)
		}
		if t := last.Add(-overlap); t.After(from) {
			from = t
		}
	}
	entries := map[string]entry{}
	for start := from; start.Before(now); start = start.Add(window) {
		end := minTime(start.Add(window), now)
		if err := s.ledger(ctx, start, end, entries); err != nil {
			return err
		}
		if d := now.Sub(start); d > 30*window && int(d/window)%30 == 0 {
			progress(f, "ledger: %s, %d entries", start.Format(time.DateOnly), len(entries))
		}
	}
	progress(f, "ledger: %d entries", len(entries))
	acts := mapLedger(entries)
	s.enrich(ctx, f, acts)
	for _, a := range acts {
		if err := f.Emit(a); err != nil {
			return err
		}
	}
	for _, e := range entries {
		s.st.Last = max(s.st.Last, e.CreatedAt)
	}
	return nil
}

// ledger reads every record of [start, end) into out, keyed by id. A window
// over KuCoin's 10,000 records is read again in halves.
func (s *Source) ledger(ctx context.Context, start, end time.Time, out map[string]entry) error {
	for page := 1; ; page++ {
		q := url.Values{
			"startAt":     {strconv.FormatInt(start.UnixMilli(), 10)},
			"endAt":       {strconv.FormatInt(end.UnixMilli()-1, 10)},
			"currentPage": {strconv.Itoa(page)},
			"pageSize":    {strconv.Itoa(pageSize)},
		}
		var res struct {
			TotalNum  int     `json:"totalNum"`
			TotalPage int     `json:"totalPage"`
			Items     []entry `json:"items"`
		}
		if err := s.c.get(ctx, "/api/v1/accounts/ledgers", q, &res); err != nil {
			return err
		}
		if page == 1 && res.TotalNum > maxInWin && end.Sub(start) > time.Minute {
			mid := start.Add(end.Sub(start) / 2)
			if err := s.ledger(ctx, start, mid, out); err != nil {
				return err
			}
			return s.ledger(ctx, mid, end, out)
		}
		for _, e := range res.Items {
			out[e.ID] = e
		}
		if len(res.Items) == 0 || page >= res.TotalPage {
			return nil
		}
	}
}

// category says how a record is read, from its bizType, which KuCoin writes
// either as a label ("Sub Account Transfer") or as a name (SUB_TRANSFER):
//   - "internal": moves between the user's own KuCoin accounts (main ↔
//     trade ↔ margin), and into or out of Earn and staking;
//   - "deposit", "withdrawal": coins entering or leaving KuCoin;
//   - "move": transfers to or from a sub-account or a broker: they leave
//     or enter this account;
//   - "reward": bonuses, airdrops, rebates, staking and Earn profits;
//   - "fee": charges on their own;
//   - "exchange": trades, conversions and everything else: the records of
//     one order and fill become a trade.
func category(bizType string) string {
	n := strings.NewReplacer(" ", "", "_", "", "-", "", "/", "").Replace(strings.ToLower(bizType))
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(n, w) {
				return true
			}
		}
		return false
	}
	switch {
	case n == "deposit":
		return "deposit"
	case n == "withdrawal" || n == "withdraw":
		return "withdrawal"
	case has("subaccounttransfer", "subtransfer", "brokertransfer"):
		return "move"
	case n == "transfer" || has("innertransfer", "flextransfer"):
		return "internal"
	case has("bonus", "reward", "airdrop", "fork", "rebate", "interest", "profit", "distribution", "returnedfee"):
		return "reward"
	case has("staking", "earn", "lending", "savings", "pool"):
		return "internal"
	case has("fee"):
		return "fee"
	}
	return "exchange"
}

// line is a ledger record, normalized: net is the change of the balance
// (fees included), fee the part of it that is a fee.
type line struct {
	id, sym, cat, biz string
	at                time.Time
	net, fee          decimal.Decimal
}

// gross is what moved before the fee: the fee is taken on top.
func (l line) gross() decimal.Decimal { return l.net.Add(l.fee) }

// mapLedger turns the records into activities, oldest first.
func mapLedger(entries map[string]entry) []model.Activity {
	groups := map[string][]line{}
	var singles []line
	for _, e := range entries {
		sym := strings.ToUpper(strings.TrimSpace(e.Currency))
		cat := category(e.BizType)
		if sym == "" || cat == "internal" {
			continue
		}
		l := line{id: e.ID, sym: sym, cat: cat, biz: e.BizType, at: msTime(e.CreatedAt),
			net: dec(e.Amount).Abs(), fee: dec(e.Fee)}
		if strings.EqualFold(e.Direction, "out") {
			l.net = l.net.Neg()
		}
		if cat == "exchange" {
			if order, trade := e.trade(); order != "" {
				k := order + ":" + trade
				groups[k] = append(groups[k], l)
				continue
			}
		}
		singles = append(singles, l)
	}
	var out []model.Activity
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		lines := groups[k]
		sort.Slice(lines, func(i, j int) bool { return lines[i].id < lines[j].id })
		if a, ok := tradeOf(k, lines); ok {
			out = append(out, a...)
			continue
		}
		singles = append(singles, lines...)
	}
	for _, l := range singles {
		if a, ok := single(l); ok {
			out = append(out, a)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].Time.Equal(out[j].Time) {
			return out[i].Time.Before(out[j].Time)
		}
		return out[i].NativeID < out[j].NativeID
	})
	return out
}

// tradeOf makes one trade of the records of one fill, when they swap one
// coin for another: the fee goes with the coin it was taken in.
func tradeOf(key string, lines []line) ([]model.Activity, bool) {
	gross := map[string]decimal.Decimal{}
	fees := map[string]decimal.Decimal{}
	var at time.Time
	for _, l := range lines {
		gross[l.sym] = gross[l.sym].Add(l.gross())
		fees[l.sym] = fees[l.sym].Add(l.fee)
		if l.at.After(at) {
			at = l.at
		}
	}
	var moved []string
	for s, v := range gross {
		if !v.IsZero() {
			moved = append(moved, s)
		}
	}
	sort.Strings(moved)
	if len(moved) != 2 || gross[moved[0]].Sign() == gross[moved[1]].Sign() {
		return nil, false
	}
	base, quote := moved[0], moved[1]
	if quoteRank(base) < quoteRank(quote) || (quoteRank(base) == quoteRank(quote) && gross[base].IsNegative()) {
		base, quote = quote, base
	}
	a := model.Activity{
		NativeID: "trade:" + key, Time: at, Type: model.Trade, Side: model.Buy,
		Base:  model.Amount{Asset: model.CryptoOrFiat(base), Qty: gross[base].Abs()},
		Quote: &model.Amount{Asset: model.CryptoOrFiat(quote), Qty: gross[quote].Abs()},
		Note:  "KuCoin " + lines[0].biz,
	}
	if gross[base].IsNegative() {
		a.Side = model.Sell
	}
	out := []model.Activity{a}
	var feeSyms []string
	for s, f := range fees {
		if !f.IsZero() {
			feeSyms = append(feeSyms, s)
		}
	}
	sort.Strings(feeSyms)
	for i, s := range feeSyms {
		f := model.Amount{Asset: model.CryptoOrFiat(s), Qty: fees[s].Abs()}
		if i == 0 && fees[s].IsPositive() {
			out[0].Fee = &f
			continue
		}
		fa := model.Activity{NativeID: a.NativeID + ":fee:" + s, Time: at, Type: model.Fee, Base: f, Note: a.Note + " fee"}
		if fees[s].IsNegative() {
			fa.Type, fa.Note = model.Reward, a.Note+" fee refund"
		}
		out = append(out, fa)
	}
	return out, true
}

// single reads one record on its own.
func single(l line) (model.Activity, bool) {
	a := model.Activity{NativeID: l.id, Time: l.at, Note: "KuCoin " + l.biz}
	switch l.cat {
	case "reward", "fee":
		if l.net.IsZero() {
			return a, false
		}
		a.Base = model.Amount{Asset: model.CryptoOrFiat(l.sym), Qty: l.net.Abs()}
		a.Type = model.Fee
		if l.net.IsPositive() {
			a.Type = model.Reward
		}
		return a, true
	}
	q := l.net
	if l.fee.IsPositive() {
		q = l.gross()
		a.Fee = &model.Amount{Asset: model.CryptoOrFiat(l.sym), Qty: l.fee}
	}
	if q.IsZero() {
		return a, false
	}
	a.Base = model.Amount{Asset: model.CryptoOrFiat(l.sym), Qty: q.Abs()}
	a.Type = model.Deposit
	if q.IsNegative() {
		a.Type = model.Withdrawal
	}
	return a, true
}

// quoteRank orders what a trade is priced in: fiat, then stablecoins, then
// BTC, then ETH; anything else is the coin traded.
func quoteRank(sym string) int {
	a := model.CryptoOrFiat(sym)
	switch {
	case a.Kind == model.Fiat:
		return 0
	case model.PeggedTo(a) != "":
		return 1
	case sym == "BTC":
		return 2
	case sym == "ETH":
		return 3
	}
	return 9
}

// ---- transaction hashes

// record is a deposit or withdrawal from /api/v1/deposits or withdrawals.
type record struct {
	Currency   string `json:"currency"`
	Chain      string `json:"chain"`
	Status     string `json:"status"`
	Address    string `json:"address"`
	Amount     string `json:"amount"`
	Fee        string `json:"fee"`
	WalletTxID string `json:"walletTxId"`
	IsInner    bool   `json:"isInner"`
	CreatedAt  int64  `json:"createdAt"`
	UpdatedAt  int64  `json:"updatedAt"`
}

// match is how far apart a ledger record and its deposit or withdrawal
// record may be.
const match = 24 * time.Hour

// enrich gives deposits and withdrawals the network, hash and address of
// their record. Those lists are read per coin; when KuCoin refuses one, the
// activities stay without a hash.
func (s *Source) enrich(ctx context.Context, f source.Fetch, acts []model.Activity) {
	type span struct{ from, to time.Time }
	need := map[string]map[model.Type]*span{}
	for _, a := range acts {
		if a.Type != model.Deposit && a.Type != model.Withdrawal || !strings.HasPrefix(a.Note, "KuCoin ") ||
			category(strings.TrimPrefix(a.Note, "KuCoin ")) != string(a.Type) {
			continue
		}
		sym := a.Base.Asset.Symbol
		if need[sym] == nil {
			need[sym] = map[model.Type]*span{}
		}
		sp := need[sym][a.Type]
		if sp == nil {
			sp = &span{a.Time, a.Time}
			need[sym][a.Type] = sp
		}
		sp.from, sp.to = minTime(sp.from, a.Time), maxTime(sp.to, a.Time)
	}
	syms := make([]string, 0, len(need))
	for s := range need {
		syms = append(syms, s)
	}
	sort.Strings(syms)
	for _, sym := range syms {
		for _, typ := range []model.Type{model.Deposit, model.Withdrawal} {
			sp := need[sym][typ]
			if sp == nil {
				continue
			}
			path := "/api/v1/deposits"
			if typ == model.Withdrawal {
				path = "/api/v1/withdrawals"
			}
			recs, err := s.records(ctx, path, sym, sp.from.Add(-match), sp.to.Add(match))
			if err != nil {
				progress(f, "%s %s: no transaction hashes (%v)", sym, typ, err)
				continue
			}
			attach(acts, sym, typ, recs)
		}
	}
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// records reads the successful deposits or withdrawals of one coin.
func (s *Source) records(ctx context.Context, path, sym string, from, to time.Time) ([]record, error) {
	var out []record
	for page := 1; ; page++ {
		q := url.Values{
			"currency":    {sym},
			"status":      {"SUCCESS"},
			"startAt":     {strconv.FormatInt(from.UnixMilli(), 10)},
			"endAt":       {strconv.FormatInt(to.UnixMilli(), 10)},
			"currentPage": {strconv.Itoa(page)},
			"pageSize":    {strconv.Itoa(pageSize)},
		}
		var res struct {
			TotalPage int      `json:"totalPage"`
			Items     []record `json:"items"`
		}
		if err := s.c.get(ctx, path, q, &res); err != nil {
			return nil, err
		}
		out = append(out, res.Items...)
		if len(res.Items) == 0 || page >= res.TotalPage {
			return out, nil
		}
	}
}

// attach pairs each activity with the closest unused record of the same
// amount: the ledger counts a withdrawal with its fee, a record may not.
func attach(acts []model.Activity, sym string, typ model.Type, recs []record) {
	used := make([]bool, len(recs))
	for i := range acts {
		a := &acts[i]
		if a.Type != typ || a.Base.Asset.Symbol != sym || a.TxID != "" {
			continue
		}
		total := a.Base.Qty
		if a.Fee != nil {
			total = total.Sub(a.Fee.Qty)
		}
		best, gap := -1, match+1
		for j, r := range recs {
			if used[j] || !strings.EqualFold(r.Currency, sym) {
				continue
			}
			amt := dec(r.Amount)
			if !amt.Equal(a.Base.Qty) && !amt.Equal(total) && !amt.Add(dec(r.Fee)).Equal(a.Base.Qty) {
				continue
			}
			when := r.UpdatedAt
			if when == 0 {
				when = r.CreatedAt
			}
			d := a.Time.Sub(msTime(when)).Abs()
			if c := a.Time.Sub(msTime(r.CreatedAt)).Abs(); c < d {
				d = c
			}
			if d <= match && d < gap {
				best, gap = j, d
			}
		}
		if best < 0 {
			continue
		}
		used[best] = true
		r := recs[best]
		tx, _, _ := strings.Cut(r.WalletTxID, "@") // "hash@index" on some chains
		if !r.IsInner {
			a.TxID = tx
		}
		a.Network, a.Address = r.Chain, r.Address
	}
}
