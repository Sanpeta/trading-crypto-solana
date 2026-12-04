# syntax=docker/dockerfile:1
FROM golang:1.27-bookworm AS builder

WORKDIR /src
COPY dashboard/go.mod dashboard/go.sum ./
RUN go mod download

COPY dashboard/ ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/dashboard .

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates \
 && rm -rf /var/lib/apt/lists/*

COPY --from=builder /out/dashboard /usr/local/bin/dashboard
WORKDIR /app
EXPOSE 8080
ENTRYPOINT ["dashboard"]
