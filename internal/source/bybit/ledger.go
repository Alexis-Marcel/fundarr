package bybit

import (
	"context"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Alexis-Marcel/fundarr/internal/source"
	"github.com/Alexis-Marcel/fundarr/pkg/model"
	"github.com/shopspring/decimal"
)

const (
	// overlap re-reads a little before the last record seen: records can
	// appear late, and both legs of a trade must be read together.
	overlap = 72 * time.Hour
	// logWindow: the transaction log answers 7 days at most per query.
	logWindow = 7 * 24 * time.Hour
	// moveWindow: deposit and withdrawal records, under 30 days per query.
	moveWindow = 29 * 24 * time.Hour
	pageSize   = "50"
)

// str is a value Bybit writes either as a string or as a number.
type str string

func (s *str) UnmarshalJSON(b []byte) error {
	v := strings.Trim(string(b), `"`)
	if v == "null" {
		v = ""
	}
	*s = str(v)
	return nil
}

type logEntry struct {
	ID              str `json:"id"`
	Symbol          str `json:"symbol"`
	Category        str `json:"category"`
	Side            str `json:"side"`
	TransactionTime str `json:"transactionTime"`
	Type            str `json:"type"`
	Qty             str `json:"qty"`
	Currency        str `json:"currency"`
	Fee             str `json:"fee"`
	Change          str `json:"change"`
	TradeID         str `json:"tradeId"`
	OrderID         str `json:"orderId"`
}

type deposit struct {
	ID         str `json:"id"`
	Coin       str `json:"coin"`
	Chain      str `json:"chain"`
	Amount     str `json:"amount"`
	TxID       str `json:"txID"`
	Status     str `json:"status"`
	ToAddress  str `json:"toAddress"`
	SuccessAt  str `json:"successAt"`
	DepositFee str `json:"depositFee"`
}

type withdrawal struct {
	WithdrawID  str `json:"withdrawId"`
	TxID        str `json:"txID"`
	Coin        str `json:"coin"`
	Chain       str `json:"chain"`
	Amount      str `json:"amount"`
	WithdrawFee str `json:"withdrawFee"`
	Status      str `json:"status"`
	ToAddress   str `json:"toAddress"`
	CreateTime  str `json:"createTime"`
}

// start is where this run reads from: Bybit's 2 years on the first run,
// a little before the last record seen afterwards.
func (s *Source) start(since time.Time) time.Time {
	now := s.c.now().UTC()
	earliest := now.AddDate(-2, 0, 1).Truncate(time.Hour)
	if since.IsZero() {
		return earliest
	}
	from := since
	if s.st.Last > 0 {
		from = time.UnixMilli(s.st.Last).UTC()
	}
	from = from.Add(-overlap)
	if from.Before(earliest) {
		return earliest
	}
	return from
}

func (s *Source) Activities(ctx context.Context, f source.Fetch) error {
	from := s.start(f.Since)
	now := s.c.now().UTC()
	emit := func(a model.Activity) error {
		if a.Base.Asset.Symbol == "" || a.Base.Qty.IsZero() {
			return nil
		}
		return f.Emit(a)
	}
	progress(f, "transaction log since %s", from.Format(time.DateOnly))
	entries, err := s.transactionLog(ctx, from, now)
	if err != nil {
		return err
	}
	if err := mapLog(entries, emit); err != nil {
		return err
	}
	last := s.st.Last
	for _, e := range entries {
		last = max(last, msTime(string(e.TransactionTime)).UnixMilli())
	}
	progress(f, "deposits and withdrawals")
	deps, err := s.deposits(ctx, from, now)
	if err != nil {
		return err
	}
	for _, d := range deps {
		a, ok := mapDeposit(d)
		if !ok {
			continue
		}
		last = max(last, a.Time.UnixMilli())
		if err := emit(a); err != nil {
			return err
		}
	}
	wds, err := s.withdrawals(ctx, from, now)
	if err != nil {
		return err
	}
	for _, w := range wds {
		a, ok := mapWithdrawal(w)
		if !ok {
			continue
		}
		last = max(last, a.Time.UnixMilli())
		if err := emit(a); err != nil {
			return err
		}
	}
	s.st.Last = last
	return nil
}

// pages reads every page of one window, following nextPageCursor.
func (s *Source) pages(ctx context.Context, path string, q url.Values, read func(raw *pageResult) int) error {
	q.Set("limit", pageSize)
	seen := map[string]bool{}
	for {
		var res pageResult
		if err := s.c.get(ctx, path, q, &res); err != nil {
			return err
		}
		n := read(&res)
		if n == 0 || res.NextPageCursor == "" || seen[res.NextPageCursor] {
			return nil
		}
		seen[res.NextPageCursor] = true
		q.Set("cursor", res.NextPageCursor)
	}
}

type pageResult struct {
	List           []logEntry `json:"list"`
	Rows           rawRows    `json:"rows"`
	NextPageCursor string     `json:"nextPageCursor"`
}

// rawRows keeps deposit or withdrawal rows for the caller to decode.
type rawRows []map[string]str

// windows cuts [from, to] into spans of at most w (both ends included, in
// milliseconds).
func windows(from, to time.Time, w time.Duration) [][2]int64 {
	var out [][2]int64
	for t := from; t.Before(to); t = t.Add(w) {
		end := t.Add(w)
		if end.After(to) {
			end = to
		}
		out = append(out, [2]int64{t.UnixMilli(), end.UnixMilli() - 1})
	}
	return out
}

func span(q url.Values, w [2]int64) url.Values {
	q.Set("startTime", strconv.FormatInt(w[0], 10))
	q.Set("endTime", strconv.FormatInt(w[1], 10))
	return q
}

// transactionLog reads the Unified account's log, keyed by entry id.
func (s *Source) transactionLog(ctx context.Context, from, to time.Time) (map[string]logEntry, error) {
	out := map[string]logEntry{}
	for _, w := range windows(from, to, logWindow) {
		q := span(url.Values{"accountType": {"UNIFIED"}}, w)
		err := s.pages(ctx, "/v5/account/transaction-log", q, func(r *pageResult) int {
			for _, e := range r.List {
				id := string(e.ID)
				if id == "" {
					id = string(e.TransactionTime) + ":" + string(e.Type) + ":" + string(e.Currency) + ":" + string(e.Change)
				}
				out[id] = e
			}
			return len(r.List)
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Source) deposits(ctx context.Context, from, to time.Time) ([]deposit, error) {
	byID := map[string]deposit{}
	for _, w := range windows(from, to, moveWindow) {
		err := s.pages(ctx, "/v5/asset/deposit/query-record", span(url.Values{}, w), func(r *pageResult) int {
			for _, row := range r.Rows {
				d := deposit{ID: row["id"], Coin: row["coin"], Chain: row["chain"], Amount: row["amount"], TxID: row["txID"],
					Status: row["status"], ToAddress: row["toAddress"], SuccessAt: row["successAt"], DepositFee: row["depositFee"]}
				byID[depositID(d)] = d
			}
			return len(r.Rows)
		})
		if err != nil {
			return nil, err
		}
	}
	out := make([]deposit, 0, len(byID))
	for _, d := range byID {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return depositID(out[i]) < depositID(out[j]) })
	return out, nil
}

func (s *Source) withdrawals(ctx context.Context, from, to time.Time) ([]withdrawal, error) {
	byID := map[string]withdrawal{}
	for _, w := range windows(from, to, moveWindow) {
		// withdrawType 2: on-chain and to other Bybit users.
		err := s.pages(ctx, "/v5/asset/withdraw/query-record", span(url.Values{"withdrawType": {"2"}}, w), func(r *pageResult) int {
			for _, row := range r.Rows {
				x := withdrawal{WithdrawID: row["withdrawId"], TxID: row["txID"], Coin: row["coin"], Chain: row["chain"],
					Amount: row["amount"], WithdrawFee: row["withdrawFee"], Status: row["status"], ToAddress: row["toAddress"],
					CreateTime: row["createTime"]}
				byID[string(x.WithdrawID)] = x
			}
			return len(r.Rows)
		})
		if err != nil {
			return nil, err
		}
	}
	out := make([]withdrawal, 0, len(byID))
	for _, w := range byID {
		out = append(out, w)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].WithdrawID < out[j].WithdrawID })
	return out, nil
}

func depositID(d deposit) string {
	if d.ID != "" {
		return string(d.ID)
	}
	return string(d.TxID) + ":" + string(d.Coin) + ":" + string(d.Amount)
}

// mapDeposit: a deposit credited (status 3, success).
func mapDeposit(d deposit) (model.Activity, bool) {
	if d.Status != "3" {
		return model.Activity{}, false
	}
	a := model.Activity{
		NativeID: "deposit:" + depositID(d), Time: msTime(string(d.SuccessAt)), Type: model.Deposit,
		Base:    model.Amount{Asset: model.CryptoOrFiat(string(d.Coin)), Qty: dec(string(d.Amount))},
		Network: string(d.Chain), TxID: string(d.TxID), Note: "Bybit deposit",
	}
	return a, !a.Time.IsZero()
}

// mapWithdrawal: a withdrawal that went out; its fee is on top of the amount.
func mapWithdrawal(w withdrawal) (model.Activity, bool) {
	switch string(w.Status) {
	case "success", "BlockchainConfirmed":
	default:
		return model.Activity{}, false
	}
	asset := model.CryptoOrFiat(string(w.Coin))
	a := model.Activity{
		NativeID: "withdrawal:" + string(w.WithdrawID), Time: msTime(string(w.CreateTime)), Type: model.Withdrawal,
		Base:    model.Amount{Asset: asset, Qty: dec(string(w.Amount))},
		Network: string(w.Chain), TxID: string(w.TxID), Address: string(w.ToAddress), Note: "Bybit withdrawal",
	}
	if fee := dec(string(w.WithdrawFee)).Abs(); fee.IsPositive() {
		a.Fee = &model.Amount{Asset: asset, Qty: fee}
	}
	return a, !a.Time.IsZero()
}

// category says how a transaction log entry is read:
//   - "internal": moves between the Unified account, the Funding account
//     and Earn or custody (the coin stays the user's);
//   - "reward": interest, bonuses, airdrops, fee refunds, dividends
//     (negative interest, on a loan, is a fee);
//   - "margin": derivatives profit and loss (trades, funding, delivery,
//     liquidation);
//   - "exchange": everything else (spot trades, converts, repayments…):
//     the legs of one trade become a trade when they swap one coin for
//     another, a lone leg a deposit or withdrawal.
func category(typ, cat string) string {
	switch typ {
	case "TRANSFER_IN", "TRANSFER_OUT", "BONUS_TRANSFER_IN", "BONUS_TRANSFER_OUT",
		"CUSTODY_LOCK", "CUSTODY_UNLOCK", "CUSTODY_UNLOCK_REFUND", "LOANS_PLEDGE_ASSET",
		"FIXED_SAVING_PRINCIPAL_REDEMPTION", "PEF_TRANSFER_IN", "PEF_TRANSFER_OUT":
		return "internal"
	case "INTEREST", "BONUS", "AIRDROP", "FEE_REFUND", "BYUSDT_INTEREST", "PEF_PROFIT_SHARE",
		"STOCK_CORPORATE_ACTION_DIVIDEND":
		return "reward"
	case "SETTLEMENT", "DELIVERY", "LIQUIDATION", "ADL":
		return "margin"
	case "TRADE":
		if cat != "" && cat != "spot" {
			return "margin"
		}
		return "exchange"
	}
	if strings.HasSuffix(typ, "_SUBSCRIPTION") || strings.HasSuffix(typ, "_REDEMPTION") || strings.HasSuffix(typ, "_REFUND") {
		return "internal" // Earn products
	}
	return "exchange"
}

type line struct {
	id, sym, typ string
	at           time.Time
	amt, fee     decimal.Decimal // amt: before the fee
}

type group struct {
	key, ref, cat string
	lines         []line
}

func mapLog(entries map[string]logEntry, emit func(model.Activity) error) error {
	groups := map[string]*group{}
	for id, e := range entries {
		typ := strings.ToUpper(string(e.Type))
		cat := category(typ, strings.ToLower(string(e.Category)))
		if cat == "internal" {
			continue
		}
		sym := strings.ToUpper(string(e.Currency))
		if sym == "" {
			continue
		}
		fee := dec(string(e.Fee))
		change := dec(string(e.Change))
		if e.Change == "" {
			change = dec(string(e.Qty)).Sub(fee)
		}
		l := line{id: id, sym: sym, typ: typ, at: msTime(string(e.TransactionTime)), amt: change.Add(fee), fee: fee}
		ref := id
		if cat == "exchange" {
			switch {
			case e.TradeID != "":
				ref = "trade:" + string(e.TradeID)
			case e.OrderID != "":
				ref = "order:" + string(e.OrderID)
			}
		}
		k := ref + "|" + cat
		g := groups[k]
		if g == nil {
			g = &group{key: k, ref: ref, cat: cat}
			groups[k] = g
		}
		g.lines = append(g.lines, l)
	}
	list := make([]*group, 0, len(groups))
	for _, g := range groups {
		sort.Slice(g.lines, func(i, j int) bool { return g.lines[i].id < g.lines[j].id })
		list = append(list, g)
	}
	sort.Slice(list, func(i, j int) bool {
		a, b := list[i].lines[0].at, list[j].lines[0].at
		if !a.Equal(b) {
			return a.Before(b)
		}
		return list[i].key < list[j].key
	})
	for _, g := range list {
		if err := g.emit(emit); err != nil {
			return err
		}
	}
	return nil
}

// emit turns one group into activities, amounts netted per coin.
func (g *group) emit(emit func(model.Activity) error) error {
	net := map[string]decimal.Decimal{}
	fees := map[string]decimal.Decimal{}
	var syms []string
	var at time.Time
	for _, l := range g.lines {
		if _, ok := net[l.sym]; !ok {
			syms = append(syms, l.sym)
		}
		net[l.sym] = net[l.sym].Add(l.amt)
		fees[l.sym] = fees[l.sym].Add(l.fee)
		if l.at.After(at) {
			at = l.at
		}
	}
	sort.Strings(syms)
	var moved []string
	for _, s := range syms {
		if !net[s].IsZero() {
			moved = append(moved, s)
		}
	}
	id := g.ref
	note := "Bybit " + strings.ToLower(strings.ReplaceAll(g.lines[0].typ, "_", " "))
	feeTaken := map[string]bool{}
	feeOf := func(sym string) *model.Amount {
		if f := fees[sym]; f.IsPositive() && !feeTaken[sym] {
			feeTaken[sym] = true
			return &model.Amount{Asset: model.CryptoOrFiat(sym), Qty: f}
		}
		return nil
	}

	if g.cat == "exchange" && len(moved) == 2 && net[moved[0]].Sign() != net[moved[1]].Sign() {
		base, quote := moved[0], moved[1]
		if quoteRank(base) < quoteRank(quote) || (quoteRank(base) == quoteRank(quote) && net[base].IsNegative()) {
			base, quote = quote, base
		}
		a := model.Activity{
			NativeID: id, Time: at, Type: model.Trade, Side: model.Buy,
			Base:  model.Amount{Asset: model.CryptoOrFiat(base), Qty: net[base].Abs()},
			Quote: &model.Amount{Asset: model.CryptoOrFiat(quote), Qty: net[quote].Abs()},
			Note:  note,
		}
		if net[base].IsNegative() {
			a.Side = model.Sell
		}
		if a.Fee = feeOf(quote); a.Fee == nil {
			a.Fee = feeOf(base)
		}
		if err := emit(a); err != nil {
			return err
		}
	} else {
		for _, s := range moved {
			v := net[s]
			a := model.Activity{NativeID: id, Time: at, Note: note, Base: model.Amount{Asset: model.CryptoOrFiat(s), Qty: v.Abs()}}
			if len(moved) > 1 {
				a.NativeID = id + ":" + s
			}
			switch {
			case g.cat == "reward" && v.IsPositive():
				a.Type = model.Reward
			case g.cat == "margin" && v.IsPositive():
				a.Type, a.Note = model.Reward, note+": profit"
			case g.cat == "margin":
				a.Type, a.Note = model.Fee, note+": loss"
			case g.cat == "reward":
				a.Type = model.Fee
			case v.IsPositive():
				a.Type = model.Deposit
			default:
				a.Type = model.Withdrawal
			}
			a.Fee = feeOf(s)
			if err := emit(a); err != nil {
				return err
			}
		}
	}
	for _, s := range syms {
		if feeTaken[s] || fees[s].IsZero() {
			continue
		}
		a := model.Activity{NativeID: id + ":fee:" + s, Time: at, Type: model.Fee, Note: note + " fee",
			Base: model.Amount{Asset: model.CryptoOrFiat(s), Qty: fees[s].Abs()}}
		if fees[s].IsNegative() {
			a.Type, a.Note = model.Reward, note+" fee rebate"
		}
		if err := emit(a); err != nil {
			return err
		}
	}
	return nil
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
