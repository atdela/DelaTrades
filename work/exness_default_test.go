package main

import (
	"testing"

	"candle/market"
)

// TestExnessGatewayIsDefault keeps the documented Gateway as a real default:
// new settings and older saved settings with credentials but no Gateway should
// just work instead of leaving the field empty.
func TestExnessGatewayIsDefault(t *testing.T) {
	if got := defaultSettings().Exness.Gateway; got != market.DefaultExnessGateway {
		t.Fatalf("default gateway = %q, want %q", got, market.DefaultExnessGateway)
	}

	for _, data := range []string{
		`{"Exness":{"AccountID":"123","APIKey":"key","Secret":"secret"}}`,
		`{"Exness":{"AccountID":"123","APIKey":"key","Secret":"secret","Gateway":""}}`,
	} {
		s := parseSettings([]byte(data))
		if s.Exness.Gateway != market.DefaultExnessGateway {
			t.Errorf("gateway for %s = %q, want %q", data, s.Exness.Gateway, market.DefaultExnessGateway)
		}
	}

	// Without credentials there is no account to connect, so leaving the
	// gateway empty is fine; the feed would use the default anyway.
	s := parseSettings([]byte(`{"Exness":{"Gateway":""}}`))
	if s.Exness.Gateway != "" {
		t.Errorf("gateway with no credentials = %q, want empty", s.Exness.Gateway)
	}
}
