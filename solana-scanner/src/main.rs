// 0.25203

mod streams;

use std::env;
use std::str::FromStr;
use std::sync::Arc;
use dotenv::dotenv;
use futures_util::StreamExt;
use log::{info, error}; // Removido 'warn' não usado
use solana_client::{
    nonblocking::pubsub_client::PubsubClient,
    rpc_client::RpcClient,
    rpc_config::{RpcTransactionConfig, RpcTransactionLogsConfig, RpcTransactionLogsFilter},
};
use solana_sdk::{
    commitment_config::CommitmentConfig,
    pubkey::Pubkey,
    signature::Signature,
};
use solana_transaction_status::{UiTransactionEncoding, option_serializer::OptionSerializer}; // Removido UiMessage, adicionado OptionSerializer

// ID Oficial da Raydium V4 (AMM)
const RAYDIUM_V4_PROGRAM_ID: &str = "675kPX9MHTjS2zt1qfr1NYHuzeLXfQM9H24wFSUt1Mp8";
// Token WSOL
const WSOL_MINT: &str = "So11111111111111111111111111111111111111112";

#[tokio::main]
async fn main() -> Result<(), Box<dyn std::error::Error>> {
    dotenv().ok();
    env_logger::init();

    // 1. Configuração
    let rpc_url = env::var("SOLANA_RPC_URL").expect("SOLANA_RPC_URL não definido");
    let wss_url = env::var("SOLANA_WSS_URL").expect("SOLANA_WSS_URL não definido");
    let redis_addr = env::var("REDIS_ADDR").unwrap_or("redis://localhost:6379".to_string());
    let bus = streams::StreamCfg::from_env();
    let out_channel = Arc::new(env::var("REDIS_CHANNEL").unwrap_or("trade_signal_raw".to_string()));

    info!("🚀 Iniciando Scanner Rust...");
    
    // 2. Conectar ao Redis (MODO ASYNC)
    // Usamos get_multiplexed_async_connection que permite clonar a conexão
    let client = redis::Client::open(redis_addr.clone())?;
    let multiplexed_con = client.get_multiplexed_async_connection().await?;
    info!("✅ Redis Async conectado");

    // 3. Clientes Solana
    let rpc_client = Arc::new(RpcClient::new(rpc_url));
    let pubsub_client = PubsubClient::new(&wss_url).await?;

    // 4. Inscrever nos Logs da Raydium
    let raydium_pubkey = Pubkey::from_str(RAYDIUM_V4_PROGRAM_ID)?;
    
    let (mut logs_stream, _unsubscriber) = pubsub_client
        .logs_subscribe(
            RpcTransactionLogsFilter::Mentions(vec![raydium_pubkey.to_string()]),
            RpcTransactionLogsConfig {
                commitment: Some(CommitmentConfig::processed()),
            },
        )
        .await?;

    info!("📡 Escutando Raydium V4...");

    // 5. Loop Infinito
    while let Some(response) = logs_stream.next().await {
        let logs = response.value.logs;
        let signature_str = response.value.signature;

        let is_initialize = logs.iter().any(|log| log.contains("initialize2"));

        if is_initialize {
            info!("🔎 Possível lançamento: {}", signature_str);
            
            let rpc = rpc_client.clone();
            // Agora podemos clonar a conexão Redis porque ela é multiplexada (thread-safe)
            let mut r_con = multiplexed_con.clone();
            let channel = out_channel.clone();
            let bus = bus.clone();

            tokio::spawn(async move {
                if let Err(e) = process_new_pool(&rpc, &mut r_con, &bus, &channel, signature_str).await {
                    error!("Erro no processamento: {}", scrub_secrets(&e.to_string()));
                }
            });
        }
    }

    Ok(())
}

async fn process_new_pool(
    rpc: &RpcClient, 
    redis: &mut redis::aio::MultiplexedConnection, // Tipo correto para conexão async
    bus: &streams::StreamCfg,
    channel: &str,
    sig_str: String
) -> Result<(), Box<dyn std::error::Error>> {
    
    let signature = Signature::from_str(&sig_str)?;

    let tx = rpc.get_transaction_with_config(
        &signature,
        RpcTransactionConfig {
            encoding: Some(UiTransactionEncoding::Json),
            commitment: Some(CommitmentConfig::confirmed()),
            max_supported_transaction_version: Some(0),
        },
    );

    let confirmed_tx = match tx {
        Ok(tx) => tx,
        Err(_) => return Ok(()),
    };

    // CORREÇÃO AQUI: Lidando com OptionSerializer
    if let Some(meta) = confirmed_tx.transaction.meta {
        // Usamos OptionSerializer::Some para casar o padrão corretamente
        if let OptionSerializer::Some(post_token_balances) = meta.post_token_balances {
            for balance in post_token_balances {
                let mint = balance.mint;
                
                if mint != WSOL_MINT && mint != "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v" {
                    let token_address = mint.clone();
                    info!("🔥 NOVA MOEDA: {}", token_address);

                    // Publicar no Redis (Async)
                    #[derive(serde::Serialize)]
                    struct RawSignalMsg {
                        mint: String,
                        sig: String,
                        source: String,
                        ts: i64,
                    }

                    let msg = RawSignalMsg {
                        mint: token_address.clone(),
                        sig: sig_str.clone(),
                        source: "raydium_initialize2".to_string(),
                        ts: chrono::Utc::now().timestamp(),
                    };

                    let payload = serde_json::to_string(&msg)?;
                    streams::publish(redis, bus, channel, &payload).await?;

                    return Ok(());
                }
            }
        }
    }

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
