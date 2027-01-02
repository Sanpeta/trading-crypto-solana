package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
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
	sold      map[string]bool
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

func (m *memGuardStore) SaleDone(_ context.Context, id string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sold[id], m.lockedErr(m.failRead)
}

func (m *memGuardStore) PutSaleDone(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sold == nil {
		m.sold = map[string]bool{}
	}
	m.sold[id] = true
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
	g.Settle(ctx, id, NothingBought, 0)
	if len(store.trades) != 0 {
		t.Fatal("a BUY that never happened must give everything back")
	}

	id, _ = g.Reserve(ctx, "B", 100)
	g.Settle(ctx, id, MaybeBought, 0) // slot free, money spent
	id, rejected := g.Reserve(ctx, "C", 100)
	if rejected != nil {
		t.Fatalf("slot should be free: %+v", rejected)
	}
	g.Settle(ctx, id, Bought, 1000)
	if _, rejected = g.Reserve(ctx, "D", 10); rejected == nil || rejected.Rule != "max_open_positions" {
		t.Fatalf("got %+v", rejected)
	}
	g.Sold(ctx, "C", 1000, 40)
	if tr := store.trades[id]; tr.ClosedAt == 0 || tr.Proceeds != 40 {
		t.Fatalf("sale not recorded: %+v", tr)
	}
	if _, rejected = g.Reserve(ctx, "D", 100); rejected == nil || rejected.Rule != "daily_spend" {
		t.Fatalf("200 of 250 spent, got %+v", rejected)
	}
}

func TestPartialSales(t *testing.T) {
	ctx := context.Background()
	store := &memGuardStore{}
	g := testGuard(Limits{MaxOpenPositions: 1, MaxDailyLoss: 30}, store)
	id, _ := g.Reserve(ctx, "A", 100)
	g.Settle(ctx, id, Bought, 1000)

	// Half of it back for 65. What is left cost 50 (5 USD) and is worth 2 USD,
	// so 20: 15 lost in total.
	g.Sold(ctx, "A", 500, 65)
	if tr := store.trades[id]; tr.ClosedAt != 0 || tr.Proceeds != 65 || tr.Sold != 500 {
		t.Fatalf("must stay open: %+v", tr)
	}
	store.positions = []OpenPosition{{Mint: "A", EntryUsd: 5, EntryTs: ago(time.Minute), LastUsd: 2, LastTs: ago(0)}}
	value := store.trades[id].value(map[string]OpenPosition{"A": store.positions[0]}, guardNow)
	if value != 85 {
		t.Errorf("worth %v, want 65 received + 20 held", value)
	}
	if _, rejected := g.Reserve(ctx, "B", 1); rejected == nil || rejected.Rule != "max_open_positions" {
		t.Errorf("a partial sale must not free the slot: %+v", rejected)
	}
	// with no price, only what was received counts
	if value := store.trades[id].value(nil, guardNow.Add(time.Hour)); value != 65 {
		t.Errorf("unpriced: worth %v, want 65", value)
	}

	g.Sold(ctx, "A", 499, 10) // the rest, minus a rounding
	if tr := store.trades[id]; tr.ClosedAt == 0 || tr.Proceeds != 75 {
		t.Fatalf("must be closed: %+v", tr)
	}
	store.positions = nil
	if _, rejected := g.Reserve(ctx, "B", 1); rejected != nil {
		t.Errorf("25 of 30 lost: %+v", rejected)
	}
	g.Sold(ctx, "unknown", 1, 1) // must not panic
}

// Trades written by 0.2.0 have no token amount. The position still has it, and
// without that a partial sale would look like a big loss.
func TestTradesFromOlderVersions(t *testing.T) {
	ctx := context.Background()
	trades := func() map[string]Trade {
		return map[string]Trade{"x": {Mint: "A", BoughtAt: ago(time.Hour), Cost: 100}}
	}

	store := &memGuardStore{trades: trades(), positions: []OpenPosition{{Mint: "A", DryRun: true, Amount: 7}, {Mint: "A", Amount: 1000}}}
	g := testGuard(Limits{}, store)
	g.Sold(ctx, "A", 500, 49)
	if tr := store.trades["x"]; tr.ClosedAt != 0 || tr.Proceeds != 49 || tr.Tokens != 1000 || tr.Sold != 500 {
		t.Fatalf("half sold: %+v", tr)
	}
	store.positions = []OpenPosition{{Mint: "A", Amount: 500}} // must not be counted again
	g.Sold(ctx, "A", 500, 50)
	if tr := store.trades["x"]; tr.ClosedAt == 0 || tr.Proceeds != 99 || tr.Tokens != 1000 {
		t.Fatalf("all sold: %+v", tr)
	}

	// nobody knows the amount: any sale closes it
	store = &memGuardStore{trades: trades()}
	testGuard(Limits{}, store).Sold(ctx, "A", 500, 90)
	if tr := store.trades["x"]; tr.ClosedAt == 0 || tr.Proceeds != 90 {
		t.Fatalf("got %+v", tr)
	}
}

func TestADecisionToSellRunsOnce(t *testing.T) {
	cfg := fakeUltra(t, solana.NewWallet())
	mem := &memBus{out: map[string][]string{}, t: t}
	bus := &Bus{streams: mem, fillsCh: "fills", errorsCh: "errors"}
	store := &memGuardStore{}
	guard := NewGuard(Limits{}, true, store)
	sell := func(id string) int {
		executeUltraTrade(nil, nil, cfg, NewUltraClient(cfg), bus, guard, Signal{Action: "SELL", Mint: testMint, Amount: "500", ID: id, Reason: "take_profit"})
		return len(mem.out["fills"])
	}
	if n := sell("M:1:1000"); n != 1 || !strings.Contains(mem.out["fills"][0], `"reason":"take_profit"`) {
		t.Fatalf("got %v", mem.out)
	}
	if n := sell("M:1:1000"); n != 1 {
		t.Error("the same decision was sold twice")
	}
	if n := sell("M:1:500"); n != 2 {
		t.Error("the next decision was blocked")
	}
	// no id (sent by hand, or by 0.2.0), or no Redis to check it: sell
	sell("")
	if n := sell(""); n != 4 {
		t.Errorf("signals without an id must always run, got %d", n)
	}
	store.failRead = true
	if n := sell("M:1:250"); n != 5 {
		t.Errorf("not being able to check must not stop a sale, got %d", n)
	}
}

// Paper positions can outlive a switch to live, and the other way around.
func TestPaperAndLivePositionsDontMix(t *testing.T) {
	yes, no := true, false
	for _, c := range []struct {
		name     string
		live     bool
		paper    *bool
		want     string // dry | real | none
		ledgered bool
	}{
		{"paper position, live executor", true, &yes, "dry", false},
		{"real position, live executor", true, &no, "real", true},
		{"no idea, live executor", true, nil, "real", true},
		{"real position, paper executor", false, &no, "none", false},
		{"paper position, paper executor", false, &yes, "dry", true},
		{"no idea, paper executor", false, nil, "dry", true},
	} {
		wallet := solana.NewWallet()
		cfg := fakeUltra(t, wallet)
		node := &fakeRPC{slot: 200, status: always(stConfirmed)}
		chain := node.start(t)
		if !c.live {
			wallet = nil
		}
		mem := &memBus{out: map[string][]string{}, t: t}
		store := &memGuardStore{trades: map[string]Trade{"x": {Mint: testMint, Cost: 1, BoughtAt: time.Now().Unix()}}}
		executeUltraTrade(chain, wallet, cfg, NewUltraClient(cfg), &Bus{streams: mem, fillsCh: "fills", errorsCh: "errors"},
			NewGuard(Limits{}, !c.live, store), Signal{Action: "SELL", Mint: testMint, Amount: "500", ID: "id", DryRun: c.paper})

		got := "none"
		if fills := mem.out["fills"]; len(fills) == 1 {
			if got = "real"; strings.Contains(fills[0], `"dryRun":true`) {
				got = "dry"
			}
		}
		if got != c.want || (got == "none") != (len(mem.out["errors"]) == 1) || store.sold["id"] != (got != "none") {
			t.Errorf("%s: sold %s, want %s (%v)", c.name, got, c.want, mem.out)
		}
		if (node.calls > 0) != (c.want == "real") {
			t.Errorf("%s: %d calls to the chain", c.name, node.calls)
		}
		if closed := store.trades["x"].ClosedAt != 0; closed != c.ledgered {
			t.Errorf("%s: in the ledger of this mode: %v", c.name, closed)
		}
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
		return loadLimits(input, Profile{})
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

// A profile may come from a stranger: it can only make the limits stricter.
func TestAProfileCantRaiseTheLimits(t *testing.T) {
	for _, k := range []string{"MAX_OPEN_POSITIONS", "MAX_DAILY_SPEND_SOL", "MAX_DAILY_LOSS_SOL"} {
		t.Setenv(k, "")
	}
	load := func(values map[string]string) Limits {
		t.Helper()
		l, err := loadLimits(wsolMint, Profile{Name: "x", values: values})
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	defaults := Limits{5, lamportsPerSol, lamportsPerSol / 10}
	if got := load(map[string]string{"MAX_OPEN_POSITIONS": "500", "MAX_DAILY_SPEND_SOL": "1000", "MAX_DAILY_LOSS_SOL": "1000"}); got != defaults {
		t.Errorf("raised: %+v", got)
	}
	if got := load(map[string]string{"MAX_OPEN_POSITIONS": "0", "MAX_DAILY_SPEND_SOL": "0", "MAX_DAILY_LOSS_SOL": "0"}); got != defaults {
		t.Errorf("turned off: %+v", got)
	}
	if got := load(map[string]string{"MAX_OPEN_POSITIONS": "2", "MAX_DAILY_LOSS_SOL": "0.02"}); got != (Limits{2, lamportsPerSol, lamportsPerSol / 50}) {
		t.Errorf("lowered: %+v", got)
	}
	t.Setenv("MAX_OPEN_POSITIONS", "0") // you chose no limit, and the profile sets one
	if got := load(map[string]string{"MAX_OPEN_POSITIONS": "3"}); got.MaxOpenPositions != 3 {
		t.Errorf("got %+v", got)
	}
	if _, err := loadLimits(wsolMint, Profile{Name: "x", values: map[string]string{"MAX_DAILY_SPEND_SOL": "0,5"}}); err == nil || !strings.Contains(err.Error(), "profile x") {
		t.Errorf("got %v", err)
	}
}

func TestTheProfilesWeShip(t *testing.T) {
	t.Setenv("INPUT_MINT", wsolMint)
	t.Setenv("AMOUNT_LAMPORTS", "1")
	for _, name := range profileNames("../profiles") {
		p, err := loadProfile("../profiles", name)
		if err != nil {
			t.Fatal(err)
		}
		cfg := mustLoadConfig(p)
		l, err := loadLimits(cfg.InputMint, p)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		// it must be able to fill its slots, and survive a few losses in a row
		stop, _ := strconv.ParseFloat(p.Get("STOP_LOSS_PCT"), 64)
		if cfg.AmountLamports <= 1 || cfg.AmountLamports*uint64(l.MaxOpenPositions) > l.MaxDailySpend {
			t.Errorf("%s: %d lamports a trade don't fit in %+v", name, cfg.AmountLamports, l)
		}
		if losses := float64(l.MaxDailyLoss) / (float64(cfg.AmountLamports) * stop); losses < 5 {
			t.Errorf("%s: stops for the day after %.1f losses", name, losses)
		}
	}
	// and every fill says which one was in use
	mem := &memBus{out: map[string][]string{}, t: t}
	(&Bus{streams: mem, fillsCh: "fills", profile: "moderate"}).Fill(FillEvent{Action: "BUY", Mint: testMint})
	if !strings.Contains(mem.out["fills"][0], `"profile":"moderate"`) {
		t.Errorf("got %v", mem.out["fills"])
	}
}

// How each way a trade can end is reflected in the limits, going through the
// real trade code with a throwaway wallet.
func TestTradeOutcomesInTheLedger(t *testing.T) {
	type ultra struct{ impact, execute string } // execute: body, or the HTTP status of an error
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
		{name: "BUY sent, answer lost", action: "BUY", ultra: ultra{"0.01", "502"}, wantStage: "execute", wantTrades: 1},
		{name: "BUY sent, answer lost, it went through", action: "BUY", ultra: ultra{"0.01", "502"}, chain: stConfirmed, wantFill: true, wantTrades: 1, wantOpen: 1},
		{name: "BUY sent, answer lost, it never landed", action: "BUY", ultra: ultra{"0.01", "502"}, chain: "null", wantStage: "execute"},
		{name: "BUY sent, answer lost, it failed", action: "BUY", ultra: ultra{"0.01", "502"}, chain: stFailed, wantStage: "execute"},
		{name: "SELL sent, answer lost, it went through", action: "SELL", ultra: ultra{"0.01", "502"}, chain: stConfirmed, wantFill: true},
		{name: "BUY refused by Ultra", action: "BUY", ultra: ultra{"0.01", "400"}, chain: stConfirmed, wantStage: "execute", wantTrades: 1},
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
					if code, err := strconv.Atoi(c.ultra.execute); err == nil {
						http.Error(w, "boom", code)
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
			mem := &memBus{out: map[string][]string{}, t: t}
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
