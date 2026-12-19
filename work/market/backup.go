package market

import (
	"cmp"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/encoding/simplifiedchinese"
	_ "time/tzdata" // the exchanges' clocks on machines without a Go install
)

// Backup is the no-key quote and bar source used when Yahoo cannot answer
// (it throttles this machine with 429). The endpoints are the public ones
// SnowView uses (github.com/kaitoX2024/snowview): Sina has US stocks, the
// main CME futures and currency pairs, Naver has Korean and Japanese stocks
// and the indices, Cboe has VIX's daily bars. None of them needs an OpenD or
// an account. They are free, unofficial endpoints and can change or throttle
// without notice, exactly as Yahoo's do.
//
// A Backup never replaces Yahoo in the app's feed list: Yahoo asks it only
// when one of its own requests fails, so the prices keep the same Dela.ai
// symbols, ticks and chart conventions either way.
type Backup struct {
	HTTP  *http.Client
	Every time.Duration // how often Stream and Watch ask again, 5 and 10s by default
	// qfq caches Sina's 前复权 factors per US symbol. A pointer keeps copies
	// of Backup (Yahoo hands one to every chart) sharing the same cache.
	qfq *sinaQfqCache
}

var (
	_ Feed        = Backup{}
	_ yahooBackup = Backup{}
)

// NewBackup is the app's backup source, with the shared 前复权 factor cache
// ready before Yahoo copies it into its charts.
func NewBackup(h *http.Client) Backup {
	return Backup{HTTP: h, qfq: newSinaQfqCache()}
}

// yahooBackup is the small part of Feed Yahoo leans on when its own endpoint
// fails. Keeping it an interface lets the tests inject a fake backup.
type yahooBackup interface {
	Has(id string) bool
	Klines(ctx context.Context, symbol, interval string, end int64, limit int) ([]Bar, error)
	Stream(ctx context.Context, symbol, interval string, fn func(bar Bar, closed bool, at int64)) error
	Quotes(ctx context.Context, ids []string) ([]Ticker, error)
	Watch(ctx context.Context, symbols []string, fn func(Ticker)) error
	Symbols(ctx context.Context, names ...string) ([]Symbol, error)
	Search(ctx context.Context, query string) ([]Instrument, error)
}

const (
	sinaRef  = "https://finance.sina.com.cn"
	naverRef = "https://m.stock.naver.com/"
	sinaUA   = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/128.0 Safari/537.36"
)

type backupKind uint8

const (
	backupUS         backupKind = iota // a New York stock or ETF, from Sina
	backupFuture                       // a main CME contract, from Sina
	backupFX                           // a currency pair, from Sina
	backupNaverStock                   // a Korean or Japanese stock, from Naver
	backupNaverIndex                   // the VIX or the Nikkei, from Naver
	backupCboe                         // the VIX's daily bars, from Cboe
)

// backupMarket is one Dela.ai market's address in the backup sources.
type backupMarket struct {
	id, code, quote string
	kind            backupKind
	loc             *time.Location
	tick            float64
}

// sinaFutures are the CME contracts Sina quotes. It has the main contracts
// only: the micro ones are different products and are not passed off as
// these.
var sinaFutures = map[string]string{
	"CME:NQ": "NQ", "CME:ES": "ES", "CME:YM": "YM",
	"CME:GC": "GC", "CME:SI": "SI", "CME:CL": "CL",
}

// backupMarketOf maps an Dela.ai symbol to a backup source. A market with no
// mapping simply has no backup; Yahoo stays its only source.
func backupMarketOf(id string) (backupMarket, bool) {
	if code, ok := strings.CutPrefix(id, "US:"); ok && code != "" && !strings.ContainsAny(code, ".=^") {
		return backupMarket{id: id, code: code, quote: "gb_" + strings.ToLower(code), kind: backupUS, loc: newYork, tick: 0.01}, true
	}
	if code, ok := sinaFutures[id]; ok {
		in, _ := InstrumentOf(id)
		return backupMarket{id: id, code: code, quote: "hf_" + code, kind: backupFuture, loc: newYork, tick: in.Tick}, true
	}
	if in, ok := InstrumentOf(id); ok && in.FX {
		code := strings.ToLower(strings.TrimPrefix(id, "FX:"))
		return backupMarket{id: id, code: code, quote: "fx_s" + code, kind: backupFX, loc: london, tick: in.Tick}, true
	}
	if code, ok := strings.CutPrefix(id, "KRX:"); ok && len(code) == 6 {
		in, _ := InstrumentOf(id)
		return backupMarket{id: id, code: code, quote: code, kind: backupNaverStock, loc: seoul, tick: in.Tick}, true
	}
	if code, ok := strings.CutPrefix(id, "TSE:"); ok && code != "" {
		in, _ := InstrumentOf(id)
		return backupMarket{id: id, code: code + ".T", quote: code + ".T", kind: backupNaverStock, loc: tokyo, tick: in.Tick}, true
	}
	switch id {
	case "CBOE:VIX":
		in, _ := InstrumentOf(id)
		return backupMarket{id: id, code: ".VIX", quote: ".VIX", kind: backupNaverIndex, loc: newYork, tick: in.Tick}, true
	case "TVC:NI225":
		in, _ := InstrumentOf(id)
		return backupMarket{id: id, code: ".N225", quote: ".N225", kind: backupNaverIndex, loc: tokyo, tick: in.Tick}, true
	}
	return backupMarket{}, false
}

// Has is whether a backup knows a market at all.
func (b Backup) Has(id string) bool { _, ok := backupMarketOf(id); return ok }

func (b Backup) client() *http.Client {
	if b.HTTP != nil {
		return b.HTTP
	}
	return http.DefaultClient
}

func (b Backup) every() time.Duration {
	if b.Every > 0 {
		return b.Every
	}
	return 10 * time.Second
}

// get asks a public endpoint with the headers its own site sends. Sina
// answers 403 without the Referer, and its K-lines are JSONP in GBK.
func (b Backup) get(ctx context.Context, u, ref string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", sinaUA)
	req.Header.Set("Accept", "*/*")
	if ref != "" {
		req.Header.Set("Referer", ref)
	}
	res, err := b.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("backup %s: %s %.200s", res.Request.URL.Host, res.Status, body)
	}
	return body, nil
}

// jsonpBody unwraps jsonp.php's "var _x=(...);" (with a leading script
// comment) into the JSON inside the parentheses.
func jsonpBody(body []byte) ([]byte, error) {
	s := strings.TrimSpace(string(body))
	if i := strings.Index(s, "*/"); i >= 0 {
		s = strings.TrimSpace(s[i+2:])
	}
	s = strings.TrimSpace(strings.TrimSuffix(s, ";"))
	if i := strings.Index(s, "("); i >= 0 && strings.HasSuffix(s, ")") {
		s = s[i+1 : len(s)-1]
	}
	if s == "" || s == "null" {
		return nil, fmt.Errorf("backup: empty answer %.200s", body)
	}
	return []byte(s), nil
}

func gbkText(body []byte) string {
	s, err := simplifiedchinese.GBK.NewDecoder().Bytes(body)
	if err != nil {
		return string(body)
	}
	return string(s)
}

func backupNum(s string) float64 {
	v, err := strconv.ParseFloat(strings.ReplaceAll(strings.TrimSpace(s), ",", ""), 64)
	if err != nil {
		return 0
	}
	return v
}

// Sina's US 前复权 factors: price_qfq = price * f + c, starting on the
// row's date (an ex-dividend or split day). Rows come newest first; keep
// them by time so a bar only sees adjustments that were in force then.
type sinaQfqFactor struct {
	t    int64
	f, c float64
}

type sinaQfqEntry struct {
	at      time.Time
	factors []sinaQfqFactor
	err     error
}

type sinaQfqCache struct {
	mu     sync.Mutex
	byCode map[string]sinaQfqEntry
}

func newSinaQfqCache() *sinaQfqCache {
	return &sinaQfqCache{byCode: map[string]sinaQfqEntry{}}
}

func (b *Backup) qfqCache() *sinaQfqCache {
	if b.qfq == nil {
		b.qfq = newSinaQfqCache()
	}
	return b.qfq
}

func (c *sinaQfqCache) get(ctx context.Context, b Backup, code string) ([]sinaQfqFactor, error) {
	c.mu.Lock()
	e, ok := c.byCode[code]
	ttl := 24 * time.Hour
	if e.err != nil {
		ttl = 10 * time.Minute
	}
	if ok && time.Since(e.at) < ttl {
		c.mu.Unlock()
		return e.factors, e.err
	}
	c.mu.Unlock()

	factors, err := b.fetchSinaQfq(ctx, code)
	c.mu.Lock()
	c.byCode[code] = sinaQfqEntry{at: time.Now(), factors: factors, err: err}
	c.mu.Unlock()
	return factors, err
}

func (b Backup) fetchSinaQfq(ctx context.Context, code string) ([]sinaQfqFactor, error) {
	u := sinaRef + "/us_stock/company/reinstatement/" + url.PathEscape(code) + "_qfq.js"
	body, err := b.get(ctx, u, sinaRef)
	if err != nil {
		return nil, err
	}
	return parseSinaQfq(body)
}

// parseSinaQfq unwraps Sina's `var AAPL_qfq= {...};` into its rows.
func parseSinaQfq(body []byte) ([]sinaQfqFactor, error) {
	s := strings.TrimSpace(string(body))
	i, j := strings.IndexByte(s, '{'), strings.LastIndexByte(s, '}')
	if i < 0 || j <= i {
		return nil, fmt.Errorf("bad qfq answer %.200s", body)
	}
	var r struct {
		Data []struct {
			D, F, C string
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(s[i:j+1]), &r); err != nil {
		return nil, fmt.Errorf("bad qfq answer: %w", err)
	}
	var factors []sinaQfqFactor
	for _, row := range r.Data {
		t, err := time.ParseInLocation("2006-01-02", row.D, newYork)
		if err != nil {
			continue
		}
		f, c := backupNum(row.F), backupNum(row.C)
		if f <= 0 || math.IsNaN(f) || math.IsInf(f, 0) || math.IsNaN(c) || math.IsInf(c, 0) {
			continue
		}
		factors = append(factors, sinaQfqFactor{t: t.UnixMilli(), f: f, c: c})
	}
	if len(factors) == 0 {
		return nil, fmt.Errorf("no qfq factors in %.200s", body)
	}
	slices.SortFunc(factors, func(a, b sinaQfqFactor) int { return cmp.Compare(a.t, b.t) })
	return factors, nil
}

// sinaQfqAt is the factor in force at t: the newest row on or before it,
// or the oldest row for dates before Sina's factor history begins.
func sinaQfqAt(factors []sinaQfqFactor, t int64) (float64, float64) {
	if len(factors) == 0 {
		return 1, 0
	}
	i := sort.Search(len(factors), func(i int) bool { return factors[i].t > t }) - 1
	if i < 0 {
		i = 0
	}
	return factors[i].f, factors[i].c
}

func applySinaQfq(bars []Bar, factors []sinaQfqFactor) {
	for i := range bars {
		f, c := sinaQfqAt(factors, bars[i].T)
		if f <= 0 || math.IsNaN(f) || math.IsInf(f, 0) || math.IsNaN(c) || math.IsInf(c, 0) {
			continue
		}
		bars[i].O, bars[i].H, bars[i].L, bars[i].C =
			bars[i].O*f+c, bars[i].H*f+c, bars[i].L*f+c, bars[i].C*f+c
	}
}

// looseNum reads a number Naver writes either as 338.32 or as "1,245,000".
type looseNum float64

func (n *looseNum) UnmarshalJSON(b []byte) error {
	s := strings.Trim(strings.TrimSpace(string(b)), `"`)
	*n = looseNum(backupNum(s))
	return nil
}

func (n looseNum) f() float64 { return float64(n) }

var sinaLine = regexp.MustCompile(`var hq_str_([^=]+)="(.*)";?`)

// sinaTicker reads one hq.sinajs.cn field list. A US stock carries its
// regular session's close at 26; a foreign future its previous settlement
// at 7; FX its previous close at 3, its last at 8 (or 1 for the dollar index).
func sinaTicker(id string, f []string) (Ticker, bool) {
	var price, prev float64
	switch {
	case len(f) >= 27: // gb_aapl: last, then the regular session's close
		price, prev = backupNum(f[1]), backupNum(f[26])
	case len(f) >= 17: // fx_seurusd: last at 8, previous close at 3
		price, prev = backupNum(f[8]), backupNum(f[3])
	case len(f) >= 12: // hf_NQ: last at 0, previous settlement at 7
		price, prev = backupNum(f[0]), backupNum(f[7])
	case len(f) >= 10: // DINIW: last at 1, previous close at 3
		price, prev = backupNum(f[1]), backupNum(f[3])
	default:
		return Ticker{}, false
	}
	if price <= 0 {
		return Ticker{}, false
	}
	return Ticker{Symbol: id, Open: prev, Last: price}, true
}

type naverQuote struct {
	ClosePrice    looseNum `json:"closePrice"`
	Compare       looseNum `json:"compareToPreviousClosePrice"`
	ReutersCode   string   `json:"reutersCode"`
	ItemCode      string   `json:"itemCode"`
	LocalTradedAt string   `json:"localTradedAt"`
}

func (q naverQuote) ticker(id string) (Ticker, bool) {
	price := q.ClosePrice.f()
	if price <= 0 {
		return Ticker{}, false
	}
	return Ticker{Symbol: id, Open: price - q.Compare.f(), Last: price}, true
}

// Quotes reads the prices of a batch of markets. One request covers all of
// a source's markets, as Yahoo's spark does.
func (b Backup) Quotes(ctx context.Context, ids []string) ([]Ticker, error) {
	var out []Ticker
	bySina := map[string]string{}
	byForeign := map[string]string{}
	byDomestic := map[string]string{}
	var indexes []backupMarket
	for _, id := range ids {
		m, ok := backupMarketOf(id)
		if !ok {
			continue
		}
		switch m.kind {
		case backupUS, backupFuture, backupFX:
			bySina[m.quote] = id
		case backupNaverStock:
			if strings.HasPrefix(m.id, "KRX:") {
				byDomestic[m.code] = id
			} else {
				byForeign[m.code] = id
			}
		case backupNaverIndex, backupCboe:
			indexes = append(indexes, m)
		}
	}
	if len(bySina) > 0 {
		codes := make([]string, 0, len(bySina))
		for code := range bySina {
			codes = append(codes, code)
		}
		sortStrings(codes)
		u := "https://hq.sinajs.cn/list=" + strings.Join(codes, ",")
		body, err := b.get(ctx, u, sinaRef)
		if err != nil {
			return nil, fmt.Errorf("sina quotes: %w", err)
		}
		for _, ln := range strings.Split(gbkText(body), "\n") {
			m := sinaLine.FindStringSubmatch(strings.TrimSpace(ln))
			if len(m) != 3 {
				continue
			}
			id, ok := bySina[m[1]]
			if !ok {
				continue
			}
			if t, ok := sinaTicker(id, strings.Split(m[2], ",")); ok {
				out = append(out, t)
			}
		}
	}
	for _, batch := range []struct {
		path string
		by   map[string]string
		key  func(naverQuote) string
	}{
		{"https://polling.finance.naver.com/api/realtime/worldstock/stock/", byForeign, func(q naverQuote) string { return q.ReutersCode }},
		{"https://polling.finance.naver.com/api/realtime/domestic/stock/", byDomestic, func(q naverQuote) string { return q.ItemCode }},
	} {
		if len(batch.by) == 0 {
			continue
		}
		codes := make([]string, 0, len(batch.by))
		for code := range batch.by {
			codes = append(codes, code)
		}
		sortStrings(codes)
		body, err := b.get(ctx, batch.path+strings.Join(codes, ","), naverRef)
		if err != nil {
			return nil, fmt.Errorf("naver quotes: %w", err)
		}
		var r struct {
			Datas []naverQuote `json:"datas"`
		}
		if err := json.Unmarshal(body, &r); err != nil {
			return nil, fmt.Errorf("naver quotes: %w", err)
		}
		for _, q := range r.Datas {
			id, ok := batch.by[batch.key(q)]
			if !ok {
				continue
			}
			if t, ok := q.ticker(id); ok {
				out = append(out, t)
			}
		}
	}
	for _, m := range indexes {
		u := "https://api.stock.naver.com/index/" + url.PathEscape(m.code) + "/basic"
		body, err := b.get(ctx, u, naverRef)
		if err != nil {
			return nil, fmt.Errorf("naver %s: %w", m.code, err)
		}
		var q naverQuote
		if err := json.Unmarshal(body, &q); err != nil {
			return nil, fmt.Errorf("naver %s: %w", m.code, err)
		}
		if t, ok := q.ticker(m.id); ok {
			out = append(out, t)
		}
	}
	slices.SortFunc(out, func(a, b Ticker) int { return cmp.Compare(a.Symbol, b.Symbol) })
	return out, nil
}

func sortStrings(s []string) { slices.Sort(s) }

// Watch polls the quotes when Yahoo's watch fails.
func (b Backup) Watch(ctx context.Context, symbols []string, fn func(Ticker)) error {
	var delay pollDelay
	for {
		got, err := b.Quotes(ctx, symbols)
		if err != nil {
			return err
		}
		for _, t := range got {
			fn(t)
		}
		if err := delay.wait(ctx, b.every()); err != nil {
			return err
		}
	}
}

// Stream asks for the last few bars again and again, as Yahoo's does, and
// sends over the ones that are new.
func (b Backup) Stream(ctx context.Context, symbol, interval string, fn func(bar Bar, closed bool, at int64)) error {
	var last int64
	var delay pollDelay
	for {
		got, err := b.Klines(ctx, symbol, interval, 0, 4)
		if err != nil {
			return err
		}
		for _, bar := range got {
			if bar.T > last {
				last = bar.T
				fn(bar, false, time.Now().UnixMilli())
			}
		}
		if err := delay.wait(ctx, b.every()); err != nil {
			return err
		}
	}
}

// Symbols reads the tick and name from Dela.ai's own market table: unlike
// Yahoo it needs no request, and it is what keeps the chart's price rounding
// the same after a switch.
func (b Backup) Symbols(ctx context.Context, names ...string) ([]Symbol, error) {
	var out []Symbol
	for _, n := range names {
		m, ok := backupMarketOf(n)
		if !ok {
			return nil, fmt.Errorf("backup: no market %q", n)
		}
		in, _ := InstrumentOf(n)
		desc := in.Name
		if desc == "" {
			desc = m.code
		}
		out = append(out, Symbol{Name: n, Base: m.code, Tick: m.tick, Desc: desc})
	}
	return out, nil
}

// Search finds US stocks by symbol or name in Naver's autocomplete. The
// Nasdaq list Dela.ai also reads gives the English and Chinese names.
func (b Backup) Search(ctx context.Context, query string) ([]Instrument, error) {
	u := "https://ac.stock.naver.com/ac?q=" + url.QueryEscape(query) + "&target=worldstock"
	body, err := b.get(ctx, u, naverRef)
	if err != nil {
		return nil, fmt.Errorf("backup search: %w", err)
	}
	var r struct {
		Items []struct {
			Code, Name, NationCode, Category string
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("backup search: %w", err)
	}
	var out []Instrument
	for _, it := range r.Items {
		if it.NationCode != "USA" || it.Category != "stock" || it.Code == "" || strings.ContainsAny(it.Code, ".=^") {
			continue
		}
		out = append(out, Instrument{ID: "US:" + it.Code, Code: it.Code, Ticker: it.Code, Tick: 0.01, Name: it.Name})
	}
	return out, nil
}

// Klines returns up to limit bars opening at or before end, oldest first.
// Sina has minutes of US stocks, the main futures and FX, Naver has minutes
// of Korean stocks and days of the others; weeks and months are built from
// days the way Yahoo's calendar grouping builds them.
func (b Backup) Klines(ctx context.Context, symbol, interval string, end int64, limit int) ([]Bar, error) {
	m, ok := backupMarketOf(symbol)
	if !ok {
		return nil, fmt.Errorf("backup: no market %q", symbol)
	}
	iv, ok := ParseInterval(interval)
	if !ok {
		return nil, fmt.Errorf("backup: no %s bars", interval)
	}
	var bars []Bar
	var base string
	var err error
	switch m.kind {
	case backupUS:
		if iv.Intraday() {
			base, bars, err = b.sinaUSMinutes(ctx, m, iv)
		} else {
			base = "1d"
			bars, err = b.sinaUSDays(ctx, m)
		}
	case backupFuture:
		if iv.Intraday() {
			base, bars, err = b.sinaFutureMinutes(ctx, m, iv)
		} else {
			base = "1d"
			bars, err = b.sinaFutureDays(ctx, m)
		}
	case backupFX:
		if iv.Intraday() {
			base, bars, err = b.sinaFXMinutes(ctx, m, iv)
		} else {
			base = "1d"
			bars, err = b.sinaFXDays(ctx, m)
		}
	case backupNaverStock, backupNaverIndex:
		switch {
		case iv.Intraday() && m.kind == backupNaverStock && strings.HasPrefix(m.id, "KRX:"):
			base, bars, err = b.naverKorean(ctx, m, iv)
		case m.id == "CBOE:VIX": // Naver's index chart first, Cboe's CSV if it is down
			base = "1d"
			bars, err = b.naverDays(ctx, m)
			if err != nil || len(bars) == 0 {
				bars, err = b.cboeDays(ctx, m)
			}
		default:
			base = "1d"
			bars, err = b.naverDays(ctx, m)
		}
	case backupCboe:
		base = "1d"
		bars, err = b.cboeDays(ctx, m)
	}
	if err != nil {
		return nil, fmt.Errorf("backup %s: %w", m.id, err)
	}
	if len(bars) == 0 {
		return nil, nil
	}
	grouped, err := backupGroup(bars, iv, base, m.loc)
	if err != nil {
		return nil, fmt.Errorf("backup %s: %w", m.id, err)
	}
	if end > 0 {
		grouped = slices.DeleteFunc(grouped, func(b Bar) bool { return b.T > end })
	}
	return grouped[max(len(grouped)-limit, 0):], nil
}

// backupGroup turns a source's own bars into iv's. Intraday bars are bucketed
// by their clock; days into weeks and months by calendar, weekdays only, as
// Dela.ai does for every listed market.
func backupGroup(bars []Bar, iv Interval, base string, loc *time.Location) ([]Bar, error) {
	slices.SortFunc(bars, func(a, b Bar) int { return cmp.Compare(a.T, b.T) })
	if !iv.Intraday() {
		if iv.N == 1 {
			return bars, nil
		}
		var out []Bar
		for _, b := range bars {
			k := iv.bucket(b.T+12*3_600_000, loc, true)
			if n := len(out); n > 0 && out[n-1].T == k {
				out[n-1] = joinBar(out[n-1], b)
				continue
			}
			b.T = k
			out = append(out, b)
		}
		return out, nil
	}
	g, _, err := groupingOf(iv.Key(), []string{base}, loc)
	if err != nil {
		return nil, fmt.Errorf("cannot make %s bars from %s: %w", iv.Key(), base, err)
	}
	return g.group(bars), nil
}

// backupBase picks the longest of a source's native minutes that divides iv.
// Without it a 45-minute chart would be made of 5-minute bars, and an 8-hour
// one of the hour's.
func backupBase(iv Interval, choices ...int64) (int64, bool) {
	for _, ms := range choices {
		if iv.Ms()%ms == 0 {
			return ms, true
		}
	}
	return 0, false
}

func backupKey(ms int64) string {
	if ms >= 3_600_000 {
		return strconv.FormatInt(ms/3_600_000, 10) + "h"
	}
	return strconv.FormatInt(ms/60_000, 10) + "m"
}

type sinaRow struct {
	D string `json:"d"`
	O string `json:"o"`
	H string `json:"h"`
	L string `json:"l"`
	C string `json:"c"`
	V string `json:"v"`
}

func (r sinaRow) bar(t int64) (Bar, bool) {
	o, h, l, c := backupNum(r.O), backupNum(r.H), backupNum(r.L), backupNum(r.C)
	if o <= 0 || h <= 0 || l <= 0 || c <= 0 {
		return Bar{}, false
	}
	return Bar{T: t, O: o, H: h, L: l, C: c, V: backupNum(r.V)}, true
}

func (b Backup) sinaRows(ctx context.Context, u string) ([]sinaRow, error) {
	body, err := b.get(ctx, u, sinaRef)
	if err != nil {
		return nil, err
	}
	raw, err := jsonpBody(body)
	if err != nil {
		return nil, err
	}
	var rows []sinaRow
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("bad rows: %w", err)
	}
	return rows, nil
}

func (b Backup) sinaUSMinutes(ctx context.Context, m backupMarket, iv Interval) (string, []Bar, error) {
	ms, ok := backupBase(iv, 3_600_000, 1_800_000, 900_000, 300_000, 60_000)
	if !ok {
		return "", nil, fmt.Errorf("no %s bars", iv.Key())
	}
	minutes := int(ms / 60_000)
	u := "https://stock.finance.sina.com.cn/usstock/api/jsonp.php/var%20_x=/US_MinKService.getMinK?symbol=" +
		url.QueryEscape(m.code) + "&type=" + strconv.Itoa(minutes)
	rows, err := b.sinaRows(ctx, u)
	if err != nil {
		return "", nil, err
	}
	// Recent minutes are put on the same 前复权 basis as the daily chart.
	// If Sina's factor list is unavailable, keep its raw bars rather than
	// leaving the chart empty.
	factors, _ := b.qfqCache().get(ctx, b, m.code)
	var bars []Bar
	for _, r := range rows {
		t, err := time.ParseInLocation("2006-01-02 15:04:05", r.D, newYork)
		if err != nil {
			continue // Sina stamps a minute bar at its end
		}
		if bar, ok := r.bar(t.Add(-time.Duration(minutes) * time.Minute).UnixMilli()); ok {
			bars = append(bars, bar)
		}
	}
	applySinaQfq(bars, factors)
	return backupKey(ms), bars, nil
}

func (b Backup) sinaUSDays(ctx context.Context, m backupMarket) ([]Bar, error) {
	u := "https://stock.finance.sina.com.cn/usstock/api/jsonp.php/var%20_x=/US_MinKService.getDailyK?symbol=" +
		url.QueryEscape(m.code) + "&_=1"
	rows, err := b.sinaRows(ctx, u)
	if err != nil {
		return nil, err
	}
	bars := sinaDaily(rows, newYork)
	factors, _ := b.qfqCache().get(ctx, b, m.code) // 前复权, as Eastmoney's fqt=1 and Yahoo's adjclose
	applySinaQfq(bars, factors)
	return bars, nil
}

func (b Backup) sinaFutureMinutes(ctx context.Context, m backupMarket, iv Interval) (string, []Bar, error) {
	ms, ok := backupBase(iv, 3_600_000, 900_000, 300_000)
	if !ok {
		return "", nil, fmt.Errorf("no %s bars", iv.Key())
	}
	minutes := int(ms / 60_000)
	u := "https://gu.sina.cn/ft/api/jsonp.php/var%20_x=/GlobalService.getMink?symbol=" +
		url.QueryEscape(m.code) + "&type=" + strconv.Itoa(minutes)
	rows, err := b.sinaRows(ctx, u)
	if err != nil {
		return "", nil, err
	}
	var bars []Bar
	for _, r := range rows {
		// Sina stamps global futures in Beijing time, at the bar's end.
		t, err := time.ParseInLocation("2006-01-02 15:04:05", r.D, shanghai)
		if err != nil {
			continue
		}
		if bar, ok := r.bar(t.Add(-time.Duration(minutes) * time.Minute).UnixMilli()); ok {
			bars = append(bars, bar)
		}
	}
	return backupKey(ms), bars, nil
}

func (b Backup) sinaFutureDays(ctx context.Context, m backupMarket) ([]Bar, error) {
	u := "https://stock2.finance.sina.com.cn/futures/api/jsonp.php/var%20_x=/GlobalFuturesService.getGlobalFuturesDailyKLine?symbol=" +
		url.QueryEscape(m.code) + "&_=1"
	body, err := b.get(ctx, u, sinaRef)
	if err != nil {
		return nil, err
	}
	raw, err := jsonpBody(body)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Date, Open, High, Low, Close, Volume string
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	var bars []Bar
	for _, r := range rows {
		t, err := time.ParseInLocation("2006-01-02", r.Date, newYork)
		if err != nil {
			continue
		}
		if bar, ok := (sinaRow{O: r.Open, H: r.High, L: r.Low, C: r.Close, V: r.Volume}).bar(t.UnixMilli()); ok {
			bars = append(bars, bar)
		}
	}
	return bars, nil
}

func (b Backup) sinaFXMinutes(ctx context.Context, m backupMarket, iv Interval) (string, []Bar, error) {
	ms, ok := backupBase(iv, 3_600_000, 900_000, 300_000)
	if !ok {
		return "", nil, fmt.Errorf("no %s bars", iv.Key())
	}
	minutes := int(ms / 60_000)
	u := "https://vip.stock.finance.sina.com.cn/forex/api/jsonp.php/var%20_x=/NewForexService.getMinKline?symbol=" +
		url.QueryEscape(m.code) + "&scale=" + strconv.Itoa(minutes) + "&datalen=1000"
	rows, err := b.sinaRows(ctx, u)
	if err != nil {
		return "", nil, err
	}
	var bars []Bar
	for _, r := range rows {
		// The forex service stamps Beijing time, too. Its row has no
		// volume; o, l, h, c are in that order.
		t, err := time.ParseInLocation("2006-01-02 15:04:05", r.D, shanghai)
		if err != nil {
			continue
		}
		bar := Bar{T: t.Add(-time.Duration(minutes) * time.Minute).UnixMilli(),
			O: backupNum(r.O), H: backupNum(r.H), L: backupNum(r.L), C: backupNum(r.C)}
		if bar.O > 0 && bar.C > 0 {
			bars = append(bars, bar)
		}
	}
	return backupKey(ms), bars, nil
}

func (b Backup) sinaFXDays(ctx context.Context, m backupMarket) ([]Bar, error) {
	u := "https://vip.stock.finance.sina.com.cn/forex/api/jsonp.php/var%20_x=/NewForexService.getDayKLine?symbol=" +
		url.QueryEscape(m.code) + "&_=1"
	body, err := b.get(ctx, u, sinaRef)
	if err != nil {
		return nil, err
	}
	start, end := strings.Index(string(body), `("`), strings.LastIndex(string(body), `")`)
	if start < 0 || end <= start {
		return nil, fmt.Errorf("bad day lines %.100s", body)
	}
	// "date,open,low,high,close," separated by |.
	var bars []Bar
	for _, row := range strings.Split(string(body[start+2:end]), "|") {
		f := strings.Split(strings.Trim(strings.TrimSpace(row), ","), ",")
		if len(f) < 5 {
			continue
		}
		t, err := time.ParseInLocation("2006-01-02", f[0], london) // Yahoo's FX days open at midnight London
		if err != nil {
			continue
		}
		bar := Bar{T: t.UnixMilli(), O: backupNum(f[1]), L: backupNum(f[2]), H: backupNum(f[3]), C: backupNum(f[4])}
		if bar.O > 0 && bar.C > 0 {
			bars = append(bars, bar)
		}
	}
	return bars, nil
}

func sinaDaily(rows []sinaRow, loc *time.Location) []Bar {
	var bars []Bar
	for _, r := range rows {
		t, err := time.ParseInLocation("2006-01-02", r.D, loc)
		if err != nil {
			continue
		}
		if bar, ok := r.bar(t.UnixMilli()); ok {
			bars = append(bars, bar)
		}
	}
	return bars
}

type naverBar struct {
	LocalDate, LocalDateTime string
	Open, High, Low, Close   looseNum
	Volume                   looseNum
}

func (r *naverBar) UnmarshalJSON(b []byte) error {
	var v struct {
		LocalDate     string   `json:"localDate"`
		LocalDateTime string   `json:"localDateTime"`
		Open          looseNum `json:"openPrice"`
		High          looseNum `json:"highPrice"`
		Low           looseNum `json:"lowPrice"`
		Close         looseNum `json:"closePrice"`
		Current       looseNum `json:"currentPrice"` // a domestic minute bar's close
		Volume        looseNum `json:"accumulatedTradingVolume"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*r = naverBar{LocalDate: v.LocalDate, LocalDateTime: v.LocalDateTime,
		Open: v.Open, High: v.High, Low: v.Low, Close: cmp.Or(v.Close, v.Current), Volume: v.Volume}
	return nil
}

func (r naverBar) open(loc *time.Location, minute bool) (Bar, bool) {
	var t time.Time
	var err error
	if minute {
		t, err = time.ParseInLocation("20060102150405", r.LocalDateTime, loc)
	} else {
		t, err = time.ParseInLocation("20060102", r.LocalDate, loc)
	}
	if err != nil {
		return Bar{}, false
	}
	o, h, l, c, v := r.Open.f(), r.High.f(), r.Low.f(), r.Close.f(), r.Volume.f()
	if o <= 0 || c <= 0 {
		return Bar{}, false
	}
	return Bar{T: t.UnixMilli(), O: o, H: h, L: l, C: c, V: v}, true
}

// naverDays reads day bars from the foreign or the foreign-index chart. The
// Nikkei and the individual stocks Dela.ai takes from Yahoo are all there.
func (b Backup) naverDays(ctx context.Context, m backupMarket) ([]Bar, error) {
	path, layout := "foreign/item", "20060102"
	switch {
	case m.kind == backupNaverIndex:
		path = "foreign/index"
	case strings.HasPrefix(m.id, "KRX:"):
		path, layout = "domestic/item", "200601021504"
	}
	now := time.Now().In(m.loc)
	from, to := now.AddDate(-3, 0, 0).Format("20060102"), now.AddDate(0, 0, 1).Format("20060102")
	if layout == "200601021504" {
		from, to = from+"0000", to+"2359"
	}
	u := fmt.Sprintf("https://api.stock.naver.com/chart/%s/%s/day?startDateTime=%s&endDateTime=%s",
		path, url.PathEscape(m.code), from, to)
	body, err := b.get(ctx, u, naverRef)
	if err != nil {
		return nil, err
	}
	var rows []naverBar
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, err
	}
	var bars []Bar
	for _, r := range rows {
		if bar, ok := r.open(m.loc, false); ok {
			bars = append(bars, bar)
		}
	}
	return bars, nil
}

// naverKorean reads a Korean stock's bars; Naver keeps about six days of
// minutes and years of days for its own market.
func (b Backup) naverKorean(ctx context.Context, m backupMarket, iv Interval) (string, []Bar, error) {
	ms, ok := backupBase(iv, 3_600_000, 900_000, 300_000, 60_000)
	if !ok {
		return "", nil, fmt.Errorf("no %s bars", iv.Key())
	}
	tf := map[int64]string{3_600_000: "minute60", 900_000: "minute15", 300_000: "minute5", 60_000: "minute"}[ms]
	now := time.Now().In(seoul)
	from := now.AddDate(0, 0, -12)
	u := fmt.Sprintf("https://api.stock.naver.com/chart/domestic/item/%s/%s?startDateTime=%s&endDateTime=%s",
		url.PathEscape(m.code), tf, from.Format("200601021504"), now.AddDate(0, 0, 1).Format("200601021504"))
	body, err := b.get(ctx, u, naverRef)
	if err != nil {
		return "", nil, err
	}
	var rows []naverBar
	if err := json.Unmarshal(body, &rows); err != nil {
		return "", nil, err
	}
	var bars []Bar
	for _, r := range rows {
		if bar, ok := r.open(seoul, true); ok {
			bars = append(bars, bar)
		}
	}
	return backupKey(ms), bars, nil
}

// cboeDays reads the VIX's public daily CSV, the backup SnowView uses when
// its delayed quote endpoint is closed.
func (b Backup) cboeDays(ctx context.Context, m backupMarket) ([]Bar, error) {
	u := "https://cdn.cboe.com/api/global/us_indices/daily_prices/" + url.PathEscape(m.code) + "_History.csv"
	body, err := b.get(ctx, u, "https://www.cboe.com/")
	if err != nil {
		return nil, err
	}
	rows, err := csv.NewReader(strings.NewReader(string(body))).ReadAll()
	if err != nil {
		return nil, err
	}
	var bars []Bar
	for _, r := range rows[1:] {
		if len(r) < 5 {
			continue
		}
		t, err := time.ParseInLocation("01/02/2006", r[0], newYork)
		if err != nil {
			continue
		}
		o, h, l, c := backupNum(r[1]), backupNum(r[2]), backupNum(r[3]), backupNum(r[4])
		if o > 0 && c > 0 {
			bars = append(bars, Bar{T: t.UnixMilli(), O: o, H: h, L: l, C: c})
		}
	}
	return bars, nil
}
