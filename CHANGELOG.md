# Changelog

All notable changes to this project are documented here.
The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/)
and the project uses [Semantic Versioning](https://semver.org/).

## [Unreleased]

### Added
- **Profiles** (#58): `make profile NAME=moderate` changes how the whole bot
  trades. There are `conservative`, `moderate` and `aggressive`, and you can
  write your own. They are safe to share: a profile can't touch keys, wallets or
  `DRY_RUN`, nor raise your account limits. Without one, nothing changes.
- Open positions keep the exit rules they were bought with, even if the profile
  changes.
- Decisions, fills and positions carry the `profile`, and `make report` splits
  the results by it. Telegram's `/status` and the dashboard show it.
- The dashboard always shows if the bot is trading on paper, live, or not at all.

### Changed
- **A setting that makes no sense now stops the service** with an explanation,
  in risk-guard and in the exit rules. `STOP_LOSS_PCT=10` (meant as 10%) used to
  be a stop that never sold, and `0,10` silently became the default.

### Fixed
- `make setup` could show a key that was pasted very quickly.

## [0.3.0] - 2027-01-01

You can now follow the bot and give it orders from Telegram, see if it is making
money, and take profits in steps. It also checks that a token can be sold back,
and who launched it, before buying.

### Upgrading from 0.2.0
1. `git pull && make setup` creates the new `notifier/.env`; what you filled in
   is not touched. `make doctor` then says if something is missing.
2. Update all services together: `make pull up-dry`, or `make pull up` if you
   trade live. Open positions and the database are kept.
3. The filter is stricter without any change to your settings: it now rejects
   tokens that can't be sold back, have no quote, or whose creator holds more
   than 3% or launched another token in the last 24h. `0` in
   `MAX_ROUND_TRIP_LOSS` or `MAX_CREATOR_TOKENS_24H` turns that check off.
4. Trading live? The executor now closes the empty accounts of tokens it sold,
   to get their rent back (`RECLAIM_RENT=false` turns it off).
5. If you created your own views on top of `positions` in Postgres, drop them
   first: that view is replaced.

### Added
- **Telegram bot** (#64), the new `notifier` service: alerts for every trade
  with its result, buttons to buy and sell, and `/status`, `/positions`, `/pnl`,
  `/pause` and `/resume`. Only the people you list can give orders, real money
  needs a second tap, and the account limits still apply.
- **Deciding yourself**: with `AUTO_BUY=false` approved tokens are announced, not
  bought.
- Decisions carry the token's name and symbol.
- **`make setup` asks for your keys once** and puts them in every `.env` that
  needs them (#67). **`make doctor`** tests the keys, the RPC and the settings,
  and says what to fix before you start.
- **JSON Schemas** for every stream, in [`schemas/`](schemas) (#49), with real
  messages as examples. The services are tested against them.
- **risk-guard checks that a token can be sold** (#56): it quotes the sale of
  what it would buy and rejects tokens with no way out, or that lose more than
  `MAX_ROUND_TRIP_LOSS` (default 15%) on the round trip.
- **risk-guard knows who launched a Pump.fun token** (#54): it rejects creators
  who still hold more than `MAX_DEV_WALLET_PCT` (3%) of the supply, or who
  launched more than `MAX_CREATOR_TOKENS_24H` (1) tokens in a day. Most repeat
  launchers drain their tokens.
- Decisions carry `flags`, with a stable `code` and a severity (#52), plus
  `metrics.creator`, `creator_pct`, `creator_tokens_24h` and `round_trip_loss`.
- `REDIS_PASSWORD` in the root `.env` now protects Redis for every service, the
  Rust ones included (#29), and the `make` targets keep working with it.
- **Laddered take profit** (#61): `TAKE_PROFIT_LADDER=0.30:0.50,0.80:0.25`
  sells half at +30%, a quarter at +80% and lets the rest ride.
- **Breakeven stop** (#61): `BREAKEVEN_AFTER_PCT` moves the stop to zero once
  the profit has been that high.
- **Partial sells** (#60), from the signal to the account limits, the dashboard
  and the recorder. The `positions` view now adds up every sale of a position.
- Fills carry a `reason`, and the recorder keeps it.
- **Trading report** (#62): `make report` now starts with the result of the
  closed positions after network costs, paper and live apart, by exit reason
  and by source. `recorder report -json` is for other programs.
- **Rent comes back** (live only): after selling all of a token, the executor
  closes its empty account and recovers about 0.0008 SOL, 8% of a 0.01 SOL
  trade. `RECLAIM_RENT=false` turns it off.

### Changed
- A SELL that failed is retried after 2s (then 4, 8…) instead of 30s. A stop
  loss can't wait.
- Executor and position-manager messages are in English (#33).
- Analyzing a token takes about a second, half of what the same checks took one
  after the other.
- The dev wallet limit now rejects the token. It only cost points before, never
  enough to matter.
- A token without a Jupiter quote is rejected (`no_quote`) instead of losing 10
  points. Rate limits and timeouts are retried first.
- risk-guard messages are in English.
- risk-guard publishes BUY signals as JSON instead of a bare mint. The executor
  has always accepted both.

### Fixed
- The executor refused every order that needs another signature besides ours:
  the ones where Jupiter pays the fee, or a market maker takes part. A wallet
  with almost no SOL left could not sell.
- After switching between paper and live with positions open, the executor tried
  to sell paper positions for real, and closed real ones only on paper.
- When Jupiter's `/execute` didn't answer, the executor gave up on a trade that
  may have gone through, leaving tokens with no stop loss. It now looks for the
  transaction on-chain. (Trades where Jupiter pays the fee are the exception.)
- A late retry can no longer sell the same position twice.
- position-manager reports tokens it can't price, instead of staying silent
  while they have no stop loss.
- RPC errors no longer make a token vanish without a decision: reads are
  retried, and if they keep failing it is rejected with `analysis_failed`.

## [0.2.0] - 2026-12-23

The bot now sees where tokens really launch, can't spend more than you allow,
and records everything so you can tell whether its filter is right.

### Upgrading from 0.1.0
1. `git pull && make setup` creates the new `recorder/.env`; your other `.env`
   files are not touched.
2. To follow Pump.fun, set `SCANNER_SOURCES=pumpswap,raydium_v4` in
   `solana-scanner/.env` and `ALLOW_TOKEN_2022=safe` in `risk-guard/.env`.
   Without both, the bot keeps watching only Raydium V4, about one pool a day.
3. Trading live? Check the new account limits below: they are on by default.
4. Update all services together (`make pull up`). They now talk over Redis
   Streams, which 0.1.0 services don't read. Scripts that used `PUBLISH` to
   send a signal must use `XADD`.

### Changed
- **Account limits are on by default** (#47): 5 open positions, 1 SOL spent and
  0.1 SOL lost per 24h. If you trade larger amounts, raise them in
  `solana-executor/.env`; `0` turns one off.
- **`MIN_LIQUIDITY_SOL`** (risk-guard, default 20): tokens whose launch pool
  holds less SOL, or can't be measured, are rejected.
- SELLs are no longer aborted by price impact: a stop loss could never leave a
  collapsing token. `MAX_SELL_PRICE_IMPACT_PCT` brings a limit back.
- risk-guard reads the chain at `confirmed` instead of `finalized`, about 13s
  fresher.
- **Redis Streams** replace Pub/Sub between services (#32): one consumer group
  per service, acknowledgement after processing, pending messages re-delivered
  after a crash. Messages are still mirrored to Pub/Sub (`PUBSUB_MIRROR`).
  Inject by hand with `XADD <stream> '*' data '<json>'`.
- The dashboard replays recent history from the streams after a restart.

### Added
- **recorder** (#46): keeps every signal, decision, trade, error and position
  value in Postgres, across restarts and outages. It also saves the price of
  every analyzed token, rejected ones included, up to 24h later.
  `make report` uses that to show whether the risk filter is choosing well;
  `make psql` opens the database.
- Decisions carry `blocked_by` (stable filter names) and `metrics.price_usd`.
- Kill switch: `make pause` / `make resume`, shown on the dashboard.
- **Pump.fun graduations (PumpSwap)** as a scanner source (#31), 30 to 50
  new tokens an hour against one a day on Raydium V4. Turn it on with
  `SCANNER_SOURCES=pumpswap,raydium_v4`; without the variable nothing changes.
  Pools not created by Pump.fun, or priced in a fake "SOL", are ignored.
- risk-guard understands graduated tokens: their pool is not counted as a
  whale, and their burned LP counts as locked.
- `ALLOW_TOKEN_2022=safe`: accept Token-2022 mints whose extensions are all
  harmless. Needed for Pump.fun tokens; `true` and `false` work as before.
- Decisions carry `source` and `metrics.token_extensions`.
- **On-chain confirmation** (#45): in live mode a fill is only recorded after
  the transaction is confirmed on your RPC, using the token amount that really
  moved. Failed or dropped transactions go to `trade_errors`
  (`stage: "confirm"`). If the RPC can't answer within
  `CONFIRM_TIMEOUT_SECONDS` (default 90), the fill is kept and marked
  `unconfirmed`, so the position still has a stop loss.
- `MAX_SIGNAL_AGE_SECONDS` (executor, default 30): stale trade signals are
  never executed after downtime; they go to `trade_errors` with `stage: "stale"`.

### Fixed
- The scanner published the wrong mint (the pool's LP token) for about 1 in 5
  new pools, and silently lost pools whose transaction wasn't readable on the
  first try (#24). Replaying 54 real pool creations: 30 correct before, 54 now.
  It also no longer blocks the async runtime on RPC calls and skips failed
  transactions.
- scanner and risk-guard can read version 1 transactions.
- position-manager no longer sends a SELL on every tick while waiting for the
  fill: one SELL per `SELL_RETRY_SECONDS` (default 30), with the pending state
  persisted across restarts (#23).

### Security
- docker compose no longer publishes the Redis port. It was open to the whole
  local network, and anyone who can publish to it can make the executor trade.
  To run a service outside Docker, add `docker-compose.dev.yml`.
- API keys are scrubbed from executor RPC errors before they are logged or
  published to `trade_errors`.
- API keys are scrubbed from risk-guard and scanner error logs (RPC client
  errors used to print the full RPC URL, including the key).

## [0.1.0] - 2026-12-04

First public release.

### Added
- **Pipeline**: `solana-scanner` (Raydium V4 pool listener, Rust), `risk-guard`
  (on-chain risk scoring + Jupiter Ultra quote, Rust), `solana-executor`
  (Jupiter Ultra order/sign/execute, Go) and `position-manager`
  (TP / SL / trailing / max-hold, Go), wired through Redis.
- **Paper trading**: `DRY_RUN=true` simulates fills from real quotes and never signs
  or sends a transaction; it is the default in the `.env.example` templates (#26).
- **Live dashboard**: read-only web UI on `127.0.0.1:8080` with open positions
  (live PnL), risk decisions and trades over SSE, plus `scripts/demo-events.sh`.
- **`trade_errors` channel**: failed or aborted trades (order, price impact,
  sign, execute) are published there.
- Prebuilt multi-arch (amd64 / arm64) images on GHCR, published on every tag.
- `Makefile`, `docker-compose.dry-run.yml`, CI (Go, Rust, gitleaks, compose),
  dependabot, issue / PR templates, EN + pt-BR docs.

### Fixed
- A swap that failed on-chain was recorded as a fill and opened a phantom
  position (#22).
- The AMM pool vault was counted in the top-10 holder concentration, so the
  risk-guard rejected almost every new token (#25). The excluded share is
  reported as `metrics.pool_pct`.
- Jupiter Ultra `priceImpact` is a percentage, but it was compared with
  fractional limits, so `MAX_PRICE_IMPACT_PCT=0.25` meant 0.25% and most trades
  were aborted. Both services now read `priceImpactPct` (#44).
- The risk-guard kept failing its liquidity check when the taker wallet had
  insufficient funds; it now uses the quote Ultra still returns (#44).

[Unreleased]: https://github.com/Sanpeta/trading-crypto-solana/compare/v0.3.0...HEAD
[0.3.0]: https://github.com/Sanpeta/trading-crypto-solana/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/Sanpeta/trading-crypto-solana/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/Sanpeta/trading-crypto-solana/releases/tag/v0.1.0
