//! Jupiter Ultra quotes: what buying the token costs, and what selling it
//! right back would return.

use crate::retry::{retry, Backoff};
use serde::Deserialize;
use std::{fmt, time::Duration};

/// Ultra is asked again after a timeout, a rate limit or a server error.
const QUOTE: Backoff =
    Backoff { first: Duration::from_millis(400), max: Duration::from_secs(2), give_up_after: Duration::from_secs(8) };

// NOTE: `priceImpact` is a PERCENTAGE (0.35 = 0.35%);
// `priceImpactPct` is the same value as a fraction, in a string.
#[derive(Debug, Clone, Default, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct Quote {
    price_impact: Option<f64>,
    price_impact_pct: Option<String>,
    pub slippage_bps: Option<i32>,

    pub signature_fee_lamports: Option<u64>,
    pub prioritization_fee_lamports: Option<u64>,
    pub rent_fee_lamports: Option<u64>,

    in_usd_value: Option<f64>,
    out_amount: Option<String>,

    error_code: Option<i64>,
    error_message: Option<String>,
}

impl Quote {
    /// The taker can't pay, so Ultra returns no transaction. The quote is
    /// still there, and that is all the risk check needs.
    pub fn insufficient_funds(&self) -> bool {
        self.error_code == Some(1)
    }

    /// Absolute price impact as a fraction (0.0035 = 0.35%). Prefers
    /// `priceImpactPct` (fraction) and falls back to `priceImpact` (percent).
    pub fn impact(&self) -> Option<f64> {
        self.price_impact_pct
            .as_deref()
            .and_then(|v| v.trim().parse::<f64>().ok())
            .or_else(|| self.price_impact.map(|p| p / 100.0))
            .map(f64::abs)
    }

    /// Base units received.
    pub fn out_amount(&self) -> Option<u64> {
        self.out_amount.as_deref()?.parse().ok()
    }

    /// USD paid per whole token.
    pub fn price_usd(&self, decimals: u8) -> Option<f64> {
        let tokens = self.out_amount()? as f64 / 10f64.powi(decimals.into());
        let price = self.in_usd_value? / tokens;
        (price.is_finite() && price > 0.0).then_some(price)
    }
}

/// Share of the money lost by buying and selling right away. Fees and price
/// impact take 1 to 3% in a healthy pool.
pub fn round_trip_loss(paid: u64, returned: u64) -> f64 {
    if paid == 0 {
        return 1.0;
    }
    1.0 - returned as f64 / paid as f64
}

#[derive(Debug, Clone, PartialEq)]
pub enum QuoteError {
    /// Jupiter answered, and there is no such trade.
    NoTrade(String),
    /// No answer: says nothing about the token.
    Unavailable(String),
}

impl fmt::Display for QuoteError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::NoTrade(why) => write!(f, "{why}"),
            Self::Unavailable(why) => write!(f, "no answer from Jupiter: {why}"),
        }
    }
}

pub struct Jupiter {
    pub http: reqwest::Client,
    pub base: String, // https://api.jup.ag
    pub api_key: String,
}

impl Jupiter {
    /// Without a taker Ultra returns a plain quote.
    pub async fn quote(&self, input: &str, output: &str, amount: u64, taker: &str) -> Result<Quote, QuoteError> {
        // A definitive "no" ends the retries: it is carried inside Ok.
        retry(QUOTE, || async {
            match self.ask(input, output, amount, taker).await {
                Err(QuoteError::Unavailable(why)) => Err(why),
                answer => Ok(answer),
            }
        })
        .await
        .unwrap_or_else(|why| Err(QuoteError::Unavailable(why)))
    }

    async fn ask(&self, input: &str, output: &str, amount: u64, taker: &str) -> Result<Quote, QuoteError> {
        let mut url = format!("{}/ultra/v1/order?inputMint={input}&outputMint={output}&amount={amount}", self.base);
        if !taker.is_empty() {
            url.push_str("&taker=");
            url.push_str(taker);
        }
        let mut req = self.http.get(url);
        if !self.api_key.is_empty() {
            req = req.header("x-api-key", &self.api_key);
        }
        let unavailable = |e: reqwest::Error| QuoteError::Unavailable(e.to_string());
        let resp = req.send().await.map_err(unavailable)?;
        let status = resp.status().as_u16();
        let body = resp.text().await.map_err(unavailable)?;
        read_answer(status, &body)
    }
}

fn read_answer(status: u16, body: &str) -> Result<Quote, QuoteError> {
    match status {
        200..=299 => {}
        // Bad request and not found are about this trade. The rest (bad key,
        // rate limit, server errors) is about us or Jupiter.
        400 | 404 | 422 => return Err(QuoteError::NoTrade(format!("HTTP {status}: {}", short(body)))),
        _ => return Err(QuoteError::Unavailable(format!("HTTP {status}: {}", short(body)))),
    }
    let quote: Quote = serde_json::from_str(body).map_err(|e| QuoteError::Unavailable(format!("unreadable answer: {e}")))?;
    if quote.insufficient_funds() && quote.impact().is_some() {
        return Ok(quote);
    }
    if quote.error_code.is_some() || quote.error_message.is_some() {
        return Err(QuoteError::NoTrade(format!("error {:?}: {:?}", quote.error_code, quote.error_message)));
    }
    Ok(quote)
}

fn short(body: &str) -> String {
    body.chars().take(200).collect()
}

#[cfg(test)]
mod tests {
    use super::*;

    fn quote(body: &str) -> Quote {
        read_answer(200, body).unwrap()
    }

    #[test]
    fn price_impact_is_a_fraction() {
        let mut q = quote(r#"{"priceImpact":-0.3535,"priceImpactPct":"-0.003535"}"#);
        assert!((q.impact().unwrap() - 0.003535).abs() < 1e-12);
        q.price_impact_pct = None; // fallback: percent -> fraction
        assert!((q.impact().unwrap() - 0.003535).abs() < 1e-12);
        q.price_impact = None;
        assert_eq!(q.impact(), None);
    }

    #[test]
    fn insufficient_funds_keeps_the_quote() {
        let q = quote(r#"{"errorCode":1,"errorMessage":"Insufficient funds","priceImpact":-0.18,"priceImpactPct":"-0.0018"}"#);
        assert!(q.insufficient_funds());
        assert!((q.impact().unwrap() - 0.0018).abs() < 1e-12);
    }

    #[test]
    fn price_comes_from_the_quote() {
        // $0.60 buys 30,000 tokens of 6 decimals
        let price = quote(r#"{"inUsdValue":0.6,"outAmount":"30000000000"}"#).price_usd(6).unwrap();
        assert!((price - 0.00002).abs() < 1e-12, "{price}");
        assert_eq!(quote(r#"{"inUsdValue":0.6,"outAmount":"0"}"#).price_usd(6), None);
        assert_eq!(quote(r#"{"outAmount":"5"}"#).price_usd(6), None);
    }

    #[test]
    fn round_trip_matches_mainnet_quotes() {
        // 0.01 SOL in and out of a pool with 25 SOL, and of a drained one
        assert!((round_trip_loss(10_000_000, 9_729_000) - 0.0271).abs() < 1e-9);
        assert!(round_trip_loss(10_000_000, 70_878) > 0.99);
        assert_eq!(round_trip_loss(0, 5), 1.0);
    }

    #[test]
    fn no_route_is_an_answer_and_a_rate_limit_is_not() {
        // body returned for a token that can't be sold
        let no_route = read_answer(400, r#"{"requestId":"x","error":"Failed to get quotes"}"#);
        assert!(matches!(no_route, Err(QuoteError::NoTrade(_))), "{no_route:?}");
        assert!(matches!(read_answer(200, r#"{"errorCode":3,"errorMessage":"no"}"#), Err(QuoteError::NoTrade(_))));
        for status in [401, 429, 500, 503] {
            assert!(matches!(read_answer(status, "x"), Err(QuoteError::Unavailable(_))), "{status}");
        }
        assert!(matches!(read_answer(200, "<html>"), Err(QuoteError::Unavailable(_))));
    }

    /// Answers each request with the next of `replies`, then repeats the last.
    async fn server(replies: &'static [(u16, &'static str)]) -> (Jupiter, std::sync::Arc<std::sync::atomic::AtomicUsize>) {
        use std::sync::atomic::{AtomicUsize, Ordering};
        use tokio::io::{AsyncReadExt, AsyncWriteExt};
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let base = format!("http://{}", listener.local_addr().unwrap());
        let calls = std::sync::Arc::new(AtomicUsize::new(0));
        let count = calls.clone();
        tokio::spawn(async move {
            loop {
                let (mut socket, _) = listener.accept().await.unwrap();
                let n = count.fetch_add(1, Ordering::SeqCst);
                let (status, body) = replies[n.min(replies.len() - 1)];
                let _ = socket.read(&mut [0u8; 4096]).await;
                let reply = format!("HTTP/1.1 {status} x\r\ncontent-length: {}\r\nconnection: close\r\n\r\n{body}", body.len());
                let _ = socket.write_all(reply.as_bytes()).await;
            }
        });
        (Jupiter { http: reqwest::Client::new(), base, api_key: String::new() }, calls)
    }

    #[tokio::test]
    async fn a_rate_limit_is_retried_and_a_missing_route_is_not() {
        use std::sync::atomic::Ordering::SeqCst;
        let (jup, calls) = server(&[(429, "slow down"), (200, r#"{"outAmount":"7"}"#)]).await;
        assert_eq!(jup.quote("a", "b", 1, "").await.unwrap().out_amount(), Some(7));
        assert_eq!(calls.load(SeqCst), 2);

        let (jup, calls) = server(&[(400, "Failed to get quotes")]).await;
        assert!(matches!(jup.quote("a", "b", 1, "").await, Err(QuoteError::NoTrade(_))));
        assert_eq!(calls.load(SeqCst), 1);
    }
}
