//! Places where new tokens appear. To add one: implement `PoolSource` in its
//! own file and list it in `ALL`.

mod pumpswap;
mod raydium_v4;

use solana_sdk::bs58;
use solana_transaction_status::{
    option_serializer::OptionSerializer, EncodedConfirmedTransactionWithStatusMeta, EncodedTransaction,
    UiCompiledInstruction, UiInstruction, UiMessage, UiTransactionStatusMeta,
};

pub type Tx = EncodedConfirmedTransactionWithStatusMeta;

const WSOL_MINT: &str = "So11111111111111111111111111111111111111112";
const USDC_MINT: &str = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v";
const USDT_MINT: &str = "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB";
/// What a new token is really priced in. Always compare addresses: tokens
/// *named* "SOL" are a known way to fake a pool's value.
const QUOTE_MINTS: [&str; 3] = [WSOL_MINT, USDC_MINT, USDT_MINT];

pub trait PoolSource: Send + Sync {
    /// Value used in `SCANNER_SOURCES`.
    fn name(&self) -> &'static str;
    /// Value of `source` in the published signal.
    fn signal_source(&self) -> &'static str;
    /// Account whose transactions are watched. Prefer one that only appears in
    /// pool creations: watching a whole AMM means receiving every swap.
    fn watch(&self) -> &'static str;
    /// Cheap check on the logs, before fetching the transaction. Logs can be
    /// truncated, so when in doubt say yes and let `find_token` decide.
    fn may_create_pool(&self, logs: &[String]) -> bool;
    /// The launched token, or why this transaction is not a launch.
    fn find_token(&self, tx: &Tx) -> Result<String, String>;
}

pub type Source = &'static dyn PoolSource;

const ALL: [Source; 2] = [&raydium_v4::RaydiumV4, &pumpswap::PumpSwap];

/// Without `SCANNER_SOURCES`, only what the scanner always watched: an update
/// must not make a running bot trade many more tokens on its own.
const DEFAULT: &str = "raydium_v4";

/// Parses `SCANNER_SOURCES` (comma-separated names).
pub fn parse(list: &str) -> Result<Vec<Source>, String> {
    let list = if list.trim().is_empty() { DEFAULT } else { list };
    let mut out: Vec<Source> = vec![];
    for name in list.split(',').map(str::trim).filter(|n| !n.is_empty()) {
        let source = ALL.into_iter().find(|s| s.name() == name).ok_or_else(|| {
            format!("SCANNER_SOURCES: fonte desconhecida \"{name}\" (existem: {})", ALL.map(|s| s.name()).join(", "))
        })?;
        if !out.iter().any(|s| s.name() == name) {
            out.push(source);
        }
    }
    Ok(out)
}

/// A transaction's instructions, with the accounts they point to.
struct Parsed<'a> {
    keys: Vec<&'a str>,
    instructions: Vec<&'a UiCompiledInstruction>,
    meta: &'a UiTransactionStatusMeta,
}

impl<'a> Parsed<'a> {
    fn new(tx: &'a Tx) -> Option<Self> {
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

        // Pools are often created by another program, as an inner instruction.
        let mut instructions: Vec<&UiCompiledInstruction> = message.instructions.iter().collect();
        if let OptionSerializer::Some(groups) = &meta.inner_instructions {
            instructions.extend(groups.iter().flat_map(|g| &g.instructions).filter_map(|i| match i {
                UiInstruction::Compiled(c) => Some(c),
                UiInstruction::Parsed(_) => None,
            }));
        }
        Some(Self { keys, instructions, meta })
    }

    /// First call to `program` whose data starts with `tag`, and its data.
    fn find(&self, program: &str, tag: &[u8]) -> Option<(&'a UiCompiledInstruction, Vec<u8>)> {
        self.instructions.iter().find_map(|ix| {
            if self.keys.get(ix.program_id_index as usize) != Some(&program) {
                return None;
            }
            let data = bs58::decode(&ix.data).into_vec().ok()?;
            data.starts_with(tag).then_some((*ix, data))
        })
    }

    /// Address of the n-th account of an instruction.
    fn account(&self, ix: &UiCompiledInstruction, n: usize) -> Option<&'a str> {
        self.keys.get(*ix.accounts.get(n)? as usize).copied()
    }
}

/// Real mainnet transactions (getTransaction, json encoding), without the logs
/// and the lookup table references, which nothing here reads.
#[cfg(test)]
macro_rules! fixture {
    ($name:literal) => {
        serde_json::from_str::<$crate::sources::Tx>(include_str!(concat!("../../tests/fixtures/", $name, ".json")))
            .expect("fixture must parse")
    };
}
#[cfg(test)]
pub(crate) use fixture;

#[cfg(test)]
mod tests {
    use super::*;

    fn names(list: &str) -> Vec<&'static str> {
        parse(list).unwrap().iter().map(|s| s.name()).collect()
    }

    #[test]
    fn sources_are_chosen_by_name() {
        assert_eq!(names(""), ["raydium_v4"]);
        assert_eq!(names(" pumpswap , raydium_v4,pumpswap,"), ["pumpswap", "raydium_v4"]);
        let error = parse("raydium_v4,pumpfum").err().unwrap();
        assert!(error.contains("pumpfum") && error.contains("pumpswap"), "{error}");
    }

    #[test]
    fn sources_ignore_each_other_s_pools() {
        assert!(raydium_v4::RaydiumV4.find_token(&fixture!("pumpswap_graduation")).is_err());
        assert!(pumpswap::PumpSwap.find_token(&fixture!("pool_v0")).is_err());
    }

    #[test]
    fn version_1_swaps_parse_and_are_not_launches() {
        let tx = fixture!("swap_v1");
        assert!(ALL.iter().all(|s| s.find_token(&tx).is_err()));
    }
}
