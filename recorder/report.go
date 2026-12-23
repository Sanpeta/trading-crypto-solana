package main

import (
	"context"
	"fmt"
	"io"
	"text/tabwriter"
	"time"
)

// fewSamples is below which a row says more about luck than about the filter.
const fewSamples = 30

// Shared by both tables: each token once (its first decision with a price),
// and how much its price had changed at each check.
const outcomes = `
WITH first AS (
    SELECT DISTINCT ON (mint) stream_id, mint, pass, blocked_by, price_usd
    FROM decisions WHERE ts >= $1 AND price_usd > 0 ORDER BY mint, ts
), outcomes AS (
    SELECT f.*, c.after_s, c.price_usd / f.price_usd - 1 AS change
    FROM first f JOIN price_checks c ON c.decision_id = f.stream_id
    WHERE c.status = 'ok'
)`

const columns = `count(*), coalesce(percentile_cont(0.5) WITHIN GROUP (ORDER BY change), 0),
    avg((change <= -0.5)::int), avg((change >= 0.2)::int)`

// Report prints whether the filter is choosing well: what happened to the
// tokens it approved, and to the ones it rejected.
func (s *Store) Report(ctx context.Context, w io.Writer, days int) error {
	since := time.Now().AddDate(0, 0, -days)
	var total, tokens, approved, unpriced int
	if err := s.db.QueryRow(ctx, `SELECT count(*), count(DISTINCT mint), count(DISTINCT mint) FILTER (WHERE pass),
		count(*) FILTER (WHERE price_usd IS NULL OR price_usd <= 0) FROM decisions WHERE ts >= $1`, since).Scan(&total, &tokens, &approved, &unpriced); err != nil {
		return err
	}
	fmt.Fprintf(w, "Filter report, last %d days\n\n", days)
	if total == 0 {
		fmt.Fprintln(w, "No decisions recorded yet.")
		return nil
	}
	fmt.Fprintf(w, "Tokens analyzed: %d, approved: %d. Decisions without a quote, left out below: %d of %d.\n", tokens, approved, unpriced, total)

	table := func(title, head, query string, args ...any) error {
		rows, err := s.db.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		fmt.Fprintf(w, "\n%s\n\n", title)
		tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', tabwriter.AlignRight)
		fmt.Fprintf(tw, "%s\ttokens\tmedian change\tlost over 50%%\tgained over 20%%\t\n", head)
		empty := true
		for rows.Next() {
			var label string
			var n int
			var median, lost, gained float64
			if err := rows.Scan(&label, &n, &median, &lost, &gained); err != nil {
				return err
			}
			empty = false
			note := ""
			if n < fewSamples {
				note = "*"
			}
			fmt.Fprintf(tw, "%s\t%d%s\t%+.0f%%\t%.0f%%\t%.0f%%\t\n", label, n, note, median*100, lost*100, gained*100)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if empty {
			fmt.Fprintln(w, "  nothing to show yet: prices are checked 1m, 5m, 15m, 1h, 6h and 24h after each decision")
			return nil
		}
		return tw.Flush()
	}

	label := `CASE WHEN after_s >= 3600 THEN (after_s / 3600) || 'h' ELSE (after_s / 60) || 'm' END`
	if err := table("Price of the token after the decision", "", outcomes+`
		SELECT CASE WHEN pass THEN 'approved, ' ELSE 'rejected, ' END || `+label+`, `+columns+`
		FROM outcomes GROUP BY pass, after_s ORDER BY pass DESC, after_s`, since); err != nil {
		return err
	}
	if err := table("Rejected by a single filter: price 1h later (what that filter alone kept out)", "", outcomes+`
		SELECT blocked_by[1], `+columns+`
		FROM outcomes WHERE NOT pass AND cardinality(blocked_by) = 1 AND after_s = 3600 GROUP BY 1 ORDER BY 2 DESC, 1`, since); err != nil {
		return err
	}
	fmt.Fprintf(w, "\n* fewer than %d tokens: too few to conclude anything.\nChanges are against the quote at decision time, before the cost of selling. Past prices, not advice.\n", fewSamples)
	return nil
}
