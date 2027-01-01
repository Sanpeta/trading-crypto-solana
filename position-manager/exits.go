package main

import (
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"
)

// Step of a laddered take profit: at +At, have sold Sell of what was bought.
type Step struct {
	At   float64 // PnL, 0.30 = +30%
	Sell float64 // share of the original amount, 0.50 = half
}

// ExitRules decide when a position is sold, and how much of it. Percentages
// are fractions of what the position cost.
type ExitRules struct {
	TakeProfit    float64
	StopLoss      float64
	TrailActivate float64
	TrailDrop     float64
	// Breakeven: once the PnL has been this high, the stop moves from
	// -StopLoss to zero. 0 = off.
	Breakeven float64
	// Ladder replaces TakeProfit when it is set. What it doesn't sell is left
	// to the stop, the trailing stop and the maximum hold.
	Ladder  []Step
	MaxHold time.Duration // 0 = off
}

// Exit is a decision to sell. The reason is recorded with the trade, so don't
// rename one.
type Exit struct {
	Reason string // max_hold | stop_loss | breakeven | take_profit | trailing_stop
	Detail string
	Amount *big.Int // token base units
}

// enoughSold absorbs rounding (amounts are integers, the steps are fractions).
// Less than this share of the position isn't worth a transaction.
const enoughSold = 0.005

// Expired reports whether the position was held for too long. It needs no
// price, so it also works for a token nobody quotes anymore.
func (r ExitRules) Expired(p *Position, now time.Time) *Exit {
	age := now.Sub(time.Unix(p.EntryTs, 0))
	if r.MaxHold <= 0 || age < r.MaxHold {
		return nil
	}
	return &Exit{"max_hold", fmt.Sprintf("held for %v", age.Round(time.Second)), p.amount()}
}

// Decide applies the price rules, for a PnL that is already counted in
// PeakPnlPct. The first one that matches wins.
func (r ExitRules) Decide(p *Position, pnl float64) *Exit {
	all := func(reason, format string, args ...any) *Exit {
		return &Exit{reason, fmt.Sprintf(format, args...), p.amount()}
	}

	if r.Breakeven > 0 && p.PeakPnlPct >= r.Breakeven {
		if pnl <= 0 {
			return all("breakeven", "peak %+.2f%%, now %+.2f%%", p.PeakPnlPct*100, pnl*100)
		}
	} else if pnl <= -r.StopLoss {
		return all("stop_loss", "pnl %+.2f%%", pnl*100)
	}

	if len(r.Ladder) == 0 {
		if pnl >= r.TakeProfit {
			return all("take_profit", "pnl %+.2f%%", pnl*100)
		}
	} else if exit := r.climb(p, pnl); exit != nil {
		return exit
	}

	if p.PeakPnlPct >= r.TrailActivate && p.PeakPnlPct-pnl >= r.TrailDrop {
		return all("trailing_stop", "peak %+.2f%%, now %+.2f%%", p.PeakPnlPct*100, pnl*100)
	}
	return nil
}

// climb sells up to the highest step the PnL has reached. What counts is how
// much was sold so far, not which steps ran, so a failed sale is simply tried
// again and a price that jumps over a step sells both.
func (r ExitRules) climb(p *Position, pnl float64) *Exit {
	target := 0.0
	for _, s := range r.Ladder {
		if pnl >= s.At {
			target += s.Sell
		}
	}
	missing := target - p.soldShare()
	if missing <= enoughSold {
		return nil
	}
	left, initial := p.amount(), parseAmount(p.InitialAmount)
	amount, _ := new(big.Float).Mul(new(big.Float).SetInt(initial), big.NewFloat(missing)).Int(nil)
	if target >= 1-enoughSold || amount.Cmp(left) > 0 {
		amount = left
	}
	if amount.Sign() == 0 {
		return nil
	}
	return &Exit{"take_profit", fmt.Sprintf("pnl %+.2f%%, selling up to %.0f%%", pnl*100, target*100), amount}
}

// parseLadder reads "0.30:0.50,0.80:0.25": at +30% sell half, at +80% another
// quarter. A mistake is an error: money depends on it.
func parseLadder(text string) ([]Step, error) {
	var steps []Step
	total := 0.0
	for _, part := range strings.Split(text, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		at, sell, ok := strings.Cut(part, ":")
		if !ok {
			return nil, fmt.Errorf("%q: expected <profit>:<share>, like 0.30:0.50", part)
		}
		var s Step
		var err1, err2 error
		s.At, err1 = strconv.ParseFloat(strings.TrimSpace(at), 64)
		s.Sell, err2 = strconv.ParseFloat(strings.TrimSpace(sell), 64)
		if err1 != nil || err2 != nil || math.IsNaN(s.At) || math.IsInf(s.At, 0) || !(s.At > 0 && s.Sell > 0 && s.Sell <= 1) {
			return nil, fmt.Errorf("%q: the profit must be above 0 and the share between 0 and 1", part)
		}
		if len(steps) > 0 && s.At <= steps[len(steps)-1].At {
			return nil, fmt.Errorf("%q: each step must be higher than the one before", part)
		}
		if total += s.Sell; total > 1+enoughSold {
			return nil, fmt.Errorf("the shares add up to %.0f%%, more than everything", total*100)
		}
		steps = append(steps, s)
	}
	return steps, nil
}

func (r ExitRules) String() string {
	pct := func(v float64) string { return strconv.FormatFloat(math.Round(v*1e4)/100, 'f', -1, 64) + "%" }
	parts := []string{"stop -" + pct(r.StopLoss)}
	if r.Breakeven > 0 {
		parts = append(parts, "stop at zero after +"+pct(r.Breakeven))
	}
	if len(r.Ladder) == 0 {
		parts = append(parts, "take profit +"+pct(r.TakeProfit))
	}
	for _, s := range r.Ladder {
		parts = append(parts, "sell "+pct(s.Sell)+" at +"+pct(s.At))
	}
	parts = append(parts, "trail "+pct(r.TrailDrop)+" after +"+pct(r.TrailActivate))
	if r.MaxHold > 0 {
		parts = append(parts, "max hold "+r.MaxHold.String())
	}
	return strings.Join(parts, " | ")
}
