//! Retry with exponential backoff, shared by the Rust services. Keep the copies
//! identical: risk-guard/src/retry.rs and solana-scanner/src/retry.rs (CI fails
//! if they differ).

use std::fmt::Display;
use std::future::Future;
use std::time::Duration;
use tokio::time::{sleep, Instant};

#[derive(Clone, Copy)]
pub struct Backoff {
    pub first: Duration,
    pub max: Duration,
    /// No new attempt starts after this much time.
    pub give_up_after: Duration,
}

/// Calls `attempt` until it succeeds. On giving up, returns how many attempts
/// were made and the last error.
pub async fn retry<T, E, F, Fut>(backoff: Backoff, mut attempt: F) -> Result<T, String>
where
    E: Display,
    F: FnMut() -> Fut,
    Fut: Future<Output = Result<T, E>>,
{
    let start = Instant::now();
    let mut wait = backoff.first;
    let mut attempts = 0;
    loop {
        attempts += 1;
        let error = match attempt().await {
            Ok(value) => return Ok(value),
            Err(e) => e,
        };
        if start.elapsed() + wait > backoff.give_up_after {
            return Err(format!("{attempts} attempts in {:.1}s, last error: {error}", start.elapsed().as_secs_f32()));
        }
        sleep(wait).await;
        wait = (wait * 2).min(backoff.max);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::cell::Cell;

    const FAST: Backoff = Backoff {
        first: Duration::from_millis(1),
        max: Duration::from_millis(4),
        give_up_after: Duration::from_millis(60),
    };

    #[tokio::test]
    async fn keeps_trying_until_it_works() {
        let calls = Cell::new(0);
        let out = retry(FAST, || {
            calls.set(calls.get() + 1);
            let n = calls.get();
            async move { if n < 4 { Err("not yet") } else { Ok(n) } }
        })
        .await;
        assert_eq!(out, Ok(4));
    }

    #[tokio::test]
    async fn gives_up_and_reports_the_last_error() {
        let calls = Cell::new(0);
        let out: Result<(), String> = retry(FAST, || {
            calls.set(calls.get() + 1);
            async { Err("still missing") }
        })
        .await;
        let error = out.unwrap_err();
        assert!(calls.get() > 1, "must retry");
        assert!(error.contains("still missing") && error.starts_with(&calls.get().to_string()), "{error}");
    }
}
