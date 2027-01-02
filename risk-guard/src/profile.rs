//! Profiles: a shared set of settings that wins over the ones in .env. The Go
//! services do the same in profile.go.

use anyhow::{anyhow, Context, Result};
use std::{collections::HashMap, path::Path, str::FromStr};

/// Everything a profile may set. People share profiles, so one must never be
/// able to do more than choose how to trade: it can't touch keys, wallets,
/// addresses, servers or DRY_RUN. A profile with any other key is refused.
/// Keep in step with PROFILE_KEYS in scripts/env.sh.
const KEYS: [&str; 20] = [
    "AUTO_BUY",
    "AMOUNT_LAMPORTS",
    "MIN_LIQUIDITY_SOL",
    "MAX_TOP10_PCT",
    "MAX_DEV_WALLET_PCT",
    "MAX_CREATOR_TOKENS_24H",
    "MAX_ROUND_TRIP_LOSS",
    "MAX_PRICE_IMPACT",
    "REQUIRE_LP_LOCKED",
    "MIN_LP_LOCKED_PCT",
    "MAX_OPEN_POSITIONS",
    "MAX_DAILY_SPEND_SOL",
    "MAX_DAILY_LOSS_SOL",
    "TAKE_PROFIT_PCT",
    "TAKE_PROFIT_LADDER",
    "STOP_LOSS_PCT",
    "BREAKEVEN_AFTER_PCT",
    "TRAIL_ACTIVATE_PCT",
    "TRAIL_DROP_PCT",
    "MAX_HOLD_SECONDS",
];

/// Settings, from the profile first and then from the environment. Everything
/// wrong is an error: a limit that silently becomes another one costs money.
#[derive(Debug, Default)]
pub struct Profile {
    pub name: Option<String>,
    values: HashMap<String, String>,
}

impl Profile {
    /// The profile named in PROFILE, if any.
    pub fn from_env() -> Result<Self> {
        let var = |key: &str| std::env::var(key).unwrap_or_default().trim().to_string();
        let dir = Some(var("PROFILES_DIR")).filter(|v| !v.is_empty()).unwrap_or("../profiles".into());
        Self::load(Path::new(&dir), &var("PROFILE"))
    }

    fn load(dir: &Path, name: &str) -> Result<Self> {
        if name.is_empty() {
            return Ok(Self::default());
        }
        // it becomes part of a path
        let plain = |c: char| c.is_ascii_lowercase() || c.is_ascii_digit() || c == '-' || c == '_';
        if !name.chars().all(plain) || name.starts_with(['-', '_']) || name.len() > 40 {
            return Err(anyhow!("{name:?} is not a profile name (small letters, digits, - and _)"));
        }
        let file = dir.join(format!("{name}.conf"));
        let text = std::fs::read_to_string(&file).with_context(|| format!("profile {name}: {}", file.display()))?;
        let values = parse(&text).with_context(|| format!("profile {name}"))?;
        Ok(Self { name: Some(name.to_string()), values })
    }

    /// None when it isn't set, or is set to nothing: use the default.
    fn get(&self, key: &str) -> Option<String> {
        let value = match self.values.get(key) {
            Some(v) => v.clone(),
            None => std::env::var(key).unwrap_or_default().trim().to_string(),
        };
        (!value.is_empty()).then_some(value)
    }

    pub fn text(&self, key: &str, default: &str) -> String {
        self.get(key).unwrap_or_else(|| default.to_string())
    }

    pub fn flag(&self, key: &str, default: bool) -> Result<bool> {
        match self.get(key).map(|v| v.to_lowercase()).as_deref() {
            None => Ok(default),
            Some("1" | "true" | "yes") => Ok(true),
            Some("0" | "false" | "no") => Ok(false),
            Some(v) => Err(anyhow!("{key}={v}: must be true or false")),
        }
    }

    pub fn whole(&self, key: &str, default: u64) -> Result<u64> {
        self.number(key, default, "a whole number, 0 or more")
    }

    pub fn amount(&self, key: &str, default: f64) -> Result<f64> {
        let v: f64 = self.number(key, default, "a number, 0 or more")?;
        if v.is_finite() && v >= 0.0 { Ok(v) } else { Err(anyhow!("{key}={v}: must be a number, 0 or more")) }
    }

    /// 0.35 is 35%. Someone writing 35 would end up with no limit at all.
    pub fn fraction(&self, key: &str, default: f64) -> Result<f64> {
        let v = self.amount(key, default)?;
        if v <= 1.0 { Ok(v) } else { Err(anyhow!("{key}={v}: must be a fraction from 0 to 1, where 0.35 is 35%")) }
    }

    fn number<T: FromStr>(&self, key: &str, default: T, expected: &str) -> Result<T> {
        match self.get(key) {
            None => Ok(default),
            Some(v) => v.parse().map_err(|_| anyhow!("{key}={v}: must be {expected}")),
        }
    }
}

/// KEY=VALUE lines and # comments.
fn parse(text: &str) -> Result<HashMap<String, String>> {
    let mut values = HashMap::new();
    for (i, line) in text.lines().enumerate() {
        let (n, line) = (i + 1, line.trim());
        if line.is_empty() || line.starts_with('#') {
            continue;
        }
        let (key, value) = line.split_once('=').ok_or_else(|| anyhow!("line {n}: expected KEY=VALUE"))?;
        let (key, value) = (key.trim(), value.trim());
        if !KEYS.contains(&key) {
            return Err(anyhow!("line {n}: a profile can't set {key}"));
        }
        if value.contains([' ', '\t', '#', '"', '\'']) {
            return Err(anyhow!("line {n}: {key} must be a plain value, with comments on their own line"));
        }
        if values.insert(key.to_string(), value.to_string()).is_some() {
            return Err(anyhow!("line {n}: {key} is set twice"));
        }
    }
    Ok(values)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn profile(text: &str) -> Profile {
        Profile { name: Some("test".into()), values: parse(text).unwrap() }
    }

    #[test]
    fn the_keys_are_the_same_everywhere() {
        let script = include_str!("../../scripts/env.sh");
        let list = script.split("PROFILE_KEYS=\"").nth(1).unwrap().split('"').next().unwrap();
        let mut listed: Vec<&str> = list.split_whitespace().collect();
        let mut ours = KEYS.to_vec();
        listed.sort_unstable();
        ours.sort_unstable();
        assert_eq!(listed, ours);
    }

    #[test]
    fn a_profile_only_chooses_how_to_trade() {
        for key in ["DRY_RUN", "SOLANA_PRIVATE_KEY", "ULTRA_RECEIVER", "JUP_BASE", "SOLANA_RPC_URL", "REDIS_ADDR", "ALLOW_TOKEN_2022", "EXCLUDED_HOLDER_OWNERS", "INPUT_MINT"] {
            let error = parse(&format!("AUTO_BUY=true\n{key}=x")).unwrap_err().to_string();
            assert!(error.contains("line 2") && error.contains(key), "{error}");
        }
        for bad in ["just text", "MAX_TOP10_PCT=0.1 # comment", "MAX_TOP10_PCT=\"0.1\"", "AUTO_BUY=true\nAUTO_BUY=false"] {
            assert!(parse(bad).is_err(), "{bad}");
        }
    }

    #[test]
    fn names_cant_leave_the_folder() {
        for name in ["../x", "a/b", "A", ".hidden", "-x", "a b", "a.conf"] {
            assert!(Profile::load(Path::new("../profiles"), name).unwrap_err().to_string().contains("not a profile name"), "{name}");
        }
        assert!(Profile::load(Path::new("../profiles"), "missing").is_err());
        assert!(Profile::load(Path::new("../profiles"), "").unwrap().name.is_none());
    }

    #[test]
    fn mistakes_are_errors() {
        let p = profile("MAX_TOP10_PCT=35\nMAX_DEV_WALLET_PCT=0,03\nMIN_LIQUIDITY_SOL=-1\nMAX_ROUND_TRIP_LOSS=NaN\nAUTO_BUY=maybe\nAMOUNT_LAMPORTS=0.1");
        assert!(p.fraction("MAX_TOP10_PCT", 0.0).unwrap_err().to_string().contains("0.35 is 35%"));
        assert!(p.fraction("MAX_DEV_WALLET_PCT", 0.0).is_err());
        assert!(p.amount("MIN_LIQUIDITY_SOL", 0.0).is_err());
        assert!(p.fraction("MAX_ROUND_TRIP_LOSS", 0.0).is_err());
        assert!(p.flag("AUTO_BUY", true).is_err());
        assert!(p.whole("AMOUNT_LAMPORTS", 1).is_err());
    }

    #[test]
    fn the_profile_wins_and_empty_means_the_default() {
        let p = profile("MAX_TOP10_PCT=0.2\nMIN_LIQUIDITY_SOL=\n  # a comment\n\nAUTO_BUY=false\n");
        assert_eq!(p.fraction("MAX_TOP10_PCT", 0.35).unwrap(), 0.2);
        assert_eq!(p.amount("MIN_LIQUIDITY_SOL", 20.0).unwrap(), 20.0);
        assert!(!p.flag("AUTO_BUY", true).unwrap());
        assert_eq!(p.whole("MAX_CREATOR_TOKENS_24H", 1).unwrap(), 1); // in neither
    }

    #[test]
    fn the_ones_we_ship_are_valid() {
        for name in ["conservative", "moderate", "aggressive"] {
            let p = Profile::load(Path::new("../profiles"), name).unwrap();
            crate::load_filters(&p).unwrap();
            assert!(p.whole("AMOUNT_LAMPORTS", 0).unwrap() > 0, "{name}");
        }
    }
}
