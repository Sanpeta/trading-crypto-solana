<div align="center">

# ⚡ trading-crypto-solana

**An open-source, event-driven memecoin trading pipeline for Solana — written in Rust 🦀 and Go 🐹.**

Detect new pools in real time → run on-chain risk checks → execute through Jupiter Ultra → manage exits with TP / SL / trailing stop.

[![CI](https://github.com/Sanpeta/trading-crypto-solana/actions/workflows/ci.yml/badge.svg)](https://github.com/Sanpeta/trading-crypto-solana/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/Sanpeta/trading-crypto-solana?sort=semver)](https://github.com/Sanpeta/trading-crypto-solana/releases)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)
![Rust](https://img.shields.io/badge/Rust-2021%2F2024-orange?logo=rust)
![Go](https://img.shields.io/badge/Go-1.22%2B-00ADD8?logo=go)
![Solana](https://img.shields.io/badge/Solana-mainnet-9945FF?logo=solana)
![Redis](https://img.shields.io/badge/Redis-Pub%2FSub-DC382D?logo=redis)
[![PRs Welcome](https://img.shields.io/badge/PRs-welcome-brightgreen.svg)](CONTRIBUTING.md)

[English](README.md) · [Português (BR)](README.pt-BR.md)

</div>

<p align="center"><img src="docs/assets/dashboard.png" alt="Live dashboard: open positions with PnL, risk decisions and trades" width="900"></p>

---

> [!WARNING]
> **This software trades real money on mainnet.** Memecoins are extremely risky, most of them go to zero,
> and no automated check can detect every rug pull. This project is provided for **educational and research purposes**,
> with **no warranty** (see [LICENSE](LICENSE)). It is **not financial advice**.
> Always use a **dedicated hot wallet** holding only an amount you are willing to lose.

---

## 📚 Table of contents

- [Why this project?](#-why-this-project)
- [Features](#-features)
- [Architecture](#-architecture)
- [Services](#-services)
- [Message contracts (Redis)](#-message-contracts-redis)
- [Risk engine](#-risk-engine)
- [Exit strategy](#-exit-strategy)
- [Profiles](#-profiles)
- [Telegram](#-telegram)
- [Quick start](#-quick-start)
- [Paper trading (DRY_RUN)](#-paper-trading-dry_run)
- [Configuration reference](#-configuration-reference)
- [Running without Docker](#-running-without-docker)
- [Security](#-security)
- [Known limitations](#-known-limitations)
- [Roadmap](#-roadmap)
- [Project structure](#-project-structure)
- [Contributing](#-contributing)
- [License](#-license)

---

## 💡 Why this project?

Most Solana trading bots are either closed-source, paid Telegram bots that hold your keys, or a single
1 000-line script that is impossible to audit. This repository takes a different approach:

- **Small, single-purpose services** — each one fits in a single file you can read in minutes.
- **Self-custody** — your private key never leaves your machine; only the executor sees it.
- **Glass-box decisions** — every approve/reject is published with a score, reasons and metrics.
- **Polyglot by design** — Rust where latency and Solana SDK support matter, Go where simplicity matters.
- **Pluggable** — services only talk through Redis channels, so you can swap or add one in any language.

## ✨ Features

| | |
|---|---|
| 🔭 **Real-time discovery** | WebSocket `logsSubscribe` on Pump.fun graduations (PumpSwap) and new Raydium AMM V4 pools, choose with `SCANNER_SOURCES` |
| 🛡️ **On-chain risk checks** | Mint/freeze authority, dangerous Token-2022 extensions, top-10 concentration, LP burn %, and who launched the token: how much they hold and how many others they launched |
| 💧 **Liquidity check** | SOL in the pool, and real Jupiter quotes for *your* trade size, both ways: a token you can't sell back is rejected |
| 📝 **Auditable decisions** | Every decision (score + reasons + metrics) published to `trade_decisions` |
| 🚀 **Execution via Jupiter Ultra** | `/order` → local signing → `/execute` (MEV protection, auto slippage & priority fees) |
| 🧪 **Paper trading** | `DRY_RUN=true` (the default in the templates): real quotes, simulated fills, **nothing is signed** |
| 🎛 **Profiles** | `conservative`, `moderate`, `aggressive` or your own: one setting changes what it buys, how much and when it sells |
| 📈 **Position management** | Take profit (all at once or in steps), stop loss, breakeven and trailing stops, max hold time |
| 📊 **Live dashboard** | Read-only web UI at `localhost:8080`: open positions with live PnL, every risk decision and trade, streamed over SSE |
| 💬 **Telegram** | Alerts for every trade, buttons to buy and sell, and commands like `/pause`. Only the people you list can give orders |
| 📼 **Permanent record** | Every signal, decision and trade in Postgres. `make report` shows your results, and what happened to approved **and** rejected tokens |
| ♻️ **Crash-safe state** | Open positions persisted in Redis (`positions`, `pos:<mint>`) and reloaded on restart |
| 🐳 **One command to run** | `docker compose up` — Redis, Postgres and 7 services |

## 🏗 Architecture

```mermaid
flowchart LR
    RPC[(Solana RPC<br/>HTTP + WSS)]
    JUP[(Jupiter<br/>Ultra API)]

    subgraph pipeline [" "]
      direction LR
      S["🔭 solana-scanner<br/><sub>Rust</sub>"]
      R["🛡️ risk-guard<br/><sub>Rust</sub>"]
      E["🚀 solana-executor<br/><sub>Go</sub>"]
      P["📈 position-manager<br/><sub>Go</sub>"]
    end

    RPC -- logsSubscribe --> S
    S -- trade_signal_raw --> R
    R -- "trade_signal (BUY)" --> E
    X["📼 recorder<br/><sub>Go · read-only</sub>"] --> PG[(Postgres)]
    R -. every stream .-> X
    N["💬 notifier<br/><sub>Go · Telegram</sub>"] -- "trade_signal (your taps)" --> E
    R -. trade_decisions .-> N
    E -. "trade_fills / trade_errors" .-> N
    R -. trade_decisions .-> D["📊 dashboard<br/><sub>Go · read-only</sub>"]
    E -. "trade_fills / trade_errors" .-> D
    E -- trade_fills --> P
    P -- "trade_signal (SELL)" --> E

    R <-- quotes --> JUP
    E <-- "order / execute" --> JUP
    P <-- quotes --> JUP
    R <-- account data --> RPC
```

All arrows between services are **Redis Streams** with one consumer group per service: a message published
while a service is down (or crashes mid-processing) is delivered when it comes back. Every message is also
mirrored to a Pub/Sub channel of the same name, so `redis-cli SUBSCRIBE` keeps working. Redis is the only shared
dependency.

To inject a message by hand: `XADD <stream> '*' data '<json>'`. The executor drops trade signals older than
`MAX_SIGNAL_AGE_SECONDS` (default 30), so a stale BUY is never replayed after downtime.

**Lifecycle of a trade**

1. `solana-scanner` sees a Pump.fun graduation or a new Raydium V4 pool → fetches the tx → publishes the new mint to `trade_signal_raw`.
2. `risk-guard` reads the mint account, holders, LP and a Jupiter quote → scores it → publishes **PASS** to `trade_signal` or **REJECT** to `trade_reject` (and always to `trade_decisions`).
3. `solana-executor` receives the BUY → gets an Ultra order → signs it locally → executes → waits for the on-chain confirmation → publishes a **fill** to `trade_fills`.
4. `position-manager` opens a position from the fill → re-quotes it every `CHECK_INTERVAL_SECONDS` → when an exit rule triggers it publishes a **SELL** to `trade_signal`.
5. The executor sells → publishes a SELL fill → the position is closed and removed from Redis.

## 🧩 Services

| Service | Lang | Consumes | Produces | Needs private key? |
|---|---|---|---|---|
| [`solana-scanner`](solana-scanner/src/main.rs) | Rust | Solana WSS logs | `trade_signal_raw` | ❌ |
| [`risk-guard`](risk-guard/src/main.rs) | Rust | `trade_signal_raw` | `trade_signal`, `trade_reject`, `trade_decisions` | ❌ |
| [`solana-executor`](solana-executor/main.go) | Go | `trade_signal` | `trade_fills`, `trade_errors` | ✅ **only this one** |
| [`position-manager`](position-manager/main.go) | Go | `trade_fills` | `trade_signal` (SELL) | ❌ |
| [`dashboard`](dashboard/main.go) | Go | `trade_decisions`, `trade_fills`, `trade_errors`, `pos:*` | web UI on `127.0.0.1:8080` | ❌ |
| [`recorder`](recorder/main.go) | Go | every stream, `pos:*` | Postgres | ❌ |
| [`notifier`](notifier/main.go) | Go | `trade_decisions`, `trade_fills`, `trade_errors`, `pos:*` | Telegram, `trade_signal` (your taps) | ❌ |

## 📨 Message contracts (Redis)

Every stream has a [JSON Schema](schemas), and CI checks that the services follow it.

<details open>
<summary><b><code>trade_signal_raw</code></b> — scanner → risk-guard</summary>

```json
{ "mint": "<TOKEN_MINT>", "sig": "<POOL_INIT_TX_SIGNATURE>", "source": "pumpswap_create_pool", "ts": 1767225600 }
```

A plain string containing only the mint is also accepted.
</details>

<details>
<summary><b><code>trade_signal</code></b> — risk-guard / position-manager → executor</summary>

```jsonc
// BUY (a plain string with only the mint is accepted too)
{ "action": "BUY", "mint": "<TOKEN_MINT>", "source": "risk-guard" }

// SELL — amount is in token base units (required), all of it or a part
// Optional: reason is copied to the fill; an id is never sold twice; dryRun says if the position is a paper one
{ "action": "SELL", "mint": "<TOKEN_MINT>", "amount": "813498", "reason": "take_profit",
  "id": "<TOKEN_MINT>:1767225601:813498", "dryRun": false }
```
</details>

<details>
<summary><b><code>trade_fills</code></b> — executor → position-manager</summary>

```json
{
  "action": "BUY",
  "mint": "<TOKEN_MINT>",
  "inAmount": "9998000",
  "outAmount": "813498",
  "inUsdValue": 1.92,
  "outUsdValue": 1.90,
  "signature": "<TX_SIGNATURE>",
  "ts": 1767225601,
  "dryRun": false,
  "reason": "take_profit",
  "profile": "moderate"
}
```
</details>

<details>
<summary><b><code>trade_errors</code></b> — executor → dashboards / alerts</summary>

Published when a trade does **not** go through (quote failed, price impact too high, signing failed, or the
swap failed on-chain). A failed trade never produces a fill.

```json
{ "action": "BUY", "mint": "<TOKEN_MINT>", "stage": "execute", "status": "Failed", "code": -1, "error": "...", "signature": "<TX_SIGNATURE>", "ts": 1767225601 }
```

`stage` is one of `guard` (an account limit, named in `status`), `mode` (a real position while in `DRY_RUN`), `order`, `price_impact`, `sign`, `execute`, `confirm`, `stale`.

**On-chain confirmation** (`stage: "confirm"`): after Ultra accepts a trade, the executor checks it on your own RPC.

| `status` | Meaning | Fill published? |
|---|---|---|
| — (no error) | Confirmed; token amounts come from the real balance change | ✅ |
| `failed` | The transaction landed with an error | ❌ |
| `dropped` | Never landed within `CONFIRM_TIMEOUT_SECONDS` | ❌ |
| `unknown` | The RPC was down or lagging, so nobody can tell | ⚠️ yes, with `"unconfirmed": true` |

`unknown` still produces a fill on purpose: Ultra reported success, so the tokens are most likely in the wallet,
and without a fill they would sit there with no stop loss.
</details>

<details>
<summary><b><code>trade_decisions</code> / <code>trade_reject</code></b> — risk-guard audit trail</summary>

```json
{
  "mint": "<TOKEN_MINT>",
  "sig": "<POOL_INIT_TX_SIGNATURE>",
  "source": "pumpswap_create_pool",
  "pass": false,
  "auto_buy": true,
  "profile": "moderate",
  "score": -32,
  "blocked_by": ["top10"],
  "flags": [{ "code": "top10", "severity": "critical", "message": "Top 10 holders have 62.10% > 35.00%" }],
  "reasons": ["Top 10 holders have 62.10% > 35.00%"],
  "metrics": {
    "name": "<TOKEN_NAME>",
    "symbol": "<SYMBOL>",
    "token_program": "TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA",
    "mint_authority": null,
    "freeze_authority": null,
    "supply_raw": "1000000000000000",
    "decimals": 6,
    "top10_pct": 0.621,
    "pool_pct": 0.18,
    "creator": "<CREATOR_WALLET>",
    "creator_pct": 0.007,
    "creator_tokens_24h": 1,
    "dev_wallet_pct": null,
    "price_usd": 0.0000198,
    "ultra_price_impact": 0.04,
    "ultra_slippage_bps": 300,
    "ultra_fees_sol": { "signature": 0.000005, "priority": 0.0001, "rent": 0.002, "est_total_in_plus_fees": 0.012105 },
    "round_trip_loss": 0.027,
    "liquidity_sol": 68.4,
    "lp_mint_guess": "<LP_MINT>",
    "lp_locked_pct": 0.99
  }
}
```

`flags` lists everything the analysis noticed. `severity` is `critical` (rejects the token), `warn` (costs points) or
`info`. Flag codes are stable, messages are not: match on `code`.
</details>

**Redis keys** (position-manager): `positions` (set of open mints) and `pos:<mint>` (hash: `initialAmount`, `amount` left, `entryUsd`
of what is left, `realizedUsd` from partial sales, `entryTs`, `peakPnlPct`, `lastUsd`, `lastPnlPct`, `lastTs`, `dryRun`).

## 🛡 Risk engine

`risk-guard` takes about a second per token. It starts each mint at score `0` and applies:

| Check | Pass | Fail | Hard fail? |
|---|---:|---:|:---:|
| Mint owner is SPL Token / Token-2022 | — | −50 (stops) | ✅ |
| Token-2022 allowed by `ALLOW_TOKEN_2022` ² | +2 | −40 | ✅ |
| `mintAuthority` revoked | +10 | −80 | ✅ |
| `freezeAuthority` revoked | +8 | −60 | ✅ |
| Supply > 0 | — | −30 | |
| Top-10 holders ≤ `MAX_TOP10_PCT` ¹ | +10 | −50 | ✅ |
| Creator holds ≤ `MAX_DEV_WALLET_PCT` of the supply ⁴ | +3 | −25 | ✅ |
| Creator launched ≤ `MAX_CREATOR_TOKENS_24H` tokens in 24h ⁴ | — | −25 | ✅ |
| Ultra price impact ≤ `MAX_PRICE_IMPACT` | +8 | −35 | ✅ |
| SOL in the launch pool ≥ `MIN_LIQUIDITY_SOL` ³ | +5 | −40 | ✅ |
| Jupiter quotes a BUY and a SELL | — | −10 | ✅ |
| Buying and selling right back loses ≤ `MAX_ROUND_TRIP_LOSS` ⁵ | +5 | −50 | ✅ |
| LP burned (incinerator) ≥ `MIN_LP_LOCKED_PCT` | +10 | −5 (or −40 if `REQUIRE_LP_LOCKED`) | if required |

¹ Token accounts owned by liquidity, not by people, are **excluded** from the top-10: the Raydium AMM V4
authority (pool vaults), the token's Pump.fun graduation pool and the incinerator, plus any owner listed in
`EXCLUDED_HOLDER_OWNERS`. Their combined share is reported as `metrics.pool_pct`. Other PumpSwap pools are **not**
excluded: a creator can open one, park half the supply there and withdraw it later.

² Every current Pump.fun token is a Token-2022 mint, so `false` rejects all of them. `safe` accepts a mint only when
all its extensions are descriptive (metadata, groups). Anything else is rejected, including extension types this
version doesn't know: transfer fees and hooks, permanent delegates, pausable mints… The list is in
`metrics.token_extensions`.

³ Read from the pool's SOL vault, for Pump.fun graduations and Raydium V4 pools priced in SOL. Liquidity that can't be
measured counts as insufficient. Of 44 graduations sampled, 18 had under 2 SOL left right after graduating; the other
26 had more than 20.

⁴ Pump.fun tokens only: the creator is recorded in the graduation pool. Launches are counted by your own bot, so the
count starts when it does. In 180 graduations over 8.6 hours (January 2027), 28 of the 33 tokens from creators with more
than one launch ended below 2 SOL of liquidity, against 78 of the 147 others.

⁵ The tokens from the BUY quote are quoted back as a SELL. Healthy pools lose 1 to 3% to fees and impact, drained ones
lost 15 to 99%. A token that Jupiter can't sell at all is rejected too. A quote is not a real sale, so this can't catch
a token that blocks transfers only for some wallets; the authority and Token-2022 checks cover the known ways to do it.

For graduated tokens the LP check passes: Pump.fun burns the pool's LP tokens at graduation.

A token that can't be read after several tries is rejected with `analysis_failed`, so every token gets a decision.

A mint is **approved** when there is **no hard fail** and the **score ≥ 0**. A per-mint cooldown
(`MINT_COOLDOWN_SECS`) prevents re-analyzing the same token.

### Is it making money?

`make report` (or `make report DAYS=30`) starts with how the trades went, paper and live apart, in total and split by
profile, exit reason and source. `docker exec recorder recorder report -json` gives the same to other programs.

| Number | Meaning |
|---|---|
| result | Sum of what each closed position returned minus what it cost, after network costs |
| won | Share of closed positions that ended above zero, after costs |
| per trade | Mean, median, best and worst result, as a share of what the position cost |
| drawdown | Deepest fall of the running total from its highest point |
| held for | Mean time from the BUY to the last SELL |

Positions still open, or sold only in part, are counted but have no result yet. Jupiter's quotes include swap fees and
price impact but not network costs, so 0.00002 SOL per position is taken off (`-costs` changes it). Paper trades fill at
the quoted price, and real ones can do worse when the price moves fast: **expect live results below paper results.**

### Is the filter right?

The `recorder` keeps following every analyzed token, **rejected ones included**, and saves its price 1m, 5m, 15m, 1h,
6h and 24h after the decision. The second half of `make report` shows:

- what happened to the tokens it approved, next to the ones it rejected;
- for tokens stopped by a **single** filter, what that filter alone kept out. If they mostly went up, it is too strict.

Look at it before changing a limit. Rows with fewer than 30 tokens are marked, because they say more about luck.

## 📉 Exit strategy

`position-manager` computes `pnl = (quote_out_usd − entry_usd) / entry_usd` every `CHECK_INTERVAL_SECONDS`
and sells when the first rule matches:

| Rule | Env | Default | Trigger |
|---|---|---|---|
| ⏳ Max hold | `MAX_HOLD_SECONDS` | `600` | position age ≥ limit |
| 🛑 Stop loss | `STOP_LOSS_PCT` | `0.10` | pnl ≤ −10% |
| ⚖️ Breakeven stop | `BREAKEVEN_AFTER_PCT` | off | peak reached this level **and** pnl is back to zero; replaces the stop loss from then on |
| ✅ Take profit | `TAKE_PROFIT_PCT` | `0.20` | pnl ≥ +20%, sells everything |
| 🪜 Laddered take profit | `TAKE_PROFIT_LADDER` | off | sells in parts; replaces the take profit |
| 📉 Trailing stop | `TRAIL_ACTIVATE_PCT` / `TRAIL_DROP_PCT` | `0.10` / `0.06` | peak ≥ +10% **and** pnl dropped ≥ 6 p.p. from peak |

With `TAKE_PROFIT_LADDER=0.30:0.50,0.80:0.25`, half is sold at +30% and another quarter at +80%. The last quarter rides
until one of the other rules sells it. The shares are of the amount originally bought.

After a partial sale, `entry_usd` is the cost of what is left, so `pnl` keeps its meaning. Every fill carries a `reason`
(`max_hold`, `stop_loss`, `breakeven`, `take_profit`, `trailing_stop`, or `manual` from Telegram), which the recorder keeps.

A SELL that fails is sent again after 2, 4, 8… seconds, up to `SELL_RETRY_SECONDS`. One whose result is unknown waits
the full time. Each decision to sell has an id, and the executor never carries out the same one twice.

## 🎛 Profiles

A profile decides how the whole bot trades: what it buys, how much is at stake, and when it sells.

```bash
make profile                  # the ones there are, and the one in use
make profile NAME=moderate    # choose it
make up-dry                   # apply it
```

| | `conservative` | `moderate` | `aggressive` |
|---|---|---|---|
| Each trade | 0.01 SOL | 0.02 SOL | 0.05 SOL |
| Pool must hold | 50 SOL | 20 SOL | 10 SOL |
| Top 10 holders / creator, at most | 25% / 1% | 35% / 3% | 50% / 5% |
| Open at once | 2 | 3 | 5 |
| Stops buying after losing, in 24h | 0.02 SOL | 0.05 SOL | 0.1 SOL |
| Stop loss | −8% | −12% | −25% |
| Takes profit at | +15%, +30% | +25%, +60%, rest rides | +50%, +150%, rest rides |
| Holds for, at most | 5 min | 15 min | 1 h |

**These are starting points, not proven strategies.** Run one in paper trading for a while and look at `make report`,
which splits the results by profile.

**Your own:** copy one to `profiles/mine.conf`, change it, and `make profile NAME=mine`. Git ignores it. The settings have
the same names as in the [configuration reference](#️-configuration-reference), and the ones you leave out come from the
`.env` files. After changing it, `make up-dry` (or `make up`) applies it. `make profile NAME=none` goes back to using only
the `.env` files.

Good to know:

- What is already open keeps the exit rules it was bought with.
- **Profiles from other people can't take your money.** A profile may only set the 20 settings listed in
  [`scripts/env.sh`](scripts/env.sh), and never keys, wallets, addresses or `DRY_RUN`. The services refuse to start with one
  that tries. It can still be a bad strategy.
- The limits in `solana-executor/.env` are the ceiling: a profile can make them stricter, never looser. By default they
  are the ones of `aggressive`.

## 💬 Telegram

1. Talk to [@BotFather](https://t.me/BotFather), send `/newbot`, and put the token in `notifier/.env` as `TELEGRAM_BOT_TOKEN`.
2. `docker compose up -d notifier`, then send `/start` to your bot. It answers with your chat id.
3. Put that in `TELEGRAM_CHAT_ID` and run `docker compose up -d notifier` again.

| Command | What it does |
|---|---|
| `/status` | Paper or live, paused or not, open positions, when the last token was analyzed |
| `/positions` | Every open position with its PnL, and buttons to sell half or all of it |
| `/pnl` | Result of the trades closed in the last 24 hours |
| `/pause` · `/resume` | Stop buying, buy again. Positions are still managed while paused |

**Deciding yourself:** set `AUTO_BUY=false` in `risk-guard/.env`. Approved tokens are then announced with a **Buy** button
instead of being bought. The button works for 5 minutes, because after that the analysis says little about the token.

How it is kept safe:

- Only the ids in `TELEGRAM_ALLOWED_USERS` can use commands and buttons (just you, in a private chat). In a group nobody
  can until you list them.
- With real money, every order asks for a second tap.
- Orders go through the executor like any other, so the [account limits](#account-limits) apply. The bot never sees the
  wallet key.
- Commands and taps sent while the bot was offline are ignored when it comes back, except `/pause`.
- Whoever has the bot token can read your alerts and send you messages as the bot, but can't trade: orders are only
  accepted from the ids you listed, and those come from Telegram.

## 🚀 Quick start

### Prerequisites

- [Docker](https://docs.docker.com/get-docker/) + Docker Compose v2
- A Solana RPC with WebSocket support (e.g. [Helius](https://helius.dev), Triton, QuickNode — the public RPC is too slow and rate-limited)
- A [Jupiter API key](https://portal.jup.ag)
- *Only for live trading:* a **new, dedicated** Solana wallet funded with a small amount of SOL

### 1. Clone

```bash
git clone https://github.com/Sanpeta/trading-crypto-solana.git
cd trading-crypto-solana
```

### 2. Set up and check

```bash
make setup     # creates the .env files, asks for your RPC URL and Jupiter key once, and puts them where they belong
make doctor    # tests the keys, the RPC and the settings, and says what to fix
```

Everything else has sane defaults, and the executor starts in **`DRY_RUN=true`**, so no wallet is needed yet. The
`.env` files are git-ignored and readable only by you — **never commit them**. `make setup` never changes a value that is
already there, so it is safe to run again after an update.

(Without `make`: `scripts/setup.sh` and `scripts/doctor.sh`.)

### 3. Run

Prebuilt multi-arch images (amd64 / arm64) are published to GHCR on every release, so nothing needs to compile:

```bash
make pull up-dry  # paper trading, whatever solana-executor/.env says
make logs
```

Prefer building from source? `docker compose up -d --build`. To pin a release: `TAG=0.3.0 docker compose up -d`.
`make up` follows `DRY_RUN` in `solana-executor/.env`. Run `make` to list every command.

### 4. Watch what is happening

Open the dashboard at **http://localhost:8080**. Want to see it without mainnet? Run
`docker compose up -d redis dashboard && scripts/demo-events.sh --seed-positions`
(and `scripts/demo-events.sh --clean` afterwards).

Or straight from Redis:

```bash
# every risk decision, with reasons and metrics
scripts/redis-cli.sh SUBSCRIBE trade_decisions

# executed trades / failed trades
scripts/redis-cli.sh SUBSCRIBE trade_fills trade_errors

# open positions
scripts/redis-cli.sh SMEMBERS positions
```

Stop everything with `docker compose down` (add `-v` to also wipe the Redis volume and the saved positions).

## 🧪 Paper trading (DRY_RUN)

With `DRY_RUN=true` in `solana-executor/.env` (the template default) the whole pipeline runs for real
(scanner, risk checks, Jupiter quotes, TP/SL/trailing) but the executor **never signs or sends a transaction**:

- BUY/SELL get a real Ultra quote, and the price-impact check still applies.
- The quote becomes a simulated fill with `"dryRun": true` and a `DRYRUN-…` signature.
- `position-manager` tracks the position with live PnL and logs it with a `[DRY]` prefix.
- No private key, no wallet and no RPC are needed by the executor.

You can also push a token through by hand:

```bash
# run the risk checks on any mint
scripts/redis-cli.sh XADD trade_signal_raw '*' data '{"mint":"<ANY_TOKEN_MINT>"}'
# simulate a buy
scripts/redis-cli.sh XADD trade_signal '*' data '{"action":"BUY","mint":"<ANY_TOKEN_MINT>"}'
```

### Going live

When you have watched the bot long enough: create a **dedicated hot wallet**, put its key in
`solana-executor/.env`, set `DRY_RUN=false` and restart the executor. The startup log shows
`💰 Carteira ativa: <pubkey>` instead of the `🧪 DRY_RUN` banner.

> [!CAUTION]
> With `DRY_RUN=false`, every message on `trade_signal` **places a real order**.

## ⚙️ Configuration reference

Every service reads environment variables (from its own `.env` locally, or via `env_file` in docker compose).
Full annotated templates live in each `*/.env.example`. Fractions are decimals: `0.25` = 25%. If you use a
[profile](#-profiles), its settings win over these. A value that makes no sense stops the service with an explanation.

`PROFILE` goes in the root `.env`. Outside docker compose, set it for risk-guard, solana-executor and position-manager;
`PROFILES_DIR` (default `../profiles`) says where the files are.

<details>
<summary><b>solana-scanner</b></summary>

| Variable | Required | Default | Description |
|---|:---:|---|---|
| `SOLANA_RPC_URL` | ✅ | — | HTTP RPC endpoint |
| `SOLANA_WSS_URL` | ✅ | — | WebSocket RPC endpoint |
| `REDIS_ADDR` / `REDIS_PASSWORD` / `REDIS_DB` | | `redis://localhost:6379` | Redis |
| `REDIS_CHANNEL` | | `trade_signal_raw` | Output channel |
| `SCANNER_SOURCES` | | `raydium_v4` | Comma-separated: `pumpswap`, `raydium_v4` (the template ships with both) |
| `RUST_LOG` | | — | Log level (`info` recommended) |
</details>

<details>
<summary><b>risk-guard</b></summary>

| Variable | Required | Default | Description |
|---|:---:|---|---|
| `SOLANA_RPC_URL` | ✅ | — | HTTP RPC endpoint |
| `RISK_TAKER_PUBKEY` | | — | **Public** key of the buying wallet (optional; improves the Ultra quote) |
| `JUP_API_KEY` | | — | Jupiter API key (raises the rate limit) |
| `JUP_BASE` | | `https://api.jup.ag` | Jupiter base URL |
| `REDIS_ADDR` / `REDIS_PASSWORD` / `REDIS_DB` | | `redis://localhost:6379` | Redis |
| `TRADE_SIGNAL_RAW_CHANNEL` | | `trade_signal_raw` | Input channel |
| `TRADE_SIGNAL_CHANNEL` | | `trade_signal` | Approved output |
| `TRADE_REJECT_CHANNEL` | | `trade_reject` | Rejected output |
| `TRADE_DECISIONS_CHANNEL` | | `trade_decisions` | Audit output |
| `INPUT_MINT` | | WSOL | Mint used to pay in the simulated quote |
| `AMOUNT_LAMPORTS` | | `1000000` | Simulated trade size |
| `MAX_TOP10_PCT` | | `0.35` | Max top-10 holder concentration (excluding pool vaults) |
| `EXCLUDED_HOLDER_OWNERS` | | — | Extra owners to exclude from the top-10 (comma-separated) |
| `MAX_PRICE_IMPACT` | | `0.15` | Max price impact |
| `MIN_LIQUIDITY_SOL` | | `20` | Min SOL in the token's launch pool; `0` disables |
| `AUTO_BUY` | | `true` | `false` only announces approved tokens; buying is up to you ([Telegram](#-telegram)) |
| `ALLOW_TOKEN_2022` | | `false` | `safe` accepts only harmless extensions, `true` accepts all, `false` none (the template ships with `safe`) |
| `REQUIRE_LP_LOCKED` | | `false` | Make the LP-burn check a hard fail |
| `MIN_LP_LOCKED_PCT` | | `0.95` | Min share of LP held by the incinerator |
| `MAX_ROUND_TRIP_LOSS` | | `0.15` | Max share lost by buying and selling right back; `0` disables |
| `MAX_DEV_WALLET_PCT` | | `0.03` | Max share of the supply held by the creator |
| `DEV_WALLET_PUBKEY` | | — | One more wallet to hold to that limit |
| `MAX_CREATOR_TOKENS_24H` | | `1` | Max tokens one creator may launch in 24h, this one included; `0` disables |
| `MINT_COOLDOWN_SECS` | | `600` | Ignore repeated mints for N seconds |
| `RUST_LOG` | | — | Log level |
</details>

<details>
<summary><b>solana-executor</b></summary>

| Variable | Required | Default | Description |
|---|:---:|---|---|
| `DRY_RUN` | | `false` ² | Simulate fills from quotes; never sign or send |
| `SOLANA_PRIVATE_KEY` | live | — | Base58 private key of the **hot wallet** |
| `SOLANA_RPC_URL` | live | — | HTTP RPC endpoint |
| `INPUT_MINT` | ✅ | — | Mint used to buy (WSOL) |
| `AMOUNT_LAMPORTS` | ✅ | — | Amount spent on each BUY |
| `JUP_API_KEY` | | — | Jupiter API key |
| `JUP_BASE` | | `https://api.jup.ag` | Jupiter base URL |
| `REDIS_ADDR` | | — | Redis `host:port` |
| `REDIS_PASSWORD` | | — | Redis password |
| `TRADE_SIGNAL_CHANNEL` | | `trade_signal` | Input channel (falls back to `REDIS_CHANNEL`) |
| `TRADE_FILLS_CHANNEL` | | `trade_fills` | Output channel |
| `TRADE_ERRORS_CHANNEL` | | `trade_errors` | Failed / aborted trades |
| `CONFIRM_TIMEOUT_SECONDS` | | `90` | Max wait for the on-chain confirmation of a trade |
| `RECLAIM_RENT` | | `true` | After selling all of a token, close its empty account to get the rent back (live only) |
| `MAX_OPEN_POSITIONS` | | `5` | Positions open at the same time; `0` disables |
| `MAX_DAILY_SPEND_SOL` | | `1` | SOL spent on BUYs in the last 24h; `0` disables |
| `MAX_DAILY_LOSS_SOL` | | `0.1` | Stop buying after losing this much in 24h; `0` disables |
| `MAX_PRICE_IMPACT_PCT` | | `0.25` | Abort a BUY above this impact |
| `MAX_SELL_PRICE_IMPACT_PCT` | | `1` | Abort a SELL above this impact (`1` = always sell) |
| `ULTRA_SLIPPAGE_BPS` | | auto | Manual slippage (0–10000) |
| `ULTRA_PRIORITY_FEE_LAMPORTS` | | auto | Manual priority fee |
| `ULTRA_JITO_TIP_LAMPORTS` | | — | Jito tip (≥ 1000) |
| `ULTRA_BROADCAST_FEE_TYPE` | | — | Ultra broadcast fee type |
| `ULTRA_RECEIVER` / `ULTRA_PAYER` / `ULTRA_CLOSE_AUTHORITY` | | — | Advanced Ultra params |
| `ULTRA_REFERRAL_ACCOUNT` / `ULTRA_REFERRAL_FEE` | | — | Jupiter referral |
| `ULTRA_EXCLUDE_ROUTERS` / `ULTRA_EXCLUDE_DEXES` | | — | Routing exclusions |

² `false` when unset, so existing setups keep trading; the `.env.example` template ships with `true`.
</details>

<details>
<summary><b>recorder</b></summary>

| Variable | Required | Default | Description |
|---|:---:|---|---|
| `REDIS_ADDR` / `REDIS_PASSWORD` / `REDIS_DB` | | `redis://localhost:6379` | Redis |
| `DATABASE_URL` | | — | Postgres URL. Without it, the standard `PGHOST`, `PGUSER`, `PGPASSWORD`… are used, as compose does |
| `JUP_API_KEY` / `JUP_BASE` | | — / `https://api.jup.ag` | Price lookups; they work without a key |
| `MARKS_INTERVAL_SECONDS` | | `10` | How often the value of open positions is saved |
| `POSTGRES_PASSWORD` (root `.env`) | | `solana` | Set when the database is first created |

Tables: `tokens`, `decisions`, `price_checks`, `trades`, `trade_errors`, `price_marks`, and the view `positions`
(entry, exit and PnL of each one). The schema is in [`recorder/migrations`](recorder/migrations) and is applied on start.
</details>

<details>
<summary><b>dashboard</b></summary>

| Variable | Required | Default | Description |
|---|:---:|---|---|
| `REDIS_ADDR` / `REDIS_PASSWORD` / `REDIS_DB` | | `redis://localhost:6379` | Redis |
| `TRADE_DECISIONS_CHANNEL` / `TRADE_FILLS_CHANNEL` / `TRADE_ERRORS_CHANNEL` | | defaults | Channels to display |
| `LISTEN_ADDR` | | `:8080` | HTTP address inside the container |
| `EVENT_BUFFER` | | `200` | Events replayed to a new browser tab |
| `POSITIONS_POLL_SECONDS` | | `2` | Positions refresh interval |
| `DASHBOARD_PORT` (root `.env`) | | `8080` | Host port, always bound to `127.0.0.1` |
</details>

<details>
<summary><b>position-manager</b></summary>

| Variable | Required | Default | Description |
|---|:---:|---|---|
| `REDIS_ADDR` | | `redis://redis:6379` | Redis URL or `host:port` |
| `REDIS_PASSWORD` / `REDIS_DB` | | — / `0` | Redis auth / db |
| `TRADE_FILLS_CHANNEL` | | `trade_fills` | Input channel |
| `TRADE_ERRORS_CHANNEL` | | `trade_errors` | Input channel, to retry failed SELLs soon |
| `TRADE_SIGNAL_CHANNEL` | | `trade_signal` | Output channel (SELL) |
| `JUP_API_KEY` / `JUP_BASE` | | — / `https://api.jup.ag` | Jupiter |
| `TAKER_PUBKEY` | | — | Public key of the wallet (improves quotes) |
| `OUTPUT_MINT` | | WSOL | Sell back to this mint |
| `TAKE_PROFIT_PCT` | | `0.20` | Take profit |
| `TAKE_PROFIT_LADDER` | | — | `<profit>:<share>,…`, sells in parts instead of `TAKE_PROFIT_PCT` |
| `STOP_LOSS_PCT` | | `0.10` | Stop loss |
| `BREAKEVEN_AFTER_PCT` | | `0` | Move the stop to zero once PnL has been this high (0 = disabled) |
| `MAX_HOLD_SECONDS` | | `600` | Max hold time (0 = disabled) |
| `TRAIL_ACTIVATE_PCT` | | `0.10` | Peak needed to arm the trailing stop |
| `TRAIL_DROP_PCT` | | `0.06` | Drop from peak that triggers the sell |
| `CHECK_INTERVAL_SECONDS` | | `2` | Mark-to-market interval |
| `SELL_RETRY_SECONDS` | | `30` | Longest wait before sending a SELL again |
</details>

<details>
<summary><b>notifier</b></summary>

| Variable | Required | Default | Description |
|---|:---:|---|---|
| `TELEGRAM_BOT_TOKEN` | | — | From @BotFather. Empty = Telegram off |
| `TELEGRAM_CHAT_ID` | | — | Where alerts go (`/start` tells you yours) |
| `TELEGRAM_ALLOWED_USERS` | | the chat above, if private | User ids that may use commands and buttons |
| `REDIS_ADDR` / `REDIS_PASSWORD` / `REDIS_DB` | | `redis://localhost:6379` | Redis |
| `TRADE_*_CHANNEL` | | as above | Streams to read, and where orders are sent |
</details>

<details>
<summary><b>Event bus (all services)</b></summary>

| Variable | Default | Description |
|---|---|---|
| `STREAM_MAXLEN` | `10000` | Approximate max length of each stream |
| `PUBSUB_MIRROR` | `true` | Also `PUBLISH` every message (for `redis-cli SUBSCRIBE` and older tools) |
| `CONSUMER_NAME` | `main` | Consumer name in the group; set it only when running replicas |
| `MAX_SIGNAL_AGE_SECONDS` (executor) | `30` | Ignore trade signals older than this; `0` disables |
</details>

## 🛠 Make targets

| Command | What it does |
|---|---|
| `make setup` | Create every `.env` and ask for your keys once (never overwrites) |
| `make profile` | List the trading profiles, or choose one (`NAME=moderate`, `NAME=none`) |
| `make doctor` | Check keys, RPC, Jupiter, Telegram and settings before starting |
| `make pull up` | Pull prebuilt images and start everything |
| `make up-dry` | Start with the executor forced into `DRY_RUN` |
| `make logs` / `make ps` / `make down` | Follow logs / status / stop |
| `make dashboard` | Open the dashboard |
| `make demo` / `make demo-clean` | Sample events + demo positions for the dashboard |
| `make watch-decisions` / `make watch-trades` / `make positions` | Inspect Redis |
| `make pause` / `make resume` | Kill switch: stop buying / buy again |
| `make limits` / `make limits-reset` | Show / forget the purchases counted by the account limits |
| `make report` | How the trades went, and whether the risk filter is choosing well (`DAYS=7`) |
| `make psql` | Open the database |
| `make lint` / `make test` | `go vet` + `cargo clippy` / `go test` + `cargo test` |

## 🖥 Running without Docker

```bash
docker compose -f docker-compose.yml -f docker-compose.dev.yml up -d redis postgres   # on localhost only

# Rust services (Rust ≥ 1.85)
(cd solana-scanner && RUST_LOG=info cargo run --release)
(cd risk-guard     && RUST_LOG=info cargo run --release)

# Go services (Go ≥ 1.24)
(cd solana-executor  && go run .)
(cd position-manager && go run .)
(cd recorder && DATABASE_URL=postgres://solana:solana@localhost:5432/solana go run .)
```

Outside Docker, point `REDIS_ADDR` to `localhost` (`redis://localhost:6379` for the URL-based services,
`localhost:6379` for the executor).

## 🔐 Security

- **Only `solana-executor` ever sees the private key.** Everything else uses public keys.
- `.env` files are git-ignored and docker-ignored — keys are injected at runtime, never baked into images.
- CI runs [gitleaks](https://github.com/gitleaks/gitleaks) on every push and PR; please install the
  pre-commit hook described in [CONTRIBUTING.md](CONTRIBUTING.md).
- Redis is the control plane: **anyone who can publish to `trade_signal` can trade with your wallet.**
  Never expose port 6379 publicly. Setting `REDIS_PASSWORD` in the root `.env` gives it to every service.
- RPC URLs usually carry your API key in the query string — avoid pasting them in issues or logs.

### Account limits

The executor holds the key, so it has the last word on every BUY, wherever the signal came from. **SELLs are never
limited.** The limits are on by default and survive restarts.

- **Kill switch:** `make pause` stops all buying at once, `make resume` allows it again. The dashboard shows `PAUSED`.
- **`MAX_OPEN_POSITIONS`:** a BUY takes its slot before the order is sent, so a burst of signals can't exceed it. A
  second BUY of a token you already hold is refused.
- **`MAX_DAILY_SPEND_SOL`:** what was spent on BUYs in the last 24h, whatever came back.
- **`MAX_DAILY_LOSS_SOL`:** net result of the last 24h. Open positions count at their current price, or as worth
  nothing when they can't be priced, so a token that collapses and can't be sold is not a hidden loss.

If the limits can't be read, nothing is bought. A blocked BUY goes to `trade_errors` with `stage: "guard"`. Network
fees and account rent (about 0.0008 SOL per token, returned after the sale) are not included. Run a single executor per wallet.

Found a vulnerability? See [SECURITY.md](SECURITY.md).

## 🚧 Known limitations

Being honest about the current state helps contributors pick what to work on:

- Sources covered: Pump.fun graduations (30 to 50 an hour) and Raydium AMM V4 (about one a day), measured in
  December 2026. Raydium CPMM / LaunchLab, Meteora and tokens still on the Pump.fun curve are not covered yet.
- Liquidity is checked when the token is approved, not afterwards. Most graduated tokens lose nearly all of it within
  hours (35 of 44 sampled), so positions are exposed to a sudden drain.
- If the executor is killed between `/execute` and the on-chain confirmation, that trade's fill is not recorded, so its
  tokens have no stop loss. The same happens if `/execute` never answers for a *gasless* trade (Jupiter pays the fee, so
  the signature to look for isn't known). The money still counts against the daily spend.
- Test coverage is partial: the risk scoring as a whole (#27) is not covered yet.

## 🗺 Roadmap

The plan from here: a self-custodial, open-core platform with more launch sources (Pump.fun, PumpSwap,
Meteora), a full Token Intel report, a backtester to compare profiles on the same tokens, a web app, and SDKs for strategy plugins.

**→ Full plan in [ROADMAP.md](ROADMAP.md)**, tracked as [milestones](https://github.com/Sanpeta/trading-crypto-solana/milestones).
Want to help? Pick a `good first issue` and comment that you are on it 🙌

## 📁 Project structure

```
.
├── docker-compose.yml          # Redis + Postgres + 6 services (prebuilt images or --build)
├── docker-compose.dry-run.yml  # overlay forcing DRY_RUN
├── docker-compose.dev.yml      # overlay publishing Redis and Postgres on localhost
├── Makefile                    # make setup / pull / up / logs / test …
├── CHANGELOG.md
├── .env.example                # compose-level vars (REDIS_PASSWORD)
├── solana-scanner/             # 🦀 new token listener (src/sources/: one file per source)
│   ├── src/main.rs
│   └── .env.example
├── risk-guard/                 # 🦀 risk scoring + Jupiter quote
│   ├── src/main.rs
│   └── .env.example
├── solana-executor/            # 🐹 Jupiter Ultra order/sign/execute
│   ├── main.go
│   └── .env.example
├── position-manager/           # 🐹 TP/SL/trailing/max-hold
│   ├── main.go
│   └── .env.example
├── profiles/                   # 🎛 how to trade: three to choose from, and your own
├── recorder/                   # 🐹 permanent record in Postgres + reports
├── schemas/                    # 📐 JSON Schema of every message, with examples
├── notifier/                   # 🐹 Telegram alerts, commands and orders
├── dashboard/                  # 🐹 read-only live web UI (SSE)
│   ├── main.go
│   └── web/index.html
├── scripts/demo-events.sh      # sample events for the dashboard
└── .github/                    # CI, issue & PR templates, dependabot
```

## 🤝 Contributing

Contributions are very welcome — new scanners, risk checks, exit strategies, tests, docs and translations.
Read [CONTRIBUTING.md](CONTRIBUTING.md) to get started, and please **never include real keys** in a PR.

If this project is useful to you, consider giving it a ⭐ — it helps others find it.

## 📄 License

[MIT](LICENSE) © Sidnei de Souza Junior

Not affiliated with Solana Foundation, Jupiter, Raydium or Helius.
