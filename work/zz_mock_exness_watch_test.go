package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"candle/market"

	"github.com/coder/websocket"
)

// TestZZMockExnessWatchlist exercises the app's watchlist quote path against a
// fake Exness gateway/access point, so the real Gateway host is the only thing
// left to verify.
func TestZZMockExnessWatchlist(t *testing.T) {
	var srv *httptest.Server
	var hitMu sync.Mutex
	var hits []string
	srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitMu.Lock()
		hits = append(hits, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		hitMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/trading/access-point":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"access_point": srv.URL,
				"account_id":   "123",
			})
		case r.URL.Path == "/v1/configuration/accounts/123/instruments":
			_, _ = w.Write([]byte(`{"instruments":["XAUUSD","EURUSD"]}`))
		case strings.HasPrefix(r.URL.Path, "/v1/configuration/accounts/123/instruments/") && strings.HasSuffix(r.URL.Path, "/conditions"):
			code := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/configuration/accounts/123/instruments/"), "/conditions")
			digits := 5
			if code == "XAUUSD" {
				digits = 2
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"description":  "Fake " + code,
				"point_digits": digits,
			})
		case r.URL.Path == "/v1/server-events/accounts/123/ws/ticks":
			c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
				Subprotocols: []string{"exness-ws-protocol"},
			})
			if err != nil {
				return
			}
			defer c.CloseNow()
			ctx := r.Context()
			ticker := time.NewTicker(150 * time.Millisecond)
			defer ticker.Stop()
			deadline := time.NewTimer(3 * time.Second)
			defer deadline.Stop()
			xau, eur := 2000.0, 1.10000
			for {
				select {
				case <-ctx.Done():
					return
				case <-deadline.C:
					c.CloseNow()
					return
				case <-ticker.C:
					xau += 0.01
					eur += 0.00001
					ts := time.Now().Format(time.RFC3339Nano)
					payload := `{"instrument":"XAUUSD","bid":` + strconv.FormatFloat(xau, 'f', 2, 64) +
						`,"ask":` + strconv.FormatFloat(xau+0.10, 'f', 2, 64) +
						`,"timestamp":"` + ts + `"}`
					if err := c.Write(ctx, websocket.MessageText, []byte(payload)); err != nil {
						return
					}
					payload = `{"instrument":"EURUSD","bid":` + strconv.FormatFloat(eur, 'f', 5, 64) +
						`,"ask":` + strconv.FormatFloat(eur+0.00010, 'f', 5, 64) +
						`,"timestamp":"` + ts + `"}`
					if err := c.Write(ctx, websocket.MessageText, []byte(payload)); err != nil {
						return
					}
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	srv.StartTLS()
	defer srv.CloseClientConnections()
	defer srv.Close()

	set := defaultSettings()
	set.Exness.APIKey = "test"
	set.Exness.Secret = strings.Repeat("00", 64)
	set.Exness.AccountID = "123"
	set.Exness.Gateway = srv.URL
	set.Watch = []string{"Exness:XAUUSD", "Exness:EURUSD"}
	set.Charts[0].Symbol, set.Charts[0].Interval = "Exness:XAUUSD", "5m"

	a := newApplication(set, "", market.Binance{HTTP: srv.Client()}, func(f func()) { f() })
	a.start()
	loadDeadline := time.After(10 * time.Second)
	for len(a.exnessList) == 0 {
		select {
		case <-loadDeadline:
			hitMu.Lock()
			t.Logf("hits: %v", hits)
			hitMu.Unlock()
			t.Fatalf("Exness gateway/list did not load: list=%d err=%q", len(a.exnessList), a.exnessErr)
		case <-time.After(50 * time.Millisecond):
		}
	}
	t.Logf("gateway=%q access=%q base=%q list=%d loading=%v failed=%v err=%q", a.exness.Gateway, a.exness.AccessPoint, a.exness.Base, len(a.exnessList), a.exnessLoading, !a.exnessFailed.IsZero(), a.exnessErr)
	t.Logf("feed=%T", a.feedOf("Exness:XAUUSD"))
	t.Logf("quoted=%v quotes=%v infos=%v", a.quotedSymbols(), a.quotes, a.infos)
	a.watchQuotes()
	t.Logf("after watchQuotes quotes=%v infos=%v", a.quotes, a.infos)

	directCtx, directCancel := context.WithTimeout(context.Background(), 3*time.Second)
	directTicks := 0
	directErr := a.exness.Watch(directCtx, set.Watch, func(tk market.Ticker) { directTicks++ })
	directCancel()
	t.Logf("direct Watch ticks=%d err=%v access=%q", directTicks, directErr, a.exness.AccessPoint)

	deadline := time.After(10 * time.Second)
	for {
		ok := true
		for _, id := range set.Watch {
			if a.quotes[id].Last <= 0 || a.infos[id].Tick <= 0 {
				ok = false
			}
		}
		if ok {
			break
		}
		select {
		case <-deadline:
			hitMu.Lock()
			t.Logf("hits: %v", hits)
			hitMu.Unlock()
			for _, id := range set.Watch {
				t.Logf("%s quote=%+v info=%+v", id, a.quotes[id], a.infos[id])
			}
			t.Fatalf("mock Exness watchlist quotes did not load")
		case <-time.After(100 * time.Millisecond):
		}
	}
	for _, id := range set.Watch {
		chg, ok := a.change(id, a.quotes[id])
		t.Logf("%s last=%s change=%v ok=%v q=%+v", id, a.priceText(id, a.quotes[id].Last), chg, ok, a.quotes[id])
	}
}
