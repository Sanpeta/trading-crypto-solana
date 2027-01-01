package main

import (
	"strings"
	"testing"
	"time"
)

var ladder = []Step{{0.30, 0.50}, {0.80, 0.25}}

// held is a position with 1000 tokens bought and `left` still there.
func held(left string, peak float64) *Position {
	return &Position{Mint: "M", InitialAmount: "1000", Amount: left, EntryUsd: 10, PeakPnlPct: peak}
}

func TestDecide(t *testing.T) {
	base := ExitRules{TakeProfit: 0.20, StopLoss: 0.10, TrailActivate: 0.10, TrailDrop: 0.06}
	even := base
	even.Breakeven = 0.08
	steps := base
	steps.Ladder = ladder
	everything := base
	everything.Ladder = []Step{{0.30, 0.50}, {0.80, 0.50}}

	for _, c := range []struct {
		name   string
		rules  ExitRules
		left   string
		peak   float64
		pnl    float64
		reason string
		amount string
	}{
		{"nothing to do", base, "1000", 0.05, 0.05, "", ""},
		{"stop loss", base, "1000", 0, -0.10, "stop_loss", "1000"},
		{"take profit sells all", base, "1000", 0.20, 0.20, "take_profit", "1000"},
		{"trailing", base, "1000", 0.15, 0.09, "trailing_stop", "1000"},
		{"trailing not armed", base, "1000", 0.09, 0.01, "", ""},

		{"above breakeven", even, "1000", 0.08, 0.03, "", ""},
		{"back to zero", even, "1000", 0.08, 0, "breakeven", "1000"},
		{"gap below zero", even, "1000", 0.08, -0.40, "breakeven", "1000"},
		{"breakeven not armed", even, "1000", 0.07, -0.05, "", ""},
		{"breakeven not armed, stop still there", even, "1000", 0.07, -0.10, "stop_loss", "1000"},

		{"below the first step", steps, "1000", 0.29, 0.29, "", ""},
		{"first step", steps, "1000", 0.30, 0.30, "take_profit", "500"},
		{"first step already sold", steps, "500", 0.45, 0.45, "", ""},
		{"first step sold, rounded down", steps, "501", 0.45, 0.45, "", ""},
		{"first step partly sold", steps, "800", 0.35, 0.35, "take_profit", "300"},
		{"second step", steps, "500", 0.80, 0.80, "take_profit", "250"},
		{"jump over both", steps, "1000", 0.95, 0.95, "take_profit", "750"},
		{"the rest rides above the steps", steps, "250", 3, 2.97, "", ""},
		{"the rest trails", steps, "250", 3, 2.90, "trailing_stop", "250"},
		{"the rest stops", steps, "500", 0.30, -0.10, "trailing_stop", "500"}, // see below
		{"last step sells what is left", everything, "500", 0.80, 0.80, "take_profit", "500"},
		{"sold by hand beyond the steps", steps, "100", 0.85, 0.85, "", ""},
	} {
		want := c.reason
		if c.name == "the rest stops" {
			want = "stop_loss" // both match, the stop is checked first
		}
		got := c.rules.Decide(held(c.left, c.peak), c.pnl)
		switch {
		case got == nil && want == "":
		case got == nil || want == "" || got.Reason != want || got.Amount.String() != c.amount:
			t.Errorf("%s: got %+v, want %s %s", c.name, got, want, c.amount)
		}
	}
}

// Amounts of real tokens don't fit in a float64, or in an int64.
func TestLadderWithHugeAmounts(t *testing.T) {
	rules := ExitRules{StopLoss: 0.1, TrailActivate: 9, Ladder: ladder}
	p := &Position{InitialAmount: "340282366920938463463374607431", Amount: "340282366920938463463374607431"}
	exit := rules.Decide(p, 0.3)
	if exit == nil || !strings.HasPrefix(exit.Amount.String(), "17014118346046923") || len(exit.Amount.String()) != 30 {
		t.Fatalf("got %+v", exit)
	}
	// one unit can't be halved
	if exit := rules.Decide(&Position{InitialAmount: "1", Amount: "1"}, 0.3); exit != nil {
		t.Fatalf("got %+v", exit)
	}
}

func TestExpired(t *testing.T) {
	p := held("400", 0)
	p.EntryTs = 1000
	rules := ExitRules{MaxHold: 10 * time.Minute}
	if rules.Expired(p, time.Unix(1599, 0)) != nil {
		t.Error("too early")
	}
	if exit := rules.Expired(p, time.Unix(1600, 0)); exit == nil || exit.Reason != "max_hold" || exit.Amount.String() != "400" {
		t.Errorf("got %+v", exit)
	}
	if (ExitRules{}).Expired(p, time.Unix(1e9, 0)) != nil {
		t.Error("0 means no limit")
	}
}

func TestParseLadder(t *testing.T) {
	got, err := parseLadder(" 0.30:0.50, 0.80:0.25 ,")
	if err != nil || len(got) != 2 || got[0] != ladder[0] || got[1] != ladder[1] {
		t.Fatalf("got %v, %v", got, err)
	}
	if got, err := parseLadder(""); err != nil || got != nil {
		t.Fatalf("empty: %v, %v", got, err)
	}
	if _, err := parseLadder("0.1:0.3,0.2:0.3,0.3:0.4"); err != nil {
		t.Errorf("exactly everything must be fine: %v", err)
	}
	for _, bad := range []string{"0.30", "a:0.5", "0.3:b", "0:0.5", "-0.3:0.5", "0.3:0", "0.3:1.1", "0.8:0.2,0.3:0.2", "0.3:0.2,0.3:0.2", "0.3:0.7,0.8:0.7", "NaN:0.5", "Inf:0.5"} {
		if got, err := parseLadder(bad); err == nil {
			t.Errorf("%q accepted as %v", bad, got)
		}
	}
}
