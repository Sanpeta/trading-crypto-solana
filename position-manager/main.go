package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

type FillEvent struct {
	Action      string  `json:"action"` // BUY / SELL
	Mint        string  `json:"mint"`   // token mint
	InAmount    string  `json:"inAmount"`
	OutAmount   string  `json:"outAmount"`
	InUsdValue  float64 `json:"inUsdValue"`
	OutUsdValue float64 `json:"outUsdValue"`
	Signature   string  `json:"signature"`
	Ts          int64   `json:"ts"`
	DryRun      bool    `json:"dryRun,omitempty"`
	Profile     string  `json:"profile,omitempty"`
}

type UltraQuoteResp struct {
	InAmount       string  `json:"inAmount"`
	OutAmount      string  `json:"outAmount"`
	InUsdValue     float64 `json:"inUsdValue"`
	OutUsdValue    float64 `json:"outUsdValue"`
	PriceImpactPct string  `json:"priceImpactPct"`
	PriceImpact    float64 `json:"priceImpact"`
	Error          string  `json:"error"`
}

type Signal struct {
	Action string `json:"action"`           // SELL
	Mint   string `json:"mint"`             // token mint
	Amount string `json:"amount,omitempty"` // token base units
	Reason string `json:"reason,omitempty"` // see Exit
	ID     string `json:"id,omitempty"`     // see sellID
	DryRun bool   `json:"dryRun"`           // a paper position: there are no tokens to sell
}

func getEnv(key, def string) string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	return v
}

func getEnvInt(key string, def int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	i, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return i
}

func redisKeyPos(mint string) string { return "pos:" + mint }

// loadRules reads the exit rules. Everything wrong is an error: a stop loss
// that silently becomes another one is the worst kind of bug here.
func loadRules(profile Profile) (ExitRules, error) {
	var problem error
	// The sign is ignored, people write a stop loss of 10% both ways.
	fraction := func(key string, def, low, high float64) float64 {
		text := profile.Get(key)
		if text == "" {
			return def
		}
		v, err := strconv.ParseFloat(text, 64)
		if v = math.Abs(v); problem == nil && (err != nil || !(v >= low && v <= high)) {
			problem = fmt.Errorf("%s=%s: must be a fraction from %g to %g, where 0.10 is 10%%", key, text, low, high)
		}
		return v
	}
	rules := ExitRules{
		TakeProfit:    fraction("TAKE_PROFIT_PCT", 0.20, 0.001, 1000),
		StopLoss:      fraction("STOP_LOSS_PCT", 0.10, 0.001, 1),
		TrailActivate: fraction("TRAIL_ACTIVATE_PCT", 0.10, 0, 1000),
		TrailDrop:     fraction("TRAIL_DROP_PCT", 0.06, 0.001, 1000),
		Breakeven:     fraction("BREAKEVEN_AFTER_PCT", 0, 0, 1000),
		MaxHold:       600 * time.Second,
	}
	if problem != nil {
		return ExitRules{}, problem
	}
	if text := profile.Get("MAX_HOLD_SECONDS"); text != "" {
		n, err := strconv.ParseUint(text, 10, 31)
		if err != nil {
			return ExitRules{}, fmt.Errorf("MAX_HOLD_SECONDS=%s: must be a whole number of seconds, 0 for no limit", text)
		}
		rules.MaxHold = time.Duration(n) * time.Second
	}
	var err error
	if rules.Ladder, err = parseLadder(profile.Get("TAKE_PROFIT_LADDER")); err != nil {
		return ExitRules{}, fmt.Errorf("TAKE_PROFIT_LADDER: %w", err)
	}
	return rules, nil
}

// rulesFor returns the rules a position was bought under. Changing the profile
// must not change the stop loss of what is already open.
func (m *Manager) rulesFor(p *Position) ExitRules {
	if p.Profile == m.profile {
		return m.rules
	}
	if r, ok := m.otherRules[p.Profile]; ok {
		return r
	}
	profile, err := loadProfile(m.profilesDir, p.Profile)
	rules := m.rules
	if err == nil {
		rules, err = loadRules(profile)
	}
	if err != nil {
		rules = m.rules
		log.Printf("⚠️ %s was bought with profile %q, which can't be used anymore (%v): following the current rules", p.Mint, p.Profile, err)
	} else {
		log.Printf("📐 exits for what was bought with %s: %s", profileLabel(p.Profile), rules)
	}
	m.otherRules[p.Profile] = rules
	return rules
}

func profileLabel(name string) string {
	if name == "" {
		return "no profile"
	}
	return "profile " + name
}

// Manager follows every open position. The mutex guards the map and the
// positions in it; it is never held during a quote, which can take seconds.
type Manager struct {
	mu        sync.Mutex
	positions map[string]*Position

	profile     string // the one in use, "" = none
	rules       ExitRules
	otherRules  map[string]ExitRules // by profile, for positions bought under others
	profilesDir string

	sellRetry int // seconds
	signalCh  string
	rdb       *redis.Client
	streams   *Streams
	quote     func(p Position) (float64, error) // USD value of what is left
	now       func() time.Time
}

func main() {
	ctx := context.Background()

	redisAddr := getEnv("REDIS_ADDR", "redis://redis:6379")
	rdb, err := newRedis(redisAddr, getEnv("REDIS_PASSWORD", ""), getEnvInt("REDIS_DB", 0))
	if err != nil {
		log.Fatalf("redis: %v", err)
	}
	log.Println("✅ position-manager connected to Redis")

	profile, err := loadProfile(profilesDir(), os.Getenv("PROFILE"))
	if err != nil {
		log.Fatalf("❌ %v", err)
	}
	rules, err := loadRules(profile)
	if err != nil {
		log.Fatalf("❌ %v", err)
	}
	log.Printf("📐 exits (%s): %s", profileLabel(profile.Name), rules)

	jupBase := strings.TrimRight(getEnv("JUP_BASE", "https://api.jup.ag"), "/")
	jupKey := getEnv("JUP_API_KEY", "")
	taker := getEnv("TAKER_PUBKEY", "")
	outputMint := getEnv("OUTPUT_MINT", "So11111111111111111111111111111111111111112")

	m := &Manager{
		positions: map[string]*Position{},

		profile:     profile.Name,
		rules:       rules,
		otherRules:  map[string]ExitRules{},
		profilesDir: profilesDir(),

		sellRetry: getEnvInt("SELL_RETRY_SECONDS", 30),
		signalCh:  getEnv("TRADE_SIGNAL_CHANNEL", "trade_signal"),
		rdb:       rdb,
		streams:   NewStreams(rdb),
		now:       time.Now,
		quote: func(p Position) (float64, error) {
			quoteTaker := taker
			if p.DryRun {
				quoteTaker = "" // the tokens are not in the wallet
			}
			return quoteOutUsd(jupBase, jupKey, quoteTaker, p.Mint, outputMint, p.Amount)
		},
	}
	m.load(ctx)

	go func() {
		err := m.streams.Consume(ctx, getEnv("TRADE_FILLS_CHANNEL", "trade_fills"), "position-manager", func(msg StreamMsg) {
			m.onFill(ctx, msg)
		})
		log.Fatalf("❌ fills consumer stopped: %v", err)
	}()
	go func() {
		err := m.streams.Consume(ctx, getEnv("TRADE_ERRORS_CHANNEL", "trade_errors"), "position-manager", m.onError)
		log.Fatalf("❌ errors consumer stopped: %v", err)
	}()

	ticker := time.NewTicker(time.Duration(getEnvInt("CHECK_INTERVAL_SECONDS", 2)) * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		for _, mint := range m.mints() {
			m.check(ctx, mint)
		}
	}
}

// onFill opens a position on a BUY and reduces or closes it on a SELL.
func (m *Manager) onFill(ctx context.Context, msg StreamMsg) {
	var fill FillEvent
	if err := json.Unmarshal([]byte(msg.Payload), &fill); err != nil {
		return
	}
	mint := strings.TrimSpace(fill.Mint)
	if mint == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	pos := m.positions[mint]
	if pos != nil && pos.seen(msg.ID) {
		return
	}

	switch strings.ToUpper(strings.TrimSpace(fill.Action)) {
	case "BUY":
		amount := strings.TrimSpace(fill.OutAmount)
		if parseAmount(amount).Sign() == 0 || fill.InUsdValue <= 0 {
			log.Printf("⚠️ %s: BUY fill without amount or cost, this position can't be managed (out=%q usd=%v)", mint, amount, fill.InUsdValue)
			return
		}
		pos = &Position{
			Mint: mint, InitialAmount: amount, Amount: amount, EntryUsd: fill.InUsdValue,
			EntryTs: m.now().Unix(), DryRun: fill.DryRun, Profile: fill.Profile, LastFillID: msg.ID,
		}
		m.positions[mint] = pos
		m.save(ctx, pos)
		log.Printf("📌 %sNEW POSITION %s amount=%s entryUsd=%.4f sig=%s", pos.tag(), mint, amount, pos.EntryUsd, shortSig(fill.Signature))

	case "SELL":
		if pos == nil {
			return
		}
		if !pos.sell(fill, msg.ID) {
			m.save(ctx, pos)
			log.Printf("✂️ %sPARTIAL SALE %s for $%.4f, %.0f%% sold so far (sig=%s)", pos.tag(), mint, fill.OutUsdValue, pos.soldShare()*100, shortSig(fill.Signature))
			return
		}
		delete(m.positions, mint)
		_ = m.rdb.SRem(ctx, "positions", mint).Err()
		_ = m.rdb.Del(ctx, redisKeyPos(mint)).Err()
		log.Printf("🏁 %sPOSITION CLOSED %s (sig=%s)", dryTag(fill.DryRun), mint, shortSig(fill.Signature))
	}
}

// onError lets a SELL that is known to have failed be sent again soon, instead
// of after SELL_RETRY_SECONDS: a stop loss can't wait. The pause doubles with
// every failure in a row, for tokens that nobody can sell.
func (m *Manager) onError(msg StreamMsg) {
	var e struct{ Action, Mint, Status string }
	if json.Unmarshal([]byte(msg.Payload), &e) != nil || !strings.EqualFold(e.Action, "SELL") {
		return
	}
	if e.Status == "unknown" {
		return // it may have gone through, so give the fill time to arrive
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	pos := m.positions[strings.TrimSpace(e.Mint)]
	if pos == nil || pos.SellPendingSince == 0 {
		return
	}
	wait := min(2<<min(pos.sellErrors, 10), m.sellRetry)
	pos.sellErrors++
	pos.SellPendingSince = m.now().Unix() - int64(m.sellRetry-wait)
}

func (m *Manager) mints() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.positions))
	for mint := range m.positions {
		out = append(out, mint)
	}
	return out
}

// check prices one position and sells it if a rule says so.
func (m *Manager) check(ctx context.Context, mint string) {
	m.mu.Lock()
	pos := m.positions[mint]
	if pos == nil {
		m.mu.Unlock()
		return
	}
	if exit := m.rulesFor(pos).Expired(pos, m.now()); exit != nil {
		m.requestSell(ctx, pos, exit)
		m.mu.Unlock()
		return
	}
	asked := *pos
	m.mu.Unlock()

	usd, err := m.quote(asked)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.positions[mint] != pos || pos.Amount != asked.Amount {
		return // sold while we were asking: this price is for another amount
	}
	if err != nil {
		// Without a price there is no stop loss, so this must not be silent.
		if pos.quoteErrors++; pos.quoteErrors == 1 || pos.quoteErrors%30 == 0 {
			log.Printf("⚠️ %s%s can't be priced (%d in a row): %v", pos.tag(), mint, pos.quoteErrors, err)
		}
		return
	}
	pos.quoteErrors = 0
	pnl := usd/pos.EntryUsd - 1
	pos.LastUsd = usd
	pos.PeakPnlPct = max(pos.PeakPnlPct, pnl)
	_ = m.rdb.HSet(ctx, redisKeyPos(mint), map[string]any{
		"lastUsd":    strconv.FormatFloat(usd, 'f', 10, 64),
		"lastPnlPct": strconv.FormatFloat(pnl, 'f', 10, 64),
		"lastTs":     m.now().Unix(),
		"peakPnlPct": strconv.FormatFloat(pos.PeakPnlPct, 'f', 10, 64),
	}).Err()

	if exit := m.rulesFor(pos).Decide(pos, pnl); exit != nil {
		m.requestSell(ctx, pos, exit)
	}
}

// requestSell sends at most one SELL per SELL_RETRY_SECONDS. The position only
// changes when the fill comes back.
func (m *Manager) requestSell(ctx context.Context, pos *Position, exit *Exit) {
	now := m.now().Unix()
	if !shouldSendSell(pos, now, m.sellRetry) {
		return
	}
	retry := ""
	if pos.SellPendingSince != 0 {
		retry = " (retry)"
	}
	log.Printf("🔔 %s%s: %s -> SELL %s of %s%s", pos.tag(), exit.Reason, exit.Detail, exit.Amount, pos.Mint, retry)
	pos.SellPendingSince = now
	_ = m.rdb.HSet(ctx, redisKeyPos(pos.Mint), "sellPendingSince", now).Err()

	signal, _ := json.Marshal(Signal{Action: "SELL", Mint: pos.Mint, Amount: exit.Amount.String(), Reason: exit.Reason, ID: pos.sellID(), DryRun: pos.DryRun})
	if err := m.streams.Publish(ctx, m.signalCh, string(signal)); err != nil {
		log.Printf("⚠️ SELL not published: %v", err)
	}
}

func (m *Manager) save(ctx context.Context, p *Position) {
	_, err := m.rdb.TxPipelined(ctx, func(tx redis.Pipeliner) error {
		tx.SAdd(ctx, "positions", p.Mint)
		tx.HSet(ctx, redisKeyPos(p.Mint), p.fields())
		return nil
	})
	if err != nil {
		log.Printf("⚠️ %s not saved: %v", p.Mint, err)
	}
}

func (m *Manager) load(ctx context.Context) {
	mints, err := m.rdb.SMembers(ctx, "positions").Result()
	if err != nil {
		log.Fatalf("❌ open positions can't be read: %v", err)
	}
	for _, mint := range mints {
		h, err := m.rdb.HGetAll(ctx, redisKeyPos(mint)).Result()
		if err != nil {
			log.Fatalf("❌ position %s can't be read: %v", mint, err)
		}
		if p := positionFromHash(mint, h); p != nil {
			m.positions[mint] = p
		} else {
			log.Printf("⚠️ %s is listed as open but has no usable data", mint)
		}
	}
	log.Printf("♻️ positions loaded: %d", len(m.positions))
}

func newRedis(redisAddr, pass string, db int) (*redis.Client, error) {
	opt, err := redis.ParseURL(redisAddr)
	if err != nil {
		opt = &redis.Options{Addr: redisAddr, Password: pass, DB: db}
	} else {
		opt.Password = pass
		opt.DB = db
	}
	rdb := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		return nil, err
	}
	return rdb, nil
}

// quoteOutUsd asks Jupiter Ultra what selling `amount` would return, in USD.
func quoteOutUsd(jupBase, apiKey, taker, inMint, outMint, amount string) (float64, error) {
	u := fmt.Sprintf("%s/ultra/v1/order?inputMint=%s&outputMint=%s&amount=%s", jupBase, inMint, outMint, amount)
	if taker != "" {
		u += "&taker=" + urlQueryEscape(taker)
	}

	req, _ := http.NewRequest("GET", u, nil)
	if apiKey != "" {
		req.Header.Set("x-api-key", apiKey)
	}
	client := &http.Client{Timeout: 6 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	var out UltraQuoteResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, err
	}
	if out.Error != "" || out.OutUsdValue <= 0 {
		return 0, fmt.Errorf("quote failed: %s", out.Error)
	}
	return out.OutUsdValue, nil
}

func urlQueryEscape(s string) string {
	r := strings.NewReplacer(":", "%3A", "/", "%2F", "?", "%3F", "&", "%26", "=", "%3D", "+", "%2B", "#", "%23")
	return r.Replace(s)
}

func shortSig(sig string) string {
	sig = strings.TrimSpace(sig)
	if len(sig) <= 10 {
		return sig
	}
	return sig[:5] + "..." + sig[len(sig)-5:]
}
