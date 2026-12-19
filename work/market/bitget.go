package market

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Bitget serves its spot pairs and its USDT perpetuals from two v2 APIs:
// /api/v2/spot and /api/v2/mix/market. From mainland China it takes a proxy
// (the system's). Its candles take endTime/startTime in milliseconds and
// return the oldest first, like Binance's. /candles keeps the bars that
// opened by endTime, /history-candles only those that closed by it.
const (
	bitgetPrefix = "BITGET:"
	bitgetREST   = "https://api.bitget.com/api/v2"
	bitgetWS     = "wss://ws.bitget.com/v2/ws/public"
)

// Bitget reads Bitget's spot pairs, Market "spot", or its USDT perpetuals,
// "USDT-FUTURES", by Dela.ai's names: "BITGET:BTCUSDT", "BITGET:BTCUSDT.P".
type Bitget struct {
	HTTP   *http.Client
	Market string // "spot" or "USDT-FUTURES"
}

func (b Bitget) perp() bool { return b.Market == "USDT-FUTURES" }

// id is Dela.ai's name for Bitget's symbol.
func (b Bitget) id(symbol string) string {
	if b.perp() {
		return bitgetPrefix + symbol + ".P"
	}
	return bitgetPrefix + symbol
}

// code is Bitget's symbol for a market Dela.ai names id.
func (b Bitget) code(id string) string { return Code(id) }

// call asks Bitget's path with q, filling result with the "data" it answers.
func (b Bitget) call(ctx context.Context, path string, q url.Values, result any) error {
	u := bitgetREST + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	body, err := get(ctx, b.HTTP, u)
	if err != nil {
		return err
	}
	return parseBitget(body, result)
}

// Bitget answers 200 with its own code: {"code":"00000", "data": ...}.
func parseBitget(body []byte, result any) error {
	var r struct {
		Code string          `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return err
	}
	if r.Code != "00000" {
		return fmt.Errorf("%s %s", r.Code, r.Msg)
	}
	return json.Unmarshal(r.Data, result)
}

// bitgetRecentCandles is how far /candles reaches back. Older bars live on
// /history-candles; without it scrolling left stops about a month early.
const bitgetRecentCandles = 30 * 24 * time.Hour

// bitgetHistoryPage is the largest limit Bitget's /history-candles accepts.
// Asking for more is rejected: spot answers 40020, perpetuals 40053 with
// "limit should be between 1~200". loadOlder asks for 1000, so history pages
// must be fetched a page at a time.
const bitgetHistoryPage = 200

// bitgetHistoryWindow is the widest startTime..endTime span Bitget's
// /history-candles accepts. A span over about 90 days is rejected with 40017
// "Parameter verification failed startTime || endTime". Short intervals fit
// (n+2) bars in this window, but daily/weekly bars would span 200+ days, so
// the window is capped here and the loop pages back with a fresh window.
const bitgetHistoryWindow = 89 * 24 * time.Hour

// Klines returns up to limit (at most 1000) bars opening at or before end,
// oldest first, as Binance.Klines. Bitget's spot and its perpetuals take
// different names for the same sizes, so each asks for its own and the rest
// are grouped.
func (b Bitget) Klines(ctx context.Context, symbol, interval string, end int64, limit int) ([]Bar, error) {
	if g, ok, err := groupingOf(interval, bitgetLengths(b.perp()), time.UTC); err != nil || ok {
		if err != nil {
			return nil, err
		}
		return g.klines(ctx, b, symbol, end, limit, 1000)
	}
	// /candles only reaches back about 30 days. Older ends must use the
	// history endpoint, whose limit caps at 200 and so needs paging.
	if end > 0 && end < time.Now().Add(-bitgetRecentCandles).UnixMilli() {
		return b.historyKlines(ctx, symbol, interval, end, limit)
	}
	q := url.Values{
		"symbol":      {b.code(symbol)},
		"granularity": {bitgetGranularity(interval, b.perp())},
		"limit":       {strconv.Itoa(limit)},
	}
	if end > 0 {
		q.Set("endTime", strconv.FormatInt(end, 10))
	}
	path := "/spot/market/candles"
	if b.perp() {
		path = "/mix/market/candles"
		q.Set("productType", b.Market)
	}
	var r [][]string
	if err := b.call(ctx, path, q, &r); err != nil {
		return nil, fmt.Errorf("bitget klines: %w", err)
	}
	bars, err := parseBitgetKlines(r)
	if err != nil || len(bars) >= limit {
		return bars, err
	}
	// /candles holds only so many bars (the perpetuals' 1d just 90): the
	// history endpoint has the rest. Should it fail, the next older page
	// asks again and reports it.
	if len(bars) > 0 {
		end = bars[0].T - 1
	}
	if end <= 0 {
		return bars, nil
	}
	older, err := b.historyKlines(ctx, symbol, interval, end, limit-len(bars))
	if err != nil {
		return bars, nil
	}
	return append(older, bars...), nil
}

// historyKlines pages the /history-candles endpoint until it has limit bars
// opening at or before end, oldest first. Each request asks for at most
// bitgetHistoryPage bars and moves end to just before the page's oldest bar.
// The endpoint keeps only bars that have closed by endTime, so it is asked
// for a bar's length past end; asked for end itself it drops the bar opening
// at end, one bar at every page's seam. A start bounds the window so the
// endpoint is not asked for all time.
func (b Bitget) historyKlines(ctx context.Context, symbol, interval string, end int64, limit int) ([]Bar, error) {
	path := "/spot/market/history-candles"
	if b.perp() {
		path = "/mix/market/history-candles"
	}
	var ivms, reach int64
	if iv, ok := ParseInterval(interval); ok {
		ivms, reach = iv.Ms(), iv.Ms()
		if iv.Unit == 'M' {
			reach = int64(iv.N) * 31 * 24 * time.Hour.Milliseconds()
		}
	}
	var out []Bar
	for end > 0 && len(out) < limit {
		n := min(bitgetHistoryPage, limit-len(out))
		stop := end + reach
		q := url.Values{
			"symbol":      {b.code(symbol)},
			"granularity": {bitgetGranularity(interval, b.perp())},
			"limit":       {strconv.Itoa(n)},
			"endTime":     {strconv.FormatInt(stop, 10)},
		}
		if b.perp() {
			q.Set("productType", b.Market)
		}
		if ivms > 0 {
			// Bitget rejects spans over ~90 days (40017): daily and longer
			// bars get fewer per page, and the loop pages on.
			window := min(int64(n+2)*ivms, bitgetHistoryWindow.Milliseconds())
			q.Set("startTime", strconv.FormatInt(max(stop-window, 0), 10))
		}
		var rows [][]string
		if err := b.call(ctx, path, q, &rows); err != nil {
			return nil, fmt.Errorf("bitget history klines: %w", err)
		}
		got, err := parseBitgetKlines(rows)
		if err != nil {
			return nil, err
		}
		// Only bars opening by end count: a month is 28 to 31 days, so one
		// opening after end may have closed. Each page thus ends before the
		// last one began, even from an endpoint that ignored endTime.
		got = slices.DeleteFunc(got, func(bar Bar) bool { return bar.T > end })
		if len(got) == 0 {
			break
		}
		out = append(got, out...)
		end = got[0].T - 1
	}
	return out, nil
}

// Bitget names the same bars differently on its spot and its futures APIs:
// spot uses 1min and 1day, the futures use 1m and 1D. The non-utc sizes open
// at 16:00 UTC (Beijing midnight), so the daily, weekly, monthly and longer
// hours use the utc variants to open at 00:00 UTC on both APIs.
func bitgetGranularity(interval string, perp bool) string {
	m := map[string]string{"1m": "1min", "3m": "3min", "5m": "5min", "15m": "15min", "30m": "30min", "1h": "1h", "4h": "4h", "6h": "6Hutc", "12h": "12Hutc", "1d": "1Dutc", "1w": "1Wutc", "1M": "1Mutc"}
	if perp {
		m = map[string]string{"1m": "1m", "3m": "3m", "5m": "5m", "15m": "15m", "30m": "30m", "1h": "1H", "4h": "4H", "6h": "6Hutc", "12h": "12Hutc", "1d": "1Dutc", "1w": "1Wutc", "1M": "1Mutc"}
	}
	return m[interval]
}

// bitgetLengths are the intervals Dela.ai names that the feed serves
// natively; the rest, like 2h, are grouped from them. Both APIs have the same
// set; only the names they use for them differ (bitgetGranularity).
func bitgetLengths(perp bool) []string {
	return []string{"1m", "3m", "5m", "15m", "30m", "1h", "4h", "6h", "12h", "1d", "1w", "1M"}
}

// Each row is ["open time", "open", "high", "low", "close", "volume", ...],
// the oldest first; the spot's eighth field is the quote volume.
func parseBitgetKlines(rows [][]string) ([]Bar, error) {
	bars := make([]Bar, 0, len(rows))
	for _, r := range rows {
		if len(r) < 6 {
			return nil, fmt.Errorf("kline row has %d fields", len(r))
		}
		t, err := strconv.ParseInt(r[0], 10, 64)
		if err != nil {
			return nil, err
		}
		bar, err := ohlcv(t, [5]string(r[1:6]))
		if err != nil {
			return nil, fmt.Errorf("kline %d: %w", t, err)
		}
		bars = append(bars, bar)
	}
	return bars, nil
}

type bitgetInstrument struct {
	Symbol     string `json:"symbol"`
	Base       string `json:"baseCoin"`
	Quote      string `json:"quoteCoin"`
	Status     string `json:"status"`       // the spot's: "online"
	SymStatus  string `json:"symbolStatus"` // the futures': "normal"
	Type       string `json:"symbolType"`   // the futures': "perpetual"
	PricePlace string `json:"pricePrecision"`
	PriceStep  string `json:"priceEndStep"` // the futures' tick, in decimals
}

// Symbols looks markets up by name: one by itself, more among them all. One
// unknown name fails the lookup.
func (b Bitget) Symbols(ctx context.Context, names ...string) ([]Symbol, error) {
	var all []bitgetInstrument
	if b.perp() {
		err := b.call(ctx, "/mix/market/contracts", url.Values{"productType": {b.Market}}, &all)
		if err != nil {
			return nil, fmt.Errorf("bitget symbols: %w", err)
		}
	} else {
		if err := b.call(ctx, "/spot/public/symbols", url.Values{}, &all); err != nil {
			return nil, fmt.Errorf("bitget symbols: %w", err)
		}
	}
	syms := b.symbols(all)
	if len(names) == 0 {
		return syms, nil
	}
	var out []Symbol
	for _, n := range names {
		i := slices.IndexFunc(syms, func(s Symbol) bool { return s.Name == n })
		if i < 0 {
			return nil, fmt.Errorf("bitget: no %s", n)
		}
		out = append(out, syms[i])
	}
	return out, nil
}

// symbols keeps the markets trading, and of the futures the USDT perpetuals.
func (b Bitget) symbols(list []bitgetInstrument) []Symbol {
	var out []Symbol
	for _, s := range list {
		if b.perp() {
			if s.SymStatus != "normal" || s.Type != "perpetual" || s.Quote != "USDT" {
				continue
			}
		} else if s.Status != "online" {
			continue
		}
		tick := 0.0
		place := s.PricePlace
		if b.perp() {
			place = s.PriceStep
		}
		if n, err := strconv.Atoi(place); err == nil {
			tick = math.Pow10(-n)
		}
		out = append(out, Symbol{Name: b.id(s.Symbol), Base: s.Base, Quote: s.Quote, Tick: tick})
	}
	return out
}

type bitgetTicker struct {
	Symbol      string `json:"symbol"`
	Open        string `json:"open"`
	Open24h     string `json:"open24h"` // the futures' tickers have no "open"
	Last        string `json:"lastPr"`
	QuoteVolume string `json:"quoteVolume"`
	Mark        string `json:"markPrice"`
	Rate        string `json:"fundingRate"`
	Next        string `json:"nextUpdate"` // the current-fund-rate endpoint's
}

// open is the day's opening price, from either API's field.
func (x bitgetTicker) dayOpen() string {
	if x.Open != "" {
		return x.Open
	}
	return x.Open24h
}

// Tickers returns every market traded in the last day. The futures' list
// holds their mark price and funding too, which Funding reads from its own.
func (b Bitget) Tickers(ctx context.Context) ([]Ticker, error) {
	path, q := "/spot/market/tickers", url.Values{}
	if b.perp() {
		path, q = "/mix/market/tickers", url.Values{"productType": {b.Market}}
	}
	var list []bitgetTicker
	if err := b.call(ctx, path, q, &list); err != nil {
		return nil, fmt.Errorf("bitget tickers: %w", err)
	}
	out := make([]Ticker, 0, len(list))
	for _, x := range list {
		if b.perp() && (strings.Contains(x.Symbol, "_") || !strings.HasSuffix(x.Symbol, "USDT")) {
			continue
		}
		t, err := ticker(b.id(x.Symbol), x.dayOpen(), x.Last, x.QuoteVolume)
		if err != nil {
			return nil, err
		}
		if t.QuoteVolume > 0 {
			out = append(out, t)
		}
	}
	return out, nil
}

// Funding asks for a perpetual's mark price and funding. Bitget splits the
// two across the tickers' and the current-fund-rate's endpoints.
func (b Bitget) Funding(ctx context.Context, symbol string) (Funding, error) {
	if !b.perp() {
		return Funding{}, fmt.Errorf("bitget: %s is no perpetual", symbol)
	}
	code := b.code(symbol)
	// The tickers endpoint ignores symbol and answers with them all: find
	// ours here rather than trusting the query.
	var ticks []bitgetTicker
	if err := b.call(ctx, "/mix/market/tickers", url.Values{"productType": {b.Market}}, &ticks); err != nil {
		return Funding{}, fmt.Errorf("bitget funding: %w", err)
	}
	i := slices.IndexFunc(ticks, func(x bitgetTicker) bool { return x.Symbol == code })
	if i < 0 {
		return Funding{}, fmt.Errorf("bitget funding: no %s", symbol)
	}
	var rates []bitgetTicker
	q := url.Values{"productType": {b.Market}, "symbol": {code}}
	if err := b.call(ctx, "/mix/market/current-fund-rate", q, &rates); err != nil {
		return Funding{}, fmt.Errorf("bitget funding rate: %w", err)
	}
	if len(rates) != 1 {
		return Funding{}, fmt.Errorf("bitget funding rate: %d for %s", len(rates), symbol)
	}
	var f Funding
	var err error
	if f.Mark, err = strconv.ParseFloat(ticks[i].Mark, 64); err != nil {
		return Funding{}, fmt.Errorf("bitget mark price %q", ticks[i].Mark)
	}
	if f.Rate, err = strconv.ParseFloat(rates[0].Rate, 64); err != nil {
		return Funding{}, fmt.Errorf("bitget funding rate %q", rates[0].Rate)
	}
	if f.Next, err = strconv.ParseInt(rates[0].Next, 10, 64); err != nil {
		return Funding{}, fmt.Errorf("bitget funding time %q", rates[0].Next)
	}
	return f, nil
}

// Bitget's public stream wants a plain-text ping, not a JSON object: a JSON
// {"op":"ping"} gets 30002 Unrecognized request and the stream closes. It
// takes subscriptions at most ten at a time. Each argument names its product
// line, channel and instrument.
var bitgetPing = "ping"

func (b Bitget) instType() string {
	if b.perp() {
		return "USDT-FUTURES"
	}
	return "SPOT"
}

func bitgetTopics(instType string, args []any) []any {
	var out []any
	for c := range slices.Chunk(args, 10) {
		out = append(out, map[string]any{"op": "subscribe", "args": c})
	}
	return out
}

// bitgetMessage is a public stream's frame: a channel's data in "data", or
// an answer to a subscription or a ping in "event".
type bitgetMessage struct {
	Event  string          `json:"event"`
	Action string          `json:"action"`
	Code   json.RawMessage `json:"code"`
	Msg    string          `json:"msg"`
	Arg    struct {
		Channel string `json:"channel"`
		InstID  string `json:"instId"`
	} `json:"arg"`
	Data json.RawMessage `json:"data"`
}

func parseBitgetMessage(data []byte) (bitgetMessage, error) {
	var m bitgetMessage
	// The answer to a text ping is a text pong, not JSON, and carries no data.
	if strings.EqualFold(strings.TrimSpace(string(data)), "pong") {
		return m, nil
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, err
	}
	// Bitget's ack answers use a numeric 0, its push errors a string code.
	code := strings.Trim(string(m.Code), `"`)
	if code != "" && code != "0" && code != "00000" {
		return m, fmt.Errorf("bitget stream: %s %s", code, m.Msg)
	}
	return m, nil
}

// candleChannel is Bitget's channel name for a bar size. The stream spells
// the size the futures' way even for spot, e.g. candle1H, candle1min.
func candleChannel(interval string) string {
	g := bitgetGranularity(interval, true) // 1m, 1H, 4H, 1D, 1W, 1M …
	return "candle" + g
}

// Stream follows the current bar as Binance.Stream does, its updates about
// once a second. A frame may hold several rows; each is a bar update.
func (b Bitget) Stream(ctx context.Context, symbol, interval string, fn func(bar Bar, closed bool, at int64)) error {
	if g, ok, err := groupingOf(interval, bitgetLengths(b.perp()), time.UTC); err != nil || ok {
		if err != nil {
			return err
		}
		return g.stream(ctx, b, symbol, fn)
	}
	ch := candleChannel(interval)
	code := b.code(symbol)
	args := []any{map[string]string{"instType": b.instType(), "channel": ch, "instId": code}}
	err := subscribe(ctx, b.HTTP, bitgetWS, bitgetTopics(b.instType(), args), bitgetPing, func(data []byte) error {
		m, err := parseBitgetMessage(data)
		if err != nil || m.Action == "" || m.Arg.Channel != ch || m.Arg.InstID != code {
			return err
		}
		bars, times, err := parseBitgetCandles(m.Data)
		if err != nil {
			return err
		}
		for i, bar := range bars {
			fn(bar, false, times[i])
		}
		return nil
	})
	return fmt.Errorf("bitget stream: %w", err)
}

// parseBitgetCandles reads every row of a push, oldest first, and returns
// their bars and open times. A multi-row frame must not break the stream.
func parseBitgetCandles(data []byte) ([]Bar, []int64, error) {
	var rows [][]string
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, nil, err
	}
	bars := make([]Bar, 0, len(rows))
	times := make([]int64, 0, len(rows))
	for _, row := range rows {
		if len(row) < 6 {
			return nil, nil, fmt.Errorf("candle row has %d fields", len(row))
		}
		t, err := strconv.ParseInt(row[0], 10, 64)
		if err != nil {
			return nil, nil, err
		}
		bar, err := ohlcv(t, [5]string(row[1:6]))
		if err != nil {
			return nil, nil, err
		}
		bars, times = append(bars, bar), append(times, t)
	}
	return bars, times, nil
}

// Watch follows the markets' last 24 hours as Binance.Watch does.
func (b Bitget) Watch(ctx context.Context, symbols []string, fn func(Ticker)) error {
	args := make([]any, 0, len(symbols))
	codes := map[string]bool{}
	for _, s := range symbols {
		code := b.code(s)
		codes[code] = true
		args = append(args, map[string]string{"instType": b.instType(), "channel": "ticker", "instId": code})
	}
	err := subscribe(ctx, b.HTTP, bitgetWS, bitgetTopics(b.instType(), args), bitgetPing, func(data []byte) error {
		m, err := parseBitgetMessage(data)
		if err != nil || m.Action == "" || m.Arg.Channel != "ticker" || !codes[m.Arg.InstID] {
			return err
		}
		t, err := b.parseBitgetTickerEvent(m.Data, m.Arg.InstID)
		if err == nil {
			fn(t)
		}
		return err
	})
	return fmt.Errorf("bitget watch: %w", err)
}

// parseBitgetTickerEvent reads one ticker from a push; the ticker's own
// symbol may be absent, so the subscribed instId names it. The symbol is
// mapped with b.id so a perpetual keeps its ".P": otherwise the quote would
// land under BITGET:BTCUSDT while the watchlist and tabs look up
// BITGET:BTCUSDT.P, leaving their prices blank and frozen.
func (b Bitget) parseBitgetTickerEvent(data []byte, code string) (Ticker, error) {
	var rows []bitgetTicker
	if err := json.Unmarshal(data, &rows); err != nil {
		return Ticker{}, err
	}
	if len(rows) != 1 {
		return Ticker{}, fmt.Errorf("ticker event has %d rows", len(rows))
	}
	x := rows[0]
	symbol := x.Symbol
	if symbol == "" {
		symbol = code
	}
	return ticker(b.id(symbol), x.dayOpen(), x.Last, x.QuoteVolume)
}

var (
	_ Crypto = Bitget{}
	_ Funder = Bitget{}
)
