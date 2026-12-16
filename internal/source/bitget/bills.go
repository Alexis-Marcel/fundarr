package bitget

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

// overlap re-reads a little before the last bill seen: bills can appear
// late, and the legs of a trade must be read together.
const overlap = 72 * time.Hour

// window is the longest span the bills endpoint accepts (90 days).
const window = 90 * 24 * time.Hour

// opened: Bitget's history starts in 2018.
var opened = time.Date(2018, 1, 1, 0, 0, 0, 0, time.UTC)

// Page sizes, the most each endpoint returns (variables for tests).
var (
	billPage   = 500
	recordPage = 100
)

type bill struct {
	BillID       string `json:"billId"`
	BizOrderID   string `json:"bizOrderId"`
	Coin         string `json:"coin"`
	GroupType    string `json:"groupType"`
	BusinessType string `json:"businessType"`
	Size         string `json:"size"`
	Balance      string `json:"balance"`
	Fees         string `json:"fees"`
	CTime        string `json:"cTime"`
}

// record is a deposit or a withdrawal from the wallet records.
type record struct {
	OrderID   string `json:"orderId"`
	TradeID   string `json:"tradeId"`
	Coin      string `json:"coin"`
	Chain     string `json:"chain"`
	Dest      string `json:"dest"`
	ToAddress string `json:"toAddress"`
	CTime     string `json:"cTime"`
}

func (s *Source) Activities(ctx context.Context, f source.Fetch) error {
	now := s.c.now().UTC()
	from := opened
	if !f.Since.IsZero() {
		since := f.Since
		if s.st.Last > 0 {
			since = time.UnixMilli(s.st.Last)
		}
		if t := since.Add(-overlap); t.After(from) {
			from = t
		}
	}
	var bills []bill
	seen := map[string]bool{}
	for end := now; end.After(from); end = end.Add(-window) {
		start := end.Add(-window)
		if start.Before(from) {
			start = from
		}
		page, err := s.bills(ctx, start, end)
		if err != nil {
			return err
		}
		for _, b := range page {
			if !seen[b.BillID] {
				seen[b.BillID] = true
				bills = append(bills, b)
			}
		}
		if len(page) > 0 {
			progress(f, "bills: %d up to %s", len(bills), start.Format(time.DateOnly))
		}
	}
	recs := map[string]record{}
	for _, kind := range []string{"deposit", "withdrawal"} {
		if !hasGroup(bills, kind) {
			continue
		}
		if err := s.records(ctx, kind, from, now, recs); err != nil {
			// Only the chain and hash come from there: go on without them.
			progress(f, "%s records unavailable (%v): no transaction hashes", kind, err)
		}
	}
	if err := mapBills(bills, recs, f.Emit); err != nil {
		return err
	}
	for _, b := range bills {
		if t := msTime(b.CTime); !t.IsZero() && t.UnixMilli() > s.st.Last {
			s.st.Last = t.UnixMilli()
		}
	}
	return nil
}

func hasGroup(bills []bill, kind string) bool {
	g := map[string]string{"deposit": "deposit", "withdrawal": "withdraw"}[kind]
	for _, b := range bills {
		if strings.EqualFold(b.GroupType, g) {
			return true
		}
	}
	return false
}

// bills reads one window, newest first, page by page.
func (s *Source) bills(ctx context.Context, start, end time.Time) ([]bill, error) {
	var out []bill
	q := url.Values{
		"startTime": {strconv.FormatInt(start.UnixMilli(), 10)},
		"endTime":   {strconv.FormatInt(end.UnixMilli(), 10)},
		"limit":     {strconv.Itoa(billPage)},
	}
	for {
		var page []bill
		if err := s.c.get(ctx, "/api/v2/spot/account/bills", q, &page); err != nil {
			return nil, err
		}
		out = append(out, page...)
		if len(page) < billPage {
			return out, nil
		}
		q.Set("idLessThan", page[len(page)-1].BillID)
	}
}

// records reads deposit or withdrawal records into recs, keyed by order id.
func (s *Source) records(ctx context.Context, kind string, from, to time.Time, recs map[string]record) error {
	path := "/api/v2/spot/wallet/deposit-records"
	if kind == "withdrawal" {
		path = "/api/v2/spot/wallet/withdrawal-records"
	}
	for end := to; end.After(from); end = end.Add(-window) {
		start := end.Add(-window)
		if start.Before(from) {
			start = from
		}
		q := url.Values{
			"startTime": {strconv.FormatInt(start.UnixMilli(), 10)},
			"endTime":   {strconv.FormatInt(end.UnixMilli(), 10)},
			"limit":     {strconv.Itoa(recordPage)},
		}
		for {
			var page []record
			if err := s.c.get(ctx, path, q, &page); err != nil {
				return err
			}
			for _, r := range page {
				recs[r.OrderID] = r
			}
			if len(page) < recordPage {
				break
			}
			q.Set("idLessThan", page[len(page)-1].OrderID)
		}
	}
	return nil
}

// ---- mapping

// line is a bill, normalized: amt is the change before the fee, fee what
// was charged on top (positive).
type line struct {
	id, order, group, biz, sym string
	at                         time.Time
	amt, fee                   decimal.Decimal
}

// category says how a bill is read:
//   - "internal": moves between the spot account and Earn, futures, bots or
//     sub-accounts (transfers, Earn subscriptions and redemptions, locks);
//   - "move": deposit and withdrawal;
//   - "reward": Earn interest, rebates, airdrops and other rewards;
//   - "exchange": everything else (trades, converts, fiat and P2P orders):
//     the bills of one order become a trade when they swap one coin for
//     another, a deposit or a withdrawal otherwise.
func category(group, biz string) string {
	switch {
	case biz == "SYSTEM_LOCK" || biz == "USER_LOCK" || strings.Contains(biz, "TRANSFER"):
		return "internal"
	case group == "transfer":
		return "internal"
	case group == "deposit" || group == "withdraw":
		return "move"
	case strings.Contains(biz, "INTEREST") || strings.Contains(biz, "REWARD") || strings.Contains(biz, "REBATE") ||
		strings.Contains(biz, "AIRDROP") || strings.Contains(biz, "PROFIT") || strings.Contains(biz, "BONUS"):
		return "reward"
	case group == "financial":
		return "internal"
	}
	return "exchange"
}

// lines normalizes bills in time order. A bill's balance (after it) and the
// one before it of the same coin tell whether the fee was in the size: when
// the balance moved by size alone, the fee was already in it.
func lines(bills []bill) []line {
	sort.SliceStable(bills, func(i, j int) bool {
		a, b := msTime(bills[i].CTime), msTime(bills[j].CTime)
		if !a.Equal(b) {
			return a.Before(b)
		}
		return idLess(bills[i].BillID, bills[j].BillID)
	})
	prev := map[string]decimal.Decimal{}
	out := make([]line, 0, len(bills))
	for _, b := range bills {
		sym := strings.ToUpper(strings.TrimSpace(b.Coin))
		if sym == "" {
			continue
		}
		size, fee := dec(b.Size), dec(b.Fees).Abs()
		amt := size
		if p, ok := prev[sym]; ok && b.Balance != "" && !fee.IsZero() {
			if dec(b.Balance).Sub(p).Equal(size) {
				amt = size.Add(fee) // the fee was taken from the size
			}
		}
		if b.Balance != "" {
			prev[sym] = dec(b.Balance)
		}
		out = append(out, line{id: b.BillID, order: b.BizOrderID, group: strings.ToLower(b.GroupType),
			biz: strings.ToUpper(b.BusinessType), sym: sym, at: msTime(b.CTime), amt: amt, fee: fee})
	}
	return out
}

// idLess orders Bitget's numeric ids.
func idLess(a, b string) bool {
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	return a < b
}

type group struct {
	key, id, cat string
	lines        []line
}

func mapBills(bills []bill, recs map[string]record, emit func(model.Activity) error) error {
	groups := map[string]*group{}
	var order []*group
	for _, l := range lines(bills) {
		cat := category(l.group, l.biz)
		if cat == "internal" {
			if err := emitFee(emit, "bill:"+l.id+":fee", l.at, l.sym, l.fee, "Bitget "+strings.ToLower(l.biz)+" fee"); err != nil {
				return err
			}
			continue
		}
		id := "bill:" + l.id
		if cat == "exchange" && l.order != "" {
			id = "order:" + l.order
		}
		k := cat + "|" + id
		g := groups[k]
		if g == nil {
			g = &group{key: k, id: id, cat: cat}
			groups[k] = g
			order = append(order, g)
		}
		g.lines = append(g.lines, l)
	}
	for _, g := range order {
		if err := g.emit(recs, emit); err != nil {
			return err
		}
	}
	return nil
}

func (g *group) emit(recs map[string]record, emit func(model.Activity) error) error {
	net := map[string]decimal.Decimal{}
	fees := map[string]decimal.Decimal{}
	var syms []string
	var at time.Time
	for _, l := range g.lines {
		if _, ok := net[l.sym]; !ok {
			if _, ok := fees[l.sym]; !ok {
				syms = append(syms, l.sym)
			}
		}
		if l.biz == "DEDUCTION_HANDLING_FEE" {
			// A fee bill of the order: what left is its fee.
			fees[l.sym] = fees[l.sym].Add(l.amt.Neg()).Add(l.fee)
		} else {
			net[l.sym] = net[l.sym].Add(l.amt)
			fees[l.sym] = fees[l.sym].Add(l.fee)
		}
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
	first := g.lines[0]
	note := "Bitget " + strings.ToLower(first.biz)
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
			NativeID: g.id, Time: at, Type: model.Trade, Side: model.Buy,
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
			a := model.Activity{NativeID: g.id, Time: at, Note: note, Base: model.Amount{Asset: model.CryptoOrFiat(s), Qty: v.Abs()}}
			if len(moved) > 1 {
				a.NativeID = g.id + ":" + s
			}
			switch {
			case g.cat == "reward" && v.IsPositive():
				a.Type = model.Reward
			case g.cat == "reward":
				a.Type = model.Fee
			case v.IsPositive():
				a.Type = model.Deposit
			default:
				a.Type = model.Withdrawal
			}
			if g.cat == "move" {
				if r, ok := recs[first.order]; ok && first.order != "" {
					a.Network = r.Chain
					if strings.EqualFold(r.Dest, "on_chain") {
						a.TxID = r.TradeID
					} else {
						a.Note = note + " (Bitget internal transfer)"
					}
					if a.Type == model.Withdrawal {
						a.Address = r.ToAddress
					}
				}
			}
			a.Fee = feeOf(s)
			if err := emit(a); err != nil {
				return err
			}
		}
	}
	for _, s := range syms {
		if feeTaken[s] {
			continue
		}
		fid := g.id + ":fee"
		if len(syms) > 1 {
			fid += ":" + s
		}
		if err := emitFee(emit, fid, at, s, fees[s], note+" fee"); err != nil {
			return err
		}
	}
	return nil
}

// emitFee records a fee not attached to another activity.
func emitFee(emit func(model.Activity) error, id string, at time.Time, sym string, fee decimal.Decimal, note string) error {
	if !fee.IsPositive() {
		return nil
	}
	return emit(model.Activity{NativeID: id, Time: at, Type: model.Fee, Note: note,
		Base: model.Amount{Asset: model.CryptoOrFiat(sym), Qty: fee}})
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
