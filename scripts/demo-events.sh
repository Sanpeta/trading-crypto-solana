#!/usr/bin/env bash
# Publishes sample events so you can see the dashboard without mainnet.
#
#   scripts/demo-events.sh                  # sample decisions, fills and errors
#   scripts/demo-events.sh --seed-positions # also writes 3 demo positions
#   scripts/demo-events.sh --clean          # removes the demo positions
#
# Only touches the [DEMO] data it creates. Run it with position-manager and the
# executor stopped (e.g. `docker compose up -d redis dashboard`), otherwise they
# will try to manage the demo positions.
set -euo pipefail

REDIS_CLI=${REDIS_CLI:-"docker exec -i solana-redis redis-cli"}
r() { $REDIS_CLI "$@" >/dev/null; }
now=$(date +%s)

# Real, well-known mints so the Solscan / Birdeye links work.
BONK=DezXAZ8z7PnrnRJjz3wXBoRgixCa6xjnB7YaB1pPB263
WIF=EKpQGSJtjMFqKZ9KQanSqYXRcF8fBopzLHYxdM65zcjm
POPCAT=7GCihgDB8fe6KNjn2MYtkzZcRjQy3t9GHdC8uHYmW2hr
JUP=JUPyiwrAJFRwkCCAkDuGkSAqaS7HCsKcS1Jq56Lzvj6

positions=("$BONK" "$WIF" "$POPCAT")

if [[ "${1:-}" == "--clean" ]]; then
  for m in "${positions[@]}"; do r SREM positions "$m"; r DEL "pos:$m"; done
  echo "demo positions removed"; exit 0
fi

decision() { # mint pass score reasons_json top10 pool impact
  r XADD trade_decisions '*' data "{\"mint\":\"$1\",\"sig\":null,\"pass\":$2,\"score\":$3,\"reasons\":$4,\"metrics\":{\"token_program\":\"TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA\",\"mint_authority\":null,\"freeze_authority\":null,\"supply_raw\":\"1000000000000000\",\"decimals\":6,\"top10_pct\":$5,\"pool_pct\":$6,\"dev_wallet_pct\":null,\"ultra_price_impact\":$7,\"ultra_slippage_bps\":300,\"ultra_fees_sol\":null,\"lp_mint_guess\":null,\"lp_locked_pct\":0.99}}"
}
fill() { # action mint in out usdIn usdOut
  r XADD trade_fills '*' data "{\"action\":\"$1\",\"mint\":\"$2\",\"inAmount\":\"$3\",\"outAmount\":\"$4\",\"inUsdValue\":$5,\"outUsdValue\":$6,\"signature\":\"DRYRUN-$now-${2:0:6}\",\"ts\":$now,\"dryRun\":true}"
}

decision "$JUP"    false -42 '["Top10 muito concentrado: 61.20% > 35.00%"]' 0.612 0.21 0.004; sleep 0.4
decision "$POPCAT" true   38 '[]' 0.184 0.33 0.011; sleep 0.4
fill BUY "$POPCAT" 10000000 7310452 1.91 1.89; sleep 0.4
decision "$WIF"    true   36 '["LP não parece lockado/burned o suficiente: 82.00% < 90.00% (REQUIRE_LP_LOCKED=false)"]' 0.221 0.29 0.008; sleep 0.4
fill BUY "$WIF" 10000000 1022871 1.91 1.90; sleep 0.4
r XADD trade_errors '*' data "{\"action\":\"BUY\",\"mint\":\"$JUP\",\"stage\":\"price_impact\",\"error\":\"priceImpact 0.312000 > max 0.250000\",\"ts\":$now}"; sleep 0.4
decision "$BONK"   false -95 '["mintAuthority != None (mintável)","freezeAuthority != None (freezable)"]' 0.402 0.12 0.002; sleep 0.4
fill SELL "$BONK" 812349011 10421337 2.01 2.21

if [[ "${1:-}" == "--seed-positions" ]]; then
  seed() { # mint amount entryUsd ageSec peak last
    r SADD positions "$1"
    r HSET "pos:$1" amount "$2" entryUsd "$3" entryTs $((now - $4)) peakPnlPct "$5" \
      lastPnlPct "$6" lastUsd "$(awk -v e="$3" -v p="$6" 'BEGIN{printf "%.6f", e*(1+p)}')" lastTs "$now" dryRun true
  }
  seed "$POPCAT" 7310452   1.91  95 0.142  0.087
  seed "$WIF"    1022871   1.91  41 0.031 -0.024
  seed "$BONK"   812349011 1.95 312 0.221  0.164
  echo "demo positions written (remove with --clean)"
fi
echo "demo events published"
