package trading

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestExnessLiveDemoOrder places one tiny market order on the configured
// Exness demo account, waits for the fill, and closes it. It runs only with
// EXNESS_PLACE_ORDER=1 so normal tests can never touch a live venue.
func TestExnessLiveDemoOrder(t *testing.T) {
	if os.Getenv("EXNESS_PLACE_ORDER") != "1" {
		t.Skip("set EXNESS_PLACE_ORDER=1 to run the demo order test")
	}
	key := os.Getenv("EXNESS_API_KEY")
	secret := os.Getenv("EXNESS_PRIVATE_KEY")
	account := os.Getenv("EXNESS_ACCOUNT_ID")
	symbol := os.Getenv("EXNESS_TEST_SYMBOL")
	if symbol == "" {
		symbol = "EURUSD"
	}
	amount := os.Getenv("EXNESS_TEST_VOLUME")
	if amount == "" {
		amount = "0.01"
	}
	if key == "" || secret == "" || account == "" {
		t.Skip("EXNESS_API_KEY/EXNESS_PRIVATE_KEY/EXNESS_ACCOUNT_ID not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	c, err := NewClient(Config{Exchange: Exness, Market: Perpetual, AccountID: account, APIKey: key, Secret: secret}, nil)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	before, err := c.Positions(ctx, "")
	if err != nil {
		t.Fatalf("Positions before: %v", err)
	}
	if len(before) != 0 {
		t.Fatalf("aborting: account already has %d position(s); refusing to add to them", len(before))
	}

	order, err := c.Place(ctx, OrderRequest{Symbol: symbol, Side: "buy", Type: "market", Amount: amount})
	if err != nil {
		t.Fatalf("Place %s %s: %v", symbol, amount, err)
	}
	t.Logf("placed order id=%s client_id=%s type=%s amount=%s status=%s", order.ID, order.ClientID, order.Type, order.Amount, order.Status)

	var pos *Position
	var ps []Position
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		ps, err := c.Positions(ctx, symbol)
		if err == nil {
			for i := range ps {
				if ps[i].Amount != "0" {
					p := ps[i]
					pos = &p
					break
				}
			}
		}
		if pos != nil {
			break
		}
		select {
		case <-ctx.Done():
			_ = c.Cancel(ctx, order)
			t.Fatalf("timed out waiting for fill; cancelled order %s: %v", order.ID, ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
	if pos == nil {
		_ = c.Cancel(ctx, order)
		t.Fatalf("no position after placing order %s; order was cancelled", order.ID)
	}
	t.Logf("filled position id=%s symbol=%s side=%s amount=%s entry=%s", pos.ID, pos.Symbol, pos.Side, pos.Amount, pos.EntryPrice)

	closed, err := c.Close(ctx, *pos)
	if err != nil {
		t.Fatalf("Close position %s: %v", pos.ID, err)
	}
	t.Logf("closed order id=%s side=%s amount=%s status=%s", closed.ID, closed.Side, closed.Amount, closed.Status)

	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		ps, err := c.Positions(ctx, symbol)
		if err == nil && len(ps) == 0 {
			t.Log("position closed cleanly")
			return
		}
		select {
		case <-time.After(500 * time.Millisecond):
		}
	}
	t.Errorf("position still open after close: %+v", ps)
}
