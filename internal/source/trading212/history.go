package trading212

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/Alexis-Marcel/fundarr/internal/source"
	"github.com/Alexis-Marcel/fundarr/pkg/model"
	"github.com/shopspring/decimal"
)

// overlap re-reads a little before the last sync: fills and dividends can
// be booked late.
const overlap = 7 * 24 * time.Hour

// pageSize is the most a history list gives per call.
const pageSize = 50

type page struct {
	Items        []json.RawMessage `json:"items"`
	NextPagePath *string           `json:"nextPagePath"`
}

// list reads every page of a history list, newest first, and stops early
// once a whole page is older than from (zero: read everything). each gets
// every item and returns its time.
func (s *Source) list(ctx context.Context, f source.Fetch, path string, q url.Values, from time.Time,
	each func(json.RawMessage) (time.Time, error)) error {
	q.Set("limit", fmt.Sprint(pageSize))
	next := path + "?" + q.Encode()
	for n := 1; next != ""; n++ {
		var p page
		if err := s.c.get(ctx, next, &p); err != nil {
			return err
		}
		older := len(p.Items) > 0
		for _, raw := range p.Items {
			at, err := each(raw)
			if err != nil {
				return err
			}
			if from.IsZero() || !at.Before(from) {
				older = false
			}
		}
		if n%20 == 0 {
			progress(f, "%s: %d pages", endpoint(path), n)
		}
		if p.NextPagePath == nil || (older && !from.IsZero()) {
			break
		}
		next = *p.NextPagePath
	}
	return nil
}

func (s *Source) Activities(ctx context.Context, f source.Fetch) error {
	var from time.Time
	if !f.Since.IsZero() {
		from = f.Since.Add(-overlap)
	}
	sum, err := s.summary(ctx)
	if err != nil {
		return err
	}
	ccy := model.CryptoOrFiat(sum.Currency)
	emit := func(a model.Activity) error {
		if a.Base.Qty.IsZero() && a.Type != model.Trade {
			return nil
		}
		if !from.IsZero() && a.Time.Before(from) {
			return nil
		}
		return f.Emit(a)
	}

	progress(f, "orders")
	if err := s.list(ctx, f, "/equity/history/orders", url.Values{}, from, func(raw json.RawMessage) (time.Time, error) {
		var it orderItem
		if err := json.Unmarshal(raw, &it); err != nil {
			return time.Time{}, fmt.Errorf("trading212 orders: %w", err)
		}
		at := it.time()
		for _, a := range it.activities(ccy) {
			if err := emit(a); err != nil {
				return at, err
			}
		}
		return at, nil
	}); err != nil {
		return err
	}

	progress(f, "dividends")
	if err := s.list(ctx, f, "/equity/history/dividends", url.Values{}, from, func(raw json.RawMessage) (time.Time, error) {
		var d dividend
		if err := json.Unmarshal(raw, &d); err != nil {
			return time.Time{}, fmt.Errorf("trading212 dividends: %w", err)
		}
		a := d.activity(ccy)
		return a.Time, emit(a)
	}); err != nil {
		return err
	}

	progress(f, "transactions")
	q := url.Values{}
	if !from.IsZero() {
		q.Set("time", from.UTC().Format(time.RFC3339))
	}
	return s.list(ctx, f, "/equity/history/transactions", q, from, func(raw json.RawMessage) (time.Time, error) {
		var t transaction
		if err := json.Unmarshal(raw, &t); err != nil {
			return time.Time{}, fmt.Errorf("trading212 transactions: %w", err)
		}
		a := t.activity(ccy)
		return a.Time, emit(a)
	})
}

// ---- orders

type orderItem struct {
	Order struct {
		ID         num        `json:"id"`
		Ticker     string     `json:"ticker"`
		Side       string     `json:"side"`
		Status     string     `json:"status"`
		CreatedAt  string     `json:"createdAt"`
		Instrument instrument `json:"instrument"`
	} `json:"order"`
	Fill *struct {
		ID           num    `json:"id"`
		Price        num    `json:"price"`
		Quantity     num    `json:"quantity"`
		FilledAt     string `json:"filledAt"`
		Type         string `json:"type"`
		WalletImpact struct {
			Currency string `json:"currency"`
			FxRate   num    `json:"fxRate"`
			NetValue num    `json:"netValue"`
			Taxes    []struct {
				Name     string `json:"name"`
				Quantity num    `json:"quantity"`
				Currency string `json:"currency"`
			} `json:"taxes"`
		} `json:"walletImpact"`
	} `json:"fill"`
}

func (it orderItem) time() time.Time {
	if it.Fill != nil {
		if t := parseTime(it.Fill.FilledAt); !t.IsZero() {
			return t
		}
	}
	return parseTime(it.Order.CreatedAt)
}

// activities maps one filled order. The fill's netValue is what the account
// paid or received, in its currency, charges included: the trade is priced
// at netValue less (buy) or plus (sell) the charges in that currency, which
// become its fee. A charge in another currency is a fee of its own.
//
// Fills that are not trades (splits, stock dividends, spin-offs, mergers…)
// move shares with or without cash: shares received for no money are a
// reward, shares taken away for none a withdrawal, and those with money
// a trade.
func (it orderItem) activities(ccy model.Asset) []model.Activity {
	fl := it.Fill
	if fl == nil {
		return nil
	}
	qty := dec(fl.Quantity).Abs()
	if qty.IsZero() {
		return nil
	}
	at := it.time()
	id := "fill:" + string(fl.ID)
	if fl.ID == "" {
		id = "order:" + string(it.Order.ID)
	}
	side := model.Buy
	if strings.EqualFold(it.Order.Side, "SELL") || dec(fl.Quantity).IsNegative() {
		side = model.Sell
	}
	wallet := ccy
	if fl.WalletImpact.Currency != "" {
		wallet = model.CryptoOrFiat(fl.WalletImpact.Currency)
	}
	base := model.Amount{Asset: it.Order.Instrument.asset(it.Order.Ticker), Qty: qty}
	kind := strings.ToUpper(fl.Type)
	note := "Trading 212 " + strings.ToLower(string(side))
	if kind != "" && kind != "TRADE" {
		note = "Trading 212 " + strings.ToLower(strings.ReplaceAll(kind, "_", " "))
	}

	net := dec(fl.WalletImpact.NetValue).Abs()
	fee := decimal.Zero
	var out []model.Activity
	for i, t := range fl.WalletImpact.Taxes {
		q := dec(t.Quantity).Abs()
		if q.IsZero() {
			continue
		}
		if t.Currency == "" || model.CryptoOrFiat(t.Currency) == wallet {
			fee = fee.Add(q)
			continue
		}
		out = append(out, model.Activity{NativeID: fmt.Sprintf("%s:tax:%d", id, i), Time: at, Type: model.Fee,
			Base: model.Amount{Asset: model.CryptoOrFiat(t.Currency), Qty: q}, Note: "Trading 212 " + strings.ToLower(strings.ReplaceAll(t.Name, "_", " "))})
	}

	if kind != "" && kind != "TRADE" && net.IsZero() {
		a := model.Activity{NativeID: id, Time: at, Type: model.Reward, Base: base, Note: note}
		if side == model.Sell {
			a.Type = model.Withdrawal
		}
		if fee.IsPositive() {
			a.Fee = &model.Amount{Asset: wallet, Qty: fee}
		}
		return append(out, a)
	}

	gross := net.Sub(fee)
	if side == model.Sell {
		gross = net.Add(fee)
	}
	if net.IsZero() { // no wallet impact given: quantity × price
		gross = qty.Mul(dec(fl.Price))
	}
	a := model.Activity{NativeID: id, Time: at, Type: model.Trade, Side: side, Base: base,
		Quote: &model.Amount{Asset: wallet, Qty: gross.Abs()}, Note: note}
	if fee.IsPositive() {
		a.Fee = &model.Amount{Asset: wallet, Qty: fee}
	}
	return append(out, a)
}

// ---- dividends

type dividend struct {
	Ticker     string     `json:"ticker"`
	Reference  string     `json:"reference"`
	Amount     num        `json:"amount"`
	Currency   string     `json:"currency"`
	Quantity   num        `json:"quantity"`
	PaidOn     string     `json:"paidOn"`
	Type       string     `json:"type"`
	Instrument instrument `json:"instrument"`
}

// activity: the dividend as paid into the account (net of withholding,
// which Trading 212 does not report apart).
func (d dividend) activity(ccy model.Asset) model.Activity {
	at := parseTime(d.PaidOn)
	cur := ccy
	if d.Currency != "" {
		cur = model.CryptoOrFiat(d.Currency)
	}
	amt := dec(d.Amount)
	sec := d.Instrument.asset(d.Ticker)
	id := "dividend:" + d.Reference
	if d.Reference == "" {
		id = fmt.Sprintf("dividend:%s:%d:%s", sec.Key(), at.Unix(), amt.String())
	}
	a := model.Activity{NativeID: id, Time: at, Type: model.Dividend, Base: model.Amount{Asset: cur, Qty: amt.Abs()},
		Quote: &model.Amount{Asset: sec, Qty: decimal.Zero}, Note: "Trading 212 dividend"}
	if t := strings.ToLower(strings.ReplaceAll(d.Type, "_", " ")); t != "" && t != "ordinary" {
		a.Note += " (" + t + ")"
	}
	if amt.IsNegative() { // a reversal
		a.Type, a.Quote, a.Note = model.Withdrawal, nil, "Trading 212 dividend reversal"
	}
	return a
}

// ---- transactions

type transaction struct {
	Type      string `json:"type"`
	Amount    num    `json:"amount"`
	Currency  string `json:"currency"`
	Reference string `json:"reference"`
	DateTime  string `json:"dateTime"`
}

func (t transaction) activity(ccy model.Asset) model.Activity {
	at := parseTime(t.DateTime)
	cur := ccy
	if t.Currency != "" {
		cur = model.CryptoOrFiat(t.Currency)
	}
	amt := dec(t.Amount)
	typ := strings.ToUpper(t.Type)
	id := "tx:" + t.Reference
	if t.Reference == "" {
		id = fmt.Sprintf("tx:%s:%d:%s", typ, at.UnixMilli(), amt.String())
	}
	a := model.Activity{NativeID: id, Time: at, Base: model.Amount{Asset: cur, Qty: amt.Abs()},
		Note: "Trading 212 " + strings.ToLower(strings.ReplaceAll(typ, "_", " "))}
	bySign := func(in, out model.Type) model.Type {
		if amt.IsNegative() {
			return out
		}
		return in
	}
	switch typ {
	case "DEPOSIT":
		a.Type = model.Deposit
	case "WITHDRAW":
		a.Type = model.Withdrawal
	case "FEE":
		// The docs do not say which sign a fee has: it always leaves.
		a.Type = model.Fee
	case "INTEREST_ON_FREE_CASH", "LENDING_INTEREST":
		a.Type = bySign(model.Interest, model.Fee)
	default: // TRANSFER and anything new: by its sign
		a.Type = bySign(model.Deposit, model.Withdrawal)
	}
	return a
}
