package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/system"
	"github.com/gagliardetto/solana-go/rpc"
)

const testMint = "EKpQGSJtjMFqKZ9KQanSqYXRcF8fBopzLHYxdM65zcjm"

// fakeRPC is a JSON-RPC server. `status` returns the raw `value[0]` for the
// n-th getSignatureStatuses call, or "" to answer HTTP 500.
type fakeRPC struct {
	mu     sync.Mutex
	calls  int
	slot   uint64
	status func(call int) string
	tx     string // raw getTransaction result ("null" when empty)
	// token accounts of the wallet (raw JSON), and the transactions it sent
	accounts string
	sent     []*solana.Transaction
}

func (f *fakeRPC) start(t *testing.T) chainRPC {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		id, _ := json.Marshal(req.ID)
		w.Header().Set("Content-Type", "application/json")

		result := "null"
		switch req.Method {
		case "getSignatureStatuses":
			f.mu.Lock()
			f.calls++
			v := f.status(f.calls)
			f.mu.Unlock()
			if v == "" {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			result = fmt.Sprintf(`{"context":{"slot":%d},"value":[%s]}`, f.slot, v)
		case "getTransaction":
			// Like a real node serving a version 1 transaction.
			opts, _ := req.Params[1].(map[string]any)
			if v, _ := opts["maxSupportedTransactionVersion"].(float64); v < 1 {
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32015,"message":"Transaction version (1) is not supported"}}`, id)
				return
			}
			if f.tx != "" {
				result = f.tx
			}
		case "getTokenAccountsByOwner":
			result = `{"context":{"slot":1},"value":[` + f.accounts + `]}`
		case "getLatestBlockhash":
			result = `{"context":{"slot":1},"value":{"blockhash":"` + solana.Hash{5}.String() + `","lastValidBlockHeight":9}}`
		case "sendTransaction":
			tx, err := solana.TransactionFromBase64(req.Params[0].(string))
			if err != nil {
				t.Error(err)
				return
			}
			f.mu.Lock()
			f.sent = append(f.sent, tx)
			f.mu.Unlock()
			result = `"` + tx.Signatures[0].String() + `"`
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, id, result)
	}))
	t.Cleanup(srv.Close)
	return rpc.New(srv.URL + "/?api-key=super-secret")
}

const (
	stConfirmed = `{"slot":100,"confirmations":1,"err":null,"confirmationStatus":"confirmed","status":{"Ok":null}}`
	stProcessed = `{"slot":100,"confirmations":0,"err":null,"confirmationStatus":"processed","status":{"Ok":null}}`
	stFailed    = `{"slot":100,"confirmations":1,"err":{"InstructionError":[3,{"Custom":6001}]},"confirmationStatus":"confirmed","status":{"Err":{}}}`
)

func always(v string) func(int) string { return func(int) string { return v } }

func tokenBal(owner, mint, amount string) string {
	return fmt.Sprintf(`{"accountIndex":1,"mint":%q,"owner":%q,"uiTokenAmount":{"amount":%q,"decimals":6,"uiAmountString":"0"}}`, mint, owner, amount)
}

func txResult(pre, post string) string {
	return fmt.Sprintf(`{"slot":100,"meta":{"err":null,"fee":5000,"preBalances":[],"postBalances":[],"preTokenBalances":[%s],"postTokenBalances":[%s]},"version":0}`, pre, post)
}

func TestWaitForTx(t *testing.T) {
	sig := solana.Signature{1}
	cases := []struct {
		name     string
		rpc      *fakeRPC
		execSlot uint64
		want     TxOutcome
	}{
		{"confirmed after a few polls", &fakeRPC{slot: 200, status: func(n int) string {
			return []string{"null", stProcessed, stConfirmed}[min(n-1, 2)]
		}}, 100, TxConfirmed},
		{"recovers from RPC errors", &fakeRPC{slot: 200, status: func(n int) string {
			if n < 3 {
				return ""
			}
			return stConfirmed
		}}, 100, TxConfirmed},
		{"failed on-chain", &fakeRPC{slot: 200, status: always(stFailed)}, 100, TxFailed},
		{"never landed", &fakeRPC{slot: 200, status: always("null")}, 100, TxDropped},
		{"RPC node lagging is not a drop", &fakeRPC{slot: 90, status: always("null")}, 100, TxUnknown},
		{"stuck at processed", &fakeRPC{slot: 200, status: always(stProcessed)}, 100, TxUnknown},
		{"RPC down", &fakeRPC{slot: 200, status: always("")}, 100, TxUnknown},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			got, detail := waitForTx(context.Background(), c.rpc.start(t), sig, c.execSlot, 400*time.Millisecond, 10*time.Millisecond)
			if got != c.want {
				t.Fatalf("got %s (%s), want %s", got, detail, c.want)
			}
			if strings.Contains(detail, "super-secret") {
				t.Fatalf("API key leaked: %s", detail)
			}
		})
	}
}

func TestTokenDelta(t *testing.T) {
	me, other := solana.NewWallet().PublicKey(), solana.NewWallet().PublicKey()
	mint := solana.MustPublicKeyFromBase58(testMint)
	parse := func(raw string) *rpc.TransactionMeta {
		var r rpc.GetTransactionResult
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			t.Fatal(err)
		}
		return r.Meta
	}
	cases := []struct {
		name, pre, post, want string
		ok                    bool
	}{
		{"buy creates the account", tokenBal(other.String(), testMint, "900"),
			tokenBal(other.String(), testMint, "400") + "," + tokenBal(me.String(), testMint, "500"), "500", true},
		{"sell everything", tokenBal(me.String(), testMint, "500"), tokenBal(me.String(), testMint, "0"), "-500", true},
		{"account closed", tokenBal(me.String(), testMint, "500"), "", "-500", true},
		{"several accounts", tokenBal(me.String(), testMint, "1") + "," + tokenBal(me.String(), testMint, "2"),
			tokenBal(me.String(), testMint, "10") + "," + tokenBal(me.String(), testMint, "20"), "27", true},
		{"other mint ignored", "", tokenBal(me.String(), solana.WrappedSol.String(), "5"), "0", false},
	}
	for _, c := range cases {
		delta, ok := tokenDelta(parse(txResult(c.pre, c.post)), me, mint)
		if ok != c.ok || delta.String() != c.want {
			t.Errorf("%s: got %s/%v, want %s/%v", c.name, delta, ok, c.want, c.ok)
		}
	}
	if _, ok := tokenDelta(nil, me, mint); ok {
		t.Error("nil meta must not be ok")
	}
}

func TestScrubSecrets(t *testing.T) {
	in := `Post "https://mainnet.helius-rpc.com/?api-key=abc-123": context deadline exceeded`
	want := `Post "https://mainnet.helius-rpc.com/?api-key=<redacted>": context deadline exceeded`
	if got := scrubSecrets(in); got != want {
		t.Errorf("got %s", got)
	}
}

// memBus records what the executor publishes, by stream.
type memBus struct {
	mu  sync.Mutex
	out map[string][]string
	t   *testing.T
}

func (m *memBus) Publish(_ context.Context, stream, payload string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.out[stream] = append(m.out[stream], payload)
	fitsSchema(m.t, "trade_"+stream, payload) // trade_fills, trade_errors
	return nil
}

// fakeUltra serves /order with a real transaction for `wallet` to sign, and
// /execute with a Success status.
func fakeUltra(t *testing.T, wallet *solana.Wallet) Config {
	t.Helper()
	tx, err := solana.NewTransaction(
		[]solana.Instruction{system.NewTransferInstruction(1, wallet.PublicKey(), solana.NewWallet().PublicKey()).Build()},
		solana.Hash{9}, solana.TransactionPayer(wallet.PublicKey()))
	if err != nil {
		t.Fatal(err)
	}
	unsigned, err := tx.ToBase64()
	if err != nil {
		t.Fatal(err)
	}
	sig := solana.Signature{7}.String()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/execute") {
			fmt.Fprintf(w, `{"status":"Success","signature":%q,"slot":"100","inputAmountResult":"10000000","outputAmountResult":"999"}`, sig)
			return
		}
		fmt.Fprintf(w, `{"transaction":%q,"requestId":"r1","priceImpactPct":"0.001","inUsdValue":1.5,"outUsdValue":1.4}`, unsigned)
	}))
	t.Cleanup(srv.Close)
	return Config{
		InputMint: solana.WrappedSol.String(), AmountLamports: 10_000_000, MaxPriceImpact: 0.25, MaxSellPriceImpact: 1, JupBase: srv.URL,
		ConfirmTimeout: 300 * time.Millisecond, ConfirmPoll: 10 * time.Millisecond,
	}
}

// Full live path (order, sign, execute, confirm) with a throwaway wallet.
func TestLiveTradeConfirmation(t *testing.T) {
	cases := []struct {
		name        string
		signal      Signal
		status      string
		pre, post   string
		wantFill    bool
		unconfirmed bool
		wantIn      string
		wantOut     string
		wantErr     string // status of the trade_errors event
	}{
		{name: "BUY uses the real amount received", signal: Signal{Action: "BUY"}, status: stConfirmed,
			post: "987", wantFill: true, wantIn: "10000000", wantOut: "987"},
		{name: "SELL uses the real amount spent", signal: Signal{Action: "SELL", Amount: "500"}, status: stConfirmed,
			pre: "500", post: "20", wantFill: true, wantIn: "480", wantOut: "999"},
		{name: "failed on-chain: no fill", signal: Signal{Action: "BUY"}, status: stFailed, wantErr: "failed"},
		{name: "dropped: no fill", signal: Signal{Action: "BUY"}, status: "null", wantErr: "dropped"},
		{name: "RPC down: fill kept, flagged", signal: Signal{Action: "BUY"}, status: "",
			wantFill: true, unconfirmed: true, wantIn: "10000000", wantOut: "999", wantErr: "unknown"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			wallet := solana.NewWallet()
			cfg := fakeUltra(t, wallet)
			bal := func(amount string) string {
				if amount == "" {
					return ""
				}
				return tokenBal(wallet.PublicKey().String(), testMint, amount)
			}
			chain := (&fakeRPC{slot: 200, status: always(c.status), tx: txResult(bal(c.pre), bal(c.post))}).start(t)
			mem := &memBus{out: map[string][]string{}, t: t}
			bus := &Bus{streams: mem, fillsCh: "fills", errorsCh: "errors"}
			c.signal.Mint = testMint

			executeUltraTrade(chain, wallet, cfg, NewUltraClient(cfg), bus, noLimits(), c.signal)

			if got := len(mem.out["fills"]) == 1; got != c.wantFill {
				t.Fatalf("fill published = %v, want %v (%v)", got, c.wantFill, mem.out)
			}
			if c.wantFill {
				var f FillEvent
				_ = json.Unmarshal([]byte(mem.out["fills"][0]), &f)
				if f.InAmount != c.wantIn || f.OutAmount != c.wantOut || f.Unconfirmed != c.unconfirmed || f.DryRun || f.Ts == 0 {
					t.Errorf("unexpected fill: %+v", f)
				}
			}
			if c.wantErr == "" {
				if len(mem.out["errors"]) != 0 {
					t.Errorf("unexpected errors: %v", mem.out["errors"])
				}
				return
			}
			if len(mem.out["errors"]) != 1 {
				t.Fatalf("want 1 error event, got %v", mem.out["errors"])
			}
			var e ErrorEvent
			_ = json.Unmarshal([]byte(mem.out["errors"][0]), &e)
			if e.Stage != "confirm" || e.Status != c.wantErr || e.Signature == "" {
				t.Errorf("unexpected error event: %+v", e)
			}
			if strings.Contains(mem.out["errors"][0], "super-secret") {
				t.Errorf("API key leaked: %s", mem.out["errors"][0])
			}
		})
	}
}

// When Jupiter pays the fee, or a market maker takes part, the transaction has
// other signers too. We sign our part and leave theirs empty: they sign after
// /execute. This is how a wallet with almost no SOL can still sell.
func TestOrdersWithOtherSigners(t *testing.T) {
	wallet, jupiter := solana.NewWallet(), solana.NewWallet().PublicKey()
	order := func(payer solana.PublicKey, signers ...solana.PublicKey) string {
		metas := solana.AccountMetaSlice{}
		for _, s := range signers {
			metas = append(metas, solana.Meta(s).SIGNER().WRITE())
		}
		tx, err := solana.NewTransaction([]solana.Instruction{solana.NewInstruction(solana.TokenProgramID, metas, []byte{1})}, solana.Hash{9}, solana.TransactionPayer(payer))
		if err != nil {
			t.Fatal(err)
		}
		return tx.MustToBase64()
	}
	for _, c := range []struct {
		name  string
		order string
		ours  int // index of our signature
	}{
		{"only us", order(wallet.PublicKey(), wallet.PublicKey()), 0},
		{"Jupiter pays the fee", order(jupiter, wallet.PublicKey()), 1},
		{"a market maker signs too", order(wallet.PublicKey(), wallet.PublicKey(), jupiter), 0},
	} {
		signed, chainSig, err := signOrderTx(wallet, c.order)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		tx, err := solana.TransactionFromBase64(signed)
		if err != nil {
			t.Fatal(err)
		}
		message, _ := tx.Message.MarshalBinary()
		if !tx.Signatures[c.ours].Verify(wallet.PublicKey(), message) {
			t.Errorf("%s: our signature is wrong", c.name)
		}
		for i, s := range tx.Signatures {
			if i != c.ours && !s.IsZero() {
				t.Errorf("%s: signed for someone else", c.name)
			}
		}
		if (c.ours == 0) != (chainSig == tx.Signatures[c.ours]) || (c.ours != 0) != chainSig.IsZero() {
			t.Errorf("%s: signature on the chain = %v", c.name, chainSig)
		}
	}
	if _, _, err := signOrderTx(wallet, order(jupiter, jupiter)); err == nil {
		t.Error("an order that doesn't need our signature is not ours")
	}
}

func TestDryRunNeverTouchesTheChain(t *testing.T) {
	cfg := fakeUltra(t, solana.NewWallet())
	node := &fakeRPC{slot: 200, status: always(stConfirmed)}
	mem := &memBus{out: map[string][]string{}, t: t}
	executeUltraTrade(node.start(t), nil, cfg, NewUltraClient(cfg),
		&Bus{streams: mem, fillsCh: "fills", errorsCh: "errors"}, noLimits(), Signal{Action: "BUY", Mint: testMint})
	if node.calls != 0 {
		t.Errorf("DRY_RUN made %d confirmation calls", node.calls)
	}
	if len(mem.out["fills"]) != 1 || !strings.Contains(mem.out["fills"][0], `"dryRun":true`) {
		t.Errorf("expected one dry-run fill, got %v", mem.out)
	}
}
