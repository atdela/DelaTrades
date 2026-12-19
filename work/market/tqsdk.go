package market

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// TqSdk reads China's futures from Shinnytech's market data, as their
// TqSdk does (天勤量化), with a free 快期 account: a login for a token, the
// name service for the market data's address, then one WebSocket for every
// chart and quote, speaking DIFF, which sends the changes to one JSON
// document. https://doc.shinnytech.com/diff/latest/
type TqSdk struct {
	HTTP *http.Client

	mu         sync.Mutex
	user, pass string
	conn       *tqConn
	charts     int        // the charts asked for, for their ids
	dialing    sync.Mutex // one login at a time
}

var _ Feed = (*TqSdk)(nil)

var (
	ErrTqLogin   = errors.New("看国内期货要一个免费的快期账号，在「设置 › 数据源」里填上")
	ErrTqRefused = errors.New("快期账号或密码不对，到「设置 › 数据源」里改一下")
)

// The login and the name service, as tqsdk-python (Apache-2.0) asks them,
// as its own client; the tests stand in for both.
var (
	tqAuthURL     = "https://auth.shinnytech.com/auth/realms/shinnytech/protocol/openid-connect/token"
	tqNameService = "https://api.shinnytech.com/ns?stock=true&backtest=false"
)

const (
	tqClientID     = "shinny_tq"
	tqClientSecret = "be30b9f4-6862-488a-99ad-21bde0400081"
)

// SetLogin is the 快期 account to log in with; a change drops the
// connection, whose charts and quotes then reconnect with it.
func (t *TqSdk) SetLogin(user, pass string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if user == t.user && pass == t.pass {
		return
	}
	t.user, t.pass = user, pass
	if t.conn != nil {
		t.conn.close(errors.New("tqsdk: the account changed"))
		t.conn = nil
	}
}

// open is the connection, logging in when there is none.
func (t *TqSdk) open(ctx context.Context) (*tqConn, error) {
	t.dialing.Lock()
	defer t.dialing.Unlock()
	t.mu.Lock()
	c, user, pass := t.conn, t.user, t.pass
	t.mu.Unlock()
	if c != nil && c.alive() {
		return c, nil
	}
	if strings.TrimSpace(user) == "" || pass == "" {
		return nil, ErrTqLogin
	}
	c, err := dialTq(ctx, t.HTTP, user, pass)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.user != user || t.pass != pass { // SetLogin while logging in
		c.close(errors.New("tqsdk: the account changed"))
		return nil, errors.New("tqsdk: the account changed")
	}
	t.conn = c
	return c, nil
}

func (t *TqSdk) chartID() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.charts++
	return "openbar" + strconv.Itoa(t.charts)
}

func dialTq(ctx context.Context, client *http.Client, user, pass string) (*tqConn, error) {
	if client == nil {
		client = http.DefaultClient
	}
	form := url.Values{"client_id": {tqClientID}, "client_secret": {tqClientSecret}, "grant_type": {"password"}, "username": {user}, "password": {pass}}
	var token struct {
		Access string `json:"access_token"`
	}
	if err := tqRequest(ctx, client, http.MethodPost, tqAuthURL, "", strings.NewReader(form.Encode()), &token); err != nil {
		return nil, err
	}
	var ns struct {
		MdURL string `json:"mdurl"`
	}
	if err := tqRequest(ctx, client, http.MethodGet, tqNameService, token.Access, nil, &ns); err != nil {
		return nil, err
	}
	if ns.MdURL == "" {
		return nil, errors.New("tqsdk: the name service gave no market data address")
	}
	h := http.Header{"Authorization": {"Bearer " + token.Access}, "Accept": {"application/json"}}
	ws, _, err := websocket.Dial(ctx, ns.MdURL, &websocket.DialOptions{
		HTTPClient: client, HTTPHeader: h, CompressionMode: websocket.CompressionContextTakeover,
	})
	if err != nil {
		return nil, fmt.Errorf("tqsdk: %w", err)
	}
	ws.SetReadLimit(-1) // a chart of ten thousand bars comes in one message
	noFocus := strings.Contains(ns.MdURL, "/nfmd/") || strings.Contains(ns.MdURL, "free-api")
	c := &tqConn{ws: ws, noFocus: noFocus, data: tqObject{}, moved: make(chan struct{}), done: make(chan struct{}), quotes: map[string]int{}}
	go c.read()
	go c.keepalive()
	c.send(tqPeek)
	return c, nil
}

func tqRequest(ctx context.Context, client *http.Client, method, u, token string, body *strings.Reader, out any) error {
	var req *http.Request
	var err error
	if body != nil {
		req, err = http.NewRequestWithContext(ctx, method, u, body)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		req, err = http.NewRequestWithContext(ctx, method, u, nil)
	}
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("tqsdk: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case token == "" && (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized):
		return ErrTqRefused // the login's: 403 invalid_grant, "Invalid user credentials"
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("tqsdk: %s %s", resp.Status, u)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// A tqConn is the market data's connection: the document its changes have
// made so far, moved closed (and replaced) at each change, and the quotes
// subscribed to, by how many ask for each.
type tqConn struct {
	ws      *websocket.Conn
	noFocus bool // free-api's nfmd closes the socket if set_chart sends focus_datetime
	mu      sync.Mutex
	data    tqObject
	moved   chan struct{}
	done    chan struct{}
	err     error // why it closed; nil while open
	quotes  map[string]int
}

func (c *tqConn) alive() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err == nil
}

func (c *tqConn) close(err error) {
	if err == nil {
		err = net.ErrClosed
	}
	c.mu.Lock()
	if c.err == nil {
		c.err = err
		close(c.moved)
		close(c.done)
	}
	c.mu.Unlock()
	c.ws.CloseNow()
}

func (c *tqConn) keepalive() {
	tick := time.NewTicker(20 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-tick.C:
			ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
			err := c.ws.Ping(ctx)
			stop()
			if err != nil {
				c.close(fmt.Errorf("tqsdk: %w", err))
				return
			}
		}
	}
}

func (c *tqConn) send(v any) {
	b, _ := json.Marshal(v)
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	if err := c.ws.Write(ctx, websocket.MessageText, b); err != nil {
		c.close(fmt.Errorf("tqsdk: %w", err))
	}
}

var tqPeek = json.RawMessage(`{"aid":"peek_message"}`)

// read merges each rtn_data into the document and asks for the next.
func (c *tqConn) read() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var timer *time.Timer
	for {
		_, b, err := c.ws.Read(context.Background())
		if err != nil {
			c.close(fmt.Errorf("tqsdk: %w", err))
			return
		}
		var msg struct {
			Aid  string     `json:"aid"`
			Data []tqObject `json:"data"`
		}
		if jsonv2.Unmarshal(b, &msg, json.DefaultOptionsV1()) != nil || msg.Aid != "rtn_data" {
			continue
		}
		c.mu.Lock()
		if c.err != nil {
			c.mu.Unlock()
			return
		}
		for _, d := range msg.Data {
			mergeDiff(c.data, d)
		}
		close(c.moved)
		c.moved = make(chan struct{})
		c.mu.Unlock()
		if timer == nil {
			timer = time.AfterFunc(10*time.Second, cancel)
		} else {
			timer.Reset(10 * time.Second)
		}
		err = c.ws.Write(ctx, websocket.MessageText, tqPeek)
		if !timer.Stop() {
			err = context.DeadlineExceeded
		}
		if err != nil {
			c.close(fmt.Errorf("tqsdk: %w", err))
			return
		}
	}
}

// mergeDiff applies a DIFF change: objects merge into objects, null
// deletes, anything else replaces.
func mergeDiff(to, diff tqObject) {
	for k, v := range diff {
		switch v.kind {
		case 'n':
			delete(to, k)
		case '{':
			sub := to[k].object
			if sub == nil {
				sub = make(tqObject)
				to[k] = tqValue{kind: '{', object: sub}
			}
			mergeDiff(sub, v.object)
		default:
			to[k] = v
		}
	}
}

type tqObject map[string]tqValue

// Only objects, numbers and booleans are queried. Keep the kind of other
// replacements (including the missing-price string) without retaining them.
type tqValue struct {
	object tqObject
	value  float64
	kind   jsontext.Kind
}

func (v *tqValue) UnmarshalJSONFrom(d *jsontext.Decoder) error {
	*v = tqValue{kind: d.PeekKind()}
	switch v.kind {
	case '{':
		return jsonv2.UnmarshalDecode(d, &v.object)
	case '0':
		t, err := d.ReadToken()
		if err != nil {
			return err
		}
		v.value, err = t.Float()
		return err
	default:
		return d.SkipValue()
	}
}

// watch calls see with the document, under the lock, now and after each
// change, until it says it is done, ctx ends or the connection does.
func (c *tqConn) watch(ctx context.Context, see func(data tqObject) bool) error {
	for {
		c.mu.Lock()
		if c.err != nil {
			err := c.err
			c.mu.Unlock()
			return err
		}
		done, moved := see(c.data), c.moved
		c.mu.Unlock()
		if done {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-moved:
		}
	}
}

// subscribe adds ids to the quotes the connection follows, until the
// returned func takes them off: DIFF follows the last list sent.
func (c *tqConn) subscribe(ids []string) (unsubscribe func()) {
	change := func(by int) {
		c.mu.Lock()
		for _, id := range ids {
			if c.quotes[id] += by; c.quotes[id] <= 0 {
				delete(c.quotes, id)
			}
		}
		list := slices.Sorted(func(yield func(string) bool) {
			for id := range c.quotes {
				if !yield(id) {
					return
				}
			}
		})
		c.mu.Unlock()
		c.send(map[string]any{"aid": "subscribe_quote", "ins_list": strings.Join(list, ",")})
	}
	change(1)
	return func() { change(-1) }
}

func tqAt(m tqObject, path ...string) tqObject {
	for _, k := range path {
		m = m[k].object
	}
	return m
}

// num is a number of the document; NaN for the "-" DIFF sends for none.
func num(v tqValue) float64 {
	if v.kind == '0' {
		return v.value
	}
	return math.NaN()
}

// tqBars are a chart's bars, from left to right, as the document has them;
// false while it does not have them all.
func tqBars(data tqObject, chart, sym string, dur int64) ([]Bar, bool) {
	ch := tqAt(data, "charts", chart)
	if ch["ready"].kind != 't' || ch["more_data"].kind == 't' || data["mdhis_more_data"].kind == 't' {
		return nil, false
	}
	left, right := num(ch["left_id"]), num(ch["right_id"])
	if !(right >= 0 && right >= left) { // nothing on the chart
		return nil, true
	}
	rows := tqAt(data, "klines", sym, strconv.FormatInt(dur, 10), "data")
	var bars []Bar
	for id := max(int(left), 0); id <= int(right); id++ {
		r := rows[strconv.Itoa(id)].object
		if r == nil {
			return nil, false
		}
		if b := tqBar(r); b.T > 0 {
			bars = append(bars, b)
		}
	}
	return bars, true
}

func tqBar(r tqObject) Bar {
	b := Bar{T: int64(num(r["datetime"]) / 1e6), O: num(r["open"]), H: num(r["high"]), L: num(r["low"]), C: num(r["close"]), V: num(r["volume"])}
	if math.IsNaN(b.O) || math.IsNaN(b.C) {
		return Bar{}
	}
	return b
}

// tqGrouping is how bars longer than a day are made: of days, by the
// trading day each is, as TqSdk has no bars longer than 28 days and its
// weeks would not begin on Mondays.
func tqGrouping(interval string) (grouping, bool, error) {
	iv, ok := ParseInterval(interval)
	if !ok {
		return grouping{}, false, fmt.Errorf("tqsdk: no bars of %q", interval)
	}
	days := map[byte]int{'d': 1, 'w': 5, 'M': 22}[iv.Unit]
	if days == 0 || iv.Key() == "1d" {
		return grouping{}, false, nil
	}
	return grouping{iv: iv, base: "1d", n: iv.N * days, loc: shanghai, shift: 12 * 3_600_000, weekdays: true}, true, nil
}

// Klines returns up to limit bars opening at or before end (Unix ms, 0 for
// now), oldest first.
func (t *TqSdk) Klines(ctx context.Context, symbol, interval string, end int64, limit int) ([]Bar, error) {
	sym, ok := TqSymbol(symbol)
	if !ok {
		return nil, fmt.Errorf("tqsdk: no market %q", symbol)
	}
	if g, ok, err := tqGrouping(interval); err != nil || ok {
		if err != nil {
			return nil, err
		}
		return g.klines(ctx, t, symbol, end, limit, 5000)
	}
	iv, _ := ParseInterval(interval)
	dur := iv.Ms() * 1e6
	limit = min(max(limit, 1), 10000)
	c, err := t.open(ctx)
	if err != nil {
		return nil, err
	}
	ctx, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	id := t.chartID()
	width := limit
	if end > 0 && c.noFocus {
		width = 10000
	}
	req := map[string]any{"aid": "set_chart", "chart_id": id, "ins_list": sym, "duration": dur, "view_width": width}
	if end > 0 && !c.noFocus { // the bar at end+1 ms or after just off the chart's right
		req["focus_datetime"], req["focus_position"] = (end+1)*1e6, limit
	}
	c.send(req)
	defer c.send(map[string]any{"aid": "set_chart", "chart_id": id, "ins_list": "", "duration": dur, "view_width": width})
	var bars []Bar
	err = c.watch(ctx, func(data tqObject) (done bool) {
		bars, done = tqBars(data, id, sym, dur)
		return done
	})
	if err != nil {
		return nil, fmt.Errorf("tqsdk %s: %w", symbol, err)
	}
	if end > 0 {
		bars = slices.DeleteFunc(bars, func(b Bar) bool { return b.T > end })
		if len(bars) > limit {
			bars = bars[len(bars)-limit:]
		}
	}
	return bars, nil
}

// Stream follows the newest bar of symbol and interval until ctx ends or
// the connection does, and the one before, closed, where its last change
// came with the new one.
func (t *TqSdk) Stream(ctx context.Context, symbol, interval string, fn func(bar Bar, closed bool, at int64)) error {
	sym, ok := TqSymbol(symbol)
	if !ok {
		return fmt.Errorf("tqsdk: no market %q", symbol)
	}
	if g, ok, err := tqGrouping(interval); err != nil || ok {
		if err != nil {
			return err
		}
		return g.stream(ctx, t, symbol, fn)
	}
	iv, _ := ParseInterval(interval)
	dur := iv.Ms() * 1e6
	c, err := t.open(ctx)
	if err != nil {
		return err
	}
	id := t.chartID()
	c.send(map[string]any{"aid": "set_chart", "chart_id": id, "ins_list": sym, "duration": dur, "view_width": 2})
	defer c.send(map[string]any{"aid": "set_chart", "chart_id": id, "ins_list": "", "duration": dur, "view_width": 2})
	var last Bar
	return c.watch(ctx, func(data tqObject) bool {
		bars, ok := tqBars(data, id, sym, dur)
		if !ok {
			return false
		}
		now := time.Now().UnixMilli()
		for i, b := range bars {
			switch {
			case b.T < last.T || b == last:
			case i < len(bars)-1:
				fn(b, true, now)
			default:
				fn(b, false, now)
				last = b
			}
		}
		return false
	})
}

// Symbols are the markets of names as Dela.ai lists them, with no
// connection needed.
func (t *TqSdk) Symbols(ctx context.Context, names ...string) ([]Symbol, error) {
	var out []Symbol
	for _, n := range names {
		in, ok := cnFutureOf(n)
		if !ok {
			return nil, fmt.Errorf("tqsdk: no market %q", n)
		}
		out = append(out, Symbol{Name: in.ID, Base: in.Code, Tick: in.Tick, Desc: in.Name})
	}
	return out, nil
}

// Watch passes on the last price of each of symbols as it changes, the
// change counted from the settlement the day before, as China's futures
// count it.
func (t *TqSdk) Watch(ctx context.Context, symbols []string, fn func(Ticker)) error {
	byTq := map[string]string{}
	for _, s := range symbols {
		sym, ok := TqSymbol(s)
		if !ok {
			return fmt.Errorf("tqsdk: no market %q", s)
		}
		byTq[sym] = s
	}
	c, err := t.open(ctx)
	if err != nil {
		return err
	}
	defer c.subscribe(slices.Collect(func(yield func(string) bool) {
		for sym := range byTq {
			if !yield(sym) {
				return
			}
		}
	}))()
	sent := map[string]Ticker{}
	return c.watch(ctx, func(data tqObject) bool {
		for sym, id := range byTq {
			q := tqAt(data, "quotes", sym)
			tk := Ticker{Symbol: id, Last: num(q["last_price"]), Open: num(q["pre_settlement"])}
			if math.IsNaN(tk.Open) || tk.Open == 0 {
				tk.Open = num(q["pre_close"])
			}
			if math.IsNaN(tk.Last) || math.IsNaN(tk.Open) || sent[id] == tk {
				continue
			}
			sent[id] = tk
			fn(tk)
		}
		return false
	})
}
