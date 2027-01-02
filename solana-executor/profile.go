// Code shared by solana-executor and position-manager. Keep the copies
// identical (CI fails if they differ). risk-guard/src/profile.rs does the same.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// profileKeys is everything a profile may set. People share profiles, so one
// must never be able to do more than choose how to trade: it can't touch keys,
// wallets, addresses, servers or DRY_RUN. A profile with any other key is
// refused. Keep in step with PROFILE_KEYS in scripts/env.sh.
var profileKeys = []string{
	// what to buy, and for how much (risk-guard, and the executor for the amount)
	"AUTO_BUY", "AMOUNT_LAMPORTS", "MIN_LIQUIDITY_SOL", "MAX_TOP10_PCT", "MAX_DEV_WALLET_PCT",
	"MAX_CREATOR_TOKENS_24H", "MAX_ROUND_TRIP_LOSS", "MAX_PRICE_IMPACT", "REQUIRE_LP_LOCKED", "MIN_LP_LOCKED_PCT",
	// how much is at stake at once (executor)
	"MAX_OPEN_POSITIONS", "MAX_DAILY_SPEND_SOL", "MAX_DAILY_LOSS_SOL",
	// when to sell (position-manager)
	"TAKE_PROFIT_PCT", "TAKE_PROFIT_LADDER", "STOP_LOSS_PCT", "BREAKEVEN_AFTER_PCT",
	"TRAIL_ACTIVATE_PCT", "TRAIL_DROP_PCT", "MAX_HOLD_SECONDS",
}

// Profile is a set of settings that wins over the ones in .env. The zero value
// is no profile.
type Profile struct {
	Name   string
	values map[string]string
}

// The name becomes part of a path, and travels in messages.
var profileName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)

func profilesDir() string {
	if v := strings.TrimSpace(os.Getenv("PROFILES_DIR")); v != "" {
		return v
	}
	return "../profiles"
}

// loadProfile reads <dir>/<name>.conf: KEY=VALUE lines and # comments. Any
// mistake is an error, because money depends on it.
func loadProfile(dir, name string) (Profile, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return Profile{}, nil
	}
	if !profileName.MatchString(name) {
		return Profile{}, fmt.Errorf("%q is not a profile name (small letters, digits, - and _)", name)
	}
	data, err := os.ReadFile(filepath.Join(dir, name+".conf"))
	if err != nil {
		return Profile{}, fmt.Errorf("profile %s: %w (there are: %s)", name, err, strings.Join(profileNames(dir), ", "))
	}
	p := Profile{Name: name, values: map[string]string{}}
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		switch {
		case !ok:
			return Profile{}, fmt.Errorf("profile %s, line %d: expected KEY=VALUE", name, i+1)
		case !slices.Contains(profileKeys, key):
			return Profile{}, fmt.Errorf("profile %s, line %d: a profile can't set %s", name, i+1, key)
		case strings.ContainsAny(value, " \t#\"'"):
			return Profile{}, fmt.Errorf("profile %s, line %d: %s must be a plain value, with comments on their own line", name, i+1, key)
		}
		if _, twice := p.values[key]; twice {
			return Profile{}, fmt.Errorf("profile %s, line %d: %s is set twice", name, i+1, key)
		}
		p.values[key] = value
	}
	return p, nil
}

func profileNames(dir string) []string {
	files, _ := filepath.Glob(filepath.Join(dir, "*.conf"))
	names := []string{}
	for _, f := range files {
		names = append(names, strings.TrimSuffix(filepath.Base(f), ".conf"))
	}
	sort.Strings(names)
	return names
}

// Get returns a setting: from the profile if it has it, even if empty (which
// means "the default"), or else from the environment.
func (p Profile) Get(key string) string {
	if v, ok := p.values[key]; ok {
		return v
	}
	return strings.TrimSpace(os.Getenv(key))
}
