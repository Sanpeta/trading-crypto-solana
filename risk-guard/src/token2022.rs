//! Token-2022 mints: which extensions a token has, and which are harmless.

use anyhow::{anyhow, Result};

/// `ALLOW_TOKEN_2022`.
#[derive(Debug, Clone, Copy, PartialEq)]
pub enum Policy {
    /// `false` (default): reject every Token-2022 mint.
    Reject,
    /// `safe`: accept only mints whose extensions are all harmless.
    SafeOnly,
    /// `true`: accept every Token-2022 mint, whatever its extensions do.
    AllowAll,
}

impl Policy {
    /// Anything unrecognized means the strictest policy.
    pub fn parse(value: &str) -> Self {
        match value.trim().to_lowercase().as_str() {
            "safe" => Self::SafeOnly,
            "1" | "true" | "yes" => Self::AllowAll,
            _ => Self::Reject,
        }
    }
}

/// Extensions that only describe or group the token. Everything not listed is
/// treated as dangerous, including types that don't exist yet: others can tax
/// or block transfers, or take tokens out of the holder's wallet.
const HARMLESS: [&str; 6] =
    ["MetadataPointer", "TokenMetadata", "GroupPointer", "TokenGroup", "GroupMemberPointer", "TokenGroupMember"];

fn extension_name(kind: u16) -> String {
    let name = match kind {
        1 => "TransferFeeConfig",
        3 => "MintCloseAuthority",
        4 => "ConfidentialTransferMint",
        6 => "DefaultAccountState",
        9 => "NonTransferable",
        10 => "InterestBearingConfig",
        12 => "PermanentDelegate",
        14 => "TransferHook",
        16 => "ConfidentialTransferFeeConfig",
        18 => "MetadataPointer",
        19 => "TokenMetadata",
        20 => "GroupPointer",
        21 => "TokenGroup",
        22 => "GroupMemberPointer",
        23 => "TokenGroupMember",
        24 => "ConfidentialMintBurn",
        25 => "ScaledUiAmount",
        26 => "Pausable",
        other => return format!("Unknown({other})"),
    };
    name.to_string()
}

const BASE_MINT_LEN: usize = 82;
/// Mints are padded to the size of a token account, then one byte says which
/// of the two it is, then come the extensions: type u16, length u16, value.
const ACCOUNT_TYPE_OFFSET: usize = 165;
const ACCOUNT_TYPE_MINT: u8 = 1;

/// Names of the extensions in a mint account's data.
pub fn mint_extensions(data: &[u8]) -> Result<Vec<String>> {
    if data.len() == BASE_MINT_LEN {
        return Ok(vec![]);
    }
    if data.get(ACCOUNT_TYPE_OFFSET) != Some(&ACCOUNT_TYPE_MINT) {
        return Err(anyhow!("not a valid Token-2022 mint account ({} bytes)", data.len()));
    }
    let mut rest = &data[ACCOUNT_TYPE_OFFSET + 1..];
    let mut names = vec![];
    while let [t0, t1, tail @ ..] = rest {
        let kind = u16::from_le_bytes([*t0, *t1]);
        if kind == 0 {
            break; // unused space
        }
        let [l0, l1, tail @ ..] = tail else {
            return Err(anyhow!("truncated Token-2022 extension"));
        };
        let len = u16::from_le_bytes([*l0, *l1]) as usize;
        rest = tail.get(len..).ok_or_else(|| anyhow!("truncated Token-2022 extension"))?;
        names.push(extension_name(kind));
    }
    Ok(names)
}

/// The extensions that are not known to be harmless.
pub fn dangerous(extensions: &[String]) -> Vec<&str> {
    extensions.iter().map(String::as_str).filter(|e| !HARMLESS.contains(e)).collect()
}

#[cfg(test)]
mod tests {
    use super::*;

    fn mint_with(extensions: &[(u16, usize)]) -> Vec<u8> {
        let mut data = vec![0u8; ACCOUNT_TYPE_OFFSET];
        data.push(ACCOUNT_TYPE_MINT);
        for (kind, len) in extensions {
            data.extend(kind.to_le_bytes());
            data.extend((*len as u16).to_le_bytes());
            data.extend(vec![7u8; *len]);
        }
        data
    }

    #[test]
    fn policy_is_strict_by_default() {
        assert_eq!(Policy::parse("safe"), Policy::SafeOnly);
        assert_eq!(Policy::parse(" TRUE "), Policy::AllowAll);
        for v in ["", "false", "0", "sfae"] {
            assert_eq!(Policy::parse(v), Policy::Reject, "{v:?}");
        }
    }

    #[test]
    fn a_real_pump_fun_mint_is_harmless() {
        let hex = include_str!("../tests/fixtures/pumpfun_token2022_mint.hex").trim();
        let data: Vec<u8> = (0..hex.len()).step_by(2).map(|i| u8::from_str_radix(&hex[i..i + 2], 16).unwrap()).collect();
        let extensions = mint_extensions(&data).unwrap();
        assert_eq!(extensions, ["MetadataPointer", "TokenMetadata"]);
        assert!(dangerous(&extensions).is_empty());
    }

    #[test]
    fn dangerous_and_unknown_extensions_are_reported() {
        let extensions = mint_extensions(&mint_with(&[(18, 64), (14, 64), (12, 32), (999, 3)])).unwrap();
        assert_eq!(dangerous(&extensions), ["TransferHook", "PermanentDelegate", "Unknown(999)"]);
    }

    #[test]
    fn malformed_data_is_an_error_not_a_pass() {
        let mut cut = mint_with(&[(14, 64)]);
        cut.truncate(cut.len() - 1);
        assert!(mint_extensions(&cut).is_err());
        assert!(mint_extensions(&[0; 120]).is_err());
        assert!(mint_extensions(&[0; 82]).unwrap().is_empty());
    }

    #[test]
    fn padding_after_the_extensions_is_ignored() {
        let mut data = mint_with(&[(18, 64)]);
        data.extend([0; 10]);
        assert_eq!(mint_extensions(&data).unwrap(), ["MetadataPointer"]);
    }
}
