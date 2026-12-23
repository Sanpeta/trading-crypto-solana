package main

import (
	"context"
	"fmt"
	"log"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
)

// chainRPC is the part of the Solana RPC client used to confirm trades.
type chainRPC interface {
	GetSignatureStatuses(ctx context.Context, searchHistory bool, sigs ...solana.Signature) (*rpc.GetSignatureStatusesResult, error)
	GetTransaction(ctx context.Context, sig solana.Signature, opts *rpc.GetTransactionOpts) (*rpc.GetTransactionResult, error)
}

// TxOutcome is what the chain says about a transaction.
type TxOutcome int

const (
	// TxUnknown: we could not get a definitive answer (RPC down, lagging, or
	// the transaction is seen but not confirmed yet).
	TxUnknown TxOutcome = iota
	// TxConfirmed: landed and succeeded.
	TxConfirmed
	// TxFailed: landed with an error; the swap did not happen.
	TxFailed
	// TxDropped: never landed, and it no longer can.
	TxDropped
)

func (o TxOutcome) String() string {
	return [...]string{"unknown", "confirmed", "failed", "dropped"}[o]
}

const rpcCallTimeout = 5 * time.Second

// waitForTx polls the signature status until it is confirmed, fails, or
// timeout expires. execSlot is the slot Ultra reported (0 if unknown): "not
// found" only counts as dropped when our RPC node is already past that slot,
// otherwise the node is just lagging and the answer is TxUnknown.
func waitForTx(ctx context.Context, chain chainRPC, sig solana.Signature, execSlot uint64, timeout, poll time.Duration) (TxOutcome, string) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	outcome, detail := TxUnknown, "no answer from the RPC"
	for {
		callCtx, cancelCall := context.WithTimeout(ctx, rpcCallTimeout)
		res, err := chain.GetSignatureStatuses(callCtx, true, sig)
		cancelCall()

		switch {
		case ctx.Err() != nil:
			// The deadline cut this call short: keep the previous verdict.
			return outcome, detail
		case err != nil:
			outcome, detail = TxUnknown, scrubSecrets(err.Error())
		case len(res.Value) == 0 || res.Value[0] == nil:
			if res.Context.Slot > execSlot {
				outcome, detail = TxDropped, "transaction not found on-chain"
			} else {
				outcome, detail = TxUnknown, fmt.Sprintf("RPC node is behind (slot %d, trade slot %d)", res.Context.Slot, execSlot)
			}
		case res.Value[0].Err != nil:
			return TxFailed, fmt.Sprintf("transaction failed on-chain: %v", res.Value[0].Err)
		case res.Value[0].ConfirmationStatus == rpc.ConfirmationStatusConfirmed,
			res.Value[0].ConfirmationStatus == rpc.ConfirmationStatusFinalized:
			return TxConfirmed, ""
		default:
			outcome, detail = TxUnknown, "seen but not confirmed yet"
		}

		select {
		case <-ctx.Done():
			return outcome, detail
		case <-time.After(poll):
		}
	}
}

// tokenDelta returns how much `owner`'s balance of `mint` changed in the
// transaction (post - pre, base units), summed over all its token accounts.
// ok is false when the transaction doesn't touch that balance.
func tokenDelta(meta *rpc.TransactionMeta, owner, mint solana.PublicKey) (delta *big.Int, ok bool) {
	if meta == nil {
		return nil, false
	}
	sum := func(balances []rpc.TokenBalance) *big.Int {
		total := new(big.Int)
		for _, b := range balances {
			if b.Owner == nil || !b.Owner.Equals(owner) || !b.Mint.Equals(mint) || b.UiTokenAmount == nil {
				continue
			}
			if v, valid := new(big.Int).SetString(b.UiTokenAmount.Amount, 10); valid {
				total.Add(total, v)
				ok = true
			}
		}
		return total
	}
	pre, post := sum(meta.PreTokenBalances), sum(meta.PostTokenBalances)
	return post.Sub(post, pre), ok
}

// fetchTokenDelta reads the confirmed transaction. getTransaction can lag a
// little behind getSignatureStatuses, so it is retried a few times.
func fetchTokenDelta(ctx context.Context, chain chainRPC, sig solana.Signature, owner, mint solana.PublicKey, poll time.Duration) (*big.Int, error) {
	// Only the metadata is read, so accept every transaction version: with 0
	// the RPC refuses version 1 transactions, already common in Jupiter swaps.
	version := uint64(1)
	opts := &rpc.GetTransactionOpts{
		Encoding:                       solana.EncodingBase64,
		Commitment:                     rpc.CommitmentConfirmed,
		MaxSupportedTransactionVersion: &version,
	}
	var lastErr error
	for attempt := range 5 {
		if attempt > 0 {
			time.Sleep(poll)
		}
		callCtx, cancel := context.WithTimeout(ctx, rpcCallTimeout)
		tx, err := chain.GetTransaction(callCtx, sig, opts)
		cancel()
		if err != nil {
			lastErr = err
			continue
		}
		delta, ok := tokenDelta(tx.Meta, owner, mint)
		if !ok {
			return nil, fmt.Errorf("no balance of %s for %s in the transaction", mint, owner)
		}
		return delta, nil
	}
	return nil, lastErr
}

// settleFill decides what to do with a trade Ultra reported as successful:
//   - confirmed on-chain: publish the fill, with the token amount that really
//     moved instead of the one Ultra reported;
//   - failed or dropped: no fill, only an error event;
//   - unknown: publish the fill marked `unconfirmed` AND an error event. Ultra
//     says the swap went through, so the tokens are most likely in the wallet;
//     dropping the fill would leave them there with no stop loss.
func settleFill(ctx context.Context, chain chainRPC, owner solana.PublicKey, cfg Config, fill FillEvent, execSlot string) (*FillEvent, *ErrorEvent) {
	errEvent := func(status, msg string) *ErrorEvent {
		return &ErrorEvent{Action: fill.Action, Mint: fill.Mint, Stage: "confirm", Status: status, Error: msg, Signature: fill.Signature}
	}

	outcome, detail := TxUnknown, "no RPC configured"
	sig, err := solana.SignatureFromBase58(fill.Signature)
	if err != nil {
		detail = "invalid signature: " + err.Error()
	} else if chain != nil {
		slot, _ := strconv.ParseUint(strings.TrimSpace(execSlot), 10, 64)
		outcome, detail = waitForTx(ctx, chain, sig, slot, cfg.ConfirmTimeout, cfg.ConfirmPoll)
	}

	switch outcome {
	case TxConfirmed:
		mint, err := solana.PublicKeyFromBase58(fill.Mint)
		if err != nil {
			return &fill, nil
		}
		delta, err := fetchTokenDelta(ctx, chain, sig, owner, mint, cfg.ConfirmPoll)
		if err != nil {
			log.Printf("⚠️ confirmado, mas sem o saldo real (usando o valor da Ultra): %s", scrubSecrets(err.Error()))
			return &fill, nil
		}
		// BUY receives tokens (delta > 0), SELL spends them (delta < 0).
		switch {
		case fill.Action == "BUY" && delta.Sign() > 0:
			fill.OutAmount = delta.String()
		case fill.Action == "SELL" && delta.Sign() < 0:
			fill.InAmount = new(big.Int).Neg(delta).String()
		default:
			log.Printf("⚠️ variação de saldo inesperada (%s em %s); usando o valor da Ultra", delta, fill.Action)
		}
		return &fill, nil

	case TxFailed, TxDropped:
		return nil, errEvent(outcome.String(), detail)

	default:
		fill.Unconfirmed = true
		return &fill, errEvent(outcome.String(), "could not confirm on-chain, trusting Ultra: "+detail)
	}
}

var secretParam = regexp.MustCompile(`(?i)(api[-_]?key|token)=[^&\s"')]+`)

// scrubSecrets removes API keys from text before it is logged or published:
// HTTP errors echo the full RPC URL, including `?api-key=...`.
func scrubSecrets(s string) string {
	return secretParam.ReplaceAllString(s, "$1=<redacted>")
}
