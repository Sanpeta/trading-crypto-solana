#!/usr/bin/env bash
# Creates every .env from its template and, in a terminal, asks for your keys
# once and puts them wherever they are needed. Never changes what is filled in.
set -euo pipefail
cd "$(dirname "$0")/.."
. scripts/env.sh

umask 077 # these files hold keys: only you can read them
new=""
[ -f .env ] || { cp .env.example .env; new=yes; echo "created .env"; }
for s in $SERVICES; do
  [ -f "$s/.env" ] || { cp "$s/.env.example" "$s/.env"; echo "created $s/.env"; }
done

finish() {
  echo
  echo "→ next: make doctor (checks everything), then make pull up-dry"
}
if [ ! -t 0 ] || [ ! -t 1 ]; then
  echo "→ no terminal to ask for your keys: fill in the .env files by hand"
  finish
  exit 0
fi

# ask <question>: the answer in $answer, empty to skip. Not shown, it's a key:
# the echo goes off before the question, or a quick paste would be visible.
trap 'stty echo 2>/dev/null || true' EXIT
ask() {
  stty -echo 2>/dev/null || true
  printf '\n%s\n  (Enter to skip, it is not shown while you type) ' "$1"
  IFS= read -r answer || answer=""
  stty echo 2>/dev/null || true
  echo
  answer=$(printf '%s' "$answer" | tr -d '[:space:]')
}

rpc=$(get risk-guard/.env SOLANA_RPC_URL)
if ! is_set "$rpc"; then
  ask "RPC URL, like https://mainnet.helius-rpc.com/?api-key=… (free at https://helius.dev)"
  rpc=$answer
fi
case "$rpc" in
  https://*) ;;
  "" | *"<YOUR_"*) rpc="" ;;
  *) echo "  ✗ it must start with https://, not saved"; rpc="" ;;
esac
if [ -n "$rpc" ]; then
  for s in solana-scanner risk-guard solana-executor; do put "$s/.env" SOLANA_RPC_URL "$rpc"; done
  # The same address with wss:// for every provider we know of. `make doctor`
  # checks that it answers.
  put solana-scanner/.env SOLANA_WSS_URL "wss://${rpc#https://}"
  echo "  ✓ RPC saved where it was missing"
fi

key=$(get risk-guard/.env JUP_API_KEY)
if ! is_set "$key"; then
  ask "Jupiter API key (free at https://portal.jup.ag)"
  key=$answer
fi
if is_set "$key"; then
  for s in risk-guard solana-executor position-manager recorder; do put "$s/.env" JUP_API_KEY "$key"; done
  echo "  ✓ Jupiter key saved where it was missing"
fi

if ! is_set "$(get notifier/.env TELEGRAM_BOT_TOKEN)"; then
  ask "Telegram bot token, optional (send /newbot to @BotFather)"
  if [ -n "$answer" ]; then
    put notifier/.env TELEGRAM_BOT_TOKEN "$answer"
    echo "  ✓ saved. Once it is running, send /start to your bot to get your chat id"
  fi
fi

if [ -n "$new" ]; then
  printf '\nHow should it trade?\n'
  for f in profiles/*.conf; do printf '  %-14s %s\n' "$(basename "$f" .conf)" "$(sed -n '1s/^# *//p' "$f")"; done
  printf '  (Enter to use the settings in the .env files, make profile changes it later) '
  IFS= read -r answer || answer=""
  answer=$(printf '%s' "$answer" | tr -d '[:space:]')
  if [ -n "$answer" ]; then
    if problems=$(check_profile "$answer"); then set_value .env PROFILE "$answer"; echo "  ✓ $answer"; else echo "  ✗ $problems, not saved"; fi
  fi
fi

echo
echo "The executor starts in paper trading (DRY_RUN=true): no wallet is needed."
finish
