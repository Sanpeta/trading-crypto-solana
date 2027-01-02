package main

import (
	"fmt"
	"math/big"
	"strconv"
	"strings"
)

// Position is a token being held. Amounts are in base units and can be larger
// than an int64.
type Position struct {
	Mint          string
	InitialAmount string  // what was bought
	Amount        string  // what is left
	EntryUsd      float64 // cost of what is left
	RealizedUsd   float64 // received from partial sales
	EntryTs       int64
	PeakPnlPct    float64
	LastUsd       float64 // value of what is left at the last quote
	DryRun        bool
	Profile       string // it was bought under, "" = none
	// SellPendingSince is when the last SELL signal was sent (0 = none). A new
	// SELL is only sent after SELL_RETRY_SECONDS without a SELL fill (#23).
	SellPendingSince int64
	// LastFillID is the last fill applied, so that one delivered twice (a crash
	// before the acknowledgement) isn't counted twice.
	LastFillID string

	quoteErrors int // in a row
	sellErrors  int // in a row
}

func parseAmount(s string) *big.Int {
	if v, ok := new(big.Int).SetString(strings.TrimSpace(s), 10); ok && v.Sign() > 0 {
		return v
	}
	return new(big.Int)
}

func (p *Position) amount() *big.Int { return parseAmount(p.Amount) }

// soldShare is how much of the original amount was sold, from 0 to 1.
func (p *Position) soldShare() float64 {
	initial := parseAmount(p.InitialAmount)
	if initial.Sign() == 0 {
		return 0
	}
	left, _ := new(big.Rat).SetFrac(p.amount(), initial).Float64()
	return max(0, 1-left)
}

// sell applies a SELL fill and reports whether the position is over. A fill
// that doesn't say how much was sold counts as everything.
func (p *Position) sell(fill FillEvent, id string) (closed bool) {
	before, sold := p.amount(), parseAmount(fill.InAmount)
	left := new(big.Int).Sub(before, sold)
	if sold.Sign() == 0 || left.Sign() <= 0 {
		return true
	}
	if parseAmount(p.InitialAmount).Sign() == 0 {
		p.InitialAmount = p.Amount // unreadable: count from here
	}
	if share, _ := new(big.Rat).SetFrac(left, parseAmount(p.InitialAmount)).Float64(); share < enoughSold {
		return true
	}
	kept, _ := new(big.Rat).SetFrac(left, before).Float64()
	p.Amount = left.String()
	p.EntryUsd *= kept
	p.LastUsd *= kept
	p.RealizedUsd += fill.OutUsdValue
	p.SellPendingSince, p.sellErrors = 0, 0
	p.LastFillID = id
	return false
}

// seen reports whether the fill was already applied to this position.
func (p *Position) seen(id string) bool {
	return p.LastFillID != "" && !streamIDAfter(id, p.LastFillID)
}

// streamIDAfter compares stream ids, which are "<unix ms>-<n>".
func streamIDAfter(a, b string) bool {
	split := func(id string) (ms, n uint64) {
		left, right, _ := strings.Cut(id, "-")
		ms, _ = strconv.ParseUint(left, 10, 64)
		n, _ = strconv.ParseUint(right, 10, 64)
		return ms, n
	}
	am, an := split(a)
	bm, bn := split(b)
	return am > bm || (am == bm && an > bn)
}

// shouldSendSell reports whether a SELL may be sent now for this position.
func shouldSendSell(p *Position, now int64, retrySeconds int) bool {
	return p.SellPendingSince == 0 || now-p.SellPendingSince >= int64(retrySeconds)
}

// sellID names one decision to sell. A retry of the same decision has the same
// id, so the executor can tell it from a new one and never sells twice.
func (p *Position) sellID() string {
	return fmt.Sprintf("%s:%d:%s", p.Mint, p.EntryTs, p.Amount)
}

func (p *Position) tag() string { return dryTag(p.DryRun) }

func dryTag(dry bool) string {
	if dry {
		return "[DRY] "
	}
	return ""
}

// fields is the position as stored in Redis, in the hash pos:<mint>.
func (p *Position) fields() map[string]any {
	usd := func(v float64) string { return strconv.FormatFloat(v, 'f', 10, 64) }
	return map[string]any{
		"amount":           p.Amount,
		"initialAmount":    p.InitialAmount,
		"entryUsd":         usd(p.EntryUsd),
		"realizedUsd":      usd(p.RealizedUsd),
		"entryTs":          p.EntryTs,
		"peakPnlPct":       usd(p.PeakPnlPct),
		"lastUsd":          usd(p.LastUsd),
		"dryRun":           strconv.FormatBool(p.DryRun),
		"profile":          p.Profile,
		"sellPendingSince": p.SellPendingSince,
		"lastFillId":       p.LastFillID,
	}
}

// positionFromHash reads it back. nil if it isn't a valid position.
func positionFromHash(mint string, h map[string]string) *Position {
	num := func(k string) float64 { v, _ := strconv.ParseFloat(h[k], 64); return v }
	whole := func(k string) int64 { v, _ := strconv.ParseInt(h[k], 10, 64); return v }
	p := &Position{
		Mint:             mint,
		InitialAmount:    h["initialAmount"],
		Amount:           h["amount"],
		EntryUsd:         num("entryUsd"),
		RealizedUsd:      num("realizedUsd"),
		EntryTs:          whole("entryTs"),
		PeakPnlPct:       num("peakPnlPct"),
		LastUsd:          num("lastUsd"),
		SellPendingSince: whole("sellPendingSince"),
		LastFillID:       h["lastFillId"],
		Profile:          h["profile"],
	}
	p.DryRun, _ = strconv.ParseBool(h["dryRun"])
	if p.InitialAmount == "" { // opened by 0.2.0 or older
		p.InitialAmount = p.Amount
	}
	if p.Amount == "" || p.EntryUsd <= 0 {
		return nil
	}
	return p
}
