# shellcheck shell=bash
# Shared by setup.sh and doctor.sh. Reads and writes .env files the way docker
# compose understands them. Works with the bash 3.2 that macOS ships.

# shellcheck disable=SC2034 # used by the scripts that read this file
SERVICES="solana-scanner risk-guard solana-executor position-manager dashboard recorder notifier"

# get <file> <key>: the value, without quotes around it
get() {
  [ -f "$1" ] || return 0
  sed -n "s/^[[:space:]]*$2=//p" "$1" | tail -n 1 | sed -e 's/[[:space:]]*$//' -e 's/^"\(.*\)"$/\1/' -e "s/^'\(.*\)'$/\1/"
}

# is_set <value>: it was filled in (templates have things like <YOUR_KEY>)
is_set() { [ -n "$1" ] && case "$1" in *"<YOUR_"*) return 1 ;; esac; }

# set_value <file> <key> <value>: whatever was there before
set_value() {
  local tmp
  tmp=$(mktemp)
  VALUE=$3 awk -v key="$2" '
    index($0, key "=") == 1 { if (!done) print key "=" ENVIRON["VALUE"]; done = 1; next }
    { print }
    END { if (!done) print key "=" ENVIRON["VALUE"] }' "$1" > "$tmp"
  cat "$tmp" > "$1" # keeps the permissions of the file
  rm -f "$tmp"
}

# put <file> <key> <value>: only if it wasn't filled in yet
put() {
  if ! is_set "$(get "$1" "$2")"; then set_value "$1" "$2" "$3"; fi
}

# What a profile may set. The services refuse any other key, and their tests
# check that this list is the same as theirs.
PROFILE_KEYS="
  AUTO_BUY AMOUNT_LAMPORTS MIN_LIQUIDITY_SOL MAX_TOP10_PCT MAX_DEV_WALLET_PCT
  MAX_CREATOR_TOKENS_24H MAX_ROUND_TRIP_LOSS MAX_PRICE_IMPACT REQUIRE_LP_LOCKED MIN_LP_LOCKED_PCT
  MAX_OPEN_POSITIONS MAX_DAILY_SPEND_SOL MAX_DAILY_LOSS_SOL
  TAKE_PROFIT_PCT TAKE_PROFIT_LADDER STOP_LOSS_PCT BREAKEVEN_AFTER_PCT
  TRAIL_ACTIVATE_PCT TRAIL_DROP_PCT MAX_HOLD_SECONDS
"

# check_profile <name>: prints what is wrong with it, and fails if anything is
check_profile() {
  local file="profiles/$1.conf" key wrong=0
  case "$1" in
    *[!a-z0-9_-]* | [-_]* | "") echo "'$1' is not a profile name (small letters, digits, - and _)"; return 1 ;;
  esac
  if [ ! -f "$file" ]; then
    echo "there is no $file (make profile lists the ones there are)"
    return 1
  fi
  while IFS= read -r key; do
    case " $(echo "$PROFILE_KEYS" | tr -s '\n' ' ') " in
      *" $key "*) ;;
      *) echo "$file: a profile can't set ${key:-an empty name}"; wrong=1 ;;
    esac
  done < <(sed -e 's/^[[:space:]]*//' -e '/^#/d' -e '/^$/d' -e 's/[[:space:]]*=.*//' "$file")
  return $wrong
}
