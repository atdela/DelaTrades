package trading

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"
)

// TestExnessLiveDemoProtection opens one tiny demo position, attaches a stop
// loss and take profit, verifies both orders, then cancels them and closes the
// position. It runs only with EXNESS_PLACE_ORDER=1.
func TestExnessLiveDemoProtection(t *testing.T) {
	if os.Getenv("EXNESS_PLACE_ORDER") != "1" {
		t.Skip("set EXNESS_PLACE_ORDER=1 to run the demo protection test")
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
		t.Fatalf("aborting: account already has %d position(s)", len(before))
	}
	openOrders, err := c.Orders(ctx, "", false)
	if err != nil {
		t.Fatalf("Orders before: %v", err)
	}
	for _, o := range openOrders {
		if o.Status == "open" {
			t.Fatalf("aborting: account already has open order %s %s %s", o.ID, o.Symbol, o.Type)
		}
	}

	order, err := c.Place(ctx, OrderRequest{Symbol: symbol, Side: "buy", Type: "market", Amount: amount})
	if err != nil {
		t.Fatalf("Place: %v", err)
	}
	t.Logf("placed order id=%s amount=%s", order.ID, order.Amount)

	var pos *Position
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
			t.Fatalf("timed out waiting for fill")
		case <-time.After(500 * time.Millisecond):
		}
	}
	if pos == nil {
		_ = c.Cancel(ctx, order)
		t.Fatalf("no position after placing order %s", order.ID)
	}
	mark, err := c.MarkPrice(ctx, symbol)
	if err != nil {
		_, _ = c.Close(ctx, *pos)
		t.Fatalf("MarkPrice: %v", err)
	}
	markValue, err := strconv.ParseFloat(mark, 64)
	if err != nil || markValue <= 0 {
		_, _ = c.Close(ctx, *pos)
		t.Fatalf("bad mark price %q", mark)
	}
	digits := 5
	if symbol == "XAUUSD" || symbol == "XAGUSD" {
		digits = 2
	}
	stopLoss := fmt.Sprintf("%.*f", digits, markValue*0.98)
	takeProfit := fmt.Sprintf("%.*f", digits, markValue*1.02)
	t.Logf("position id=%s side=%s amount=%s entry=%s mark=%s sl=%s tp=%s", pos.ID, pos.Side, pos.Amount, pos.EntryPrice, mark, stopLoss, takeProfit)

	protected, err := c.Protect(ctx, *pos, stopLoss, takeProfit)
	if err != nil {
		for _, o := range protected {
			_ = c.Cancel(ctx, o)
		}
		_, _ = c.Close(ctx, *pos)
		t.Fatalf("Protect: %v", err)
	}
	valid := false
	if len(protected) == 2 {
		valid = protected[0].Type == "stop_loss" && protected[0].StopLoss == stopLoss &&
			protected[1].Type == "take_profit" && protected[1].TakeProfit == takeProfit
	} else if len(protected) == 1 && protected[0].Type == "sltp" &&
		protected[0].StopLoss == stopLoss && protected[0].TakeProfit == takeProfit {
		valid = true
	}
	if !valid {
		for _, o := range protected {
			_ = c.Cancel(ctx, o)
		}
		_, _ = c.Close(ctx, *pos)
		t.Fatalf("Protect returned unexpected orders: %+v", protected)
	}
	for _, o := range protected {
		t.Logf("protection id=%s type=%s sl=%s tp=%s status=%s", o.ID, o.Type, o.StopLoss, o.TakeProfit, o.Status)
	}

	// Cleanup: remove protection orders and flatten the position.
	for _, o := range protected {
		if err := c.Cancel(ctx, o); err != nil {
			t.Logf("cancel protection %s: %v", o.ID, err)
		}
	}
	if _, err := c.Close(ctx, *pos); err != nil {
		t.Errorf("close position: %v", err)
	}
	var ps []Position
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		ps, err := c.Positions(ctx, symbol)
		if err == nil && len(ps) == 0 {
			t.Log("protection test clean: position flat, protection orders cancelled")
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Errorf("position still open after cleanup: %+v", ps)
}
