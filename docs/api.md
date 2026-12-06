---
title: HTTP API
---

# HTTP API

The local Compose service listens on `http://localhost:8080`. Send JSON to the two POST endpoints below. The request body limit is 1 MiB. IDs are non-empty strings of up to 64 Unicode code points with no control characters. Supply money as a positive decimal **string** (for example, `"25.00"`) and pair it with `EUR`, `USD` or `GBP`.

## Record activity: `POST /events`

Send a single event object or an array of 1–500 events. Every event needs `eventId`, `playerId`, `occurredAt` (RFC 3339 with an offset or `Z`), and `type`. Timestamps more than five minutes ahead of the server clock are rejected. The following fields are required by event type:

| Event type | Additional required fields |
| --- | --- |
| `LOGIN` | `deviceId` |
| `DEPOSIT_ATTEMPT`, `DEPOSIT_APPROVED`, `DEPOSIT_DECLINED`, `WITHDRAWAL_REQUESTED` | `amount`, `currency`, `paymentMethodId` |
| `BET`, `WIN` | `amount`, `currency` |
| `BET_VOIDED` | `voidedEventId` (the original bet ID) |
| `PAYOUT_METHOD_ADDED` | `paymentMethodId` |
| `PASSWORD_RESET` | None |

```sh
now=$(date -u +%Y-%m-%dT%H:%M:%SZ)
curl --fail-with-body http://localhost:8080/events \
  -H 'Content-Type: application/json' \
  --data "{\"eventId\":\"demo-deposit-1\",\"playerId\":\"demo-player\",\"occurredAt\":\"$now\",\"type\":\"DEPOSIT_APPROVED\",\"paymentMethodId\":\"demo-method\",\"amount\":\"25.00\",\"currency\":\"EUR\"}"
```

A success response contains `accepted` and `duplicates` counts. Acknowledgment comes after storage and projection update. If any event is invalid, the entire batch is rejected. If a response is lost, retry the same events with the same IDs; existing IDs are deduplicated and the original payload wins.

## Evaluate risk: `POST /decisions`

Send `playerId` and `action`: `DEPOSIT_ATTEMPT`, `WITHDRAWAL`, or `BONUS_CLAIM`. Deposit and withdrawal requests also need `paymentMethodId`, `amount`, and `currency`. Supply `deviceId` when available so device-dependent checks can run.

```sh
curl --fail-with-body http://localhost:8080/decisions \
  -H 'Content-Type: application/json' \
  --data '{"playerId":"demo-player","action":"WITHDRAWAL","paymentMethodId":"demo-method","amount":"10.00","currency":"EUR"}'
```

On a fresh instance, after the example deposit and before any play, expect `HOLD` with `R2_CASHOUT_WITHOUT_PLAY`. A response contains `decision` (`ALLOW`, `REVIEW`, or `HOLD`) and a `reasons` array. The API does not store decision responses. See the [rule table and evaluation semantics](ARCHITECTURE.html#rule-projection).

## Health, errors and metrics

- `GET /health/live` checks liveness; `GET /health/ready` checks whether the projection can serve requests.
- `GET /metrics` exposes Prometheus text metrics.
- Invalid JSON, invalid fields, and oversized bodies produce a `400`. The event endpoint can return `503` during overload; both POST endpoints can return `503` during recovery. A withdrawal can also return `503 AS_OF_UNAVAILABLE` when the projection cannot evaluate it exactly at the requested time.
- The API normally uses its server clock. `X-Test-Now` overrides it only with `TEST_MODE=true`; see [seeded verification](TESTING.html#seeded-scenario-verification).
