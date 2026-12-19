package market

import (
	"context"
	"math"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// hosts records which servers answered, by host.
type hosts struct {
	mu   sync.Mutex
	seen []string
	next http.RoundTripper
}

func (h *hosts) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := h.next.RoundTrip(r)
	if err == nil && res.StatusCode == http.StatusOK {
		h.mu.Lock()
		h.seen = append(h.seen, r.URL.Host)
		h.mu.Unlock()
	}
	return res, err
}

func (h *hosts) take() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := slices.Compact(h.seen)
	h.seen = nil
	return strings.Join(s, ",")
}

// Tencent itself, with CANDLE_LIVE=1, through the system proxy as Dela.ai
// asks: every size of bars of an A share, an index and Hong Kong's, from
// Tencent alone; then Eastmoney's Klines, Quotes and Symbols, which answer
// from Tencent when Eastmoney does not.
func TestTencentLive(t *testing.T) {
	if os.Getenv("CANDLE_LIVE") == "" {
		t.Skip("CANDLE_LIVE=1 asks Tencent and Eastmoney")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = SystemProxy
	h := &hosts{next: tr}
	e := Eastmoney{HTTP: &http.Client{Transport: h, Timeout: 30 * time.Second}}
	check := func(sym, iv string, bars []Bar) {
		t.Helper()
		in, _ := InstrumentOf(sym)
		if len(bars) == 0 {
			t.Fatalf("%s %s: no bars", sym, iv)
		}
		for i, b := range bars {
			// Tencent's old bars round their highs and closes apart (创业板指's
			// first week: H 1027.68, C 1027.681), and adjusting Hong Kong's
			// from the newest back takes them below 0 (腾讯控股's of 2007, as
			// Eastmoney's).
			ε := math.Abs(b.H) * 1e-5
			if i > 0 && b.T <= bars[i-1].T || b.H < b.L || b.H+ε < max(b.O, b.C) || b.L-ε > min(b.O, b.C) {
				t.Fatalf("%s %s bar %d: %+v after %+v", sym, iv, i, b, bars[max(i-1, 0)])
			}
			if iv == "1d" || iv == "1w" {
				continue
			}
			n := time.UnixMilli(b.T).In(in.Loc)
			tod := time.Duration(n.Hour())*time.Hour + time.Duration(n.Minute())*time.Minute
			if !slices.ContainsFunc(in.sessions(), func(s session) bool { return tod >= s.open && tod < s.close }) {
				t.Fatalf("%s %s bar %d opens at %s, outside the sessions", sym, iv, i, n.Format("01-02 15:04"))
			}
		}
	}
	show := func(b Bar, in Instrument) string { return time.UnixMilli(b.T).In(in.Loc).Format("01-02 15:04") }
	for _, sym := range []string{"SSE:600795", "SSE:000001", "SZSE:399006", "HKEX:00700", "HKEX:HSI"} {
		in, _ := InstrumentOf(sym)
		for _, iv := range []string{"1m", "5m", "15m", "1h", "4h", "1d", "1w"} {
			bars, err := e.tencentKlines(ctx, in, iv, 0, 1000)
			if err != nil {
				t.Fatalf("tencent %s %s: %v", sym, iv, err)
			}
			check(sym, iv, bars)
			l := bars[len(bars)-1]
			t.Logf("tencent %-11s %-3s %4d bars %s..%s  last O%.3f H%.3f L%.3f C%.3f V%.0f  [%s]", sym, iv, len(bars), show(bars[0], in), show(l, in), l.O, l.H, l.L, l.C, l.V, h.take())
		}
	}
	// A page of 1,000 days before a date, in two requests, and the one
	// before it.
	end := time.Date(2026, 11, 20, 15, 0, 0, 0, shanghai).UnixMilli()
	page, err := e.Klines(ctx, "SSE:600795", "1d", end, 1000)
	if err != nil || len(page) != 1000 || page[len(page)-1].T > end {
		t.Fatalf("a page of days: %d, %v", len(page), err)
	}
	t.Logf("1000 days to 11-20: %s..%s [%s]", show(page[0], InstrumentOrZero("SSE:600795")), show(page[999], InstrumentOrZero("SSE:600795")), h.take())

	for _, c := range []struct{ sym, ivs string }{{"SSE:600795", "1d 5m 1h"}, {"SSE:000001", "1d 5m"}, {"HKEX:00700", "1d 5m 1m"}, {"HKEX:HSI", "1d 5m 1m"}} {
		in, _ := InstrumentOf(c.sym)
		for _, iv := range strings.Fields(c.ivs) {
			time.Sleep(time.Second) // gently, as TestListedLive
			bars, err := e.Klines(ctx, c.sym, iv, 0, 300)
			if err != nil {
				t.Fatalf("%s %s: %v", c.sym, iv, err)
			}
			check(c.sym, iv, bars)
			l := bars[len(bars)-1]
			t.Logf("Klines %-10s %-3s %4d bars, last %s C%.3f V%.0f  answered by [%s]", c.sym, iv, len(bars), show(l, in), l.C, l.V, h.take())
		}
	}
	ids := []string{"SSE:600795", "SSE:000001", "SZSE:399001", "HKEX:00700", "HKEX:HSI", "HKEX:HSTECH"}
	tq, err := e.tencentQuotes(ctx, ids)
	if err != nil || len(tq) != len(ids) {
		t.Fatalf("tencent quotes: %+v %v", tq, err)
	}
	t.Logf("tencent quotes %+v [%s]", tq, h.take())
	q, err := e.Quotes(ctx, ids)
	if err != nil || len(q) != len(ids) {
		t.Fatalf("quotes: %+v %v", q, err)
	}
	t.Logf("Quotes %+v answered by [%s]", q, h.take())
	for _, sym := range []string{"SSE:600795", "HKEX:00700", "HKEX:HSI"} {
		ts, err := e.tencentSymbol(ctx, InstrumentOrZero(sym))
		if err != nil {
			t.Fatalf("tencent symbol %s: %v", sym, err)
		}
		t.Logf("tencent symbol %+v [%s]", ts, h.take())
	}
	syms, err := e.Symbols(ctx, "SSE:600795", "HKEX:00700", "HKEX:HSI")
	if err != nil || syms[0].Desc != "国电电力" || syms[1].Desc != "腾讯控股" || syms[1].Tick != 0.001 || syms[2].Desc != "恒生指数" {
		t.Fatalf("symbols: %+v %v", syms, err)
	}
	t.Logf("Symbols %+v answered by [%s]", syms, h.take())
}
