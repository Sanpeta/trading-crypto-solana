# Message schemas

One [JSON Schema](https://json-schema.org/) for each stream, to write a scanner, a strategy or a tool in any language.

| Stream | Schema | Published by |
|---|---|---|
| `trade_signal_raw` | [`trade_signal_raw`](v1/trade_signal_raw.schema.json) | solana-scanner, or your own scanner |
| `trade_signal` | [`trade_signal`](v1/trade_signal.schema.json) | risk-guard, position-manager, notifier, or your own strategy |
| `trade_fills` | [`trade_fills`](v1/trade_fills.schema.json) | solana-executor |
| `trade_errors` | [`trade_errors`](v1/trade_errors.schema.json) | solana-executor |
| `trade_decisions`, `trade_reject` | [`trade_decisions`](v1/trade_decisions.schema.json) | risk-guard |

Messages are in the field `data` of each stream entry. [`examples/`](examples) has messages from a
real run, with the names and addresses changed.

**What you can count on:** within `v1`, fields are only added. Ignore the ones you don't know. Renaming or removing a
field, or changing what it means, would be a `v2`.

**How it is checked:** CI validates the examples, the messages in the README and the ones from `scripts/demo-events.sh`.
Each service also has a test that its messages fit the schema, so changing one without the other fails.

A new scanner can be as small as this:

```python
import json, redis
bus = redis.Redis()
bus.xadd("trade_signal_raw", {"data": json.dumps({"mint": mint, "source": "my_scanner"})})
```
