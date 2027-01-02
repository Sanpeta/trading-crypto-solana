package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func writeProfile(t *testing.T, dir, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name+".conf"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestProfileKeysAreTheSameEverywhere(t *testing.T) {
	script, err := os.ReadFile("../scripts/env.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, list, _ := strings.Cut(string(script), `PROFILE_KEYS="`)
	list, _, _ = strings.Cut(list, `"`)
	listed, ours := strings.Fields(list), slices.Clone(profileKeys)
	slices.Sort(listed)
	slices.Sort(ours)
	if !slices.Equal(listed, ours) {
		t.Errorf("scripts/env.sh has %v\nprofile.go has    %v", listed, ours)
	}
}

// A profile from a stranger must not be able to take the money.
func TestAProfileOnlyChoosesHowToTrade(t *testing.T) {
	dir := t.TempDir()
	for _, key := range []string{"DRY_RUN", "SOLANA_PRIVATE_KEY", "ULTRA_RECEIVER", "ULTRA_REFERRAL_ACCOUNT", "JUP_BASE", "SOLANA_RPC_URL", "REDIS_ADDR", "INPUT_MINT", "OUTPUT_MINT", "ALLOW_TOKEN_2022", "stop_loss_pct"} {
		writeProfile(t, dir, "bad", "STOP_LOSS_PCT=0.1\n"+key+"=x\n")
		if _, err := loadProfile(dir, "bad"); err == nil || !strings.Contains(err.Error(), "line 2") || !strings.Contains(err.Error(), key) {
			t.Errorf("%s: %v", key, err)
		}
	}
	for _, bad := range []string{"just text", "STOP_LOSS_PCT=0.1 # ten percent", `STOP_LOSS_PCT="0.1"`, "STOP_LOSS_PCT=0.1\nSTOP_LOSS_PCT=0.2"} {
		writeProfile(t, dir, "bad", bad)
		if p, err := loadProfile(dir, "bad"); err == nil {
			t.Errorf("%q accepted as %v", bad, p)
		}
	}
	for _, name := range []string{"../secret", "a/b", "A", ".x", "-x", "a b", "a.conf", "missing"} {
		if p, err := loadProfile(dir, name); err == nil {
			t.Errorf("name %q accepted as %v", name, p)
		}
	}
}

func TestProfileWinsOverTheEnvironment(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("STOP_LOSS_PCT", "0.5")
	t.Setenv("TAKE_PROFIT_LADDER", "0.9:1")
	t.Setenv("MAX_HOLD_SECONDS", "77")
	writeProfile(t, dir, "mine", "# a comment\n\n  STOP_LOSS_PCT = 0.08  \nTAKE_PROFIT_LADDER=\n")
	p, err := loadProfile(dir, "mine")
	if err != nil {
		t.Fatal(err)
	}
	r, err := loadRules(p)
	if err != nil || r.StopLoss != 0.08 || r.Ladder != nil || r.MaxHold != 77*time.Second || r.TakeProfit != 0.20 {
		t.Errorf("got %+v, %v", r, err)
	}
	if r, err := loadRules(Profile{}); err != nil || r.StopLoss != 0.5 || len(r.Ladder) != 1 {
		t.Errorf("without a profile: %+v, %v", r, err)
	}
}

func TestMistakesInTheRulesAreErrors(t *testing.T) {
	for key, values := range map[string][]string{
		"STOP_LOSS_PCT":       {"10", "0,10", "10%", "0", "NaN", "ten"}, // 10 would never sell
		"TAKE_PROFIT_PCT":     {"0,20", "0", "Inf"},
		"TRAIL_DROP_PCT":      {"x", "0"},
		"BREAKEVEN_AFTER_PCT": {"NaN"},
		"MAX_HOLD_SECONDS":    {"10m", "-5", "1.5"},
		"TAKE_PROFIT_LADDER":  {"0.3"},
	} {
		for _, v := range values {
			t.Run(key+"="+v, func(t *testing.T) {
				t.Setenv(key, v)
				if r, err := loadRules(Profile{}); err == nil || !strings.Contains(err.Error(), key) {
					t.Errorf("got %+v, %v", r, err)
				}
			})
		}
	}
	t.Setenv("STOP_LOSS_PCT", "-0.10") // the sign is a matter of taste
	if r, err := loadRules(Profile{}); err != nil || r.StopLoss != 0.10 {
		t.Errorf("got %+v, %v", r, err)
	}
}

func TestTheProfilesWeShipAreValid(t *testing.T) {
	names := profileNames("../profiles")
	for _, name := range []string{"aggressive", "conservative", "moderate"} {
		if !slices.Contains(names, name) {
			t.Errorf("%s is missing", name)
		}
	}
	for _, name := range names {
		p, err := loadProfile("../profiles", name)
		if err != nil {
			t.Error(err)
			continue
		}
		r, err := loadRules(p)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		t.Logf("%s: %s", name, r)
		// a ladder that starts below the cost of trading would sell at a loss
		if len(r.Ladder) > 0 && r.Ladder[0].At < 0.05 {
			t.Errorf("%s: takes profit at %v", name, r.Ladder[0].At)
		}
		if r.Breakeven > 0 && len(r.Ladder) > 0 && r.Breakeven > r.Ladder[0].At {
			t.Errorf("%s: sells part before the stop is safe", name)
		}
	}
}

// Changing the profile is about what comes next, not about what is open.
func TestOpenPositionsKeepTheirRules(t *testing.T) {
	t.Setenv("STOP_LOSS_PCT", "0.30") // the .env, for what was bought without a profile
	b := newBench(t, ExitRules{StopLoss: 0.05, TakeProfit: 9, TrailActivate: 9})
	writeProfile(t, b.profilesDir, "wide", "STOP_LOSS_PCT=0.50\nTAKE_PROFIT_PCT=9\nTRAIL_ACTIVATE_PCT=9\n")
	b.profile = "tight"
	buy := func(mint, profile string) {
		b.fill(FillEvent{Action: "BUY", Mint: mint, OutAmount: "1000", InUsdValue: 10, Profile: profile})
	}
	buy("A", "tight")
	buy("B", "wide")
	buy("C", "")
	buy("D", "deleted-since")
	b.restart() // it has to survive one

	sold := func(usd float64) string {
		var out []string
		for _, s := range b.tick(time.Minute, usd) { // past the retry pause
			out = append(out, s.Mint)
		}
		slices.Sort(out)
		return strings.Join(out, " ")
	}
	for _, c := range []struct {
		usd  float64
		want string
	}{
		{9.6, ""},
		{9, "A D"}, // -10%: D follows the current rules, because its own are gone
		{6.5, "A C D"},
		{4.9, "A B C D"},
	} {
		if got := sold(c.usd); got != c.want {
			t.Errorf("at %v sold %q, want %q", c.usd, got, c.want)
		}
	}
}
