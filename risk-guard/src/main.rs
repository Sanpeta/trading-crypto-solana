mod flags;
mod jupiter;
mod profile;
mod retry;
mod streams;
mod token2022;

use anyhow::{anyhow, Context, Result};
use dotenvy::dotenv;
use flags::{Findings, Flag, Severity::*};
use jupiter::{Jupiter, QuoteError};
use profile::Profile;
use log::{error, info, warn};
use serde::{Deserialize, Serialize};
use solana_client::{
    nonblocking::rpc_client::RpcClient,
    rpc_config::RpcTransactionConfig,
    rpc_request::TokenAccountsFilter,
};
use solana_commitment_config::CommitmentConfig;
use solana_sdk::{pubkey::Pubkey, signature::Signature};
use solana_transaction_status::{
    option_serializer::OptionSerializer, EncodedConfirmedTransactionWithStatusMeta, EncodedTransaction, UiMessage,
    UiTransactionEncoding,
};
use std::{
    collections::{HashMap, HashSet},
    str::FromStr,
    sync::Arc,
    time::{Duration, Instant},
};

const WSOL_MINT: &str = "So11111111111111111111111111111111111111112";
const USDC_MINT: &str = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v";
const USDT_MINT: &str = "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB";

// SPL Token program ids
const TOKEN_PROGRAM_ID: &str = "TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA";
const TOKEN_2022_PROGRAM_ID: &str = "TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb";

// Incinerator (burn/dead address)
const INCINERATOR: &str = "1nc1nerator11111111111111111111111111111111";

// Owners whose token accounts hold liquidity, not a "whale" position.
// They are excluded from the top-10 concentration check.
const DEFAULT_EXCLUDED_HOLDER_OWNERS: &[&str] = &[
    RAYDIUM_V4_AUTHORITY, // pool vaults
    INCINERATOR,
];

const PUMPFUN_PROGRAM: &str = "6EF8rrecthR5Dkzon8Nwu78hRvfCKubJ14M5uBEwF6P";
const PUMPSWAP_PROGRAM: &str = "pAMMBay6oceH9fJKBRHGP5D4bD4sWpmSwMn52FMfXEA";
const ASSOCIATED_TOKEN_PROGRAM: &str = "ATokenGPvbdGVxr1b2hvZbsiqW5xWH25efTNsLJA8knL";
const RAYDIUM_V4_AUTHORITY: &str = "5Q544fKrFoe6tsEbD7S8EmxGTJYAKtTVhAW5Q5pge4j1";

#[derive(Debug, Clone, Serialize, Deserialize)]
struct RawSignal {
    mint: String,
    sig: Option<String>,
    source: Option<String>,
}

#[derive(Debug, Clone, Serialize)]
struct Decision {
    mint: String,
    sig: Option<String>,
    source: Option<String>, // where the scanner saw it, e.g. "pumpswap_create_pool"
    pass: bool,
    auto_buy: bool, // false: nothing was bought, someone has to decide
    #[serde(skip_serializing_if = "Option::is_none")]
    profile: Option<String>,
    score: i32,
    blocked_by: Vec<&'static str>, // codes of the filters that rejected it
    flags: Vec<Flag>,              // everything the analysis noticed
    reasons: Vec<String>,          // the messages of the flags
    metrics: Metrics,
}

#[derive(Debug, Clone, Serialize, Default)]
struct Metrics {
    name: Option<String>, // as the creator wrote it: says nothing about the token
    symbol: Option<String>,
    token_program: String,
    token_extensions: Vec<String>, // Token-2022 only
    mint_authority: Option<String>,
    freeze_authority: Option<String>,
    supply_raw: String,
    decimals: u8,
    top10_pct: Option<f64>,
    pool_pct: Option<f64>, // share held by excluded owners (pool vaults, incinerator)
    creator: Option<String>,       // who launched it (Pump.fun tokens)
    creator_pct: Option<f64>,      // share of the supply the creator still holds
    creator_tokens_24h: Option<u64>, // tokens of this creator seen in 24h, this one included
    dev_wallet_pct: Option<f64>,   // same, for DEV_WALLET_PUBKEY
    price_usd: Option<f64>, // what one token costs in this quote, impact included
    ultra_price_impact: Option<f64>,
    ultra_slippage_bps: Option<i32>,
    ultra_fees_sol: Option<FeesSol>,
    round_trip_loss: Option<f64>, // lost by buying and selling right away
    liquidity_sol: Option<f64>, // SOL in the token's launch pool right now
    lp_mint_guess: Option<String>,
    lp_locked_pct: Option<f64>, // share held by incinerator (best-effort)
}

#[derive(Debug, Clone, Serialize)]
struct FeesSol {
    signature: f64,
    priority: f64,
    rent: f64,
    est_total_in_plus_fees: f64, // if input is SOL
}

/// What a profile can change.
#[derive(Debug, Clone)]
struct Filters {
    auto_buy: bool, // false: publish the decision and let a person buy
    amount_lamports: u64,
    require_lp_locked: bool,
    min_lp_locked_pct: f64,
    max_top10_pct: f64,
    max_price_impact: f64,
    max_dev_wallet_pct: f64,
    max_creator_tokens: u64,  // 0 = don't check
    max_round_trip_loss: f64, // 0 = don't check
    min_liquidity_sol: f64,   // 0 = don't check
}

fn load_filters(p: &Profile) -> Result<Filters> {
    Ok(Filters {
        auto_buy: p.flag("AUTO_BUY", true)?,
        amount_lamports: p.whole("AMOUNT_LAMPORTS", 1_000_000)?,
        require_lp_locked: p.flag("REQUIRE_LP_LOCKED", false)?,
        min_lp_locked_pct: p.fraction("MIN_LP_LOCKED_PCT", 0.95)?,
        max_top10_pct: p.fraction("MAX_TOP10_PCT", 0.35)?,
        max_price_impact: p.fraction("MAX_PRICE_IMPACT", 0.15)?,
        max_dev_wallet_pct: p.fraction("MAX_DEV_WALLET_PCT", 0.03)?,
        max_creator_tokens: p.whole("MAX_CREATOR_TOKENS_24H", 1)?,
        max_round_trip_loss: p.fraction("MAX_ROUND_TRIP_LOSS", 0.15)?,
        min_liquidity_sol: p.amount("MIN_LIQUIDITY_SOL", 20.0)?,
    })
}

#[derive(Debug, Clone)]
struct Settings {
    profile: Option<String>,
    rpc_url: String,

    ch_raw: String,
    ch_pass: String,
    ch_reject: String,
    ch_decisions: String,

    input_mint: String,

    taker_pubkey: String,
    jup_base: String, // https://api.jup.ag
    jup_api_key: String,

    f: Filters,

    allow_token_2022: token2022::Policy, // never from a profile
    excluded_holder_owners: HashSet<Pubkey>,

    // optional
    dev_wallet: Option<String>,

    cooldown_secs: u64,
}

/// Strips the query string (where providers like Helius put the API key)
/// so the URL can be logged safely.
fn redact_url(url: &str) -> String {
    match url.split_once('?') {
        Some((base, _)) => format!("{base}?<redacted>"),
        None => url.to_string(),
    }
}

/// Removes API keys from text before it is logged. RPC providers put the key
/// in the URL query (`?api-key=...`) and HTTP client errors echo the full URL.
fn scrub_secrets(text: &str) -> String {
    const MARKERS: [&str; 4] = ["api-key=", "api_key=", "apikey=", "token="];
    let mut out = String::with_capacity(text.len());
    let mut rest = text;
    'outer: while !rest.is_empty() {
        let lower = rest.to_ascii_lowercase();
        let hit = MARKERS
            .iter()
            .filter_map(|m| lower.find(m).map(|i| (i, m.len())))
            .min_by_key(|(i, _)| *i);
        match hit {
            Some((i, len)) => {
                out.push_str(&rest[..i + len]);
                out.push_str("<redacted>");
                let after = &rest[i + len..];
                let end = after
                    .find(|c: char| matches!(c, '&' | ')' | ' ' | '"' | '\'' | '\n' | ';' | ','))
                    .unwrap_or(after.len());
                rest = &after[end..];
            }
            None => {
                out.push_str(rest);
                break 'outer;
            }
        }
    }
    out
}

fn parse_excluded_owners(extra: &str) -> Result<HashSet<Pubkey>> {
    DEFAULT_EXCLUDED_HOLDER_OWNERS
        .iter()
        .copied()
        .chain(extra.split(',').map(str::trim).filter(|v| !v.is_empty()))
        .map(|v| Pubkey::from_str(v).with_context(|| format!("EXCLUDED_HOLDER_OWNERS: invalid pubkey {v}")))
        .collect()
}

fn load_settings() -> Result<Settings> {
    let p = Profile::from_env()?;
    let env_string = |key: &str, default: &str| p.text(key, default);
    let rpc_url = env_string("SOLANA_RPC_URL", "");
    if rpc_url.is_empty() {
        return Err(anyhow!("SOLANA_RPC_URL is not set"));
    }

    let ch_raw = env_string("TRADE_SIGNAL_RAW_CHANNEL", "trade_signal_raw");
    let ch_pass = env_string("TRADE_SIGNAL_CHANNEL", "trade_signal");
    let ch_reject = env_string("TRADE_REJECT_CHANNEL", "trade_reject");
    let ch_decisions = env_string("TRADE_DECISIONS_CHANNEL", "trade_decisions");

    let input_mint = env_string("INPUT_MINT", WSOL_MINT);

    // Optional: without a taker Ultra returns a plain quote (enough for the checks).
    let taker_pubkey = env_string("RISK_TAKER_PUBKEY", "");

    let mut jup_base = env_string("JUP_BASE", "https://api.jup.ag");
    jup_base = jup_base.trim_end_matches('/').to_string();
    jup_base = jup_base.trim_end_matches("/ultra").to_string();
    let jup_api_key = env_string("JUP_API_KEY", "");

    Ok(Settings {
        profile: p.name.clone(),
        rpc_url,
        ch_raw,
        ch_pass,
        ch_reject,
        ch_decisions,
        input_mint,
        taker_pubkey,
        jup_base,
        jup_api_key,

        f: load_filters(&p)?,
        allow_token_2022: token2022::Policy::parse(&env_string("ALLOW_TOKEN_2022", "false")),
        excluded_holder_owners: parse_excluded_owners(&env_string("EXCLUDED_HOLDER_OWNERS", ""))?,

        dev_wallet: {
            let v = env_string("DEV_WALLET_PUBKEY", "");
            if v.is_empty() { None } else { Some(v) }
        },

        cooldown_secs: p.whole("MINT_COOLDOWN_SECS", 600)?,
    })
}

#[tokio::main]
async fn main() -> Result<()> {
    dotenv().ok();
    env_logger::init();

    let s = load_settings()?;
    info!("🛡️ Risk guard starting");
    info!("Redis: {}", streams::redis_address());
    info!("RPC: {}", redact_url(&s.rpc_url));
    info!("Raw channel: {} -> Pass: {}", s.ch_raw, s.ch_pass);
    if let Some(name) = &s.profile {
        info!("Profile: {name} {:?}", s.f);
    }
    if !s.f.auto_buy {
        info!("AUTO_BUY=false: approved tokens are announced, not bought");
    }

    // `confirmed`, not the default `finalized`: that one is ~13s behind, and in
    // that time a new pool can be created, or emptied.
    let rpc = Arc::new(RpcClient::new_with_commitment(s.rpc_url.clone(), CommitmentConfig::confirmed()));
    let jup = Arc::new(Jupiter {
        http: reqwest::Client::builder().timeout(Duration::from_secs(6)).build().context("reqwest build")?,
        base: s.jup_base.clone(),
        api_key: s.jup_api_key.clone(),
    });

    // Redis: one connection for the blocking XREADGROUP, one for publish/ack
    // (a blocking read would otherwise delay every publish behind it).
    let rclient = streams::open_client()?;
    let mut read_conn = rclient.get_multiplexed_async_connection().await?;
    let pub_conn = rclient.get_multiplexed_async_connection().await?;
    let bus = streams::StreamCfg::from_env();

    const GROUP: &str = "risk-guard";
    let consumer = streams::consumer_name();
    streams::ensure_group(&mut read_conn, &s.ch_raw, GROUP).await?;
    info!("📥 stream={} group={GROUP} consumer={consumer}", s.ch_raw);

    // cooldown map (mint -> last_processed)
    let cooldown = Arc::new(tokio::sync::Mutex::new(HashMap::<String, Instant>::new()));

    // own pending messages first (cursor = last pending id seen, starting at
    // "0"), then new ones (">"). Advancing the cursor matters: acks happen in
    // spawned tasks, so re-reading from "0" would deliver the same pending
    // message again before it is acked.
    let mut cursor = String::from("0");
    loop {
        let batch = match streams::read_group(&mut read_conn, &s.ch_raw, GROUP, &consumer, &cursor, 5_000).await {
            Ok(b) => b,
            Err(e) => {
                error!("XREADGROUP {}: {} (retrying)", s.ch_raw, scrub_secrets(&e.to_string()));
                tokio::time::sleep(Duration::from_secs(1)).await;
                continue;
            }
        };
        cursor = streams::next_cursor(&cursor, &batch);

        for (id, payload) in batch {
            let rpc = rpc.clone();
            let jup = jup.clone();
            let s = s.clone();
            let bus = bus.clone();
            let cooldown = cooldown.clone();
            let mut con = pub_conn.clone();

            tokio::spawn(async move {
                if let Err(e) = handle_one(payload, &rpc, &jup, &s, &bus, cooldown, &mut con).await {
                    error!("token not handled: {}", scrub_secrets(&format!("{e:?}")));
                }
                // ack after handling: a crash mid-analysis re-delivers the mint
                if let Err(e) = streams::ack(&mut con, &s.ch_raw, GROUP, &id).await {
                    error!("XACK {id}: {e}");
                }
            });
        }
    }
}

/// RPC reads are repeated for a while: a pool a few seconds old may not be
/// visible on every node yet, and losing a token to a timeout helps nobody.
const RPC: retry::Backoff = retry::Backoff {
    first: Duration::from_millis(300),
    max: Duration::from_secs(2),
    give_up_after: Duration::from_secs(10),
};

/// Runs an RPC call until it works.
macro_rules! rpc {
    ($what:literal, $call:expr) => {
        retry::retry(RPC, || $call).await.map_err(|e| anyhow!("{}: {e}", $what))
    };
}

async fn handle_one(
    payload: String,
    rpc: &RpcClient,
    jup: &Jupiter,
    s: &Settings,
    bus: &streams::StreamCfg,
    cooldown: Arc<tokio::sync::Mutex<HashMap<String, Instant>>>,
    con: &mut redis::aio::MultiplexedConnection,
) -> Result<()> {
    let signal: RawSignal = serde_json::from_str(&payload)
        .unwrap_or_else(|_| RawSignal { mint: payload.trim().to_string(), sig: None, source: None });

    let mint_str = signal.mint.trim().to_string();
    if mint_str.is_empty() {
        return Ok(());
    }
    let mint = Pubkey::from_str(&mint_str).with_context(|| format!("invalid mint {mint_str:?}"))?;

    // the same mint can arrive more than once
    {
        let mut seen = cooldown.lock().await;
        let now = Instant::now();
        seen.retain(|_, t| now.duration_since(*t) < Duration::from_secs(s.cooldown_secs));
        if seen.contains_key(&mint_str) {
            info!("⏭️ {mint_str} was analyzed recently, skipping");
            return Ok(());
        }
        seen.insert(mint_str.clone(), now);
    }

    let mut found = Findings::default();
    let mut metrics = Metrics::default();
    if let Err(e) = analyze(&mint, signal.sig.as_deref(), rpc, jup, s, con, &mut found, &mut metrics).await {
        // A token that could not be analyzed is rejected out loud. Otherwise it
        // would vanish, and the records would look better than reality.
        found.flag(Critical, "analysis_failed", 0, format!("Could not read the token: {}", scrub_secrets(&format!("{e:#}"))));
    }

    let blocked_by = found.blocked_by();
    let decision = Decision {
        mint: mint_str,
        sig: signal.sig,
        source: signal.source,
        pass: blocked_by.is_empty(),
        auto_buy: s.f.auto_buy,
        profile: s.profile.clone(),
        score: found.score,
        blocked_by,
        reasons: found.reasons(),
        flags: found.flags,
        metrics,
    };

    // the full record first, then the verdict
    let json = serde_json::to_string(&decision)?;
    streams::publish(con, bus, &s.ch_decisions, &json).await?;
    if decision.pass {
        info!("✅ PASS {} | score={} | {:?}", decision.mint, decision.score, decision.reasons);
        if !s.f.auto_buy {
            return Ok(());
        }
        let buy = serde_json::json!({ "action": "BUY", "mint": decision.mint, "source": "risk-guard" });
        streams::publish(con, bus, &s.ch_pass, &buy.to_string()).await?;
    } else {
        warn!("❌ REJECT {} | {:?} | score={} | {:?}", decision.mint, decision.blocked_by, decision.score, decision.reasons);
        streams::publish(con, bus, &s.ch_reject, &json).await?;
    }
    Ok(())
}

/// Fills in the findings and the metrics as it goes, so that whatever was
/// learned before an error is kept.
#[allow(clippy::too_many_arguments)]
async fn analyze(
    mint: &Pubkey,
    sig: Option<&str>,
    rpc: &RpcClient,
    jup: &Jupiter,
    s: &Settings,
    con: &mut redis::aio::MultiplexedConnection,
    found: &mut Findings,
    metrics: &mut Metrics,
) -> Result<()> {
    // Being late costs money, so whatever doesn't need another answer first is
    // asked at the same time.
    let mint_str = mint.to_string();
    let (acct, supply, top, buy) = tokio::join!(
        async { rpc!("mint account", rpc.get_account(mint)) },
        async { rpc!("supply", rpc.get_token_supply(mint)) },
        async { rpc!("largest holders", rpc.get_token_largest_accounts(mint)) },
        jup.quote(&s.input_mint, &mint_str, s.f.amount_lamports, &s.taker_pubkey),
    );

    // --- 1) Mint account: token program, extensions, authorities
    let acct = acct?;
    metrics.token_program = acct.owner.to_string();
    let is_token_2022 = metrics.token_program == TOKEN_2022_PROGRAM_ID;
    if metrics.token_program != TOKEN_PROGRAM_ID && !is_token_2022 {
        found.flag(Critical, "not_a_token", 50, format!("Not owned by a token program (owner {})", metrics.token_program));
        return Ok(());
    }

    if is_token_2022 {
        (metrics.name, metrics.symbol) = token2022::name_and_symbol(&acct.data).unzip();
        // Read even when the policy ignores it: it is part of the report.
        let extensions = token2022::mint_extensions(&acct.data);
        if let Ok(names) = &extensions {
            metrics.token_extensions = names.clone();
        }
        let rejection = match s.allow_token_2022 {
            token2022::Policy::AllowAll => None,
            token2022::Policy::Reject => Some("Token-2022 mint, and ALLOW_TOKEN_2022=false".to_string()),
            token2022::Policy::SafeOnly => match &extensions {
                Err(e) => Some(format!("Token-2022 mint whose extensions can't be read: {e}")),
                Ok(names) => match token2022::dangerous(names)[..] {
                    [] => None,
                    ref bad => Some(format!("Token-2022 mint with dangerous extensions: {}", bad.join(", "))),
                },
            },
        };
        match rejection {
            Some(why) => found.flag(Critical, "token_2022", 40, why),
            None => found.good(2),
        }
    }

    let (mint_authority, freeze_authority, decimals) = parse_mint_authorities(&acct.data)?;
    metrics.mint_authority = mint_authority.map(|p| p.to_string());
    metrics.freeze_authority = freeze_authority.map(|p| p.to_string());
    metrics.decimals = decimals;
    match mint_authority {
        Some(_) => found.flag(Critical, "mint_authority", 80, "Mint authority is set: more supply can be created"),
        None => found.good(10),
    }
    match freeze_authority {
        Some(_) => found.flag(Critical, "freeze_authority", 60, "Freeze authority is set: your tokens can be frozen"),
        None => found.good(8),
    }

    // --- 2) Supply and top 10 concentration
    let supply = supply?;
    metrics.supply_raw = supply.amount.clone();
    metrics.decimals = supply.decimals;
    let supply_raw = supply.amount.parse::<u128>().unwrap_or(0);
    if supply_raw == 0 {
        found.flag(Warn, "no_supply", 30, "Supply is zero");
    }

    let top = top?;
    let holders = rpc!("holders", resolve_holders(rpc, &top))?;

    let graduation_pools = pumpswap_graduation_pools(mint);
    let graduated_to = holders.iter().find(|(owner, amount)| *amount > 0 && graduation_pools.contains(owner)).map(|(owner, _)| *owner);

    if supply_raw > 0 {
        let mut excluded = s.excluded_holder_owners.clone();
        excluded.extend(&graduation_pools);
        let (top10_pct, pool_pct) = holder_concentration(&holders, &excluded, supply_raw);
        metrics.top10_pct = Some(top10_pct);
        metrics.pool_pct = Some(pool_pct);
        if top10_pct > s.f.max_top10_pct {
            found.flag(Critical, "top10", 50, format!("Top 10 holders have {:.2}% > {:.2}%", top10_pct * 100.0, s.f.max_top10_pct * 100.0));
        } else {
            found.good(10);
        }
    }

    let sell = async {
        let tokens = buy.as_ref().ok()?.out_amount().filter(|n| *n > 0 && s.f.max_round_trip_loss > 0.0)?;
        Some(jup.quote(&mint_str, &s.input_mint, tokens, "").await.map(|q| q.out_amount().unwrap_or(0)))
    };
    let (creator, sell, pool) =
        tokio::join!(read_creator(rpc, con, mint, graduated_to, supply_raw), sell, read_pool(rpc, sig, graduated_to));

    // --- 3) Who is behind it
    let creator = creator?;
    metrics.creator = creator.wallet.map(|w| w.to_string());
    metrics.creator_pct = creator.share;
    metrics.creator_tokens_24h = creator.tokens_24h;
    if let (Some(dev_wallet), true) = (s.dev_wallet.as_deref().and_then(|w| Pubkey::from_str(w).ok()), supply_raw > 0) {
        if let Ok(held) = dev_wallet_token_raw(rpc, &dev_wallet, mint).await {
            metrics.dev_wallet_pct = Some(held as f64 / supply_raw as f64);
        }
    }
    judge_creator(metrics, s.f.max_dev_wallet_pct, s.f.max_creator_tokens, found);

    // --- 4) Can it be bought, and sold back?
    if let Ok(q) = &buy {
        if q.insufficient_funds() {
            found.flag(Info, "taker_without_funds", 0, "RISK_TAKER_PUBKEY can't pay for AMOUNT_LAMPORTS, using the quote only");
        }
        metrics.ultra_price_impact = q.impact();
        metrics.ultra_slippage_bps = q.slippage_bps;
        metrics.price_usd = q.price_usd(metrics.decimals);
        match metrics.ultra_price_impact {
            Some(impact) if impact > s.f.max_price_impact => {
                found.flag(Critical, "price_impact", 35, format!("Price impact is {:.2}% > {:.2}%", impact * 100.0, s.f.max_price_impact * 100.0));
            }
            Some(_) => found.good(8),
            None => found.flag(Warn, "no_price_impact", 3, "The quote has no price impact"),
        }
        if let (Some(signature), Some(priority), Some(rent)) =
            (q.signature_fee_lamports, q.prioritization_fee_lamports, q.rent_fee_lamports)
        {
            let sol = |lamports: u64| lamports as f64 / 1e9;
            let spent = if s.input_mint == WSOL_MINT { s.f.amount_lamports } else { 0 };
            metrics.ultra_fees_sol = Some(FeesSol {
                signature: sol(signature),
                priority: sol(priority),
                rent: sol(rent),
                est_total_in_plus_fees: sol(signature + priority + rent + spent),
            });
        }
    }
    judge_quotes(buy.as_ref().err(), sell, s, metrics, found);

    // --- 5) LP burned or locked (best effort), from the launch transaction
    if graduated_to.is_some() {
        // Pump.fun burns the pool's LP tokens when the token graduates, so
        // that liquidity can never be withdrawn. The LP mint can't show it:
        // burning takes its supply to zero, which looks like an empty pool.
        metrics.lp_locked_pct = Some(1.0);
        found.good(10);
    } else if let Some(tx) = &pool.launch_tx {
        metrics.lp_mint_guess = guess_lp_mint(tx, &mint_str);
        if let Some(lp_mint) = metrics.lp_mint_guess.as_deref() {
            if let Ok(locked) = lp_locked_pct_incinerator(rpc, lp_mint).await {
                metrics.lp_locked_pct = Some(locked);
                let message = || format!("LP burned or locked: {:.2}% < {:.2}%", locked * 100.0, s.f.min_lp_locked_pct * 100.0);
                if locked >= s.f.min_lp_locked_pct {
                    found.good(10);
                } else if s.f.require_lp_locked {
                    found.flag(Critical, "lp_not_locked", 40, message());
                } else {
                    found.flag(Warn, "lp_not_locked", 5, message() + " (REQUIRE_LP_LOCKED=false)");
                }
            }
        }
    } else if sig.is_none() && s.f.require_lp_locked {
        found.flag(Warn, "lp_unknown", 20, "REQUIRE_LP_LOCKED=true, but the signal has no launch transaction to check");
    }

    // --- 6) Liquidity: how much SOL can be taken out of the pool now
    metrics.liquidity_sol = pool.sol;
    if s.f.min_liquidity_sol > 0.0 {
        match low_liquidity(metrics.liquidity_sol, s.f.min_liquidity_sol) {
            Some(why) => found.flag(Critical, "liquidity", 40, why),
            None => found.good(5),
        }
    }
    Ok(())
}

#[derive(Default)]
struct Creator {
    wallet: Option<Pubkey>,
    share: Option<f64>, // of the supply
    tokens_24h: Option<u64>,
}

/// Who launched a graduated token, and what else is known about them.
async fn read_creator(
    rpc: &RpcClient,
    con: &mut redis::aio::MultiplexedConnection,
    mint: &Pubkey,
    graduation_pool: Option<Pubkey>,
    supply: u128,
) -> Result<Creator> {
    let Some(pool) = graduation_pool else { return Ok(Creator::default()) };
    let account = rpc!("pool account", rpc.get_account(&pool))?;
    let Some(wallet) = pool_coin_creator(&account.data) else { return Ok(Creator::default()) };
    // Some creators share their fees through a program address, which holds
    // nothing itself: that says nothing about the person.
    let share = if supply > 0 && wallet.is_on_curve() {
        let held = rpc!("creator balance", dev_wallet_token_raw(rpc, &wallet, mint))?;
        Some(held as f64 / supply as f64)
    } else {
        None
    };
    Ok(Creator { wallet: Some(wallet), share, tokens_24h: count_creator_tokens(con, &wallet, mint).await })
}

struct LaunchPool {
    launch_tx: Option<EncodedConfirmedTransactionWithStatusMeta>, // Raydium only
    sol: Option<f64>,
}

/// The SOL in the token's launch pool: its graduation pool, or the Raydium
/// pool created by transaction `sig`.
async fn read_pool(rpc: &RpcClient, sig: Option<&str>, graduation_pool: Option<Pubkey>) -> LaunchPool {
    let (launch_tx, vaults) = match graduation_pool {
        // A pool priced in something else has no SOL vault: can't be measured.
        Some(pool) => (None, Pubkey::from_str(WSOL_MINT).ok().and_then(|sol| associated_token_account(&pool, &sol).ok()).into_iter().collect()),
        None => {
            let tx = match sig.and_then(|v| Signature::from_str(v).ok()) {
                Some(sig) => rpc!("launch transaction", fetch_transaction(rpc, &sig))
                    .map_err(|e| warn!("{}", scrub_secrets(&e.to_string())))
                    .ok(),
                None => None,
            };
            let vaults = tx.as_ref().map(raydium_sol_vaults).unwrap_or_default();
            (tx, vaults)
        }
    };
    LaunchPool { sol: smallest_vault_sol(rpc, &vaults).await, launch_tx }
}

/// Creators who keep a large share can dump it on you, and the ones who launch
/// token after token almost always drain them: in 8.6 hours of graduations, 28
/// of their 33 tokens ended below 2 SOL, against 78 of 147 for the others.
fn judge_creator(metrics: &Metrics, max_share: f64, max_tokens: u64, found: &mut Findings) {
    match metrics.creator_pct.into_iter().chain(metrics.dev_wallet_pct).reduce(f64::max) {
        Some(share) if share > max_share => {
            found.flag(Critical, "creator_share", 25, format!("The creator holds {:.2}% > {:.2}%", share * 100.0, max_share * 100.0));
        }
        Some(_) => found.good(3),
        None => {}
    }
    if let Some(tokens) = metrics.creator_tokens_24h.filter(|n| max_tokens > 0 && *n > max_tokens) {
        found.flag(Critical, "serial_creator", 25, format!("The creator launched {tokens} tokens in 24h > {max_tokens}"));
    }
}

/// Buying is easy. `sell` is what selling the tokens right back would return
/// (None: not asked). Not knowing is treated like a no.
fn judge_quotes(
    buy_error: Option<&QuoteError>,
    sell: Option<Result<u64, QuoteError>>,
    s: &Settings,
    metrics: &mut Metrics,
    found: &mut Findings,
) {
    if let Some(e) = buy_error {
        found.flag(Critical, "no_quote", 10, format!("No quote to buy it: {}", scrub_secrets(&e.to_string())));
        return;
    }
    match sell {
        None => {}
        Some(Err(e @ QuoteError::NoTrade(_))) => {
            found.flag(Critical, "cannot_sell", 50, format!("It can't be sold back: {e}"));
        }
        Some(Err(e)) => found.flag(Critical, "no_quote", 10, format!("No quote to sell it back: {}", scrub_secrets(&e.to_string()))),
        Some(Ok(returned)) => {
            let loss = jupiter::round_trip_loss(s.f.amount_lamports, returned);
            metrics.round_trip_loss = Some(loss);
            if loss > s.f.max_round_trip_loss {
                let limit = s.f.max_round_trip_loss * 100.0;
                found.flag(Critical, "cannot_sell", 50, format!("Buying and selling back loses {:.2}% > {limit:.2}%", loss * 100.0));
            } else {
                found.good(5);
            }
        }
    }
}

/// How many tokens of this creator were seen in 24h, counting this one. Only
/// knows about the time this bot was running. None if Redis can't say.
async fn count_creator_tokens(con: &mut redis::aio::MultiplexedConnection, creator: &Pubkey, mint: &Pubkey) -> Option<u64> {
    const DAY: i64 = 24 * 3600;
    let key = format!("creator:{creator}");
    let now = std::time::SystemTime::now().duration_since(std::time::UNIX_EPOCH).ok()?.as_secs() as i64;
    let counted: redis::RedisResult<(u64,)> = redis::pipe()
        .atomic()
        .cmd("ZADD").arg(&key).arg("NX").arg(now).arg(mint.to_string()).ignore()
        .cmd("ZREMRANGEBYSCORE").arg(&key).arg("-inf").arg(now - DAY).ignore()
        .cmd("EXPIRE").arg(&key).arg(DAY).ignore()
        .cmd("ZCARD").arg(&key)
        .query_async(con)
        .await;
    counted.map(|(n,)| n).map_err(|e| warn!("creator history: {e}")).ok()
}

// --------------------- RPC helpers ---------------------

/// SPL token account layout: 0..32 mint, 32..64 owner, 64..72 amount (u64 LE).
/// Works for Token-2022 accounts too (extensions come after the base layout).
fn token_account_owner_amount(data: &[u8]) -> Option<(Pubkey, u64)> {
    if data.len() < 72 {
        return None;
    }
    let owner = Pubkey::new_from_array(data[32..64].try_into().ok()?);
    let amount = u64::from_le_bytes(data[64..72].try_into().ok()?);
    Some((owner, amount))
}

/// Resolves the owner of each largest token account with a single
/// `getMultipleAccounts` call. Returns (owner, amount) pairs.
async fn resolve_holders(
    rpc: &RpcClient,
    largest: &[solana_client::rpc_response::RpcTokenAccountBalance],
) -> Result<Vec<(Pubkey, u128)>> {
    let addrs: Vec<Pubkey> = largest
        .iter()
        .filter_map(|b| Pubkey::from_str(&b.address).ok())
        .collect();
    if addrs.is_empty() {
        return Ok(vec![]);
    }
    let accounts = rpc
        .get_multiple_accounts(&addrs)
        .await
        .context("get_multiple_accounts(top holders)")?;

    Ok(accounts
        .into_iter()
        .flatten()
        .filter_map(|acc| token_account_owner_amount(&acc.data))
        .map(|(owner, amt)| (owner, amt as u128))
        .collect())
}

/// Who launched a Pump.fun token. Its graduation pool records it, right after
/// index, creator (the pool's), four mints and vaults, and the LP supply.
fn pool_coin_creator(pool_data: &[u8]) -> Option<Pubkey> {
    let bytes: [u8; 32] = pool_data.get(211..243)?.try_into().ok()?;
    (bytes != [0; 32]).then(|| Pubkey::new_from_array(bytes))
}

/// Where a Pump.fun token's liquidity goes when it graduates: PumpSwap pool 0,
/// created by Pump.fun itself, one candidate per quote token.
///
/// Only these are treated as liquidity. Any other PumpSwap pool can be opened
/// by the creator, who could park half the supply there and withdraw it later,
/// so tokens in those still count as concentration.
fn pumpswap_graduation_pools(mint: &Pubkey) -> Vec<Pubkey> {
    let key = |k: &str| Pubkey::from_str(k).expect("constant pubkey");
    let creator = Pubkey::find_program_address(&[b"pool-authority", mint.as_ref()], &key(PUMPFUN_PROGRAM)).0;
    [WSOL_MINT, USDC_MINT, USDT_MINT]
        .map(key)
        .iter()
        .map(|quote| {
            let seeds: [&[u8]; 5] = [b"pool", &0u16.to_le_bytes(), creator.as_ref(), mint.as_ref(), quote.as_ref()];
            Pubkey::find_program_address(&seeds, &key(PUMPSWAP_PROGRAM)).0
        })
        .collect()
}

/// Returns (top10_pct, excluded_pct) as fractions of `supply`.
/// Holders owned by `excluded` (pool vaults, incinerator) don't count as
/// concentration; their combined share is reported separately.
fn holder_concentration(holders: &[(Pubkey, u128)], excluded: &HashSet<Pubkey>, supply: u128) -> (f64, f64) {
    if supply == 0 {
        return (0.0, 0.0);
    }
    let excluded_sum: u128 = holders
        .iter()
        .filter(|(owner, _)| excluded.contains(owner))
        .map(|(_, amt)| *amt)
        .sum();

    let mut rest: Vec<u128> = holders
        .iter()
        .filter(|(owner, _)| !excluded.contains(owner))
        .map(|(_, amt)| *amt)
        .collect();
    rest.sort_unstable_by(|a, b| b.cmp(a));
    let top10_sum: u128 = rest.iter().take(10).sum();

    (top10_sum as f64 / supply as f64, excluded_sum as f64 / supply as f64)
}

fn parse_mint_authorities(data: &[u8]) -> Result<(Option<Pubkey>, Option<Pubkey>, u8)> {
    // SPL Mint base layout starts at 0..82 (Token-2022 may have extensions after)
    if data.len() < 82 {
        return Err(anyhow!("mint account data too short: {}", data.len()));
    }

    let (mint_auth, _) = parse_coption_pubkey(data, 0)?;
    // supply at 36..44 (ignore)
    let decimals = data[44];
    // is_initialized at 45 (ignore)
    let (freeze_auth, _) = parse_coption_pubkey(data, 46)?;

    Ok((mint_auth, freeze_auth, decimals))
}

fn parse_coption_pubkey(data: &[u8], offset: usize) -> Result<(Option<Pubkey>, usize)> {
    if data.len() < offset + 4 {
        return Err(anyhow!("coption overflow"));
    }
    let tag = u32::from_le_bytes(data[offset..offset + 4].try_into().unwrap());
    if tag == 0 {
        Ok((None, offset + 4))
    } else if tag == 1 {
        let start = offset + 4;
        let end = start + 32;
        if data.len() < end {
            return Err(anyhow!("coption pubkey overflow"));
        }
        let pk = Pubkey::new_from_array(data[start..end].try_into().unwrap());
        Ok((Some(pk), end))
    } else {
        Err(anyhow!("invalid coption tag: {}", tag))
    }
}

async fn dev_wallet_token_raw(rpc: &RpcClient, owner: &Pubkey, mint: &Pubkey) -> Result<u128> {
    let accounts = rpc
        .get_token_accounts_by_owner(owner, TokenAccountsFilter::Mint(*mint))
        .await
        .context("get_token_accounts_by_owner(dev)")?;

    let mut total: u128 = 0;

    for keyed in accounts {
        let acc_pk = match Pubkey::from_str(&keyed.pubkey) {
            Ok(p) => p,
            Err(_) => continue,
        };

        if let Ok(ui) = rpc.get_token_account_balance(&acc_pk).await {
            let amt = ui.amount.parse::<u128>().unwrap_or(0);
            total = total.saturating_add(amt);
        }
    }

    Ok(total)
}


async fn fetch_transaction(rpc: &RpcClient, sig: &Signature) -> Result<EncodedConfirmedTransactionWithStatusMeta> {
    let config = RpcTransactionConfig {
        encoding: Some(UiTransactionEncoding::Json),
        commitment: Some(CommitmentConfig::confirmed()),
        max_supported_transaction_version: Some(1),
    };
    rpc.get_transaction_with_config(sig, config).await.context("get_transaction_with_config")
}

/// SOL vaults of the Raydium V4 pools a transaction touches.
fn raydium_sol_vaults(tx: &EncodedConfirmedTransactionWithStatusMeta) -> Vec<Pubkey> {
    let Some(meta) = &tx.transaction.meta else { return vec![] };
    let EncodedTransaction::Json(ui_tx) = &tx.transaction.transaction else { return vec![] };
    let UiMessage::Raw(message) = &ui_tx.message else { return vec![] };
    let OptionSerializer::Some(balances) = &meta.post_token_balances else { return vec![] };

    let mut keys: Vec<&String> = message.account_keys.iter().collect();
    if let OptionSerializer::Some(loaded) = &meta.loaded_addresses {
        keys.extend(loaded.writable.iter().chain(&loaded.readonly));
    }
    balances
        .iter()
        .filter(|b| b.mint == WSOL_MINT)
        .filter(|b| matches!(&b.owner, OptionSerializer::Some(owner) if owner == RAYDIUM_V4_AUTHORITY))
        .filter_map(|b| Pubkey::from_str(keys.get(b.account_index as usize)?).ok())
        .collect()
}

fn associated_token_account(owner: &Pubkey, mint: &Pubkey) -> Result<Pubkey> {
    let token_program = Pubkey::from_str(TOKEN_PROGRAM_ID)?;
    let seeds = [owner.as_ref(), token_program.as_ref(), mint.as_ref()];
    Ok(Pubkey::find_program_address(&seeds, &Pubkey::from_str(ASSOCIATED_TOKEN_PROGRAM)?).0)
}

/// SOL in the emptiest of these vaults; None when it can't be read. The
/// smallest, not the sum: a launch can also swap through a large unrelated
/// pool in the same transaction, which must not make its own look deep.
async fn smallest_vault_sol(rpc: &RpcClient, vaults: &[Pubkey]) -> Option<f64> {
    if vaults.is_empty() {
        return None;
    }
    let accounts = rpc.get_multiple_accounts(vaults).await.ok()?;
    let mut lowest: Option<u64> = None;
    for account in accounts {
        let (_, amount) = token_account_owner_amount(&account?.data)?;
        lowest = Some(lowest.map_or(amount, |l| l.min(amount)));
    }
    lowest.map(|lamports| lamports as f64 / 1e9)
}

/// Why the liquidity is not enough, if so. Not knowing is not enough either.
fn low_liquidity(liquidity_sol: Option<f64>, min_sol: f64) -> Option<String> {
    match liquidity_sol {
        Some(sol) if sol >= min_sol => None,
        Some(sol) => Some(format!("Not enough liquidity: {sol:.2} SOL in the pool < {min_sol} SOL")),
        None => Some("Not enough liquidity: could not measure the SOL in the pool (MIN_LIQUIDITY_SOL=0 turns this check off)".to_string()),
    }
}

fn guess_lp_mint(tx: &EncodedConfirmedTransactionWithStatusMeta, token_mint: &str) -> Option<String> {
    let mut mints: Vec<String> = vec![];

    if let Some(meta) = &tx.transaction.meta {
        // prefer post balances
        if let OptionSerializer::Some(post) = &meta.post_token_balances {
            for b in post {
                mints.push(b.mint.clone());
            }
        } else if let OptionSerializer::Some(pre) = &meta.pre_token_balances {
            for b in pre {
                mints.push(b.mint.clone());
            }
        }
    }

    mints.sort();
    mints.dedup();

    let filtered: Vec<String> = mints
        .into_iter()
        .filter(|m| m != WSOL_MINT && m != USDC_MINT && m != token_mint)
        .collect();

    // exactly one mint left besides the token: most likely the LP mint
    if filtered.len() == 1 {
        Some(filtered[0].clone())
    } else {
        None
    }
}

async fn lp_locked_pct_incinerator(rpc: &RpcClient, lp_mint_str: &str) -> Result<f64> {
    let lp_mint = Pubkey::from_str(lp_mint_str).context("invalid LP mint")?;
    let supply = rpc.get_token_supply(&lp_mint).await.context("get_token_supply(lp)")?;
    let supply_raw = supply.amount.parse::<u128>().unwrap_or(0);
    if supply_raw == 0 {
        return Ok(0.0);
    }

    let largest = rpc.get_token_largest_accounts(&lp_mint).await.context("get_token_largest_accounts(lp)")?;
    let incinerator_pk = Pubkey::from_str(INCINERATOR).unwrap();

    let incinerator_amt: u128 = resolve_holders(rpc, &largest[..largest.len().min(10)])
        .await?
        .into_iter()
        .filter(|(owner, _)| *owner == incinerator_pk)
        .map(|(_, amt)| amt)
        .sum();

    Ok((incinerator_amt as f64) / (supply_raw as f64))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn pk(n: u8) -> Pubkey {
        Pubkey::new_from_array([n; 32])
    }

    #[test]
    fn token_account_layout_is_parsed() {
        let mut data = vec![0u8; 165];
        data[32..64].copy_from_slice(&[7u8; 32]);
        data[64..72].copy_from_slice(&42u64.to_le_bytes());
        assert_eq!(token_account_owner_amount(&data), Some((pk(7), 42)));
        assert_eq!(token_account_owner_amount(&data[..71]), None);
    }

    #[test]
    fn pool_vault_is_excluded_from_top10() {
        let pool = pk(1);
        let excluded: HashSet<Pubkey> = [pool].into_iter().collect();
        // pool holds 80% of supply, 3 wallets hold 5% each
        let holders = vec![(pool, 800), (pk(2), 50), (pk(3), 50), (pk(4), 50)];
        let (top10, pool_pct) = holder_concentration(&holders, &excluded, 1000);
        assert!((top10 - 0.15).abs() < 1e-9, "top10={top10}");
        assert!((pool_pct - 0.80).abs() < 1e-9, "pool={pool_pct}");
    }

    #[test]
    fn graduation_pool_address_matches_mainnet() {
        // (mint, pool) pairs read from real graduations
        for line in include_str!("../tests/fixtures/pumpswap_pools.txt").lines() {
            let (mint, pool) = line.split_once(' ').unwrap();
            let pools = pumpswap_graduation_pools(&Pubkey::from_str(mint).unwrap());
            assert!(pools.contains(&Pubkey::from_str(pool).unwrap()), "{mint}");
        }
    }

    #[test]
    fn unknown_liquidity_is_not_enough() {
        assert_eq!(low_liquidity(Some(68.4), 20.0), None);
        assert_eq!(low_liquidity(Some(20.0), 20.0), None);
        assert!(low_liquidity(Some(1.81), 20.0).unwrap().contains("1.81 SOL in the pool < 20 SOL"));
        assert!(low_liquidity(None, 20.0).unwrap().starts_with("Not enough liquidity"));
    }

    #[test]
    fn sol_vault_addresses_match_mainnet() {
        // (pool, its SOL vault) from a real graduation
        let line = include_str!("../tests/fixtures/pumpswap_sol_vault.txt").trim();
        let (pool, vault) = line.split_once(' ').unwrap();
        let key = |k: &str| Pubkey::from_str(k).unwrap();
        assert_eq!(associated_token_account(&key(pool), &key(WSOL_MINT)).unwrap(), key(vault));

        // a real Raydium V4 pool creation
        let raw = include_str!("../tests/fixtures/raydium_pool_creation.json");
        let vault = include_str!("../tests/fixtures/raydium_pool_creation.vault.txt").trim();
        assert_eq!(raydium_sol_vaults(&serde_json::from_str(raw).unwrap()), [key(vault)]);

        // priced in USDT: there is no SOL to measure
        let raw = include_str!("../tests/fixtures/raydium_usdt_pool_creation.json");
        assert!(raydium_sol_vaults(&serde_json::from_str(raw).unwrap()).is_empty());
    }

    #[test]
    fn only_ten_largest_non_excluded_count() {
        let holders: Vec<(Pubkey, u128)> = (0..15u8).map(|i| (pk(i + 10), 10)).collect();
        let (top10, pool_pct) = holder_concentration(&holders, &HashSet::new(), 1000);
        assert!((top10 - 0.10).abs() < 1e-9);
        assert_eq!(pool_pct, 0.0);
    }

    #[test]
    fn zero_supply_is_safe() {
        assert_eq!(holder_concentration(&[(pk(1), 5)], &HashSet::new(), 0), (0.0, 0.0));
    }

    fn settings() -> Settings {
        // only what the verdicts below use
        Settings {
            profile: None,
            rpc_url: String::new(),
            ch_raw: String::new(),
            ch_pass: String::new(),
            ch_reject: String::new(),
            ch_decisions: String::new(),
            input_mint: WSOL_MINT.to_string(),
            taker_pubkey: String::new(),
            jup_base: String::new(),
            jup_api_key: String::new(),
            f: Filters {
                auto_buy: true,
                amount_lamports: 10_000_000,
                require_lp_locked: false,
                min_lp_locked_pct: 0.95,
                max_top10_pct: 0.35,
                max_price_impact: 0.15,
                max_dev_wallet_pct: 0.03,
                max_creator_tokens: 1,
                max_round_trip_loss: 0.15,
                min_liquidity_sol: 20.0,
            },
            allow_token_2022: token2022::Policy::SafeOnly,
            excluded_holder_owners: HashSet::new(),
            dev_wallet: None,
            cooldown_secs: 0,
        }
    }

    #[test]
    fn messages_fit_the_schema() {
        let schema: serde_json::Value =
            serde_json::from_str(include_str!("../../schemas/v1/trade_decisions.schema.json")).unwrap();
        let mut found = Findings::default();
        found.flag(Critical, "top10", 50, "x");
        let decision = Decision {
            mint: "m".into(),
            sig: None,
            source: None,
            pass: false,
            auto_buy: true,
            profile: Some("moderate".into()),
            score: found.score,
            blocked_by: found.blocked_by(),
            reasons: found.reasons(),
            flags: found.flags,
            metrics: Metrics {
                ultra_fees_sol: Some(FeesSol { signature: 0.0, priority: 0.0, rent: 0.0, est_total_in_plus_fees: 0.0 }),
                ..Default::default()
            },
        };
        fn described(value: &serde_json::Value, schema: &serde_json::Value, path: &str) {
            for (name, v) in value.as_object().unwrap() {
                let about = &schema["properties"][name];
                assert!(about.is_object(), "{path}{name} is not in the schema");
                if v.is_object() {
                    described(v, about, &format!("{path}{name}."));
                }
            }
        }
        let fields = serde_json::to_value(&decision).unwrap();
        described(&fields, &schema, "");
        described(&fields["flags"][0], &schema["properties"]["flags"]["items"], "flags.");
        assert!(schema["required"].as_array().unwrap().iter().all(|name| fields.get(name.as_str().unwrap()).is_some()));
    }

    #[test]
    fn a_token_must_be_sellable() {
        let judge = |buy: Option<QuoteError>, sell| {
            let (mut found, mut metrics) = (Findings::default(), Metrics::default());
            found.good(50);
            judge_quotes(buy.as_ref(), sell, &settings(), &mut metrics, &mut found);
            (found.blocked_by(), metrics.round_trip_loss)
        };
        let no = || QuoteError::NoTrade("HTTP 400: Failed to get quotes".into());
        let down = || QuoteError::Unavailable("HTTP 503".into());

        // a healthy pool, and the worst one measured
        let (blocked, loss) = judge(None, Some(Ok(9_729_000)));
        assert!(blocked.is_empty() && (loss.unwrap() - 0.0271).abs() < 1e-9);
        assert_eq!(judge(None, Some(Ok(70_878))).0, ["cannot_sell"]);
        // bought, and there is no way back
        assert_eq!(judge(None, Some(Ok(0))).0, ["cannot_sell"]);
        assert_eq!(judge(None, Some(Err(no()))).0, ["cannot_sell"]);
        // Jupiter being down says nothing about the token, but is no reason to buy
        assert_eq!(judge(None, Some(Err(down()))).0, ["no_quote"]);
        assert_eq!(judge(Some(down()), None).0, ["no_quote"]);
        assert_eq!(judge(Some(no()), None).0, ["no_quote"]);
        // check turned off
        assert!(judge(None, None).0.is_empty());
    }

    #[test]
    fn creators_who_hold_a_lot_or_launch_a_lot_are_rejected() {
        let judge = |creator: Option<f64>, dev: Option<f64>, tokens: Option<u64>, max_tokens: u64| {
            let mut found = Findings::default();
            let metrics = Metrics { creator_pct: creator, dev_wallet_pct: dev, creator_tokens_24h: tokens, ..Default::default() };
            judge_creator(&metrics, 0.03, max_tokens, &mut found);
            found.blocked_by()
        };
        assert!(judge(Some(0.0071), None, Some(1), 1).is_empty());
        assert!(judge(None, None, None, 1).is_empty()); // not a Pump.fun token
        assert_eq!(judge(Some(0.7931), None, Some(1), 1), ["creator_share"]);
        assert_eq!(judge(Some(0.0), Some(0.05), None, 1), ["creator_share"]);
        assert_eq!(judge(Some(0.0), None, Some(2), 1), ["serial_creator"]);
        assert!(judge(Some(0.0), None, Some(2), 2).is_empty());
        assert!(judge(Some(0.0), None, Some(50), 0).is_empty()); // turned off
    }

    #[test]
    fn creator_is_read_from_a_real_pool() {
        let line = include_str!("../tests/fixtures/pumpswap_pool_account.txt").trim();
        let mut parts = line.split(' ');
        let (creator, hex) = (parts.next().unwrap(), parts.next().unwrap());
        let data: Vec<u8> = (0..hex.len()).step_by(2).map(|i| u8::from_str_radix(&hex[i..i + 2], 16).unwrap()).collect();
        assert_eq!(pool_coin_creator(&data), Some(Pubkey::from_str(creator).unwrap()));
        assert_eq!(pool_coin_creator(&data[..242]), None);
        assert_eq!(pool_coin_creator(&[0; 301]), None);
    }

    #[test]
    fn secrets_are_scrubbed_from_logs() {
        let e = "error sending request for url (https://mainnet.helius-rpc.com/?api-key=abc-123-def): timed out";
        assert_eq!(
            scrub_secrets(e),
            "error sending request for url (https://mainnet.helius-rpc.com/?api-key=<redacted>): timed out"
        );
        assert_eq!(scrub_secrets("x?token=s3cr3t&y=1"), "x?token=<redacted>&y=1");
        assert_eq!(scrub_secrets("nothing here"), "nothing here");
    }

    #[test]
    fn default_excluded_owners_parse() {
        let set = parse_excluded_owners("").unwrap();
        assert_eq!(set.len(), DEFAULT_EXCLUDED_HOLDER_OWNERS.len());
        assert!(parse_excluded_owners("not-a-pubkey").is_err());
    }
}
