package market

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const testExnessSecret = "9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a"

func TestExnessSigningTestVector(t *testing.T) {
	payload := []byte(`{"api_key":"exnsk-synthetic-example","idempotency_key":"","timestamp":1773656070123,"sign_version":1,"method":"GET","path":"/v1/trading/access-point?account_id=123456","body_hash":"47DEQpj8HBSa-_TImW-5JCeuQeRkm5NMpJWZG3hSuFU"}`)
	gotPayload := base64.RawURLEncoding.EncodeToString(payload)
	wantPayload := "eyJhcGlfa2V5IjoiZXhuc2stc3ludGhldGljLWV4YW1wbGUiLCJpZGVtcG90ZW5jeV9rZXkiOiIiLCJ0aW1lc3RhbXAiOjE3NzM2NTYwNzAxMjMsInNpZ25fdmVyc2lvbiI6MSwibWV0aG9kIjoiR0VUIiwicGF0aCI6Ii92MS90cmFkaW5nL2FjY2Vzcy1wb2ludD9hY2NvdW50X2lkPTEyMzQ1NiIsImJvZHlfaGFzaCI6IjQ3REVRcGo4SEJTYS1fVEltVy01SkNldVFlUmttNU5NcEpXWkczaFN1RlUifQ"
	if gotPayload != wantPayload {
		t.Fatalf("payload mismatch\n got %s\nwant %s", gotPayload, wantPayload)
	}
	hdr, err := (exnessHeaders{apiKey: "exnsk-synthetic-example", secret: testExnessSecret}).sign("GET", "/v1/trading/access-point?account_id=123456", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := hdr.Get("EXN-SIGN-VERSION"); got != "1" {
		t.Fatalf("sign version %q", got)
	}
	if hdr.Get("EXN-IDEMPOTENCY-KEY") != "" {
		t.Fatalf("idempotency %q", hdr.Get("EXN-IDEMPOTENCY-KEY"))
	}
}

func TestExnessParseCandles(t *testing.T) {
	body := []byte(`{"candles":[
		{"time":"2026-12-18T00:00:00.000Z","open":1.1,"high":1.3,"low":1.0,"close":1.2,"volume":7},
		{"time":"2026-12-18T00:01:00.000Z","bid":{"open":1.2,"high":1.4,"low":1.1,"close":1.3},"ask":{"open":0,"high":0,"low":0,"close":0},"volume":8}
	]}`)
	got, err := parseExnessCandles(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].T != 1797552000000 || got[0].C != 1.2 || got[0].V != 7 {
		t.Fatalf("bars: %+v", got)
	}
	if got[1].C != 1.3 || got[1].V != 8 {
		t.Fatalf("second bar: %+v", got[1])
	}
}

func TestExnessTickAndTimeframes(t *testing.T) {
	if got := exnessTick(5); got != 0.00001 {
		t.Fatalf("tick(5)=%v", got)
	}
	if got := exnessTick(2); got != 0.01 {
		t.Fatalf("tick(2)=%v", got)
	}
	if exnessTimeframes["5m"] != "M5" || exnessPeriods["1h"] != 3_600_000 {
		t.Fatal("timeframe map")
	}
}

func TestExnessKlinesFake(t *testing.T) {
	var hits []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits = append(hits, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/market-data/accounts/123/candles":
			_, _ = w.Write([]byte(`{"candles":[
				{"time":"2026-12-18T00:00:00.000Z","open":1,"high":2,"low":0.5,"close":1.5,"volume":3}
			]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"not_found","error_message":"x"}`))
		}
	}))
	defer srv.Close()
	e := &Exness{HTTP: srv.Client(), APIKey: "k", Secret: testExnessSecret, Account: "123", Base: srv.URL, AccessPoint: srv.URL}
	bars, err := e.Klines(context.Background(), "Exness:EURUSD", "1m", 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(bars) != 1 || bars[0].C != 1.5 {
		t.Fatalf("bars: %+v", bars)
	}
	if len(hits) != 1 || !strings.Contains(hits[0], "/v1/market-data/accounts/123/candles") || !strings.Contains(hits[0], "instrument=EURUSD") {
		t.Fatalf("hits: %v", hits)
	}
	_ = reflect.DeepEqual
}

func TestExnessDiscoveryAndSymbols(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/trading/access-point":
			_, _ = w.Write([]byte(`{"access_point":"` + srv.URL + `","account_id":"123"}`))
		case r.URL.Path == "/v1/configuration/accounts/123/instruments":
			_, _ = w.Write([]byte(`{"instruments":["EURUSD","XAUUSD"]}`))
		case r.URL.Path == "/v1/configuration/accounts/123/instruments/EURUSD/conditions":
			_, _ = w.Write([]byte(`{"description":"Euro / US Dollar","point_digits":5}`))
		case r.URL.Path == "/v1/configuration/accounts/123/instruments/XAUUSD/conditions":
			_, _ = w.Write([]byte(`{"description":"Gold / US Dollar","point_digits":2}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"not_found","error_message":"x"}`))
		}
	}))
	defer srv.Close()
	e := &Exness{HTTP: srv.Client(), APIKey: "k", Secret: testExnessSecret, Account: "123", Gateway: srv.URL}
	got, err := e.Symbols(context.Background(), "Exness:EURUSD", "Exness:XAUUSD")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Tick != 0.00001 || got[1].Tick != 0.01 {
		t.Fatalf("symbols: %+v", got)
	}
	if got[0].Desc != "Euro / US Dollar" || got[1].Desc != "Gold / US Dollar" {
		t.Fatalf("descriptions: %+v", got)
	}
}

func TestExnessInstrumentsUsesAccessPoint(t *testing.T) {
	var gatewayHits, accessHits int
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/trading/access-point":
			gatewayHits++
			_, _ = w.Write([]byte(`{"access_point":"` + srv.URL + `","account_id":"123"}`))
		case "/v1/configuration/accounts/123/instruments":
			accessHits++
			_, _ = w.Write([]byte(`{"instruments":["EURUSD","XAUUSD"]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"not_found","error_message":"x"}`))
		}
	}))
	defer srv.Close()
	e := &Exness{HTTP: srv.Client(), APIKey: "k", Secret: testExnessSecret, Account: "123", Gateway: srv.URL}
	data, err := e.Instruments(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	list, err := ParseExnessList(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("instruments: %+v", list)
	}
	if gatewayHits != 1 || accessHits != 1 {
		t.Fatalf("gateway hits=%d access hits=%d, want 1/1", gatewayHits, accessHits)
	}
}

func TestExnessNameNormalizesCode(t *testing.T) {
	for in, want := range map[string]string{
		"XAUUSD":        "Exness:XAUUSD",
		":XAUUSD":       "Exness:XAUUSD",
		"Exness:XAUUSD": "Exness:XAUUSD",
		"exness:xauusd": "Exness:XAUUSD",
	} {
		if got := ExnessName(in); got != want {
			t.Errorf("ExnessName(%q) = %q, want %q", in, got, want)
		}
	}
	if got, err := exnessCode("Exness::XAUUSD"); err != nil || got != "XAUUSD" {
		t.Errorf("exnessCode(Exness::XAUUSD) = %q, %v", got, err)
	}
}

func TestParseExnessListNormalizesCodes(t *testing.T) {
	body := []byte(`{"instruments":["XAUUSD",":XAUUSD","Exness:XAUUSD","EURUSD"]}`)
	got, err := ParseExnessList(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %+v", got)
	}
	if got[0].ID != "Exness:EURUSD" || got[1].ID != "Exness:XAUUSD" {
		t.Fatalf("ids: %+v", got)
	}
}

func TestExnessWatchRequestsSubprotocol(t *testing.T) {
	var gotSubprotocol string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/server-events/accounts/123/ws/ticks" {
			http.NotFound(w, r)
			return
		}
		gotSubprotocol = r.Header.Get("Sec-WebSocket-Protocol")
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"exness-ws-protocol"}})
		if err != nil {
			return
		}
		defer c.CloseNow()
		ts := time.Now().Format(time.RFC3339Nano)
		_ = c.Write(context.Background(), websocket.MessageText, []byte(`{"instrument":"XAUUSD","bid":1,"ask":2,"timestamp":"`+ts+`"}`))
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}))
	srv.StartTLS()
	defer srv.Close()

	e := &Exness{
		HTTP:        srv.Client(),
		AccessPoint: srv.URL,
		APIKey:      "test",
		Secret:      strings.Repeat("00", 64),
		Account:     "123",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	n := 0
	err := e.watch(ctx, []string{"XAUUSD"}, func(string, float64, float64, int64) error {
		n++
		return nil
	})
	if gotSubprotocol != "exness-ws-protocol" {
		t.Errorf("subprotocol = %q, want exness-ws-protocol", gotSubprotocol)
	}
	if n != 1 {
		t.Errorf("received %d ticks, want 1", n)
	}
	if err == nil {
		t.Errorf("watch returned nil before context deadline")
	}
}

func TestCanonicalExnessSymbol(t *testing.T) {
	for in, want := range map[string]string{
		"Exness:XAUUSD":    "Exness:XAUUSD",
		"Exness::XAUUSD":   "Exness:XAUUSD",
		":XAUUSD":          "Exness:XAUUSD",
		"exness:xauusd":    "Exness:XAUUSD",
		"Exness:XAUUSD247": "Exness:XAUUSD247",
		"Oanda:EURUSD":     "Oanda:EURUSD",
	} {
		if got := CanonicalSymbol(in); got != want {
			t.Errorf("CanonicalSymbol(%q) = %q, want %q", in, got, want)
		}
	}
}
