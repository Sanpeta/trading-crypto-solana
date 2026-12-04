# syntax=docker/dockerfile:1
FROM rust:1.99 AS builder

WORKDIR /app/risk-guard
COPY risk-guard/ ./
RUN cargo build --release --locked

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates \
 && rm -rf /var/lib/apt/lists/*

COPY --from=builder /app/risk-guard/target/release/risk-guard /usr/local/bin/risk-guard
WORKDIR /app
ENTRYPOINT ["risk-guard"]
