package main

import "testing"

func TestUltraExecuteRespSucceeded(t *testing.T) {
	cases := []struct {
		status string
		want   bool
	}{
		{"Success", true},
		{"success", true},
		{" Success ", true},
		{"Failed", false},
		{"", false},
	}
	for _, c := range cases {
		got := UltraExecuteResp{Status: c.status, Signature: "sig"}.Succeeded()
		if got != c.want {
			t.Errorf("Succeeded(%q) = %v, want %v", c.status, got, c.want)
		}
	}
}

func TestParseSignal(t *testing.T) {
	if s := parseSignal("MintAbc"); s.Action != "BUY" || s.Mint != "MintAbc" {
		t.Errorf("plain mint: got %+v", s)
	}
	s := parseSignal(`{"action":"sell","mint":" M ","amount":"10"}`)
	if s.Action != "SELL" || s.Mint != "M" || s.Amount != "10" {
		t.Errorf("json sell: got %+v", s)
	}
}
