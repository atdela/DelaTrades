package main

import (
	"math"
	"strings"
	"testing"

	"candle/trading"
)

// TestRealChartSymbolExness checks the bug behind the "chart and default
// account must both be spot or both perpetual" error: Exness charts are
// perpetual forex/CFDs, but their names do not carry the ".P" suffix crypto
// perpetuals use. They must map to the Exness instrument code, not be treated
// as spot.
func TestRealChartSymbolExness(t *testing.T) {
	perp := trading.Config{Exchange: trading.Exness, Market: trading.Perpetual, Demo: true}
	for _, chart := range []string{"Exness:XAUUSD247", "Exness:XAUUSD", "Exness:EURUSD"} {
		got, err := realChartSymbol(perp, chart)
		if err != nil {
			t.Fatalf("realChartSymbol(%q) with perpetual Exness account: %v", chart, err)
		}
		if want := strings.TrimPrefix(chart, "Exness:"); got != want {
			t.Fatalf("realChartSymbol(%q) = %q, want %q", chart, got, want)
		}
	}

	spot := trading.Config{Exchange: trading.Exness, Market: trading.Spot, Demo: true}
	if _, err := realChartSymbol(spot, "Exness:XAUUSD247"); err == nil {
		t.Fatal("Exness chart accepted by a spot account; want spot/perpetual mismatch")
	}
}

func TestRealChartSymbolCryptoModes(t *testing.T) {
	spot := trading.Config{Exchange: trading.Binance, Market: trading.Spot}
	if got, err := realChartSymbol(spot, "BTCUSDT"); err != nil || got != "BTCUSDT" {
		t.Fatalf("Binance spot BTCUSDT = %q, %v; want BTCUSDT, nil", got, err)
	}
	perp := trading.Config{Exchange: trading.Binance, Market: trading.Perpetual}
	if got, err := realChartSymbol(perp, "BTCUSDT.P"); err != nil || got != "BTCUSDT" {
		t.Fatalf("Binance perpetual BTCUSDT.P = %q, %v; want BTCUSDT, nil", got, err)
	}
}

// TestRealQuoteExnessUsesBalanceCurrency guards the Exness equity bug: the
// account is USD (balances asset "USD") while the symbol ends in USD, but the
// old realQuote only knew crypto quotes and defaulted to USDT. realBalance
// then filtered the USD balance out and reported 0 equity next to a populated
// balances tab.
func TestRealQuoteExnessUsesBalanceCurrency(t *testing.T) {
	a := &application{realTrade: realTradingState{
		Config: trading.Config{Exchange: trading.Exness},
		Symbol: "XAUUSD",
		Balances: []trading.Balance{{
			Asset: "USD", Free: "5162.52", Locked: "0", Total: "5162.52",
		}},
	}}
	if got := a.realQuote(); got != "USD" {
		t.Fatalf("realQuote() = %q, want USD", got)
	}
	balance, free, pnl := a.realBalance()
	if math.Abs(balance-5162.52) > 1e-9 {
		t.Fatalf("realBalance() = %v, want 5162.52 USD", balance)
	}
	if math.Abs(free-5162.52) > 1e-9 {
		t.Fatalf("realBalance() free = %v, want 5162.52", free)
	}
	if pnl != 0 {
		t.Fatalf("realBalance() pnl = %v, want 0", pnl)
	}
}

func TestRealQuoteCryptoUsesSymbolQuote(t *testing.T) {
	a := &application{realTrade: realTradingState{
		Config: trading.Config{Exchange: trading.Binance, Market: trading.Perpetual},
		Symbol: "BTCUSDT",
		Balances: []trading.Balance{{
			Asset: "USDT", Free: "100.00", Locked: "0", Total: "100.00",
		}},
	}}
	if got := a.realQuote(); got != "USDT" {
		t.Fatalf("realQuote() = %q, want USDT", got)
	}
	if balance, _, _ := a.realBalance(); math.Abs(balance-100) > 1e-9 {
		t.Fatalf("realBalance() = %v, want 100 USDT", balance)
	}
}

// TestRealBalanceExnessDoesNotDoubleCountFloatingPnL guards the Exness
// snapshot semantics: Total is account equity (Free + floating PnL), while the
// position list also carries that floating PnL. The old code used Total as the
// balance and added position PnL again, inflating equity; now Exness uses Free
// plus the equity-minus-free residual, and the curve keeps the current PnL.
func TestRealBalanceExnessDoesNotDoubleCountFloatingPnL(t *testing.T) {
	a := &application{realTrade: realTradingState{
		Config: trading.Config{Exchange: trading.Exness},
		Symbol: "EURUSD",
		Balances: []trading.Balance{{
			Asset: "USD", Free: "1000.00", Locked: "0", Total: "1025.00",
		}},
		Positions: []trading.Position{{
			Symbol: "EURUSD", Side: "long", Amount: "0.10",
			EntryPrice: "1.1000", UnrealizedPnL: "25.00",
		}},
	}}
	balance, free, pnl := a.realBalance()
	if math.Abs(balance-1000) > 1e-9 || math.Abs(free-1000) > 1e-9 || math.Abs(pnl-25) > 1e-9 {
		t.Fatalf("realBalance() = %v/%v/%v; want 1000/1000/25", balance, free, pnl)
	}
	st := computeRealStats(trading.Exness, nil, balance, pnl)
	if math.Abs(st.Equity-1025) > 1e-9 {
		t.Fatalf("computeRealStats equity = %v; want 1025 (no double count)", st.Equity)
	}
	if len(st.EquityCurve) == 0 || math.Abs(st.EquityCurve[len(st.EquityCurve)-1]-1025) > 1e-9 {
		t.Fatalf("equity curve = %v; want final 1025 including floating PnL", st.EquityCurve)
	}
}
