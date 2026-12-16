package gemini

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Alexis-Marcel/fundarr/internal/source"
	"github.com/Alexis-Marcel/fundarr/pkg/model"
)

const (
	tradePage    = 500 // limit_trades maximum
	transferPage = 50  // limit_transfers maximum
	stakingPage  = 500 // staking history limit maximum
)

type trade struct {
	Price       num    `json:"price"`
	Amount      num    `json:"amount"`
	TimestampMs int64  `json:"timestampms"`
	Type        string `json:"type"` // Buy, Sell
	FeeCurrency string `json:"fee_currency"`
	FeeAmount   num    `json:"fee_amount"`
	Tid         int64  `json:"tid"`
	OrderID     string `json:"order_id"`
	Break       string `json:"break"`
}

type transfer struct {
	Type        string `json:"type"`   // Deposit, Withdrawal, Reward, AdminCredit, AdminDebit
	Status      string `json:"status"` // Complete, Pending, Advanced
	TimestampMs int64  `json:"timestampms"`
	Eid         int64  `json:"eid"`
	Currency    string `json:"currency"`
	Amount      num    `json:"amount"`
	Network     string `json:"network"`
	FeeAmount   num    `json:"feeAmount"`
	FeeCurrency string `json:"feeCurrency"`
	TxHash      string `json:"txHash"`
	Destination string `json:"destination"`
	Method      string `json:"method"`
	Purpose     string `json:"purpose"`
}

type stakingTx struct {
	TransactionID   string `json:"transactionId"`
	TransactionType string `json:"transactionType"` // Deposit, Redeem, Interest
	AmountCurrency  string `json:"amountCurrency"`
	Amount          num    `json:"amount"`
	DateTime        string `json:"dateTime"`
}

type stakingProvider struct {
	ProviderID   string      `json:"providerId"`
	Transactions []stakingTx `json:"transactions"`
}

func (s *Source) Activities(ctx context.Context, f source.Fetch) error {
	full := f.Since.IsZero()
	if full {
		s.st.Trades, s.st.Transfers, s.st.Staking = nil, 0, 0
	}
	from := func(last int64) int64 {
		if full || last == 0 {
			return 0
		}
		return max(0, last-overlap.Milliseconds())
	}
	held := map[string]bool{}

	progress(f, "transfers")
	if err := s.transfers(ctx, from(s.st.Transfers), held, f.Emit); err != nil {
		return err
	}
	progress(f, "staking")
	if err := s.staking(ctx, from(s.st.Staking), held, f.Emit); err != nil {
		return err
	}
	var bal []balance
	if err := s.c.private(ctx, "/v1/balances", nil, &bal); err != nil {
		return err
	}
	for _, b := range bal {
		held[strings.ToUpper(b.Currency)] = true
	}
	for sym := range s.st.Trades { // pairs traded before stay read
		if p, ok := s.st.Pairs[sym]; ok {
			held[p[0]], held[p[1]] = true, true
		}
	}

	symbols, err := s.symbols(ctx, held)
	if err != nil {
		return err
	}
	if s.st.Trades == nil {
		s.st.Trades = map[string]int64{}
	}
	for i, sym := range symbols {
		progress(f, "trades %s (%d of %d)", strings.ToUpper(sym), i+1, len(symbols))
		if err := s.trades(ctx, sym, from(s.st.Trades[sym]), f.Emit); err != nil {
			return err
		}
	}
	return nil
}

// symbols lists the spot symbols whose base or quote is in held, looking
// up each candidate's currencies once (kept in the state).
func (s *Source) symbols(ctx context.Context, held map[string]bool) ([]string, error) {
	var all []string
	if err := s.c.public(ctx, "/v1/symbols", &all); err != nil {
		return nil, err
	}
	if s.st.Pairs == nil {
		s.st.Pairs = map[string][2]string{}
	}
	var out []string
	for _, sym := range all {
		sym = strings.ToLower(sym)
		up := strings.ToUpper(sym)
		maybe := false
		for c := range held { // cheap filter before asking for details
			if strings.HasPrefix(up, c) || strings.HasSuffix(up, c) {
				maybe = true
				break
			}
		}
		if !maybe {
			continue
		}
		p, ok := s.st.Pairs[sym]
		if !ok {
			var d struct {
				Symbol        string `json:"symbol"`
				BaseCurrency  string `json:"base_currency"`
				QuoteCurrency string `json:"quote_currency"`
				ProductType   string `json:"product_type"`
			}
			if err := s.c.public(ctx, "/v1/symbols/details/"+sym, &d); err != nil {
				return nil, err
			}
			if d.ProductType != "" && d.ProductType != "spot" {
				p = [2]string{"", ""} // remembered as not spot
			} else {
				p = [2]string{strings.ToUpper(d.BaseCurrency), strings.ToUpper(d.QuoteCurrency)}
			}
			s.st.Pairs[sym] = p
		}
		if p[0] != "" && (held[p[0]] || held[p[1]]) {
			out = append(out, sym)
		}
	}
	sort.Strings(out)
	return out, nil
}

// trades reads one symbol's trades from start (ms), oldest pages first:
// each page starts just after the newest trade of the previous one.
func (s *Source) trades(ctx context.Context, sym string, start int64, emit func(model.Activity) error) error {
	p := s.st.Pairs[sym]
	base, quote := asset(p[0]), asset(p[1])
	ts := start
	for {
		var page []trade
		if err := s.c.private(ctx, "/v1/mytrades", map[string]any{"symbol": sym, "limit_trades": tradePage, "timestamp": ts}, &page); err != nil {
			return err
		}
		newest := ts
		for _, t := range page {
			newest = max(newest, t.TimestampMs)
			if t.Break != "" { // broken (cancelled) trade
				continue
			}
			qty, price := t.Amount.dec(), t.Price.dec()
			if !qty.IsPositive() {
				continue
			}
			a := model.Activity{
				NativeID: "trade:" + strconv.FormatInt(t.Tid, 10),
				Time:     ms(t.TimestampMs), Type: model.Trade, Side: model.Buy,
				Base:  model.Amount{Asset: base, Qty: qty},
				Quote: &model.Amount{Asset: quote, Qty: qty.Mul(price)},
				Note:  strings.ToUpper(sym),
			}
			if strings.EqualFold(t.Type, "sell") {
				a.Side = model.Sell
			}
			if fee := t.FeeAmount.dec(); fee.IsPositive() && t.FeeCurrency != "" {
				a.Fee = &model.Amount{Asset: asset(t.FeeCurrency), Qty: fee}
			}
			if err := emit(a); err != nil {
				return err
			}
		}
		if newest > s.st.Trades[sym] {
			s.st.Trades[sym] = newest
		}
		if len(page) < tradePage || newest < ts {
			return nil
		}
		ts = newest + 1
	}
}

// transfers reads deposits, withdrawals and rewards from start (ms), paged
// forward by timestamp like trades.
func (s *Source) transfers(ctx context.Context, start int64, held map[string]bool, emit func(model.Activity) error) error {
	ts := start
	seen := map[int64]bool{}
	for {
		var page []transfer
		if err := s.c.private(ctx, "/v2/transfers", map[string]any{"limit_transfers": transferPage, "timestamp": ts}, &page); err != nil {
			return err
		}
		newest := ts
		fresh := 0
		for _, t := range page {
			newest = max(newest, t.TimestampMs)
			if seen[t.Eid] {
				continue
			}
			seen[t.Eid], fresh = true, fresh+1
			cur := strings.ToUpper(t.Currency)
			held[cur] = true
			if err := emitTransfer(t, emit); err != nil {
				return err
			}
		}
		if newest > s.st.Transfers {
			s.st.Transfers = newest
		}
		if len(page) < transferPage || fresh == 0 {
			return nil
		}
		ts = newest
	}
}

func emitTransfer(t transfer, emit func(model.Activity) error) error {
	if !strings.EqualFold(t.Status, "Complete") && !strings.EqualFold(t.Status, "Advanced") {
		return nil // pending: read again on a later run
	}
	qty := t.Amount.dec().Abs()
	if qty.IsZero() {
		return nil
	}
	a := model.Activity{
		NativeID: "transfer:" + strconv.FormatInt(t.Eid, 10),
		Time:     ms(t.TimestampMs),
		Base:     model.Amount{Asset: asset(t.Currency), Qty: qty},
		Network:  strings.ToUpper(t.Network), TxID: t.TxHash, Note: t.Purpose,
	}
	switch strings.ToLower(t.Type) {
	case "deposit":
		a.Type = model.Deposit
	case "withdrawal":
		a.Type, a.Address = model.Withdrawal, t.Destination
	case "reward":
		a.Type = model.Reward
	case "admincredit":
		a.Type, a.Note = model.Deposit, "Credited by Gemini"
	case "admindebit":
		a.Type, a.Note = model.Fee, "Debited by Gemini"
	default:
		return nil
	}
	if fee := t.FeeAmount.dec().Abs(); fee.IsPositive() {
		cur := t.FeeCurrency
		if cur == "" {
			cur = t.Currency
		}
		a.Fee = &model.Amount{Asset: asset(cur), Qty: fee}
	}
	return emit(a)
}

// staking reads staking interest from start (ms), newest first, paging
// back with until = oldest − 1 ms.
func (s *Source) staking(ctx context.Context, start int64, held map[string]bool, emit func(model.Activity) error) error {
	until := time.Time{}
	for {
		params := map[string]any{"limit": stakingPage, "sortAsc": false}
		if start > 0 {
			params["since"] = ms(start).Format(time.RFC3339Nano)
		}
		if !until.IsZero() {
			params["until"] = until.Format(time.RFC3339Nano)
		}
		var page []stakingProvider
		if err := s.c.private(ctx, "/v1/staking/history", params, &page); err != nil {
			return err
		}
		n := 0
		var oldest time.Time
		for _, p := range page {
			for _, t := range p.Transactions {
				n++
				at, err := time.Parse(time.RFC3339Nano, t.DateTime)
				if err != nil {
					return fmt.Errorf("gemini staking: bad time %q", t.DateTime)
				}
				at = at.UTC()
				if oldest.IsZero() || at.Before(oldest) {
					oldest = at
				}
				if v := at.UnixMilli(); v > s.st.Staking {
					s.st.Staking = v
				}
				held[strings.ToUpper(t.AmountCurrency)] = true
				if !strings.EqualFold(t.TransactionType, "Interest") {
					continue // Deposit, Redeem: moves within Gemini
				}
				q := t.Amount.dec().Abs()
				if q.IsZero() {
					continue
				}
				id := t.TransactionID
				if id == "" {
					id = p.ProviderID + ":" + at.Format(time.RFC3339Nano) + ":" + t.AmountCurrency
				}
				if err := emit(model.Activity{NativeID: "staking:" + id, Time: at, Type: model.Reward,
					Base: model.Amount{Asset: asset(t.AmountCurrency), Qty: q}, Note: "Staking interest"}); err != nil {
					return err
				}
			}
		}
		if n < stakingPage || oldest.IsZero() {
			return nil
		}
		until = oldest.Add(-time.Millisecond)
	}
}
