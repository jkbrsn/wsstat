# wsstat JSON output schema

`wsstat ... -o json` emits **newline-delimited JSON (NDJSON)**: one self-describing JSON
object per line. Every record carries a `schema_version` and a `type`, so a consumer can
parse each line independently — including streamed `subscription_message` lines and the
final `error` record on the failure path.

[`wsstat-output-v1.schema.json`](./wsstat-output-v1.schema.json) is a JSON Schema
(draft 2020-12) that validates a single record. It is a `oneOf` over the record types,
discriminated by `type`.

## Record types

| `type`                 | Emitted by                          | Notes |
|------------------------|-------------------------------------|-------|
| `timing`               | `measure` (and `stream` startup)    | per-phase `durations_ms` + cumulative `timeline_ms` |
| `response`             | `measure` with a payload            | decoded response body |
| `subscription_summary` | `stream` (periodic + final)         | per-subscription counts and timing |
| `subscription_message` | `stream`, one per inbound frame     | streamed live |
| `subscription_error`   | `stream`, one per per-frame error   | the read error that ended the stream; not for a normal close |
| `ping_reply`           | `ping`, one per ping                | `rtt_ms` on a pong; `lost` + `error` on a miss |
| `ping_summary`         | `ping`, final record                | sent/received/loss and RTT aggregates |
| `check_report`         | `check`, one per run                | ordered check catalog + per-status counts |
| `error`                | any mode, runtime failure           | written to stdout so the stream stays parseable |

## Versioning

`schema_version` is a **single monotonic version covering the whole output family as a
unit**:

- A breaking change to *any* record (a removed/renamed field, or a changed value shape)
  bumps the version for *all* records: `1.0` -> `2.0`.
- Additive fields (new optional keys) do **not** bump the version.
- New record types are additive too: consumers must ignore records whose `type` they do not
  recognize.

Because additive growth keeps the same version, this schema is intentionally **open**:
it does not set `additionalProperties: false`, so output that has gained new optional
fields still validates against the published `1.x` document. Validate the fields you
depend on; do not assume the set is closed.

Additions within `1.0`:

- `ping_reply`, `ping_summary` records: `ping` mode.
- `check_report` record: `check` mode.
- `subscription_error` record: per-frame stream errors, previously plain text on stderr.
- `target.tls.curve`, `target.tls.hello_retry_request`: negotiated TLS key-exchange group and
  whether the server sent a HelloRetryRequest.
- `subscriptions[].dropped` on `subscription_summary`: frames discarded on a full delivery
  buffer.

When a stream ends on an abrupt close, the failure is recorded in the summary's
`subscriptions[].error`. If `-c N` was not reached, it also appears in a final `error`
record and the run exits 1; once `N` frames have arrived, the run exits 0 with no final
`error` record. The `subscription_error` record is best effort: it is omitted when the
delivery buffer is full. Key on the final `error` record (or the exit code) for the run
outcome.

### Timing precision

`durations_ms` / `timeline_ms` values are **float milliseconds with microsecond
resolution** (rounded to 3 decimals), so a sub-millisecond phase renders non-zero rather
than truncating to `0`. They are declared as `number` (not `integer`); consumers must not
assume integer values. This precision is part of `1.0`.

## Validating

```sh
wsstat measure -o json wss://example.test/ws \
  | while read -r line; do echo "$line" | check-jsonschema --schemafile docs/schema/wsstat-output-v1.schema.json /dev/stdin; done
```

(any draft 2020-12 validator works; the example uses `check-jsonschema`).
