# Roadmap

Where trading-crypto-solana is going, and how you can help.
Each phase is a [GitHub milestone](https://github.com/Sanpeta/trading-crypto-solana/milestones) and ships as a release.

## Vision

An **open-core, self-custodial** trading platform for Solana memecoins:

- **For traders**: fast discovery, strong anti-rug analysis, ready-made profiles, Telegram alerts with one-tap actions, and a web app with PnL and history.
- **For developers**: a clean event bus with versioned schemas, strategy plugins in any language, SDKs and a backtester.

## Principles

1. **Self-custody, always.** The private key lives only in the user's executor. No hosted or paid component ever receives a key or places a trade.
2. **Measured before shipped.** Every strategy runs in paper trading (`DRY_RUN`) with published metrics before anyone should use it live.
3. **Safe by default.** DRY_RUN, account limits and a kill switch are on out of the box.
4. **Open contracts.** Every message has a versioned JSON Schema, so any language can plug in.
5. **Small releases.** Every phase ships with a CHANGELOG entry.

## Target architecture

```
 scanners (N sources) ─► token-intel ─► strategy-engine ─► executor ─► position-manager
        │                    │                │   ▲             │              │
        └────────────────────┴──── Redis Streams (event bus) ───┴──────────────┘
                                        │
                  ┌─────────────────────┼──────────────────────┐
              recorder → Postgres   api-gateway (REST/WS)   notifier (Telegram)
                  │                     │
              backtester            web app
```

## Phases

### v0.2 — Reliable foundation
- Redis Streams instead of Pub/Sub, so restarts lose no messages.
- Versioned JSON Schemas for every message.
- On-chain confirmation before a fill is recorded.
- `recorder` service writing every decision, trade and position to Postgres.
- Account guard rails: max open positions, daily spend, daily loss, and a kill switch.
- Prometheus metrics and structured logs.
- Fixes: duplicate SELL signals, blocking RPC in the scanner, Redis password in Rust services.

**Done when:** restarting any service loses nothing and every trade (live or DRY) is in Postgres.

### v0.3 — Market coverage & Token Intel
- **Scanners:** Pump.fun bonding curve and graduations, PumpSwap, Raydium CPMM / LaunchLab, Meteora, multi-source dedup.
- **`token-intel`** publishes a `TokenReport` with severity-tagged `risk_flags`:
  - Token-2022 extensions;
  - creator wallet and rug history;
  - bundles and snipers;
  - honeypot check via a simulated sell;
  - liquidity depth, pool age, metadata and clone detection.

### v0.4 — Strategies & measurement
- **Profiles** (`conservative`, `moderate`, `aggressive`, or your own): what to buy, how much and when to sell, in one file. Done, without the extra service that was planned. Still to come: sizing by balance or score, and several profiles at once.
- **Strategies:** sniper, graduation, copy-trade.
- **Executor v2:** adaptive fees, Jito, re-quote retries, partial sells.
- **Exits v2:** laddered TP, breakeven stop, emergency exit on new critical flags.
- **Measurement:** paper-trading performance report and a backtester.

**Done when:** at least one profile shows 30 days of positive paper trading after fees, with the numbers published.

### v0.5 — Telegram
- Alerts with the TokenReport and **Buy / ½ / Ignore / Buy anyway / Sell** buttons.
- Commands: `/status`, `/positions`, `/pnl`, `/pause`, `/dry`, `/live`…
- Allowed chat ids, plus a confirmation step for live actions.

### v0.6 — Web app & 10-minute install
- **`api-gateway`** with local auth.
- **Web app:**
  - pages: overview, token page, trade journal, profile editor, backtest runner, settings;
  - DRY/LIVE mode always visible.
- **Install:** interactive setup wizard, deploy guides (VPS, Raspberry Pi, Railway/Fly), docs site and demo video.

**Done when:** a newcomer goes from `git clone` to the first Telegram alert in under 10 minutes.

### v0.7 — Developer platform
- Strategy plugin contract with templates in Go, Python and TypeScript.
- TypeScript and Python SDKs.
- Public REST/WS API with OpenAPI, plus webhooks.
- Public sample dataset for backtesting.

### v1.0 — Open-core
- Optional `IntelProvider` extension point, so external data can enrich reports without ever receiving keys.
- Public live performance page for the reference paper-trading profiles.
- Optional paid services (hosted alerts, premium data feed, full datasets) on top of a free core that stays fully functional.

## How to help

- Pick an issue in the [current milestone](https://github.com/Sanpeta/trading-crypto-solana/milestones), especially the ones labelled `good first issue` or `help wanted`.
- Comment on the issue before starting, so work isn't duplicated.
- See [CONTRIBUTING.md](CONTRIBUTING.md).

> This software trades real money when `DRY_RUN=false`. It is provided for educational and research purposes, with no warranty, and is not financial advice.
