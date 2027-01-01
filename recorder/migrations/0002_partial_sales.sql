-- Why a trade was made: take_profit, stop_loss, breakeven, trailing_stop,
-- max_hold, manual. NULL for trades from older versions.
ALTER TABLE trades ADD COLUMN reason text;

-- A position is a BUY and every SELL of the same token until the next BUY. It
-- is closed once all that was bought is sold (0.5% is left for rounding), and
-- has no result before that.
DROP VIEW positions;
CREATE VIEW positions AS
SELECT b.stream_id,
       b.mint,
       b.dry_run,
       b.ts       AS opened_at,
       CASE WHEN c.closed THEN s.last_ts END                                       AS closed_at,
       b.in_usd   AS entry_usd,
       s.out_usd  AS exit_usd, -- received so far
       CASE WHEN c.closed THEN s.out_usd - b.in_usd END                            AS pnl_usd,
       CASE WHEN c.closed THEN (s.out_usd - b.in_usd) / nullif(b.in_usd, 0) END    AS pnl_pct,
       s.sells,
       CASE WHEN c.closed THEN 1 ELSE coalesce((s.sold / nullif(b.out_amount, 0))::float8, 0) END AS sold_pct,
       s.reason, -- of the last sale
       b.signature AS buy_signature,
       s.signature AS sell_signature
FROM trades b
CROSS JOIN LATERAL (
    SELECT min(n.ts) AS ts FROM trades n
    WHERE n.action = 'BUY' AND n.mint = b.mint AND n.dry_run = b.dry_run AND n.ts > b.ts
) next_buy
CROSS JOIN LATERAL (
    SELECT count(*) AS sells, sum(t.out_usd) AS out_usd, sum(t.in_amount) AS sold, max(t.ts) AS last_ts,
           bool_or(t.in_amount IS NULL) AS unknown_amount,
           (array_agg(t.reason    ORDER BY t.ts DESC, t.stream_id DESC))[1] AS reason,
           (array_agg(t.signature ORDER BY t.ts DESC, t.stream_id DESC))[1] AS signature
    FROM trades t
    WHERE t.action = 'SELL' AND t.mint = b.mint AND t.dry_run = b.dry_run
      AND t.ts >= b.ts AND (next_buy.ts IS NULL OR t.ts < next_buy.ts)
) s
CROSS JOIN LATERAL (
    -- a sale that doesn't say how much was sold counts as everything
    SELECT s.sells > 0 AND (s.unknown_amount OR b.out_amount IS NULL OR s.sold >= b.out_amount * 0.995) AS closed
) c
WHERE b.action = 'BUY';
