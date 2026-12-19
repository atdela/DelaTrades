package market

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Tencent's quotes (腾讯财经, gtimg.cn), where Dela.ai turns while Eastmoney
// does not answer: the same A shares, Hong Kong's and their indices, as they
// trade, from China with or without a proxy. Its bars are adjusted from the
// newest back (前复权) as Eastmoney's, and its A shares' volumes come in the
// same lots of 100 (measured 2026-12-02: 600795's day and 5-minute volumes,
// and 上证指数's day, equal Eastmoney's). It gives 800 of an A share's minute
// bars a request (more asked gets 320), back from a time given, and keeps
// more of them than Eastmoney: about four weeks of 1 minute, six months of 5,
// a year of 30 and of 60 (measured 2026-12-09 on 600795); 640 days a request.
// Of Hong Kong's, no bars shorter than a day but its price each minute of the
// last five days, which Dela.ai makes its bars of. Its Hong Kong indices'
// volumes are no number of shares (恒生指数's day: Tencent 152,710,499,872,
// Eastmoney 8,970,237,440), so their bars from it carry none.
const (
	tencentWeb    = "https://web.ifzq.gtimg.cn"
	tencentBars   = "https://ifzq.gtimg.cn"
	tencentPrices = "https://qt.gtimg.cn"
)

// tencent is where Tencent's bars and prices are; "" when Dela.ai has no
// Tencent to ask, a test's Eastmoney's.
func (e Eastmoney) tencent() (bars, prices string) {
	switch {
	case e.Tencent != "":
		return e.Tencent, e.Tencent
	case e.His == "" && e.Push == "":
		return tencentWeb, tencentPrices
	}
	return "", ""
}

// orTencent is Eastmoney's answer, or Tencent's when Eastmoney has none.
func orTencent[T any](e Eastmoney, east, tencent func() (T, error)) (T, error) {
	got, err := east()
	if b, _ := e.tencent(); err == nil || b == "" {
		return got, err
	}
	got, terr := tencent()
	if terr != nil {
		return got, fmt.Errorf("%w; tencent: %v", err, terr)
	}
	return got, nil
}

// tencentCode is Tencent's name for in: sh600795, sz399001, hk00700, hkHSI.
func tencentCode(in Instrument) string {
	ex, _, _ := strings.Cut(in.ID, ":")
	return map[string]string{"SSE": "sh", "SZSE": "sz", "HKEX": "hk"}[ex] + in.Code
}

// tencentLot turns in's volumes from Tencent into shares: A shares' lots of
// 100; none for Hong Kong's indices.
func (in Instrument) tencentLot() float64 {
	switch {
	case in.Loc == shanghai:
		return 100
	case in.Index:
		return 0
	}
	return 1
}

// tencentKlines are Klines' bars from Tencent, the ones after end not yet
// left out.
func (e Eastmoney) tencentKlines(ctx context.Context, in Instrument, interval string, end int64, limit int) ([]Bar, error) {
	p, ok := tencentPlanOf(interval)
	if !ok {
		return nil, fmt.Errorf("tencent: no %s bars", interval)
	}
	if p.days != "" {
		return e.tencentDays(ctx, in, p.days, end, limit)
	}
	if in.Loc == hongKong { // its minutes, grouped into the rest
		bars, err := e.tencentPoints(ctx, in)
		if err != nil || interval == "1m" {
			return bars, err
		}
		step, n := p.hkStep, max(p.n, 1)
		return in.group(bars, in.starts(step, n)), nil
	}
	unit := tencentUnit(p.unit)
	per := 1
	if p.n > 0 {
		per = max(int(p.step)*p.n/int(unit), 1)
	}
	bars, more, err := e.tencentMinutes(ctx, in, p.unit, end, limit*per)
	if err != nil || p.n == 0 {
		return bars, err
	}
	if more {
		bars = in.wholeDays(bars)
	}
	return in.group(bars, in.starts(p.step, p.n)), nil
}

func tencentUnit(unit string) time.Duration {
	m, _ := strconv.Atoi(unit[1:])
	return time.Duration(m) * time.Minute
}

// tencentPages is how many of Tencent's pages a request of bars takes at
// most: 1,000 bars of 3 minutes are 3,000 of 1.
const tencentPages = 8

// A tencentPlan is how Dela.ai's bars of an interval are made of Tencent's:
// its days, weeks or months (days), or an A share's minutes of unit,
// grouped by n steps when n says; Hong Kong's from its minutes by n of
// hkStep (1 for none given).
type tencentPlan struct {
	days, unit   string
	step, hkStep time.Duration
	n            int
}

var tencentPlans = map[string]tencentPlan{
	"1m":  {unit: "m1", hkStep: time.Minute},
	"3m":  {unit: "m1", step: time.Minute, hkStep: time.Minute, n: 3},
	"5m":  {unit: "m5", hkStep: 5 * time.Minute},
	"15m": {unit: "m15", hkStep: 15 * time.Minute},
	"30m": {unit: "m30", hkStep: 30 * time.Minute},
	"1h":  {unit: "m60", hkStep: time.Hour},
	"2h":  {unit: "m60", step: time.Hour, hkStep: time.Hour, n: 2},
	"4h":  {unit: "m60", step: time.Hour, hkStep: time.Hour, n: 4},
	"12h": {unit: "m60", step: time.Hour, hkStep: time.Hour, n: 12},
	"1d":  {days: "day"},
	"1w":  {days: "week"},
	"1M":  {days: "month"},
}

// tencentPlanOf is interval's tencentPlan: tencentPlans', or for minutes or
// hours of the user's own, of 5 minutes where they divide it, else of
// minutes, from each part of the day's open.
func tencentPlanOf(interval string) (tencentPlan, bool) {
	if p, ok := tencentPlans[interval]; ok {
		return p, true
	}
	iv, ok := ParseInterval(interval)
	if !ok || !iv.Intraday() {
		return tencentPlan{}, false
	}
	unit := "m1"
	if iv.Ms()%300_000 == 0 {
		unit = "m5"
	}
	step := time.Duration(iv.Ms()) * time.Millisecond
	return tencentPlan{unit: unit, step: step, hkStep: step, n: 1}, true
}

// tencentGet asks Tencent's bars for path, and returns what it has of code.
func (e Eastmoney) tencentGet(ctx context.Context, path, code string) (map[string]json.RawMessage, error) {
	base, _ := e.tencent()
	// ifzq.gtimg.cn trips Tencent's 501 WAF on fqkline/get, while
	// web.ifzq.gtimg.cn 301-redirects mkline to an unreachable host; each
	// path goes to the host Tencent serves it from.
	if e.Tencent == "" && strings.HasPrefix(path, "/appstock/app/kline/mkline") {
		base = tencentBars
	}
	body, err := get(ctx, e.HTTP, base+path)
	if err != nil {
		return nil, fmt.Errorf("tencent %s: %w", code, err)
	}
	var r struct {
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("tencent %s: %w", code, err)
	}
	// An unknown code gets "data":[] and a msg.
	var data map[string]map[string]json.RawMessage
	if json.Unmarshal(r.Data, &data) != nil || data[code] == nil {
		return nil, fmt.Errorf("tencent: no market %s (%s)", code, r.Msg)
	}
	return data[code], nil
}

// tencentDays are limit+1 of in's bars of unit (day, week, month) dated up
// to end's day (all to now for 0), as Eastmoney's klines: a day at its
// market's opening, a week or a month (dated by its last trading day) at its
// Monday's or its 1st's. Tencent gives 640 a request at most, so a page of
// 1,000 takes two.
func (e Eastmoney) tencentDays(ctx context.Context, in Instrument, unit string, end int64, limit int) ([]Bar, error) {
	path := "/appstock/app/fqkline/get"
	klt := map[string]int{"day": 101, "week": 102, "month": 103}[unit]
	if in.Loc == hongKong {
		path = "/appstock/app/hkfqkline/get"
	}
	code := tencentCode(in)
	day := ""
	if end > 0 {
		day = time.UnixMilli(end).In(in.Loc).Format("2006-01-02")
	}
	fq := "qfq"
	if e.Raw {
		fq = ""
	}
	var out []Bar
	for len(out) <= limit {
		n := min(limit+1-len(out), 640)
		f, err := e.tencentGet(ctx, fmt.Sprintf("%s?param=%s,%s,,%s,%d,%s", path, code, unit, day, n, fq), code)
		if err != nil {
			return nil, err
		}
		raw := f[fq+unit] // a stock's adjusted; an index's never are
		if raw == nil {
			raw = f[unit]
		}
		rows, err := tencentRows(raw)
		if err != nil {
			return nil, fmt.Errorf("tencent %s: %w", code, err)
		}
		page := make([]Bar, 0, len(rows))
		for _, r := range rows {
			d, err := time.ParseInLocation("2006-01-02", r.at, in.Loc)
			if err != nil {
				return nil, fmt.Errorf("tencent %s: bar %q", code, r.at)
			}
			page = append(page, r.bar(periodStart(d, klt).Add(in.Opens), in.tencentLot()))
		}
		out = append(page, out...)
		if len(rows) < n {
			break
		}
		first, _ := time.Parse("2006-01-02", rows[0].at)
		day = first.AddDate(0, 0, -1).Format("2006-01-02")
	}
	return out, nil
}

// tencentMinutes are at least rows of an A share's bars of unit (m1, m5,
// m15, m30, m60) opening at or before end (0 for now), pages of 800 back,
// or all Tencent keeps, and whether it may keep more. Tencent stamps them at
// their ends in Beijing time as Eastmoney: 202612021450 is the 5 minutes
// from 14:45; the opening auction's 1-minute bar, 0930, is the first
// minute's. A page has the bars stamped before the time asked.
func (e Eastmoney) tencentMinutes(ctx context.Context, in Instrument, unit string, end int64, rows int) ([]Bar, bool, error) {
	const page = 800
	code, step := tencentCode(in), tencentUnit(unit)
	before := ""
	if end > 0 { // the bar opening at end is stamped a step later
		before = time.UnixMilli(end).Add(step + time.Minute).In(shanghai).Format("200601021504")
	}
	var rs []tencentRow
	more := true
	for n := 0; more && len(rs) < rows && n < tencentPages; n++ {
		f, err := e.tencentGet(ctx, fmt.Sprintf("/appstock/app/kline/mkline?param=%s,%s,%s,%d", code, unit, before, page), code)
		if err != nil {
			if len(rs) > 0 { // the older pages another time
				break
			}
			return nil, false, err
		}
		got, err := tencentRows(f[unit])
		if err != nil {
			return nil, false, fmt.Errorf("tencent %s: %w", code, err)
		}
		rs = append(got, rs...)
		if more = len(got) == page; more {
			before = got[0].at
		}
	}
	out := make([]Bar, 0, len(rs))
	for _, r := range rs {
		t, err := time.ParseInLocation("200601021504", r.at, shanghai)
		if err != nil {
			return nil, false, fmt.Errorf("tencent %s: bar %q", code, r.at)
		}
		out = merged(out, r.bar(in.opening(t, step), in.tencentLot()))
	}
	return out, more, nil
}

// wholeDays is bars but the first day's, which a page may have begun inside
// of: grouped, its first group would be short.
func (in Instrument) wholeDays(bars []Bar) []Bar {
	day := func(b Bar) string { return time.UnixMilli(b.T).In(in.Loc).Format(time.DateOnly) }
	for i, b := range bars {
		if day(b) != day(bars[0]) {
			return bars[i:]
		}
	}
	return bars
}

// opening is when Tencent's bar of step ending at end opens: step before,
// but for an auction's, which ends as a part of the day opens (9:30, Hong
// Kong's 13:00 too) and is the first minute's.
func (in Instrument) opening(end time.Time, step time.Duration) time.Time {
	n := end.In(in.Loc)
	tod := n.Sub(time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, in.Loc))
	if slices.ContainsFunc(in.sessions(), func(s session) bool { return s.open == tod }) {
		return end
	}
	return end.Add(-step)
}

// merged is bars with b after them, or in the last when it opens with it.
func merged(bars []Bar, b Bar) []Bar {
	if k := len(bars) - 1; k >= 0 && bars[k].T == b.T {
		x := &bars[k]
		x.H, x.L, x.C, x.V = max(x.H, b.H), min(x.L, b.L), b.C, x.V+b.V
		return bars
	}
	return append(bars, b)
}

// tencentPoints are a Hong Kong market's 1-minute bars of the last five
// days, made of Tencent's price each minute: "0931 349.600 1041811 …", the
// minute's end, its last price, and the day's volume so far. A minute opens
// at the price of the one before; the auctions' prices, at 9:30 and 13:00,
// open the minute after.
func (e Eastmoney) tencentPoints(ctx context.Context, in Instrument) ([]Bar, error) {
	code := tencentCode(in)
	f, err := e.tencentGet(ctx, "/appstock/app/day/query?code="+code, code)
	if err != nil {
		return nil, err
	}
	var days []struct {
		Date string   `json:"date"`
		Data []string `json:"data"`
	}
	if err := json.Unmarshal(f["data"], &days); err != nil {
		return nil, fmt.Errorf("tencent %s: %w", code, err)
	}
	var out []Bar
	for _, d := range slices.Backward(days) { // newest first
		day, err := time.ParseInLocation("20060102", d.Date, in.Loc)
		if err != nil {
			return nil, fmt.Errorf("tencent %s: day %q", code, d.Date)
		}
		var last, total float64
		for i, p := range d.Data {
			f := strings.Fields(p)
			if len(f) < 3 || len(f[0]) != 4 {
				return nil, fmt.Errorf("tencent %s: minute %q", code, p)
			}
			h, err1 := strconv.Atoi(f[0][:2])
			m, err2 := strconv.Atoi(f[0][2:])
			price, err3 := strconv.ParseFloat(f[1], 64)
			sum, err4 := strconv.ParseFloat(f[2], 64)
			if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
				return nil, fmt.Errorf("tencent %s: minute %q", code, p)
			}
			o := last
			if i == 0 {
				o = price
			}
			t := in.opening(day.Add(hm(h, m)), time.Minute)
			out = merged(out, Bar{T: t.UnixMilli(), O: o, H: max(o, price), L: min(o, price), C: price, V: (sum - total) * in.tencentLot()})
			last, total = price, sum
		}
	}
	return out, nil
}

// tencentRow is one of Tencent's bars: when, open, close, high, low and
// volume, and more Dela.ai does not read.
type tencentRow struct {
	at string
	v  [5]float64
}

func tencentRows(raw json.RawMessage) ([]tencentRow, error) {
	var rows [][]json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("no bars: %w", err)
	}
	out := make([]tencentRow, 0, len(rows))
	for _, r := range rows {
		var row tencentRow
		if len(r) < 6 || json.Unmarshal(r[0], &row.at) != nil {
			return nil, fmt.Errorf("bar %s", r)
		}
		for i := range row.v {
			x, err := strconv.ParseFloat(strings.Trim(string(r[i+1]), `"`), 64)
			if err != nil {
				return nil, fmt.Errorf("bar %s", r)
			}
			row.v[i] = x
		}
		out = append(out, row)
	}
	return out, nil
}

func (r tencentRow) bar(t time.Time, lot float64) Bar {
	return Bar{T: t.UnixMilli(), O: r.v[0], C: r.v[1], H: r.v[2], L: r.v[3], V: r.v[4] * lot}
}

// tencentQuotes are Quotes from Tencent, fifty to a request, in lines of
// v_sh600795="1~国电电力~600795~5.42~5.46~…": the name, the code, the price
// and the last session's close. The name is in GBK, whose second bytes may
// be a "~", so the price is found after the code.
func (e Eastmoney) tencentQuotes(ctx context.Context, ids []string) ([]Ticker, error) {
	_, base := e.tencent()
	byCode := map[string]Instrument{}
	var codes []string
	for _, id := range ids {
		if in, ok := InstrumentOf(id); ok && IsEastmoney(id) {
			byCode[tencentCode(in)] = in
			codes = append(codes, tencentCode(in))
		}
	}
	var out []Ticker
	for chunk := range slices.Chunk(codes, 50) {
		body, err := get(ctx, e.HTTP, base+"/q="+strings.Join(chunk, ","))
		if err != nil {
			return nil, fmt.Errorf("tencent quotes: %w", err)
		}
		for _, line := range strings.Split(string(body), ";") {
			name, val, _ := strings.Cut(strings.TrimSpace(line), "=")
			in, ok := byCode[strings.TrimPrefix(name, "v_")]
			if !ok {
				continue
			}
			f := strings.Split(strings.Trim(val, `"`), "~")
			i := slices.Index(f, in.Code)
			if i < 0 || i+2 >= len(f) {
				continue
			}
			last, _ := strconv.ParseFloat(f[i+1], 64)
			if last <= 0 { // suspended, or not yet traded
				continue
			}
			t := Ticker{Symbol: in.ID, Last: last, Open: last}
			if b, _ := strconv.ParseFloat(f[i+2], 64); b > 0 {
				t.Open = b
			}
			out = append(out, t)
		}
	}
	return out, nil
}

// tencentSymbol is in's name and price step from Tencent: the name, in UTF-8
// with its days; the step from the decimals its price is written with (5.42,
// 343.000), an index's Dela.ai's own (Tencent writes 恒生指数's with 3,
// Eastmoney 2).
func (e Eastmoney) tencentSymbol(ctx context.Context, in Instrument) (Symbol, error) {
	code, path := tencentCode(in), "/appstock/app/fqkline/get"
	if in.Loc == hongKong {
		path = "/appstock/app/hkfqkline/get"
	}
	f, err := e.tencentGet(ctx, path+"?param="+code+",day,,,1,qfq", code)
	if err != nil {
		return Symbol{}, err
	}
	var qt map[string]json.RawMessage
	var q []json.RawMessage
	var name string
	if json.Unmarshal(f["qt"], &qt) != nil || json.Unmarshal(qt[code], &q) != nil || len(q) < 4 || json.Unmarshal(q[1], &name) != nil {
		return Symbol{}, fmt.Errorf("tencent: no market %s", code)
	}
	tick := in.Tick
	if _, frac, ok := strings.Cut(strings.Trim(string(q[3]), `"`), "."); ok && !in.Index {
		tick = math.Pow(10, -float64(len(frac)))
	}
	return Symbol{Name: in.ID, Base: in.Code, Tick: tick, Desc: cmp.Or(in.Name, name)}, nil
}
