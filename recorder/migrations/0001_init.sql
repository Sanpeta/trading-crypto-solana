-- Rows copied from a Redis stream use the stream's own message id as key, so
-- storing the same message twice is harmless.

-- First time each token was seen.
CREATE TABLE tokens (
    mint       text PRIMARY KEY,
    first_seen timestamptz NOT NULL,
    source     text,
    sig        text
);

CREATE TABLE decisions (
    stream_id  text PRIMARY KEY,
    ts         timestamptz NOT NULL,
    mint       text NOT NULL,
    source     text,
    sig        text,
    pass       boolean NOT NULL,
    score      integer NOT NULL,
    blocked_by text[] NOT NULL DEFAULT '{}',
    reasons    jsonb NOT NULL,
    metrics    jsonb NOT NULL,
    -- what one token would have cost at that moment, fees and impact included
    price_usd  double precision
);
CREATE INDEX decisions_ts ON decisions (ts);
CREATE INDEX decisions_mint ON decisions (mint, ts);

-- What happened to the price of every decided token, rejected ones included.
CREATE TABLE price_checks (
    decision_id text NOT NULL REFERENCES decisions (stream_id) ON DELETE CASCADE,
    after_s     integer NOT NULL,
    mint        text NOT NULL,
    due_at      timestamptz NOT NULL,
    -- pending | ok | no_price (asked, no answer) | missed (recorder was down)
    status      text NOT NULL DEFAULT 'pending',
    attempts    integer NOT NULL DEFAULT 0,
    checked_at  timestamptz,
    price_usd   double precision,
    PRIMARY KEY (decision_id, after_s)
);
CREATE INDEX price_checks_pending ON price_checks (due_at) WHERE status = 'pending';

CREATE TABLE trades (
    stream_id   text PRIMARY KEY,
    ts          timestamptz NOT NULL,
    action      text NOT NULL,
    mint        text NOT NULL,
    in_amount   numeric,
    out_amount  numeric,
    in_usd      double precision,
    out_usd     double precision,
    signature   text,
    dry_run     boolean NOT NULL DEFAULT false,
    unconfirmed boolean NOT NULL DEFAULT false
);
CREATE INDEX trades_mint ON trades (mint, ts);

CREATE TABLE trade_errors (
    stream_id text PRIMARY KEY,
    ts        timestamptz NOT NULL,
    action    text,
    mint      text,
    stage     text,
    status    text,
    code      integer,
    error     text,
    signature text
);
CREATE INDEX trade_errors_ts ON trade_errors (ts);

-- Value of open positions over time, as seen by position-manager.
CREATE TABLE price_marks (
    mint    text NOT NULL,
    ts      timestamptz NOT NULL,
    usd     double precision NOT NULL,
    pnl_pct double precision NOT NULL,
    dry_run boolean NOT NULL,
    PRIMARY KEY (mint, ts)
);

-- A position is a BUY and the first SELL of the same token after it. Derived
-- from the trades, so it can never disagree with them.
CREATE VIEW positions AS
SELECT b.mint,
       b.dry_run,
       b.ts                  AS opened_at,
       s.ts                  AS closed_at,
       b.in_usd              AS entry_usd,
       s.out_usd             AS exit_usd,
       s.out_usd - b.in_usd  AS pnl_usd,
       (s.out_usd - b.in_usd) / nullif(b.in_usd, 0) AS pnl_pct,
       b.signature           AS buy_signature,
       s.signature           AS sell_signature
FROM trades b
LEFT JOIN LATERAL (
    SELECT * FROM trades s
    WHERE s.action = 'SELL' AND s.mint = b.mint AND s.dry_run = b.dry_run AND s.ts >= b.ts
      AND NOT EXISTS (
          SELECT 1 FROM trades n
          WHERE n.action = 'BUY' AND n.mint = b.mint AND n.dry_run = b.dry_run
            AND n.ts > b.ts AND n.ts < s.ts)
    ORDER BY s.ts LIMIT 1
) s ON true
WHERE b.action = 'BUY';
