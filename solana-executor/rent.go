package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"log"
	"time"

	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
)

// Holding a token needs an account, and the account locks about 0.0008 SOL of
// rent: 8% of a 0.01 SOL trade. It comes back when the account is closed,
// which neither Jupiter nor the chain do by themselves.

// rentRPC is what closing accounts needs from the Solana RPC client.
type rentRPC interface {
	chainRPC
	GetTokenAccountsByOwner(ctx context.Context, owner solana.PublicKey, conf *rpc.GetTokenAccountsConfig, opts *rpc.GetTokenAccountsOpts) (*rpc.GetTokenAccountsResult, error)
	GetLatestBlockhash(ctx context.Context, commitment rpc.CommitmentType) (*rpc.GetLatestBlockhashResult, error)
	SendTransactionWithOpts(ctx context.Context, tx *solana.Transaction, opts rpc.TransactionOpts) (solana.Signature, error)
}

// closeAccount is the CloseAccount instruction, the same in both token
// programs. They refuse it while there are tokens in the account.
func closeAccount(program, account, wallet solana.PublicKey) solana.Instruction {
	return solana.NewInstruction(program, solana.AccountMetaSlice{
		solana.Meta(account).WRITE(),
		solana.Meta(wallet).WRITE(),  // where the rent goes
		solana.Meta(wallet).SIGNER(), // who owns it
	}, []byte{9})
}

// emptyAccounts lists the wallet's accounts of a mint that hold nothing, with
// the rent locked in them.
func emptyAccounts(ctx context.Context, chain rentRPC, wallet, mint solana.PublicKey) (closes []solana.Instruction, rent uint64, err error) {
	res, err := chain.GetTokenAccountsByOwner(ctx, wallet, &rpc.GetTokenAccountsConfig{Mint: &mint},
		&rpc.GetTokenAccountsOpts{Commitment: rpc.CommitmentConfirmed, Encoding: solana.EncodingBase64})
	if err != nil {
		return nil, 0, err
	}
	for _, a := range res.Value {
		// token account layout: mint 0..32, owner 32..64, amount 64..72
		data := a.Account.Data.GetBinary()
		if len(data) < 72 || binary.LittleEndian.Uint64(data[64:72]) != 0 {
			continue
		}
		closes = append(closes, closeAccount(a.Account.Owner, a.Pubkey, wallet))
		rent += a.Account.Lamports
	}
	return closes, rent, nil
}

// reclaimRent closes the accounts of a token that was entirely sold, and
// returns the lamports that came back. It costs one signature, 0.000005 SOL.
func reclaimRent(ctx context.Context, chain rentRPC, wallet *solana.Wallet, mint solana.PublicKey, cfg Config) (uint64, error) {
	callCtx, cancel := context.WithTimeout(ctx, 2*rpcCallTimeout)
	defer cancel()
	closes, rent, err := emptyAccounts(callCtx, chain, wallet.PublicKey(), mint)
	if err != nil || len(closes) == 0 {
		return 0, err
	}
	recent, err := chain.GetLatestBlockhash(callCtx, rpc.CommitmentConfirmed)
	if err != nil {
		return 0, err
	}
	tx, err := solana.NewTransaction(closes, recent.Value.Blockhash, solana.TransactionPayer(wallet.PublicKey()))
	if err != nil {
		return 0, err
	}
	if _, err := tx.Sign(func(solana.PublicKey) *solana.PrivateKey { return &wallet.PrivateKey }); err != nil {
		return 0, err
	}
	// The RPC simulates it first, so one that would fail costs nothing.
	sig, err := chain.SendTransactionWithOpts(callCtx, tx, rpc.TransactionOpts{PreflightCommitment: rpc.CommitmentConfirmed})
	if err != nil {
		return 0, err
	}
	if outcome, detail := waitForTx(ctx, chain, sig, 0, cfg.ConfirmTimeout, cfg.ConfirmPoll); outcome != TxConfirmed {
		return 0, fmt.Errorf("%s: %s", outcome, detail)
	}
	return rent, nil
}

// afterSale gives the rent back once nothing is left of a token. Failing is
// harmless: the SOL stays locked in the account and can be claimed later.
func afterSale(chain chainRPC, wallet *solana.Wallet, mintText string, cfg Config) {
	full, ok := chain.(rentRPC)
	mint, err := solana.PublicKeyFromBase58(mintText)
	if !cfg.ReclaimRent || !ok || err != nil {
		return
	}
	var rent uint64
	for attempt := range 3 {
		if attempt > 0 {
			time.Sleep(10 * cfg.ConfirmPoll)
		}
		if rent, err = reclaimRent(context.Background(), full, wallet, mint, cfg); err == nil {
			break
		}
	}
	switch {
	case err != nil:
		log.Printf("⚠️ rent of %s not reclaimed: %s", mintText, scrubSecrets(err.Error()))
	case rent > 0:
		log.Printf("♻️ %s SOL of rent back from %s", sol(float64(rent)), mintText)
	}
}
