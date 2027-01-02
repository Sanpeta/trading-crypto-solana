package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

// testStore gives each test its own empty schema in TEST_DATABASE_URL.
func testStore(t *testing.T) *Store {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("TEST_DATABASE_URL must be set in CI")
		}
		t.Skip("set TEST_DATABASE_URL to run the Postgres tests")
	}
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("test_%d", time.Now().UnixNano())
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		pool.Close()
	})
	s := &Store{db: pool}
	for range 2 { // the second run must find nothing to do
		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func one[T any](t *testing.T, s *Store, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := s.db.QueryRow(context.Background(), sql, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return v
}

func streamID(at time.Time, n int) string { return fmt.Sprintf("%d-%d", at.UnixMilli(), n) }

func decision(mint string, pass bool, price string, blockedBy ...string) string {
	return fmt.Sprintf(`{"mint":%q,"sig":null,"source":"pumpswap_create_pool","pass":%v,"profile":"moderate","score":5,"blocked_by":["%s"],"reasons":["não"],"metrics":{"price_usd":%s,"top10_pct":0.2}}`,
		mint, pass, strings.Join(blockedBy, `","`), price)
}

func TestSavingIsIdempotent(t *testing.T) {
	s, ctx, at := testStore(t), context.Background(), time.Now()
	id := streamID(at, 0)
	for range 3 {
		for name, err := range map[string]error{
			"signal":   s.SaveSignal(ctx, id, `{"mint":"M","sig":"S","source":"pumpswap_create_pool","ts":1}`),
			"decision": s.SaveDecision(ctx, id, decision("M", false, "0.5", "top10", "liquidity")),
			"fill":     s.SaveFill(ctx, id, `{"action":"BUY","mint":"M","inAmount":"10000000","outAmount":"340282366920938463463374607431768211455","inUsdValue":0.6,"outUsdValue":0.59,"signature":"X","ts":1,"dryRun":true}`),
			"error":    s.SaveError(ctx, id, `{"action":"BUY","mint":"M","stage":"execute","status":"Failed","code":-1,"error":"slippage","signature":"X","ts":1}`),
			"mark":     s.SaveMark(ctx, Mark{Mint: "M", Ts: at, Usd: 1, PnlPct: 0.1}),
		} {
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
	}
	for table, want := range map[string]int{"tokens": 1, "decisions": 1, "price_checks": len(checkAfter), "trades": 1, "trade_errors": 1, "price_marks": 1} {
		if got := one[int](t, s, "SELECT count(*) FROM "+table); got != want {
			t.Errorf("%s: %d rows, want %d", table, got, want)
		}
	}
	if got := one[string](t, s, "SELECT profile FROM decisions"); got != "moderate" {
		t.Errorf("profile = %v", got)
	}
	if got := one[[]string](t, s, "SELECT blocked_by FROM decisions"); strings.Join(got, ",") != "top10,liquidity" {
		t.Errorf("blocked_by = %v", got)
	}
	if got := one[string](t, s, "SELECT out_amount::text FROM trades"); got != "340282366920938463463374607431768211455" {
		t.Errorf("large amounts must be exact, got %s", got)
	}
	if got := one[time.Time](t, s, "SELECT ts FROM decisions"); !got.Equal(at.Truncate(time.Millisecond)) {
		t.Errorf("ts = %v, want %v", got, at)
	}
}

func TestBadMessagesAreSkippedNotRetried(t *testing.T) {
	s, ctx := testStore(t), context.Background()
	for name, err := range map[string]error{
		"not json":       s.SaveDecision(ctx, "1-0", "hello"),
		"empty":          s.SaveFill(ctx, "1-1", ""),
		"no mint":        s.SaveDecision(ctx, "1-2", `{"pass":true}`),
		"unknown action": s.SaveFill(ctx, "1-3", `{"action":"HODL","mint":"M"}`),
		"nul in json":    s.SaveDecision(ctx, "1-4", `{"mint":"M","reasons":["\u0000"]}`), // jsonb refuses it
	} {
		if err == nil || !permanent(err) {
			t.Errorf("%s: got %v, want a permanent error", name, err)
		}
	}
	if err := s.SaveSignal(ctx, "1-5", "BareMint"); err != nil {
		t.Errorf("a bare mint is a valid signal: %v", err)
	}
	if permanent(errors.New("connection refused")) {
		t.Error("connection problems must be retried")
	}
}

func TestPositionsPairEachBuyWithItsSell(t *testing.T) {
	s, ctx, t0 := testStore(t), context.Background(), time.Now().Add(-time.Hour)
	for i, f := range []string{
		`{"action":"BUY","mint":"A","inUsdValue":1,"outUsdValue":1}`,
		`{"action":"SELL","mint":"A","inUsdValue":1.5,"outUsdValue":1.5}`,
		`{"action":"BUY","mint":"A","inUsdValue":2,"outUsdValue":2}`, // same token again
		`{"action":"SELL","mint":"A","inUsdValue":1,"outUsdValue":1}`,
		`{"action":"BUY","mint":"B","inUsdValue":3,"outUsdValue":3}`, // still open
		`{"action":"BUY","mint":"C","inUsdValue":4,"outUsdValue":4,"dryRun":true}`,
		`{"action":"SELL","mint":"C","inUsdValue":9,"outUsdValue":9}`, // live sale, paper position
	} {
		if err := s.SaveFill(ctx, streamID(t0.Add(time.Duration(i)*time.Minute), 0), f); err != nil {
			t.Fatal(err)
		}
	}
	got := one[string](t, s, `SELECT string_agg(mint || ':' || coalesce(pnl_usd::text, 'open'), ' ' ORDER BY opened_at) FROM positions`)
	if got != "A:0.5 A:-1 B:open C:open" {
		t.Errorf("got %q", got)
	}
}

func TestPositionsSoldInParts(t *testing.T) {
	s, ctx, t0 := testStore(t), context.Background(), time.Now().Add(-time.Hour)
	for i, f := range []string{
		`{"action":"BUY","mint":"A","inUsdValue":10,"outAmount":"1000","signature":"b1"}`,
		`{"action":"SELL","mint":"A","inAmount":"500","outUsdValue":6.5,"reason":"take_profit"}`,
		`{"action":"SELL","mint":"A","inAmount":"250","outUsdValue":4.5,"reason":"take_profit"}`,
		`{"action":"SELL","mint":"A","inAmount":"249","outUsdValue":2,"reason":"trailing_stop","signature":"last"}`, // one lost to rounding
		`{"action":"BUY","mint":"A","inUsdValue":10,"outAmount":"2000"}`,                                            // bought again
		`{"action":"SELL","mint":"A","inAmount":"500","outUsdValue":3,"reason":"take_profit"}`,
		`{"action":"BUY","mint":"B","inUsdValue":10,"outAmount":"1000"}`,
	} {
		if err := s.SaveFill(ctx, streamID(t0.Add(time.Duration(i)*time.Minute), 0), f); err != nil {
			t.Fatal(err)
		}
	}
	got := one[string](t, s, `SELECT string_agg(concat_ws(' ', mint, sells, sold_pct, coalesce(pnl_usd::text, 'open'), exit_usd,
		reason, extract(epoch FROM closed_at - opened_at)::int, sell_signature), ' | ' ORDER BY opened_at) FROM positions`)
	if want := "A 3 1 3 13 trailing_stop 180 last | A 1 0.25 open 3 take_profit | B 0 0 open"; got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

type fakePrices struct {
	prices map[string]float64
	err    error
	calls  [][]string
}

func (f *fakePrices) Get(_ context.Context, mints []string) (map[string]float64, error) {
	f.calls = append(f.calls, mints)
	return f.prices, f.err
}

func TestPriceChecks(t *testing.T) {
	s, ctx, t0 := testStore(t), context.Background(), time.Now().Truncate(time.Second)
	if err := s.SaveDecision(ctx, streamID(t0, 0), decision("A", true, "1")); err != nil {
		t.Fatal(err)
	}
	status := func(after time.Duration) string {
		return one[string](t, s, "SELECT status FROM price_checks WHERE after_s = $1", int(after.Seconds()))
	}
	run := func(p *fakePrices, at time.Duration) {
		_, err := s.checkPrices(ctx, p, t0.Add(at))
		if (err != nil) != (p.err != nil) {
			t.Fatal(err)
		}
	}

	early := &fakePrices{prices: map[string]float64{"A": 1}}
	run(early, 59*time.Second)
	if len(early.calls) != 0 {
		t.Error("nothing is due before a minute")
	}
	run(&fakePrices{prices: map[string]float64{"A": 2}}, 61*time.Second)
	if got := one[float64](t, s, "SELECT price_usd FROM price_checks WHERE after_s = 60"); got != 2 || status(time.Minute) != "ok" {
		t.Errorf("1m: %v %s", got, status(time.Minute))
	}

	// The API is down when the 5m check is due, then doesn't know the token.
	run(&fakePrices{err: errors.New("down")}, 5*time.Minute)
	run(&fakePrices{}, 5*time.Minute+10*time.Second)
	if got := status(5 * time.Minute); got != "pending" {
		t.Errorf("5m must keep trying within the tolerance, got %s", got)
	}
	run(&fakePrices{}, 6*time.Minute)
	if got := status(5 * time.Minute); got != "no_price" {
		t.Errorf("5m: %s, want no_price", got)
	}

	// Recorder off from minute 6 to minute 50: the 15m price must not be made up.
	late := &fakePrices{prices: map[string]float64{"A": 9}}
	run(late, 50*time.Minute)
	if got := status(15 * time.Minute); got != "missed" || len(late.calls) != 0 {
		t.Errorf("15m: %s, want missed (%d calls)", got, len(late.calls))
	}
	run(late, time.Hour+5*time.Minute) // within the tolerance of a 1h check
	if got := status(time.Hour); got != "ok" {
		t.Errorf("1h: %s, want ok", got)
	}
}

func TestPriceChecksAreBatched(t *testing.T) {
	s, ctx, t0 := testStore(t), context.Background(), time.Now()
	for i := range 120 {
		if err := s.SaveDecision(ctx, streamID(t0, i), decision(fmt.Sprint("mint", i), false, "1", "top10")); err != nil {
			t.Fatal(err)
		}
	}
	p := &fakePrices{}
	if _, err := s.checkPrices(ctx, p, t0.Add(65*time.Second)); err != nil {
		t.Fatal(err)
	}
	if len(p.calls) != 3 || len(p.calls[0]) != 50 || len(p.calls[2]) != 20 {
		t.Errorf("calls: %d", len(p.calls))
	}
}

func TestReport(t *testing.T) {
	s, ctx, t0 := testStore(t), context.Background(), time.Now().Add(-2*time.Hour)
	var out strings.Builder
	if err := s.Report(ctx, &out, 7); err != nil || !strings.Contains(out.String(), "No decisions recorded yet") {
		t.Fatalf("empty report: %v\n%s", err, out.String())
	}

	after := map[string]float64{}
	add := func(n int, mint string, pass bool, price1h float64, blockedBy ...string) {
		if err := s.SaveDecision(ctx, streamID(t0, n), decision(mint, pass, "1", blockedBy...)); err != nil {
			t.Fatal(err)
		}
		after[mint] = price1h
	}
	add(0, "good", true, 1.5)
	add(1, "bad", true, 0.1)
	add(2, "dead1", false, 0.01, "top10")
	add(3, "dead2", false, 0.02, "top10")
	add(4, "missed-gain", false, 3, "liquidity")
	add(5, "dead3", false, 0.01, "top10", "liquidity")
	if err := s.SaveDecision(ctx, streamID(t0, 6), decision("unpriced", false, "null", "top10")); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveDecision(ctx, streamID(t0.Add(time.Minute), 0), decision("good", false, "100", "top10")); err != nil { // seen again
		t.Fatal(err)
	}
	if _, err := s.checkPrices(ctx, &fakePrices{prices: after}, t0.Add(time.Hour+time.Minute)); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	if err := s.Report(ctx, &out, 7); err != nil {
		t.Fatal(err)
	}
	squeezed := strings.Join(strings.Fields(out.String()), " ")
	for _, want := range []string{
		"Tokens analyzed: 7, approved: 2. Decisions without a quote, left out below: 1 of 8.",
		"approved, 1h 2* -20% 50% 50%",
		"rejected, 1h 4* -98% 75% 25%",
		"top10 2* -98% 100% 0%",
		"liquidity 1* +200% 0% 100%",
	} {
		if !strings.Contains(squeezed, want) {
			t.Errorf("missing %q in:\n%s", want, out.String())
		}
	}
}

func TestJupiterPrices(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "k" || r.URL.Query().Get("ids") != "A,B,C" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, `{"A":{"usdPrice":1.2e-9,"decimals":6},"B":null}`)
	}))
	defer srv.Close()
	j := &jupiterPrices{base: srv.URL, apiKey: "k", http: srv.Client()}
	got, err := j.Get(context.Background(), []string{"A", "B", "C"})
	if err != nil || len(got) != 1 || math.Abs(got["A"]-1.2e-9) > 1e-20 {
		t.Errorf("got %v %v", got, err)
	}
	j.apiKey = ""
	if _, err := j.Get(context.Background(), []string{"A"}); err == nil {
		t.Error("an HTTP error must not look like an empty answer")
	}
}

// Real Redis: a message is acknowledged only once it is stored.
func TestConsumeAcksOnlyWhatIsStored(t *testing.T) {
	addr := os.Getenv("TEST_REDIS_ADDR")
	if addr == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("TEST_REDIS_ADDR must be set in CI")
		}
		t.Skip("set TEST_REDIS_ADDR to run the Redis tests")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	defer rdb.Close()
	ctx := context.Background()
	stream := fmt.Sprintf("test_%d", time.Now().UnixNano())
	defer rdb.Del(ctx, stream)
	add := func(v string) { rdb.XAdd(ctx, &redis.XAddArgs{Stream: stream, Values: map[string]any{"data": v}}) }
	pending := func() int64 { return rdb.XPending(ctx, stream, group).Val().Count }

	add("before the recorder existed")
	add("poison")
	add("last")

	// First run: storage is down, then the process stops.
	run, stop := context.WithTimeout(ctx, 300*time.Millisecond)
	consume(run, rdb, stream, func(context.Context, string, string) error { return errors.New("postgres is down") })
	stop()
	if pending() != 3 {
		t.Fatalf("pending = %d, want 3: nothing was stored", pending())
	}

	// Second run: storage is back.
	var saved []string
	run, stop = context.WithTimeout(ctx, 500*time.Millisecond)
	defer stop()
	consume(run, rdb, stream, func(_ context.Context, _, payload string) error {
		if payload == "poison" {
			return errBadMessage
		}
		saved = append(saved, payload)
		return nil
	})
	if strings.Join(saved, "|") != "before the recorder existed|last" || pending() != 0 {
		t.Errorf("saved %q, pending %d", saved, pending())
	}
}
