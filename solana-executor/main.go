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
	Amount string `json:"amount,omitempty"` // obrigatório em SELL (token base units)
}

type FillEvent struct {
	Action      string  `json:"action"` // BUY / SELL
	Mint        string  `json:"mint"`   // token mint (posição)
	InAmount    string  `json:"inAmount"`
	OutAmount   string  `json:"outAmount"`
	InUsdValue  float64 `json:"inUsdValue"`
	OutUsdValue float64 `json:"outUsdValue"`
	Signature   string  `json:"signature"`
	Ts          int64   `json:"ts"`
	DryRun      bool    `json:"dryRun,omitempty"`
	// Unconfirmed: Ultra reported success but the chain could not be checked
	// before CONFIRM_TIMEOUT_SECONDS.
	Unconfirmed bool `json:"unconfirmed,omitempty"`
}

// ErrorEvent is published when a trade does not go through, so dashboards and
// alerts can see it. A failed trade never produces a FillEvent.
type ErrorEvent struct {
	Action    string `json:"action"`
	Mint      string `json:"mint"`
	Stage     string `json:"stage"` // guard | order | price_impact | sign | execute | confirm | stale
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
}

func (b *Bus) publish(ch string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return b.streams.Publish(context.Background(), ch, string(data))
}

func (b *Bus) Fill(f FillEvent) {
	if err := b.publish(b.fillsCh, f); err != nil {
		log.Printf("⚠️ falha ao publicar fill: %v", err)
		return
	}
	log.Printf("📣 fill publicado em '%s': action=%s mint=%s in=%s out=%s", b.fillsCh, f.Action, f.Mint, f.InAmount, f.OutAmount)
}

func (b *Bus) Error(e ErrorEvent) {
	e.Ts = time.Now().Unix()
	if err := b.publish(b.errorsCh, e); err != nil {
		log.Printf("⚠️ falha ao publicar erro: %v", err)
	}
}

func main() {
	// carrega .env só se existir (evita warning no docker)
	if _, err := os.Stat(".env"); err == nil {
		_ = godotenv.Load()
	}

	dryRun := envBool("DRY_RUN", false)
	privateKeyStr := strings.TrimSpace(os.Getenv("SOLANA_PRIVATE_KEY"))
	rpcURL := strings.TrimSpace(os.Getenv("SOLANA_RPC_URL"))
	if !dryRun && (privateKeyStr == "" || rpcURL == "") {
		log.Fatal("❌ Configure SOLANA_PRIVATE_KEY e SOLANA_RPC_URL no .env (ou use DRY_RUN=true)")
	}
	if dryRun {
		log.Println("🧪 ==============================================================")
		log.Println("🧪 DRY_RUN enabled — no transaction will be signed or sent.")
		log.Println("🧪 Fills are simulated from Jupiter Ultra quotes.")
		log.Println("🧪 ==============================================================")
	}

	// canal de sinais
	signalCh := strings.TrimSpace(os.Getenv("TRADE_SIGNAL_CHANNEL"))
	if signalCh == "" {
		signalCh = strings.TrimSpace(os.Getenv("REDIS_CHANNEL"))
	}
	if signalCh == "" {
		signalCh = "trade_signal"
	}

	// canal de fills
	fillsCh := strings.TrimSpace(os.Getenv("TRADE_FILLS_CHANNEL"))
	if fillsCh == "" {
		fillsCh = "trade_fills"
	}

	// canal de erros (trades que não foram executados)
	errorsCh := strings.TrimSpace(os.Getenv("TRADE_ERRORS_CHANNEL"))
	if errorsCh == "" {
		errorsCh = "trade_errors"
	}

	cfg := mustLoadConfig()
	limits, err := loadLimits(cfg.InputMint)
	if err != nil {
		log.Fatalf("❌ %v", err)
	}

	// Redis
	rdb := redis.NewClient(&redis.Options{
		Addr:     strings.TrimSpace(os.Getenv("REDIS_ADDR")),
		Password: strings.TrimSpace(os.Getenv("REDIS_PASSWORD")),
	})
	if _, err := rdb.Ping(ctx).Result(); err != nil {
		log.Fatalf("❌ Erro Redis: %v", err)
	}
	log.Println("✅ Redis conectado e pronto.")

	// Wallet + RPC (opcionais em DRY_RUN)
	var wallet *solana.Wallet
	if privateKeyStr != "" && !dryRun {
		w, err := solana.WalletFromPrivateKeyBase58(privateKeyStr)
		if err != nil {
			log.Fatalf("❌ Erro Wallet: %v", err)
		}
		wallet = w
		log.Printf("💰 Carteira ativa: %s", wallet.PublicKey().String())
	}

	// Interface, not *rpc.Client: a nil pointer stored in it would not be nil.
	var chain chainRPC
	if rpcURL != "" {
		chain = rpc.New(rpcURL)
	}

	// Ultra client
	ultra := NewUltraClient(cfg)
	streams := NewStreams(rdb)
	bus := &Bus{streams: streams, fillsCh: fillsCh, errorsCh: errorsCh}

	guard := NewGuard(limits, wallet == nil, newRedisGuardStore(rdb, wallet == nil))
	log.Printf("🛡️ Limites: %s", limits.Describe())
	if limits.MaxDailySpend > 0 && cfg.AmountLamports > limits.MaxDailySpend {
		log.Printf("⚠️ AMOUNT_LAMPORTS é maior que MAX_DAILY_SPEND_SOL: nenhuma compra vai passar")
	}

	// Signals older than this are dropped: after a restart we never replay a
	// stale BUY at a price nobody approved.
	maxAge := time.Duration(envInt("MAX_SIGNAL_AGE_SECONDS", 30)) * time.Second

	log.Printf("🔫 Executor armado! Aguardando sinal em '%s'...", signalCh)
	err = streams.Consume(ctx, signalCh, "executor", func(m StreamMsg) {
		if stale(m, maxAge, time.Now()) {
			log.Printf("⏭️ sinal antigo ignorado (%s, %v): %s", m.ID, m.Age(time.Now()).Round(time.Second), m.Payload)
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
		log.Printf("\n🚨 SINAL: action=%s mint=%s amount=%s", sig.Action, sig.Mint, sig.Amount)
		go executeUltraTrade(chain, wallet, cfg, ultra, bus, guard, sig)
	})
	log.Fatalf("❌ consumer parou: %v", err)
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
	// tenta JSON (novo)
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

	// fallback antigo: payload é só o mint (BUY)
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

	// Manual mode (opcional)
	SlippageBps         *int
	BroadcastFeeType    string
	PriorityFeeLamports *uint64
	JitoTipLamports     *uint64

	// On-chain confirmation after /execute
	ConfirmTimeout time.Duration
	ConfirmPoll    time.Duration
}

func mustLoadConfig() Config {
	get := func(k string) string { return strings.TrimSpace(os.Getenv(k)) }

	inputMint := get("INPUT_MINT")
	if inputMint == "" {
		panic("INPUT_MINT vazio")
	}

	amtStr := get("AMOUNT_LAMPORTS")
	amt, err := strconv.ParseUint(amtStr, 10, 64)
	if err != nil || amt == 0 {
		panic("AMOUNT_LAMPORTS inválido (inteiro > 0)")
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
			panic("MAX_SELL_PRICE_IMPACT_PCT inválido (fração > 0, ex.: 0.5)")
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
		log.Println("⚠️ JUP_API_KEY vazio — Ultra pode exigir x-api-key (se der 401/403, preencha).")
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
		return fmt.Errorf("Ultra HTTP %d: %s", resp.StatusCode, buf.String())
	}
	return json.NewDecoder(resp.Body).Decode(out)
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
		return UltraOrderResp{}, errors.New("order retornou transaction vazio")
	}
	if out.RequestID == "" {
		return UltraOrderResp{}, errors.New("order retornou requestId vazio")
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

// execute response tem inputAmountResult/outputAmountResult/swapEvents :contentReference[oaicite:4]{index=4}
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
			return UltraExecuteResp{}, fmt.Errorf("execute sem signature: %s", out.Error)
		}
		return UltraExecuteResp{}, errors.New("execute retornou signature vazia")
	}
	return out, nil
}

var inFlight sync.Map // key -> struct{}

func executeUltraTrade(chain chainRPC, wallet *solana.Wallet, cfg Config, ultra *UltraClient, bus *Bus, guard *Guard, sig Signal) {
	key := strings.ToUpper(sig.Action) + ":" + sig.Mint
	if _, loaded := inFlight.LoadOrStore(key, struct{}{}); loaded {
		log.Printf("⏭️ Ignorando %s (já em execução)", key)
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
			log.Printf("🛑 SELL sem amount (base units). Envie JSON com amount.")
			return
		}
		inputMint = tokenMint
		outputMint = cfg.InputMint
		amount = strings.TrimSpace(sig.Amount)

	default:
		log.Printf("🛑 action inválida: %s", action)
		return
	}

	// 0) LIMITS: a BUY reserves its slot and its money before anything else.
	// `outcome` follows how far the trade got.
	outcome, maxImpact := NothingBought, cfg.MaxSellPriceImpact
	if action == "BUY" {
		maxImpact = cfg.MaxPriceImpact
		id, rejected := guard.Reserve(context.Background(), tokenMint, cfg.AmountLamports)
		if rejected != nil {
			log.Printf("🛡️ BUY bloqueado (%s): %s | %s", rejected.Rule, rejected.Detail, tokenMint)
			bus.Error(ErrorEvent{Action: action, Mint: tokenMint, Stage: "guard", Status: rejected.Rule, Error: rejected.Detail})
			return
		}
		defer func() { guard.Settle(context.Background(), id, outcome) }()
	}

	// 1) ORDER
	ctxOrder, cancelO := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancelO()

	log.Printf("🧾 Ultra /order (%s) input=%s output=%s amount=%s ...", action, inputMint, outputMint, amount)
	taker := ""
	if wallet != nil {
		taker = wallet.PublicKey().String()
	}
	order, err := ultra.GetOrder(ctxOrder, cfg, taker, inputMint, outputMint, amount)
	if err != nil {
		log.Printf("❌ Order falhou: %v", err)
		bus.Error(ErrorEvent{Action: action, Mint: tokenMint, Stage: "order", Error: err.Error()})
		return
	}

	pi := order.ImpactFraction()
	if pi > maxImpact {
		log.Printf("🛑 Abortando: priceImpact=%.2f%% > max=%.2f%%", pi*100, maxImpact*100)
		bus.Error(ErrorEvent{Action: action, Mint: tokenMint, Stage: "price_impact",
			Error: fmt.Sprintf("price impact %.2f%% > max %.2f%%", pi*100, maxImpact*100)})
		return
	}

	// DRY_RUN: para aqui e simula o fill a partir da cotação
	if wallet == nil {
		fill := buildDryRunFill(order, action, tokenMint, time.Now())
		log.Printf("🧪 [DRY] %s simulado em %v | in=%s out=%s usdIn=%.4f usdOut=%.4f",
			action, time.Since(start), fill.InAmount, fill.OutAmount, fill.InUsdValue, fill.OutUsdValue)
		outcome = Bought
		recordSale(guard, fill)
		bus.Fill(fill)
		return
	}

	// 2) SIGN
	signedB64, err := signOrderTx(wallet, order.Transaction)
	if err != nil {
		log.Printf("❌ Assinatura: %v", err)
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
		log.Printf("❌ Execute falhou: %v", err)
		bus.Error(ErrorEvent{Action: action, Mint: tokenMint, Stage: "execute", Error: err.Error()})
		return
	}

	// Ultra devolve signature mesmo quando o swap falha: só "Success" vira fill.
	if !execOut.Succeeded() {
		outcome = NothingBought
		log.Printf("❌ Swap falhou on-chain | status=%s code=%v error=%s | https://solscan.io/tx/%s",
			execOut.Status, derefInt(execOut.Code), execOut.Error, execOut.Signature)
		bus.Error(ErrorEvent{
			Action: action, Mint: tokenMint, Stage: "execute",
			Status: execOut.Status, Code: execOut.Code, Error: execOut.Error, Signature: execOut.Signature,
		})
		return
	}

	log.Printf("📨 Ultra aceitou em %v | https://solscan.io/tx/%s", time.Since(start), execOut.Signature)

	// 4) CONFIRM: só vira fill o que a blockchain confirma. Enquanto isso o
	// inFlight segura um SELL repetido para o mesmo mint.
	// Mint da posição = tokenMint (tanto BUY quanto SELL)
	fill, failure := settleFill(context.Background(), chain, wallet.PublicKey(), cfg, FillEvent{
		Action:      action,
		Mint:        tokenMint,
		InAmount:    strings.TrimSpace(execOut.InputAmountResult),
		OutAmount:   strings.TrimSpace(execOut.OutputAmountResult),
		InUsdValue:  order.InUsdValue,
		OutUsdValue: order.OutUsdValue,
		Signature:   execOut.Signature,
	}, execOut.Slot)

	if failure != nil {
		log.Printf("❌ confirmação on-chain: %s | %s | https://solscan.io/tx/%s", failure.Status, failure.Error, failure.Signature)
		bus.Error(*failure)
	}
	if fill == nil {
		outcome = NothingBought
		return
	}
	outcome = Bought
	recordSale(guard, *fill)
	if !fill.Unconfirmed {
		log.Printf("✅ CONFIRMADO on-chain em %v", time.Since(start))
	}
	fill.Ts = time.Now().Unix()
	bus.Fill(*fill)
}

// recordSale updates the limits' ledger when the fill is a SELL.
func recordSale(guard *Guard, fill FillEvent) {
	if fill.Action != "SELL" {
		return
	}
	proceeds, err := strconv.ParseUint(fill.OutAmount, 10, 64)
	if err != nil {
		log.Printf("⚠️ limites: valor recebido inválido na venda de %s: %q (conta como zero)", fill.Mint, fill.OutAmount)
	}
	guard.Sold(context.Background(), fill.Mint, proceeds)
}

// signOrderTx decodes the base64 transaction returned by Ultra /order, signs it
// with the wallet and returns it base64-encoded for /execute.
func signOrderTx(wallet *solana.Wallet, txB64 string) (string, error) {
	txBytes, err := base64.StdEncoding.DecodeString(txB64)
	if err != nil {
		return "", fmt.Errorf("base64 decode tx: %w", err)
	}
	tx, err := solana.TransactionFromBytes(txBytes)
	if err != nil {
		return "", fmt.Errorf("parse tx: %w", err)
	}
	if _, err := tx.Sign(func(key solana.PublicKey) *solana.PrivateKey {
		if wallet.PublicKey().Equals(key) {
			return &wallet.PrivateKey
		}
		return nil
	}); err != nil {
		return "", err
	}
	return tx.ToBase64()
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
