# syntax=docker/dockerfile:1
FROM golang:1.27-bookworm AS builder

WORKDIR /src
COPY recorder/go.mod recorder/go.sum ./
RUN go mod download

COPY recorder/ ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/recorder .

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates \
 && rm -rf /var/lib/apt/lists/*

COPY --from=builder /out/recorder /usr/local/bin/recorder
WORKDIR /app
ENTRYPOINT ["recorder"]
