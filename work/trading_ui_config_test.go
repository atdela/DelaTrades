package main

import (
	"testing"

	"candle/market"
	"candle/trading"
)

func TestDefaultTradingUIConfigsAndApply(t *testing.T) {
	set := defaultSettings()
	if len(set.TradingUIConfigs) != 3 || set.ActiveTradingUI != "Classic" {
		t.Fatalf("default layouts = %d active %q; want 3 and Classic", len(set.TradingUIConfigs), set.ActiveTradingUI)
	}
	for _, name := range tradingUIConfigOrder {
		if _, ok := set.TradingUIConfigs[name]; !ok {
			t.Fatalf("missing layout %q", name)
		}
	}

	a := newApplication(set, "", market.Binance{}, func(f func()) { f() })
	a.trading.Config = trading.Config{Exchange: trading.Exness, Market: trading.Perpetual, Demo: true}
	setConfig := func(name string, f func(*tradingUIConfig)) {
		c := a.set.TradingUIConfigs[name]
		f(&c)
		a.set.TradingUIConfigs[name] = c
	}
	setConfig("Classic", func(c *tradingUIConfig) { c.DefaultAmount = "0.01"; c.DefaultPrice = "2000" })
	a.applyTradingUIConfig("Classic")
	if a.trading.Side != "buy" || a.trading.Kind != "market" || a.trading.QuantityUnit != "lots" ||
		a.trading.Amount != "0.01" || a.trading.Price != "2000" {
		t.Fatalf("Classic apply = %+v", a.trading)
	}

	setConfig("Compact", func(c *tradingUIConfig) { c.DefaultAmount = "0.01"; c.DefaultPrice = "2000" })
	a.applyTradingUIConfig("Compact")
	cfg := a.tradingUIConfig()
	if cfg.ShowQuantityUnit || cfg.ShowMarginFields || cfg.ShowNotes || !cfg.ShowOrderSpecs {
		t.Fatalf("Compact visibility = %+v; want unit/margin/notes hidden, specs shown", cfg)
	}
	if a.trading.Side != "buy" || a.trading.Kind != "market" || a.trading.QuantityUnit != "lots" ||
		a.trading.Amount != "0.01" || a.trading.Price != "2000" {
		t.Fatalf("Compact apply = %+v", a.trading)
	}

	a.applyTradingUIConfig("Advanced")
	if a.trading.Kind != "limit" {
		t.Fatalf("Advanced default kind = %q; want limit", a.trading.Kind)
	}
	cfg = a.tradingUIConfig()
	if !cfg.ShowQuantityUnit || !cfg.ShowMarginFields || !cfg.ShowNotes || !cfg.ShowOrderSpecs {
		t.Fatalf("Advanced visibility = %+v; want all shown", cfg)
	}

	// Exness always uses lots; a crypto "lots" default is base.
	setConfig("Classic", func(c *tradingUIConfig) { c.DefaultQuantityUnit = "base" })
	a.trading.Config = trading.Config{Exchange: trading.Exness, Market: trading.Perpetual, Demo: true}
	a.applyTradingUIConfig("Classic")
	if a.trading.QuantityUnit != "lots" {
		t.Fatalf("Exness quantity unit = %q; want lots", a.trading.QuantityUnit)
	}
	a.trading.Config = trading.Config{Exchange: trading.Binance, Market: trading.Perpetual}
	setConfig("Classic", func(c *tradingUIConfig) { c.DefaultQuantityUnit = "lots" })
	a.applyTradingUIConfig("Classic")
	if a.trading.QuantityUnit != "base" {
		t.Fatalf("crypto quantity unit = %q; want base", a.trading.QuantityUnit)
	}
}

func TestEnsureTradingUIConfigsMigratesOldSettings(t *testing.T) {
	s := settings{ActiveTradingUI: ""}
	ensureTradingUIConfigs(&s)
	if len(s.TradingUIConfigs) != 3 || s.ActiveTradingUI != "Classic" {
		t.Fatalf("migrated layouts = %d active %q; want 3 and Classic", len(s.TradingUIConfigs), s.ActiveTradingUI)
	}
	// An active name that no longer exists falls back to Classic.
	s.ActiveTradingUI = "removed"
	ensureTradingUIConfigs(&s)
	if s.ActiveTradingUI != "Classic" {
		t.Fatalf("missing active layout = %q; want Classic", s.ActiveTradingUI)
	}
}
