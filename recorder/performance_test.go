package main

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestPerform(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	// closed in this order: +2, -3, -1, +4, each after costs of 0.5
	positions := []ClosedPosition{
		{Opened: t0, Closed: t0.Add(4 * time.Minute), EntryUsd: 10, PnlUsd: 4.5, SolUsd: 50},
		{Opened: t0, Closed: t0.Add(1 * time.Minute), EntryUsd: 10, PnlUsd: 2.5, SolUsd: 50},
		{Opened: t0, Closed: t0.Add(3 * time.Minute), EntryUsd: 10, PnlUsd: -0.5, SolUsd: 50},
		{Opened: t0, Closed: t0.Add(2 * time.Minute), EntryUsd: 10, PnlUsd: -2.5, SolUsd: 50},
	}
	p := perform(positions, 0.01)
	for name, c := range map[string][2]float64{
		"win rate": {p.WinRate, 0.5},
		"pnl":      {p.PnlUsd, 2},
		"costs":    {p.CostsUsd, 2},
		"mean":     {p.MeanPct, 0.05},
		"median":   {p.MedianPct, 0.05}, // between -10% and +20%
		"best":     {p.BestPct, 0.4},
		"worst":    {p.WorstPct, -0.3},
		"drawdown": {p.DrawdownUsd, 4}, // from +2 to -2
		"hold":     {p.HoldSeconds, 150},
	} {
		if !near(c[0], c[1]) {
			t.Errorf("%s = %v, want %v", name, c[0], c[1])
		}
	}
	if !positions[0].Closed.Equal(t0.Add(4 * time.Minute)) {
		t.Error("the caller's slice was reordered")
	}

	// A gain smaller than its costs is not a win.
	if p := perform([]ClosedPosition{{EntryUsd: 10, PnlUsd: 0.4, SolUsd: 50}}, 0.01); p.WinRate != 0 || !near(p.PnlUsd, -0.1) || !near(p.DrawdownUsd, 0.1) {
		t.Errorf("got %+v", p)
	}
	if p := perform(nil, 1); p != (Performance{}) {
		t.Errorf("got %+v", p)
	}
}

func TestTradingReport(t *testing.T) {
	s, ctx, t0 := testStore(t), context.Background(), time.Now().Add(-2*time.Hour)
	var out strings.Builder
	if err := s.TradingReport(ctx, &out, 7, 0); err != nil || !strings.Contains(out.String(), "No trades recorded yet") {
		t.Fatalf("empty: %v\n%s", err, out.String())
	}
	if err := s.SaveDecision(ctx, streamID(t0, 0), decision("A", true, "1")); err != nil {
		t.Fatal(err)
	}
	for i, f := range []string{
		// 0.1 SOL for 5 USD: SOL is at 50. Sold in two parts for 7.
		`{"action":"BUY","mint":"A","inAmount":"100000000","outAmount":"1000","inUsdValue":5,"dryRun":true,"profile":"moderate"}`,
		`{"action":"SELL","mint":"A","inAmount":"500","outUsdValue":4,"dryRun":true,"reason":"take_profit"}`,
		`{"action":"SELL","mint":"A","inAmount":"500","outUsdValue":3,"dryRun":true,"reason":"trailing_stop","profile":"aggressive"}`, // changed meanwhile
		`{"action":"BUY","mint":"B","inAmount":"100000000","outAmount":"1000","inUsdValue":5,"dryRun":true}`,
		`{"action":"SELL","mint":"B","inAmount":"1000","outUsdValue":4,"dryRun":true,"reason":"stop_loss"}`,
		`{"action":"BUY","mint":"C","inAmount":"100000000","outAmount":"1000","inUsdValue":5,"dryRun":true}`,
		`{"action":"SELL","mint":"C","inAmount":"500","outUsdValue":9,"dryRun":true,"reason":"take_profit"}`, // half is still there
		`{"action":"BUY","mint":"D","inAmount":"100000000","outAmount":"1000","inUsdValue":5}`,
		`{"action":"SELL","mint":"D","inAmount":"1000","outUsdValue":1,"reason":"stop_loss"}`,
	} {
		if err := s.SaveFill(ctx, streamID(t0.Add(time.Duration(i+1)*time.Minute), 0), f); err != nil {
			t.Fatal(err)
		}
	}

	out.Reset()
	if err := s.TradingReport(ctx, &out, 7, 0.002); err != nil {
		t.Fatal(err)
	}
	squeezed := strings.Join(strings.Fields(out.String()), " ")
	for _, want := range []string{
		"PAPER (simulated): 2 closed, 1 open result +0.80 USD, costs included (0.20) won 50% per trade mean +8.0%, median +8.0%, best +38.0%, worst -22.0%",
		"held for 1m30s on average",
		"moderate 1* 100% +1.90 USD +38.0%", "no profile 1* 0% -1.10 USD -22.0%",
		"trailing_stop 1* 100% +1.90 USD +38.0%",
		"pumpswap_create_pool 1* 100%", "unknown 1* 0%",
		"LIVE (real money): 1 closed, 0 open result -4.10 USD",
	} {
		if !strings.Contains(squeezed, want) {
			t.Errorf("missing %q in:\n%s", want, out.String())
		}
	}

	out.Reset()
	if err := s.WriteJSON(ctx, &out, 7, 0.002); err != nil {
		t.Fatal(err)
	}
	var got struct{ Paper, Live Results }
	if err := json.Unmarshal([]byte(out.String()), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Paper.ByProfile) != 2 || !near(got.Paper.ByProfile["moderate"].PnlUsd, 1.9) {
		t.Errorf("by profile: %+v", got.Paper.ByProfile)
	}
	if strings.Contains(out.String(), "aggressive") {
		t.Error("a position belongs to the profile it was bought under")
	}
	if got.Paper.Positions != 2 || got.Paper.Open != 1 || !near(got.Paper.ByReason["stop_loss"].PnlUsd, -1.1) || !near(got.Live.PnlUsd, -4.1) {
		t.Errorf("got %+v", got)
	}
}
