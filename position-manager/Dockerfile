# syntax=docker/dockerfile:1
FROM golang:1.27-bookworm AS builder

WORKDIR /src
COPY position-manager/go.mod position-manager/go.sum ./
RUN go mod download

COPY position-manager/ ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/position-manager .

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates \
 && rm -rf /var/lib/apt/lists/*

COPY --from=builder /out/position-manager /usr/local/bin/position-manager
WORKDIR /app
ENTRYPOINT ["position-manager"]
