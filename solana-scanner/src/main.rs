mod retry;
mod sources;
mod streams;

use std::env;
use std::str::FromStr;
use std::sync::Arc;
use std::time::Duration;
use dotenv::dotenv;
use futures_util::{stream::select_all, StreamExt};
use log::{error, info};
use solana_client::{
    nonblocking::{pubsub_client::PubsubClient, rpc_client::RpcClient},
    rpc_config::{RpcTransactionConfig, RpcTransactionLogsConfig, RpcTransactionLogsFilter},
};
use solana_sdk::{
    commitment_config::CommitmentConfig,
    signature::Signature,
};
use solana_transaction_status::UiTransactionEncoding;
use sources::Source;

const RPC_TIMEOUT: Duration = Duration::from_secs(5);

// The log arrives at `processed`, but the transaction can only be read at
// `confirmed`, usually within a second. Asking once loses many pools.
const FETCH_TX: retry::Backoff = retry::Backoff {
    first: Duration::from_millis(200),
    max: Duration::from_secs(1),
    give_up_after: Duration::from_secs(20),
};

#[tokio::main]
async fn main() -> Result<(), Box<dyn std::error::Error>> {
    dotenv().ok();
    env_logger::init();

    // 1. Settings
    let rpc_url = env::var("SOLANA_RPC_URL").expect("SOLANA_RPC_URL is not set");
    let wss_url = env::var("SOLANA_WSS_URL").expect("SOLANA_WSS_URL is not set");
    let sources = sources::parse(&env::var("SCANNER_SOURCES").unwrap_or_default())?;
    let bus = streams::StreamCfg::from_env();
    let out_channel = Arc::new(env::var("REDIS_CHANNEL").unwrap_or("trade_signal_raw".to_string()));

    info!("🚀 Scanner starting");
    
    // 2. Redis (a multiplexed connection can be cloned)
    let client = streams::open_client()?;
    let multiplexed_con = client.get_multiplexed_async_connection().await?;
    info!("✅ Redis connected: {}", streams::redis_address());

    // 3. Solana clients
    let rpc_client = Arc::new(RpcClient::new_with_timeout(rpc_url, RPC_TIMEOUT));
    let pubsub_client = PubsubClient::new(&wss_url).await?;

    // 4. One subscription per source, all on one connection
    let mut subscriptions = vec![];
    for source in sources {
        let (stream, _unsubscribe) = pubsub_client
            .logs_subscribe(
                RpcTransactionLogsFilter::Mentions(vec![source.watch().to_string()]),
                RpcTransactionLogsConfig {
                    commitment: Some(CommitmentConfig::processed()),
                },
            )
            .await?;
        info!("📡 Listening to {}", source.name());
        subscriptions.push(stream.map(move |response| (source, response.value)));
    }
    let mut events = select_all(subscriptions);

    // 5. Forever
    while let Some((source, event)) = events.next().await {
        // a failed transaction created no pool
        if event.err.is_some() {
            continue;
        }

        if source.may_create_pool(&event.logs) {
            info!("🔎 [{}] Possible launch: {}", source.name(), event.signature);

            let rpc = rpc_client.clone();
            let mut r_con = multiplexed_con.clone();
            let channel = out_channel.clone();
            let bus = bus.clone();

            tokio::spawn(async move {
                if let Err(e) = process_new_pool(source, &rpc, &mut r_con, &bus, &channel, event.signature).await {
                    error!("launch not processed: {}", scrub_secrets(&e.to_string()));
                }
            });
        }
    }

    // The process manager (docker compose) restarts the scanner.
    Err("the WebSocket connection to the RPC was closed".into())
}

/// What goes to trade_signal_raw, see schemas/v1.
#[derive(serde::Serialize)]
struct RawSignalMsg {
    mint: String,
    sig: String,
    source: String,
    ts: i64,
}

async fn process_new_pool(
    source: Source,
    rpc: &RpcClient,
    redis: &mut redis::aio::MultiplexedConnection,
    bus: &streams::StreamCfg,
    channel: &str,
    sig_str: String,
) -> Result<(), Box<dyn std::error::Error>> {
    let signature = Signature::from_str(&sig_str)?;
    let config = RpcTransactionConfig {
        encoding: Some(UiTransactionEncoding::Json),
        commitment: Some(CommitmentConfig::confirmed()),
        max_supported_transaction_version: Some(1),
    };

    let tx = retry::retry(FETCH_TX, || rpc.get_transaction_with_config(&signature, config))
        .await
        .map_err(|e| format!("pool lost, transaction {sig_str} could not be read: {e}"))?;

    let token = match source.find_token(&tx) {
        Ok(token) => token,
        Err(reason) => {
            info!("⏭️ [{}] {sig_str} skipped: {reason}", source.name());
            return Ok(());
        }
    };
    info!("🔥 [{}] NEW TOKEN: {token}", source.name());

    let payload = serde_json::to_string(&RawSignalMsg {
        mint: token,
        sig: sig_str,
        source: source.signal_source().to_string(),
        ts: chrono::Utc::now().timestamp(),
    })?;
    streams::publish(redis, bus, channel, &payload).await?;
    Ok(())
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

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn messages_fit_the_schema() {
        let schema: serde_json::Value =
            serde_json::from_str(include_str!("../../schemas/v1/trade_signal_raw.schema.json")).unwrap();
        let message = RawSignalMsg { mint: "m".into(), sig: "s".into(), source: "pumpswap_create_pool".into(), ts: 1 };
        let fields = serde_json::to_value(&message).unwrap();
        for name in fields.as_object().unwrap().keys() {
            assert!(schema["properties"].get(name).is_some(), "{name} is not in the schema");
        }
        assert!(schema["required"].as_array().unwrap().iter().all(|name| fields.get(name.as_str().unwrap()).is_some()));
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
}
