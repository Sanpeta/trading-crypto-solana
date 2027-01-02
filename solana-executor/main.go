package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
	"github.com/joho/godotenv"
	"github.com/redis/go-redis/v9"
)

var ctx = context.Background()

type Signal struct {
	Action string `json:"action"`           // BUY / SELL
	Mint   string `json:"mint"`             // token mint
	Amount string `json:"amount,omitempty"` // token base units, required for a SELL
	Reason string `json:"reason,omitempty"` // why, copied to the fill
	ID     string `json:"id,omitempty"`     // the same for every retry of one decision to sell
	DryRun *bool  `json:"dryRun,omitempty"` // SELL: is the position a paper one? nil = same as the executor
}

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
	Reason      string  `json:"reason,omitempty"`  // from the signal
	Profile     string  `json:"profile,omitempty"` // in use when it happened
	// Unconfirmed: Ultra reported success but the chain could not be checked
	// before CONFIRM_TIMEOUT_SECONDS.
	Unconfirmed bool `json:"unconfirmed,omitempty"`
}

// ErrorEvent is published when a trade does not go through, so dashboards and
// alerts can see it. A failed trade never produces a FillEvent.
type ErrorEvent struct {
	Action    string `json:"action"`
	Mint      string `json:"mint"`
	Stage     string `json:"stage"` // guard | mode | order | price_impact | sign | execute | confirm | stale
	Status    string `json:"status,omitempty"`
	Code      *int   `json:"code,omitempty"`
	Error     string `json:"error"`
	Signature string `json:"signature,omitempty"`
	Ts        int64  `json:"ts"`
}

type publisher interface {
	Publish(ctx context.Context, stream, payload string) error
}

// Bus groups the Redis channels the executor publishes to.
type Bus struct {
	streams  publisher
	fillsCh  string
	errorsCh string
	profile  string
}

func (b *Bus) publish(ch string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return b.streams.Publish(context.Background(), ch, string(data))
}

func (b *Bus) Fill(f FillEvent) {
	f.Profile = b.profile
	if err := b.publish(b.fillsCh, f); err != nil {
		log.Printf("⚠️ fill not published: %v", err)
		return
	}
	log.Printf("📣 fill published to '%s': action=%s mint=%s in=%s out=%s", b.fillsCh, f.Action, f.Mint, f.InAmount, f.OutAmount)
}

func (b *Bus) Error(e ErrorEvent) {
	e.Ts = time.Now().Unix()
	if err := b.publish(b.errorsCh, e); err != nil {
		log.Printf("⚠️ error not published: %v", err)
	}
}

func main() {
	// .env is optional
	if _, err := os.Stat(".env"); err == nil {
		_ = godotenv.Load()
	}

	dryRun := envBool("DRY_RUN", false)
	privateKeyStr := strings.TrimSpace(os.Getenv("SOLANA_PRIVATE_KEY"))
	rpcURL := strings.TrimSpace(os.Getenv("SOLANA_RPC_URL"))
	if !dryRun && (privateKeyStr == "" || rpcURL == "") {
		log.Fatal("❌ Set SOLANA_PRIVATE_KEY and SOLANA_RPC_URL in .env (or use DRY_RUN=true)")
	}
	if dryRun {
		log.Println("🧪 ==============================================================")
		log.Println("🧪 DRY_RUN enabled — no transaction will be signed or sent.")
		log.Println("🧪 Fills are simulated from Jupiter Ultra quotes.")
		log.Println("🧪 ==============================================================")
	}

	// signals
	signalCh := strings.TrimSpace(os.Getenv("TRADE_SIGNAL_CHANNEL"))
	if signalCh == "" {
		signalCh = strings.TrimSpace(os.Getenv("REDIS_CHANNEL"))
	}
	if signalCh == "" {
		signalCh = "trade_signal"
	}

	// fills
	fillsCh := strings.TrimSpace(os.Getenv("TRADE_FILLS_CHANNEL"))
	if fillsCh == "" {
		fillsCh = "trade_fills"
	}

	// trades that did not go through
	errorsCh := strings.TrimSpace(os.Getenv("TRADE_ERRORS_CHANNEL"))
	if errorsCh == "" {
		errorsCh = "trade_errors"
	}

	profile, err := loadProfile(profilesDir(), os.Getenv("PROFILE"))
	if err != nil {
		log.Fatalf("❌ %v", err)
	}
	if profile.Name != "" {
		log.Printf("⚙️ Profile: %s", profile.Name)
	}
	cfg := mustLoadConfig(profile)
	limits, err := loadLimits(cfg.InputMint, profile)
	if err != nil {
		log.Fatalf("❌ %v", err)
	}

	// Redis
	rdb := redis.NewClient(&redis.Options{
		Addr:     strings.TrimSpace(os.Getenv("REDIS_ADDR")),
		Password: strings.TrimSpace(os.Getenv("REDIS_PASSWORD")),
	})
	if _, err := rdb.Ping(ctx).Result(); err != nil {
		log.Fatalf("❌ Redis: %v", err)
	}
	log.Println("✅ Redis connected")

	// Wallet + RPC (not needed in DRY_RUN)
	var wallet *solana.Wallet
	if privateKeyStr != "" && !dryRun {
		w, err := solana.WalletFromPrivateKeyBase58(privateKeyStr)
		if err != nil {
			log.Fatalf("❌ Wallet: %v", err)
		}
		wallet = w
		log.Printf("💰 Wallet: %s", wallet.PublicKey().String())
	}

	// Interface, not *rpc.Client: a nil pointer stored in it would not be nil.
	var chain chainRPC
	if rpcURL != "" {
		chain = rpc.New(rpcURL)
	}

	// Ultra client
	ultra := NewUltraClient(cfg)
	streams := NewStreams(rdb)
	bus := &Bus{streams: streams, fillsCh: fillsCh, errorsCh: errorsCh, profile: profile.Name}

	go heartbeat(rdb, wallet == nil, profile.Name)

	guard := NewGuard(limits, wallet == nil, newRedisGuardStore(rdb, wallet == nil))
	log.Printf("🛡️ Limits: %s", limits.Describe())
	if limits.MaxDailySpend > 0 && cfg.AmountLamports > limits.MaxDailySpend {
		log.Printf("⚠️ AMOUNT_LAMPORTS is above MAX_DAILY_SPEND_SOL: no BUY will go through")
	}

	// Signals older than this are dropped: after a restart we never replay a
	// stale BUY at a price nobody approved.
	maxAge := time.Duration(envInt("MAX_SIGNAL_AGE_SECONDS", 30)) * time.Second

	log.Printf("🔫 Executor ready, waiting for signals on '%s'", signalCh)
	err = streams.Consume(ctx, signalCh, "executor", func(m StreamMsg) {
		if stale(m, maxAge, time.Now()) {
			log.Printf("⏭️ old signal ignored (%s, %v): %s", m.ID, m.Age(time.Now()).Round(time.Second), m.Payload)
			bus.Error(ErrorEvent{Stage: "stale", Error: "signal older than MAX_SIGNAL_AGE_SECONDS: " + m.Payload})
			return
		}
		payload := strings.TrimSpace(m.Payload)
		if payload == "" {
			return
		}
		sig := parseSignal(payload)
		if sig.Mint == "" {
			return
		}
		log.Printf("🚨 SIGNAL action=%s mint=%s amount=%s", sig.Action, sig.Mint, sig.Amount)
		go executeUltraTrade(chain, wallet, cfg, ultra, bus, guard, sig)
	})
	log.Fatalf("❌ signals consumer stopped: %v", err)
}

const (
	// modeKey says that the executor is running, and if it trades real money.
	modeKey = "executor:mode"
	// profileKey says with which profile, empty for none.
	profileKey = "executor:profile"
)

// heartbeat keeps those keys alive while the process is.
func heartbeat(rdb *redis.Client, dryRun bool, profile string) {
	mode := "live"
	if dryRun {
		mode = "dry"
	}
	for {
		_, err := rdb.Pipelined(ctx, func(p redis.Pipeliner) error {
			p.Set(ctx, modeKey, mode, 45*time.Second)
			p.Set(ctx, profileKey, profile, 45*time.Second)
			return nil
		})
		if err != nil {
			log.Printf("⚠️ heartbeat: %v", err)
		}
		time.Sleep(15 * time.Second)
	}
}

// stale reports whether a signal is older than maxAge (0 disables the check).
func stale(m StreamMsg, maxAge time.Duration, now time.Time) bool {
	return maxAge > 0 && m.Age(now) > maxAge
}

func envInt(key string, def int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv(key))); err == nil {
		return v
	}
	return def
}

func parseSignal(payload string) Signal {
	var s Signal
	if err := json.Unmarshal([]byte(payload), &s); err == nil && strings.TrimSpace(s.Mint) != "" {
		s.Action = strings.ToUpper(strings.TrimSpace(s.Action))
		if s.Action == "" {
			s.Action = "BUY"
		}
		s.Mint = strings.TrimSpace(s.Mint)
		s.Amount = strings.TrimSpace(s.Amount)
		return s
	}

	// a bare mint is a BUY
	return Signal{Action: "BUY", Mint: payload}
}

type Config struct {
	// Trade base
	InputMint      string
	AmountLamports uint64
	MaxPriceImpact float64
	// Selling is almost never blocked: refusing to leave a token because its
	// price is collapsing only makes the loss bigger.
	MaxSellPriceImpact float64

	// Ultra API
	JupBase   string
	JupAPIKey string

	// Ultra params
	Receiver        string
	Payer           string
	CloseAuthority  string
	ReferralAccount string
	ReferralFee     *int

	ExcludeRouters string
	ExcludeDexes   string

	// Manual mode (optional)
	SlippageBps         *int
	BroadcastFeeType    string
	PriorityFeeLamports *uint64
	JitoTipLamports     *uint64

	// Close token accounts once they are empty, to get their rent back
	ReclaimRent bool

	// On-chain confirmation after /execute
	ConfirmTimeout time.Duration
	ConfirmPoll    time.Duration
}

func mustLoadConfig(profile Profile) Config {
	get := func(k string) string { return strings.TrimSpace(os.Getenv(k)) }

	inputMint := get("INPUT_MINT")
	if inputMint == "" {
		panic("INPUT_MINT is empty")
	}

	amtStr := profile.Get("AMOUNT_LAMPORTS")
	amt, err := strconv.ParseUint(amtStr, 10, 64)
	if err != nil || amt == 0 {
		panic("invalid AMOUNT_LAMPORTS (a whole number above 0)")
	}

	maxPI := 0.25
	if v := get("MAX_PRICE_IMPACT_PCT"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err == nil && f > 0 {
			maxPI = f
		}
	}

	maxSellPI := 1.0
	if v := get("MAX_SELL_PRICE_IMPACT_PCT"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f <= 0 {
			panic("invalid MAX_SELL_PRICE_IMPACT_PCT (a fraction above 0, like 0.5)")
		}
		maxSellPI = f
	}

	base := get("JUP_BASE")
	if base == "" {
		base = "https://api.jup.ag"
	}
	base = strings.TrimRight(base, "/")
	base = strings.TrimSuffix(base, "/ultra")

	apiKey := get("JUP_API_KEY")
	if apiKey == "" {
		log.Println("⚠️ JUP_API_KEY is empty: requests are limited, and Ultra may ask for one (401/403)")
	}

	cfg := Config{
		InputMint:      inputMint,
		AmountLamports: amt,
		MaxPriceImpact: maxPI,

		MaxSellPriceImpact: maxSellPI,

		JupBase:   base,
		JupAPIKey: apiKey,

		Receiver:        get("ULTRA_RECEIVER"),
		Payer:           get("ULTRA_PAYER"),
		CloseAuthority:  get("ULTRA_CLOSE_AUTHORITY"),
		ReferralAccount: get("ULTRA_REFERRAL_ACCOUNT"),

		ExcludeRouters: get("ULTRA_EXCLUDE_ROUTERS"),
		ExcludeDexes:   get("ULTRA_EXCLUDE_DEXES"),

		ReclaimRent: envBool("RECLAIM_RENT", true),

		ConfirmTimeout: time.Duration(max(envInt("CONFIRM_TIMEOUT_SECONDS", 90), 1)) * time.Second,
		ConfirmPoll:    time.Second,
	}

	if v := get("ULTRA_REFERRAL_FEE"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.ReferralFee = &n
		}
	}

	if v := get("ULTRA_SLIPPAGE_BPS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= 10000 {
			cfg.SlippageBps = &n
		}
	}
	cfg.BroadcastFeeType = get("ULTRA_BROADCAST_FEE_TYPE")

	if v := get("ULTRA_PRIORITY_FEE_LAMPORTS"); v != "" {
		if n, err := strconv.ParseUint(v, 10, 64); err == nil && n > 0 {
			cfg.PriorityFeeLamports = &n
		}
	}
	if v := get("ULTRA_JITO_TIP_LAMPORTS"); v != "" {
		if n, err := strconv.ParseUint(v, 10, 64); err == nil && n >= 1000 {
			cfg.JitoTipLamports = &n
		}
	}

	return cfg
}

type UltraClient struct {
	base   string
	apiKey string
	http   *http.Client
}

func NewUltraClient(cfg Config) *UltraClient {
	return &UltraClient{
		base:   cfg.JupBase,
		apiKey: cfg.JupAPIKey,
		http:   &http.Client{Timeout: 6 * time.Second},
	}
}

func (uc *UltraClient) do(req *http.Request, out any) error {
	if uc.apiKey != "" {
		req.Header.Set("x-api-key", uc.apiKey)
	}
	resp, err := uc.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		buf := new(bytes.Buffer)
		_, _ = buf.ReadFrom(resp.Body)
		return &httpError{resp.StatusCode, buf.String()}
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// httpError is an answer from Ultra that isn't a success.
type httpError struct {
	status int
	body   string
}

func (e *httpError) Error() string { return fmt.Sprintf("Ultra HTTP %d: %s", e.status, e.body) }

// refused reports whether Ultra turned the request down (4xx), as opposed to
// failing halfway through it.
func refused(err error) bool {
	var h *httpError
	return errors.As(err, &h) && h.status >= 400 && h.status < 500
}

// UltraOrderResp is the subset of the Ultra /order response we use.
// NOTE: `priceImpact` is a PERCENTAGE (0.35 = 0.35%); `priceImpactPct` is the
// same value as a FRACTION in a string ("0.0035"). Use ImpactFraction().
type UltraOrderResp struct {
	Mode        string `json:"mode"`
	InputMint   string `json:"inputMint"`
	OutputMint  string `json:"outputMint"`
	InAmount    string `json:"inAmount"`
	OutAmount   string `json:"outAmount"`
	SwapMode    string `json:"swapMode"`
	SlippageBps int    `json:"slippageBps"`

	PriceImpact    float64 `json:"priceImpact"`
	PriceImpactPct string  `json:"priceImpactPct"`

	SignatureFeeLamports      uint64 `json:"signatureFeeLamports"`
	PrioritizationFeeLamports uint64 `json:"prioritizationFeeLamports"`
	RentFeeLamports           uint64 `json:"rentFeeLamports"`

	Transaction string `json:"transaction"`
	Gasless     bool   `json:"gasless"`
	RequestID   string `json:"requestId"`

	SwapType string `json:"swapType"`
	Router   string `json:"router"`

	InUsdValue   float64 `json:"inUsdValue"`
	OutUsdValue  float64 `json:"outUsdValue"`
	SwapUsdValue float64 `json:"swapUsdValue"`
	TotalTime    int     `json:"totalTime"`

	Error string `json:"error"`
}

// GetOrder requests an Ultra order. With an empty taker Ultra returns a quote
// only (no transaction), which is what DRY_RUN uses.
func (uc *UltraClient) GetOrder(ctx context.Context, cfg Config, taker, inputMint, outputMint, amount string) (UltraOrderResp, error) {
	u, _ := url.Parse(uc.base + "/ultra/v1/order")
	q := u.Query()
	q.Set("inputMint", inputMint)
	q.Set("outputMint", outputMint)
	q.Set("amount", amount)
	if taker != "" {
		q.Set("taker", taker)
	}

	if cfg.Receiver != "" {
		q.Set("receiver", cfg.Receiver)
	}
	if cfg.Payer != "" {
		q.Set("payer", cfg.Payer)
	}
	if cfg.CloseAuthority != "" {
		q.Set("closeAuthority", cfg.CloseAuthority)
	}
	if cfg.ReferralAccount != "" {
		q.Set("referralAccount", cfg.ReferralAccount)
	}
	if cfg.ReferralFee != nil {
		q.Set("referralFee", strconv.Itoa(*cfg.ReferralFee))
	}
	if cfg.ExcludeRouters != "" {
		q.Set("excludeRouters", cfg.ExcludeRouters)
	}
	if cfg.ExcludeDexes != "" {
		q.Set("excludeDexes", cfg.ExcludeDexes)
	}

	if cfg.SlippageBps != nil {
		q.Set("slippageBps", strconv.Itoa(*cfg.SlippageBps))
	}
	if cfg.BroadcastFeeType != "" {
		q.Set("broadcastFeeType", cfg.BroadcastFeeType)
	}
	if cfg.PriorityFeeLamports != nil {
		q.Set("priorityFeeLamports", strconv.FormatUint(*cfg.PriorityFeeLamports, 10))
	}
	if cfg.JitoTipLamports != nil {
		q.Set("jitoTipLamports", strconv.FormatUint(*cfg.JitoTipLamports, 10))
	}

	u.RawQuery = q.Encode()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)

	var out UltraOrderResp
	if err := uc.do(req, &out); err != nil {
		return UltraOrderResp{}, err
	}
	if out.Error != "" {
		return UltraOrderResp{}, fmt.Errorf("order error: %s", out.Error)
	}
	if taker == "" {
		return out, nil // quote only
	}
	if out.Transaction == "" {
		return UltraOrderResp{}, errors.New("the order has no transaction")
	}
	if out.RequestID == "" {
		return UltraOrderResp{}, errors.New("the order has no requestId")
	}
	return out, nil
}

type UltraExecuteReq struct {
	SignedTransaction string `json:"signedTransaction"`
	RequestID         string `json:"requestId"`
}

type UltraSwapEvent struct {
	InputMint    string `json:"inputMint"`
	InputAmount  string `json:"inputAmount"`
	OutputMint   string `json:"outputMint"`
	OutputAmount string `json:"outputAmount"`
}

type UltraExecuteResp struct {
	Status             string           `json:"status"`
	Signature          string           `json:"signature"`
	Slot               string           `json:"slot"`
	Code               *int             `json:"code,omitempty"`
	Error              string           `json:"error,omitempty"`
	InputAmountResult  string           `json:"inputAmountResult"`
	OutputAmountResult string           `json:"outputAmountResult"`
	SwapEvents         []UltraSwapEvent `json:"swapEvents"`
}

func (uc *UltraClient) Execute(ctx context.Context, signedTxB64, requestID string) (UltraExecuteResp, error) {
	body := UltraExecuteReq{
		SignedTransaction: signedTxB64,
		RequestID:         requestID,
	}
	b, _ := json.Marshal(body)

	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, uc.base+"/ultra/v1/execute", bytes.NewBuffer(b))
	req.Header.Set("Content-Type", "application/json")

	var out UltraExecuteResp
	if err := uc.do(req, &out); err != nil {
		return UltraExecuteResp{}, err
	}
	if strings.TrimSpace(out.Signature) == "" {
		if out.Error != "" {
			return UltraExecuteResp{}, fmt.Errorf("no signature from /execute: %s", out.Error)
		}
		return UltraExecuteResp{}, errors.New("no signature from /execute")
	}
	return out, nil
}

var inFlight sync.Map // key -> struct{}

func executeUltraTrade(chain chainRPC, wallet *solana.Wallet, cfg Config, ultra *UltraClient, bus *Bus, guard *Guard, sig Signal) {
	key := strings.ToUpper(sig.Action) + ":" + sig.Mint
	if _, loaded := inFlight.LoadOrStore(key, struct{}{}); loaded {
		log.Printf("⏭️ %s ignored, one is already running", key)
		return
	}
	defer inFlight.Delete(key)

	action := strings.ToUpper(strings.TrimSpace(sig.Action))
	if action == "" {
		action = "BUY"
	}

	start := time.Now()

	var inputMint, outputMint, amount string
	tokenMint := strings.TrimSpace(sig.Mint)

	switch action {
	case "BUY":
		inputMint = cfg.InputMint
		outputMint = tokenMint
		amount = strconv.FormatUint(cfg.AmountLamports, 10)

	case "SELL":
		// SELL: input = token, output = SOL (cfg.InputMint)
		if strings.TrimSpace(sig.Amount) == "" {
			log.Printf("🛑 SELL without an amount in base units")
			return
		}
		inputMint = tokenMint
		outputMint = cfg.InputMint
		amount = strings.TrimSpace(sig.Amount)

	default:
		log.Printf("🛑 invalid action: %s", action)
		return
	}

	// 0) LIMITS: a BUY reserves its slot and its money before anything else.
	// `outcome` follows how far the trade got.
	outcome, maxImpact := NothingBought, cfg.MaxSellPriceImpact
	// Positions outlive a change between paper and live. A paper one must never
	// be sold for real, nor a real one only on paper.
	paper := wallet == nil
	if action == "SELL" && sig.DryRun != nil && *sig.DryRun != paper {
		if paper {
			log.Printf("🛑 %s is a real position and the executor is in DRY_RUN: not sold", tokenMint)
			bus.Error(ErrorEvent{Action: action, Mint: tokenMint, Stage: "mode", Error: "a real position can't be sold while the executor runs in DRY_RUN"})
			return
		}
		log.Printf("🧪 %s is a paper position: simulating its sale", tokenMint)
		paper = true
	}
	if action == "SELL" && guard.AlreadySold(context.Background(), sig.ID) {
		log.Printf("⏭️ SELL %s already done, this is a late retry", tokenMint)
		return
	}
	bought := "" // token amount of a BUY
	if action == "BUY" {
		maxImpact = cfg.MaxPriceImpact
		id, rejected := guard.Reserve(context.Background(), tokenMint, cfg.AmountLamports)
		if rejected != nil {
			log.Printf("🛡️ BUY blocked (%s): %s | %s", rejected.Rule, rejected.Detail, tokenMint)
			bus.Error(ErrorEvent{Action: action, Mint: tokenMint, Stage: "guard", Status: rejected.Rule, Error: rejected.Detail})
			return
		}
		defer func() { guard.Settle(context.Background(), id, outcome, parseTokens(bought)) }()
	}

	// 1) ORDER
	ctxOrder, cancelO := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancelO()

	log.Printf("🧾 Ultra /order (%s) input=%s output=%s amount=%s ...", action, inputMint, outputMint, amount)
	taker := ""
	if !paper {
		taker = wallet.PublicKey().String()
	}
	order, err := ultra.GetOrder(ctxOrder, cfg, taker, inputMint, outputMint, amount)
	if err != nil {
		log.Printf("❌ /order failed: %v", err)
		bus.Error(ErrorEvent{Action: action, Mint: tokenMint, Stage: "order", Error: err.Error()})
		return
	}

	pi := order.ImpactFraction()
	if pi > maxImpact {
		log.Printf("🛑 aborted: price impact %.2f%% > max %.2f%%", pi*100, maxImpact*100)
		bus.Error(ErrorEvent{Action: action, Mint: tokenMint, Stage: "price_impact",
			Error: fmt.Sprintf("price impact %.2f%% > max %.2f%%", pi*100, maxImpact*100)})
		return
	}

	// DRY_RUN stops here and takes the quote as the fill
	if paper {
		fill := buildDryRunFill(order, action, tokenMint, time.Now())
		log.Printf("🧪 [DRY] %s simulated in %v | in=%s out=%s usdIn=%.4f usdOut=%.4f",
			action, time.Since(start), fill.InAmount, fill.OutAmount, fill.InUsdValue, fill.OutUsdValue)
		outcome, bought, fill.Reason = Bought, fill.OutAmount, sig.Reason
		if wallet == nil {
			recordSale(guard, fill, sig.ID)
		} else {
			guard.MarkSold(context.Background(), sig.ID) // the live limits know nothing about it
		}
		bus.Fill(fill)
		return
	}

	// 2) SIGN
	signedB64, ownSig, err := signOrderTx(wallet, order.Transaction)
	if err != nil {
		log.Printf("❌ signing: %v", err)
		bus.Error(ErrorEvent{Action: action, Mint: tokenMint, Stage: "sign", Error: err.Error()})
		return
	}

	// 3) EXECUTE
	ctxExec, cancelE := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancelE()

	log.Println("🚀 Ultra /execute...")
	outcome = MaybeBought // from here on, an error doesn't mean nothing was sent
	execOut, err := ultra.Execute(ctxExec, signedB64, order.RequestID)
	if err != nil {
		// No answer is not a no: the transaction may have been sent. Its
		// signature is known since we signed it, so ask the chain.
		log.Printf("❌ /execute failed: %v", err)
		result, detail := TxUnknown, "not checked on-chain"
		if !refused(err) && chain != nil && !ownSig.IsZero() {
			log.Printf("🔎 checking if it went through anyway | https://solscan.io/tx/%s", ownSig)
			result, detail = waitForTx(context.Background(), chain, ownSig, 0, cfg.ConfirmTimeout, cfg.ConfirmPoll)
		}
		if result != TxConfirmed {
			if result != TxUnknown {
				outcome = NothingBought
			}
			event := ErrorEvent{Action: action, Mint: tokenMint, Stage: "execute", Status: result.String(), Error: fmt.Sprintf("%v (%s)", err, detail)}
			if !ownSig.IsZero() {
				event.Signature = ownSig.String()
			}
			if refused(err) {
				event.Status = "refused"
			}
			bus.Error(event)
			return
		}
		log.Println("✅ it did go through")
		execOut = UltraExecuteResp{Status: "Success", Signature: ownSig.String(), InputAmountResult: order.InAmount, OutputAmountResult: order.OutAmount}
	}

	// Ultra returns a signature even when the swap fails: only "Success" can
	// become a fill.
	if !execOut.Succeeded() {
		outcome = NothingBought
		log.Printf("❌ swap failed on-chain | status=%s code=%v error=%s | https://solscan.io/tx/%s",
			execOut.Status, derefInt(execOut.Code), execOut.Error, execOut.Signature)
		bus.Error(ErrorEvent{
			Action: action, Mint: tokenMint, Stage: "execute",
			Status: execOut.Status, Code: execOut.Code, Error: execOut.Error, Signature: execOut.Signature,
		})
		return
	}

	log.Printf("📨 accepted by Ultra in %v | https://solscan.io/tx/%s", time.Since(start), execOut.Signature)

	// 4) CONFIRM: only what the chain confirms becomes a fill. Meanwhile
	// inFlight holds back a repeated SELL of the same mint.
	fill, failure := settleFill(context.Background(), chain, wallet.PublicKey(), cfg, FillEvent{
		Action:      action,
		Mint:        tokenMint,
		InAmount:    strings.TrimSpace(execOut.InputAmountResult),
		OutAmount:   strings.TrimSpace(execOut.OutputAmountResult),
		InUsdValue:  order.InUsdValue,
		OutUsdValue: order.OutUsdValue,
		Signature:   execOut.Signature,
		Reason:      sig.Reason,
	}, execOut.Slot)

	if failure != nil {
		log.Printf("❌ on-chain confirmation: %s | %s | https://solscan.io/tx/%s", failure.Status, failure.Error, failure.Signature)
		bus.Error(*failure)
	}
	if fill == nil {
		outcome = NothingBought
		return
	}
	outcome, bought = Bought, fill.OutAmount
	recordSale(guard, *fill, sig.ID)
	if !fill.Unconfirmed {
		log.Printf("✅ CONFIRMED on-chain in %v", time.Since(start))
	}
	fill.Ts = time.Now().Unix()
	bus.Fill(*fill)
	if action == "SELL" && !fill.Unconfirmed {
		go afterSale(chain, wallet, tokenMint, cfg)
	}
}

// recordSale updates the limits' ledger when the fill is a SELL, and remembers
// that this decision was carried out. It must run before the fill is
// published: after that, position-manager decides again from what is left.
func recordSale(guard *Guard, fill FillEvent, id string) {
	if fill.Action != "SELL" {
		return
	}
	proceeds, err := strconv.ParseUint(fill.OutAmount, 10, 64)
	if err != nil {
		log.Printf("⚠️ limits: invalid amount received for %s: %q (counted as zero)", fill.Mint, fill.OutAmount)
	}
	guard.Sold(context.Background(), fill.Mint, parseTokens(fill.InAmount), proceeds)
	guard.MarkSold(context.Background(), id)
}

// parseTokens reads a token amount, 0 when it is unknown.
func parseTokens(s string) uint64 {
	n, _ := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
	return n
}

// signOrderTx decodes the base64 transaction returned by Ultra /order, signs it
// with the wallet and returns it base64-encoded for /execute, plus its
// signature on the chain. That one is the fee payer's: it stays empty when
// Jupiter pays the fee (gasless), because they sign last.
func signOrderTx(wallet *solana.Wallet, txB64 string) (string, solana.Signature, error) {
	txBytes, err := base64.StdEncoding.DecodeString(txB64)
	if err != nil {
		return "", solana.Signature{}, fmt.Errorf("base64 decode tx: %w", err)
	}
	tx, err := solana.TransactionFromBytes(txBytes)
	if err != nil {
		return "", solana.Signature{}, fmt.Errorf("parse tx: %w", err)
	}
	// Partial, because we may not be the only signer: Jupiter signs when it pays
	// the fee, and market makers when they take part.
	signed := false
	if _, err := tx.PartialSign(func(key solana.PublicKey) *solana.PrivateKey {
		if !wallet.PublicKey().Equals(key) {
			return nil
		}
		signed = true
		return &wallet.PrivateKey
	}); err != nil {
		return "", solana.Signature{}, err
	}
	if !signed {
		return "", solana.Signature{}, fmt.Errorf("the order is not for wallet %s", wallet.PublicKey())
	}
	var sig solana.Signature
	if len(tx.Signatures) > 0 {
		sig = tx.Signatures[0]
	}
	b64, err := tx.ToBase64()
	return b64, sig, err
}

// Succeeded reports whether Ultra confirmed the swap.
func (r UltraExecuteResp) Succeeded() bool {
	return strings.EqualFold(strings.TrimSpace(r.Status), "Success")
}

func derefInt(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

// buildDryRunFill turns an Ultra quote into a simulated fill.
func buildDryRunFill(order UltraOrderResp, action, mint string, now time.Time) FillEvent {
	short := mint
	if len(short) > 6 {
		short = short[:6]
	}
	return FillEvent{
		Action:      action,
		Mint:        mint,
		InAmount:    strings.TrimSpace(order.InAmount),
		OutAmount:   strings.TrimSpace(order.OutAmount),
		InUsdValue:  order.InUsdValue,
		OutUsdValue: order.OutUsdValue,
		Signature:   fmt.Sprintf("DRYRUN-%d-%s", now.Unix(), short),
		Ts:          now.Unix(),
		DryRun:      true,
	}
}

func envBool(key string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}

// ImpactFraction returns the absolute price impact as a fraction (0.0035 = 0.35%).
// It prefers `priceImpactPct` (a fraction) and falls back to `priceImpact`,
// which Ultra expresses in percent.
func (o UltraOrderResp) ImpactFraction() float64 {
	if v, err := strconv.ParseFloat(strings.TrimSpace(o.PriceImpactPct), 64); err == nil {
		return math.Abs(v)
	}
	return math.Abs(o.PriceImpact) / 100
}
