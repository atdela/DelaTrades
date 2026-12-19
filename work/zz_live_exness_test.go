package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"candle/market"
)

type zzExnessSettings struct {
	Exness struct {
		AccountID string `json:"AccountID"`
		APIKey    string `json:"APIKey"`
		Secret    string `json:"Secret"`
		Gateway   string `json:"Gateway"`
	} `json:"Exness"`
}

func TestZZLiveExnessWatchlist(t *testing.T) {
	if os.Getenv("ZZ_EXNESS_LIVE") == "" {
		t.Skip("ZZ_EXNESS_LIVE is not set")
	}
	b, err := os.ReadFile("/Users/hd/Library/Application Support/Dela.ai/settings.json")
	if err != nil {
		t.Skip(err)
	}
	var s zzExnessSettings
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	if s.Exness.APIKey == "" || s.Exness.Secret == "" || s.Exness.AccountID == "" {
		t.Skip("no Exness credentials")
	}
	set := defaultSettings()
	set.Exness.APIKey, set.Exness.Secret, set.Exness.AccountID, set.Exness.Gateway = s.Exness.APIKey, s.Exness.Secret, s.Exness.AccountID, s.Exness.Gateway
	if isDefaultExnessGateway(set.Exness.Gateway) {
		fmt.Printf("note: using documented host %s; this account works with it\n", set.Exness.Gateway)
	}
	set.Watch = []string{"Exness:XAUUSD", "Exness:EURUSD"}
	set.Charts[0].Symbol, set.Charts[0].Interval = "Exness:XAUUSD", "5m"
	a := newApplication(set, "", market.Binance{HTTP: &http.Client{Timeout: 30 * time.Second}}, func(f func()) { f() })
	a.start()
	listDeadline := time.After(20 * time.Second)
	for len(a.exnessList) == 0 {
		select {
		case <-listDeadline:
			t.Fatalf("Exness instrument list did not load: err=%q", a.exnessErr)
		case <-time.After(250 * time.Millisecond):
		}
	}
	fmt.Printf("quoted=%v gateway=%s account=%s list=%d\n", a.quotedSymbols(), a.exness.Gateway, a.exness.Account, len(a.exnessList))
	deadline := time.After(45 * time.Second)
	a.watchQuotes()
	a.watchQuotes()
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
			for _, id := range set.Watch {
				fmt.Printf("%s quote=%+v info=%+v\n", id, a.quotes[id], a.infos[id])
			}
			t.Fatalf("watchlist quotes did not load")
		case <-time.After(250 * time.Millisecond):
		}
	}
	for _, id := range set.Watch {
		chg, ok := a.change(id, a.quotes[id])
		fmt.Printf("%s last=%s change=%v ok=%v q=%+v\n", id, a.priceText(id, a.quotes[id].Last), chg, ok, a.quotes[id])
	}
	// Let the ticks stream move, then make sure the quote follows.
	first := a.quotes["Exness:XAUUSD"].Last
	deadline = time.After(20 * time.Second)
	for a.quotes["Exness:XAUUSD"].Last == first {
		select {
		case <-deadline:
			t.Fatal("XAUUSD last price did not move")
		case <-time.After(200 * time.Millisecond):
		}
	}
	fmt.Printf("XAUUSD moved %v -> %v\n", first, a.quotes["Exness:XAUUSD"].Last)
}
