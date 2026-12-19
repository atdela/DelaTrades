package market

import (
	"context"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"
)

// TestForceOrdersLive follows Binance's liquidations for 30 seconds: every
// market's, and BTCUSDT's by its own stream, as Dela.ai does. Binance sends
// nothing while there are none. CANDLE_LIVE=1 turns it on.
func TestForceOrdersLive(t *testing.T) {
	if os.Getenv("CANDLE_LIVE") == "" {
		t.Skip("CANDLE_LIVE is not set")
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = SystemProxy
	p := Perp{HTTP: &http.Client{Transport: tr, Timeout: 30 * time.Second}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var mu sync.Mutex
	var all, btc []ForceOrder
	go p.StreamForceOrders(ctx, "BTCUSDT.P", func(o ForceOrder) { mu.Lock(); btc = append(btc, o); mu.Unlock() })
	err := streamFrom(ctx, p.HTTP, p.ws()+"/market/ws/!forceOrder@arr", func(data []byte) error {
		o, err := parseForceOrder(data)
		if err == nil {
			mu.Lock()
			all = append(all, o)
			mu.Unlock()
		}
		return err
	})
	mu.Lock()
	defer mu.Unlock()
	t.Logf("in 30s: %d liquidations on every market, %d on BTCUSDT (%v)", len(all), len(btc), err)
	if len(all) == 0 {
		t.Fatal("none on any market in 30 seconds")
	}
	for _, o := range append(all, btc...) {
		side := "short"
		if o.Sell {
			side = "long"
		}
		t.Logf("  %s %s %v @ %v = $%.0f, %v late", o.Symbol, side, o.Qty, o.Price, o.Price*o.Qty, time.Since(time.UnixMilli(o.T)).Round(time.Millisecond))
		if o.Price <= 0 || o.Qty <= 0 || time.Since(time.UnixMilli(o.T)) > time.Minute {
			t.Errorf("%+v", o)
		}
	}
}
