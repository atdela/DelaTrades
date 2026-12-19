package market

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// OpenInterest is a perpetual's open interest at T (Unix ms): in its base
// coin, and its value in the quote, 0 where Binance does not tell it.
type OpenInterest struct {
	T         int64
	OI, Value float64
}

// OpenInterest asks for a perpetual's open interest now (weight 1).
func (p Perp) OpenInterest(ctx context.Context, symbol string) (OpenInterest, error) {
	body, err := get(ctx, p.HTTP, p.rest()+"/fapi/v1/openInterest?symbol="+url.QueryEscape(perpSymbol(symbol)))
	if err != nil {
		return OpenInterest{}, fmt.Errorf("binance open interest: %w", err)
	}
	var r struct {
		OI   string `json:"openInterest"`
		Time int64  `json:"time"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return OpenInterest{}, fmt.Errorf("binance open interest: %w", err)
	}
	oi, err := strconv.ParseFloat(r.OI, 64)
	if err != nil || r.Time == 0 {
		return OpenInterest{}, fmt.Errorf("binance open interest: %.200s", body)
	}
	return OpenInterest{T: r.Time, OI: oi}, nil
}

// OIPeriods are the periods Binance keeps open interest's history in, and
// their lengths in ms. It keeps the last 30 days only.
var OIPeriods = []struct {
	Name string
	Ms   int64
}{{"5m", 300_000}, {"15m", 900_000}, {"30m", 1_800_000}, {"1h", 3_600_000}, {"2h", 7_200_000},
	{"4h", 14_400_000}, {"6h", 21_600_000}, {"12h", 43_200_000}, {"1d", 86_400_000}}

// OpenInterestHist asks for up to limit (500 at most) samples of open
// interest a period apart, the newest at or before end (0 for now), oldest
// first. Each is stamped with the period's boundary it was taken at.
func (p Perp) OpenInterestHist(ctx context.Context, symbol, period string, end int64, limit int) ([]OpenInterest, error) {
	q := url.Values{"symbol": {perpSymbol(symbol)}, "period": {period}, "limit": {strconv.Itoa(limit)}}
	if end > 0 {
		q.Set("endTime", strconv.FormatInt(end, 10))
	}
	body, err := get(ctx, p.HTTP, p.rest()+"/futures/data/openInterestHist?"+q.Encode())
	if err != nil {
		return nil, fmt.Errorf("binance open interest history: %w", err)
	}
	var rows []struct {
		OI    string `json:"sumOpenInterest"`
		Value string `json:"sumOpenInterestValue"`
		T     int64  `json:"timestamp"`
	}
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, fmt.Errorf("binance open interest history: %w", err)
	}
	out := make([]OpenInterest, 0, len(rows))
	for _, r := range rows {
		oi, err := strconv.ParseFloat(r.OI, 64)
		if err != nil || oi <= 0 {
			continue
		}
		v, _ := strconv.ParseFloat(r.Value, 64)
		out = append(out, OpenInterest{T: r.T, OI: oi, Value: v})
	}
	return out, nil
}

// FundingHours asks how many hours apart a perpetual's funding is settled:
// Binance lists only those not 8 hours apart.
func (p Perp) FundingHours(ctx context.Context, symbol string) (float64, error) {
	body, err := get(ctx, p.HTTP, p.rest()+"/fapi/v1/fundingInfo")
	if err != nil {
		return 0, fmt.Errorf("binance funding info: %w", err)
	}
	var rows []struct {
		Symbol string  `json:"symbol"`
		Hours  float64 `json:"fundingIntervalHours"`
	}
	if err := json.Unmarshal(body, &rows); err != nil {
		return 0, fmt.Errorf("binance funding info: %w", err)
	}
	for _, r := range rows {
		if r.Symbol == perpSymbol(symbol) && r.Hours > 0 {
			return r.Hours, nil
		}
	}
	return 8, nil
}

// ForceOrder is a liquidation Binance tells of: a long's sold off when
// Sell, a short's bought back otherwise, filled at T (Unix ms).
type ForceOrder struct {
	Symbol     string // Dela.ai's name: BTCUSDT.P
	T          int64
	Sell       bool
	Price, Qty float64 // the average fill and the quantity filled
}

// StreamForceOrders follows a perpetual's liquidations. Binance sends at
// most one a second for a market, the newest, and nothing while there are
// none.
func (p Perp) StreamForceOrders(ctx context.Context, symbol string, fn func(ForceOrder)) error {
	err := streamFrom(ctx, p.HTTP, p.ws()+"/market/ws/"+strings.ToLower(perpSymbol(symbol))+"@forceOrder", func(data []byte) error {
		o, err := parseForceOrder(data)
		if err == nil {
			fn(o)
		}
		return err
	})
	return fmt.Errorf("binance liquidations: %w", err)
}

func parseForceOrder(data []byte) (ForceOrder, error) {
	var m struct {
		E    string `json:"e"`
		Time int64  `json:"E"` // else "E" is read into E, as encoding/json matches keys case-insensitively
		O    struct {
			S    string `json:"s"`
			Side string `json:"S"`
			P    string `json:"p"`
			AP   string `json:"ap"`
			Q    string `json:"q"`
			Z    string `json:"z"`
			T    int64  `json:"T"`
		} `json:"o"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return ForceOrder{}, err
	}
	if m.E != "forceOrder" || m.O.S == "" || m.O.T == 0 {
		return ForceOrder{}, fmt.Errorf("not a liquidation: %.200s", data)
	}
	num := func(s ...string) float64 {
		for _, x := range s {
			if v, err := strconv.ParseFloat(x, 64); err == nil && v > 0 {
				return v
			}
		}
		return 0
	}
	return ForceOrder{Symbol: m.O.S + ".P", T: m.O.T, Sell: m.O.Side == "SELL", Price: num(m.O.AP, m.O.P), Qty: num(m.O.Z, m.O.Q)}, nil
}
