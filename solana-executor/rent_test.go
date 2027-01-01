package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gagliardetto/solana-go"
)

const rentLamports = 767_350

// tokenAccount is one entry of getTokenAccountsByOwner.
func tokenAccount(address, program solana.PublicKey, amount uint64) string {
	data := make([]byte, 170)
	binary.LittleEndian.PutUint64(data[64:], amount)
	return fmt.Sprintf(`{"pubkey":%q,"account":{"lamports":%d,"owner":%q,"data":[%q,"base64"],"executable":false,"rentEpoch":0}}`,
		address, rentLamports, program, base64.StdEncoding.EncodeToString(data))
}

func TestReclaimRent(t *testing.T) {
	wallet, mint := solana.NewWallet(), solana.MustPublicKeyFromBase58(testMint)
	empty, full, empty2022 := solana.NewWallet().PublicKey(), solana.NewWallet().PublicKey(), solana.NewWallet().PublicKey()
	cfg := Config{ReclaimRent: true, ConfirmTimeout: 200 * time.Millisecond, ConfirmPoll: time.Millisecond}
	run := func(accounts []string, status string) (*fakeRPC, uint64, error) {
		node := &fakeRPC{slot: 200, status: always(status), accounts: strings.Join(accounts, ",")}
		rent, err := reclaimRent(context.Background(), node.start(t).(rentRPC), wallet, mint, cfg)
		return node, rent, err
	}

	node, rent, err := run([]string{
		tokenAccount(empty, solana.TokenProgramID, 0),
		tokenAccount(full, solana.TokenProgramID, 7),
		tokenAccount(empty2022, solana.Token2022ProgramID, 0),
	}, stConfirmed)
	if err != nil || rent != 2*rentLamports || len(node.sent) != 1 {
		t.Fatalf("rent=%d err=%v sent=%d", rent, err, len(node.sent))
	}
	tx := node.sent[0]
	if err := tx.VerifySignatures(); err != nil || len(tx.Message.Instructions) != 2 {
		t.Fatalf("%v, %d instructions", err, len(tx.Message.Instructions))
	}
	for i, want := range []struct{ account, program solana.PublicKey }{{empty, solana.TokenProgramID}, {empty2022, solana.Token2022ProgramID}} {
		ix := tx.Message.Instructions[i]
		program, _ := tx.ResolveProgramIDIndex(ix.ProgramIDIndex)
		accounts, err := ix.ResolveInstructionAccounts(&tx.Message)
		if err != nil || !program.Equals(want.program) || len(ix.Data) != 1 || ix.Data[0] != 9 ||
			!accounts[0].PublicKey.Equals(want.account) || !accounts[1].PublicKey.Equals(wallet.PublicKey()) || !accounts[2].PublicKey.Equals(wallet.PublicKey()) {
			t.Errorf("instruction %d: program %s data %v accounts %v", i, program, ix.Data, accounts)
		}
	}

	// what is left of a partial sale must stay where it is
	if node, rent, err := run([]string{tokenAccount(full, solana.TokenProgramID, 1)}, stConfirmed); err != nil || rent != 0 || len(node.sent) != 0 {
		t.Errorf("partial sale: rent=%d err=%v sent=%d", rent, err, len(node.sent))
	}
	if _, rent, err := run([]string{tokenAccount(empty, solana.TokenProgramID, 0)}, stFailed); err == nil || rent != 0 {
		t.Errorf("a failed close must not count: rent=%d err=%v", rent, err)
	}
}

// Through the real trade code: only a confirmed SELL, in live mode, and only
// while the setting is on.
func TestRentComesBackAfterSelling(t *testing.T) {
	for _, c := range []struct {
		name    string
		action  string
		reclaim bool
		status  string
		want    int
	}{
		{"sold", "SELL", true, stConfirmed, 1},
		{"turned off", "SELL", false, stConfirmed, 0},
		{"bought", "BUY", true, stConfirmed, 0},
		{"sale failed", "SELL", true, stFailed, 0},
		{"sale not confirmed", "SELL", true, "", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			wallet := solana.NewWallet()
			cfg := fakeUltra(t, wallet)
			cfg.ReclaimRent = c.reclaim
			node := &fakeRPC{slot: 200, status: always(c.status), accounts: tokenAccount(solana.NewWallet().PublicKey(), solana.Token2022ProgramID, 0)}
			bus := &Bus{streams: &memBus{out: map[string][]string{}, t: t}, fillsCh: "fills", errorsCh: "errors"}
			executeUltraTrade(node.start(t), wallet, cfg, NewUltraClient(cfg), bus, noLimits(), Signal{Action: c.action, Mint: testMint, Amount: "500"})
			sent := func() int {
				node.mu.Lock()
				defer node.mu.Unlock()
				return len(node.sent)
			}
			// It runs in the background: wait for it, or make sure it doesn't come.
			for end := time.Now().Add(10 * time.Second); sent() < c.want && time.Now().Before(end); {
				time.Sleep(5 * time.Millisecond)
			}
			if c.want == 0 {
				time.Sleep(100 * time.Millisecond)
			}
			if got := sent(); got != c.want {
				t.Errorf("sent %d transactions, want %d", got, c.want)
			}
		})
	}
}
