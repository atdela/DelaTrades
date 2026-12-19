package trading

import (
	"errors"
	"testing"
)

func TestExnessOrderSpec(t *testing.T) {
	cases := map[string]float64{
		"XAUUSD247": 100,
		"XAUUSD":    100,
		"EURUSD":    100000,
	}
	for symbol, face := range cases {
		sp, ok := OrderSpec(Exness, symbol)
		if !ok {
			t.Fatalf("OrderSpec(Exness, %q) not found", symbol)
		}
		if sp.Step != 0.01 || sp.MinQty != 0.01 || sp.MaxQty != 200 || sp.Face != face {
			t.Fatalf("OrderSpec(Exness, %q) = %+v, want step 0.01 min 0.01 max 200 face %v", symbol, sp, face)
		}
		if got := sp.MinValue(2000); got != 0.01*face*2000 {
			t.Fatalf("MinValue(%s, 2000) = %v, want %v", symbol, got, 0.01*face*2000)
		}
	}
}

func TestExnessPercentAmountMax(t *testing.T) {
	// A percentage of a large balance at 2000x exceeds the 200-lot exchange
	// maximum; the caller must get a clear max error instead of a huge order.
	_, _, _, err := PercentAmount(Exness, "XAUUSD247", 2000, 1000, 0.5, 2000)
	if !errors.Is(err, ErrAboveMaxQty) {
		t.Fatalf("PercentAmount above max = %v, want ErrAboveMaxQty", err)
	}
	// A small balance/percent produces a legal 0.01-lot minimum.
	amount, unit, notional, err := PercentAmount(Exness, "XAUUSD247", 2000, 1, 0.01, 2000)
	if err != nil {
		t.Fatalf("PercentAmount small = %v", err)
	}
	if amount != "0.01" || unit != "base" || notional <= 0 {
		t.Fatalf("PercentAmount small = %q %q %v, want 0.01 base positive notional", amount, unit, notional)
	}
}
