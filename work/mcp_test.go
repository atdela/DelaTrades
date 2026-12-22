package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"candle/deriv"
	"candle/market"
)

// mcpClient speaks MCP's Streamable HTTP to url as a client does: JSON-RPC
// POSTs accepting JSON or an event stream, the protocol's version in a
// header once agreed.
type mcpClient struct {
	t       *testing.T
	url     string
	version string
	id      int
}

func (c *mcpClient) post(body any) (int, []byte) {
	c.t.Helper()
	data, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, c.url, bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if c.version != "" {
		req.Header.Set("MCP-Protocol-Version", c.version)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	return res.StatusCode, out
}

// call sends a request and returns its result, failing on an error.
func (c *mcpClient) call(method string, params any) map[string]any {
	c.t.Helper()
	c.id++
	code, body := c.post(map[string]any{"jsonrpc": "2.0", "id": c.id, "method": method, "params": params})
	var rep struct {
		ID     int
		Result map[string]any
		Error  *rpcError
	}
	if err := json.Unmarshal(body, &rep); err != nil || code != http.StatusOK || rep.Error != nil || rep.ID != c.id {
		c.t.Fatalf("%s: %d %s", method, code, body)
	}
	return rep.Result
}

// tool calls a tool and returns its structured result and whether it
// said it failed, with its text.
func (c *mcpClient) tool(name string, args any) (map[string]any, bool, string) {
	c.t.Helper()
	res := c.call("tools/call", map[string]any{"name": name, "arguments": args})
	content := res["content"].([]any)
	text := content[0].(map[string]any)["text"].(string)
	sc, _ := res["structuredContent"].(map[string]any)
	return sc, res["isError"] == true, text
}

// MCP over the local API, as a client goes about it: initialize and agree a
// version, say it is initialized, list the tools and call each, the app's
// state read on its main thread.
func TestMCP(t *testing.T) {
	fake := &fakeDerivs{}
	a, posts := derivApp(t, fake)
	main := make(chan func(), 64)
	a.post = func(f func()) { main <- f }
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case f := <-main:
				f()
			case f := <-posts:
				f()
			case <-stop:
				return
			}
		}
	}()
	defer close(stop)
	onMain := func(fn func()) {
		done := make(chan struct{})
		main <- func() { fn(); close(done) }
		<-done
	}
	if err := a.startLocalAPIOn("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer onMain(a.stopLocalAPI)
	c := &mcpClient{t: t, url: "http://" + a.apiAddr + "/mcp"}

	init := c.call("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "openbar-test", "version": "1"}})
	if init["protocolVersion"] != "2025-06-18" || init["serverInfo"].(map[string]any)["name"] != "delatrader" || init["capabilities"].(map[string]any)["tools"] == nil {
		t.Fatalf("initialize: %v", init)
	}
	c.version = "2025-06-18"
	if older := c.call("initialize", map[string]any{"protocolVersion": "2024-11-05"}); older["protocolVersion"] != "2024-11-05" {
		t.Fatalf("an older version: %v", older)
	}
	if newer := c.call("initialize", map[string]any{"protocolVersion": "2099-01-01"}); newer["protocolVersion"] != "2025-06-18" {
		t.Fatalf("an unknown version: %v", newer)
	}
	if code, body := c.post(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}); code != http.StatusAccepted || len(body) != 0 {
		t.Fatalf("a notification: %d %s", code, body)
	}
	if res := c.call("ping", nil); len(res) != 0 {
		t.Fatalf("ping: %v", res)
	}

	var names []string
	for _, tl := range c.call("tools/list", map[string]any{})["tools"].([]any) {
		tm := tl.(map[string]any)
		names = append(names, tm["name"].(string))
		if tm["description"] == "" || tm["inputSchema"].(map[string]any)["type"] != "object" {
			t.Errorf("tool %v", tm)
		}
	}
	for _, want := range []string{"chart_state", "chart_bars", "footprint", "gex_report", "derivatives", "liquidations", "liquidation_levels"} {
		if !slices.Contains(names, want) {
			t.Errorf("no tool %s in %v", want, names)
		}
	}

	if st, bad, text := c.tool("chart_state", map[string]any{}); bad || st["symbol"] != "BTCUSDT.P" || st["interval"] != "1h" {
		t.Fatalf("chart_state: %s", text)
	}
	if b, bad, text := c.tool("chart_bars", map[string]any{"limit": 3}); bad || b["count"] != 3.0 || len(b["bars"].([]any)) != 3 {
		t.Fatalf("chart_bars: %s", text)
	}

	d, bad, text := c.tool("derivatives", map[string]any{})
	regimes, _ := d["regimes"].(map[string]any)
	if bad || d["openInterest"] != 101_500.0 || d["basisBps"] != 2.0 || d["fundingIntervalHours"] != 4.0 || d["fundingRate8h"] != 0.0002 || regimes == nil ||
		regimes["15m"] == nil || regimes["15m"].(map[string]any)["regime"] != "new-longs" {
		t.Fatalf("derivatives: %s", text)
	}
	if _, bad, text := c.tool("derivatives", map[string]any{"symbol": "BTCUSDT"}); !bad {
		t.Fatalf("a spot pair's derivatives: %s", text)
	}

	if _, bad, text := c.tool("liquidations", nil); !bad {
		t.Fatalf("liquidations not followed: %s", text)
	}
	now := time.Now().UnixMilli()
	onMain(func() {
		a.liqs["BTCUSDT.P"] = &liqFeed{sym: "BTCUSDT.P", stop: func() {}, since: now - 600_000, list: []deriv.Liquidation{
			{T: now - 120_000, Long: true, Price: 80_000, Qty: 2, Notional: 160_000}, {T: now - 1000, Price: 80_100, Qty: 1, Notional: 80_100}}}
	})
	l, bad, text := c.tool("liquidations", map[string]any{"minutes": 1})
	if bad || l["count"] != 2.0 || l["longsUsdt"] != 0.0 || l["shortsUsdt"] != 80_100.0 || len(l["recent"].([]any)) != 2 || len(l["pace"].(map[string]any)) != 3 {
		t.Fatalf("liquidations: %s", text)
	}

	lv, bad, text := c.tool("liquidation_levels", map[string]any{"window": "12h"})
	if bad || lv["shortsAbove"] == nil || lv["longsBelow"] == nil || lv["bars"] != 145.0 {
		t.Fatalf("liquidation_levels: %s", text)
	}
	if _, bad, _ := c.tool("liquidation_levels", map[string]any{"window": "1y"}); !bad {
		t.Fatal("a window it has not")
	}

	if _, bad, text := c.tool("footprint", map[string]any{}); !bad {
		t.Fatalf("a footprint not shown: %s", text)
	}
	var barT int64
	onMain(func() {
		cl := a.activeCell()
		barT = cl.bars[len(cl.bars)-1].T
		fp := newFootprint(cl.gen, 10)
		fp.bars[barT] = &fpBar{rows: map[int64]fpRow{8000: {Bid: 1, Ask: 4}, 8001: {Bid: 2, Ask: 1}, 7999: {Bid: 0.5, Ask: 0}}, Buy: 5, Sell: 3.5}
		cl.fp = fp
	})
	fpr, bad, text := c.tool("footprint", map[string]any{"time": barT})
	levels, _ := fpr["levels"].([]any)
	if bad || fpr["delta"] != 1.5 || fpr["poc"] != 80_000.0 || len(levels) != 3 || levels[0].(map[string]any)["price"] != 80_010.0 {
		t.Fatalf("footprint: %s", text)
	}
	onMain(func() { a.activeCell().fp = nil })

	onMain(func() {
		a.gex.fetchFn = func(context.Context, string) ([]market.Option, error) { return sampleGEXOptions(80_000), nil }
	})
	g, bad, text := c.tool("gex_report", map[string]any{"coin": "BTC"})
	if bad || g["coin"] != "BTC" || g["indexPrice"] == 0.0 || len(g["levels"].([]any)) == 0 {
		t.Fatalf("gex_report: %s", text)
	}

	// What a client gets wrong.
	for _, bad := range []struct {
		msg  map[string]any
		code float64
	}{
		{map[string]any{"jsonrpc": "2.0", "id": 99, "method": "tools/call", "params": map[string]any{"name": "nope"}}, -32602},
		{map[string]any{"jsonrpc": "2.0", "id": 99, "method": "resources/list"}, -32601},
	} {
		_, body := c.post(bad.msg)
		var rep map[string]any
		json.Unmarshal(body, &rep)
		if e, _ := rep["error"].(map[string]any); e == nil || e["code"] != bad.code {
			t.Errorf("%v: %s", bad.msg, body)
		}
	}
	_, body := c.post([]map[string]any{{"jsonrpc": "2.0", "id": 1, "method": "ping"}, {"jsonrpc": "2.0", "method": "notifications/initialized"}, {"jsonrpc": "2.0", "id": 2, "method": "ping"}})
	var batch []map[string]any
	if json.Unmarshal(body, &batch); len(batch) != 2 {
		t.Errorf("a batch: %s", body)
	}
	res, err := http.Get(c.url)
	if err != nil || res.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %v %v", res, err)
	}
	res.Body.Close()

	// CANDLE_MCP_HOLD=seconds keeps it serving, for an MCP client to try.
	if s, _ := strconv.Atoi(os.Getenv("CANDLE_MCP_HOLD")); s > 0 {
		t.Logf("serving MCP at %s for %ds", c.url, s)
		os.WriteFile(os.Getenv("CANDLE_MCP_ADDR"), []byte(c.url), 0o644)
		time.Sleep(time.Duration(s) * time.Second)
	}
}

// TestMCPLive calls the derivatives, liquidation levels and GEX tools over
// MCP against Binance and Deribit. CANDLE_LIVE=1 turns it on.
func TestMCPLive(t *testing.T) {
	hc := liveHTTP(t)
	a := perpApp()
	a.open("BTCUSDT.P", "1h")
	a.bin.HTTP = hc
	a.derivsOf = func(sym string) (derivSource, bool) { return market.Perp{HTTP: hc}, binancePerp(sym) }
	main := make(chan func(), 64)
	a.post = func(f func()) { main <- f }
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case f := <-main:
				f()
			case <-stop:
				return
			}
		}
	}()
	if err := a.startLocalAPIOn("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer func() { done := make(chan struct{}); main <- func() { a.stopLocalAPI(); close(done) }; <-done }()
	c := &mcpClient{t: t, url: "http://" + a.apiAddr + "/mcp"}
	c.call("initialize", map[string]any{"protocolVersion": "2025-06-18"})
	for _, call := range []struct {
		name string
		args map[string]any
	}{{"derivatives", nil}, {"liquidation_levels", map[string]any{"window": "24h"}}, {"gex_report", map[string]any{"coin": "BTC"}}} {
		t0 := time.Now()
		_, bad, text := c.tool(call.name, call.args)
		if bad {
			t.Fatalf("%s: %s", call.name, text)
		}
		if len(text) > 1500 {
			text = text[:1500] + "…"
		}
		t.Logf("%s in %v:\n%s", call.name, time.Since(t0).Round(time.Millisecond), text)
	}
}

// Settings › 本地 AI / API shows how to add DelaTrader to Claude Code, the
// port as set, and copies it.
func TestMCPSettingsPage(t *testing.T) {
	a := testApp()
	tt := newTester(a, true)
	click(t, tt, "工具")
	click(t, tt, "本地 AI / API")
	if !tt.HasText("claude mcp add --transport http delatrader http://127.0.0.1:19836/mcp") || !tt.HasText("工具："+mcpToolNames()) {
		t.Fatalf("no MCP command: %v", tt.Texts())
	}
	shot(t, tt, "mcp-settings")
	click(t, tt, "复制")
	if !noticeHas(a, "已复制") {
		t.Fatalf("notices %v", a.notices)
	}
}
