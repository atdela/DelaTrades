package trading

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const (
	testExnessKey    = "exnsk-synthetic-example"
	testExnessSecret = "9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a"
)

func newExnessTestClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	cfg := Config{Exchange: Exness, Market: Perpetual, AccountID: "123", APIKey: testExnessKey, Secret: testExnessSecret}
	x := &exnessClient{cfg: cfg, http: srv.Client(), point: srv.URL}
	return &Client{cfg: cfg, http: srv.Client(), host: srv.URL, exness: x}
}

func TestExnessTradingHappyPath(t *testing.T) {
	var mu sync.Mutex
	var orders []exnessOrder
	var positions []exnessPosition
	positions = append(positions, exnessPosition{
		PositionID: "pos1", Direction: "buy", Instrument: "EURUSD",
		Volume: "0.10", OpenPrice: "1.10", State: "open",
		Profit: &exnessProfitAmount{Amount: "12.34", Currency: "USD"},
	})
	orders = append(orders, exnessOrder{
		OrderID: "order1", OrderType: "limit", State: "placed", Direction: "buy",
		Instrument: "EURUSD", Price: "1.10", Volume: "0.10",
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/v1/configuration/accounts/123/account":
			_, _ = w.Write([]byte(`{"settings":{"currency":"USD","leverage":"100"}}`))
		case r.URL.Path == "/v1/trading/accounts/123/snapshot":
			_, _ = w.Write([]byte(`{"orders":` + mustJSON(t, orders) + `,"positions":` + mustJSON(t, positions) + `,"account_state":{"balance":"1000","equity":"1000","used_margin":"0"}}`))
		case r.URL.Path == "/v1/market-data/accounts/123/candles":
			_, _ = w.Write([]byte(`{"candles":[{"time":"2026-12-18T00:00:00Z","close":100}]}`))
		case r.URL.Path == "/v1/trading/accounts/123/positions" && r.Method == http.MethodPost:
			_, _ = w.Write([]byte(`{"operation_id":"op1","status":"accepted"}`))
		case r.URL.Path == "/v1/trading/accounts/123/orders" && r.Method == http.MethodPost:
			_, _ = w.Write([]byte(`{"operation_id":"op2","status":"accepted"}`))
		case strings.HasPrefix(r.URL.Path, "/v1/trading/accounts/123/operations/"):
			_, _ = w.Write([]byte(`{"status":"confirmed"}`))
		case strings.HasPrefix(r.URL.Path, "/v1/trading/accounts/123/positions/pos1"):
			_, _ = w.Write([]byte(`{}`))
		case strings.HasPrefix(r.URL.Path, "/v1/trading/accounts/123/orders/order1"):
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"not_found","error_message":"unexpected"}`))
		}
	}))
	defer srv.Close()
	c := newExnessTestClient(t, srv)

	bal, err := c.Balances(context.Background())
	if err != nil || len(bal) != 1 || bal[0].Asset != "USD" || bal[0].Free != "1000" {
		t.Fatalf("balances: %+v %v", bal, err)
	}
	ps, err := c.Positions(context.Background(), "EURUSD")
	if err != nil || len(ps) != 1 || ps[0].ID != "pos1" || ps[0].Side != "long" || ps[0].Amount != "0.10" {
		t.Fatalf("positions: %+v %v", ps, err)
	}
	if ps[0].UnrealizedPnL != "12.34" {
		t.Fatalf("position unrealized PnL = %q; want 12.34", ps[0].UnrealizedPnL)
	}
	os, err := c.Orders(context.Background(), "EURUSD", false)
	if err != nil || len(os) == 0 || os[0].ID == "" {
		t.Fatalf("orders: %+v %v", os, err)
	}
	// Market order must not carry a price.
	_, err = c.Place(context.Background(), OrderRequest{Symbol: "EURUSD", Side: "sell", Type: "market", Amount: "0.05", ClientID: "testclient1"})
	if err != nil {
		t.Fatal(err)
	}
	// Close uses the position ID endpoint.
	ord, err := c.Close(context.Background(), Position{ID: "pos1", Symbol: "EURUSD", Side: "long", Amount: "0.10", PositionSide: "net"})
	if err != nil || ord.Status != "filled" || ord.Side != "sell" {
		t.Fatalf("close: %+v %v", ord, err)
	}
	// Protect polls the operation and returns the SLTP order.
	prot, err := c.Protect(context.Background(), Position{ID: "pos1", Symbol: "EURUSD", Side: "long", Amount: "0.10", PositionSide: "net", MarkPrice: "100"}, "99", "")
	if err != nil || len(prot) != 1 || prot[0].Type != "stop_loss" || prot[0].Price != "99" {
		t.Fatalf("protect: %+v %v", prot, err)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestExnessClientRequiresAccountID(t *testing.T) {
	cfg := Config{Exchange: Exness, Market: Perpetual, APIKey: "k", Secret: testExnessSecret}
	if _, err := NewClient(cfg, nil); err == nil || !strings.Contains(err.Error(), "account ID") {
		t.Fatalf("expected account ID error, got %v", err)
	}
}

func TestExnessPrivateKeyPEM(t *testing.T) {
	raw, err := hex.DecodeString(testExnessSecret)
	if err != nil || len(raw) != 64 {
		t.Fatalf("test secret is not a 128-hex Ed25519 seed: %v", err)
	}
	seed := raw[:32]
	priv := ed25519.NewKeyFromSeed(seed)
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	got, err := exnessPrivateKey(pemKey)
	if err != nil {
		t.Fatalf("PEM private key rejected: %v", err)
	}
	if !bytes.Equal(got, seed) {
		t.Fatal("PEM private key did not resolve to the Ed25519 seed")
	}
}

func TestExnessTradingUsesGateway(t *testing.T) {
	cfg := Config{
		Exchange: Exness, Market: Perpetual, AccountID: "123",
		APIKey: "test-key", Secret: testExnessSecret, Gateway: "https://gw.example",
	}
	c, err := NewClient(cfg, nil)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if c.host != "https://gw.example" {
		t.Fatalf("client host = %q", c.host)
	}
	if got := c.exnessClient().cfg.Gateway; got != "https://gw.example" {
		t.Fatalf("exness client gateway = %q", got)
	}
}
