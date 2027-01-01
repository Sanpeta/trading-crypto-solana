package main

import (
	"encoding/json"
	"fmt"
	"html"
	"math/big"
	"strconv"
	"strings"
	"time"
)

// What the other services publish. Only the fields shown here.

type Decision struct {
	Mint    string `json:"mint"`
	Pass    bool   `json:"pass"`
	AutoBuy *bool  `json:"auto_buy"` // nil in older versions, which always buy
	Score   int    `json:"score"`
	Flags   []struct {
		Severity string `json:"severity"`
		Message  string `json:"message"`
	} `json:"flags"`
	Metrics struct {
		Name          string   `json:"name"`
		Symbol        string   `json:"symbol"`
		Top10Pct      *float64 `json:"top10_pct"`
		CreatorPct    *float64 `json:"creator_pct"`
		LiquiditySol  *float64 `json:"liquidity_sol"`
		RoundTripLoss *float64 `json:"round_trip_loss"`
	} `json:"metrics"`
}

type Fill struct {
	Action      string  `json:"action"`
	Mint        string  `json:"mint"`
	InAmount    string  `json:"inAmount"`
	OutAmount   string  `json:"outAmount"`
	InUsdValue  float64 `json:"inUsdValue"`
	OutUsdValue float64 `json:"outUsdValue"`
	Signature   string  `json:"signature"`
	DryRun      bool    `json:"dryRun"`
	Unconfirmed bool    `json:"unconfirmed"`
	Reason      string  `json:"reason"`
}

type TradeError struct {
	Action    string `json:"action"`
	Mint      string `json:"mint"`
	Stage     string `json:"stage"`
	Status    string `json:"status"`
	Error     string `json:"error"`
	Signature string `json:"signature"`
}

// Position is an open position, as position-manager stores it.
type Position struct {
	Mint     string
	Amount   string
	EntryUsd float64
	EntryTs  int64
	LastUsd  float64
	LastTs   int64 // 0 = not priced yet
	DryRun   bool
}

func esc(s string) string { return html.EscapeString(s) }

func usd(v float64) string {
	if v < 1 && v > -1 {
		return fmt.Sprintf("$%.4f", v)
	}
	return fmt.Sprintf("$%.2f", v)
}

func percent(v float64) string { return fmt.Sprintf("%+.1f%%", v*100) }

func share(v float64) string { return fmt.Sprintf("%.1f%%", v*100) }

// label names a token. Names are chosen by whoever created it, so the mint,
// which can't be faked, is always next to them.
func label(name, symbol, mint string) string {
	switch {
	case name != "" && symbol != "":
		return fmt.Sprintf("<b>%s</b> (%s)", esc(name), esc(symbol))
	case name+symbol != "":
		return fmt.Sprintf("<b>%s</b>", esc(name+symbol))
	case len(mint) > 12:
		return fmt.Sprintf("<b>%s…%s</b>", esc(mint[:6]), esc(mint[len(mint)-4:]))
	default:
		return "<b>" + esc(mint) + "</b>"
	}
}

func links(mint string) string {
	m := esc(mint)
	return fmt.Sprintf(`<a href="https://solscan.io/token/%s">Solscan</a> · <a href="https://birdeye.so/token/%s?chain=solana">Chart</a>`, m, m)
}

func modeTag(dry bool) string {
	if dry {
		return " [PAPER]"
	}
	return ""
}

func approvedText(d Decision, token string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "✅ %s approved · score %d\n<code>%s</code>\n", token, d.Score, esc(d.Mint))
	m, facts := d.Metrics, []string{}
	add := func(v *float64, format func(float64) string) {
		if v != nil {
			facts = append(facts, format(*v))
		}
	}
	add(m.LiquiditySol, func(v float64) string { return fmt.Sprintf("liquidity %.1f SOL", v) })
	add(m.Top10Pct, func(v float64) string { return "top 10 hold " + share(v) })
	add(m.CreatorPct, func(v float64) string { return "creator holds " + share(v) })
	add(m.RoundTripLoss, func(v float64) string { return "buy and sell costs " + share(v) })
	if len(facts) > 0 {
		b.WriteString("\n" + strings.Join(facts, "\n") + "\n")
	}
	for _, f := range d.Flags {
		if f.Severity != "info" {
			fmt.Fprintf(&b, "⚠️ %s\n", esc(f.Message))
		}
	}
	b.WriteString("\n" + links(d.Mint))
	return b.String()
}

// reasons in words, for the ones position-manager and this bot send.
var reasons = map[string]string{
	"take_profit": "take profit", "stop_loss": "stop loss", "breakeven": "stop at zero",
	"trailing_stop": "trailing stop", "max_hold": "held for too long", "manual": "by hand",
}

func boughtText(f Fill, token string) string {
	text := fmt.Sprintf("🟢 Bought %s for %s%s", token, usd(f.InUsdValue), modeTag(f.DryRun))
	if f.Unconfirmed {
		text += "\n⚠️ not confirmed on-chain yet"
	}
	return text + "\n<code>" + esc(f.Mint) + "</code>\n" + links(f.Mint)
}

// soldText describes a sale. cost is what the tokens sold had cost (0 =
// unknown), and sold their share of the position.
func soldText(f Fill, token string, cost, sold float64) string {
	what := "Sold"
	if sold > 0 && sold < 0.995 {
		what = fmt.Sprintf("Sold %.0f%% of", sold*100)
	}
	icon, result := "⚪", ""
	if cost > 0 {
		gain := f.OutUsdValue - cost
		result = fmt.Sprintf("\n<b>%s</b> (%s)", percent(gain/cost), signedUsd(gain))
		if icon = "🔴"; gain > 0 {
			icon = "💰"
		}
	}
	why := reasons[f.Reason]
	if why == "" {
		why = f.Reason
	}
	if why != "" {
		why = " · " + esc(why)
	}
	text := fmt.Sprintf("%s %s %s for %s%s%s%s", icon, what, token, usd(f.OutUsdValue), why, modeTag(f.DryRun), result)
	if f.Unconfirmed {
		text += "\n⚠️ not confirmed on-chain yet"
	}
	return text
}

func signedUsd(v float64) string {
	if v < 0 {
		return "-" + usd(-v)
	}
	return "+" + usd(v)
}

func errorText(e TradeError, token string) string {
	what := "⚠️ " + esc(strings.ToUpper(e.Action)) + " of " + token + " failed"
	if e.Stage == "guard" {
		what = "🛡️ BUY of " + token + " blocked"
	}
	detail := e.Error
	if len(detail) > 300 {
		detail = strings.ToValidUTF8(detail[:300], "") + "…"
	}
	text := what + "\n" + esc(detail)
	if e.Status == "unknown" {
		text += "\nIt may have gone through anyway: check your wallet."
	}
	if e.Signature != "" && !strings.HasPrefix(e.Signature, "DRYRUN") {
		text += fmt.Sprintf("\n<a href=\"https://solscan.io/tx/%s\">Transaction</a>", esc(e.Signature))
	}
	return text
}

func positionText(p Position, token string, now time.Time) string {
	value := "not priced yet"
	if p.LastTs != 0 && p.EntryUsd > 0 {
		value = fmt.Sprintf("<b>%s</b> · cost %s, now %s", percent(p.LastUsd/p.EntryUsd-1), usd(p.EntryUsd), usd(p.LastUsd))
		if old := now.Sub(time.Unix(p.LastTs, 0)); old > time.Minute {
			value += fmt.Sprintf(" (price from %s ago)", span(old))
		}
	}
	return fmt.Sprintf("%s%s\n%s\nopen for %s\n<code>%s</code>\n%s",
		token, modeTag(p.DryRun), value, span(now.Sub(time.Unix(p.EntryTs, 0))), esc(p.Mint), links(p.Mint))
}

// span writes a duration with its largest unit: 45s, 12m, 3h, 2d.
func span(d time.Duration) string {
	switch d = max(d, 0); {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

// Trade is a purchase in the executor's ledger, in lamports.
type Trade struct {
	Mint     string `json:"mint"`
	BoughtAt int64  `json:"boughtAt"`
	Cost     uint64 `json:"cost"`
	ClosedAt int64  `json:"closedAt"`
	Proceeds uint64 `json:"proceeds"`
}

// pnlText sums up the trades closed in the last 24h.
func pnlText(trades []Trade, dry bool, now time.Time) string {
	closed, won, spent, back := 0, 0, 0.0, 0.0
	for _, t := range trades {
		if t.ClosedAt == 0 || now.Sub(time.Unix(t.ClosedAt, 0)) > 24*time.Hour {
			continue
		}
		closed++
		if t.Proceeds > t.Cost {
			won++
		}
		spent += float64(t.Cost) / 1e9
		back += float64(t.Proceeds) / 1e9
	}
	if closed == 0 {
		return "No trades closed in the last 24h" + modeTag(dry) + "."
	}
	return fmt.Sprintf("<b>Last 24h</b>%s\n%d closed, %d won\n<b>%+.4f SOL</b> (%s)\nBefore network fees. The full report is <code>make report</code>.",
		modeTag(dry), closed, won, back-spent, percent((back-spent)/spent))
}

// part returns percent% of a token amount, which can be larger than an int64.
func part(amount string, percent int64) string {
	n, ok := new(big.Int).SetString(strings.TrimSpace(amount), 10)
	if !ok || n.Sign() <= 0 {
		return "0"
	}
	return n.Mul(n, big.NewInt(percent)).Div(n, big.NewInt(100)).String()
}

func ratio(a, b string) float64 {
	x, err1 := strconv.ParseFloat(strings.TrimSpace(a), 64)
	y, err2 := strconv.ParseFloat(strings.TrimSpace(b), 64)
	if err1 != nil || err2 != nil || y <= 0 {
		return 0
	}
	return x / y
}

func decode[T any](payload string) (T, bool) {
	var v T
	return v, json.Unmarshal([]byte(payload), &v) == nil
}
