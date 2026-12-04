# syntax=docker/dockerfile:1
FROM rust:1.99 AS builder

WORKDIR /app/solana-scanner
COPY solana-scanner/ ./
RUN cargo build --release --locked

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates \
 && rm -rf /var/lib/apt/lists/*

COPY --from=builder /app/solana-scanner/target/release/solana-scanner /usr/local/bin/solana-scanner
WORKDIR /app
ENTRYPOINT ["solana-scanner"]
