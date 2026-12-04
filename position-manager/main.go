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
	Mint        string  `json:"mint"`   // token mint (da posição)
	InAmount    string  `json:"inAmount"`
	OutAmount   string  `json:"outAmount"`
	InUsdValue  float64 `json:"inUsdValue"`
	OutUsdValue float64 `json:"outUsdValue"`
	Signature   string  `json:"signature"`
	Ts          int64   `json:"ts"`
	DryRun      bool    `json:"dryRun,omitempty"`
}

type Position struct {
	Mint       string
	Amount     string  // token base units (string)
	EntryUsd   float64 // custo em USD (aprox) na entrada
	EntryTs    int64
	PeakPnlPct float64
	DryRun     bool
	// SellPendingSince is when the last SELL signal was sent (0 = none). A new
	// SELL is only sent after SELL_RETRY_SECONDS without a SELL fill (#23).
	SellPendingSince int64
}

// shouldSendSell reports whether a SELL may be sent now for this position.
func shouldSendSell(p *Position, now int64, retrySeconds int) bool {
	return p.SellPendingSince == 0 || now-p.SellPendingSince >= int64(retrySeconds)
}

func (p *Position) tag() string { return dryTag(p.DryRun) }

func dryTag(dry bool) string {
	if dry {
		return "[DRY] "
	}
	return ""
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
}

func getEnv(key, def string) string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	return v
}

func getEnvFloat(key string, def float64) float64 {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return def
	}
	return f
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

func main() {
	ctx := context.Background()

	redisAddr := getEnv("REDIS_ADDR", "redis://redis:6379")
	redisPass := getEnv("REDIS_PASSWORD", "")
	redisDB := getEnvInt("REDIS_DB", 0)

	fillsCh := getEnv("TRADE_FILLS_CHANNEL", "trade_fills")
	signalCh := getEnv("TRADE_SIGNAL_CHANNEL", "trade_signal")

	jupBase := strings.TrimRight(getEnv("JUP_BASE", "https://api.jup.ag"), "/")
	jupKey := getEnv("JUP_API_KEY", "")
	taker := getEnv("TAKER_PUBKEY", "")
	outputMint := getEnv("OUTPUT_MINT", "So11111111111111111111111111111111111111112") // vender para SOL

	tp := getEnvFloat("TAKE_PROFIT_PCT", 0.20)    // +20%
	sl := getEnvFloat("STOP_LOSS_PCT", 0.10)      // -10%
	maxHold := getEnvInt("MAX_HOLD_SECONDS", 600) // 10 min

	trailOn := getEnvFloat("TRAIL_ACTIVATE_PCT", 0.10)
	trailDrop := getEnvFloat("TRAIL_DROP_PCT", 0.06)
	interval := getEnvInt("CHECK_INTERVAL_SECONDS", 2)
	sellRetry := getEnvInt("SELL_RETRY_SECONDS", 30)

	rdb, err := newRedis(redisAddr, redisPass, redisDB)
	if err != nil {
		log.Fatalf("redis: %v", err)
	}
	log.Printf("✅ position-manager conectado ao Redis (%s)", redisAddr)

	positions := make(map[string]*Position)
	var mu sync.Mutex

	loadPositions(ctx, rdb, positions, &mu)

	streams := NewStreams(rdb)

	// Escuta fills do executor: cria posição no BUY, remove no SELL.
	// Consumer group: um fill recebido durante um restart não se perde.
	go func() {
		err := streams.Consume(ctx, fillsCh, "position-manager", func(m StreamMsg) {
			var fill FillEvent
			if err := json.Unmarshal([]byte(m.Payload), &fill); err != nil {
				return
			}
			act := strings.ToUpper(strings.TrimSpace(fill.Action))
			mint := strings.TrimSpace(fill.Mint)
			if mint == "" {
				return
			}

			if act == "BUY" {
				// amount do token comprado normalmente vem em OutAmount
				amt := strings.TrimSpace(fill.OutAmount)
				if amt == "" {
					return
				}
				entryUsd := fill.InUsdValue
				if entryUsd <= 0 {
					// sem USD não dá pra calcular pnl; ignora
					return
				}

				pos := &Position{
					Mint:     mint,
					Amount:   amt,
					EntryUsd: entryUsd,
					EntryTs:  time.Now().Unix(),
					DryRun:   fill.DryRun,
				}

				mu.Lock()
				positions[mint] = pos
				mu.Unlock()

				persistPosition(ctx, rdb, pos)
				log.Printf("📌 %sNOVA POSIÇÃO: %s amount=%s entryUsd=%.4f sig=%s", pos.tag(), mint, amt, entryUsd, shortSig(fill.Signature))
				return
			}

			if act == "SELL" {
				// encerra se existir
				mu.Lock()
				_, ok := positions[mint]
				mu.Unlock()
				if ok {
					removePosition(ctx, rdb, &mu, positions, mint)
					log.Printf("🏁 %sPOSIÇÃO ENCERRADA: %s (sig=%s)", dryTag(fill.DryRun), mint, shortSig(fill.Signature))
				}
				return
			}
		})
		log.Fatalf("❌ consumer de fills parou: %v", err)
	}()

	ticker := time.NewTicker(time.Duration(interval) * time.Second)
	defer ticker.Stop()

	for range ticker.C {
		mu.Lock()
		var mints []string
		for mint := range positions {
			mints = append(mints, mint)
		}
		mu.Unlock()

		for _, mint := range mints {
			mu.Lock()
			pos := positions[mint]
			mu.Unlock()
			if pos == nil {
				continue
			}

			// sends at most one SELL per SELL_RETRY_SECONDS while waiting for the fill
			requestSell := func(reason string) {
				now := time.Now().Unix()
				if !shouldSendSell(pos, now, sellRetry) {
					return
				}
				retry := ""
				if pos.SellPendingSince != 0 {
					retry = fmt.Sprintf(" (retry, no SELL fill after %ds)", now-pos.SellPendingSince)
				}
				log.Printf("%s%s -> SELL %s%s", pos.tag(), reason, pos.Mint, retry)
				pos.SellPendingSince = now
				_ = rdb.HSet(ctx, redisKeyPos(pos.Mint), "sellPendingSince", now).Err()
				trySell(ctx, streams, signalCh, pos)
			}

			age := int(time.Now().Unix() - pos.EntryTs)
			if maxHold > 0 && age >= maxHold {
				// não remove imediatamente; espera o fill de SELL confirmar
				requestSell(fmt.Sprintf("⏳ MAX HOLD (%ds)", age))
				continue
			}

			// a dry-run position is not in the wallet: quote without a taker
			quoteTaker := taker
			if pos.DryRun {
				quoteTaker = ""
			}
			outUsd, err := quoteOutUsd(jupBase, jupKey, quoteTaker, pos.Mint, outputMint, pos.Amount)
			if err != nil {
				continue
			}

			pnlPct := (outUsd - pos.EntryUsd) / pos.EntryUsd
			recordMark(ctx, rdb, pos, outUsd, pnlPct)

			if pnlPct > pos.PeakPnlPct {
				pos.PeakPnlPct = pnlPct
				updatePeak(ctx, rdb, pos)
			}

			if pnlPct <= -math.Abs(sl) {
				requestSell(fmt.Sprintf("🛑 STOP LOSS pnl=%.2f%%", pnlPct*100))
				continue
			}
			if pnlPct >= math.Abs(tp) {
				requestSell(fmt.Sprintf("✅ TAKE PROFIT pnl=%.2f%%", pnlPct*100))
				continue
			}
			if pos.PeakPnlPct >= math.Abs(trailOn) && (pos.PeakPnlPct-pnlPct) >= math.Abs(trailDrop) {
				requestSell(fmt.Sprintf("📉 TRAILING STOP peak=%.2f%% now=%.2f%%", pos.PeakPnlPct*100, pnlPct*100))
				continue
			}
		}
	}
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

// Ultra /order retorna outUsdValue (aprox) :contentReference[oaicite:1]{index=1}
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

func trySell(ctx context.Context, streams *Streams, ch string, pos *Position) {
	s := Signal{Action: "SELL", Mint: pos.Mint, Amount: pos.Amount}
	b, _ := json.Marshal(s)
	if err := streams.Publish(ctx, ch, string(b)); err != nil {
		log.Printf("⚠️ falha ao publicar SELL: %v", err)
	}
}

func persistPosition(ctx context.Context, rdb *redis.Client, p *Position) {
	_ = rdb.SAdd(ctx, "positions", p.Mint).Err()
	key := redisKeyPos(p.Mint)
	_ = rdb.HSet(ctx, key, map[string]any{
		"amount":     p.Amount,
		"entryUsd":   fmt.Sprintf("%.10f", p.EntryUsd),
		"entryTs":    p.EntryTs,
		"peakPnlPct": fmt.Sprintf("%.10f", p.PeakPnlPct),
		"dryRun":     strconv.FormatBool(p.DryRun),
	}).Err()
}

// recordMark stores the latest mark-to-market so dashboards can show live PnL.
func recordMark(ctx context.Context, rdb *redis.Client, p *Position, outUsd, pnlPct float64) {
	_ = rdb.HSet(ctx, redisKeyPos(p.Mint), map[string]any{
		"lastUsd":    fmt.Sprintf("%.10f", outUsd),
		"lastPnlPct": fmt.Sprintf("%.10f", pnlPct),
		"lastTs":     time.Now().Unix(),
	}).Err()
}

func updatePeak(ctx context.Context, rdb *redis.Client, p *Position) {
	key := redisKeyPos(p.Mint)
	_ = rdb.HSet(ctx, key, "peakPnlPct", fmt.Sprintf("%.10f", p.PeakPnlPct)).Err()
}

func removePosition(ctx context.Context, rdb *redis.Client, mu *sync.Mutex, positions map[string]*Position, mint string) {
	mu.Lock()
	delete(positions, mint)
	mu.Unlock()
	_ = rdb.SRem(ctx, "positions", mint).Err()
	_ = rdb.Del(ctx, redisKeyPos(mint)).Err()
}

func loadPositions(ctx context.Context, rdb *redis.Client, positions map[string]*Position, mu *sync.Mutex) {
	mints, err := rdb.SMembers(ctx, "positions").Result()
	if err != nil || len(mints) == 0 {
		return
	}
	for _, mint := range mints {
		h, err := rdb.HGetAll(ctx, redisKeyPos(mint)).Result()
		if err != nil || len(h) == 0 {
			continue
		}
		entryUsd, _ := strconv.ParseFloat(h["entryUsd"], 64)
		entryTs, _ := strconv.ParseInt(h["entryTs"], 10, 64)
		peak, _ := strconv.ParseFloat(h["peakPnlPct"], 64)
		amt := h["amount"]
		if amt == "" || entryUsd <= 0 {
			continue
		}
		dry, _ := strconv.ParseBool(h["dryRun"])
		sellPending, _ := strconv.ParseInt(h["sellPendingSince"], 10, 64)
		p := &Position{Mint: mint, Amount: amt, EntryUsd: entryUsd, EntryTs: entryTs, PeakPnlPct: peak, DryRun: dry, SellPendingSince: sellPending}
		mu.Lock()
		positions[mint] = p
		mu.Unlock()
	}
	log.Printf("♻️ posições carregadas: %d", len(positions))
}

func shortSig(sig string) string {
	sig = strings.TrimSpace(sig)
	if len(sig) <= 10 {
		return sig
	}
	return sig[:5] + "..." + sig[len(sig)-5:]
}
