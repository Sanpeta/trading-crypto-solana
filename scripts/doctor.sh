#!/usr/bin/env bash
# Checks that everything is ready to run: files, keys, RPC, Jupiter, Telegram
# and settings that don't work together. Changes nothing, and never prints a
# key. Exits with 1 if something would not work.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1
. scripts/env.sh

problems=0
ok() { echo "✅ $1"; }
warn() { echo "⚠️  $1"; }
bad() { echo "❌ $1"; problems=$((problems + 1)); }

# fetch <url> [curl config lines]: body, then the HTTP status on the last line.
# The URL goes through stdin, because arguments are visible to other users.
fetch() {
  { printf 'url = "%s"\n' "$1"; [ $# -lt 2 ] || printf '%s\n' "$2"; } |
    curl -sS --max-time 15 -w '\n%{http_code}' -K - 2>/dev/null
}
status() { printf '%s' "$1" | tail -n 1; }
# rpc <url> <method> <params>
rpc() {
  fetch "$1" "header = \"content-type: application/json\"
data = \"{\\\"jsonrpc\\\":\\\"2.0\\\",\\\"id\\\":1,\\\"method\\\":\\\"$2\\\",\\\"params\\\":$3}\""
}

echo "— Files"
# the other services run without one
missing=""
for s in solana-scanner risk-guard solana-executor position-manager; do [ -f "$s/.env" ] || missing="$missing $s/.env"; done
if [ -n "$missing" ]; then bad "missing:$missing (make setup)"; else ok "the .env files are there"; fi
if command -v git >/dev/null && tracked=$(git ls-files 2>/dev/null | grep -E '(^|/)\.env$') && [ -n "$tracked" ]; then
  bad "in git, with your keys: $(echo "$tracked" | tr '\n' ' ')"
fi
if docker compose version >/dev/null 2>&1; then
  if docker info >/dev/null 2>&1; then ok "Docker is running"; else bad "Docker is installed but not running"; fi
else
  bad "Docker Compose v2 not found: https://docs.docker.com/get-docker/"
fi

echo "— RPC"
mainnet=5eykt4UsFv8P8NJdTREpY1vzqKqZKvdpKuc147dw2N9d
checked=""
dry=$(get solana-executor/.env DRY_RUN | tr '[:upper:]' '[:lower:]')
case "$dry" in 1 | true | yes | on) dry=true ;; *) dry=false ;; esac
for s in risk-guard solana-scanner solana-executor; do
  url=$(get "$s/.env" SOLANA_RPC_URL)
  if ! is_set "$url"; then
    if [ "$s" = solana-executor ] && [ "$dry" = true ]; then continue; fi
    bad "$s: SOLANA_RPC_URL is not filled in"
    continue
  fi
  case "$checked" in *"|$url|"*) continue ;; esac
  checked="$checked|$url|"
  answer=$(rpc "$url" getGenesisHash '[]')
  if printf '%s' "$answer" | grep -q "$mainnet"; then
    # The holders check needs this one, and many free RPCs refuse it.
    answer=$(rpc "$url" getTokenLargestAccounts '[\"DezXAZ8z7PnrnRJjz3wXBoRgixCa6xjnB7YaB1pPB263\"]')
    if printf '%s' "$answer" | grep -q '"address"'; then ok "$s: RPC answers, on mainnet"; else bad "$s: the RPC refuses getTokenLargestAccounts (HTTP $(status "$answer")), which risk-guard needs"; fi
  elif printf '%s' "$answer" | grep -q '"result"'; then
    bad "$s: this RPC is not on mainnet"
  else
    bad "$s: the RPC doesn't answer (HTTP $(status "$answer")): check the URL and its key"
  fi
done
wss=$(get solana-scanner/.env SOLANA_WSS_URL)
case "$wss" in
  *"<YOUR_"* | "") bad "solana-scanner: SOLANA_WSS_URL is not filled in" ;;
  wss://* | ws://*)
    # curl keeps a WebSocket open until the time is up: only the answer matters
    nonce=$(head -c 16 /dev/urandom | base64)
    code=$(printf 'url = "%s"\nheader = "Connection: Upgrade"\nheader = "Upgrade: websocket"\nheader = "Sec-WebSocket-Version: 13"\nheader = "Sec-WebSocket-Key: %s"\n' "http${wss#ws}" "$nonce" |
      curl -s --http1.1 --max-time 5 -o /dev/null -w '%{http_code}' -K - 2>/dev/null)
    if [ "$code" = 101 ]; then ok "solana-scanner: WebSocket answers"; else bad "solana-scanner: the WebSocket doesn't answer (HTTP $code): check SOLANA_WSS_URL"; fi
    ;;
  *) bad "solana-scanner: SOLANA_WSS_URL must start with wss://" ;;
esac

echo "— Jupiter"
checked=""
for s in risk-guard solana-executor position-manager; do
  key=$(get "$s/.env" JUP_API_KEY)
  if ! is_set "$key"; then
    case "$key" in
      "") warn "$s: no JUP_API_KEY, so requests are limited" ;;
      *) bad "$s: JUP_API_KEY still has the text of the template" ;;
    esac
    continue
  fi
  case "$checked" in *"|$key|"*) continue ;; esac
  checked="$checked|$key|"
  base=$(get "$s/.env" JUP_BASE)
  url="${base:-https://api.jup.ag}/ultra/v1/order?inputMint=So11111111111111111111111111111111111111112&outputMint=EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v&amount=10000000"
  answer=$(fetch "$url" "header = \"x-api-key: $key\"")
  if printf '%s' "$answer" | grep -q '"outAmount"'; then ok "$s: Jupiter answers"; else bad "$s: Jupiter refuses (HTTP $(status "$answer")): check JUP_API_KEY"; fi
done

echo "— Telegram"
token=$(get notifier/.env TELEGRAM_BOT_TOKEN)
if ! is_set "$token"; then
  echo "   off (no TELEGRAM_BOT_TOKEN in notifier/.env)"
else
  answer=$(fetch "https://api.telegram.org/bot$token/getMe")
  if printf '%s' "$answer" | grep -q '"ok":true'; then
    ok "bot @$(printf '%s' "$answer" | sed -n 's/.*"username":"\([^"]*\)".*/\1/p')"
    chat=$(get notifier/.env TELEGRAM_CHAT_ID)
    if [ -z "$chat" ]; then
      warn "TELEGRAM_CHAT_ID is empty: start the notifier and send /start to your bot to get it"
    elif [ "${chat#-}" != "$chat" ] && [ -z "$(get notifier/.env TELEGRAM_ALLOWED_USERS)" ]; then
      warn "alerts go to a group, and nobody can give orders there: fill in TELEGRAM_ALLOWED_USERS"
    fi
  else
    bad "Telegram refuses the token (HTTP $(status "$answer"))"
  fi
fi

echo "— Settings"
profile=$(get .env PROFILE)
if [ -n "$profile" ]; then
  if wrong=$(check_profile "$profile"); then ok "profile $profile"; else bad "$wrong"; fi
fi
# setting <service> <key>: what the service will use, the profile first
setting() {
  if [ -n "$profile" ] && grep -qE "^[[:space:]]*$2[[:space:]]*=" "profiles/$profile.conf" 2>/dev/null; then
    get "profiles/$profile.conf" "$2"
  else
    get "$1/.env" "$2"
  fi
}
sources=$(get solana-scanner/.env SCANNER_SOURCES)
case "$sources" in
  *pumpswap*)
    case "$(get risk-guard/.env ALLOW_TOKEN_2022 | tr '[:upper:]' '[:lower:]')" in
      safe | true | 1 | yes) ok "following Pump.fun graduations" ;;
      *) bad "every Pump.fun token will be rejected: set ALLOW_TOKEN_2022=safe in risk-guard/.env" ;;
    esac
    ;;
  *) warn "only watching Raydium V4, about one token a day: set SCANNER_SOURCES=pumpswap,raydium_v4 in solana-scanner/.env" ;;
esac
analyzed=$(setting risk-guard AMOUNT_LAMPORTS)
traded=$(setting solana-executor AMOUNT_LAMPORTS)
if [ "$analyzed" != "$traded" ]; then
  warn "risk-guard checks trades of ${analyzed:-the default} lamports, but the executor buys ${traded:-none}: use the same AMOUNT_LAMPORTS"
fi
case "$(setting risk-guard AUTO_BUY | tr '[:upper:]' '[:lower:]')" in
  false | 0 | no) if is_set "$token"; then ok "approved tokens wait for your tap on Telegram"; else warn "AUTO_BUY=false without Telegram: nothing will be bought"; fi ;;
esac
if [ "$dry" = true ]; then
  ok "PAPER TRADING: nothing is signed or sent"
else
  if is_set "$(get solana-executor/.env SOLANA_PRIVATE_KEY)"; then
    warn "REAL MONEY: DRY_RUN is not true in solana-executor/.env, so 'make up' trades with your wallet ('make up-dry' does not)"
  else
    bad "DRY_RUN is not true, and there is no SOLANA_PRIVATE_KEY in solana-executor/.env"
  fi
fi

echo
if [ "$problems" -gt 0 ]; then
  echo "$problems problem(s) to fix."
  exit 1
fi
echo "Ready: make pull up-dry"
