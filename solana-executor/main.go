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
}

func main() {
	// carrega .env só se existir (evita warning no docker)
	if _, err := os.Stat(".env"); err == nil {
		_ = godotenv.Load()
	}

	privateKeyStr := strings.TrimSpace(os.Getenv("SOLANA_PRIVATE_KEY"))
	rpcURL := strings.TrimSpace(os.Getenv("SOLANA_RPC_URL"))
	if privateKeyStr == "" || rpcURL == "" {
		log.Fatal("❌ Configure SOLANA_PRIVATE_KEY e SOLANA_RPC_URL no .env")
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

	cfg := mustLoadConfig()

	// Redis
	rdb := redis.NewClient(&redis.Options{
		Addr:     strings.TrimSpace(os.Getenv("REDIS_ADDR")),
		Password: strings.TrimSpace(os.Getenv("REDIS_PASSWORD")),
	})
	if _, err := rdb.Ping(ctx).Result(); err != nil {
		log.Fatalf("❌ Erro Redis: %v", err)
	}
	log.Println("✅ Redis conectado e pronto.")

	// Wallet + RPC
	wallet, err := solana.WalletFromPrivateKeyBase58(privateKeyStr)
	if err != nil {
		log.Fatalf("❌ Erro Wallet: %v", err)
	}
	log.Printf("💰 Carteira ativa: %s", wallet.PublicKey().String())

	rpcClient := rpc.New(rpcURL)

	// Ultra client
	ultra := NewUltraClient(cfg)

	// Subscribe
	pubsub := rdb.Subscribe(ctx, signalCh)
	defer pubsub.Close()

	ch := pubsub.Channel()
	log.Printf("🔫 Executor armado! Aguardando sinal em '%s'...", signalCh)

	for msg := range ch {
		payload := strings.TrimSpace(msg.Payload)
		if payload == "" {
			continue
		}

		sig := parseSignal(payload)
		if sig.Mint == "" {
			continue
		}

		log.Printf("\n🚨 SINAL: action=%s mint=%s amount=%s", sig.Action, sig.Mint, sig.Amount)
		go executeUltraTrade(rpcClient, wallet, cfg, ultra, rdb, fillsCh, sig)
	}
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
		JupBase:        base,
		JupAPIKey:      apiKey,

		Receiver:        get("ULTRA_RECEIVER"),
		Payer:           get("ULTRA_PAYER"),
		CloseAuthority:  get("ULTRA_CLOSE_AUTHORITY"),
		ReferralAccount: get("ULTRA_REFERRAL_ACCOUNT"),

		ExcludeRouters: get("ULTRA_EXCLUDE_ROUTERS"),
		ExcludeDexes:   get("ULTRA_EXCLUDE_DEXES"),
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

// order response tem inUsdValue/outUsdValue/priceImpact etc :contentReference[oaicite:3]{index=3}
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

func (uc *UltraClient) GetOrder(ctx context.Context, cfg Config, taker, inputMint, outputMint, amount string) (UltraOrderResp, error) {
	u, _ := url.Parse(uc.base + "/ultra/v1/order")
	q := u.Query()
	q.Set("inputMint", inputMint)
	q.Set("outputMint", outputMint)
	q.Set("amount", amount)
	q.Set("taker", taker)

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

func executeUltraTrade(rpcClient *rpc.Client, wallet *solana.Wallet, cfg Config, ultra *UltraClient, rdb *redis.Client, fillsCh string, sig Signal) {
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

	// 1) ORDER
	ctxOrder, cancelO := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancelO()

	log.Printf("🧾 Ultra /order (%s) input=%s output=%s amount=%s ...", action, inputMint, outputMint, amount)
	order, err := ultra.GetOrder(ctxOrder, cfg, wallet.PublicKey().String(), inputMint, outputMint, amount)
	if err != nil {
		log.Printf("❌ Order falhou: %v", err)
		return
	}

	rawPI := order.PriceImpact
	pi := rawPI
	if pi < 0 {
		pi = math.Abs(pi)
		log.Printf("⚠️ priceImpact veio negativo (raw=%.6f). Usando abs=%.6f.", rawPI, pi)
	}

	if pi > cfg.MaxPriceImpact {
		log.Printf("🛑 Abortando: priceImpact=%.6f > max=%.6f", pi, cfg.MaxPriceImpact)
		return
	}

	// 2) SIGN
	txBytes, err := base64.StdEncoding.DecodeString(order.Transaction)
	if err != nil {
		log.Printf("❌ Base64 decode tx: %v", err)
		return
	}

	tx, err := solana.TransactionFromBytes(txBytes)
	if err != nil {
		log.Printf("❌ Parse tx: %v", err)
		return
	}

	_, err = tx.Sign(func(key solana.PublicKey) *solana.PrivateKey {
		if wallet.PublicKey().Equals(key) {
			return &wallet.PrivateKey
		}
		return nil
	})
	if err != nil {
		log.Printf("❌ Assinatura: %v", err)
		return
	}

	signedB64, err := tx.ToBase64()
	if err != nil {
		log.Printf("❌ tx.ToBase64(): %v", err)
		return
	}

	// 3) EXECUTE
	ctxExec, cancelE := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancelE()

	log.Println("🚀 Ultra /execute...")
	execOut, err := ultra.Execute(ctxExec, signedB64, order.RequestID)
	if err != nil {
		log.Printf("❌ Execute falhou: %v", err)
		return
	}

	log.Printf("✅ EXECUTADO em %v | status=%s", time.Since(start), execOut.Status)
	log.Printf("🔗 Solscan: https://solscan.io/tx/%s", execOut.Signature)

	// 4) Publica fill no Redis (para o position-manager)
	// Mint da posição = tokenMint (tanto BUY quanto SELL)
	fill := FillEvent{
		Action:      action,
		Mint:        tokenMint,
		InAmount:    strings.TrimSpace(execOut.InputAmountResult),
		OutAmount:   strings.TrimSpace(execOut.OutputAmountResult),
		InUsdValue:  order.InUsdValue,
		OutUsdValue: order.OutUsdValue,
		Signature:   execOut.Signature,
		Ts:          time.Now().Unix(),
	}

	b, _ := json.Marshal(fill)
	if err := rdb.Publish(context.Background(), fillsCh, string(b)).Err(); err != nil {
		log.Printf("⚠️ falha ao publicar fill: %v", err)
	} else {
		log.Printf("📣 fill publicado em '%s': action=%s mint=%s in=%s out=%s", fillsCh, fill.Action, fill.Mint, fill.InAmount, fill.OutAmount)
	}

	// (Opcional) confirmação on-chain via RPC — você já tinha funções, mas pode manter/retirar
	_ = rpcClient // se você quiser, reintroduz seu confirmAndReport aqui
}
