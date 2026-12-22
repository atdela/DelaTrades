package market

import "testing"

func TestExnessPageWindow(t *testing.T) {
	cases := map[string]int64{
		"MN":  400,
		"W1":  1000,
		"D1":  1000,
		"H1":  1000,
		"M15": 1000,
		"M1":  1000,
	}
	for tf, want := range cases {
		if got := exnessPageWindow(tf, 1000); got != want {
			t.Errorf("exnessPageWindow(%q, 1000) = %d, want %d", tf, got, want)
		}
	}
	if got := exnessPageWindow("MN", 400); got != 400 {
		t.Errorf("MN 400 = %d, want 400", got)
	}
}
