package market

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// The bar sizes Dela.ai offers, every one on every feed.
var allIntervals = []string{"1m", "3m", "5m", "15m", "30m", "1h", "2h", "4h", "12h", "1d", "1w", "1M"}

// Every exchange asks for every size by its own name for it: Binance's are
// Dela.ai's, Bybit's minutes and letters, MEXC's own; MEXC's 3 minutes, 2
// hours and 12 hours, which it lacks, of its 1 minute, hours and 4 hours.
func TestExchangesAskForEverySize(t *testing.T) {
	ctx := context.Background()
	kline := `[[1795672800000,"1","2","0.5","1.5","10",1795676400000,"15"]]`
	for _, iv := range allIntervals {
		var asked []string
		c := answers(&asked, "/klines", kline, "/kline", `{"retCode":0,"retMsg":"OK","result":{"list":[]}}`)
		if _, err := (Binance{HTTP: c}).Klines(ctx, "BTCUSDT", iv, 0, 10); err != nil || !strings.Contains(asked[0], "interval="+iv+"&") {
			t.Errorf("binance %s: asked %v, %v", iv, asked, err)
		}
		asked = nil
		if _, err := (Bybit{HTTP: c, Category: "spot"}).Klines(ctx, "BYBIT:BTCUSDT", iv, 0, 10); err != nil || !strings.Contains(asked[0], "interval="+barLengths[iv].bybit+"&") {
			t.Errorf("bybit %s: asked %v, %v", iv, asked, err)
		}
		mexc := map[string]string{"1m": "1m", "3m": "1m", "5m": "5m", "15m": "15m", "30m": "30m", "1h": "60m", "2h": "60m", "4h": "4h", "12h": "4h", "1d": "1d", "1w": "1W", "1M": "1M"}[iv]
		asked = nil
		c = answers(&asked, "endTime=1795672800000&", `[]`, "/klines", kline)
		if _, err := (Mexc{HTTP: c}).Klines(ctx, "MEXC:BTCUSDT", iv, 0, 10); err != nil || !strings.Contains(asked[0], "interval="+mexc+"&") {
			t.Errorf("mexc %s: asked %v, %v", iv, asked, err)
		}
	}
}

// minuteRows are MEXC's spot rows of 1-minute bars from t0, the ith
// opening at i with volume 1.
func minuteRows(t0 int64, n int) string {
	var rows []string
	for i := range n {
		rows = append(rows, fmt.Sprintf(`[%d,"%d","%d.5","%d","%d","1",0,"0"]`, t0+int64(i)*60_000, i, i, i, i))
	}
	return "[" + strings.Join(rows, ",") + "]"
}

// MEXC's 3 minutes are its minutes three to one from midnight UTC, the
// group the oldest minute is in the middle of left out; its perpetuals' 2
// hours are their hours two to one.
func TestMexcGroupsWhatItLacks(t *testing.T) {
	ctx := context.Background()
	t0 := int64(1795672800000) // on a 3 minutes' and a 2 hours' boundary
	var asked []string
	c := answers(&asked, fmt.Sprintf("endTime=%d&", t0-60_000), `[]`, "/klines", minuteRows(t0-60_000, 5))
	bars, err := Mexc{HTTP: c}.Klines(ctx, "MEXC:BTCUSDT", "3m", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	want := []Bar{{T: t0, O: 1, H: 3.5, L: 1, C: 3, V: 3}, {T: t0 + 180_000, O: 4, H: 4.5, L: 4, C: 4, V: 1}}
	if !slices.Equal(bars, want) || !strings.Contains(asked[0], "limit=33&") {
		t.Fatalf("3m of 1m: %+v, asked %v", bars, asked)
	}

	asked = nil
	s := t0 / 1000
	c = answers(&asked,
		"/detail?symbol=", `{"success":true,"code":0,"data":{"symbol":"BTC_USDT","baseCoin":"BTC","quoteCoin":"USDT","contractSize":0.0001,"priceUnit":0.1,"state":0}}`,
		"/kline/", fmt.Sprintf(`{"success":true,"code":0,"data":{"time":[%d,%d,%d,%d],"open":[1,2,3,4],"close":[1.5,2.5,3.5,4.5],"high":[2,3,4,5],"low":[0.5,1.5,2.5,3.5],"vol":[10000,10000,10000,10000]}}`, s-3600, s, s+3600, s+7200))
	mexcSizes.Delete("BTC_USDT")
	bars, err = MexcPerp{HTTP: c}.Klines(ctx, "MEXC:BTCUSDT.P", "2h", t0+7200_000, 1000)
	if err != nil {
		t.Fatal(err)
	}
	want = []Bar{{T: t0, O: 2, H: 4, L: 1.5, C: 3.5, V: 2}, {T: t0 + 7_200_000, O: 4, H: 5, L: 3.5, C: 4.5, V: 1}}
	if !slices.Equal(bars, want) {
		t.Fatalf("2h of hours: %+v", bars)
	}
	k := asked[len(asked)-1]
	if !strings.Contains(k, "interval=Min60") || !strings.Contains(k, fmt.Sprintf("start=%d", (t0+7_200_000-2000*3_600_000)/1000+1)) {
		t.Fatalf("asked %s: at most 2000 hours", k)
	}
}

// A bar size of the user's own is made of the longest the exchange has that
// divides it: Binance's 6 minutes of its 3, its 7 of its 1 from midnight
// UTC, the day's last 7 minutes shorter (1440 is 205 of them and 5).
func TestBarsOfYourOwn(t *testing.T) {
	ctx := context.Background()
	day := int64(1795651200000) // midnight UTC
	if day%86_400_000 != 0 {
		t.Fatal("not midnight")
	}
	var rows []string
	for i := range 20 { // 23:50 to 00:09
		at := day - 10*60_000 + int64(i)*60_000
		rows = append(rows, fmt.Sprintf(`[%d,"1","2","0.5","1.5","1",%d,"1"]`, at, at+59_999))
	}
	var asked []string
	c := answers(&asked, "/klines", "["+strings.Join(rows, ",")+"]")
	bars, err := Binance{HTTP: c}.Klines(ctx, "BTCUSDT", "7m", 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var opens []int64
	for _, b := range bars {
		opens = append(opens, (b.T-day)/60_000)
	}
	// 23:55 opens the day's last, 5 minutes long; 23:48's, its first two
	// minutes missing, is left out.
	if !strings.Contains(asked[0], "interval=1m&") || !slices.Equal(opens, []int64{-5, 0, 7}) {
		t.Fatalf("7m of 1m: opens %v minutes from midnight, asked %v", opens, asked)
	}
	if bars[0].V != 5 || bars[1].V != 7 || bars[2].V != 3 {
		t.Fatalf("7m of 1m: %+v", bars)
	}
	asked = nil
	if _, err := (Binance{HTTP: c}).Klines(ctx, "BTCUSDT", "6m", 0, 10); err != nil || !strings.Contains(asked[0], "interval=3m&") {
		t.Fatalf("6m: asked %v, %v", asked, err)
	}
	if _, err := (Binance{HTTP: c}).Klines(ctx, "BTCUSDT", "60m", 0, 10); err == nil {
		t.Fatal("60m taken: it is 1h")
	}
}

// fakeMinutes is a Feed of 1-minute bars: those of a page asked for, then
// on its stream updates of them.
type fakeMinutes struct {
	Feed
	page, updates []Bar
	asked         []string
}

func (f *fakeMinutes) Klines(_ context.Context, _, iv string, _ int64, limit int) ([]Bar, error) {
	f.asked = append(f.asked, fmt.Sprintf("klines %s %d", iv, limit))
	return f.page, nil
}

func (f *fakeMinutes) Stream(_ context.Context, _, iv string, fn func(Bar, bool, int64)) error {
	f.asked = append(f.asked, "stream "+iv)
	for _, b := range f.updates {
		fn(b, false, b.T)
	}
	return errors.New("closed")
}

// A grouped stream starts from the group's minutes so far, and each update
// of a minute is the group holding it, a new group starting afresh.
func TestStreamGrouped(t *testing.T) {
	t0 := int64(1795672800000)
	f := &fakeMinutes{
		page:    []Bar{{T: t0 - 60_000, O: 9, H: 9, L: 9, C: 9, V: 5}, {T: t0, O: 1, H: 2, L: 1, C: 2, V: 1}},
		updates: []Bar{{T: t0 + 60_000, O: 2, H: 3, L: 2, C: 3, V: 1}, {T: t0 + 60_000, O: 2, H: 4, L: 0.5, C: 3.5, V: 2}, {T: t0 + 180_000, O: 3.5, H: 3.6, L: 3.4, C: 3.5, V: 1}},
	}
	var got []Bar
	g := grouping{iv: Interval{3, 'm'}, base: "1m", n: 3, loc: time.UTC}
	g.stream(context.Background(), f, "MEXC:BTCUSDT", func(b Bar, _ bool, _ int64) { got = append(got, b) })
	want := []Bar{
		{T: t0, O: 1, H: 3, L: 1, C: 3, V: 2},
		{T: t0, O: 1, H: 4, L: 0.5, C: 3.5, V: 3}, // the minute updated, not added twice
		{T: t0 + 180_000, O: 3.5, H: 3.6, L: 3.4, C: 3.5, V: 1},
	}
	if !slices.Equal(got, want) || !slices.Equal(f.asked, []string{"klines 1m 3", "stream 1m"}) {
		t.Fatalf("streamed %+v, asked %v", got, f.asked)
	}
}

// Yahoo's: 30 minutes and months as it has them, 3 minutes of its minutes,
// 2 and 12 hours of its hours from the session's start; in a future's
// regular hours 2 hours of half hours from 9:30.
func TestYahooNewSizes(t *testing.T) {
	f := &fakeYahoo{first: time.Now().Add(-400 * day)}
	srv := httptest.NewServer(f)
	defer srv.Close()
	ctx := context.Background()
	nq, _ := InstrumentOf("CME:MNQ")
	for _, c := range []struct {
		iv, asks string
		size     time.Duration
		rth      bool
	}{
		{"3m", "1m", 3 * time.Minute, false},
		{"30m", "30m", 30 * time.Minute, false},
		{"2h", "1h", 2 * time.Hour, false},
		{"12h", "1h", 12 * time.Hour, false},
		{"2h", "30m", 2 * time.Hour, true},
		{"1M", "1mo", 0, false},
	} {
		f.asked = nil
		y := Yahoo{HTTP: srv.Client(), Base: srv.URL, RTH: c.rth}
		bars, err := y.Klines(ctx, "CME:MNQ", c.iv, 0, 50)
		if err != nil || len(bars) == 0 {
			t.Errorf("%s: %d bars, %v", c.iv, len(bars), err)
			continue
		}
		if a := f.asked[0]; !strings.HasPrefix(a, c.asks+" ") {
			t.Errorf("%s: asked %s, want %s bars", c.iv, a, c.asks)
		}
		if c.size == 0 {
			continue
		}
		for _, b := range bars {
			start := nq.SessionStart(b.T)
			if c.rth {
				start = rthStart(b.T)
			}
			if (b.T-start)%c.size.Milliseconds() != 0 {
				t.Errorf("%s (rth %v): a bar at %s, not a whole %v from the session's start", c.iv, c.rth, time.UnixMilli(b.T).In(newYork), c.size)
				break
			}
		}
	}
}

// Eastmoney's: 30 minutes and months as it has them (a month opening on
// its 1st), 3 minutes of its minutes and 2 and 12 hours of its 5 minutes
// from each part of the day's open.
func TestEastmoneyNewSizes(t *testing.T) {
	f, e := newFakeEast(t)
	f.klines["1.600795/1"] = []string{
		"2026-10-29 09:31,5.30,5.31,5.32,5.29,1,0", "2026-10-29 09:32,5.31,5.32,5.33,5.30,2,0", "2026-10-29 09:33,5.32,5.33,5.34,5.31,3,0",
		"2026-10-29 09:34,5.33,5.34,5.35,5.32,4,0",
	}
	f.klines["1.600795/30"] = []string{"2026-10-29 10:00,5.30,5.31,5.32,5.29,10,0", "2026-10-29 10:30,5.31,5.33,5.34,5.30,20,0"}
	f.klines["1.600795/103"] = []string{"2026-09-30,5.00,5.20,5.30,4.90,1000,0", "2026-10-29,5.20,5.38,5.40,5.15,600,0"}
	ctx := context.Background()
	for _, c := range []struct {
		sym, iv, asks string
		loc           *time.Location
		want          []string
	}{
		{"SSE:600795", "3m", "klt=1&lmt=400", shanghai, []string{"10-29 09:30", "10-29 09:33"}},
		{"SSE:600795", "30m", "klt=30&lmt=500", shanghai, []string{"10-29 09:30", "10-29 10:00"}},
		{"SSE:600795", "2h", "klt=5&lmt=2500", shanghai, []string{"10-29 09:30", "10-29 13:00"}},
		{"SSE:600795", "12h", "klt=5&lmt=2500", shanghai, []string{"10-29 09:30"}},
		{"HKEX:00700", "2h", "klt=5&lmt=2500", hongKong, []string{"10-29 09:30", "10-29 11:30", "10-29 14:00"}},
		{"SSE:600795", "1M", "klt=103", shanghai, []string{"09-01 09:30", "10-01 09:30"}},
	} {
		bars, err := e.Klines(ctx, c.sym, c.iv, 0, 100)
		if err != nil {
			t.Errorf("%s %s: %v", c.sym, c.iv, err)
			continue
		}
		if got := times(bars, c.loc); !slices.Equal(got, c.want) || !strings.Contains(f.last(), c.asks) {
			t.Errorf("%s %s: %v, want %v; asked %s", c.sym, c.iv, got, c.want, f.last())
		}
	}
	three, _ := e.Klines(ctx, "SSE:600795", "3m", 0, 10)
	if b := three[0]; b.O != 5.30 || b.C != 5.33 || b.H != 5.34 || b.L != 5.29 || b.V != 600 {
		t.Errorf("the first 3 minutes: %+v", b)
	}
	two, _ := e.Klines(ctx, "SSE:600795", "2h", 0, 10)
	if b := two[0]; b.V != float64(24*25/2)*100 || b.O != 10 { // the morning's 24 bars of 5 minutes
		t.Errorf("the morning's 2 hours: %+v", b)
	}
}

// Tencent's, where Eastmoney does not answer: an A share's 30 minutes and
// months as it has them, 3 minutes of its minutes, 2 and 12 hours of its
// hours; Hong Kong's of its minutes.
func TestTencentNewSizes(t *testing.T) {
	f := &fakeTencent{
		mkline: map[string][][]string{
			"sh600795/m1": {{"202612020930", "5.46", "5.46", "5.46", "5.46", "100"}, {"202612020931", "5.45", "5.41", "5.45", "5.41", "100"},
				{"202612020932", "5.41", "5.42", "5.43", "5.40", "100"}, {"202612020933", "5.42", "5.44", "5.44", "5.42", "100"}, {"202612020934", "5.44", "5.43", "5.45", "5.43", "100"}},
			"sh600795/m30": {{"202612021400", "5.41", "5.43", "5.43", "5.39", "100"}, {"202612021430", "5.42", "5.42", "5.43", "5.41", "100"}},
			"sh600795/m60": {
				{"202612011030", "5.33", "5.40", "5.41", "5.30", "100"}, {"202612011130", "5.40", "5.42", "5.44", "5.39", "100"},
				{"202612011400", "5.42", "5.45", "5.50", "5.41", "100"}, {"202612011500", "5.45", "5.46", "5.48", "5.44", "100"},
				{"202612021030", "5.46", "5.44", "5.47", "5.40", "100"}},
		},
		minutes: map[string]string{"hk00700": `[
			{"date":"20261202","data":["0930 347.200 732401 1","0931 349.600 1041811 1","0932 349.000 1245403 1","0935 350.000 1300000 1"]},
			{"date":"20261201","data":["1559 350.200 20000000 1","1600 350.000 20595458 1"]}]`},
	}
	tc := httptest.NewServer(f)
	defer tc.Close()
	e := Eastmoney{HTTP: tc.Client(), His: hangUp(t).URL, Push: hangUp(t).URL, Tencent: tc.URL}
	ctx := context.Background()
	for _, c := range []struct {
		sym, iv, asks string
		loc           *time.Location
		want          []string
	}{
		{"SSE:600795", "3m", "sh600795,m1,", shanghai, []string{"12-02 09:30", "12-02 09:33"}},
		{"SSE:600795", "30m", "sh600795,m30,", shanghai, []string{"12-02 13:30", "12-02 14:00"}},
		{"SSE:600795", "2h", "sh600795,m60,", shanghai, []string{"12-01 09:30", "12-01 13:00", "12-02 09:30"}},
		{"SSE:600795", "12h", "sh600795,m60,", shanghai, []string{"12-01 09:30", "12-02 09:30"}},
		{"SSE:600795", "1M", "sh600795,month,", shanghai, []string{"10-01 09:30", "11-01 09:30", "12-01 09:30"}},
		{"HKEX:00700", "3m", "day/query", hongKong, []string{"12-02 09:30", "12-02 09:33"}},
		{"HKEX:00700", "30m", "day/query", hongKong, []string{"12-02 09:30"}},
	} {
		bars, err := e.Klines(ctx, c.sym, c.iv, 0, 3)
		if err != nil {
			t.Errorf("%s %s: %v", c.sym, c.iv, err)
			continue
		}
		if got := times(bars, c.loc); !slices.Equal(got, c.want) || !strings.Contains(f.asked[len(f.asked)-1], c.asks) {
			t.Errorf("%s %s: %v, want %v; asked %s", c.sym, c.iv, got, c.want, f.asked[len(f.asked)-1])
		}
	}
	three, _ := e.Klines(ctx, "SSE:600795", "3m", 0, 3)
	// The auction's minute and the three after it: 9:30, 9:31, 9:32.
	if b := three[0]; b.O != 5.46 || b.C != 5.44 || b.H != 5.46 || b.L != 5.40 || b.V != 40000 {
		t.Errorf("the first 3 minutes: %+v", b)
	}
	month, _ := e.Klines(ctx, "SSE:600795", "1M", 0, 1)
	if b := month[0]; b.O != 5 || b.C != 5.1 || b.V != 100000 {
		t.Errorf("this month: %+v", b)
	}
}

// Days, weeks and months more than one are made of each feed's own: the
// exchanges' from 1 January 1970 in UTC, two days to one from an even day;
// an A share's 5 days of a week's sessions, opening on its Monday.
func TestLongBarsOfYourOwn(t *testing.T) {
	ctx := context.Background()
	kline := `[[1795672800000,"1","2","0.5","1.5","10",1795676400000,"15"]]`
	for iv, base := range map[string][3]string{"2d": {"1d", "D", "1d"}, "15d": {"1d", "D", "1d"}, "2w": {"1w", "W", "1W"}, "3M": {"1M", "M", "1M"}} {
		var asked []string
		c := answers(&asked, "/klines", kline, "/kline", `{"retCode":0,"retMsg":"OK","result":{"list":[]}}`)
		for i, f := range []Feed{Binance{HTTP: c}, Bybit{HTTP: c, Category: "spot"}, Mexc{HTTP: c}} {
			asked = nil
			sym := []string{"BTCUSDT", "BYBIT:BTCUSDT", "MEXC:BTCUSDT"}[i]
			if _, err := f.Klines(ctx, sym, iv, 0, 10); err != nil || !strings.Contains(asked[0], "interval="+base[i]+"&") {
				t.Errorf("%s %s: asked %v, %v", sym, iv, asked, err)
			}
		}
	}

	d0 := int64(20782) * 86_400_000
	var rows []string
	for i := range int64(4) {
		rows = append(rows, fmt.Sprintf(`[%d,"%d","9","0.5","%d","1",%d,"1"]`, d0+i*86_400_000, i+1, i+1, d0+(i+1)*86_400_000-1))
	}
	var asked []string
	bars, err := Binance{HTTP: answers(&asked, "/klines", "["+strings.Join(rows, ",")+"]")}.Klines(ctx, "BTCUSDT", "2d", 0, 10)
	if want := []Bar{{T: d0, O: 1, H: 9, L: 0.5, C: 2, V: 2}, {T: d0 + 2*86_400_000, O: 3, H: 9, L: 0.5, C: 4, V: 2}}; err != nil || !slices.Equal(bars, want) {
		t.Fatalf("2d of 1d: %+v, %v", bars, err)
	}

	tc := httptest.NewServer(&fakeTencent{})
	defer tc.Close()
	e := Eastmoney{HTTP: tc.Client(), His: hangUp(t).URL, Push: hangUp(t).URL, Tencent: tc.URL}
	days, err := e.Klines(ctx, "SSE:600795", "1d", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	week := map[string]float64{}
	monday := func(ms int64) string {
		d := time.UnixMilli(ms).In(shanghai)
		return d.AddDate(0, 0, -(int(d.Weekday())+6)%7).Format("01-02")
	}
	for _, d := range days {
		week[monday(d.T)] += d.V
	}
	five, err := e.Klines(ctx, "SSE:600795", "5d", 0, 10)
	if err != nil || len(five) != 10 {
		t.Fatalf("5d: %d bars, %v", len(five), err)
	}
	for _, b := range five {
		if d := time.UnixMilli(b.T).In(shanghai); d.Weekday() != time.Monday || b.V != week[monday(b.T)] {
			t.Errorf("5d bar on %s: volume %v, the week's %v", d.Format("Mon 01-02"), b.V, week[monday(b.T)])
		}
	}
}
