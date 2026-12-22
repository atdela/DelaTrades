package market

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Exness reads Exness's Trading API: the account's instruments, candle
// history and the ticks websocket. Markets are named "Exness:EURUSD" for the
// account's "EURUSD". Bars use bid prices; a bar's volume is the volume the
// account's candles report.
//
// The API key and the 128-character hex private key are the user's, kept in
// the settings. The account ID selects the account, and the Gateway is used
// only to discover that account's Access Point; every other request goes to
// the Access Point. Tests can set Gateway and AccessPoint to a local server.
type Exness struct {
	HTTP *http.Client

	APIKey  string
	Secret  string // 128 hex characters, or an unencrypted PKCS#8 PEM
	Account string
	Demo    bool          // kept for the settings; the API key/account decide the venue
	Every   time.Duration // bar polling where the stream is not; 0 for 2 seconds

	Gateway     string // discovery host; https://api.exness.com by default
	AccessPoint string // override for tests; otherwise discovered and cached
	Base        string // access-point override; Base is preferred over AccessPoint
	StreamBase  string

	mu            sync.Mutex
	cachedPoint   string
	cachedPointAt time.Time
	cachedGateway string
}

const (
	exnessPrefix = "Exness:"

	// DefaultExnessGateway is the Gateway used when the account does not
	// choose one. It is the documented default and works for accounts that
	// resolve it; Key Management may show a different host for some.
	DefaultExnessGateway = "https://api.exness.com"
	exnessGateway        = DefaultExnessGateway
)

var exnessLengths = []string{"1m", "5m", "15m", "30m", "1h", "4h", "1d", "1w", "1M"}

var exnessTimeframes = map[string]string{
	"1m": "M1", "5m": "M5", "15m": "M15", "30m": "M30",
	"1h": "H1", "4h": "H4", "1d": "D1", "1w": "W1", "1M": "MN",
}

var exnessPeriods = map[string]int64{
	"1m": 60_000, "5m": 300_000, "15m": 900_000, "30m": 1_800_000,
	"1h": 3_600_000, "4h": 14_400_000, "1d": 86_400_000,
	"1w": 604_800_000, "1M": 2_592_000_000, // a month is grouped, not sampled 1:1
}

// exnessWindowBars is the widest range Exness accepts in one candle request:
// about a thousand periods. Asking a whole window lets a session-based
// symbol fill a short first page with older bars instead of stopping early.
const exnessWindowBars = 1000

// exnessPageWindow caps a one-request window. Exness answers HTTP 500 to a
// 1000-month request, whose range reaches back before its history; 400
// months still fills any page and keeps the request inside its data.
func exnessPageWindow(tf string, window int64) int64 {
	if tf == "MN" && window > 400 {
		return 400
	}
	return window
}

// IsExness is whether Dela.ai's name for a market is one of Exness's:
// "Exness:EURUSD".
func IsExness(id string) bool { return strings.HasPrefix(id, exnessPrefix) }

// CanonicalSymbol returns the single stored form of an Exness market. It
// repairs a name that already carries the prefix or a leading colon, so an old
// watchlist entry cannot stay keyed as Exness::XAUUSD while quotes arrive
// under Exness:XAUUSD.
func CanonicalSymbol(id string) string {
	lower := strings.ToLower(id)
	if !strings.HasPrefix(lower, "exness:") && !strings.HasPrefix(id, ":") {
		return id
	}
	code, err := exnessCode(id)
	if err != nil {
		return id
	}
	return ExnessName(code)
}

// ExnessName is the market's name as Dela.ai writes it. It tolerates a code
// that already carries the prefix or a stray leading colon, so one symbol is
// never stored as Exness::XAUUSD.
func ExnessName(code string) string { return exnessPrefix + normalizeExnessCode(code) }

func normalizeExnessCode(code string) string {
	code = strings.ToUpper(strings.TrimSpace(code))
	code = strings.TrimPrefix(code, "EXNESS:")
	code = strings.TrimPrefix(code, ":")
	return strings.TrimSpace(code)
}

// exnessCode is the account's instrument code for an Dela.ai name.
func exnessCode(id string) (string, error) {
	code := normalizeExnessCode(id)
	if code == "" {
		return "", fmt.Errorf("exness: no market %q", id)
	}
	return code, nil
}

// base returns the Access Point, or the Gateway when no Access Point was
// discovered yet.
func (e *Exness) base() string {
	if e.Base != "" {
		return e.Base
	}
	if point := e.discoveredPoint(); point != "" {
		return point
	}
	if e.Gateway != "" {
		return e.Gateway
	}
	return exnessGateway
}

func (e *Exness) streamBase() string {
	if e.StreamBase != "" {
		return e.StreamBase
	}
	return e.base()
}

func (e *Exness) discoveredPoint() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cachedPoint
}

func (e *Exness) setPoint(point string) {
	e.mu.Lock()
	e.cachedPoint = point
	e.cachedPointAt = time.Now()
	e.mu.Unlock()
}

// ResetDiscovery clears a previously discovered Access Point and any direct
// base, so changing the account or gateway cannot reuse the old host.
func (e *Exness) ResetDiscovery() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.Base = ""
	e.AccessPoint = ""
	e.cachedPoint = ""
	e.cachedPointAt = time.Time{}
}

func (e *Exness) every(defaults time.Duration) time.Duration {
	if e.Every != 0 {
		return e.Every
	}
	return defaults
}

func (e *Exness) http() *http.Client {
	if e.HTTP != nil {
		return e.HTTP
	}
	return &http.Client{Timeout: 20 * time.Second}
}

// pemDecode is a tiny PKCS#8 PEM reader; crypto/x509 would need the whole
// key parsed and only its seed is used here.
func pemDecode(pem string) (*pemBlock, error) {
	const head = "-----BEGIN PRIVATE KEY-----"
	const tail = "-----END PRIVATE KEY-----"
	i := strings.Index(pem, head)
	if i < 0 {
		return nil, fmt.Errorf("no PEM header")
	}
	i += len(head)
	j := strings.Index(pem[i:], tail)
	if j < 0 {
		return nil, fmt.Errorf("no PEM footer")
	}
	raw := strings.NewReplacer("\r", "", "\n", "", " ", "").Replace(pem[i : i+j])
	data, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, err
	}
	return &pemBlock{Bytes: data}, nil
}

type pemBlock struct{ Bytes []byte }

// exnessHeaders builds the EXN headers for one request. The payload is
// serialized once, its exact bytes are signed, and the same bytes are sent
// in EXN-DATA; the test vector depends on that order.
type exnessHeaders struct {
	apiKey, secret string
}

func (h exnessHeaders) sign(method, path string, body []byte, idempotency string) (http.Header, error) {
	timestamp := time.Now().UnixMilli()
	payload, err := json.Marshal(struct {
		APIKey         string `json:"api_key"`
		IdempotencyKey string `json:"idempotency_key"`
		Timestamp      int64  `json:"timestamp"`
		SignVersion    int    `json:"sign_version"`
		Method         string `json:"method"`
		Path           string `json:"path"`
		BodyHash       string `json:"body_hash"`
	}{h.apiKey, idempotency, timestamp, 1, method, path, base64.RawURLEncoding.EncodeToString(sha256Sum(body))})
	if err != nil {
		return nil, err
	}
	seed, err := exnessSeed(h.secret)
	if err != nil {
		return nil, err
	}
	private := ed25519.NewKeyFromSeed(seed)
	sig := ed25519.Sign(private, payload)
	header := http.Header{}
	header.Set("EXN-API-KEY", h.apiKey)
	header.Set("EXN-IDEMPOTENCY-KEY", idempotency)
	header.Set("EXN-TIMESTAMP", strconv.FormatInt(timestamp, 10))
	header.Set("EXN-SIGN-VERSION", "1")
	header.Set("EXN-DATA", base64.RawURLEncoding.EncodeToString(payload))
	header.Set("EXN-SIGN", base64.RawURLEncoding.EncodeToString(sig))
	return header, nil
}

func exnessSeed(secret string) ([]byte, error) {
	key := strings.TrimSpace(secret)
	if key == "" {
		return nil, fmt.Errorf("exness: no private key")
	}
	if strings.HasPrefix(key, "-----BEGIN") {
		block, err := pemDecode(key)
		if err != nil || len(block.Bytes) < 32 {
			return nil, fmt.Errorf("exness: private key is not an Ed25519 key")
		}
		return block.Bytes[len(block.Bytes)-32:], nil
	}
	raw, err := hex.DecodeString(key)
	if err != nil || len(raw) != 64 {
		return nil, fmt.Errorf("exness: private key must be 128 hex characters or an Ed25519 PEM")
	}
	return raw[:32], nil
}

func sha256Sum(b []byte) []byte {
	sum := sha256.Sum256(b)
	return sum[:]
}

func (e *Exness) signedRequest(ctx context.Context, method, path string, q url.Values, body any, idempotency string) ([]byte, error) {
	if strings.TrimSpace(e.APIKey) == "" || strings.TrimSpace(e.Secret) == "" || strings.TrimSpace(e.Account) == "" {
		return nil, fmt.Errorf("exness: API key, private key and account ID are required in the settings")
	}
	if q != nil {
		path += "?" + q.Encode()
	}
	host := e.base()
	if method == http.MethodGet && strings.HasPrefix(path, "/v1/trading/access-point") && e.AccessPoint == "" && e.Base == "" {
		// discovery is the only call that goes to the Gateway
		host = e.gateway()
	}
	const maxAttempts = 3
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		var raw []byte
		if body != nil {
			var err error
			raw, err = json.Marshal(body)
			if err != nil {
				return nil, err
			}
		}
		h, err := (exnessHeaders{apiKey: e.APIKey, secret: e.Secret}).sign(method, path, raw, idempotency)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, method, host+path, bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		for k, vs := range h {
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := e.http().Do(req)
		if err != nil {
			lastErr = err
			if attempt == maxAttempts {
				return nil, fmt.Errorf("exness %s %s: %w", method, path, err)
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(1<<(attempt-1)) * time.Second):
			}
			continue
		}
		b, readErr := io.ReadAll(io.LimitReader(res.Body, 4<<20))
		res.Body.Close()
		if readErr != nil {
			lastErr = readErr
			if attempt == maxAttempts {
				return nil, readErr
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(1<<(attempt-1)) * time.Second):
			}
			continue
		}
		if res.StatusCode >= 200 && res.StatusCode < 300 {
			return b, nil
		}
		lastErr = newExnessError(res.StatusCode, b)
		retryable := res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500
		if !retryable || attempt == maxAttempts {
			return nil, lastErr
		}
		wait := time.Duration(1<<(attempt-1)) * time.Second
		if retryAfter := res.Header.Get("Retry-After"); retryAfter != "" {
			if secs, err := strconv.Atoi(retryAfter); err == nil && secs > 0 {
				wait = time.Duration(secs) * time.Second
				if wait > 5*time.Second {
					wait = 5 * time.Second
				}
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
	if lastErr == nil {
		lastErr = errors.New("exness: request failed")
	}
	return nil, lastErr
}

func (e *Exness) gateway() string {
	if e.Gateway != "" {
		return e.Gateway
	}
	return exnessGateway
}

// accessPoint resolves and caches the account's Access Point. Discovery is
// rate limited, so it is done once per process (or per test override).
func (e *Exness) accessPoint(ctx context.Context) (string, error) {
	if e.Base != "" {
		return e.Base, nil
	}
	if e.AccessPoint != "" {
		return e.AccessPoint, nil
	}
	e.mu.Lock()
	if e.cachedPoint != "" && time.Since(e.cachedPointAt) < time.Hour {
		point := e.cachedPoint
		e.mu.Unlock()
		return point, nil
	}
	e.mu.Unlock()

	q := url.Values{"account_id": {e.Account}}
	body, err := e.signedRequest(ctx, http.MethodGet, "/v1/trading/access-point", q, nil, "")
	if err != nil {
		return "", err
	}
	var r struct {
		AccessPoint string `json:"access_point"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return "", err
	}
	if strings.TrimSpace(r.AccessPoint) == "" {
		return "", fmt.Errorf("exness: response has no access_point")
	}
	e.setPoint(r.AccessPoint)
	return r.AccessPoint, nil
}

type exnessError struct {
	Status int
	Code   string
	Msg    string
}

func (e *exnessError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("exness HTTP %d %s: %s", e.Status, e.Code, e.Msg)
	}
	return fmt.Sprintf("exness HTTP %d: %s", e.Status, e.Msg)
}

func newExnessError(status int, body []byte) error {
	var r struct {
		Code         json.RawMessage `json:"code"`
		ErrorCode    json.RawMessage `json:"error_code"`
		ErrorMessage string          `json:"error_message"`
		Message      string          `json:"message"`
	}
	_ = json.Unmarshal(body, &r)
	code := ""
	if len(r.Code) > 0 {
		_ = json.Unmarshal(r.Code, &code)
	}
	if code == "" && len(r.ErrorCode) > 0 {
		_ = json.Unmarshal(r.ErrorCode, &code)
	}
	msg := r.ErrorMessage
	if msg == "" {
		msg = r.Message
	}
	if msg == "" {
		msg = strings.TrimSpace(string(body))
		if len(msg) > 300 {
			msg = msg[:300]
		}
	}
	return &exnessError{Status: status, Code: code, Msg: msg}
}

// Klines returns up to limit bars opening at or before end, oldest first.
func (e *Exness) Klines(ctx context.Context, symbol, interval string, end int64, limit int) ([]Bar, error) {
	if limit <= 0 {
		return nil, nil
	}
	if g, ok, err := groupingOf(interval, exnessLengths, london); err != nil || ok {
		if err != nil {
			return nil, err
		}
		return g.klines(ctx, e, symbol, end, limit, 1000)
	}
	code, err := exnessCode(symbol)
	if err != nil {
		return nil, err
	}
	tf, ok := exnessTimeframes[interval]
	if !ok {
		return nil, fmt.Errorf("exness: no %s bars", interval)
	}
	period := exnessPeriods[interval]
	bars, err := e.candles(ctx, code, tf, period, end, limit)
	if err != nil {
		return nil, err
	}
	// A short first page is not the start of the data: XAUUSD trades about
	// fifteen hours a day, so three hundred bars do not fit in three hundred
	// periods and the page stops early with older history still available.
	// Ask a full window and keep the newest bars instead.
	if end == 0 && len(bars) > 0 && len(bars) < limit && limit < exnessWindowBars {
		if wide, werr := e.candlesWindow(ctx, code, tf, period, exnessPageWindow(tf, exnessWindowBars)); werr == nil && len(wide) > 0 {
			return wide[max(len(wide)-limit, 0):], nil
		}
	}
	return bars[max(len(bars)-limit, 0):], nil
}

func (e *Exness) candles(ctx context.Context, code, tf string, period int64, end int64, count int) ([]Bar, error) {
	q := url.Values{
		"instrument": {code},
		"timeframe":  {tf},
		"price_type": {"bid"},
	}
	if end > 0 {
		window := int64(count)
		if tf == "MN" && window > 400 {
			// Exness answers HTTP 500 to a 1000-month request: the range
			// reaches back before its history and the monthly bars are not
			// worth the extra request. 400 months still fills any page.
			window = 400
		}
		start := time.UnixMilli(end).Add(-time.Duration(window-1) * time.Duration(period) * time.Millisecond)
		endAt := time.UnixMilli(end).Add(time.Duration(period) * time.Millisecond)
		from, to := start.UnixMilli(), endAt.UnixMilli()
		q.Set("from", time.UnixMilli(from).UTC().Format(time.RFC3339Nano))
		q.Set("to", time.UnixMilli(to).UTC().Format(time.RFC3339Nano))
	} else {
		// Exness accepts count with from; it rejected count alone with
		// REQUEST_INVALID_PARAMETERS on the live demo account.
		from := time.Now().UTC().Add(-time.Duration(int64(count)*period+period) * time.Millisecond)
		q.Set("from", from.Format(time.RFC3339Nano))
		q.Set("count", strconv.Itoa(count))
	}
	return e.candlesQuery(ctx, code, tf, q)
}

// candlesQuery signs and sends a candle request built by candles, and parses
// the answer.
func (e *Exness) candlesQuery(ctx context.Context, code, tf string, q url.Values) ([]Bar, error) {
	point, err := e.accessPoint(ctx)
	if err != nil {
		return nil, err
	}
	path := "/v1/market-data/accounts/" + url.PathEscape(e.Account) + "/candles"
	body, err := e.signedRequest(ctx, http.MethodGet, path, q, nil, "")
	if err != nil {
		return nil, fmt.Errorf("exness %s %s: %w", code, tf, err)
	}
	_ = point
	return parseExnessCandles(body)
}

// candlesWindow asks for the most recent window periods, ending now, and
// returns every bar in it. Klines uses it to fill a first page that would
// otherwise be short because the instrument trades only part of each day.
func (e *Exness) candlesWindow(ctx context.Context, code, tf string, period, window int64) ([]Bar, error) {
	now := time.Now().UTC()
	q := url.Values{
		"instrument": {code},
		"timeframe":  {tf},
		"price_type": {"bid"},
	}
	q.Set("from", now.Add(-time.Duration(window-1)*time.Duration(period)*time.Millisecond).Format(time.RFC3339Nano))
	q.Set("to", now.Add(time.Duration(period)*time.Millisecond).Format(time.RFC3339Nano))
	return e.candlesQuery(ctx, code, tf, q)
}

type exnessCandle struct {
	Time   string      `json:"time"`
	Open   float64     `json:"open"`
	High   float64     `json:"high"`
	Low    float64     `json:"low"`
	Close  float64     `json:"close"`
	Volume float64     `json:"volume"`
	Bid    *exnessOHLC `json:"bid"`
	Ask    *exnessOHLC `json:"ask"`
}

type exnessOHLC struct {
	O float64 `json:"open"`
	H float64 `json:"high"`
	L float64 `json:"low"`
	C float64 `json:"close"`
}

func parseExnessCandles(body []byte) ([]Bar, error) {
	var r struct {
		Candles []exnessCandle `json:"candles"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, err
	}
	out := make([]Bar, 0, len(r.Candles))
	for _, c := range r.Candles {
		p := c
		if c.Bid != nil && (c.Bid.O != 0 || c.Bid.H != 0 || c.Bid.L != 0 || c.Bid.C != 0) {
			p.Open, p.High, p.Low, p.Close = c.Bid.O, c.Bid.H, c.Bid.L, c.Bid.C
		}
		t, err := time.Parse(time.RFC3339Nano, c.Time)
		if err != nil {
			return nil, fmt.Errorf("exness candle time %q: %w", c.Time, err)
		}
		out = append(out, Bar{T: t.UnixMilli(), O: p.Open, H: p.High, L: p.Low, C: p.Close, V: c.Volume})
	}
	sortBars(out)
	return out, nil
}

func sortBars(bars []Bar) {
	for i := 1; i < len(bars); i++ {
		for j := i; j > 0 && bars[j].T < bars[j-1].T; j-- {
			bars[j], bars[j-1] = bars[j-1], bars[j]
		}
	}
}

// Stream follows the account's ticks and builds bars of interval, polling
// REST when the websocket is not available. Grouping works like OANDA's: a
// finer native bar is made into the requested size.
func (e *Exness) Stream(ctx context.Context, symbol, interval string, fn func(bar Bar, closed bool, at int64)) error {
	if g, ok, err := groupingOf(interval, exnessLengths, london); err != nil || ok {
		if err != nil {
			return err
		}
		return g.stream(ctx, e, symbol, fn)
	}
	if err := e.ticks(ctx, symbol, interval, fn); err != nil || ctx.Err() != nil {
		return err
	}
	return e.poll(ctx, symbol, interval, fn)
}

func (e *Exness) ticks(ctx context.Context, symbol, interval string, fn func(Bar, bool, int64)) error {
	code, err := exnessCode(symbol)
	if err != nil {
		return err
	}
	iv, ok := ParseInterval(interval)
	if !ok {
		return fmt.Errorf("exness: no %s bars", interval)
	}
	seed, err := e.Klines(ctx, symbol, interval, 0, 2)
	if err != nil {
		return err
	}
	var cur Bar
	open := len(seed) > 0
	if open {
		cur = seed[len(seed)-1]
	}
	asked := time.Time{}
	newest := func() []Bar {
		asked = time.Now()
		got, err := e.Klines(ctx, symbol, interval, 0, 2)
		if err != nil {
			return nil
		}
		return got
	}
	rest := func(bars []Bar, t int64) (Bar, bool) {
		for i := len(bars) - 1; i >= 0; i-- {
			if bars[i].T == t {
				return bars[i], true
			}
		}
		return Bar{}, false
	}
	err = e.watch(ctx, []string{code}, func(instrument string, bid, ask float64, at int64) error {
		if instrument != code {
			return nil
		}
		mid := (bid + ask) / 2
		if k := iv.bucket(at, london, false); !open || k != cur.T {
			bars := newest()
			if open {
				closed := cur
				if b, ok := rest(bars, cur.T); ok {
					closed = b
				}
				fn(closed, true, at)
			}
			cur, open = Bar{T: k, O: mid, H: mid, L: mid, C: mid}, true
			if b, ok := rest(bars, k); ok {
				cur = b
			}
		} else {
			cur.H, cur.L, cur.C = max(cur.H, mid), min(cur.L, mid), mid
			if time.Since(asked) > 5*time.Second {
				if b, ok := rest(newest(), cur.T); ok {
					cur.V = b.V
				}
			}
		}
		fn(cur, false, at)
		return nil
	})
	if err == nil || ctx.Err() != nil {
		return err
	}
	return e.poll(ctx, symbol, interval, fn)
}

func (e *Exness) poll(ctx context.Context, symbol, interval string, fn func(Bar, bool, int64)) error {
	every := e.every(2 * time.Second)
	for {
		got, err := e.Klines(ctx, symbol, interval, 0, 2)
		if err != nil {
			return err
		}
		now := time.Now().UnixMilli()
		for _, b := range got {
			fn(b, false, now)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(every):
		}
	}
}

// watch opens the signed ticks websocket and calls fn for every tick of the
// listed instruments until ctx ends.
func (e *Exness) watch(ctx context.Context, symbols []string, fn func(instrument string, bid, ask float64, at int64) error) error {
	point, err := e.accessPoint(ctx)
	if err != nil {
		return err
	}
	u := "wss://" + strings.TrimPrefix(strings.TrimPrefix(point, "https://"), "http://") + "/v1/server-events/accounts/" + url.PathEscape(e.Account) + "/ws/ticks"
	header, err := (exnessHeaders{apiKey: e.APIKey, secret: e.Secret}).sign(http.MethodGet, "/v1/server-events/accounts/"+url.PathEscape(e.Account)+"/ws/ticks", nil, "")
	if err != nil {
		return err
	}
	c, _, err := websocket.Dial(ctx, u, &websocket.DialOptions{
		HTTPClient:   e.http(),
		HTTPHeader:   header,
		Subprotocols: []string{"exness-ws-protocol"},
	})
	if err != nil {
		return err
	}
	defer c.CloseNow()
	sub, _ := json.Marshal(map[string]any{
		"id":        "ticks",
		"subscribe": map[string]any{"event": "ticks", "instruments": symbols},
	})
	if err := c.Write(context.Background(), websocket.MessageText, sub); err != nil {
		return err
	}
	for {
		var msg struct {
			Instrument string          `json:"instrument"`
			Bid        float64         `json:"bid"`
			Ask        float64         `json:"ask"`
			Timestamp  string          `json:"timestamp"`
			Payload    json.RawMessage `json:"payload"`
		}
		_, data, err := c.Read(ctx)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			return err
		}
		if msg.Instrument == "" && len(msg.Payload) > 0 {
			_ = json.Unmarshal(msg.Payload, &msg)
		}
		if msg.Instrument == "" || msg.Bid == 0 && msg.Ask == 0 {
			continue
		}
		at, _ := time.Parse(time.RFC3339Nano, msg.Timestamp)
		if err := fn(msg.Instrument, msg.Bid, msg.Ask, at.UnixMilli()); err != nil {
			return err
		}
	}
}

// Symbols looks markets up by name: what they read as and the step of their
// prices. It reads the account's whole list, because Exness answers a name it
// does not trade with an error for every name asked with it.
func (e *Exness) Symbols(ctx context.Context, names ...string) ([]Symbol, error) {
	point, err := e.accessPoint(ctx)
	if err != nil {
		return nil, err
	}
	_ = point
	body, err := e.signedRequest(ctx, http.MethodGet, "/v1/configuration/accounts/"+url.PathEscape(e.Account)+"/instruments", nil, nil, "")
	if err != nil {
		return nil, fmt.Errorf("exness instruments: %w", err)
	}
	var list struct {
		Instruments []string `json:"instruments"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, err
	}
	want := make(map[string]bool, len(names))
	for _, n := range names {
		code, err := exnessCode(n)
		if err != nil {
			return nil, err
		}
		want[code] = true
	}
	out := make([]Symbol, 0, len(want))
	for _, code := range list.Instruments {
		code = normalizeExnessCode(code)
		if !want[code] {
			continue
		}
		cond, err := e.condition(ctx, code)
		if err != nil {
			return nil, err
		}
		out = append(out, Symbol{Name: ExnessName(code), Base: code, Tick: exnessTick(cond.PointDigits), Desc: cond.Description})
	}
	return out, nil
}

type exnessCondition struct {
	Description  string   `json:"description"`
	PointDigits  int      `json:"point_digits"`
	ContractSize string   `json:"contract_size"`
	VolumeMin    string   `json:"volume_min"`
	VolumeMax    string   `json:"volume_max"`
	VolumeStep   string   `json:"volume_step"`
	TradeMode    string   `json:"trade_mode"`
	OrderTypes   []string `json:"order_types"`
}

func (e *Exness) condition(ctx context.Context, code string) (exnessCondition, error) {
	var c exnessCondition
	if _, err := e.accessPoint(ctx); err != nil {
		return c, err
	}
	body, err := e.signedRequest(ctx, http.MethodGet, "/v1/configuration/accounts/"+url.PathEscape(e.Account)+"/instruments/"+url.PathEscape(code)+"/conditions", nil, nil, "")
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(body, &c); err != nil {
		return c, err
	}
	return c, nil
}

func exnessTick(digits int) float64 {
	if digits <= 0 {
		return 0
	}
	return math.Pow(10, -float64(digits))
}

// instruments asks for every instrument the account can trade, as the raw
// {"instruments":[...]} answer Dela.ai caches. It is names only: the tick and
// description of each come from /instruments/{id}/conditions when a chart
// opens, and Symbols reads them lazily.
func (e *Exness) instruments(ctx context.Context) ([]byte, error) {
	if strings.TrimSpace(e.APIKey) == "" || strings.TrimSpace(e.Secret) == "" || strings.TrimSpace(e.Account) == "" {
		return nil, fmt.Errorf("exness: API key, private key and account ID are required in the settings")
	}
	if _, err := e.accessPoint(ctx); err != nil {
		return nil, err
	}
	body, err := e.signedRequest(ctx, http.MethodGet, "/v1/configuration/accounts/"+url.PathEscape(e.Account)+"/instruments", nil, nil, "")
	if err != nil {
		return nil, fmt.Errorf("exness instruments: %w", err)
	}
	return body, nil
}

// IsExnessIndex reports whether an Exness code is one of its index CFDs.
func IsExnessIndex(code string) bool { return exnessIndex(code) }

// Instruments asks for every instrument the account can trade, as the raw
// {"instruments":[...]} answer. It is the exported form of instruments.
func (e *Exness) Instruments(ctx context.Context) ([]byte, error) { return e.instruments(ctx) }

// ParseExnessList reads an instrument-list answer into Dela.ai's markets.
// Every code is a forex/CFD pair unless it is one of Exness's index codes;
// metals are filed with the commodities. The list is names only, so tick is
// zero until the chart asks for the instrument's condition.
func ParseExnessList(data []byte) ([]Instrument, error) {
	var r struct {
		Instruments []string `json:"instruments"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, err
	}
	out := make([]Instrument, 0, len(r.Instruments))
	seen := make(map[string]bool, len(r.Instruments))
	for _, code := range r.Instruments {
		code = normalizeExnessCode(code)
		if code == "" || seen[code] {
			continue
		}
		seen[code] = true
		in := Instrument{ID: ExnessName(code), Code: code, Name: code}
		if exnessIndex(code) {
			in.Name = exnessIndexName(code)
		}
		out = append(out, in)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

var exnessIndexNames = map[string]string{
	"US30": "Dow Jones Industrial Average", "US500": "S&P 500", "US100": "Nasdaq 100",
	"EU50": "Euro 50", "DE30": "Dow Jones Germany 40", "FR40": "CAC 40",
	"UK100": "FTSE 100", "JP225": "Nikkei 225", "AU200": "ASX 200",
	"CN50": "China 50", "IN50": "Nifty 50", "HK33": "Hang Seng 33",
}

func exnessIndex(code string) bool {
	_, ok := exnessIndexNames[strings.ToUpper(code)]
	return ok
}

func exnessIndexName(code string) string {
	if n, ok := exnessIndexNames[strings.ToUpper(code)]; ok {
		return n
	}
	return code
}

// Watch calls fn with each market's mid price as the ticks websocket brings
// it, until ctx ends. A stream failure falls back to REST candle closes every
// five seconds, so a quote never leaves the chart empty.
func (e *Exness) Watch(ctx context.Context, symbols []string, fn func(Ticker)) error {
	codes := make([]string, 0, len(symbols))
	for _, s := range symbols {
		code, err := exnessCode(s)
		if err != nil {
			return err
		}
		codes = append(codes, code)
	}
	err := e.watch(ctx, codes, func(instrument string, bid, ask float64, at int64) error {
		fn(Ticker{Symbol: ExnessName(instrument), Last: (bid + ask) / 2})
		return nil
	})
	if err == nil || ctx.Err() != nil {
		return err
	}
	for {
		got, err := e.Klines(ctx, ExnessName(codes[0]), "1m", 0, 1)
		if err == nil && len(got) > 0 {
			for _, b := range got {
				fn(Ticker{Symbol: ExnessName(codes[0]), Last: b.C})
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}
