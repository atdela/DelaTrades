package main

import (
	"sort"

	"candle/trading"
)

// tradingUIConfig is the order ticket's field visibility and defaults. The
// map key is the layout name; Classic/Compact/Advanced are built in, and the
// user can edit any of them in Settings > Trading Interface.
type tradingUIConfig struct {
	ShowQuantityUnit    bool   `json:"showQuantityUnit"`
	ShowOrderSpecs      bool   `json:"showOrderSpecs"`
	ShowMarginFields    bool   `json:"showMarginFields"`
	ShowNotes           bool   `json:"showNotes"`
	DefaultSide         string `json:"defaultSide"`         // buy/sell
	DefaultKind         string `json:"defaultKind"`         // market/limit
	DefaultQuantityUnit string `json:"defaultQuantityUnit"` // lots/base/quote
	DefaultAmount       string `json:"defaultAmount"`
	DefaultPrice        string `json:"defaultPrice"`
}

var tradingUIConfigOrder = []string{"Classic", "Compact", "Advanced"}

func defaultTradingUIConfig(name string) (tradingUIConfig, bool) {
	base := func(kind string) tradingUIConfig {
		return tradingUIConfig{
			ShowQuantityUnit:    true,
			ShowOrderSpecs:      true,
			ShowMarginFields:    true,
			ShowNotes:           true,
			DefaultSide:         "buy",
			DefaultKind:         kind,
			DefaultQuantityUnit: "lots",
		}
	}
	switch name {
	case "Classic":
		c := base("market")
		return c, true
	case "Compact":
		c := base("market")
		c.ShowQuantityUnit = false
		c.ShowMarginFields = false
		c.ShowNotes = false
		return c, true
	case "Advanced":
		c := base("limit")
		return c, true
	}
	return tradingUIConfig{}, false
}

func defaultTradingUIConfigs() map[string]tradingUIConfig {
	out := make(map[string]tradingUIConfig, len(tradingUIConfigOrder))
	for _, name := range tradingUIConfigOrder {
		if c, ok := defaultTradingUIConfig(name); ok {
			out[name] = c
		}
	}
	return out
}

func ensureTradingUIConfigs(s *settings) {
	if len(s.TradingUIConfigs) == 0 {
		s.TradingUIConfigs = defaultTradingUIConfigs()
		s.ActiveTradingUI = "Classic"
		return
	}
	if _, ok := s.TradingUIConfigs[s.ActiveTradingUI]; !ok {
		if _, ok := s.TradingUIConfigs["Classic"]; ok {
			s.ActiveTradingUI = "Classic"
		} else {
			for name := range s.TradingUIConfigs {
				s.ActiveTradingUI = name
				break
			}
		}
	}
}

func cloneTradingUIConfigs(in map[string]tradingUIConfig) map[string]tradingUIConfig {
	if in == nil {
		return nil
	}
	out := make(map[string]tradingUIConfig, len(in))
	for name, cfg := range in {
		out[name] = cfg
	}
	return out
}

func (a *application) tradingUIConfig() tradingUIConfig {
	if a.set.TradingUIConfigs == nil {
		if c, ok := defaultTradingUIConfig("Classic"); ok {
			return c
		}
		return tradingUIConfig{}
	}
	if cfg, ok := a.set.TradingUIConfigs[a.set.ActiveTradingUI]; ok {
		return cfg
	}
	if cfg, ok := a.set.TradingUIConfigs["Classic"]; ok {
		return cfg
	}
	for _, cfg := range a.set.TradingUIConfigs {
		return cfg
	}
	return tradingUIConfig{}
}

// tradingUIConfigOptions lists the layouts in a stable order, with any extra
// saved layouts after the built-ins.
func (a *application) tradingUIConfigOptions() []option {
	opts := make([]option, 0, len(a.set.TradingUIConfigs))
	seen := make(map[string]bool, len(a.set.TradingUIConfigs))
	for _, name := range tradingUIConfigOrder {
		if _, ok := a.set.TradingUIConfigs[name]; ok {
			opts = append(opts, option{key: name, label: name})
			seen[name] = true
		}
	}
	var extra []string
	for name := range a.set.TradingUIConfigs {
		if !seen[name] {
			extra = append(extra, name)
		}
	}
	sort.Strings(extra)
	for _, name := range extra {
		opts = append(opts, option{key: name, label: name})
	}
	return opts
}

// normalizeTradingUnit keeps Exness on lots and maps a generic "lots" default
// to base for the crypto venues that quote in base/quote amounts.
func normalizeTradingUnit(cfg trading.Config, unit string) string {
	if cfg.Exchange == trading.Exness {
		return "lots"
	}
	if unit == "quote" {
		return "quote"
	}
	return "base"
}

// applyTradingUIConfig switches the active layout and loads its defaults into
// the order form. The user can still edit the ticket after switching.
func (a *application) applyTradingUIConfig(name string) {
	cfg, ok := a.set.TradingUIConfigs[name]
	if !ok {
		return
	}
	a.set.ActiveTradingUI = name
	s := &a.trading
	side := cfg.DefaultSide
	if side != "buy" && side != "sell" {
		side = "buy"
	}
	kind := cfg.DefaultKind
	if kind != "market" && kind != "limit" {
		kind = "market"
	}
	s.Side = side
	s.Kind = kind
	s.QuantityUnit = normalizeTradingUnit(s.Config, cfg.DefaultQuantityUnit)
	s.Amount = cfg.DefaultAmount
	s.Price = cfg.DefaultPrice
	a.publishUI()
}

func (a *application) resetTradingUIConfig() {
	if cfg, ok := defaultTradingUIConfig(a.set.ActiveTradingUI); ok {
		a.set.TradingUIConfigs[a.set.ActiveTradingUI] = cfg
		a.publishUI()
	}
}
