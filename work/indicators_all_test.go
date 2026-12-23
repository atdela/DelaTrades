package main

import (
	"math"
	"testing"

	"candle/market"
)

var newIndicatorKeys = []string{
	"alma", "swma", "stdev", "variance", "dev", "median", "percentrank",
	"highest", "lowest", "highestbars", "lowestbars", "range", "change",
	"mom", "stoch", "correlation", "tr", "bbw", "kcw", "cmo", "tsi",
	"accdist", "nvi", "pvi",
}

// TestShippedIndicatorsRun runs every shipped indicator script that was added
// after the core set on a synthetic wave, so a wrapper that does not compile,
// throws or draws nothing fails here instead of only in the app.
func TestShippedIndicatorsRun(t *testing.T) {
	bars := make([]market.Bar, 120)
	for i := range bars {
		c := 100 + math.Sin(float64(i)/5)*5 + float64(i)*0.1
		o := c - 0.5
		bars[i] = makeBar(i, o, c+1.2, c-1.2, c)
		bars[i].V = 1000 + float64(i%5)*300
	}
	for _, key := range newIndicatorKeys {
		_, m := runShippedScript(t, key, bars, nil)
		if len(m.Plots) == 0 && len(m.Lines()) == 0 && len(m.Labels()) == 0 && len(m.Boxes()) == 0 {
			t.Errorf("%s produced no drawings", key)
		}
	}
}

// TestNewIndicatorsInCatalog checks the new scripts are registered and listed
// in the catalog alongside the built-ins.
func TestNewIndicatorsInCatalog(t *testing.T) {
	a := readmeApp()
	hits := a.indHits("全部", "")
	keys := make(map[string]bool, len(hits))
	for _, k := range hits {
		keys[k.key] = true
	}
	for _, key := range newIndicatorKeys {
		if !keys[key] {
			t.Errorf("catalog is missing %q", key)
		}
	}
	if len(hits) != 74 {
		t.Errorf("catalog has %d kinds, want 74", len(hits))
	}
}