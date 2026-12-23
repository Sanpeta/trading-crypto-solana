//! Finds the token launched by a Raydium AMM V4 pool creation.

use solana_sdk::bs58;
use solana_transaction_status::{
    option_serializer::OptionSerializer, EncodedConfirmedTransactionWithStatusMeta, EncodedTransaction,
    UiCompiledInstruction, UiInstruction, UiMessage,
};

pub const RAYDIUM_V4_PROGRAM_ID: &str = "675kPX9MHTjS2zt1qfr1NYHuzeLXfQM9H24wFSUt1Mp8";
/// Owns the vaults of every Raydium V4 pool.
const RAYDIUM_V4_AUTHORITY: &str = "5Q544fKrFoe6tsEbD7S8EmxGTJYAKtTVhAW5Q5pge4j1";

const WSOL_MINT: &str = "So11111111111111111111111111111111111111112";
const USDC_MINT: &str = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v";
const USDT_MINT: &str = "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB";
/// What a new token is usually paired with; never the launched token itself.
const QUOTE_MINTS: [&str; 3] = [WSOL_MINT, USDC_MINT, USDT_MINT];

/// First data byte of the `initialize2` instruction.
const INITIALIZE2_TAG: u8 = 1;

/// Returns the mint launched by this transaction: the one that sits in the new
/// pool's vaults next to SOL or a stablecoin.
///
/// Two simpler ways are wrong on real transactions:
/// - "first balance that isn't SOL" often finds the pool's LP mint;
/// - fixed positions in the instruction accounts break when a creator leaves
///   accounts out (19 instead of 21), which shifts the rest.
///
/// The vaults are the instruction accounts owned by the Raydium authority. The
/// LP mint never sits there. Returns None when no Raydium V4 pool is created,
/// or when the launched token is ambiguous (none or both sides are known quotes).
pub fn find_new_token(tx: &EncodedConfirmedTransactionWithStatusMeta) -> Option<String> {
    let EncodedTransaction::Json(ui_tx) = &tx.transaction.transaction else {
        return None;
    };
    let UiMessage::Raw(message) = &ui_tx.message else {
        return None;
    };
    let meta = tx.transaction.meta.as_ref()?;

    // Instructions index into: static keys, then loaded writable, then readonly.
    let mut keys: Vec<&str> = message.account_keys.iter().map(String::as_str).collect();
    if let OptionSerializer::Some(loaded) = &meta.loaded_addresses {
        keys.extend(loaded.writable.iter().chain(&loaded.readonly).map(String::as_str));
    }

    // The pool may be created directly or by another program (inner instruction).
    let inner = match &meta.inner_instructions {
        OptionSerializer::Some(groups) => groups.as_slice(),
        _ => &[],
    };
    let inner = inner.iter().flat_map(|g| &g.instructions).filter_map(|i| match i {
        UiInstruction::Compiled(c) => Some(c),
        UiInstruction::Parsed(_) => None,
    });

    let init = message.instructions.iter().chain(inner).find(|i| is_initialize2(i, &keys))?;
    let OptionSerializer::Some(balances) = &meta.post_token_balances else {
        return None;
    };

    let mut tokens: Vec<&str> = balances
        .iter()
        .filter(|b| init.accounts.contains(&b.account_index))
        .filter(|b| matches!(&b.owner, OptionSerializer::Some(owner) if owner == RAYDIUM_V4_AUTHORITY))
        .map(|b| b.mint.as_str())
        .filter(|mint| !QUOTE_MINTS.contains(mint))
        .collect();
    tokens.sort_unstable();
    tokens.dedup();
    match tokens[..] {
        [token] => Some(token.to_string()),
        _ => None,
    }
}

/// Swaps in the same transaction use the same program and a similar number of
/// accounts, so the instruction tag is what tells them apart.
fn is_initialize2(ix: &UiCompiledInstruction, keys: &[&str]) -> bool {
    keys.get(ix.program_id_index as usize) == Some(&RAYDIUM_V4_PROGRAM_ID)
        && bs58::decode(&ix.data).into_vec().ok().and_then(|d| d.first().copied()) == Some(INITIALIZE2_TAG)
}

#[cfg(test)]
mod tests {
    use super::*;

    // Real mainnet transactions (getTransaction, json encoding), without the
    // logs and the lookup table references, which nothing here reads.
    fn load(raw: &str) -> EncodedConfirmedTransactionWithStatusMeta {
        serde_json::from_str(raw).expect("fixture must parse")
    }

    /// What the scanner used to publish.
    fn first_non_quote_balance(tx: &EncodedConfirmedTransactionWithStatusMeta) -> &str {
        let OptionSerializer::Some(balances) = &tx.transaction.meta.as_ref().unwrap().post_token_balances else {
            panic!("no balances")
        };
        balances.iter().map(|b| b.mint.as_str()).find(|m| !QUOTE_MINTS.contains(m)).unwrap()
    }

    #[test]
    fn picks_the_token_when_the_lp_mint_is_listed_first() {
        let tx = load(include_str!("../tests/fixtures/pool_lp_mint_listed_first.json"));
        let token = include_str!("../tests/fixtures/pool_lp_mint_listed_first.token.txt").trim();
        assert_eq!(find_new_token(&tx).as_deref(), Some(token));
        assert_ne!(first_non_quote_balance(&tx), token, "the fixture must reproduce the old bug");
    }

    #[test]
    fn picks_the_token_when_the_instruction_omits_accounts() {
        let tx = load(include_str!("../tests/fixtures/pool_19_accounts.json"));
        let token = include_str!("../tests/fixtures/pool_19_accounts.token.txt").trim();
        assert_eq!(find_new_token(&tx).as_deref(), Some(token));
    }

    #[test]
    fn picks_the_token_in_a_versioned_transaction() {
        let tx = load(include_str!("../tests/fixtures/pool_v0.json"));
        let token = include_str!("../tests/fixtures/pool_v0.token.txt").trim();
        assert_eq!(find_new_token(&tx).as_deref(), Some(token));
    }

    #[test]
    fn version_1_transactions_parse_and_swaps_are_not_pools() {
        let tx = load(include_str!("../tests/fixtures/swap_v1.json"));
        assert_eq!(find_new_token(&tx), None);
    }
}
