package market

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// TestZZMockExnessWatchDiscovery checks the real app path: Gateway discovery
// returns the Access Point, then the ticks WebSocket feeds Watch. It uses a
// local fake gateway so no credentials or network are needed.
func TestZZMockExnessWatchDiscovery(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/trading/access-point":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"access_point": srv.URL,
				"account_id":   "123",
			})
		case "/v1/server-events/accounts/123/ws/ticks":
			c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
				Subprotocols: []string{"exness-ws-protocol"},
			})
			if err != nil {
				return
			}
			defer c.CloseNow()
			ctx := r.Context()
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			deadline := time.NewTimer(2 * time.Second)
			defer deadline.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-deadline.C:
					c.CloseNow()
					return
				case <-ticker.C:
					ts := time.Now().Format(time.RFC3339Nano)
					_ = c.Write(ctx, websocket.MessageText, []byte(`{"instrument":"XAUUSD","bid":2000,"ask":2000.10,"timestamp":"`+ts+`"}`))
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	srv.StartTLS()
	defer srv.CloseClientConnections()
	defer srv.Close()

	e := &Exness{
		HTTP:    srv.Client(),
		APIKey:  "test",
		Secret:  testExnessSecret,
		Account: "123",
		Gateway: srv.URL,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	n := 0
	err := e.Watch(ctx, []string{"Exness:XAUUSD", "Exness:EURUSD"}, func(Ticker) { n++ })
	if n == 0 {
		t.Fatalf("no ticks received (err=%v)", err)
	}
	if err == nil {
		t.Errorf("Watch returned nil before the context deadline")
	}
	t.Logf("ticks=%d err=%v", n, err)
}
