package cryptocom

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/Alexis-Marcel/fundarr/internal/source"
	"github.com/Alexis-Marcel/fundarr/pkg/model"
	"github.com/shopspring/decimal"
)

const (
	// kept is how far back the API serves history ("recent 6 months").
	kept = 183 * 24 * time.Hour
	// overlap re-reads a little before the last record seen: records can
	// appear late.
	overlap = 72 * time.Hour
	// tradeWindow is the span of one get-trades query: its default is a
	// day and no maximum is documented, so Fundarr stays within a day.
	tradeWindow = 24 * time.Hour
	// walletWindow is the span of one deposit or withdrawal query (the
	// documented default).
	walletWindow = 90 * 24 * time.Hour
	tradePage    = 100
	walletPage   = 200
)

// Completed statuses: a deposit "Arrived", a withdrawal "Completed".
const (
	depositArrived      = "1"
	withdrawalCompleted = "5"
)

func (s *Source) Activities(ctx context.Context, f source.Fetch) error {
	now := s.c.now().UTC()
	floor := now.Add(-kept)
	from := floor
	if !f.Since.IsZero() {
		from = f.Since
		if s.st.Last > 0 {
			from = msTime(s.st.Last)
		}
		from = from.Add(-overlap)
		if from.Before(floor) {
			from = floor
		}
	}
	seen := func(t time.Time) {
		if ms := t.UnixMilli(); ms > s.st.Last {
			s.st.Last = ms
		}
	}
	progress(f, "trades")
	if err := s.trades(ctx, f, from, now, seen); err != nil {
		return err
	}
	progress(f, "deposits")
	if err := s.deposits(ctx, f, from, now, seen); err != nil {
		return err
	}
	progress(f, "withdrawals")
	return s.withdrawals(ctx, f, from, now, seen)
}

type trade struct {
	TradeID      string `json:"trade_id"`
	OrderID      string `json:"order_id"`
	Instrument   string `json:"instrument_name"`
	Side         string `json:"side"`
	Quantity     num    `json:"traded_quantity"`
	Price        num    `json:"traded_price"`
	Fees         num    `json:"fees"`
	FeeAsset     string `json:"fee_instrument_name"`
	CreateTime   num    `json:"create_time"`
	CreateTimeNs num    `json:"create_time_ns"`
}

// trades reads spot trades day by day; within a day, pages of 100 go back
// by moving end_time to the oldest trade received.
func (s *Source) trades(ctx context.Context, f source.Fetch, from, to time.Time, seen func(time.Time)) error {
	done := map[string]bool{}
	for start := from; start.Before(to); start = start.Add(tradeWindow) {
		end := start.Add(tradeWindow)
		if end.After(to) {
			end = to
		}
		startNs, endNs := start.UnixNano(), end.UnixNano()
		for {
			var res struct {
				Data []trade `json:"data"`
			}
			params := map[string]string{
				"start_time": strconv.FormatInt(startNs, 10),
				"end_time":   strconv.FormatInt(endNs, 10),
				"limit":      strconv.Itoa(tradePage),
			}
			if err := s.c.call(ctx, "private/get-trades", params, &res); err != nil {
				return err
			}
			oldest := endNs
			for _, t := range res.Data {
				ns := t.CreateTimeNs.int()
				if ns == 0 {
					ns = t.CreateTime.int() * int64(time.Millisecond)
				}
				if ns > 0 && ns < oldest {
					oldest = ns
				}
				if t.TradeID == "" || done[t.TradeID] {
					continue
				}
				done[t.TradeID] = true
				a, ok := mapTrade(t)
				if !ok {
					continue
				}
				seen(a.Time)
				if err := f.Emit(a); err != nil {
					return err
				}
			}
			if len(res.Data) < tradePage || oldest >= endNs || oldest <= startNs {
				break
			}
			endNs = oldest
		}
	}
	return nil
}

// mapTrade turns a spot fill into a trade; derivatives are skipped.
func mapTrade(t trade) (model.Activity, bool) {
	base, quote, ok := strings.Cut(strings.ToUpper(t.Instrument), "_")
	qty, price := t.Quantity.dec().Abs(), t.Price.dec()
	if !ok || base == "" || quote == "" || qty.IsZero() {
		return model.Activity{}, false
	}
	side := model.Buy
	if strings.EqualFold(t.Side, "SELL") {
		side = model.Sell
	}
	ms := t.CreateTime.int()
	if ms == 0 {
		ms = t.CreateTimeNs.int() / int64(time.Millisecond)
	}
	a := model.Activity{
		NativeID: "trade:" + t.TradeID, Time: msTime(ms), Type: model.Trade, Side: side,
		Base:  model.Amount{Asset: model.CryptoOrFiat(base), Qty: qty},
		Quote: &model.Amount{Asset: model.CryptoOrFiat(quote), Qty: qty.Mul(price)},
	}
	if fee := t.Fees.dec().Abs(); fee.IsPositive() && t.FeeAsset != "" {
		a.Fee = &model.Amount{Asset: model.CryptoOrFiat(t.FeeAsset), Qty: fee}
	}
	if t.OrderID != "" {
		a.Note = "order " + t.OrderID
	}
	return a, true
}

type movement struct {
	ID         num    `json:"id"`
	Currency   string `json:"currency"`
	Amount     num    `json:"amount"`
	Fee        num    `json:"fee"`
	Address    string `json:"address"`
	CreateTime num    `json:"create_time"`
	Status     num    `json:"status"`
	TxID       string `json:"txid"`
	Network    string `json:"network_id"`
}

func (s *Source) deposits(ctx context.Context, f source.Fetch, from, to time.Time, seen func(time.Time)) error {
	return s.wallet(ctx, "private/get-deposit-history", "deposit_list", from, to, func(m movement) error {
		if string(m.Status) != depositArrived {
			return nil
		}
		a, ok := mapMovement(m, model.Deposit, "dep:")
		if !ok {
			return nil
		}
		seen(a.Time)
		return f.Emit(a)
	})
}

func (s *Source) withdrawals(ctx context.Context, f source.Fetch, from, to time.Time, seen func(time.Time)) error {
	return s.wallet(ctx, "private/get-withdrawal-history", "withdrawal_list", from, to, func(m movement) error {
		if string(m.Status) != withdrawalCompleted {
			return nil
		}
		a, ok := mapMovement(m, model.Withdrawal, "wd:")
		if !ok {
			return nil
		}
		seen(a.Time)
		return f.Emit(a)
	})
}

// wallet reads a deposit or withdrawal history in 90-day windows, 200 per
// page.
func (s *Source) wallet(ctx context.Context, method, list string, from, to time.Time, each func(movement) error) error {
	for start := from; start.Before(to); start = start.Add(walletWindow) {
		end := start.Add(walletWindow)
		if end.After(to) {
			end = to
		}
		for page := 0; ; page++ {
			params := map[string]string{
				"start_ts":  strconv.FormatInt(start.UnixMilli(), 10),
				"end_ts":    strconv.FormatInt(end.UnixMilli(), 10),
				"page_size": strconv.Itoa(walletPage),
				"page":      strconv.Itoa(page),
			}
			var res map[string][]movement
			if err := s.c.call(ctx, method, params, &res); err != nil {
				return err
			}
			for _, m := range res[list] {
				if err := each(m); err != nil {
					return err
				}
			}
			if len(res[list]) < walletPage {
				break
			}
		}
	}
	return nil
}

func mapMovement(m movement, typ model.Type, prefix string) (model.Activity, bool) {
	qty := m.Amount.dec().Abs()
	if string(m.ID) == "" || m.Currency == "" || qty.IsZero() {
		return model.Activity{}, false
	}
	asset := model.CryptoOrFiat(m.Currency)
	a := model.Activity{
		NativeID: prefix + string(m.ID), Time: msTime(m.CreateTime.int()), Type: typ,
		Base: model.Amount{Asset: asset, Qty: qty}, Address: m.Address, TxID: m.TxID, Network: m.Network,
	}
	if fee := m.Fee.dec().Abs(); fee.GreaterThan(decimal.Zero) {
		a.Fee = &model.Amount{Asset: asset, Qty: fee}
	}
	return a, true
}
