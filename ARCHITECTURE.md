# Tomato Live — Architecture

Tomato Live is a real-time food delivery and order-dispatch platform built as a **Go 1.26 modular monolith** backed by **PostgreSQL 16** (with **River** transactional job queues), **Redis 7** (GEO index, presence ZSET, atomic Lua ingest, pub/sub, GCRA rate limiting), and a **React 19 + TypeScript + Leaflet** web client.

---

## 1. System Overview & Process Modes

A single Go binary (`cmd/tomato`) separates read/write API traffic from background orchestration while keeping deployment simple:

| Mode | Command | Responsibility |
|---|---|---|
| API Gateway | `tomato api` | Stateless HTTP + SSE server (`chi` + `Huma v2` with OpenAPI 3.1 at `/docs` and `/openapi.json`) |
| Worker | `tomato worker` | River background workers and leader-elected periodic jobs (offer expiry, presence/offer sweepers, reconciler, surge, delay classifier) |
| Combined | `tomato all` | Both API and worker in one process for local dev / single-node hosts (still strictly queue-driven via River) |
| Utilities | `tomato migrate` / `seed` / `sign-webhook` | Goose + River migrations, demo data seeding, HMAC webhook signing helper |

```mermaid
flowchart LR
    subgraph Clients["Clients"]
        Web["React 19 + Leaflet UI\n(Customer / Restaurant / Rider / Admin)"]
        PGW["Payment Provider\n(HMAC Webhooks)"]
    end

    subgraph Backend["Go Binary (cmd/tomato)"]
        API["API Mode (chi + Huma v2)\nREST + SSE Hub"]
        WRK["Worker Mode (River)\nDispatch / Expiry / Sweepers / Delays"]
    end

    subgraph Data["Data Stores"]
        PG[("PostgreSQL 16\nOLTP State + River Jobs\nPartial Unique Indexes")]
        RD[("Redis 7\nGEO + Presence ZSET + Lua\nPub/Sub + GCRA Rate Limit")]
    end

    LLM["Groq / Anthropic API\n(Optional, tool loop)"]

    Web -->|REST + SSE| API
    PGW -->|Signed POST| API
    API -->|ACID Tx + InsertTx| PG
    API -->|Lua ping / Cache / PubSub / Rate Limit| RD
    API -->|Read-only tool loop| LLM
    WRK -->|Jobs + Leader Periodic| PG
    WRK -->|GEOSEARCH / Presence / Surge| RD
    RD -->|Pub/Sub fan-out| API
```

---

## 2. Repository & Module Map

```text
cmd/
  tomato/           Main binary (api | worker | all | migrate | seed | sign-webhook)
  evalcheck/        Black-box rubric verifier (--bonus)
  simulator/        Load simulator (quick | g2 | eval300)
db/migrations/      Embedded goose SQL schema (00001_init.sql)
docs/adr/           Architecture Decision Records (0001 River, 0002 HTTP LLM loop)
internal/
  auth/             JWT auth, bcrypt, RBAC (CUSTOMER | RESTAURANT | RIDER | ADMIN)
  httpapi/          chi + Huma router, middleware, error envelopes, money (paise), GCRA limiter
  orders/           Order catalog, service, and single-source TransitionTable state machine
  payments/         HMAC-SHA256 webhook verification (raw bytes) & idempotent settlement
  riders/           Zero-Postgres Redis Lua GPS ingest, EWMA speed smoothing, presence
  dispatch/         GEOSEARCH dispatch, DB-clock 30 s offers, batching, surge, River workers
  tracking/         Shared Redis pub/sub SSE hub, subscribe-before-snapshot, phase-aware ETA
  delays/           Deterministic stage-overrun delay classifier (every 30 s)
  support/          Grounded AI support (Groq / Anthropic / deterministic template fallback)
  ops/              Admin ops endpoints & live SQL invariant checks (I1–I6)
  platform/         clock, config, db (InTx + AfterCommit), geo, jobs, logging, metrics, redis
test/race/          Integration concurrency race suite (-tags=integration -race)
web/                React 19 + TypeScript + Vite 6 + Tailwind v4 + Leaflet frontend
```

---

## 3. Data Stores & Schema Design

### PostgreSQL 16 (`db/migrations/00001_init.sql`)
- **Entities:** `users`, `restaurants`, `menu_items`, `customers`, `riders`, `orders`, `order_items`, `dispatch_offers`, `order_events`, `payments`, `webhook_events`, `idempotency_keys`, `order_delays`.
- **Money representation:** All monetary values stored as integer `bigint` in `paise` (decoded via `json.Number`) to eliminate floating-point rounding errors.
- **Database-enforced invariants:**
  - `offers_one_pending_per_order` — partial unique index (`WHERE status = 'PENDING'`)
  - `offers_one_pending_per_rider` — partial unique index (`WHERE status = 'PENDING'`)
  - `offers_one_accepted_per_order` — partial unique index (`WHERE status = 'ACCEPTED'`)
  - `payments_one_success_per_order` — partial unique index (`WHERE status = 'SUCCEEDED'`)
  - `rider_load_within_capacity` — `CHECK (active_load >= 0 AND active_load <= capacity)`
  - `rider_iff_assigned` — `CHECK ((rider_id IS NOT NULL) = (dispatch_status = 'ASSIGNED'))`
  - `paid_before_accepted` — `CHECK (status IN ('PLACED','CANCELLED') OR payment_status = 'PAID')`
  - `UNIQUE (customer_id, idempotency_key)` — idempotent order creation

### Redis 7
- `rider:geo` — GEO index of rider coordinates for `GEOSEARCH`
- `rider:seen` — ZSET mapping `rider_id → last_seen_ms` (freshness gate; stale GEO members are never trusted)
- `rider:{id}:loc` — Hash storing `lat`, `lng`, `ts`, `seen_ms`, `heading`, `speed_kmh`, `ewma_kmh`
- `rider:{id}:trail` — Capped list (120 points) for stationary-rider delay detection
- `rider:{id}:orders` — Set of active order IDs assigned to the rider
- `order:{id}:track` — Cached order tracking metadata + previous ETA for jitter smoothing
- `order:{id}` / `rider:{id}` — Pub/Sub channels for SSE fan-out
- `dispatch:waiting` — GEO set of unassigned `READY` orders woken immediately when a rider comes online

---

## 4. Order State Machine (`internal/orders/statemachine.go`)

```mermaid
stateDiagram-v2
    [*] --> PLACED
    PLACED --> ACCEPTED : payment.succeeded / restaurant / admin
    PLACED --> CANCELLED : customer / restaurant / admin / system
    ACCEPTED --> READY : restaurant / admin
    ACCEPTED --> CANCELLED : customer / restaurant / admin
    READY --> PICKED_UP : assigned rider / admin
    READY --> CANCELLED : restaurant / admin
    PICKED_UP --> DELIVERED : assigned rider / admin
    PICKED_UP --> CANCELLED : admin
    DELIVERED --> [*]
    CANCELLED --> [*]
```

- Assignment is tracked orthogonally via `dispatch_status` (`NOT_STARTED → SEARCHING → OFFERED → ASSIGNED`) and `rider_id`.
- `ValidateTransition` enforces fixed error precedence: `401` (unauthenticated) → `403` (role or ownership) → `409 INVALID_TRANSITION` → `409` guards (`PAYMENT_REQUIRED`, `NOT_ASSIGNED_RIDER`).
- Calling `ACCEPTED` again on an already-accepted order as the owning restaurant is an idempotent `200` no-op.

---

## 5. Payment Webhook Flow (`internal/payments/`)

```mermaid
sequenceDiagram
    participant P as Payment Provider
    participant API as Tomato API
    participant PG as PostgreSQL
    participant RD as Redis Pub/Sub

    P->>API: POST /api/webhooks/payments (raw body + X-Signature)
    API->>API: Parse t & v1 candidates, check ±300 s tolerance
    API->>API: HMAC-SHA256(secret, t + "." + rawBody) via hmac.Equal
    API->>API: Decode JSON with json.Number → integer paise
    API->>PG: Begin Tx: deduplicate webhook_events.event_id
    API->>PG: Enforce payments_one_success_per_order + amount match
    API->>PG: Optional auto-accept (PLACED → ACCEPTED)
    API->>PG: Commit Tx
    API-->>RD: tx.AfterCommit: publish status/ETA update
    API-->>P: 200 OK { received: true, duplicate: false }
```

- Supports **key rotation** (multiple `v1=` values in `X-Signature`).
- Request body is capped at 64 KB and verified strictly against raw bytes before decoding.

---

## 6. Concurrency, Dispatch & Correctness Invariants

1. **Global Lock Order:** Every write transaction acquires row locks strictly in order:
   `orders → dispatch_offers → riders`
   (automatic retries handle SQLSTATE `40001` / `40P01`).
2. **DB-Clock 30 s Deadlines:** Worker wall clocks are never trusted for offer expiry. `AcceptOffer` executes:
   ```sql
   UPDATE dispatch_offers
   SET status = 'ACCEPTED', responded_at = now()
   WHERE id = $1 AND status = 'PENDING' AND expires_at > now()
   RETURNING order_id
   ```
   Late accepts immediately expire the offer, enqueue re-dispatch for `round + 1`, commit, and return `409 OFFER_EXPIRED`.
3. **Post-Commit Side Effects:** All Redis publishes and cache syncs execute inside `tx.AfterCommit`, preventing rolled-back transactions from leaking ghost events.
4. **Live Runtime Invariants (`GET /api/ops/invariants`, `internal/ops/invariants.go`):**
   - `I1_multiple_accepted_offers`
   - `I2_rider_load_mismatch_or_over_capacity`
   - `I3_assigned_order_missing_accepted_offer`
   - `I4_offer_accepted_after_deadline`
   - `I5_unpaid_order_past_placed`
   - `I6_multiple_succeeded_payments`
   Counts are exported continuously to Prometheus (`tomato_invariant_violations`).

---

## 7. Zero-Postgres Location Ingest & Live SSE Tracking

### Rider Location Hot Path (`internal/riders/location.go`)
- Each ping executes a single atomic Redis Lua script (`pingLua`):
  1. Drops stale / out-of-order pings (`prev_ts >= incoming_ts`).
  2. Updates `GEOADD rider:geo`, `ZADD rider:seen`, `HSET rider:{id}:loc`, and caps `rider:{id}:trail` to 120 entries.
  3. Returns whether the rider transitioned `OFFLINE → ONLINE` (which enqueues async Postgres persistence + `rider_available` dispatch wake-up) and active `order_id`s.
- **EWMA speed smoothing** (`alpha = 0.3`) with GPS glitch rejection (`> 120 km/h` excluded from speed estimates).
- Tracking fan-out is throttled to at most once every 2 seconds per active order.

### SSE Hub (`internal/tracking/hub.go`)
- **One shared Redis pub/sub connection per API replica.** Subscribes to `order:{id}` only when the first local client connects and unsubscribes when the last leaves.
- **Subscribe-before-snapshot** eliminates race windows between initial HTTP snapshot and live updates.
- **Bounded back-pressure (`64`-msg buffer):** drops older `location` / `eta` frames when a client stalls, while preserving critical `snapshot`, `status`, and `end` events.
- **Keepalives:** `: keepalive` comments every 15 seconds.

### Phase-Aware ETA (`internal/tracking/eta.go`)
- Phases: `PREPARING`, `SEARCHING`, `TO_RESTAURANT`, `TO_CUSTOMER`, `DONE`.
- Uses a `1.3×` urban road factor (behind swappable `RoutingProvider`), pickup/dropoff dwell times (90 s / 60 s), speed clamping (`10–35 km/h`), and 50/50 jitter smoothing against the decayed previous ETA.

---

## 8. Delay Classification & Grounded AI Support

### Delay Classifier (`internal/delays/classifier.go`)
- Periodic 30 s River job computes per-stage overruns and persists results to `order_delays`:
  - `PAYMENT_DELAY`, `RESTAURANT_PREP_DELAY`, `DISPATCH_DELAY`, `RIDER_PICKUP_DELAY`, `DELIVERY_DELAY`
  - Sub-tags: `RIDER_WAITING_FOR_FOOD`, `NO_RIDERS_IN_RADIUS`, `OFFERS_EXPIRED`, `HIGH_DEMAND`, `RIDER_FAR`, `RIDER_STATIONARY`, `RIDER_OFFLINE`, `BATCHED_ROUTE`

### Grounded AI Support (`internal/support/`)
- **Authorization first:** Resolves and verifies caller ownership of the order *before* any LLM call.
- **Read-only tool loop (max 4 rounds):** `get_order_status`, `get_order_timeline`, `get_rider_location_and_eta`, `get_delay_analysis`, `list_my_recent_orders` with deterministic sampling (`temperature=0, top_p=1, seed=42`).
- **Provider chain:** Groq (`openai/gpt-oss-120b` when `GROQ_API_KEY` is set) → Anthropic Messages API (when `ANTHROPIC_API_KEY` is set) → deterministic grounded template fallback.
- **Claim verification:** Every LLM `submit_answer` is validated deterministically (`VerifyClaims`) against authoritative Postgres/Redis facts; ungrounded outputs are rejected and replaced with the template answer (`tomato_support_llm_guard_failures_total`).

---

## 9. Bonus Features (Flag-Gated)

- **2-Order Route Batching (`internal/dispatch/scoring.go`):** Evaluates both drop orderings (`A→B` and `B→A`), enforcing pickup gap ≤ 500 m, rider proximity ≤ 300 m if A is already picked up, detour caps (1.5 km normal / 3.0 km surge), and max 5 min delay to the existing order before granting a capped distance bonus.
- **Geohash-5 Surge Priority (`internal/dispatch/surge.go`):** Computes `demand / max(supply, 1)` per ~5×5 km zone (`NORMAL`, `BUSY`, `SURGE`), stepping up dispatch search radius one round sooner during surge.
- **GCRA Rate Limiting (`internal/httpapi/`):** Redis-backed rate limiter returning HTTP `429` cleanly on write and support endpoints.

---

## 10. Frontend (`web/`)

React 19 + TypeScript + Vite 6 + Tailwind v4 + Leaflet with role-based routes (`web/src/App.tsx`):
- `/auth` — Sign in / register
- `/customer` — Menu, cart, order placement, payment webhook helper, live SSE map tracking, AI support chat
- `/restaurant` — Incoming orders, accept / mark ready / cancel workflow
- `/rider` — Presence toggle, GPS simulation/pings, offer accept/reject countdown, pickup & delivery
- `/admin` — Ops dashboard: live `I1–I6` invariants, delay breakdown, surge zones, manual reassignment

---

## 11. Observability & Verified Benchmarks

- **Metrics (`/metrics`):** 16 Prometheus metrics (`tomato_http_*`, `tomato_sse_*`, `tomato_rider_*`, `tomato_dispatch_*`, `tomato_invariant_violations`, `tomato_payment_webhooks_total`, `tomato_support_llm_*`).
- **Structured Logging:** `log/slog` JSON logs correlated via `request_id`, `order_id`, `rider_id`, `offer_id`, and `event_id` (no secrets, JWTs, or signatures logged).

| Suite / Profile | Result |
|---|---|
| Unit tests (`go test ./...`) | 6 / 6 packages passed |
| Race suite (`-tags=integration -race -count=5`) | Passed (`0` invariant violations) |
| Black-box rubric (`cmd/evalcheck --bonus`) | 21 / 21 passed |
| `eval300` simulation (300 orders / 2 min = **2.5 orders/s**, 100 riders) | `0` double assignments, `0` capacity violations, `I1–I6` `ok: true` |
| `READY → assigned` latency (`eval300`) | **p50:** `1.53 s` · **p95:** `31.8 s` *(30 s expiry + re-dispatch)* |
| SSE publish-to-send lag (`eval300`) | **p95:** `15 ms` |

---

## 12. Key Design Decisions & Future Scaling Path

- **[ADR 0001](docs/adr/0001-river-instead-of-rabbitmq.md):** Use River (PostgreSQL) instead of RabbitMQ + Outbox to eliminate dual-write windows and extra infra at 50k orders/day (~0.6 orders/s).
- **[ADR 0002](docs/adr/0002-anthropic-http-tool-loop.md):** Direct `net/http` client for LLM tool loops for exact wire-level control and minimal dependencies.

### Trade-offs

| Choice | Alternative | Why Chosen | Trade-off |
|---|---|---|---|
| Modular monolith (`api` / `worker` modes) | Microservices | Simple deployment, shared domain invariants, single binary | Coarse scaling unit until traffic requires splitting |
| River on PostgreSQL | RabbitMQ / Kafka + Outbox | Atomic `InsertTx` with state writes, no dual-write window, fewer infra pieces | Queue churn shares OLTP DB resources at extreme scale |
| Redis Lua for GPS pings | Write pings to PostgreSQL | Zero WAL/autovacuum bloat on high-frequency hot path, atomic stale-ping drop | Ephemeral position history (120-point trail) unless archived |
| DB-clock `expires_at > now()` | Worker timer trust | Immune to clock skew and delayed/stalled expiry jobs | Requires handling late-accept expiry inline inside `AcceptOffer` |
| Shared Redis pub/sub SSE hub | WebSocket gateway / Kafka | Simple HTTP-native reconnects, 1 connection per replica, low p95 lag (15 ms) | One-way server push (writes go over REST) |
| Deterministic claim verification + template fallback | Unchecked LLM text | Guarantees grounded ETAs/statuses and safe prompt-injection defense | Slightly more rigid fallback phrasing when LLM rejects/times out |

**Scaling to 100× traffic (~5M orders/day):**
1. Swap `internal/platform/jobs.Enqueuer` from River to Kafka/RabbitMQ to decouple queue churn from OLTP.
2. Move Redis GEO and pub/sub to Redis Cluster or NATS for multi-region SSE fan-out.
3. Time-partition `order_events`, `webhook_events`, and `dispatch_offers`, and route ops/analytics queries to read replicas.
4. Plug OSRM/Valhalla road routing into `tracking.RoutingProvider` to replace the `1.3×` Haversine road factor.
