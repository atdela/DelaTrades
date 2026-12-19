package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"candle/market"
	"candle/trading"
)

func TestExnessProfileIdentityIncludesAccount(t *testing.T) {
	a := trading.Config{Exchange: trading.Exness, Market: trading.Perpetual, AccountID: "11001301203", Demo: true}
	b := trading.Config{Exchange: trading.Exness, Market: trading.Perpetual, AccountID: "11001301204", Demo: true}
	if sameTradingProfile(a, b) {
		t.Fatal("Exness profiles for different account IDs must not match")
	}
	if trading.ProfileID(a) == trading.ProfileID(b) {
		t.Fatal("Exness profiles for different account IDs must not share a profile ID")
	}
}

func TestExnessTradingAccountLabelsShowAccount(t *testing.T) {
	c := trading.Config{
		Exchange: trading.Exness, Market: trading.Perpetual,
		AccountID: "11001301203", Demo: true, APIKey: "k", Secret: "s",
	}
	if got := brokerName(trading.Exness); got != "Exness" {
		t.Fatalf("brokerName(Exness) = %q", got)
	}
	if got := tradingAccountName(c); !strings.Contains(got, "11001301203") {
		t.Fatalf("tradingAccountName = %q, missing account ID", got)
	}
	if got := tradingAccountKind(c); !strings.Contains(got, "Forex/CFD") || !strings.Contains(got, "11001301203") {
		t.Fatalf("tradingAccountKind = %q, missing market or account ID", got)
	}
}

func TestExnessOrderRequestUsesLots(t *testing.T) {
	a, _ := tradingTestApp()
	a.trading.Config = trading.Config{
		Exchange: trading.Exness, Market: trading.Perpetual, Demo: true,
		AccountID: "11001301203", APIKey: "k", Secret: "s", Gateway: "https://gw.example",
	}
	a.trading.Symbol, a.trading.Side, a.trading.Kind = "EURUSD", "buy", "market"
	a.trading.Amount, a.trading.QuantityUnit = "0.1", "lots"

	r, display, unit, err := a.tradeOrderRequest()
	if err != nil {
		t.Fatalf("Exness lots order: %v", err)
	}
	if r.Amount != "0.1" || r.QuantityUnit != "base" {
		t.Fatalf("Exness wire order = %+v, want 0.1 base", r)
	}
	if display != "0.1" || unit != "合约手数" {
		t.Fatalf("Exness display = %q / %q, want 0.1 / 合约手数", display, unit)
	}
}

func TestExnessPanelsRenderAccountAndLots(t *testing.T) {
	a, _ := tradingTestApp()
	a.trading.Config = trading.Config{
		Exchange: trading.Exness, Market: trading.Perpetual, Demo: true,
		AccountID: "11001301203", APIKey: "k", Secret: "s",
	}
	a.trading.Symbol, a.trading.Side, a.trading.Kind = "EURUSD", "buy", "market"
	a.trading.Amount, a.trading.QuantityUnit = "0.1", "lots"

	a.trading.Tab = "config"
	tt := newTester(a, true)
	tt.Frame()
	text := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{"Exness 账号", "11001301203", "Private Key", "Gateway"} {
		if !strings.Contains(text, want) {
			t.Fatalf("Exness config panel missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "API Passphrase") {
		t.Fatalf("Exness config panel unexpectedly shows a passphrase:\n%s", text)
	}

	a.trading.Tab = "place"
	tt = newTester(a, true)
	text = strings.Join(tt.Texts(), "\n")
	if !strings.Contains(text, "合约手数") || !strings.Contains(text, "Exness 数量为合约手数") {
		t.Fatalf("Exness order panel does not use lots:\n%s", text)
	}
}

func TestSaveExnessProfileAcceptsHexAndPEM(t *testing.T) {
	pem := "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"
	for _, tc := range []struct {
		name   string
		secret string
	}{
		{"hex", strings.Repeat("a", 128)},
		{"pem", pem},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := testApp()
			dir := t.TempDir()
			a.file = filepath.Join(dir, "settings.json")
			a.indDir = filepath.Join(dir, "icons")
			if err := os.MkdirAll(a.indDir, 0o755); err != nil {
				t.Fatal(err)
			}
			a.trading.Config = trading.Config{
				Exchange: trading.Exness, Market: trading.Perpetual, Demo: true,
				AccountID: "11001301203", APIKey: "test-key", Secret: tc.secret, Gateway: "https://gw.example",
			}
			a.saveTradingProfile()
			if a.trading.Message != "账户配置已保存到本机" {
				t.Fatalf("save failed: %s", a.trading.Message)
			}
			if len(a.trading.Profiles) != 1 {
				t.Fatalf("profiles = %d, want 1", len(a.trading.Profiles))
			}
			if got := a.trading.Profiles[0].AccountID; got != "11001301203" {
				t.Fatalf("saved account ID = %q", got)
			}
			if got := a.trading.Profiles[0].Gateway; got != "https://gw.example" {
				t.Fatalf("saved gateway = %q", got)
			}
			loaded, err := trading.LoadConfigs(a.tradingPath())
			if err != nil {
				t.Fatalf("reload saved configs: %v", err)
			}
			if len(loaded) != 1 || loaded[0].Gateway != "https://gw.example" {
				t.Fatalf("gateway did not persist: %+v", loaded)
			}
		})
	}
}

func TestApplyExnessCopiesGateway(t *testing.T) {
	a := testApp()
	a.set.Exness = exnessSettings{
		AccountID: "11001301203", APIKey: "test-key",
		Secret: strings.Repeat("a", 128), Gateway: "https://gw.example",
	}
	a.applyExness()
	if a.exness.Gateway != "https://gw.example" {
		t.Fatalf("data client gateway = %q", a.exness.Gateway)
	}
}

func TestExnessCacheFileNameIncludesGateway(t *testing.T) {
	a := exnessCacheFile(t.TempDir(), "123", "https://a.example")
	b := exnessCacheFile(t.TempDir(), "123", "https://b.example")
	if a == b {
		t.Fatal("cache filename does not include the gateway")
	}
	if !strings.HasSuffix(a, ".json") || !strings.HasSuffix(b, ".json") {
		t.Fatalf("cache filenames not json: %q %q", a, b)
	}
}

func TestSymbolSearchBrowseIncludesExness(t *testing.T) {
	a := testApp()
	a.exnessList = []market.Instrument{{ID: "Exness:EURUSD", Code: "EURUSD", Name: "Euro/US Dollar"}}
	a.exnessKinds = map[string]string{"Exness:EURUSD": "exness_forex"}
	a.searchGen++
	a.openSymSearch("")
	tt := newTester(a, true)
	tt.Frame()
	text := strings.Join(tt.Texts(), "\n")
	if !strings.Contains(text, "Exness:EURUSD") {
		t.Fatalf("Exness missing from symbol search browse:\n%s", text)
	}
	if !strings.Contains(text, "Exness") {
		t.Fatalf("Exness section missing from symbol search browse:\n%s", text)
	}
}

func TestNormalizeExnessGateway(t *testing.T) {
	cases := map[string]string{
		" https://example.com/ ": "https://example.com",
		"example.com":            "https://example.com",
		"http://example.com":     "http://example.com",
		"":                       "",
	}
	for in, want := range cases {
		if got := normalizeExnessGateway(in); got != want {
			t.Errorf("normalizeExnessGateway(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestExnessResetDiscovery(t *testing.T) {
	e := &market.Exness{Base: "http://old", AccessPoint: "http://old/point"}
	e.ResetDiscovery()
	if e.Base != "" || e.AccessPoint != "" {
		t.Fatalf("ResetDiscovery left Base=%q AccessPoint=%q", e.Base, e.AccessPoint)
	}
}
