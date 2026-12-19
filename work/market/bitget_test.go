package market

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestBitgetExchangeOf(t *testing.T) {
	for id, want := range map[string]struct{ ex, feed, code string }{
		"BITGET:BTCUSDT":      {"Bitget", "market.Bitget", "BTCUSDT"},
		"BITGET:BTCUSDT.P":    {"Bitget", "market.Bitget", "BTCUSDT"},
		"BITGET:1000PEPEUSDT": {"Bitget", "market.Bitget", "1000PEPEUSDT"},
	} {
		ex, ok := ExchangeOf(id)
		feed := ex.Feed(nil, id)
		if !ok || ex.Name != want.ex || reflect.TypeOf(feed).String() != want.feed || Code(id) != want.code {
			t.Errorf("%s: %s %T %s, want %+v", id, ex.Name, feed, Code(id), want)
		}
	}
}

func TestBitgetGranularity(t *testing.T) {
	// The utc variants open at 00:00 UTC, unlike 1day/1D which open at
	// 16:00 UTC (Beijing midnight).
	spot := map[string]string{"1m": "1min", "3m": "3min", "5m": "5min", "15m": "15min", "30m": "30min", "1h": "1h", "4h": "4h", "6h": "6Hutc", "12h": "12Hutc", "1d": "1Dutc", "1w": "1Wutc", "1M": "1Mutc"}
	perp := map[string]string{"1m": "1m", "3m": "3m", "5m": "5m", "15m": "15m", "30m": "30m", "1h": "1H", "4h": "4H", "6h": "6Hutc", "12h": "12Hutc", "1d": "1Dutc", "1w": "1Wutc", "1M": "1Mutc"}
	for in, want := range spot {
		if got := bitgetGranularity(in, false); got != want {
			t.Errorf("spot %s = %s, want %s", in, got, want)
		}
	}
	for in, want := range perp {
		if got := bitgetGranularity(in, true); got != want {
			t.Errorf("perp %s = %s, want %s", in, got, want)
		}
	}
	// The supported sizes cover every interval Dela.ai's chart offers: the
	// rest are grouped from them.
	for _, iv := range []string{"1m", "3m", "5m", "15m", "30m", "1h", "2h", "4h", "6h", "12h", "1d", "1w", "1M"} {
		for _, p := range []bool{false, true} {
			if _, _, err := groupingOf(iv, bitgetLengths(p), UTCForTest); err != nil {
				t.Errorf("%v %s: %v", p, iv, err)
			}
		}
	}
}

func TestBitgetKlines(t *testing.T) {
	// The v2 candles endpoint returns rows oldest first; the times are the
	// bar opens in milliseconds, as in Binance's answer.
	body := `{"code":"00000","msg":"success","data":[
		["1796648400000","1","2","0.5","1.5","30","45","45"],
		["1796652000000","2","3","1","2.5","20","50","50"],
		["1796655600000","3","4","2","3.5","10","35","35"]
	]}`
	var asked []string
	c := answers(&asked, "market/candles", body)
	got, err := (Bitget{HTTP: c}).Klines(context.Background(), "BITGET:BTCUSDT", "1h", 1796655600000, 3)
	if err != nil {
		t.Fatal(err)
	}
	want := []Bar{
		{T: 1796648400000, O: 1, H: 2, L: 0.5, C: 1.5, V: 30},
		{T: 1796652000000, O: 2, H: 3, L: 1, C: 2.5, V: 20},
		{T: 1796655600000, O: 3, H: 4, L: 2, C: 3.5, V: 10},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("bars = %+v, want %+v", got, want)
	}
	u := asked[0]
	for _, part := range []string{"granularity=1h", "endTime=1796655600000", "symbol=BTCUSDT", "limit=3"} {
		if !contains(u, part) {
			t.Errorf("klines URL %q missing %q", u, part)
		}
	}
}

func TestBitgetKlinesPerp(t *testing.T) {
	body := `{"code":"00000","data":[["1796655600000","3","4","2","3.5","10","35"]]}`
	var asked []string
	c := answers(&asked, "candles", body)
	_, err := (Bitget{HTTP: c, Market: "USDT-FUTURES"}).Klines(context.Background(), "BITGET:BTCUSDT.P", "1h", 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	u := asked[0]
	for _, part := range []string{"granularity=1H", "productType=USDT-FUTURES"} {
		if !contains(u, part) {
			t.Errorf("perp klines URL %q missing %q", u, part)
		}
	}
}

// bitgetFake answers like Bitget: /candles keeps the bars that opened by
// endTime but holds only the newest recent of them; /history-candles keeps
// the bars that closed by endTime, at most 200 a page and 90 days a window.
// The market lists bars every iv from listed to newest.
func bitgetFake(t *testing.T, perp bool, gran string, iv, listed, newest int64, recent int) *http.Client {
	return &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		num := func(k string, def int64) int64 {
			if s := q.Get(k); s != "" {
				fmt.Sscan(s, &def)
			}
			return def
		}
		end, start, limit := num("endTime", newest), num("startTime", 0), int(num("limit", 100))
		want := "/api/v2/spot/"
		if perp {
			want = "/api/v2/mix/"
			if q.Get("productType") != "USDT-FUTURES" {
				t.Errorf("no productType: %s", r.URL)
			}
		}
		if !strings.HasPrefix(r.URL.Path, want) {
			t.Errorf("asked %s, want %s…", r.URL, want)
		}
		if q.Get("granularity") != gran {
			t.Errorf("granularity %q, want %q", q.Get("granularity"), gran)
		}
		keep := func(bar int64) bool { return bar <= end && bar > newest-int64(recent)*iv }
		if strings.HasSuffix(r.URL.Path, "/history-candles") {
			if limit > 200 {
				t.Errorf("history limit %d over 200", limit)
			}
			if end-start > 90*24*3600_000 {
				t.Errorf("history window %dd over 90 days", (end-start)/(24*3600_000))
			}
			keep = func(bar int64) bool { return bar+iv <= end && bar >= start }
		}
		var rows []string
		for bar := newest; bar >= listed && len(rows) < limit; bar -= iv {
			if keep(bar) {
				rows = append([]string{fmt.Sprintf(`["%d","1","2","0.5","1.5","10"]`, bar)}, rows...)
			}
		}
		body := `{"code":"00000","data":[` + strings.Join(rows, ",") + `]}`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
	})}
}

// Scrolling back page by page, as the chart does, must reach the listing
// with every bar once: across /candles' end, the history endpoint's 200-bar
// pages and its 90-day windows. Asking history for the old end dropped one
// bar at every seam (it keeps closed bars), and the perpetuals' daily chart
// opened with /candles' 90 bars only.
func TestBitgetKlinesPageWithoutGaps(t *testing.T) {
	const hour, day = int64(3600_000), int64(86400_000)
	for _, tc := range []struct {
		name, interval, gran, symbol string
		perp                         bool
		iv                           int64
		recent                       int
	}{
		{"spot 1h", "1h", "1h", "BITGET:BTCUSDT", false, hour, 720},
		{"perp 1h", "1h", "1H", "BITGET:BTCUSDT.P", true, hour, 720},
		{"perp 1d", "1d", "1Dutc", "BITGET:BTCUSDT.P", true, day, 90},
		{"spot 1w", "1w", "1Wutc", "BITGET:BTCUSDT", false, 7 * day, 100},
	} {
		newest := time.Now().UnixMilli() / tc.iv * tc.iv
		listed := newest - 2500*tc.iv
		b := Bitget{HTTP: bitgetFake(t, tc.perp, tc.gran, tc.iv, listed, newest, tc.recent)}
		if tc.perp {
			b.Market = "USDT-FUTURES"
		}
		var all []Bar
		end := int64(0)
		for page := 0; ; page++ {
			bars, err := b.Klines(context.Background(), tc.symbol, tc.interval, end, 1000)
			if err != nil {
				t.Fatalf("%s page %d: %v", tc.name, page, err)
			}
			if page == 0 && len(bars) != 1000 {
				t.Errorf("%s: first page has %d bars, want 1000", tc.name, len(bars))
			}
			if len(bars) == 0 {
				break
			}
			all = append(bars, all...)
			end = bars[0].T - 1
		}
		if len(all) != 2501 || all[0].T != listed || all[len(all)-1].T != newest {
			t.Fatalf("%s: %d bars from %d to %d, want 2501 from %d to %d", tc.name, len(all), all[0].T, all[len(all)-1].T, listed, newest)
		}
		for i := 1; i < len(all); i++ {
			if all[i].T != all[i-1].T+tc.iv {
				t.Fatalf("%s: bar %d opens at %d after %d", tc.name, i, all[i].T, all[i-1].T)
			}
		}
	}
}

// A page that ignores endTime (repeats its oldest bar) must end paging
// instead of prepending the same bars forever.
func TestBitgetHistoryKlinesRepeatedPage(t *testing.T) {
	const iv = 3600_000
	oldest := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	var asked []string
	c := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		u := r.URL.String()
		asked = append(asked, u)
		// Always answer the same 200 bars, oldest first, regardless of endTime.
		var rows []string
		for i := range 200 {
			tm := oldest + int64(i)*iv
			rows = append(rows, fmt.Sprintf(`["%d","1","2","0.5","1.5","10"]`, tm))
		}
		body := `{"code":"00000","data":[` + strings.Join(rows, ",") + `]}`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
	})}
	got, err := (Bitget{HTTP: c}).Klines(context.Background(), "BITGET:BTCUSDT", "1h", oldest+1000*iv, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 200 {
		t.Fatalf("repeated page gave %d bars, want 200", len(got))
	}
	if len(asked) != 2 {
		t.Fatalf("asked %d times on repeat, want 2", len(asked))
	}
}

func TestBitgetSymbols(t *testing.T) {
	body := `{"code":"00000","data":[
		{"symbol":"BTCUSDT","baseCoin":"BTC","quoteCoin":"USDT","status":"online","pricePrecision":"2"},
		{"symbol":"BONUSUSDT","baseCoin":"BONUS","quoteCoin":"USDT","status":"offline","pricePrecision":"2"}
	]}`
	var asked []string
	c := answers(&asked, "spot/public/symbols", body)
	got, err := (Bitget{HTTP: c}).Symbols(context.Background(), "BITGET:BTCUSDT")
	if err != nil {
		t.Fatal(err)
	}
	want := []Symbol{{Name: "BITGET:BTCUSDT", Base: "BTC", Quote: "USDT", Tick: 0.01}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("symbols = %+v, want %+v", got, want)
	}
	if _, err := (Bitget{HTTP: c}).Symbols(context.Background(), "BITGET:NOPEUSDT"); err == nil {
		t.Fatal("unknown symbol was accepted")
	}
}

func TestBitgetPerpSymbolsAndFunding(t *testing.T) {
	symbols := `{"code":"00000","data":[
		{"symbol":"BTCUSDT","baseCoin":"BTC","quoteCoin":"USDT","symbolStatus":"normal","symbolType":"perpetual","priceEndStep":"1"},
		{"symbol":"BTCUSD_250326","baseCoin":"BTC","quoteCoin":"USD","symbolStatus":"normal","symbolType":"futures","priceEndStep":"1"}
	]}`
	tickers := `{"code":"00000","data":[{"symbol":"BTCUSDT","open":"100","lastPr":"110","quoteVolume":"1000","markPrice":"109","fundingRate":"-0.0001"}]}`
	rates := `{"code":"00000","data":[{"symbol":"BTCUSDT","fundingRate":"0.0001","nextUpdate":"1796659200000"}]}`
	var asked []string
	c := answers(&asked, "market/contracts", symbols, "market/tickers", tickers, "current-fund-rate", rates)
	b := Bitget{HTTP: c, Market: "USDT-FUTURES"}
	syms, err := b.Symbols(context.Background(), "BITGET:BTCUSDT.P")
	if err != nil {
		t.Fatal(err)
	}
	want := []Symbol{{Name: "BITGET:BTCUSDT.P", Base: "BTC", Quote: "USDT", Tick: 0.1}}
	if !reflect.DeepEqual(syms, want) {
		t.Fatalf("perp symbols = %+v, want %+v", syms, want)
	}
	f, err := b.Funding(context.Background(), "BITGET:BTCUSDT.P")
	if err != nil {
		t.Fatal(err)
	}
	if f.Mark != 109 || f.Rate != 0.0001 || f.Next != 1796659200000 {
		t.Fatalf("funding = %+v", f)
	}
}

func TestBitgetTickers(t *testing.T) {
	body := `{"code":"00000","data":[
		{"symbol":"BTCUSDT","open":"100","lastPr":"110","quoteVolume":"1000"},
		{"symbol":"ZEROUSDT","open":"1","lastPr":"2","quoteVolume":"0"}
	]}`
	var asked []string
	c := answers(&asked, "spot/market/tickers", body)
	got, err := (Bitget{HTTP: c}).Tickers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Symbol != "BITGET:BTCUSDT" || got[0].Open != 100 || got[0].Last != 110 || got[0].QuoteVolume != 1000 {
		t.Fatalf("tickers = %+v", got)
	}
}

func TestBitgetError(t *testing.T) {
	var asked []string
	c := answers(&asked, "spot/market/tickers", `{"code":"400172","msg":"bad parameter","data":null}`)
	if _, err := (Bitget{HTTP: c}).Tickers(context.Background()); err == nil {
		t.Fatal("an error answer was accepted")
	}
}

// helpers local to these tests, to keep market_test.go untouched.
var UTCForTest = time.UTC

func contains(s, sub string) bool { return strings.Contains(s, sub) }

func TestBitgetCandleChannel(t *testing.T) {
	for in, want := range map[string]string{"1m": "candle1m", "1h": "candle1H", "4h": "candle4H", "6h": "candle6Hutc", "12h": "candle12Hutc", "1d": "candle1Dutc", "1w": "candle1Wutc", "1M": "candle1Mutc"} {
		if got := candleChannel(in); got != want {
			t.Errorf("candleChannel(%s) = %s, want %s", in, got, want)
		}
	}
}

func TestBitgetPingIsText(t *testing.T) {
	if bitgetPing != "ping" {
		t.Fatalf("bitget ping = %q, want plain text ping", bitgetPing)
	}
}

func TestBitgetParseMessages(t *testing.T) {
	// A subscription ack: no data, must not be treated as a bar.
	m, err := parseBitgetMessage([]byte(`{"event":"subscribe","arg":{"instType":"SPOT","channel":"candle1H","instId":"BTCUSDT"}}`))
	if err != nil || m.Action != "" {
		t.Fatalf("ack: %+v %v", m, err)
	}
	// A text pong answers the text ping; it must not reach the JSON parser.
	m, err = parseBitgetMessage([]byte("pong"))
	if err != nil || m.Action != "" {
		t.Fatalf("pong: %+v %v", m, err)
	}
	// A candle push may carry two rows; every row is a bar update.
	m, err = parseBitgetMessage([]byte(`{"action":"update","arg":{"channel":"candle1m","instId":"BTCUSDT"},"data":[["1796655600000","3","4","2","3.5","10","35"],["1796655660000","3.5","4.5","3","4","12","37"]],"ts":1796656356693}`))
	if err != nil {
		t.Fatal(err)
	}
	bars, times, err := parseBitgetCandles(m.Data)
	if err != nil || len(bars) != 2 || times[1] != 1796655660000 || bars[0].C != 3.5 || bars[1].C != 4 {
		t.Fatalf("candles: %+v %v err=%v", bars, times, err)
	}
	// An error frame is surfaced.
	if _, err := parseBitgetMessage([]byte(`{"event":"error","code":30016,"msg":"Param error"}`)); err == nil {
		t.Fatal("an error frame was accepted")
	}
	// A ticker push may omit the symbol; the subscribed instId names it.
	m, err = parseBitgetMessage([]byte(`{"action":"snapshot","arg":{"channel":"ticker","instId":"BTCUSDT"},"data":[{"lastPr":"110","open24h":"100","quoteVolume":"1000"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	tk, err := (Bitget{}).parseBitgetTickerEvent(m.Data, m.Arg.InstID)
	if err != nil || tk.Symbol != "BITGET:BTCUSDT" || tk.Open != 100 || tk.Last != 110 {
		t.Fatalf("spot ticker: %+v err=%v", tk, err)
	}
	// A perpetual's pushed ticker must keep its .P so it matches the name
	// the watchlist and top tabs quote by; otherwise prices stay blank.
	tk, err = (Bitget{Market: "USDT-FUTURES"}).parseBitgetTickerEvent(m.Data, m.Arg.InstID)
	if err != nil || tk.Symbol != "BITGET:BTCUSDT.P" || tk.Last != 110 {
		t.Fatalf("perp ticker: %+v err=%v", tk, err)
	}
}
