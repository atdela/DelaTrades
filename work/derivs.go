// Ported from https://github.com/zadescoxp/order-flow-screener (Apache-2.0, commit d65197f): lib/adapters/binance.ts, rewritten in Go and changed.

package main

import (
	"context"
	"math"
	"slices"
	"sort"
	"time"

	"github.com/egoist/mygo/ui"

	"candle/deriv"
	"candle/lang"
	"candle/market"
)

// A Binance USDⓈ-M perpetual's derivatives data on a chart: its open
// interest, polled every 5 seconds, and its history, which Binance keeps
// for 30 days, in the periods nearest the bars'. A chart showing one of
// the kinds reading it (持仓量) has a feed of its own, stopped once none
// is on it or the chart shows something else.

// derivPoll is how often the open interest is asked for, as the order flow
// screener does: 1 of Binance's 2,400 a minute.
const derivPoll = 5 * time.Second

// derivSource is where a perpetual's derivatives data comes from: Binance's
// API (market.Perp), a fake in the tests.
type derivSource interface {
	OpenInterest(ctx context.Context, symbol string) (market.OpenInterest, error)
	OpenInterestHist(ctx context.Context, symbol, period string, end int64, limit int) ([]market.OpenInterest, error)
	Klines(ctx context.Context, symbol, interval string, end int64, limit int) ([]market.Bar, error)
	Funding(ctx context.Context, symbol string) (market.Funding, error)
	FundingHours(ctx context.Context, symbol string) (float64, error)
}

// binancePerp is whether sym is a Binance USDⓈ-M perpetual, whose
// derivatives data DelaTrader reads.
func binancePerp(sym string) bool {
	ex, ok := market.ExchangeOf(sym)
	return ok && ex.Prefix == "" && market.IsPerp(sym) && !market.IsYahoo(sym) && !market.IsEastmoney(sym)
}

// derivFeed is what has come of a chart's perpetual's derivatives data.
// Only the main thread touches it.
type derivFeed struct {
	sym    string
	gen    int // the cell's, as it started: another market or bar size ends it
	stop   context.CancelFunc
	src    derivSource
	rev    int64 // grows as more comes
	err    string
	period string // of the history, as Binance names it

	// live are the polls, open interest with the chart's price as it came,
	// after the 5-minute history's last half hour, for the regimes.
	live []deriv.Point
	// hist is the history in period, oldest first, back to histFrom;
	// histDone once there is nothing older (30 days back).
	hist     []market.OpenInterest
	histFrom int64
	histDone bool
	histBusy bool
}

// derivKeep is how long the polls are kept: a day of them.
const derivKeep = 24 * time.Hour

// derivsFor is the chart's feed, started if it has none yet; nil for a
// market without one.
func (a *application) derivsFor() *derivFeed {
	if !binancePerp(a.symbol) || len(a.live()) == 0 {
		return nil
	}
	if f := a.deriv; f != nil && f.gen == a.gen && f.sym == a.symbol {
		return f
	}
	src, ok := a.derivsOf(a.symbol)
	if !ok {
		return nil
	}
	a.stopDerivs()
	parent := a.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, stop := context.WithCancel(parent)
	f := &derivFeed{sym: a.symbol, gen: a.gen, stop: stop, src: src, period: oiPeriod(a.intervalMs())}
	a.deriv = f
	c := a.cell
	deliver := func(fn func()) {
		a.postStream(f.sym, c, func() {
			if c.deriv == f {
				fn()
				f.rev++
			}
		})
	}
	a.spawn(func() { f.poll(ctx, deliver, func() float64 { return lastClose(c) }) })
	a.spawn(func() { f.seed(ctx, deliver) })
	return f
}

// lastClose is the newest price on c, as the main thread has it.
func lastClose(c *cell) float64 {
	if bars := c.live(); len(bars) > 0 {
		return bars[len(bars)-1].C
	}
	return 0
}

func (a *application) stopDerivs() {
	if a.deriv != nil {
		a.deriv.stop()
		a.deriv = nil
	}
}

// syncDerivs stops the chart's feed once nothing on it reads the feed or
// it shows another market or bar size.
func (a *application) syncDerivs() {
	f := a.deriv
	if f == nil {
		return
	}
	if f.gen != a.gen || f.sym != a.symbol || !slices.ContainsFunc(a.indicators, func(ind indicator) bool {
		k, ok := kindOf(ind.Kind)
		_, reads := k.live.(derivReader)
		return ok && reads
	}) {
		a.stopDerivs()
	}
}

// derivReader marks the kinds reading the feed.
type derivReader interface{ readsDerivs() }

// oiPeriod is the period of open interest's history for bars ms long: the
// longest not longer, 5 minutes at the least.
func oiPeriod(ms int64) string {
	p := market.OIPeriods[0]
	for _, q := range market.OIPeriods {
		if q.Ms <= ms {
			p = q
		}
	}
	return p.Name
}

// poll asks for the open interest every derivPoll, each with the chart's
// price as it comes, keeping a day of them; and every 5 minutes for the
// history's newest, which Binance puts out some minutes after the period
// ends, for the bars that closed before the polls began.
func (f *derivFeed) poll(ctx context.Context, deliver func(func()), price func() float64) {
	for n := 0; ; n++ {
		if n%60 == 0 {
			if tail, err := f.src.OpenInterestHist(ctx, f.sym, f.period, 0, 3); err == nil {
				deliver(func() { f.addTail(tail) })
			}
		}
		oi, err := f.src.OpenInterest(ctx, f.sym)
		if ctx.Err() != nil {
			return
		}
		deliver(func() {
			if err != nil {
				f.err = errText(err)
				return
			}
			f.err = ""
			p := price()
			f.live = append(f.live, deriv.Point{T: oi.T, OI: oi.OI, Price: p})
			if n := len(f.live); n > 1 && f.live[n-2].T >= oi.T { // out of order, or the seed came after
				slices.SortFunc(f.live, func(x, y deriv.Point) int { return int(x.T - y.T) })
				f.live = slices.CompactFunc(f.live, func(x, y deriv.Point) bool { return x.T == y.T })
			}
			cut := oi.T - derivKeep.Milliseconds()
			if i := sort.Search(len(f.live), func(i int) bool { return f.live[i].T >= cut }); i > 0 {
				f.live = slices.Delete(f.live, 0, i)
			}
		})
		if !sleep(ctx, derivPoll) {
			return
		}
	}
}

// seed puts the last half hour of the 5-minute history before the polls,
// each priced by the minute bar closing as it was taken, so that the 5- and
// 15-minute regimes read at once.
func (f *derivFeed) seed(ctx context.Context, deliver func(func())) {
	pts, err := seedPoints(ctx, f.src, f.sym)
	if err != nil {
		return
	}
	deliver(func() {
		f.live = append(pts, f.live...)
		slices.SortFunc(f.live, func(x, y deriv.Point) int { return int(x.T - y.T) })
		f.live = slices.CompactFunc(f.live, func(x, y deriv.Point) bool { return x.T == y.T })
	})
}

// seedPoints are the last half hour of sym's 5-minute history of open
// interest, each priced by the minute bar closing as it was taken.
func seedPoints(ctx context.Context, src derivSource, sym string) ([]deriv.Point, error) {
	hist, err := src.OpenInterestHist(ctx, sym, "5m", 0, 7)
	if err != nil {
		return nil, err
	}
	bars, err := src.Klines(ctx, sym, "1m", 0, 60)
	if err != nil {
		return nil, err
	}
	var pts []deriv.Point
	for _, h := range hist {
		if i := slices.IndexFunc(bars, func(b market.Bar) bool { return b.T+60_000 == h.T }); i >= 0 {
			pts = append(pts, deriv.Point{T: h.T, OI: h.OI, Price: bars[i].C})
		}
	}
	return pts, nil
}

// wantHist asks for the history back to need, unless it is on its way or there
// is no more.
func (a *application) wantHist(f *derivFeed, need int64) {
	if f.histBusy || f.histDone || f.histFrom != 0 && f.histFrom <= need {
		return
	}
	f.histBusy = true
	c, end := a.cell, f.histFrom
	if end > 0 {
		end--
	}
	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	a.spawn(func() {
		page, err := f.src.OpenInterestHist(ctx, f.sym, f.period, end, 500)
		a.postStream(f.sym, c, func() {
			if c.deriv != f {
				return
			}
			f.histBusy = false
			if err != nil {
				f.err = errText(err)
				f.histDone = true // not asked again till the chart opens anew
				return
			}
			if len(page) == 0 || f.histFrom != 0 && page[0].T >= f.histFrom {
				f.histDone = true
			} else {
				f.hist = append(slices.DeleteFunc(page, func(h market.OpenInterest) bool { return f.histFrom != 0 && h.T >= f.histFrom }), f.hist...)
				f.histFrom = f.hist[0].T
				f.histDone = len(page) < 500 || f.histFrom < time.Now().Add(-30*24*time.Hour).UnixMilli()
			}
			f.rev++
		})
	})
}

// addTail adds the history's newest samples, those newer than it has.
func (f *derivFeed) addTail(tail []market.OpenInterest) {
	if len(f.hist) == 0 {
		return // wantHist reads it whole
	}
	for _, h := range tail {
		if h.T > f.hist[len(f.hist)-1].T {
			f.hist = append(f.hist, h)
		}
	}
}

// oiAt is the open interest as it was last known at t, from the history and
// the polls, if known within stale ms before t.
func (f *derivFeed) oiAt(t, stale int64) (market.OpenInterest, bool) {
	var best market.OpenInterest
	if i := sort.Search(len(f.hist), func(i int) bool { return f.hist[i].T > t }); i > 0 {
		best = f.hist[i-1]
	}
	if i := sort.Search(len(f.live), func(i int) bool { return f.live[i].T > t }); i > 0 && f.live[i-1].T > best.T {
		p := f.live[i-1]
		best = market.OpenInterest{T: p.T, OI: p.OI, Value: p.OI * p.Price}
	}
	return best, best.T > 0 && t-best.T <= stale
}

// regime is the joint move of price and open interest over the last
// window ms, false till the polls reach back that far.
func (f *derivFeed) regime(window int64) (deriv.Change, bool) {
	return deriv.WindowChange(f.live, window)
}

// The 持仓量 kind's parameters.
const (
	oiShow = iota // 0 the open interest, 1 its change from bar to bar
	oiUnit        // 0 in the coin, 1 its value in USDT
)

// oiKind is 持仓量: the open interest as each bar closed.
type oiKind struct{}

func (oiKind) readsDerivs() {}

func (oiKind) rev(a *application) int64 {
	f := a.derivsFor()
	if f == nil {
		return 0
	}
	if bars := a.live(); len(bars) > 0 {
		a.wantHist(f, bars[0].T)
	}
	return f.rev
}

func (oiKind) fill(a *application, bars []market.Bar, p []float64, out [][]float64) {
	f := a.deriv
	if f == nil || f.sym != a.symbol {
		return
	}
	ivMs := a.intervalMs()
	pms := int64(0)
	for _, q := range market.OIPeriods {
		if q.Name == f.period {
			pms = q.Ms
		}
	}
	// Known within the bar; bars shorter than the history's period between
	// its samples, from the one before.
	stale := ivMs - 1
	if ivMs < pms {
		stale = pms
	}
	value := p[oiUnit] == 1
	now := time.Now().UnixMilli()
	prev := math.NaN()
	for i, b := range bars {
		oi, ok := f.oiAt(min(b.T+ivMs, now+derivPoll.Milliseconds()), stale)
		v := math.NaN()
		switch {
		case !ok:
		case value && oi.Value > 0:
			v = oi.Value
		case value:
			v = oi.OI * b.C
		default:
			v = oi.OI
		}
		if p[oiShow] == 1 {
			out[1][i] = v - prev
		} else {
			out[0][i] = v
		}
		prev = v
	}
}

// perpStatus is the status of a kind that reads Binance's USDⓈ-M
// perpetuals only.
func perpStatus(a *application) (string, bool) {
	if binancePerp(a.symbol) {
		return "", true
	}
	return lang.T("仅币安 U 本位永续可用"), false
}

func (oiKind) status(a *application) (string, bool) { return perpStatus(a) }

// regimeWindows are the windows the legend reads the regime over.
var regimeWindows = []struct {
	name string
	ms   int64
}{{"1m", 60_000}, {"5m", 300_000}, {"15m", 900_000}}

// regimeNames are the regimes' words, by deriv.Regime.
var regimeNames = []string{"持平", "新多", "空头回补", "新空", "多头平仓"}

// legend is the regime over each window, after the values: up colored when
// price rose, down when it fell.
func (o oiKind) legend(a *application, k palette) []ui.Span {
	f := a.deriv
	if f == nil || f.sym != a.symbol {
		return nil
	}
	if f.err != "" && len(f.live) == 0 && len(f.hist) == 0 {
		return []ui.Span{span("  "+lang.F("持仓量未取得：%s", shorten(f.err, 60)), 12, k.down, 0)}
	}
	var out []ui.Span
	for _, w := range regimeWindows {
		text, col := lang.T("收集中"), k.muted
		if c, ok := f.regime(w.ms); ok {
			text = lang.T(regimeNames[c.Regime])
			switch {
			case c.Regime == deriv.Flat:
			case c.Price > 0:
				col = k.upInk
			default:
				col = k.downInk
			}
		}
		out = append(out, span("  "+w.name+" ", 12, k.muted, 0), span(text, 12, col, 0))
	}
	return out
}

// liveLegend is a live kind with more to say in its legend row.
type liveLegend interface {
	legend(a *application, k palette) []ui.Span
}

// fundingText is a Binance perpetual's funding as the legend reads it, once
// it is known how many hours apart it settles: over 8 hours and a year,
// and the mark price's basis over the index.
func fundingText(f market.Funding) string {
	if f.Hours <= 0 {
		return ""
	}
	s := lang.F("（年化 %+.2f%%）", deriv.Annualized(f.Rate, f.Hours)*100)
	if f.Hours != 8 {
		s = lang.F("（%g 小时一次，折 8h %+.4f%%，年化 %+.2f%%）", f.Hours, deriv.Funding8h(f.Rate, f.Hours)*100, deriv.Annualized(f.Rate, f.Hours)*100)
	}
	if bps := deriv.BasisBps(f.Mark, f.Index); !math.IsNaN(bps) {
		s += lang.F("  ·  基差 %+.1f bp", bps)
	}
	return s
}
