#!/usr/bin/env bash
# Lists the profiles, or chooses one:
#   scripts/profile.sh            # which ones there are, and the one in use
#   scripts/profile.sh moderate   # use it
#   scripts/profile.sh none       # follow the .env files only
set -euo pipefail
cd "$(dirname "$0")/.."
. scripts/env.sh

active=$(get .env PROFILE)
if [ $# -eq 0 ] || [ -z "$1" ]; then
  for f in profiles/*.conf; do
    name=$(basename "$f" .conf)
    mark=" "
    [ "$name" = "$active" ] && mark="*"
    printf '%s %-14s %s\n' "$mark" "$name" "$(sed -n '1s/^# *//p' "$f")"
  done
  [ -n "$active" ] || echo "* none           the .env files only"
  echo
  echo "→ choose one: make profile NAME=moderate"
  exit 0
fi

[ -f .env ] || { echo "no .env yet: run make setup" >&2; exit 1; }
name=$1
if [ "$name" = none ]; then
  name=""
elif ! problems=$(check_profile "$name"); then
  echo "$problems" >&2
  exit 1
fi
set_value .env PROFILE "$name"
if [ -n "$name" ]; then
  echo "✓ profile $name. It wins over the same settings in the .env files:"
  echo
  grep -vE '^[[:space:]]*$' "profiles/$name.conf" | sed 's/^/  /'
  echo
  echo "  What is open now keeps the exit rules it was bought with."
else
  echo "✓ no profile: the .env files only"
fi
echo "→ to apply it: make up-dry, or make up if you trade live"
