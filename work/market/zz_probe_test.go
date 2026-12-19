package market

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"
)

type zzWatchSettings struct {
	Exness struct {
		AccountID string `json:"AccountID"`
		APIKey    string `json:"APIKey"`
		Secret    string `json:"Secret"`
		Gateway   string `json:"Gateway"`
	} `json:"Exness"`
}

func TestZZProbeExnessMultiWatch(t *testing.T) {
	b, _ := os.ReadFile("/Users/hd/Library/Application Support/OpenBar/settings.json")
	var s zzWatchSettings
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	e := &Exness{HTTP: &http.Client{Timeout: 20 * time.Second}, APIKey: s.Exness.APIKey, Secret: s.Exness.Secret, Account: s.Exness.AccountID, Gateway: s.Exness.Gateway}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	n := map[string]int{}
	err := e.watch(ctx, []string{"XAUUSD", "EURUSD"}, func(instrument string, bid, ask float64, at int64) error {
		n[instrument]++
		if len(n) < 5 || (n[instrument]%50 == 0) {
			fmt.Printf("tick %s bid=%v ask=%v at=%d count=%d\n", instrument, bid, ask, at, n[instrument])
		}
		return nil
	})
	t.Logf("counts=%v err=%v", n, err)
	if len(n) < 2 {
		t.Errorf("expected both instruments, got %v", n)
	}
}

func TestZZProbeExnessWeirdSymbol(t *testing.T) {
	b, _ := os.ReadFile("/Users/hd/Library/Application Support/OpenBar/settings.json")
	var s zzWatchSettings
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	e := &Exness{HTTP: &http.Client{Timeout: 20 * time.Second}, APIKey: s.Exness.APIKey, Secret: s.Exness.Secret, Account: s.Exness.AccountID, Gateway: s.Exness.Gateway}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	n := map[string]int{}
	err := e.watch(ctx, []string{"XAUUSD247", "XAUUSD"}, func(instrument string, bid, ask float64, at int64) error {
		n[instrument]++
		if n[instrument] < 3 || n[instrument]%20 == 0 {
			t.Logf("tick %s bid=%v ask=%v count=%d", instrument, bid, ask, n[instrument])
		}
		return nil
	})
	t.Logf("counts=%v err=%v", n, err)
}
