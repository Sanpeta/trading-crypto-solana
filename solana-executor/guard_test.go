package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gagliardetto/solana-go"
)

type memGuardStore struct {
	mu        sync.Mutex
	paused    bool
	trades    map[string]Trade
	positions []OpenPosition
	failRead  bool
	failWrite bool
}

var errStore = errors.New("redis down")

func (m *memGuardStore) lockedErr(fail bool) error {
	if fail {
		return errStore
	}
	return nil
}

func (m *memGuardStore) Paused(context.Context) (bool, error) {
	return m.paused, m.lockedErr(m.failRead)
}

func (m *memGuardStore) Trades(context.Context) (map[string]Trade, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return maps.Clone(m.trades), m.lockedErr(m.failRead)
}

func (m *memGuardStore) PutTrade(_ context.Context, id string, t Trade) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failWrite {
		return errStore
	}
	if m.trades == nil {
		m.trades = map[string]Trade{}
	}
	m.trades[id] = t
	return nil
}

func (m *memGuardStore) DeleteTrades(_ context.Context, ids ...string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range ids {
		delete(m.trades, id)
	}
	return nil
}

func (m *memGuardStore) Positions(context.Context) ([]OpenPosition, error) {
	return m.positions, m.lockedErr(m.failRead)
}

var guardNow = time.Unix(1_800_000_000, 0)

func ago(d time.Duration) int64 { return guardNow.Add(-d).Unix() }

func testGuard(l Limits, store *memGuardStore) *Guard {
	g := NewGuard(l, false, store)
	g.now = func() time.Time { return guardNow }
	return g
}

// noLimits is for tests that are not about the guard.
func noLimits() *Guard { return NewGuard(Limits{}, false, &memGuardStore{}) }

func TestLimits(t *testing.T) {
	const cost = lamportsPerSol / 100 // 0.01 SOL
	all := Limits{MaxOpenPositions: 2, MaxDailySpend: 5 * cost, MaxDailyLoss: 2 * cost}
	tracked := func(mint string, worth float64) OpenPosition { // worth: fraction of the entry price
		return OpenPosition{Mint: mint, EntryUsd: 2, EntryTs: ago(5 * time.Minute), LastUsd: 2 * worth, LastTs: ago(time.Second)}
	}
	open := func(mint string, age time.Duration) Trade { return Trade{Mint: mint, BoughtAt: ago(age), Cost: cost} }
	closed := func(mint string, age time.Duration, proceeds uint64) Trade {
		return Trade{Mint: mint, BoughtAt: ago(age + time.Minute), Cost: cost, ClosedAt: ago(age), Proceeds: proceeds}
	}

	cases := []struct {
		name      string
		limits    Limits
		paused    bool
		trades    []Trade
		positions []OpenPosition
		want      string // rule, "" = allowed
	}{
		{name: "nothing yet", limits: all},
		{name: "paused", limits: all, paused: true, want: "paused"},
		{name: "paused applies with every limit off", paused: true, want: "paused"},

		{name: "one slot left", limits: all, trades: []Trade{open("A", time.Minute)}, positions: []OpenPosition{tracked("A", 1)}},
		{name: "slots full", limits: all, positions: []OpenPosition{tracked("A", 1), tracked("B", 1)}, want: "max_open_positions"},
		{name: "BUYs in progress take slots", limits: all, trades: []Trade{open("A", time.Second), open("B", time.Second)}, want: "max_open_positions"},
		{name: "paper positions don't take live slots", limits: all,
			positions: []OpenPosition{{Mint: "A", DryRun: true}, {Mint: "B", DryRun: true}}},
		{name: "dead positions free their slot after a day", limits: all, positions: []OpenPosition{
			{Mint: "A", EntryTs: ago(25 * time.Hour), LastTs: ago(24 * time.Hour)}, {Mint: "B", EntryTs: ago(25 * time.Hour)}}},
		{name: "old positions still priced keep theirs", limits: all, positions: []OpenPosition{
			{Mint: "A", EntryTs: ago(48 * time.Hour), LastTs: ago(time.Second)}, {Mint: "B", EntryTs: ago(48 * time.Hour), LastTs: ago(time.Second)}},
			want: "max_open_positions"},

		{name: "already holding", limits: all, positions: []OpenPosition{tracked("NEW", 1)}, want: "already_holding"},
		{name: "already buying", limits: all, trades: []Trade{open("NEW", time.Second)}, want: "already_holding"},
		{name: "sold before: may buy again", limits: all, trades: []Trade{closed("NEW", time.Hour, cost)}},

		{name: "spend: exactly at the limit is fine", limits: all, trades: []Trade{closed("A", time.Hour, cost), closed("B", time.Hour, cost),
			closed("C", time.Hour, cost), closed("D", time.Hour, cost)}},
		{name: "spend: over", limits: all, trades: []Trade{closed("A", time.Hour, cost), closed("B", time.Hour, cost),
			closed("C", time.Hour, cost), closed("D", time.Hour, cost), closed("E", time.Hour, cost)}, want: "daily_spend"},
		{name: "spend: yesterday doesn't count", limits: all, trades: []Trade{closed("A", 25*time.Hour, 0), closed("B", 25*time.Hour, 0),
			closed("C", 25*time.Hour, 0), closed("D", 25*time.Hour, 0), closed("E", 25*time.Hour, 0)}},

		{name: "loss: realized", limits: all, trades: []Trade{closed("A", time.Hour, 0), closed("B", time.Hour, 0)}, want: "daily_loss"},
		{name: "loss: gains offset losses", limits: all, trades: []Trade{closed("A", time.Hour, 0), closed("B", time.Hour, 0), closed("C", time.Hour, 3*cost)}},
		{name: "loss: an unsold collapse counts", limits: Limits{MaxDailyLoss: cost / 2},
			trades: []Trade{open("A", 5*time.Minute)}, positions: []OpenPosition{tracked("A", 0.1)}, want: "daily_loss"},
		{name: "loss: small dip is fine", limits: Limits{MaxDailyLoss: cost / 2},
			trades: []Trade{open("A", 5*time.Minute)}, positions: []OpenPosition{tracked("A", 0.9)}},
		{name: "loss: a position nobody prices is worth nothing", limits: Limits{MaxDailyLoss: cost / 2}, trades: []Trade{open("A", 5*time.Minute)},
			positions: []OpenPosition{{Mint: "A", EntryUsd: 2, LastUsd: 2, EntryTs: ago(5 * time.Minute), LastTs: ago(3 * time.Minute)}}, want: "daily_loss"},
		{name: "loss: a BUY from a moment ago is not a loss", limits: Limits{MaxDailyLoss: cost / 2}, trades: []Trade{open("A", time.Minute)}},

		{name: "no limits", trades: []Trade{closed("A", time.Hour, 0), closed("B", time.Hour, 0), open("C", time.Hour)}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			store := &memGuardStore{paused: c.paused, positions: c.positions, trades: map[string]Trade{}}
			for i, tr := range c.trades {
				store.trades[fmt.Sprint(i)] = tr
			}
			id, rejected := testGuard(c.limits, store).Reserve(context.Background(), "NEW", cost)
			got := ""
			if rejected != nil {
				got = rejected.Rule
			}
			if got != c.want {
				t.Fatalf("got %q (%+v), want %q", got, rejected, c.want)
			}
			if _, reserved := store.trades[id]; reserved != (c.want == "") {
				t.Errorf("reserved = %v", reserved)
			}
		})
	}
}

func TestReserveIsAtomic(t *testing.T) {
	for name, l := range map[string]Limits{"slots": {MaxOpenPositions: 5}, "spend": {MaxDailySpend: 5 * 100}} {
		g := testGuard(l, &memGuardStore{})
		var wg sync.WaitGroup
		var mu sync.Mutex
		allowed := 0
		for i := range 50 {
			wg.Go(func() {
				if _, rejected := g.Reserve(context.Background(), fmt.Sprint("mint", i), 100); rejected == nil {
					mu.Lock()
					allowed++
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		if allowed != 5 {
			t.Errorf("%s: %d of 50 simultaneous BUYs allowed, want 5", name, allowed)
		}
	}
}

func TestGuardFailsClosed(t *testing.T) {
	for name, store := range map[string]*memGuardStore{"read": {failRead: true}, "write": {failWrite: true}} {
		// even with every limit off: the kill switch can't be read either
		if _, rejected := testGuard(Limits{}, store).Reserve(context.Background(), "A", 1); rejected == nil || rejected.Rule != "unavailable" {
			t.Errorf("%s error: got %+v, want unavailable", name, rejected)
		}
	}
}

func TestSettleAndSold(t *testing.T) {
	ctx := context.Background()
	store := &memGuardStore{}
	g := testGuard(Limits{MaxOpenPositions: 1, MaxDailySpend: 250}, store)

	id, _ := g.Reserve(ctx, "A", 100)
	g.Settle(ctx, id, NothingBought)
	if len(store.trades) != 0 {
		t.Fatal("a BUY that never happened must give everything back")
	}

	id, _ = g.Reserve(ctx, "B", 100)
	g.Settle(ctx, id, MaybeBought) // slot free, money spent
	id, rejected := g.Reserve(ctx, "C", 100)
	if rejected != nil {
		t.Fatalf("slot should be free: %+v", rejected)
	}
	g.Settle(ctx, id, Bought)
	if _, rejected = g.Reserve(ctx, "D", 10); rejected == nil || rejected.Rule != "max_open_positions" {
		t.Fatalf("got %+v", rejected)
	}
	g.Sold(ctx, "C", 40)
	if tr := store.trades[id]; tr.ClosedAt == 0 || tr.Proceeds != 40 {
		t.Fatalf("sale not recorded: %+v", tr)
	}
	if _, rejected = g.Reserve(ctx, "D", 100); rejected == nil || rejected.Rule != "daily_spend" {
		t.Fatalf("200 of 250 spent, got %+v", rejected)
	}
}

func TestExpiredTradesArePruned(t *testing.T) {
	store := &memGuardStore{trades: map[string]Trade{
		"old-closed":    {Mint: "A", BoughtAt: ago(30 * time.Hour), ClosedAt: ago(25 * time.Hour)},
		"old-untracked": {Mint: "B", BoughtAt: ago(25 * time.Hour)},
		"old-tracked":   {Mint: "C", BoughtAt: ago(25 * time.Hour)},
		"recent":        {Mint: "D", BoughtAt: ago(2 * time.Hour), ClosedAt: ago(time.Hour)},
	}, positions: []OpenPosition{{Mint: "C", EntryTs: ago(25 * time.Hour), LastTs: ago(0), EntryUsd: 1, LastUsd: 1}}}
	if _, rejected := testGuard(Limits{}, store).Reserve(context.Background(), "NEW", 1); rejected != nil {
		t.Fatal(rejected)
	}
	for id, want := range map[string]bool{"old-closed": false, "old-untracked": false, "old-tracked": true, "recent": true} {
		if _, kept := store.trades[id]; kept != want {
			t.Errorf("%s kept = %v, want %v", id, kept, want)
		}
	}
}

func TestLoadLimits(t *testing.T) {
	keys := []string{"MAX_OPEN_POSITIONS", "MAX_DAILY_SPEND_SOL", "MAX_DAILY_LOSS_SOL"}
	load := func(input string, values ...string) (Limits, error) {
		for i, k := range keys {
			t.Setenv(k, values[i])
		}
		return loadLimits(input)
	}
	if l, err := load(wsolMint, "", "", ""); err != nil || l != (Limits{5, lamportsPerSol, lamportsPerSol / 10}) {
		t.Errorf("limits must be on by default: %+v %v", l, err)
	}
	if l, err := load(wsolMint, "0", "0", "0"); err != nil || l != (Limits{}) {
		t.Errorf("0 must disable: %+v %v", l, err)
	}
	if l, err := load(wsolMint, "3", "0.25", "0.03"); err != nil || l != (Limits{3, 250_000_000, 30_000_000}) {
		t.Errorf("got %+v %v", l, err)
	}
	for _, bad := range [][]string{{"-1", "1", "1"}, {"five", "1", "1"}, {"5", "0,5", "1"}, {"5", "1", "-0.1"}, {"5", "NaN", "1"}, {"5", "Inf", "1"}} {
		if l, err := load(wsolMint, bad...); err == nil {
			t.Errorf("%v accepted as %+v", bad, l)
		}
	}
	if _, err := load("EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v", "5", "1", "0"); err == nil {
		t.Error("SOL limits must not be accepted when paying in another token")
	}
}

// How each way a trade can end is reflected in the limits, going through the
// real trade code with a throwaway wallet.
func TestTradeOutcomesInTheLedger(t *testing.T) {
	type ultra struct{ impact, execute string } // execute: body, "" = HTTP 500
	ok := `{"status":"Success","signature":"` + solana.Signature{7}.String() + `","slot":"100","inputAmountResult":"10000000","outputAmountResult":"999"}`
	cases := []struct {
		name       string
		action     string
		paused     bool
		ultra      ultra
		chain      string
		wantFill   bool
		wantStage  string
		wantTrades int
		wantOpen   int
	}{
		{name: "BUY confirmed", action: "BUY", ultra: ultra{"0.01", ok}, chain: stConfirmed, wantFill: true, wantTrades: 1, wantOpen: 1},
		{name: "BUY over the impact limit", action: "BUY", ultra: ultra{"0.3", ok}, chain: stConfirmed, wantStage: "price_impact"},
		{name: "BUY rejected by Ultra", action: "BUY", ultra: ultra{"0.01", `{"status":"Failed","signature":"x","error":"slippage"}`}, wantStage: "execute"},
		{name: "BUY failed on-chain", action: "BUY", ultra: ultra{"0.01", ok}, chain: stFailed, wantStage: "confirm"},
		{name: "BUY sent, answer lost", action: "BUY", ultra: ultra{"0.01", ""}, wantStage: "execute", wantTrades: 1},
		{name: "BUY while paused", action: "BUY", paused: true, ultra: ultra{"0.01", ok}, wantStage: "guard"},
		{name: "SELL while paused", action: "SELL", paused: true, ultra: ultra{"0.01", ok}, chain: stConfirmed, wantFill: true},
		{name: "SELL of a collapsed token", action: "SELL", ultra: ultra{"0.95", ok}, chain: stConfirmed, wantFill: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			wallet := solana.NewWallet()
			cfg := fakeUltra(t, wallet)
			real := cfg.JupBase
			orders := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/execute") {
					if c.ultra.execute == "" {
						http.Error(w, "boom", http.StatusBadGateway)
						return
					}
					fmt.Fprint(w, c.ultra.execute)
					return
				}
				orders++
				resp, err := http.Get(real + r.URL.String())
				if err != nil {
					t.Error(err)
					return
				}
				defer resp.Body.Close()
				var order map[string]any
				_ = json.NewDecoder(resp.Body).Decode(&order)
				order["priceImpactPct"] = c.ultra.impact
				_ = json.NewEncoder(w).Encode(order)
			}))
			defer srv.Close()
			cfg.JupBase, cfg.MaxSellPriceImpact = srv.URL, 1

			store := &memGuardStore{paused: c.paused}
			mem := &memBus{out: map[string][]string{}}
			chain := (&fakeRPC{slot: 200, status: always(c.chain)}).start(t)
			executeUltraTrade(chain, wallet, cfg, NewUltraClient(cfg), &Bus{streams: mem, fillsCh: "fills", errorsCh: "errors"},
				NewGuard(Limits{MaxOpenPositions: 5}, false, store), Signal{Action: c.action, Mint: testMint, Amount: "500"})

			if got := len(mem.out["fills"]) == 1; got != c.wantFill {
				t.Errorf("fill = %v, want %v: %v", got, c.wantFill, mem.out)
			}
			stage := ""
			if len(mem.out["errors"]) > 0 {
				var e ErrorEvent
				_ = json.Unmarshal([]byte(mem.out["errors"][0]), &e)
				stage = e.Stage
			}
			if stage != c.wantStage {
				t.Errorf("error stage = %q, want %q", stage, c.wantStage)
			}
			if c.wantStage == "guard" && orders != 0 {
				t.Error("a blocked BUY must not even ask for a quote")
			}
			open := 0
			for _, tr := range store.trades {
				if tr.ClosedAt == 0 {
					open++
				}
			}
			if len(store.trades) != c.wantTrades || open != c.wantOpen {
				t.Errorf("ledger: %d trades, %d open; want %d, %d", len(store.trades), open, c.wantTrades, c.wantOpen)
			}
		})
	}
}
