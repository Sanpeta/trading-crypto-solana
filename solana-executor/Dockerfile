# syntax=docker/dockerfile:1
FROM golang:1.27-bookworm AS builder

WORKDIR /src
COPY solana-executor/go.mod solana-executor/go.sum ./
RUN go mod download

COPY solana-executor/ ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/solana-executor .

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates \
 && rm -rf /var/lib/apt/lists/*

COPY --from=builder /out/solana-executor /usr/local/bin/solana-executor

WORKDIR /app
ENTRYPOINT ["solana-executor"]
