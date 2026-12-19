package market

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Eastmoney's quotes, as its site has them: push2his the bars, push2 the
// prices, both from China without a proxy. A shares come 3 seconds late, Hong
// Kong's at once. It keeps a month and a half of minutes (a day of 1-minute
// bars) and the days and weeks since a market listed. Neither streams the
// way Binance does: Dela.ai asks again every few seconds, as its site does.
const (
	eastHisBase  = "https://push2his.eastmoney.com"
	eastPushBase = "https://push2.eastmoney.com"
)

var _ Feed = Eastmoney{}

func (e Eastmoney) his() string  { return cmp.Or(e.His, eastHisBase) }
func (e Eastmoney) push() string { return cmp.Or(e.Push, eastPushBase) }

func (e Eastmoney) every() time.Duration {
	if e.Every > 0 {
		return e.Every
	}
	return 5 * time.Second
}

// pace is how often Stream and Watch ask again: every few seconds while a
// market among ins trades, every minute otherwise (nights, weekends, the
// lunch break), when the bars and prices stand still.
func (e Eastmoney) pace(ins []Instrument, now time.Time) time.Duration {
	for _, in := range ins {
		if in.trading(now) {
			return e.every()
		}
	}
	return 12 * e.every()
}

// trading is whether in's market trades at t, or is about to or has just:
// a weekday, from 5 minutes before a part of the day opens to 15 after it
// closes (the auctions, and the last bars settling). Holidays are not known.
func (in Instrument) trading(t time.Time) bool {
	n := t.In(in.Loc)
	if n.Weekday() == time.Saturday || n.Weekday() == time.Sunday {
		return false
	}
	tod := n.Sub(time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, in.Loc))
	for _, s := range in.sessions() {
		if tod >= s.open-5*time.Minute && tod < s.close+15*time.Minute {
			return true
		}
	}
	return false
}

// Eastmoney shuts out an address that asks too much: its quote servers hang
// up on it, for an hour or more, and asking meanwhile may keep it shut. So
// after a request fails Dela.ai stops asking for a while, a minute at first,
// doubling to a quarter of an hour, and asks again once that is over; one
// that comes through ends the rest. Each server rests apart: push2 (the
// prices) hangs up far more often than push2his (the bars), and one does not
// shut the other (measured 2026-12-02: push2's stock/get 0 of 8 requests
// answered while push2his answered 3 of 8, interleaved). The search, on
// another server, is apart too. Requests go out eastGap apart at least, so
// that eight charts of A shares opening at once, or following their bars, do
// not ask all together. While Eastmoney does not answer, Tencent does
// (tencent.go). eastNow is the clock pace goes by.
var eastNow = time.Now

var (
	eastRest    = time.Minute
	eastRestMax = 15 * time.Minute
	eastGap     = 200 * time.Millisecond
	eastGates   sync.Map // by the server's base URL: *eastGate
)

// ErrEastmoneyResting is what a request gets while Dela.ai rests from
// asking Eastmoney.
var ErrEastmoneyResting = errors.New("东方财富暂时拒绝了这台电脑的请求（问得太频繁会被封一阵），Dela.ai 先歇几分钟再问")

type eastGate struct {
	mu    sync.Mutex
	until time.Time
	wait  time.Duration
	next  time.Time // when the next request may go
}

// fetch gets base+path unless Dela.ai rests from Eastmoney, eastGap after
// the request before at least, and rests after a request that fails (not
// one ctx ended).
func (e Eastmoney) fetch(ctx context.Context, base, path string) ([]byte, error) {
	v, _ := eastGates.LoadOrStore(base, &eastGate{})
	g := v.(*eastGate)
	g.mu.Lock()
	now := time.Now()
	resting := now.Before(g.until)
	at := now
	if g.next.After(now) {
		at = g.next
	}
	if !resting {
		g.next = at.Add(eastGap)
	}
	g.mu.Unlock()
	if resting {
		return nil, ErrEastmoneyResting
	}
	if d := at.Sub(now); d > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(d):
		}
	}
	body, err := get(ctx, e.HTTP, base+path)
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case err == nil:
		g.wait = 0
	case ctx.Err() == nil:
		g.wait = min(max(g.wait*2, eastRest), eastRestMax)
		g.until = time.Now().Add(g.wait)
	}
	return body, err
}

// An eastPlan is how Dela.ai's bars of an interval are made of Eastmoney's
// of klt (minutes; 101 days, 102 weeks, 103 months): as they are, or n steps
// of them to one from each part of the day's open (Instrument.starts).
type eastPlan struct {
	klt  int
	step time.Duration
	n    int
}

func (p eastPlan) grouped() bool { return p.n > 0 }

var eastPlans = map[string]eastPlan{
	"1m":  {klt: 1},
	"3m":  {klt: 1, step: time.Minute, n: 3},
	"5m":  {klt: 5},
	"15m": {klt: 15},
	"30m": {klt: 30},
	"1h":  {klt: 5, step: time.Hour, n: 1},
	"2h":  {klt: 5, step: time.Hour, n: 2},
	"4h":  {klt: 5, step: time.Hour, n: 4},
	"12h": {klt: 5, step: time.Hour, n: 12},
	"1d":  {klt: 101},
	"1w":  {klt: 102},
	"1M":  {klt: 103},
}

// eastPlanOf is interval's eastPlan: eastPlans', or for minutes or hours
// of the user's own, of 5 minutes where they divide it, else of minutes,
// from each part of the day's open.
func eastPlanOf(interval string) (eastPlan, bool) {
	if p, ok := eastPlans[interval]; ok {
		return p, true
	}
	iv, ok := ParseInterval(interval)
	if !ok || !iv.Intraday() {
		return eastPlan{}, false
	}
	klt := 1
	if iv.Ms()%300_000 == 0 {
		klt = 5
	}
	return eastPlan{klt: klt, step: time.Duration(iv.Ms()) * time.Millisecond, n: 1}, true
}

// eastMinutes is how many minute bars of a klt are asked for at once: all
// there are, a day of 1 minute (240 in Shanghai, 330 in Hong Kong), a
// month and a half of 5, 15 and 30 (about 1,600, 550 and 280 in Hong
// Kong). Asking for more than there could be looks like scraping to
// Eastmoney, which shuts out who does.
var eastMinutes = map[int]int{1: 400, 5: 2500, 15: 900, 30: 500}

func (e Eastmoney) market(symbol string) (Instrument, error) {
	in, ok := InstrumentOf(symbol)
	if !ok || !IsEastmoney(symbol) {
		return Instrument{}, fmt.Errorf("eastmoney: no market %q", symbol)
	}
	return in, nil
}

// Klines returns up to limit bars opening at or before end (Unix ms, 0 for
// now), oldest first; fewer than limit means the history begins there.
func (e Eastmoney) Klines(ctx context.Context, symbol, interval string, end int64, limit int) ([]Bar, error) {
	in, err := e.market(symbol)
	if err != nil {
		return nil, err
	}
	if g, ok := calendarGrouping(interval, in.Loc); ok {
		return g.klines(ctx, e, symbol, end, limit, 5000)
	}
	p, ok := eastPlanOf(interval)
	if !ok {
		return nil, fmt.Errorf("eastmoney: no %s bars", interval)
	}
	upTo := func(bars []Bar, end int64) []Bar {
		if end > 0 {
			bars = slices.DeleteFunc(bars, func(b Bar) bool { return b.T > end })
		}
		return bars
	}
	bars, err := e.eastKlines(ctx, in, p, end, limit)
	bars = upTo(bars, end)
	// Eastmoney has an A share's newest minutes only (eastMinutes): the ones
	// before its first, or all while it does not answer, are Tencent's,
	// which keeps more.
	if tc, _ := e.tencent(); tc != "" && (err != nil || len(bars) < limit && p.klt < 101 && in.Loc == shanghai) {
		before := end
		if len(bars) > 0 {
			before = bars[0].T - 1
		}
		older, terr := e.tencentKlines(ctx, in, interval, before, limit-len(bars))
		switch {
		case terr == nil:
			bars, err = append(upTo(older, before), bars...), nil
		case err != nil:
			err = fmt.Errorf("%w; tencent: %v", err, terr)
		}
	}
	if err != nil {
		return nil, err
	}
	return bars[max(len(bars)-limit, 0):], nil
}

// eastKlines are Klines' bars from Eastmoney, grouped as p says, the ones
// after end not yet left out.
func (e Eastmoney) eastKlines(ctx context.Context, in Instrument, p eastPlan, end int64, limit int) ([]Bar, error) {
	var bars []Bar
	var err error
	if p.klt < 101 {
		bars, err = e.klines(ctx, in, p.klt, "20500101", eastMinutes[p.klt])
		if p.grouped() && len(bars) == eastMinutes[p.klt] {
			bars = in.wholeDays(bars)
		}
	} else {
		// A page of days, weeks or months dated up to end's day, the one
		// opening after end (that day's own) left out below.
		day := "20500101"
		if end > 0 {
			day = time.UnixMilli(end).In(in.Loc).Format("20060102")
		}
		bars, err = e.klines(ctx, in, p.klt, day, limit+1)
	}
	if err != nil {
		return nil, err
	}
	if p.grouped() {
		bars = in.group(bars, in.starts(p.step, p.n))
	}
	return bars, nil
}

// klines asks for lmt of in's bars of klt dated up to day (YYYYMMDD),
// adjusted for dividends and splits from the newest back (前复权), as Chinese
// apps show them, unless Raw.
func (e Eastmoney) klines(ctx context.Context, in Instrument, klt int, day string, lmt int) ([]Bar, error) {
	fqt := "1"
	if e.Raw {
		fqt = "0"
	}
	q := url.Values{
		"secid": {in.Ticker}, "fields1": {"f1,f2,f3"}, "fields2": {"f51,f52,f53,f54,f55,f56"},
		"klt": {strconv.Itoa(klt)}, "fqt": {fqt}, "end": {day}, "lmt": {strconv.Itoa(lmt)},
	}
	body, err := e.fetch(ctx, e.his(), "/api/qt/stock/kline/get?"+q.Encode())
	if err != nil {
		return nil, fmt.Errorf("eastmoney %s: %w", in.Code, err)
	}
	var r struct {
		Data *struct {
			Klines []string `json:"klines"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("eastmoney %s: %w", in.Code, err)
	}
	if r.Data == nil {
		return nil, fmt.Errorf("eastmoney: no market %s (%s)", in.Code, in.Ticker)
	}
	bars, err := in.eastBars(r.Data.Klines, klt)
	if err != nil {
		return nil, fmt.Errorf("eastmoney %s: %w", in.Code, err)
	}
	return bars, nil
}

// eastBars reads Eastmoney's bars, "2026-10-29 09:35,open,close,high,low,
// volume": a minute bar stamped in Beijing time at its end, a day by its
// date, a week or a month by its last trading day's. Dela.ai's open at their
// beginnings: 9:30, a day at its market's opening, a week at its Monday's, a
// month at its 1st's. Shanghai's and Shenzhen's volumes come in lots of 100
// shares.
func (in Instrument) eastBars(lines []string, klt int) ([]Bar, error) {
	lot := 1.0
	if in.Loc == shanghai {
		lot = 100
	}
	out := make([]Bar, 0, len(lines))
	for _, l := range lines {
		f := strings.Split(l, ",")
		if len(f) < 6 {
			return nil, fmt.Errorf("bar %q", l)
		}
		var v [5]float64
		for i := range v {
			x, err := strconv.ParseFloat(f[i+1], 64)
			if err != nil {
				return nil, fmt.Errorf("bar %q", l)
			}
			v[i] = x
		}
		var t time.Time
		if klt >= 101 {
			d, err := time.ParseInLocation("2006-01-02", f[0], in.Loc)
			if err != nil {
				return nil, fmt.Errorf("bar %q", l)
			}
			d = periodStart(d, klt)
			t = d.Add(in.Opens)
		} else {
			e, err := time.ParseInLocation("2006-01-02 15:04", f[0], shanghai)
			if err != nil {
				return nil, fmt.Errorf("bar %q", l)
			}
			t = e.Add(-time.Duration(klt) * time.Minute)
		}
		out = append(out, Bar{T: t.UnixMilli(), O: v[0], C: v[1], H: v[2], L: v[3], V: v[4] * lot})
	}
	return out, nil
}

// periodStart is the day a bar of klt dated d opens: a week's (102) on its
// Monday, a month's (103) on its 1st, a day's on d.
func periodStart(d time.Time, klt int) time.Time {
	switch klt {
	case 102:
		return d.AddDate(0, 0, -(int(d.Weekday())+6)%7)
	case 103:
		return time.Date(d.Year(), d.Month(), 1, 0, 0, 0, 0, d.Location())
	}
	return d
}

// group merges bars into longer ones beginning at starts (Instrument.starts)
// as TradingView makes them: 5 minutes into hours or 4 hours, from each part
// of the day's open, the last of a part shorter (Hong Kong's 11:30 to noon).
// A group whose first bars are not among bars is left out.
func (in Instrument) group(bars []Bar, starts []time.Duration) []Bar {
	if len(starts) == 0 {
		return nil
	}
	var out []Bar
	partial := int64(-1)
	for i, b := range bars {
		key := in.bucket(b.T, starts)
		if i == 0 && key < b.T {
			partial = key
		}
		if key == partial {
			continue
		}
		if k := len(out) - 1; k >= 0 && out[k].T == key {
			o := &out[k]
			o.H, o.L, o.C, o.V = max(o.H, b.H), min(o.L, b.L), b.C, o.V+b.V
			continue
		}
		b.T = key
		out = append(out, b)
	}
	return out
}

// bucket is when the bar of starts holding t began.
func (in Instrument) bucket(t int64, starts []time.Duration) int64 {
	n := time.UnixMilli(t).In(in.Loc)
	day := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, in.Loc)
	s := starts[0]
	for _, x := range starts {
		if day.Add(x).UnixMilli() <= t {
			s = x
		}
	}
	return day.Add(s).UnixMilli()
}

// Stream calls fn with the newest two bars every few seconds, until ctx ends
// or a request fails, Eastmoney's and Tencent's both.
func (e Eastmoney) Stream(ctx context.Context, symbol, interval string, fn func(bar Bar, closed bool, at int64)) error {
	in, err := e.market(symbol)
	if err != nil {
		return err
	}
	if g, ok := calendarGrouping(interval, in.Loc); ok {
		return g.stream(ctx, e, symbol, fn)
	}
	p, ok := eastPlanOf(interval)
	if !ok {
		return fmt.Errorf("eastmoney: no %s bars", interval)
	}
	lmt := 2
	if p.grouped() {
		lmt = 200 // two days of 5 minutes and more: the newest whole groups
	}
	var delay pollDelay
	for {
		now := time.Now()
		bars, err := orTencent(e, func() ([]Bar, error) {
			bars, err := e.klines(ctx, in, p.klt, "20500101", lmt)
			if err == nil && p.grouped() {
				bars = in.group(bars, in.starts(p.step, p.n))
			}
			return bars, err
		}, func() ([]Bar, error) { return e.tencentKlines(ctx, in, interval, 0, 2) })
		if err != nil {
			return fmt.Errorf("eastmoney stream: %w", err)
		}
		for _, b := range bars[max(len(bars)-2, 0):] {
			fn(b, false, now.UnixMilli())
		}
		if err := delay.wait(ctx, e.pace([]Instrument{in}, eastNow())); err != nil {
			return err
		}
	}
}

// Quotes is each market's price and its last session's close.
func (e Eastmoney) Quotes(ctx context.Context, ids []string) ([]Ticker, error) {
	return orTencent(e,
		func() ([]Ticker, error) { return e.eastQuotes(ctx, ids) },
		func() ([]Ticker, error) { return e.tencentQuotes(ctx, ids) })
}

// eastQuotes are Quotes from Eastmoney, fifty to a request.
func (e Eastmoney) eastQuotes(ctx context.Context, ids []string) ([]Ticker, error) {
	bySecid := map[string]string{}
	var secids []string
	for _, id := range ids {
		if in, ok := InstrumentOf(id); ok && IsEastmoney(id) {
			bySecid[in.Ticker] = id
			secids = append(secids, in.Ticker)
		}
	}
	var out []Ticker
	for i := 0; i < len(secids); i += 50 {
		q := url.Values{"fltt": {"2"}, "secids": {strings.Join(secids[i:min(i+50, len(secids))], ",")}, "fields": {"f2,f12,f13,f18"}}
		body, err := e.fetch(ctx, e.push(), "/api/qt/ulist.np/get?"+q.Encode())
		if err != nil {
			return nil, fmt.Errorf("eastmoney quotes: %w", err)
		}
		var r struct {
			Data *struct {
				Diff []struct {
					Last   json.RawMessage `json:"f2"`
					Code   string          `json:"f12"`
					Market int             `json:"f13"`
					Before json.RawMessage `json:"f18"`
				} `json:"diff"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &r); err != nil {
			return nil, fmt.Errorf("eastmoney quotes: %w", err)
		}
		if r.Data == nil {
			continue
		}
		for _, d := range r.Data.Diff {
			id, ok := bySecid[strconv.Itoa(d.Market)+"."+d.Code]
			last := number(d.Last)
			if !ok || last <= 0 { // "-": suspended, or not yet traded
				continue
			}
			t := Ticker{Symbol: id, Last: last, Open: last}
			if b := number(d.Before); b > 0 {
				t.Open = b
			}
			out = append(out, t)
		}
	}
	return out, nil
}

// number is a price Eastmoney gives, or 0 for its "-".
func number(raw json.RawMessage) float64 {
	v, err := strconv.ParseFloat(strings.Trim(string(raw), `"`), 64)
	if err != nil || math.IsNaN(v) {
		return 0
	}
	return v
}

// Watch calls fn with each market's quote every few seconds, until ctx ends
// or a request fails.
func (e Eastmoney) Watch(ctx context.Context, symbols []string, fn func(Ticker)) error {
	var ins []Instrument
	for _, s := range symbols {
		if in, ok := InstrumentOf(s); ok && IsEastmoney(s) {
			ins = append(ins, in)
		}
	}
	var delay pollDelay
	for {
		got, err := e.Quotes(ctx, symbols)
		if err != nil {
			return err
		}
		for _, t := range got {
			fn(t)
		}
		if err := delay.wait(ctx, e.pace(ins, eastNow())); err != nil {
			return err
		}
	}
}

// Symbols looks markets up: their Chinese names and how many decimals their
// prices take.
func (e Eastmoney) Symbols(ctx context.Context, names ...string) ([]Symbol, error) {
	var out []Symbol
	for _, n := range names {
		in, err := e.market(n)
		if err != nil {
			return nil, err
		}
		s, err := orTencent(e,
			func() (Symbol, error) { return e.eastSymbol(ctx, in) },
			func() (Symbol, error) { return e.tencentSymbol(ctx, in) })
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

func (e Eastmoney) eastSymbol(ctx context.Context, in Instrument) (Symbol, error) {
	q := url.Values{"secid": {in.Ticker}, "fltt": {"2"}, "fields": {"f57,f58,f59"}}
	body, err := e.fetch(ctx, e.push(), "/api/qt/stock/get?"+q.Encode())
	if err != nil {
		return Symbol{}, fmt.Errorf("eastmoney %s: %w", in.Code, err)
	}
	var r struct {
		Data *struct {
			Name     string `json:"f58"`
			Decimals int    `json:"f59"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return Symbol{}, fmt.Errorf("eastmoney %s: %w", in.Code, err)
	}
	if r.Data == nil || r.Data.Name == "" {
		return Symbol{}, fmt.Errorf("eastmoney: no market %s (%s)", in.Code, in.Ticker)
	}
	return Symbol{Name: in.ID, Base: in.Code, Tick: math.Pow(10, -float64(r.Data.Decimals)), Desc: cmp.Or(in.Name, r.Data.Name)}, nil
}
