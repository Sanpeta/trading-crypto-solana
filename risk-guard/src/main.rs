mod streams;
mod token2022;

use anyhow::{anyhow, Context, Result};
use dotenvy::dotenv;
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
    ts: Option<i64>,
}

#[derive(Debug, Clone, Serialize)]
struct Decision {
    mint: String,
    sig: Option<String>,
    source: Option<String>, // where the scanner saw it, e.g. "pumpswap_create_pool"
    pass: bool,
    score: i32,
    blocked_by: Vec<&'static str>, // stable names of the filters that rejected it
    reasons: Vec<String>,
    metrics: Metrics,
}

#[derive(Debug, Clone, Serialize, Default)]
struct Metrics {
    token_program: String,
    token_extensions: Vec<String>, // Token-2022 only
    mint_authority: Option<String>,
    freeze_authority: Option<String>,
    supply_raw: String,
    decimals: u8,
    top10_pct: Option<f64>,
    pool_pct: Option<f64>, // share held by excluded owners (pool vaults, incinerator)
    dev_wallet_pct: Option<f64>,
    price_usd: Option<f64>, // what one token costs in this quote, impact included
    ultra_price_impact: Option<f64>,
    ultra_slippage_bps: Option<i32>,
    ultra_fees_sol: Option<FeesSol>,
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

#[derive(Debug, Clone)]
struct Settings {
    rpc_url: String,
    redis_url: String,

    ch_raw: String,
    ch_pass: String,
    ch_reject: String,
    ch_decisions: String,

    input_mint: String,
    amount_lamports: u64,

    taker_pubkey: String,
    jup_base: String, // https://api.jup.ag
    jup_api_key: String,

    // guard rails
    allow_token_2022: token2022::Policy,
    require_lp_locked: bool,
    min_lp_locked_pct: f64,
    max_top10_pct: f64,
    max_price_impact: f64,
    max_dev_wallet_pct: f64,
    min_liquidity_sol: f64, // 0 = don't check

    excluded_holder_owners: HashSet<Pubkey>,

    // optional
    dev_wallet: Option<String>,

    cooldown_secs: u64,
}

fn env_bool(key: &str, default: bool) -> bool {
    match std::env::var(key).ok().map(|v| v.to_lowercase()) {
        Some(v) if v == "1" || v == "true" || v == "yes" => true,
        Some(v) if v == "0" || v == "false" || v == "no" => false,
        _ => default,
    }
}

fn env_f64(key: &str, default: f64) -> f64 {
    std::env::var(key)
        .ok()
        .and_then(|v| v.parse::<f64>().ok())
        .unwrap_or(default)
}

fn env_u64(key: &str, default: u64) -> u64 {
    std::env::var(key)
        .ok()
        .and_then(|v| v.parse::<u64>().ok())
        .unwrap_or(default)
}

fn env_string(key: &str, default: &str) -> String {
    std::env::var(key).unwrap_or_else(|_| default.to_string()).trim().to_string()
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
        .map(|v| Pubkey::from_str(v).with_context(|| format!("EXCLUDED_HOLDER_OWNERS: pubkey inválido {v}")))
        .collect()
}

fn load_settings() -> Result<Settings> {
    let rpc_url = env_string("SOLANA_RPC_URL", "");
    if rpc_url.is_empty() {
        return Err(anyhow!("SOLANA_RPC_URL não definido"));
    }

    let redis_url = env_string("REDIS_ADDR", "redis://localhost:6379");

    let ch_raw = env_string("TRADE_SIGNAL_RAW_CHANNEL", "trade_signal_raw");
    let ch_pass = env_string("TRADE_SIGNAL_CHANNEL", "trade_signal");
    let ch_reject = env_string("TRADE_REJECT_CHANNEL", "trade_reject");
    let ch_decisions = env_string("TRADE_DECISIONS_CHANNEL", "trade_decisions");

    let input_mint = env_string("INPUT_MINT", WSOL_MINT);
    let amount_lamports = env_u64("AMOUNT_LAMPORTS", 1_000_000);

    // Optional: without a taker Ultra returns a plain quote (enough for the checks).
    let taker_pubkey = env_string("RISK_TAKER_PUBKEY", "");

    let mut jup_base = env_string("JUP_BASE", "https://api.jup.ag");
    jup_base = jup_base.trim_end_matches('/').to_string();
    jup_base = jup_base.trim_end_matches("/ultra").to_string(); // evita base errada
    let jup_api_key = env_string("JUP_API_KEY", "");

    Ok(Settings {
        rpc_url,
        redis_url,
        ch_raw,
        ch_pass,
        ch_reject,
        ch_decisions,
        input_mint,
        amount_lamports,
        taker_pubkey,
        jup_base,
        jup_api_key,

        allow_token_2022: token2022::Policy::parse(&env_string("ALLOW_TOKEN_2022", "false")),
        require_lp_locked: env_bool("REQUIRE_LP_LOCKED", false),
        min_lp_locked_pct: env_f64("MIN_LP_LOCKED_PCT", 0.95),
        max_top10_pct: env_f64("MAX_TOP10_PCT", 0.35),
        max_price_impact: env_f64("MAX_PRICE_IMPACT", 0.15),
        max_dev_wallet_pct: env_f64("MAX_DEV_WALLET_PCT", 0.03),
        min_liquidity_sol: env_f64("MIN_LIQUIDITY_SOL", 20.0),

        excluded_holder_owners: parse_excluded_owners(&env_string("EXCLUDED_HOLDER_OWNERS", ""))?,

        dev_wallet: {
            let v = env_string("DEV_WALLET_PUBKEY", "");
            if v.is_empty() { None } else { Some(v) }
        },

        cooldown_secs: env_u64("MINT_COOLDOWN_SECS", 600),
    })
}

#[derive(Debug, Deserialize)]
struct UltraOrderResp {
    // fields we care about
    // NOTE: `priceImpact` is a PERCENTAGE (0.35 = 0.35%);
    // `priceImpactPct` is the same value as a fraction, in a string.
    #[serde(default)]
    priceImpact: Option<f64>,
    #[serde(default)]
    priceImpactPct: Option<String>,
    #[serde(default)]
    slippageBps: Option<i32>,

    #[serde(default)]
    signatureFeeLamports: Option<u64>,
    #[serde(default)]
    prioritizationFeeLamports: Option<u64>,
    #[serde(default)]
    rentFeeLamports: Option<u64>,

    #[serde(default)]
    inUsdValue: Option<f64>,
    #[serde(default)]
    outAmount: Option<String>,
    #[serde(default)]
    outUsdValue: Option<f64>,
    #[serde(default)]
    swapUsdValue: Option<f64>,

    #[serde(default)]
    requestId: Option<String>,

    #[serde(default)]
    errorCode: Option<i64>,
    #[serde(default)]
    errorMessage: Option<String>,
}

#[tokio::main]
async fn main() -> Result<()> {
    dotenv().ok();
    env_logger::init();

    let s = load_settings()?;
    info!("🛡️ Risk Guard iniciando...");
    info!("Redis: {}", s.redis_url);
    info!("RPC: {}", redact_url(&s.rpc_url));
    info!("Raw channel: {} -> Pass: {}", s.ch_raw, s.ch_pass);

    // `confirmed`, not the default `finalized`: that one is ~13s behind, and in
    // that time a new pool can be created, or emptied.
    let rpc = Arc::new(RpcClient::new_with_commitment(s.rpc_url.clone(), CommitmentConfig::confirmed()));
    let http = reqwest::Client::builder()
        .timeout(Duration::from_secs(6))
        .build()
        .context("reqwest build")?;

    // Redis: one connection for the blocking XREADGROUP, one for publish/ack
    // (a blocking read would otherwise delay every publish behind it).
    let rclient = redis::Client::open(s.redis_url.clone())?;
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
            let http = http.clone();
            let s = s.clone();
            let bus = bus.clone();
            let cooldown = cooldown.clone();
            let mut con = pub_conn.clone();

            tokio::spawn(async move {
                if let Err(e) = handle_one(payload, rpc, http, &s, &bus, cooldown, &mut con).await {
                    error!("handle_one erro: {}", scrub_secrets(&format!("{e:?}")));
                }
                // ack after handling: a crash mid-analysis re-delivers the mint
                if let Err(e) = streams::ack(&mut con, &s.ch_raw, GROUP, &id).await {
                    error!("XACK {id}: {e}");
                }
            });
        }
    }
}

async fn handle_one(
    payload: String,
    rpc: Arc<RpcClient>,
    http: reqwest::Client,
    s: &Settings,
    bus: &streams::StreamCfg,
    cooldown: Arc<tokio::sync::Mutex<HashMap<String, Instant>>>,
    pub_conn: &mut redis::aio::MultiplexedConnection,
) -> Result<()> {
    let sig_obj: RawSignal = match serde_json::from_str::<RawSignal>(&payload) {
        Ok(v) => v,
        Err(_) => RawSignal { mint: payload.trim().to_string(), sig: None, source: None, ts: None },
    };

    let mint = sig_obj.mint.trim().to_string();
    if mint.is_empty() {
        return Ok(());
    }

    // cooldown (evita reprocessar o mesmo mint em loop)
    {
        let mut map = cooldown.lock().await;
        let now = Instant::now();
        map.retain(|_, t| now.duration_since(*t) < Duration::from_secs(s.cooldown_secs));
        if let Some(last) = map.get(&mint) {
            if now.duration_since(*last) < Duration::from_secs(s.cooldown_secs) {
                info!("⏭️ cooldown ativo, ignorando mint {}", mint);
                return Ok(());
            }
        }
        map.insert(mint.clone(), now);
    }

    let mut decision = analyze_mint(&mint, sig_obj.sig.as_deref(), &rpc, &http, &s).await?;
    decision.source = sig_obj.source;

    // publica decisão detalhada (log/auditoria)
    let decision_json = serde_json::to_string(&decision)?;
    streams::publish(pub_conn, bus, &s.ch_decisions, &decision_json).await?;

    if decision.pass {
        info!("✅ PASS {} | score={} | reasons={:?}", decision.mint, decision.score, decision.reasons);
        // executor espera só o mint no trade_signal
        streams::publish(pub_conn, bus, &s.ch_pass, &decision.mint).await?;
    } else {
        warn!("❌ REJECT {} | score={} | reasons={:?}", decision.mint, decision.score, decision.reasons);
        let reject_json = serde_json::to_string(&decision)?;
        streams::publish(pub_conn, bus, &s.ch_reject, &reject_json).await?;
    }

    Ok(())
}

async fn analyze_mint(mint_str: &str, sig_opt: Option<&str>, rpc: &RpcClient, http: &reqwest::Client, s: &Settings) -> Result<Decision> {
    let mut reasons = vec![];
    let mut score: i32 = 0;
    let mut metrics = Metrics::default();

    let mint = Pubkey::from_str(mint_str).context("mint pubkey inválido")?;

    // --- 1) Mint account (mintable/freezable + token program)
    let acct = rpc.get_account(&mint).await.context("get_account(mint)")?;
    let owner = acct.owner.to_string();
    metrics.token_program = owner.clone();

    let is_token_2022 = owner == TOKEN_2022_PROGRAM_ID;
    let is_token_prog = owner == TOKEN_PROGRAM_ID || is_token_2022;

    if !is_token_prog {
        reasons.push(format!("mint owner não é token program (owner={})", owner));
        score -= 50;
        return Ok(Decision {
            mint: mint_str.to_string(),
            sig: sig_opt.map(|s| s.to_string()),
            source: None,
            pass: false,
            score,
            blocked_by: vec!["not_a_token"],
            reasons,
            metrics,
        });
    }

    if is_token_2022 {
        // Read even when the policy ignores it: it is part of the report.
        let extensions = token2022::mint_extensions(&acct.data);
        if let Ok(names) = &extensions {
            metrics.token_extensions = names.clone();
        }
        let rejection = match s.allow_token_2022 {
            token2022::Policy::AllowAll => None,
            token2022::Policy::Reject => Some("Token-2022 detectado e ALLOW_TOKEN_2022=false".to_string()),
            token2022::Policy::SafeOnly => match &extensions {
                Err(e) => Some(format!("Token-2022 detectado, mas não consegui ler as extensões: {e}")),
                Ok(names) => match token2022::dangerous(names)[..] {
                    [] => None,
                    ref bad => Some(format!("Token-2022 detectado com extensões perigosas: {}", bad.join(", "))),
                },
            },
        };
        match rejection {
            Some(reason) => {
                reasons.push(reason);
                score -= 40;
            }
            None => score += 2,
        }
    }

    let (mint_auth, freeze_auth, decimals_guess) = parse_mint_authorities(&acct.data)?;
    metrics.mint_authority = mint_auth.map(|p| p.to_string());
    metrics.freeze_authority = freeze_auth.map(|p| p.to_string());
    metrics.decimals = decimals_guess;

    if mint_auth.is_some() {
        reasons.push("mintAuthority != None (mintável)".to_string());
        score -= 80;
    } else {
        score += 10;
    }

    if freeze_auth.is_some() {
        reasons.push("freezeAuthority != None (freezable)".to_string());
        score -= 60;
    } else {
        score += 8;
    }

    // --- 2) Supply + Top10 concentration
    let supply = rpc.get_token_supply(&mint).await.context("get_token_supply")?;
    metrics.supply_raw = supply.amount.clone();
    metrics.decimals = supply.decimals;

    let supply_raw = supply.amount.parse::<u128>().unwrap_or(0);
    if supply_raw == 0 {
        reasons.push("supply=0 (muito cedo / inválido)".to_string());
        score -= 30;
    }

    let top = rpc.get_token_largest_accounts(&mint).await.context("get_token_largest_accounts")?;
    let holders = resolve_holders(rpc, &top).await?;

    let graduation_pools = pumpswap_graduation_pools(&mint);
    let graduated = holders.iter().any(|(owner, amount)| *amount > 0 && graduation_pools.contains(owner));

    if supply_raw > 0 {
        let mut excluded = s.excluded_holder_owners.clone();
        excluded.extend(&graduation_pools);
        let (top10_pct, pool_pct) = holder_concentration(&holders, &excluded, supply_raw);
        metrics.top10_pct = Some(top10_pct);
        metrics.pool_pct = Some(pool_pct);

        if top10_pct > s.max_top10_pct {
            reasons.push(format!("Top10 muito concentrado: {:.2}% > {:.2}%", top10_pct * 100.0, s.max_top10_pct * 100.0));
            score -= 50;
        } else {
            score += 10;
        }
    }

    // --- 3) Dev wallet share (opcional)
    if let Some(dev_wallet_str) = s.dev_wallet.as_deref() {
        if let Ok(dev_pk) = Pubkey::from_str(dev_wallet_str) {
            if let Ok(dev_raw) = dev_wallet_token_raw(rpc, &dev_pk, &mint).await {
                if supply_raw > 0 {
                    let dev_pct = (dev_raw as f64) / (supply_raw as f64);
                    metrics.dev_wallet_pct = Some(dev_pct);

                    if dev_pct > s.max_dev_wallet_pct {
                        reasons.push(format!("Dev wallet muito grande: {:.2}% > {:.2}%", dev_pct * 100.0, s.max_dev_wallet_pct * 100.0));
                        score -= 25;
                    } else {
                        score += 3;
                    }
                }
            }
        }
    }

    // --- 4) Ultra /order (priceImpact / slippage / fees estimadas)
    if s.jup_api_key.is_empty() {
        reasons.push("JUP_API_KEY vazio (não consegui checar Ultra /order)".to_string());
        score -= 5;
    } else {
        match ultra_order(http, s, mint_str).await {
            Ok(u) => {
                if is_insufficient_funds(&u) {
                    reasons.push("taker sem saldo para AMOUNT_LAMPORTS (Insufficient funds) — usando só a cotação".to_string());
                }
                if let Some(pi) = impact_fraction(&u) {
                    metrics.ultra_price_impact = Some(pi);
                    if pi > s.max_price_impact {
                        reasons.push(format!("priceImpact alto: {:.2}% > {:.2}%", pi * 100.0, s.max_price_impact * 100.0));
                        score -= 35;
                    } else {
                        score += 8;
                    }
                } else {
                    reasons.push("Ultra /order sem priceImpact".to_string());
                    score -= 3;
                }

                metrics.ultra_slippage_bps = u.slippageBps;
                metrics.price_usd = quoted_price_usd(&u, metrics.decimals);

                if let (Some(sig_fee), Some(pri_fee), Some(rent_fee)) =
                    (u.signatureFeeLamports, u.prioritizationFeeLamports, u.rentFeeLamports)
                {
                    let signature = sig_fee as f64 / 1e9;
                    let priority = pri_fee as f64 / 1e9;
                    let rent = rent_fee as f64 / 1e9;

                    let mut est_total = signature + priority + rent;
                    if s.input_mint == WSOL_MINT {
                        est_total += (s.amount_lamports as f64) / 1e9;
                    }

                    metrics.ultra_fees_sol = Some(FeesSol {
                        signature,
                        priority,
                        rent,
                        est_total_in_plus_fees: est_total,
                    });
                }
            }
            Err(e) => {
                reasons.push(format!("Ultra /order falhou: {e}"));
                score -= 10;
            }
        }
    }

    // --- 5) LP “burn/locked” (best-effort) usando a tx signature (se veio do scanner)
    let launch_sig = sig_opt.and_then(|v| Signature::from_str(v).ok()).filter(|_| !graduated);
    let launch_tx = match &launch_sig {
        Some(sig) => fetch_transaction(rpc, sig).await.ok(),
        None => None,
    };

    if graduated {
        // Pump.fun burns the pool's LP tokens when the token graduates, so
        // that liquidity can never be withdrawn. The LP mint can't show it:
        // burning takes its supply to zero, which looks like an empty pool.
        metrics.lp_locked_pct = Some(1.0);
        score += 10;
    } else if let Some(tx) = &launch_tx {
        metrics.lp_mint_guess = guess_lp_mint(tx, mint_str);
        if let Some(lp_mint_str) = metrics.lp_mint_guess.as_deref() {
            if let Ok(lp_locked_pct) = lp_locked_pct_incinerator(rpc, lp_mint_str).await {
                metrics.lp_locked_pct = Some(lp_locked_pct);

                if lp_locked_pct >= s.min_lp_locked_pct {
                    score += 10;
                } else {
                    let msg = format!("LP não parece lockado/burned o suficiente: {:.2}% < {:.2}%",
                        lp_locked_pct * 100.0,
                        s.min_lp_locked_pct * 100.0
                    );
                    if s.require_lp_locked {
                        reasons.push(msg);
                        score -= 40;
                    } else {
                        reasons.push(format!("{msg} (REQUIRE_LP_LOCKED=false)"));
                        score -= 5;
                    }
                }
            }
        }
    } else if sig_opt.is_none() && s.require_lp_locked {
        reasons.push("REQUIRE_LP_LOCKED=true mas não veio sig (não deu pra checar LP)".to_string());
        score -= 20;
    }

    // --- 6) Liquidez: quanto SOL dá para tirar do pool agora
    let sol_vaults = if graduated {
        vec![associated_token_account(&graduation_pools[0], &Pubkey::from_str(WSOL_MINT)?)?]
    } else {
        launch_tx.as_ref().map(raydium_sol_vaults).unwrap_or_default()
    };
    metrics.liquidity_sol = smallest_vault_sol(rpc, &sol_vaults).await;
    if s.min_liquidity_sol > 0.0 {
        match low_liquidity(metrics.liquidity_sol, s.min_liquidity_sol) {
            Some(reason) => {
                reasons.push(reason);
                score -= 40;
            }
            None => score += 5,
        }
    }

    // --- decisão final
    let mut blocked_by = hard_fails(&reasons, s.require_lp_locked);
    if blocked_by.is_empty() && score < 0 {
        blocked_by.push("low_score");
    }
    let pass = blocked_by.is_empty();

    Ok(Decision {
        mint: mint_str.to_string(),
        sig: sig_opt.map(|s| s.to_string()),
        source: None,
        pass,
        score,
        blocked_by,
        reasons,
        metrics,
    })
}

/// Filters that reject a token whatever its score: (name, how its reason is
/// recognized). The names are stored by the recorder, so don't rename them.
const HARD_FAILS: [(&str, &str); 6] = [
    ("mint_authority", "mintAuthority"),
    ("freeze_authority", "freezeAuthority"),
    ("token_2022", "Token-2022 detectado"),
    ("top10", "Top10 muito concentrado"),
    ("price_impact", "priceImpact alto"),
    ("liquidity", "Liquidez insuficiente"),
];

fn hard_fails(reasons: &[String], require_lp_locked: bool) -> Vec<&'static str> {
    let given = |text: &str| reasons.iter().any(|r| r.contains(text));
    let mut names: Vec<&'static str> =
        HARD_FAILS.iter().filter(|(_, text)| given(text)).map(|(name, _)| *name).collect();
    if require_lp_locked && given("LP não parece") {
        names.push("lp_not_locked");
    }
    names
}

/// USD paid per whole token in a quote.
fn quoted_price_usd(u: &UltraOrderResp, decimals: u8) -> Option<f64> {
    let tokens = u.outAmount.as_deref()?.parse::<f64>().ok()? / 10f64.powi(decimals.into());
    let price = u.inUsdValue? / tokens;
    (price.is_finite() && price > 0.0).then_some(price)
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
        return Err(anyhow!("mint account data muito curta: {}", data.len()));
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
        Err(anyhow!("coption tag inválida: {}", tag))
    }
}

async fn dev_wallet_token_raw(rpc: &RpcClient, owner: &Pubkey, mint: &Pubkey) -> Result<u128> {
    let accounts = rpc
        .get_token_accounts_by_owner(owner, TokenAccountsFilter::Mint(*mint))
        .await
        .context("get_token_accounts_by_owner(dev)")?;

    let mut total: u128 = 0;

    for keyed in accounts {
        // keyed.pubkey é String
        let acc_pk = match Pubkey::from_str(&keyed.pubkey) {
            Ok(p) => p,
            Err(_) => continue,
        };

        // pega o balance via RPC (sem depender do UiAccountData)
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
        Some(sol) => Some(format!("Liquidez insuficiente: {sol:.2} SOL no pool < {min_sol} SOL")),
        None => Some("Liquidez insuficiente: não consegui medir o SOL do pool (MIN_LIQUIDITY_SOL=0 desliga a checagem)".to_string()),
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

    // heurística: se sobrou exatamente 1 mint além do token, é um forte candidato a LP mint
    if filtered.len() == 1 {
        Some(filtered[0].clone())
    } else {
        None
    }
}

async fn lp_locked_pct_incinerator(rpc: &RpcClient, lp_mint_str: &str) -> Result<f64> {
    let lp_mint = Pubkey::from_str(lp_mint_str).context("lp mint inválido")?;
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

// --------------------- Ultra /order ---------------------

fn is_insufficient_funds(u: &UltraOrderResp) -> bool {
    u.errorCode == Some(1)
}

/// Absolute price impact as a fraction (0.0035 = 0.35%). Prefers
/// `priceImpactPct` (fraction) and falls back to `priceImpact` (percent).
fn impact_fraction(u: &UltraOrderResp) -> Option<f64> {
    u.priceImpactPct
        .as_deref()
        .and_then(|v| v.trim().parse::<f64>().ok())
        .or_else(|| u.priceImpact.map(|p| p / 100.0))
        .map(f64::abs)
}

async fn ultra_order(http: &reqwest::Client, s: &Settings, output_mint: &str) -> Result<UltraOrderResp> {
    let mut url = format!(
        "{}/ultra/v1/order?inputMint={}&outputMint={}&amount={}",
        s.jup_base, s.input_mint, output_mint, s.amount_lamports
    );
    if !s.taker_pubkey.is_empty() {
        url.push_str("&taker=");
        url.push_str(&s.taker_pubkey);
    }

    let mut req = http.get(url);
    req = req.header("x-api-key", s.jup_api_key.clone());

    let resp = req.send().await.context("ultra order send")?;
    let status = resp.status();
    let text = resp.text().await.unwrap_or_default();

    if !status.is_success() {
        return Err(anyhow!("Ultra HTTP {}: {}", status.as_u16(), text));
    }

    let out: UltraOrderResp = serde_json::from_str(&text).context("parse ultra order json")?;
    // errorCode 1 = "Insufficient funds": the taker can't pay, so Ultra returns
    // no transaction, but the quote (price impact, USD values) is still there
    // and that's all the risk check needs.
    if is_insufficient_funds(&out) && impact_fraction(&out).is_some() {
        return Ok(out);
    }
    if out.errorMessage.is_some() || out.errorCode.is_some() {
        return Err(anyhow!(
            "Ultra order error {:?}: {:?}",
            out.errorCode,
            out.errorMessage
        ));
    }
    Ok(out)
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
    fn rejections_name_their_filters() {
        let all = |r: &[&str]| r.iter().map(|x| x.to_string()).collect::<Vec<_>>();
        let reasons = all(&["Top10 muito concentrado: 80.73% > 35.00%", &low_liquidity(None, 20.0).unwrap()]);
        assert_eq!(hard_fails(&reasons, false), ["top10", "liquidity"]);
        let lp = all(&["LP não parece lockado/burned o suficiente: 0.00% < 95.00%"]);
        assert!(hard_fails(&lp, false).is_empty());
        assert_eq!(hard_fails(&lp, true), ["lp_not_locked"]);
    }

    #[test]
    fn price_comes_from_the_quote() {
        let quote = |v: &str| serde_json::from_str::<UltraOrderResp>(v).unwrap();
        // $0.60 buys 30,000 tokens of 6 decimals
        let price = quoted_price_usd(&quote(r#"{"inUsdValue":0.6,"outAmount":"30000000000"}"#), 6).unwrap();
        assert!((price - 0.00002).abs() < 1e-12, "{price}");
        assert_eq!(quoted_price_usd(&quote(r#"{"inUsdValue":0.6,"outAmount":"0"}"#), 6), None);
        assert_eq!(quoted_price_usd(&quote(r#"{"outAmount":"5"}"#), 6), None);
    }

    #[test]
    fn unknown_liquidity_is_not_enough() {
        assert_eq!(low_liquidity(Some(68.4), 20.0), None);
        assert_eq!(low_liquidity(Some(20.0), 20.0), None);
        assert!(low_liquidity(Some(1.81), 20.0).unwrap().contains("1.81 SOL no pool < 20 SOL"));
        assert!(low_liquidity(None, 20.0).unwrap().starts_with("Liquidez insuficiente"));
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

    #[test]
    fn price_impact_is_a_fraction() {
        let mut u: UltraOrderResp =
            serde_json::from_str(r#"{"priceImpact":-0.3535,"priceImpactPct":"-0.003535"}"#).unwrap();
        assert!((impact_fraction(&u).unwrap() - 0.003535).abs() < 1e-12);
        u.priceImpactPct = None; // fallback: percent -> fraction
        assert!((impact_fraction(&u).unwrap() - 0.003535).abs() < 1e-12);
        u.priceImpact = None;
        assert_eq!(impact_fraction(&u), None);
    }

    #[test]
    fn insufficient_funds_keeps_the_quote() {
        let u: UltraOrderResp = serde_json::from_str(
            r#"{"errorCode":1,"errorMessage":"Insufficient funds","priceImpact":-0.18,"priceImpactPct":"-0.0018"}"#,
        )
        .unwrap();
        assert!(is_insufficient_funds(&u));
        assert!((impact_fraction(&u).unwrap() - 0.0018).abs() < 1e-12);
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
