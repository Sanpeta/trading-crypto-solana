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

# put <file> <key> <value>: only if it wasn't filled in yet
put() {
  if is_set "$(get "$1" "$2")"; then return 0; fi
  local tmp
  tmp=$(mktemp)
  VALUE=$3 awk -v key="$2" '
    index($0, key "=") == 1 { if (!done) print key "=" ENVIRON["VALUE"]; done = 1; next }
    { print }
    END { if (!done) print key "=" ENVIRON["VALUE"] }' "$1" > "$tmp"
  cat "$tmp" > "$1" # keeps the permissions of the file
  rm -f "$tmp"
}
