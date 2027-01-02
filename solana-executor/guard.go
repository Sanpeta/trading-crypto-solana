package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// Account limits, enforced here because this is the service that holds the
// key: whatever goes wrong upstream (a bad strategy, a bug, a flood of
// signals), no BUY gets past them. SELLs are never limited.

const (
	lamportsPerSol = 1_000_000_000
	wsolMint       = "So11111111111111111111111111111111111111112"

	pausedKey = "control:paused"

	guardWindow = 24 * time.Hour
	// A position that has not been priced for this long is counted as worth
	// nothing: it is stuck, or nobody is watching it.
	markMaxAge = 2 * time.Minute
)

// Limits on what the executor may buy. Zero disables a limit.
type Limits struct {
	MaxOpenPositions int
	MaxDailySpend    uint64 // lamports
	MaxDailyLoss     uint64 // lamports
}

// loadLimits reads the limits. They are on by default, and an invalid value is
// an error: a typo must not silently remove a limit.
//
// The limits in .env are the ceiling: a profile can lower them, never raise
// them. That way no profile, however it was written, risks more than you set.
func loadLimits(inputMint string, profile Profile) (Limits, error) {
	limits, err := parseLimits(envOr)
	if err != nil {
		return Limits{}, err
	}
	wanted, err := parseLimits(func(key, _ string) string {
		if v := profile.values[key]; v != "" {
			return v
		}
		return "0"
	})
	if err != nil {
		return Limits{}, fmt.Errorf("profile %s: %w", profile.Name, err)
	}
	limits = limits.tighten(wanted)
	spend, loss := limits.MaxDailySpend, limits.MaxDailyLoss
	if inputMint != wsolMint && (spend > 0 || loss > 0) {
		return Limits{}, fmt.Errorf("MAX_DAILY_SPEND_SOL and MAX_DAILY_LOSS_SOL only work with INPUT_MINT=%s; set both to 0 to trade with another token", wsolMint)
	}
	return limits, nil
}

// tighten takes the stricter of each limit. Zero is no limit.
func (l Limits) tighten(other Limits) Limits {
	stricter := func(a, b uint64) uint64 {
		if a == 0 || (b != 0 && b < a) {
			return b
		}
		return a
	}
	return Limits{
		MaxOpenPositions: int(stricter(uint64(l.MaxOpenPositions), uint64(other.MaxOpenPositions))),
		MaxDailySpend:    stricter(l.MaxDailySpend, other.MaxDailySpend),
		MaxDailyLoss:     stricter(l.MaxDailyLoss, other.MaxDailyLoss),
	}
}

func parseLimits(get func(key, def string) string) (Limits, error) {
	open, err := strconv.ParseUint(get("MAX_OPEN_POSITIONS", "5"), 10, 31)
	if err != nil {
		return Limits{}, fmt.Errorf("invalid MAX_OPEN_POSITIONS (a whole number, 0 or more): %w", err)
	}
	spend, err := parseSol("MAX_DAILY_SPEND_SOL", get("MAX_DAILY_SPEND_SOL", "1"))
	if err != nil {
		return Limits{}, err
	}
	loss, err := parseSol("MAX_DAILY_LOSS_SOL", get("MAX_DAILY_LOSS_SOL", "0.1"))
	if err != nil {
		return Limits{}, err
	}
	return Limits{MaxOpenPositions: int(open), MaxDailySpend: spend, MaxDailyLoss: loss}, nil
}

func parseSol(key, value string) (uint64, error) {
	v, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(v) || v < 0 || v > 1e9 {
		return 0, fmt.Errorf("invalid %s (a number, 0 or more)", key)
	}
	return uint64(math.Round(v * lamportsPerSol)), nil
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// Trade is a purchase in the ledger, kept until it stops counting.
type Trade struct {
	Mint     string `json:"mint"`
	BoughtAt int64  `json:"boughtAt"`
	Cost     uint64 `json:"cost"`               // lamports
	ClosedAt int64  `json:"closedAt,omitempty"` // 0 while open
	Proceeds uint64 `json:"proceeds,omitempty"` // lamports, partial sales included
	Tokens   uint64 `json:"tokens,omitempty"`   // bought, in base units (0 = unknown)
	Sold     uint64 `json:"sold,omitempty"`     // of those
}

// left is the share of the tokens still held, from 0 to 1.
func (t Trade) left() float64 {
	if t.Tokens == 0 {
		return 1
	}
	return max(0, 1-float64(t.Sold)/float64(t.Tokens))
}

// OpenPosition is what position-manager knows about a position.
type OpenPosition struct {
	Mint     string
	DryRun   bool
	EntryUsd float64
	EntryTs  int64
	LastUsd  float64
	LastTs   int64  // 0 = never priced
	Amount   uint64 // tokens held, in base units (0 = unknown)
}

// guardStore is the state behind the guard. Any error rejects the BUY.
type guardStore interface {
	Paused(ctx context.Context) (bool, error)
	Trades(ctx context.Context) (map[string]Trade, error)
	PutTrade(ctx context.Context, id string, t Trade) error
	DeleteTrades(ctx context.Context, ids ...string) error
	Positions(ctx context.Context) ([]OpenPosition, error)
	SaleDone(ctx context.Context, id string) (bool, error)
	PutSaleDone(ctx context.Context, id string) error
}

// Guard decides whether a BUY may go ahead. It assumes a single executor per
// wallet: the check and the reservation are atomic only within this process.
type Guard struct {
	mu     sync.Mutex
	limits Limits
	dryRun bool
	store  guardStore
	now    func() time.Time
}

func NewGuard(limits Limits, dryRun bool, store guardStore) *Guard {
	return &Guard{limits: limits, dryRun: dryRun, store: store, now: time.Now}
}

// Rejection explains why a BUY was refused.
type Rejection struct {
	Rule   string // paused | already_holding | max_open_positions | daily_spend | daily_loss | unavailable
	Detail string
}

// Reserve checks every limit and, if the BUY may go ahead, records it before
// any money moves, so that signals arriving together can't all fit in the same
// slot. The caller must then call Settle.
func (g *Guard) Reserve(ctx context.Context, mint string, cost uint64) (id string, rejected *Rejection) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()

	unavailable := func(err error) *Rejection {
		return &Rejection{"unavailable", "could not read the account limits: " + err.Error()}
	}
	paused, err := g.store.Paused(ctx)
	if err != nil {
		return "", unavailable(err)
	}
	if paused {
		return "", &Rejection{"paused", "trading is paused (" + pausedKey + "), `make resume` to buy again"}
	}
	trades, err := g.store.Trades(ctx)
	if err != nil {
		return "", unavailable(err)
	}
	positions, err := g.store.Positions(ctx)
	if err != nil {
		return "", unavailable(err)
	}
	if rejected := g.limits.check(mint, cost, trades, positions, g.dryRun, now); rejected != nil {
		return "", rejected
	}

	var expired []string
	for tradeID, t := range trades {
		if t.expired(positions, now) {
			expired = append(expired, tradeID)
		}
	}
	if len(expired) > 0 {
		_ = g.store.DeleteTrades(ctx, expired...) // only housekeeping
	}

	id = fmt.Sprintf("%s:%d", mint, now.UnixNano())
	if err := g.store.PutTrade(ctx, id, Trade{Mint: mint, BoughtAt: now.Unix(), Cost: cost}); err != nil {
		return "", unavailable(err)
	}
	return id, nil
}

// check applies every limit to a new purchase of `mint` for `cost`.
func (l Limits) check(mint string, cost uint64, trades map[string]Trade, positions []OpenPosition, dryRun bool, now time.Time) *Rejection {
	byMint := map[string]OpenPosition{}
	open := map[string]bool{}
	for _, p := range positions {
		byMint[p.Mint] = p
		if p.DryRun == dryRun && !p.dead(now) {
			open[p.Mint] = true
		}
	}

	windowStart := now.Add(-guardWindow).Unix()
	spent, lost := float64(0), float64(0)
	for _, t := range trades {
		if t.expired(positions, now) {
			continue
		}
		if t.BoughtAt > windowStart {
			spent += float64(t.Cost)
		}
		if t.BoughtAt > windowStart || t.ClosedAt != 0 {
			lost += float64(t.Cost) - t.value(byMint, now)
		}
		// Not tracked by position-manager yet: the BUY is still in progress.
		if p, tracked := byMint[t.Mint]; t.ClosedAt == 0 && (!tracked || p.DryRun != dryRun) {
			open[t.Mint] = true
		}
	}

	// A second BUY would replace the position and leave the tokens of the first
	// one with no stop loss.
	if _, tracked := byMint[mint]; tracked || open[mint] {
		return &Rejection{"already_holding", "there is already a position in this token"}
	}
	if l.MaxOpenPositions > 0 && len(open) >= l.MaxOpenPositions {
		return &Rejection{"max_open_positions", fmt.Sprintf("%d positions open, limit %d", len(open), l.MaxOpenPositions)}
	}
	if l.MaxDailySpend > 0 && spent+float64(cost) > float64(l.MaxDailySpend) {
		return &Rejection{"daily_spend", fmt.Sprintf("%s SOL spent in 24h, this BUY needs %s, limit %s", sol(spent), sol(float64(cost)), sol(float64(l.MaxDailySpend)))}
	}
	if l.MaxDailyLoss > 0 && lost >= float64(l.MaxDailyLoss) {
		return &Rejection{"daily_loss", fmt.Sprintf("down %s SOL in 24h counting open positions, limit %s", sol(lost), sol(float64(l.MaxDailyLoss)))}
	}
	return nil
}

// dead reports a position that nobody has been able to sell or even price for
// a day. It is already a total loss, so it must not take a slot forever.
func (p OpenPosition) dead(now time.Time) bool {
	old := now.Sub(time.Unix(p.EntryTs, 0)) > guardWindow
	return old && now.Sub(time.Unix(p.LastTs, 0)) > markMaxAge
}

// value is what the trade returned, or what it is worth now while it is open.
func (t Trade) value(byMint map[string]OpenPosition, now time.Time) float64 {
	if t.ClosedAt != 0 {
		return float64(t.Proceeds)
	}
	fresh := func(ts int64) bool { return now.Sub(time.Unix(ts, 0)) <= markMaxAge }
	p, tracked := byMint[t.Mint]
	received, held := float64(t.Proceeds), float64(t.Cost)*t.left()
	switch {
	case tracked && p.LastTs != 0 && fresh(p.LastTs) && p.EntryUsd > 0:
		// EntryUsd is also the cost of what is left
		return received + held*p.LastUsd/p.EntryUsd
	case fresh(t.BoughtAt):
		return received + held // just bought, not priced yet
	default:
		return received
	}
}

// expired reports whether the trade stopped counting: closed more than 24h
// ago, or bought more than 24h ago and no longer tracked by anyone.
func (t Trade) expired(positions []OpenPosition, now time.Time) bool {
	windowStart := now.Add(-guardWindow).Unix()
	if t.ClosedAt != 0 {
		return t.ClosedAt <= windowStart
	}
	if t.BoughtAt > windowStart {
		return false
	}
	for _, p := range positions {
		if p.Mint == t.Mint {
			return false
		}
	}
	return true
}

// Outcome of a reserved BUY.
type Outcome int

const (
	// NothingBought: definitely no money moved. Gives the reservation back.
	NothingBought Outcome = iota
	// MaybeBought: the order was sent but nobody knows if it went through. The
	// money counts as spent; no position is tracked, so the slot is freed.
	MaybeBought
	// Bought: the position is open.
	Bought
)

// Settle records how a reserved BUY ended, and how many tokens it got.
func (g *Guard) Settle(ctx context.Context, id string, outcome Outcome, tokens uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var err error
	switch outcome {
	case NothingBought:
		err = g.store.DeleteTrades(ctx, id)
	default:
		var trades map[string]Trade
		if trades, err = g.store.Trades(ctx); err == nil {
			if t, ok := trades[id]; ok {
				t.Tokens = tokens
				if outcome == MaybeBought {
					t.ClosedAt, t.Proceeds = g.now().Unix(), t.Cost
				}
				err = g.store.PutTrade(ctx, id, t)
			}
		}
	}
	if err != nil {
		// The reservation stays, so the limits err on the strict side.
		log.Printf("⚠️ limits: could not update %s: %v", id, err)
	}
}

// allSold absorbs rounding: this share of the tokens counts as all of them.
const allSold = 0.995

// Sold records a sale of `tokens` (0 = unknown, counts as everything). Proceeds
// go to the most recent trade of the mint; selling the rest closes them all.
func (g *Guard) Sold(ctx context.Context, mint string, tokens, proceeds uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	trades, err := g.store.Trades(ctx)
	if err != nil {
		log.Printf("⚠️ limits: sale of %s not recorded: %v", mint, err)
		return
	}
	latest := ""
	for id, t := range trades {
		if t.Mint == mint && t.ClosedAt == 0 && (latest == "" || t.BoughtAt > trades[latest].BoughtAt) {
			latest = id
		}
	}
	if latest == "" {
		return
	}
	t := trades[latest]
	if t.Tokens == 0 && tokens > 0 {
		// Bought by 0.2.0 or older, which didn't keep the amount. This sale isn't
		// published yet, so position-manager still has what was held before it.
		t.Tokens = g.held(ctx, mint)
	}
	t.Proceeds += proceeds
	t.Sold += tokens
	over := tokens == 0 || t.Tokens == 0 || float64(t.Sold) >= float64(t.Tokens)*allSold
	trades[latest] = t
	for id, t := range trades {
		if t.Mint != mint || t.ClosedAt != 0 || (!over && id != latest) {
			continue
		}
		if over {
			t.ClosedAt = g.now().Unix()
		}
		if err := g.store.PutTrade(ctx, id, t); err != nil {
			log.Printf("⚠️ limits: sale of %s not recorded: %v", mint, err)
		}
	}
}

// held is how many tokens of a mint position-manager has, 0 if unknown.
func (g *Guard) held(ctx context.Context, mint string) uint64 {
	positions, err := g.store.Positions(ctx)
	if err != nil {
		return 0
	}
	for _, p := range positions {
		if p.Mint == mint && p.DryRun == g.dryRun {
			return p.Amount
		}
	}
	return 0
}

// AlreadySold reports whether this decision to sell was already carried out.
// Selling a part twice would leave position-manager with a wrong amount. When
// in doubt the answer is no: not selling is the bigger risk.
func (g *Guard) AlreadySold(ctx context.Context, id string) bool {
	if id == "" {
		return false
	}
	done, err := g.store.SaleDone(ctx, id)
	if err != nil {
		log.Printf("⚠️ could not check if %s was already sold: %v", id, err)
	}
	return done
}

// MarkSold remembers that a decision to sell was carried out.
func (g *Guard) MarkSold(ctx context.Context, id string) {
	if id == "" {
		return
	}
	if err := g.store.PutSaleDone(ctx, id); err != nil {
		log.Printf("⚠️ sale %s not remembered: %v", id, err)
	}
}

func sol(lamports float64) string {
	return strconv.FormatFloat(math.Round(lamports/lamportsPerSol*1e4)/1e4, 'f', -1, 64)
}

// Describe summarizes the limits for the startup log.
func (l Limits) Describe() string {
	part := func(on bool, name, value string) string {
		if !on {
			return name + ": NO LIMIT"
		}
		return name + ": " + value
	}
	return strings.Join([]string{
		part(l.MaxOpenPositions > 0, "open positions", strconv.Itoa(l.MaxOpenPositions)),
		part(l.MaxDailySpend > 0, "spent in 24h", sol(float64(l.MaxDailySpend))+" SOL"),
		part(l.MaxDailyLoss > 0, "lost in 24h", sol(float64(l.MaxDailyLoss))+" SOL"),
	}, " | ")
}

// redisGuardStore keeps the ledger in a Redis hash, so it survives restarts.
// Paper trades have their own: going live must start from zero.
type redisGuardStore struct {
	rdb       *redis.Client
	tradesKey string
}

func newRedisGuardStore(rdb *redis.Client, dryRun bool) *redisGuardStore {
	key := "guard:trades"
	if dryRun {
		key += ":dry"
	}
	return &redisGuardStore{rdb: rdb, tradesKey: key}
}

func (s *redisGuardStore) Paused(ctx context.Context) (bool, error) {
	n, err := s.rdb.Exists(ctx, pausedKey).Result()
	return n > 0, err
}

func (s *redisGuardStore) Trades(ctx context.Context) (map[string]Trade, error) {
	raw, err := s.rdb.HGetAll(ctx, s.tradesKey).Result()
	if err != nil {
		return nil, err
	}
	out := make(map[string]Trade, len(raw))
	for id, v := range raw {
		var t Trade
		if err := json.Unmarshal([]byte(v), &t); err != nil {
			return nil, fmt.Errorf("%s %s: %w", s.tradesKey, id, err)
		}
		out[id] = t
	}
	return out, nil
}

func (s *redisGuardStore) PutTrade(ctx context.Context, id string, t Trade) error {
	v, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return s.rdb.HSet(ctx, s.tradesKey, id, v).Err()
}

func (s *redisGuardStore) DeleteTrades(ctx context.Context, ids ...string) error {
	return s.rdb.HDel(ctx, s.tradesKey, ids...).Err()
}

func (s *redisGuardStore) SaleDone(ctx context.Context, id string) (bool, error) {
	n, err := s.rdb.Exists(ctx, "sell:done:"+id).Result()
	return n > 0, err
}

func (s *redisGuardStore) PutSaleDone(ctx context.Context, id string) error {
	return s.rdb.Set(ctx, "sell:done:"+id, 1, 24*time.Hour).Err()
}

func (s *redisGuardStore) Positions(ctx context.Context) ([]OpenPosition, error) {
	mints, err := s.rdb.SMembers(ctx, "positions").Result()
	if err != nil {
		return nil, err
	}
	out := make([]OpenPosition, 0, len(mints))
	for _, mint := range mints {
		h, err := s.rdb.HGetAll(ctx, "pos:"+mint).Result()
		if err != nil {
			return nil, err
		}
		p := OpenPosition{Mint: mint}
		p.DryRun, _ = strconv.ParseBool(h["dryRun"])
		p.EntryUsd, _ = strconv.ParseFloat(h["entryUsd"], 64)
		p.EntryTs, _ = strconv.ParseInt(h["entryTs"], 10, 64)
		p.LastUsd, _ = strconv.ParseFloat(h["lastUsd"], 64)
		p.LastTs, _ = strconv.ParseInt(h["lastTs"], 10, 64)
		p.Amount, _ = strconv.ParseUint(h["amount"], 10, 64)
		out = append(out, p)
	}
	return out, nil
}
