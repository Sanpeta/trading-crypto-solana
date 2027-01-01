# Contributing

Thanks for helping! This project is a small, readable, multi-language
(Rust + Go) trading pipeline for Solana. Contributions of every size are welcome.

## Ground rules

1. **Never commit secrets.** Only `*.env.example` files with placeholders belong in git.
2. **Never test with real funds by default.** Use a throwaway wallet with a few cents of SOL.
3. Keep services independent: they talk **only** through Redis channels.
   If you change a payload, update the *Message contracts* section of the README.

## Dev setup

```bash
git clone https://github.com/Sanpeta/trading-crypto-solana.git
cd trading-crypto-solana
for s in solana-scanner risk-guard solana-executor position-manager dashboard recorder notifier; do cp $s/.env.example $s/.env; done
cp .env.example .env
docker compose -f docker-compose.yml -f docker-compose.dev.yml up -d redis postgres
```

Run a single service locally:

```bash
# Rust
cd risk-guard && RUST_LOG=info cargo run
# Go
cd position-manager && go run .
```

## Secret scanning (please install)

```bash
brew install gitleaks   # or see https://github.com/gitleaks/gitleaks
cat > .git/hooks/pre-commit <<'HOOK'
#!/bin/sh
exec gitleaks git --pre-commit --staged --redact --no-banner
HOOK
chmod +x .git/hooks/pre-commit
```

CI also runs gitleaks on every push and pull request.

## Before opening a PR

```bash
# Go services
(cd solana-executor && go vet ./... && go build ./...)
(cd position-manager && go vet ./... && go build ./...)
# Rust services
(cd risk-guard && cargo fmt --check && cargo clippy)
(cd solana-scanner && cargo fmt --check && cargo clippy)
```

- One logical change per PR, with a clear description of *why*.
- Commit style: `feat:`, `fix:`, `docs:`, `refactor:`, `test:`, `chore:`.
- New env vars → add them to the service's `.env.example` **and** the README tables.

## Good first contributions

Look for issues labelled **`good first issue`**, or pick something from the
[Roadmap](README.md#-roadmap) — `DRY_RUN` mode, unit tests for the risk scoring,
and new scanners (PumpSwap, Meteora, Raydium CPMM) are great starting points.

## Code of conduct

Be respectful and constructive. We follow the
[Contributor Covenant v2.1](https://www.contributor-covenant.org/version/2/1/code_of_conduct/).
Report unacceptable behaviour privately to the maintainer.
