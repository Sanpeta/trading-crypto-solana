## What & why

<!-- What does this PR change, and why? Link the issue: Closes #... -->

## Services touched

- [ ] solana-scanner
- [ ] risk-guard
- [ ] solana-executor
- [ ] position-manager
- [ ] docker / CI / docs

## Checklist

- [ ] No secrets, private keys or real API keys in the diff
- [ ] New/changed env vars are in `.env.example` and the README
- [ ] Redis payload changes are documented in the README *Message contracts*
- [ ] `go vet` / `cargo clippy` pass for the touched services
- [ ] Tested without real funds (or with a throwaway wallet) — describe how:
