package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

type bench struct {
	*Manager
	t     *testing.T
	clock time.Time
	usd   float64 // what the next quote says
	err   error
	fills int
}

func newBench(t *testing.T, rules ExitRules) *bench {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	b := &bench{t: t, clock: time.Unix(1_800_000_000, 0)}
	b.Manager = &Manager{
		positions: map[string]*Position{}, rules: rules, otherRules: map[string]ExitRules{}, profilesDir: t.TempDir(), sellRetry: 30, signalCh: "trade_signal",
		rdb: rdb, streams: NewStreams(rdb),
		now:   func() time.Time { return b.clock },
		quote: func(Position) (float64, error) { return b.usd, b.err },
	}
	return b
}

// restart forgets everything that isn't in Redis.
func (b *bench) restart() {
	b.positions = map[string]*Position{}
	b.load(context.Background())
}

func (b *bench) fill(f FillEvent) (id string) {
	b.fills++
	id = fmt.Sprintf("%d-0", b.clock.UnixMilli()+int64(b.fills))
	b.deliver(id, f)
	return id
}

func (b *bench) deliver(id string, f FillEvent) {
	payload, _ := json.Marshal(f)
	b.onFill(context.Background(), StreamMsg{ID: id, Payload: string(payload)})
}

// tick moves the clock, prices the position and returns the new SELL signals.
func (b *bench) tick(after time.Duration, usd float64) []Signal {
	b.t.Helper()
	ctx := context.Background()
	b.clock, b.usd = b.clock.Add(after), usd
	b.rdb.Del(ctx, "trade_signal")
	for _, mint := range b.mints() {
		b.check(ctx, mint)
	}
	var out []Signal
	msgs, err := b.rdb.XRange(ctx, "trade_signal", "-", "+").Result()
	if err != nil {
		b.t.Fatal(err)
	}
	for _, m := range msgs {
		fitsSchema(b.t, "trade_signal", m.Values["data"].(string))
		var s Signal
		if err := json.Unmarshal([]byte(m.Values["data"].(string)), &s); err != nil {
			b.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestLadderFromBuyToClose(t *testing.T) {
	b := newBench(t, ExitRules{StopLoss: 0.1, TrailActivate: 0.5, TrailDrop: 0.2, Ladder: ladder, MaxHold: time.Hour})
	b.fill(FillEvent{Action: "BUY", Mint: "M", OutAmount: "1000", InUsdValue: 10, DryRun: true})

	if got := b.tick(2*time.Second, 12); got != nil {
		t.Fatalf("+20%%: %v", got)
	}
	got := b.tick(2*time.Second, 13)
	if len(got) != 1 || got[0].Amount != "500" || got[0].Reason != "take_profit" || got[0].ID == "" || !got[0].DryRun {
		t.Fatalf("+30%%: %+v", got)
	}
	first := got[0].ID
	// waiting for the fill: no second order, then a retry of the same decision
	if got := b.tick(2*time.Second, 13); got != nil {
		t.Fatalf("sent twice: %v", got)
	}
	if got := b.tick(30*time.Second, 13); len(got) != 1 || got[0].ID != first {
		t.Fatalf("retry: %+v", got)
	}

	id := b.fill(FillEvent{Action: "SELL", Mint: "M", InAmount: "500", OutUsdValue: 6.5, DryRun: true})
	check := func(when string) {
		t.Helper()
		p := b.positions["M"]
		if p == nil || p.Amount != "500" || !near(p.EntryUsd, 5) || !near(p.RealizedUsd, 6.5) || !near(p.LastUsd, 6.5) ||
			p.SellPendingSince != 0 || !p.DryRun || !near(p.PeakPnlPct, 0.3) || p.InitialAmount != "1000" {
			t.Fatalf("%s: %+v", when, p)
		}
	}
	check("after the partial sale")
	b.deliver(id, FillEvent{Action: "SELL", Mint: "M", InAmount: "500", OutUsdValue: 6.5, DryRun: true})
	check("same fill delivered again")
	b.restart()
	check("after a restart")
	b.deliver(id, FillEvent{Action: "SELL", Mint: "M", InAmount: "500", OutUsdValue: 6.5, DryRun: true})
	check("same fill after the restart")

	// what is left is worth 6.5 for a cost of 5: still +30%, nothing new to sell
	if got := b.tick(2*time.Second, 6.5); got != nil {
		t.Fatalf("step sold again: %v", got)
	}
	got = b.tick(2*time.Second, 9) // +80%
	if len(got) != 1 || got[0].Amount != "250" || got[0].ID == first {
		t.Fatalf("+80%%: %+v", got)
	}
	b.fill(FillEvent{Action: "SELL", Mint: "M", InAmount: "250", OutUsdValue: 4.5, DryRun: true})
	got = b.tick(2*time.Second, 3.9) // +56%, more than 20 points below the peak
	if len(got) != 1 || got[0].Amount != "250" || got[0].Reason != "trailing_stop" {
		t.Fatalf("trailing: %+v", got)
	}
	b.fill(FillEvent{Action: "SELL", Mint: "M", InAmount: "250", OutUsdValue: 4, DryRun: true})
	if len(b.positions) != 0 || b.rdb.Exists(context.Background(), "pos:M", "positions").Val() != 0 {
		t.Fatalf("not closed: %v", b.positions)
	}
}

func TestAFailedSaleIsRetriedSoon(t *testing.T) {
	b := newBench(t, ExitRules{StopLoss: 0.1, TakeProfit: 9, TrailActivate: 9})
	b.fill(FillEvent{Action: "BUY", Mint: "M", OutAmount: "1000", InUsdValue: 10})
	failed := func(payload string) { b.onError(StreamMsg{ID: "1-0", Payload: payload}) }
	sent := func(after time.Duration) int { return len(b.tick(after, 8)) }

	if sent(time.Second) != 1 {
		t.Fatal("no stop loss")
	}
	// not about this sale, or maybe not a failure
	failed(`{"action":"BUY","mint":"M","stage":"order"}`)
	failed(`{"action":"SELL","mint":"other","stage":"order"}`)
	failed(`{"action":"SELL","mint":"M","stage":"execute","status":"unknown"}`)
	failed(`not json`)
	if sent(2*time.Second) != 0 {
		t.Fatal("must keep waiting for the fill")
	}
	for i, wait := range []time.Duration{2, 4, 8, 16, 30, 30} {
		failed(`{"action":"SELL","mint":"M","stage":"confirm","status":"failed"}`)
		if sent((wait-1)*time.Second) != 0 {
			t.Fatalf("failure %d: retried before %ds", i+1, wait)
		}
		if sent(time.Second) != 1 {
			t.Fatalf("failure %d: not retried after %ds", i+1, wait)
		}
	}
}

func TestBuyDeliveredTwiceKeepsThePosition(t *testing.T) {
	b := newBench(t, ExitRules{StopLoss: 0.1, TakeProfit: 9, TrailActivate: 9})
	buy := FillEvent{Action: "BUY", Mint: "M", OutAmount: "1000", InUsdValue: 10}
	id := b.fill(buy)
	opened := b.positions["M"].EntryTs
	b.tick(time.Minute, 14)
	b.restart()
	b.deliver(id, buy)
	if p := b.positions["M"]; p.EntryTs != opened || !near(p.PeakPnlPct, 0.4) {
		t.Fatalf("started over: %+v", p)
	}
}

func TestPositionsFromOlderVersions(t *testing.T) {
	b := newBench(t, ExitRules{StopLoss: 0.1, TrailActivate: 9, Ladder: ladder})
	ctx := context.Background()
	// what 0.2.0 stores
	b.rdb.SAdd(ctx, "positions", "M", "broken")
	b.rdb.HSet(ctx, "pos:M", "amount", "1000", "entryUsd", "10.0000000000", "entryTs", 1_800_000_000, "peakPnlPct", "0.1", "dryRun", "false", "sellPendingSince", 0)
	b.restart()
	if len(b.positions) != 1 {
		t.Fatalf("loaded %v", b.positions)
	}
	if got := b.tick(time.Second, 13); len(got) != 1 || got[0].Amount != "500" {
		t.Fatalf("got %+v", got)
	}
}

func TestNoPriceIsNotAPrice(t *testing.T) {
	b := newBench(t, ExitRules{StopLoss: 0.1, TakeProfit: 0.2, TrailActivate: 9, MaxHold: time.Minute})
	b.fill(FillEvent{Action: "BUY", Mint: "M", OutAmount: "1000", InUsdValue: 10})
	b.err = errors.New("HTTP 429")
	if got := b.tick(time.Second, 0); got != nil || b.positions["M"].quoteErrors != 1 {
		t.Fatalf("got %v, %+v", got, b.positions["M"])
	}
	// but it can't be held forever
	if got := b.tick(time.Minute, 0); len(got) != 1 || got[0].Reason != "max_hold" || got[0].Amount != "1000" {
		t.Fatalf("got %+v", got)
	}
}

// A quote takes time. If a sale lands meanwhile, the answer is about tokens
// that are gone, and must not look like a profit on the ones that are left.
func TestPriceOfAnAmountAlreadySoldIsIgnored(t *testing.T) {
	b := newBench(t, ExitRules{StopLoss: 0.1, TakeProfit: 0.5, TrailActivate: 9})
	b.fill(FillEvent{Action: "BUY", Mint: "M", OutAmount: "1000", InUsdValue: 10})
	b.quote = func(Position) (float64, error) {
		b.fill(FillEvent{Action: "SELL", Mint: "M", InAmount: "500", OutUsdValue: 5})
		return 10, nil // for 1000 tokens, and only 500 are left: it would be +100%
	}
	if got := b.tick(time.Second, 0); got != nil {
		t.Fatalf("sold on a stale price: %+v", got)
	}
	if p := b.positions["M"]; p.Amount != "500" || p.PeakPnlPct != 0 {
		t.Fatalf("got %+v", p)
	}
}

func TestSell(t *testing.T) {
	for _, c := range []struct {
		name, in string
		closed   bool
	}{
		{"part", "400", false},
		{"all", "1000", true},
		{"more than expected", "1001", true},
		{"a crumb is left", "9960", true},
		{"amount missing", "", true},
		{"amount unreadable", "1e3", true},
	} {
		p := &Position{InitialAmount: "1000", Amount: "1000", EntryUsd: 10}
		if c.name == "a crumb is left" {
			p.InitialAmount, p.Amount = "10000", "10000"
		}
		if got := p.sell(FillEvent{InAmount: c.in}, "1-0"); got != c.closed {
			t.Errorf("%s: closed=%v", c.name, got)
		}
	}
}

func TestSellWithoutAnInitialAmount(t *testing.T) {
	p := &Position{InitialAmount: "?", Amount: "1000", EntryUsd: 10}
	if p.sell(FillEvent{InAmount: "400", OutUsdValue: 5}, "1-0") || p.Amount != "600" || !near(p.EntryUsd, 6) || !near(p.soldShare(), 0.4) {
		t.Fatalf("got %+v", p)
	}
}

func TestStreamIDAfter(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"10-0", "9-5", true}, {"10-1", "10-0", true}, {"10-10", "10-9", true}, {"10-0", "10-0", false}, {"9-9", "10-0", false}} {
		if got := streamIDAfter(c.a, c.b); got != c.want {
			t.Errorf("%s after %s: %v", c.a, c.b, got)
		}
	}
}
