package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"text/tabwriter"
	"time"
)

// defaultCosts is what the quotes leave out, in SOL per position: the network
// fees of buying, selling and closing the token account. Measured in January
// 2027 as about 0.0000065 per transaction.
const defaultCosts = 0.00002

// ClosedPosition is a position that was entirely sold.
type ClosedPosition struct {
	Mint     string
	Source   string // where the scanner found the token
	Reason   string // of the last sale
	Profile  string // it was bought under, "no profile" for none
	Opened   time.Time
	Closed   time.Time
	EntryUsd float64
	PnlUsd   float64 // before costs
	SolUsd   float64 // price of SOL when it was bought, 0 = unknown
}

// Performance sums up a group of closed positions. Money is in USD, and
// percentages are fractions of what each position cost.
type Performance struct {
	Positions   int     `json:"positions"`
	WinRate     float64 `json:"winRate"` // share that ended above zero, after costs
	PnlUsd      float64 `json:"pnlUsd"`  // after costs
	CostsUsd    float64 `json:"costsUsd"`
	MeanPct     float64 `json:"meanPct"`
	MedianPct   float64 `json:"medianPct"`
	BestPct     float64 `json:"bestPct"`
	WorstPct    float64 `json:"worstPct"`
	DrawdownUsd float64 `json:"drawdownUsd"` // deepest fall of the running total from its highest point
	HoldSeconds float64 `json:"holdSeconds"` // mean
}

// perform computes the performance of positions in any order.
func perform(positions []ClosedPosition, costsSol float64) Performance {
	p := Performance{Positions: len(positions)}
	if len(positions) == 0 {
		return p
	}
	positions = slices.Clone(positions)
	sort.SliceStable(positions, func(i, j int) bool { return positions[i].Closed.Before(positions[j].Closed) })

	var pcts []float64
	wins, total, peak := 0, 0.0, 0.0
	for _, c := range positions {
		costs := costsSol * c.SolUsd
		pnl := c.PnlUsd - costs
		if pnl > 0 {
			wins++
		}
		total += pnl
		peak = max(peak, total)
		p.DrawdownUsd = max(p.DrawdownUsd, peak-total)
		p.CostsUsd += costs
		p.HoldSeconds += c.Closed.Sub(c.Opened).Seconds()
		pct := pnl / c.EntryUsd
		p.MeanPct += pct
		pcts = append(pcts, pct)
	}
	n := float64(len(positions))
	p.WinRate, p.PnlUsd = float64(wins)/n, total
	p.MeanPct /= n
	p.HoldSeconds /= n
	slices.Sort(pcts)
	p.WorstPct, p.BestPct = pcts[0], pcts[len(pcts)-1]
	mid := len(pcts) / 2
	p.MedianPct = pcts[mid]
	if len(pcts)%2 == 0 {
		p.MedianPct = (pcts[mid-1] + pcts[mid]) / 2
	}
	return p
}

// Results is the performance of one kind of trading, paper or live.
type Results struct {
	Performance
	Open     int                    `json:"open"` // not sold yet, or only in part
	ByReason map[string]Performance `json:"byReason"`
	BySource map[string]Performance `json:"bySource"`
	// ByProfile groups by the profile each position was bought under.
	ByProfile map[string]Performance `json:"byProfile"`
}

// Results reads the positions closed since a moment.
func (s *Store) Results(ctx context.Context, since time.Time, dryRun bool, costsSol float64) (Results, error) {
	var r Results
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM positions WHERE closed_at IS NULL AND dry_run = $1 AND opened_at >= $2`,
		dryRun, since).Scan(&r.Open); err != nil {
		return r, err
	}
	// BUYs are paid in SOL, so what was paid in both tells the price of SOL.
	rows, err := s.db.Query(ctx, `
		SELECT p.mint, coalesce(d.source, 'unknown'), coalesce(p.reason, 'unknown'), coalesce(p.profile, 'no profile'), p.opened_at, p.closed_at, p.entry_usd, p.pnl_usd,
		       coalesce((p.entry_usd / nullif(t.in_amount, 0) * 1e9)::float8, 0)
		FROM positions p
		JOIN trades t ON t.stream_id = p.stream_id
		LEFT JOIN LATERAL (SELECT source FROM decisions d WHERE d.mint = p.mint AND d.ts <= p.opened_at ORDER BY d.ts DESC LIMIT 1) d ON true
		WHERE p.closed_at >= $1 AND p.dry_run = $2 AND p.entry_usd > 0
		ORDER BY p.closed_at`, since, dryRun)
	if err != nil {
		return r, err
	}
	defer rows.Close()
	var all []ClosedPosition
	reasons, sources, profiles := map[string][]ClosedPosition{}, map[string][]ClosedPosition{}, map[string][]ClosedPosition{}
	for rows.Next() {
		var c ClosedPosition
		if err := rows.Scan(&c.Mint, &c.Source, &c.Reason, &c.Profile, &c.Opened, &c.Closed, &c.EntryUsd, &c.PnlUsd, &c.SolUsd); err != nil {
			return r, err
		}
		all = append(all, c)
		reasons[c.Reason] = append(reasons[c.Reason], c)
		sources[c.Source] = append(sources[c.Source], c)
		profiles[c.Profile] = append(profiles[c.Profile], c)
	}
	r.Performance = perform(all, costsSol)
	group := func(by map[string][]ClosedPosition) map[string]Performance {
		out := map[string]Performance{}
		for name, positions := range by {
			out[name] = perform(positions, costsSol)
		}
		return out
	}
	r.ByReason, r.BySource, r.ByProfile = group(reasons), group(sources), group(profiles)
	return r, rows.Err()
}

// TradingReport prints how the trades went. Paper and live are never mixed.
func (s *Store) TradingReport(ctx context.Context, w io.Writer, days int, costsSol float64) error {
	since := time.Now().AddDate(0, 0, -days)
	fmt.Fprintf(w, "Trading results, last %d days\n", days)
	shown := false
	for _, mode := range []struct {
		name string
		dry  bool
	}{{"PAPER (simulated)", true}, {"LIVE (real money)", false}} {
		r, err := s.Results(ctx, since, mode.dry, costsSol)
		if err != nil {
			return err
		}
		if r.Positions == 0 && r.Open == 0 {
			continue
		}
		shown = true
		r.print(w, mode.name)
	}
	if !shown {
		fmt.Fprintln(w, "\nNo trades recorded yet.")
		return nil
	}
	fmt.Fprintf(w, "\nAfter %s SOL of network costs per position. Paper trades fill at the quoted price;\nreal ones can do worse when the price moves fast.\n", strconv.FormatFloat(costsSol, 'f', -1, 64))
	return nil
}

func (r Results) print(w io.Writer, name string) {
	fmt.Fprintf(w, "\n%s: %d closed, %d open\n", name, r.Positions, r.Open)
	if r.Positions == 0 {
		return
	}
	pct := func(v float64) string { return fmt.Sprintf("%+.1f%%", v*100) }
	fmt.Fprintf(w, "  result      %+.2f USD, costs included (%.2f)\n", r.PnlUsd, r.CostsUsd)
	fmt.Fprintf(w, "  won         %.0f%%\n", r.WinRate*100)
	fmt.Fprintf(w, "  per trade   mean %s, median %s, best %s, worst %s\n", pct(r.MeanPct), pct(r.MedianPct), pct(r.BestPct), pct(r.WorstPct))
	fmt.Fprintf(w, "  drawdown    %.2f USD\n", r.DrawdownUsd)
	fmt.Fprintf(w, "  held for    %v on average\n\n", time.Duration(r.HoldSeconds*float64(time.Second)).Round(time.Second))

	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "\ttrades\twon\tresult\tmedian\t")
	table := func(groups map[string]Performance) {
		names := make([]string, 0, len(groups))
		for name := range groups {
			names = append(names, name)
		}
		sort.Slice(names, func(i, j int) bool {
			a, b := groups[names[i]], groups[names[j]]
			return a.Positions > b.Positions || (a.Positions == b.Positions && names[i] < names[j])
		})
		for _, name := range names {
			g, note := groups[name], ""
			if g.Positions < fewSamples {
				note = "*"
			}
			fmt.Fprintf(tw, "%s\t%d%s\t%.0f%%\t%+.2f USD\t%s\t\n", name, g.Positions, note, g.WinRate*100, g.PnlUsd, pct(g.MedianPct))
		}
	}
	if _, only := r.ByProfile["no profile"]; !only || len(r.ByProfile) > 1 {
		table(r.ByProfile)
	}
	table(r.ByReason)
	table(r.BySource)
	_ = tw.Flush()
	if r.Positions < fewSamples {
		fmt.Fprintf(w, "\n* fewer than %d trades: this says more about luck than about the strategy.\n", fewSamples)
	}
}

// WriteJSON prints the trading results for other programs.
func (s *Store) WriteJSON(ctx context.Context, w io.Writer, days int, costsSol float64) error {
	since := time.Now().AddDate(0, 0, -days)
	paper, err := s.Results(ctx, since, true, costsSol)
	if err != nil {
		return err
	}
	live, err := s.Results(ctx, since, false, costsSol)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(map[string]any{"days": days, "costsSol": costsSol, "paper": paper, "live": live})
}
