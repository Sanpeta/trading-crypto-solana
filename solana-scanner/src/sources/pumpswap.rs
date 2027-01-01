//! Pump.fun graduations: tokens that filled their bonding curve and moved to a
//! PumpSwap pool.

use super::{Parsed, PoolSource, Tx, QUOTE_MINTS};
use solana_sdk::pubkey::Pubkey;
use std::str::FromStr;

const PUMPSWAP_PROGRAM: &str = "pAMMBay6oceH9fJKBRHGP5D4bD4sWpmSwMn52FMfXEA";
const PUMPFUN_PROGRAM: &str = "6EF8rrecthR5Dkzon8Nwu78hRvfCKubJ14M5uBEwF6P";
/// Used by Pump.fun in every migration and nowhere else. Watching the PumpSwap
/// program instead would deliver every swap on the exchange.
const MIGRATION_ACCOUNT: &str = "39azUYFWPz3VHgKCf3VChUwbpURdCHRxjWVowf5jUJjg";

/// Anchor discriminator: sha256("global:create_pool")[..8].
const CREATE_POOL: &[u8] = &[0xe9, 0x92, 0xd1, 0x8e, 0xcf, 0x68, 0x40, 0xbc];
// Account positions in `create_pool`. Anchor enforces the order.
const CREATOR: usize = 2;
const BASE_MINT: usize = 3;
const QUOTE_MINT: usize = 4;

pub struct PumpSwap;

impl PoolSource for PumpSwap {
    fn name(&self) -> &'static str {
        "pumpswap"
    }

    fn signal_source(&self) -> &'static str {
        "pumpswap_create_pool"
    }

    fn watch(&self) -> &'static str {
        MIGRATION_ACCOUNT
    }

    /// Many bots race to migrate the same token: the losers' transactions
    /// succeed, but do nothing. Everything else is worth fetching.
    fn may_create_pool(&self, logs: &[String]) -> bool {
        !logs.iter().any(|log| log.contains("Bonding curve already migrated"))
    }

    fn find_token(&self, tx: &Tx) -> Result<String, String> {
        let parsed = Parsed::new(tx).ok_or("unexpected transaction format")?;
        let (ix, data) = parsed.find(PUMPSWAP_PROGRAM, CREATE_POOL).ok_or("does not create a PumpSwap pool")?;
        let account = |n| parsed.account(ix, n).ok_or("create_pool com contas faltando");
        let (creator, base, quote) = (account(CREATOR)?, account(BASE_MINT)?, account(QUOTE_MINT)?);

        // Anyone can open a PumpSwap pool. Only Pump.fun can sign as this
        // creator, and it always uses index 0.
        let index = data.get(8..10).map(|b| u16::from_le_bytes([b[0], b[1]]));
        if index != Some(0) || pool_authority(base).as_deref() != Some(creator) {
            return Err(format!("the pool of {base} did not come from a Pump.fun graduation"));
        }
        // Seen in 10 of 54 real graduations: the pool is priced in a worthless
        // token, usually one *named* "SOL".
        if !QUOTE_MINTS.contains(&quote) {
            return Err(format!("{base} is priced in {quote}, which is not SOL, USDC or USDT (possible scam)"));
        }
        Ok(base.to_string())
    }
}

fn pool_authority(mint: &str) -> Option<String> {
    let mint = Pubkey::from_str(mint).ok()?;
    let program = Pubkey::from_str(PUMPFUN_PROGRAM).ok()?;
    Some(Pubkey::find_program_address(&[b"pool-authority", mint.as_ref()], &program).0.to_string())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::sources::fixture;

    #[test]
    fn finds_graduated_tokens() {
        let token = include_str!("../../tests/fixtures/pumpswap_graduation.token.txt").trim();
        assert_eq!(PumpSwap.find_token(&fixture!("pumpswap_graduation")).as_deref(), Ok(token));
        let token = include_str!("../../tests/fixtures/pumpswap_graduation_v1.token.txt").trim();
        assert_eq!(PumpSwap.find_token(&fixture!("pumpswap_graduation_v1")).as_deref(), Ok(token));
    }

    #[test]
    fn rejects_pools_priced_in_a_fake_sol() {
        let error = PumpSwap.find_token(&fixture!("pumpswap_fake_sol")).unwrap_err();
        assert!(error.contains("possible scam"), "{error}");
    }

    #[test]
    fn rejects_pools_not_created_by_pump_fun() {
        // The same graduation, with the creator swapped for another account.
        let raw = include_str!("../../tests/fixtures/pumpswap_graduation.json");
        let token = include_str!("../../tests/fixtures/pumpswap_graduation.token.txt").trim();
        let forged = raw.replace(&pool_authority(token).unwrap(), MIGRATION_ACCOUNT);
        assert_ne!(raw, forged);
        let error = PumpSwap.find_token(&serde_json::from_str(&forged).unwrap()).unwrap_err();
        assert!(error.contains("did not come from"), "{error}");
    }

    #[test]
    fn skips_migrations_that_did_nothing() {
        let logs = |l: &str| vec!["Program log: Instruction: MigrateV2".to_string(), l.to_string()];
        assert!(!PumpSwap.may_create_pool(&logs("Program log: Bonding curve already migrated")));
        assert!(PumpSwap.may_create_pool(&logs("Log truncated")));
    }
}
