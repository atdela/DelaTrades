package market

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"
)

// TestExnessLiveRead checks the chart feed's symbol discovery and candle
// fetch against the same Exness demo account OpenAlgo uses. It places nothing.
func TestExnessLiveRead(t *testing.T) {
	key := os.Getenv("EXNESS_API_KEY")
	secret := os.Getenv("EXNESS_PRIVATE_KEY")
	account := os.Getenv("EXNESS_ACCOUNT_ID")
	if key == "" || secret == "" || account == "" {
		t.Skip("EXNESS_API_KEY/EXNESS_PRIVATE_KEY/EXNESS_ACCOUNT_ID not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	e := &Exness{
		HTTP:    &http.Client{Timeout: 20 * time.Second},
		APIKey:  key,
		Secret:  secret,
		Account: account,
	}
	syms, err := e.Symbols(ctx, "Exness:EURUSD", "Exness:XAUUSD")
	if err != nil {
		t.Fatalf("Symbols: %v", err)
	}
	if len(syms) < 2 {
		t.Fatalf("Symbols: got %d, want at least 2: %+v", len(syms), syms)
	}
	for _, s := range syms {
		if s.Tick <= 0 {
			t.Errorf("symbol %s has non-positive tick %v", s.Name, s.Tick)
		}
	}
	for _, tc := range []struct {
		symbol, interval string
	}{
		{"Exness:EURUSD", "5m"},
		{"Exness:EURUSD", "1h"},
		{"Exness:EURUSD", "1d"},
		{"Exness:XAUUSD", "5m"},
	} {
		bars, err := e.Klines(ctx, tc.symbol, tc.interval, 0, 5)
		if err != nil {
			t.Fatalf("Klines %s %s: %v", tc.symbol, tc.interval, err)
		}
		if len(bars) == 0 {
			t.Errorf("Klines %s %s: no bars", tc.symbol, tc.interval)
			continue
		}
		last := bars[len(bars)-1]
		if last.C <= 0 || last.H < last.L {
			t.Errorf("implausible last bar %s %s: %+v", tc.symbol, tc.interval, last)
		}
		t.Logf("%s %s bars=%d last_close=%v last_time=%s", tc.symbol, tc.interval, len(bars), last.C, time.UnixMilli(last.T).UTC().Format(time.RFC3339))
	}
	// Exercise the from/to branch used when scrolling back.
	end := time.Now().Add(-2 * time.Hour).UnixMilli()
	bars, err := e.Klines(ctx, "Exness:EURUSD", "5m", end, 5)
	if err != nil {
		t.Fatalf("Klines historical end: %v", err)
	}
	if len(bars) == 0 {
		t.Error("Klines historical end: no bars")
	} else {
		t.Logf("historical 5m bars=%d last_time=%s", len(bars), time.UnixMilli(bars[len(bars)-1].T).UTC().Format(time.RFC3339))
	}
}
