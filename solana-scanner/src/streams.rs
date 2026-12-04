//! Event bus on Redis Streams, shared by the Rust services. Keep the copies
//! identical: risk-guard/src/streams.rs and solana-scanner/src/streams.rs
//! (CI fails if they differ). Mirrors solana-executor/streams.go.
#![allow(dead_code)]

use redis::aio::MultiplexedConnection;
use redis::streams::{StreamReadOptions, StreamReadReply};
use redis::{AsyncCommands, RedisResult};

#[derive(Debug, Clone)]
pub struct StreamCfg {
    pub maxlen: usize,
    /// Also PUBLISH every message, so `redis-cli SUBSCRIBE` keeps working.
    pub mirror: bool,
}

impl StreamCfg {
    pub fn from_env() -> Self {
        let maxlen = std::env::var("STREAM_MAXLEN")
            .ok()
            .and_then(|v| v.trim().parse().ok())
            .filter(|v: &usize| *v > 0)
            .unwrap_or(10_000);
        let mirror = !matches!(
            std::env::var("PUBSUB_MIRROR").map(|v| v.trim().to_lowercase()).as_deref(),
            Ok("false") | Ok("0") | Ok("no")
        );
        Self { maxlen, mirror }
    }
}

/// XADD stream MAXLEN ~ n * data <payload>, plus the optional Pub/Sub mirror.
pub async fn publish(con: &mut MultiplexedConnection, cfg: &StreamCfg, stream: &str, payload: &str) -> RedisResult<()> {
    let _: String = redis::cmd("XADD")
        .arg(stream)
        .arg("MAXLEN")
        .arg("~")
        .arg(cfg.maxlen)
        .arg("*")
        .arg("data")
        .arg(payload)
        .query_async(con)
        .await?;
    if cfg.mirror {
        let _: () = con.publish(stream, payload).await?;
    }
    Ok(())
}

/// Creates the consumer group at the end of the stream (old history is never
/// replayed to a new group). An existing group is fine.
pub async fn ensure_group(con: &mut MultiplexedConnection, stream: &str, group: &str) -> RedisResult<()> {
    let res: RedisResult<()> = redis::cmd("XGROUP")
        .arg("CREATE")
        .arg(stream)
        .arg(group)
        .arg("$")
        .arg("MKSTREAM")
        .query_async(con)
        .await;
    match res {
        Err(e) if e.to_string().contains("BUSYGROUP") => Ok(()),
        other => other,
    }
}

/// One XREADGROUP call. `cursor` is "0" for this consumer's pending messages
/// and ">" for new ones. Returns (id, payload) pairs.
pub async fn read_group(
    con: &mut MultiplexedConnection,
    stream: &str,
    group: &str,
    consumer: &str,
    cursor: &str,
    block_ms: usize,
) -> RedisResult<Vec<(String, String)>> {
    let opts = StreamReadOptions::default()
        .group(group, consumer)
        .count(50)
        .block(block_ms);
    let reply: Option<StreamReadReply> = con.xread_options(&[stream], &[cursor], &opts).await?;
    let mut out = vec![];
    for key in reply.map(|r| r.keys).unwrap_or_default() {
        for id in key.ids {
            let payload: String = id
                .map
                .get("data")
                .and_then(|v| redis::from_redis_value(v).ok())
                .unwrap_or_default();
            out.push((id.id, payload));
        }
    }
    Ok(out)
}

pub async fn ack(con: &mut MultiplexedConnection, stream: &str, group: &str, id: &str) -> RedisResult<()> {
    let _: i64 = con.xack(stream, group, &[id]).await?;
    Ok(())
}

/// Next XREADGROUP cursor. While replaying pending messages the cursor moves
/// past the last id returned; once the pending list is empty it becomes ">".
pub fn next_cursor(cursor: &str, batch: &[(String, String)]) -> String {
    if cursor == ">" {
        return ">".to_string();
    }
    match batch.last() {
        Some((id, _)) => id.clone(),
        None => ">".to_string(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn cursor_advances_through_pending_then_switches_to_new() {
        let b = |ids: &[&str]| ids.iter().map(|i| (i.to_string(), String::new())).collect::<Vec<_>>();
        assert_eq!(next_cursor("0", &b(&["5-0", "7-1"])), "7-1");
        assert_eq!(next_cursor("7-1", &b(&[])), ">");
        assert_eq!(next_cursor(">", &b(&["9-0"])), ">");
        assert_eq!(next_cursor("0", &b(&[])), ">");
    }
}

/// Stable consumer name (see consumerName in streams.go).
pub fn consumer_name() -> String {
    std::env::var("CONSUMER_NAME")
        .ok()
        .map(|v| v.trim().to_string())
        .filter(|v| !v.is_empty())
        .unwrap_or_else(|| "main".to_string())
}
