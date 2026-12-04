# Security Policy

This project signs real Solana transactions with a private key. Security bugs
here can mean lost funds, so please report them privately.

## Reporting a vulnerability

- **Do not open a public issue.**
- Use GitHub's **[Private vulnerability reporting](../../security/advisories/new)**
  (Security tab → "Report a vulnerability").
- Include: affected service, steps to reproduce, impact, and a suggested fix if you have one.

You should get an acknowledgement within 72 hours.

## Scope

In scope:

- Leaks of private keys / API keys (logs, images, error messages)
- Ways to make the executor sign a transaction it should not (malformed signals,
  Redis injection, unexpected Jupiter responses)
- Risk-guard bypasses that let an obviously malicious token reach the executor

Out of scope: trading losses, market risk, rug pulls that pass the documented checks.

## Operating safely

- Run the executor with a **dedicated hot wallet** that holds only what you can afford to lose.
- Never commit `.env` files. They are git-ignored; keep it that way.
- Install the pre-commit secret scan described in [CONTRIBUTING.md](CONTRIBUTING.md).
- Do not expose Redis to the internet: anyone who can `PUBLISH` to `trade_signal`
  can make the executor buy or sell.
- If a key ever reaches a commit, **assume it is compromised**: move the funds and
  rotate the key. Rewriting git history alone is not enough.
