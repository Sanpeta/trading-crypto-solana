//! Raydium AMM V4 pool creations (`initialize2`).

use super::{Parsed, PoolSource, Tx, QUOTE_MINTS};
use solana_transaction_status::option_serializer::OptionSerializer;

const PROGRAM: &str = "675kPX9MHTjS2zt1qfr1NYHuzeLXfQM9H24wFSUt1Mp8";
/// Owns the vaults of every Raydium V4 pool.
const AUTHORITY: &str = "5Q544fKrFoe6tsEbD7S8EmxGTJYAKtTVhAW5Q5pge4j1";
/// First data byte of `initialize2`. Swaps have a similar number of accounts,
/// so this is what tells them apart.
const INITIALIZE2: &[u8] = &[1];

pub struct RaydiumV4;

impl PoolSource for RaydiumV4 {
    fn name(&self) -> &'static str {
        "raydium_v4"
    }

    fn signal_source(&self) -> &'static str {
        "raydium_initialize2"
    }

    fn watch(&self) -> &'static str {
        PROGRAM
    }

    fn may_create_pool(&self, logs: &[String]) -> bool {
        logs.iter().any(|log| log.contains("initialize2"))
    }

    /// The token is the mint that sits in the new pool's vaults next to SOL or
    /// a stablecoin.
    ///
    /// Two simpler ways are wrong on real transactions:
    /// - "first balance that isn't SOL" often finds the pool's LP mint;
    /// - fixed positions in the instruction accounts break when a creator
    ///   leaves accounts out (19 instead of 21), which shifts the rest.
    ///
    /// The vaults are the instruction accounts owned by the Raydium authority.
    /// The LP mint never sits there.
    fn find_token(&self, tx: &Tx) -> Result<String, String> {
        let parsed = Parsed::new(tx).ok_or("unexpected transaction format")?;
        let (init, _) = parsed.find(PROGRAM, INITIALIZE2).ok_or("does not create a Raydium V4 pool")?;
        let OptionSerializer::Some(balances) = &parsed.meta.post_token_balances else {
            return Err("transaction without token balances".into());
        };

        let mut tokens: Vec<&str> = balances
            .iter()
            .filter(|b| init.accounts.contains(&b.account_index))
            .filter(|b| matches!(&b.owner, OptionSerializer::Some(owner) if owner == AUTHORITY))
            .map(|b| b.mint.as_str())
            .filter(|mint| !QUOTE_MINTS.contains(mint))
            .collect();
        tokens.sort_unstable();
        tokens.dedup();
        match tokens[..] {
            [token] => Ok(token.to_string()),
            [] => Err("pool sem token novo".into()),
            _ => Err("pool without SOL, USDC or USDT: can't tell which token is new".into()),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::sources::fixture;

    /// What the scanner used to publish.
    fn first_non_quote_balance(tx: &Tx) -> &str {
        let OptionSerializer::Some(balances) = &tx.transaction.meta.as_ref().unwrap().post_token_balances else {
            panic!("no balances")
        };
        balances.iter().map(|b| b.mint.as_str()).find(|m| !QUOTE_MINTS.contains(m)).unwrap()
    }

    #[test]
    fn picks_the_token_when_the_lp_mint_is_listed_first() {
        let tx = fixture!("pool_lp_mint_listed_first");
        let token = include_str!("../../tests/fixtures/pool_lp_mint_listed_first.token.txt").trim();
        assert_eq!(RaydiumV4.find_token(&tx).as_deref(), Ok(token));
        assert_ne!(first_non_quote_balance(&tx), token, "the fixture must reproduce the old bug");
    }

    #[test]
    fn picks_the_token_when_the_instruction_omits_accounts() {
        let token = include_str!("../../tests/fixtures/pool_19_accounts.token.txt").trim();
        assert_eq!(RaydiumV4.find_token(&fixture!("pool_19_accounts")).as_deref(), Ok(token));
    }

    #[test]
    fn picks_the_token_in_a_versioned_transaction() {
        let token = include_str!("../../tests/fixtures/pool_v0.token.txt").trim();
        assert_eq!(RaydiumV4.find_token(&fixture!("pool_v0")).as_deref(), Ok(token));
    }
}
