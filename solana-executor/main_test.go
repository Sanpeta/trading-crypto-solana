package main

import (
	"testing"
	"time"
)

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

func TestBuildDryRunFill(t *testing.T) {
	order := UltraOrderResp{InAmount: "10000000", OutAmount: " 813498 ", InUsdValue: 1.9, OutUsdValue: 1.85}
	f := buildDryRunFill(order, "BUY", "MintXYZ123", time.Unix(1700000000, 0))
	if !f.DryRun || f.Action != "BUY" || f.Mint != "MintXYZ123" {
		t.Fatalf("unexpected fill: %+v", f)
	}
	if f.InAmount != "10000000" || f.OutAmount != "813498" || f.InUsdValue != 1.9 {
		t.Errorf("amounts not copied from quote: %+v", f)
	}
	if f.Signature != "DRYRUN-1700000000-MintXY" {
		t.Errorf("signature = %q", f.Signature)
	}
}

func TestEnvBool(t *testing.T) {
	t.Setenv("X_BOOL", "TRUE")
	if !envBool("X_BOOL", false) {
		t.Error("TRUE should be true")
	}
	t.Setenv("X_BOOL", "garbage")
	if envBool("X_BOOL", false) {
		t.Error("garbage should fall back to default")
	}
}

func TestImpactFraction(t *testing.T) {
	// real Ultra response shape: priceImpact in percent, priceImpactPct as a fraction string
	o := UltraOrderResp{PriceImpact: -0.3535, PriceImpactPct: "-0.003535"}
	if got := o.ImpactFraction(); got < 0.0035349 || got > 0.0035351 {
		t.Errorf("ImpactFraction = %v, want 0.003535", got)
	}
	o.PriceImpactPct = "" // fallback to percent / 100
	if got := o.ImpactFraction(); got < 0.0035349 || got > 0.0035351 {
		t.Errorf("fallback ImpactFraction = %v, want 0.003535", got)
	}
}

func TestStaleSignals(t *testing.T) {
	now := time.UnixMilli(1_700_000_100_000)
	fresh := StreamMsg{ID: "1700000095000-0"} // 5s old
	old := StreamMsg{ID: "1700000000000-3"}   // 100s old
	if stale(fresh, 30*time.Second, now) {
		t.Error("fresh signal marked stale")
	}
	if !stale(old, 30*time.Second, now) {
		t.Error("old signal not marked stale")
	}
	if stale(old, 0, now) {
		t.Error("maxAge=0 must disable the check")
	}
	if got := old.Age(now); got != 100*time.Second {
		t.Errorf("Age = %v", got)
	}
}

func TestNextCursor(t *testing.T) {
	if got := nextCursor("0", "5-1"); got != "5-1" {
		t.Errorf("got %q", got)
	}
	if got := nextCursor("5-1", ""); got != ">" {
		t.Errorf("drained pending should switch to >, got %q", got)
	}
	if got := nextCursor(">", "9-0"); got != ">" {
		t.Errorf("got %q", got)
	}
}
