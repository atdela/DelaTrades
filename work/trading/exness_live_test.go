package trading

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestExnessLiveReadonly exercises the signed client against a real Exness
// demo account without placing an order. It skips unless the caller exports
// EXNESS_API_KEY, EXNESS_PRIVATE_KEY and EXNESS_ACCOUNT_ID. It prints only
// counts and non-secret account data.
func TestExnessLiveReadonly(t *testing.T) {
	key := os.Getenv("EXNESS_API_KEY")
	secret := os.Getenv("EXNESS_PRIVATE_KEY")
	account := os.Getenv("EXNESS_ACCOUNT_ID")
	if key == "" || secret == "" || account == "" {
		t.Skip("EXNESS_API_KEY/EXNESS_PRIVATE_KEY/EXNESS_ACCOUNT_ID not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	c, err := NewClient(Config{Exchange: Exness, Market: Perpetual, AccountID: account, APIKey: key, Secret: secret}, nil)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	bal, err := c.Balances(ctx)
	if err != nil {
		t.Fatalf("Balances: %v", err)
	}
	positions, err := c.Positions(ctx, "")
	if err != nil {
		t.Fatalf("Positions: %v", err)
	}
	orders, err := c.Orders(ctx, "", false)
	if err != nil {
		t.Fatalf("Orders: %v", err)
	}
	mark, err := c.MarkPrice(ctx, "EURUSD")
	if err != nil {
		t.Fatalf("MarkPrice EURUSD: %v", err)
	}
	history, err := c.Orders(ctx, "EURUSD", true)
	if err != nil {
		t.Fatalf("Order history: %v", err)
	}
	eurusdPositions, err := c.Positions(ctx, "EURUSD")
	if err != nil {
		t.Fatalf("EURUSD positions: %v", err)
	}
	leverage, err := c.AccountLeverages(ctx, "EURUSD")
	if err != nil {
		t.Fatalf("AccountLeverages: %v", err)
	}
	mode, err := c.PositionMode(ctx)
	if err != nil {
		t.Fatalf("PositionMode: %v", err)
	}
	t.Logf("balances=%d positions=%d active_orders=%d history_orders=%d eurusd_positions=%d eurusd_mark=%s leverage=%v mode=%s",
		len(bal), len(positions), len(orders), len(history), len(eurusdPositions), mark, leverage, mode)
	for _, b := range bal {
		t.Logf("balance asset=%s free=%s locked=%s total=%s", b.Asset, b.Free, b.Locked, b.Total)
	}
	for _, p := range positions {
		t.Logf("position symbol=%s side=%s amount=%s entry=%s id=%s", p.Symbol, p.Side, p.Amount, p.EntryPrice, p.ID)
	}
	for _, o := range orders {
		t.Logf("order id=%s symbol=%s side=%s type=%s status=%s amount=%s", o.ID, o.Symbol, o.Side, o.Type, o.Status, o.Amount)
	}
}
