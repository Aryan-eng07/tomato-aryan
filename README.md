# Tomato Live

Order dispatch, concurrency-safe rider assignment, HMAC-verified payment webhooks, live SSE tracking, and grounded AI support backend in **Go 1.26**, **PostgreSQL 16** (with **River** transactional job queue), and **Redis 7** (GEO index, presence ZSET, pub/sub, GCRA rate limiting).

- **Live Deployment:** https://tomato-live-rz4a.onrender.com ([OpenAPI `/docs`](https://tomato-live-rz4a.onrender.com/docs) · [Live Demo `/demo/`](https://tomato-live-rz4a.onrender.com/demo/) · [`/readyz`](https://tomato-live-rz4a.onrender.com/readyz))
- **CI (all 3 jobs passing):** [`lint-and-unit` · `integration-and-race` · `docker`](https://github.com/Aryan-eng07/tomato-aryan/actions)

---

## Key Highlights

- **Single Go binary (`tomato`)** with modular-monolith boundaries running as `api`, `worker`, or `all` (still strictly queue-driven).
- **Database-enforced correctness:** Partial unique indexes allow at most one `PENDING` offer per order, one `PENDING` offer per rider, and one `ACCEPTED` offer per order; `CHECK` constraints enforce rider capacity and payment-before-acceptance; global lock order `orders → dispatch_offers → riders`.
- **Database-clock 30 s deadlines:** `AcceptOffer` atomically checks `expires_at > now()` in PostgreSQL; expiry jobs only clean up and re-dispatch.
- **Zero-Postgres location ingest:** Every rider ping is a single atomic Redis Lua script (`GEOADD`, `rider:seen` ZSET, location hash, 120-entry trail) with EWMA speed smoothing and GPS glitch rejection.
- **Live SSE tracking:** Subscribe-before-snapshot hub using one shared Redis pub/sub connection per replica, 15 s keepalives, bounded back-pressure preserving `status`/`end` events, and phase-aware smoothed ETA.
- **Grounded AI support:** Read-only caller-scoped tools, deterministic claim verification against authoritative server data, prompt-injection resistance, Groq (`openai/gpt-oss-120b`) / Anthropic Messages API tool loop, and fixed template fallback when no API key is set.
- **Role-based web UI (`web/`):** React 19 + TypeScript + Tailwind v4 + Leaflet client with dedicated Customer, Restaurant, Rider, and Admin Ops views and live SSE map tracking.
- **Bonus features (flag-gated):** GCRA Redis rate limiting (`429`), 2-order route batching with capped detour bonus, and geohash-5 surge-aware dispatch priority.

---

## Verified Benchmark & Test Results

All checks executed locally against Docker Compose (`postgres:16-alpine`, `redis:7-alpine`, `api`, `worker`):

| Suite | Result |
|---|---|
| Unit tests (`go test ./...`) | **6 / 6 packages passed** (`delays`, `dispatch`, `orders`, `payments`, `support`, `tracking`) |
| G1 concurrency race suite (`-tags=integration -count=5 ./test/race/...`) | **PASSED** (`2.75 s`, 0 invariant violations) |
| Black-box rubric check (`cmd/evalcheck --bonus`) | **21 / 21 passed, 0 failed** (Docs, Eval, Auth, parallel Idempotency, StateMachine, Webhook HMAC/replay/amount, Dispatch, SSE `snapshot`/`status`/`location`/`eta`, AI grounding + injection defense, `429` rate limit) |

### Load Simulation Results (`cmd/simulator`)

| Metric | **G2** (200 orders, 100 riders) | **`eval300`** (300 orders / 2 min, 100 riders) |
|---|---|---|
| Orders created | `200` | `300` |
| Duplicate creates replayed | `10 / 10` | `15 / 15` |
| Webhooks sent / duplicates ignored | `200 / 10` | `300 / 15` |
| Offers expired (late-accept tested) | `25` | `33` |
| Offers rejected & re-dispatched | `11` | `15` |
| **Double assignments** | **`0`** | **`0`** |
| **Capacity violations** | **`0`** | **`0`** |
| Still unassigned | `1` *(recovered by `eval300`)* | **`0`** |
| Delivered | `199` | **`301`** *(300 + 1 recovered from G2)* |
| `READY → assigned` **p50** | `1.54 s` | `1.53 s` |
| `READY → assigned` **p95** | `32.0 s` *(30 s expiry + re-dispatch)* | `31.8 s` *(30 s expiry + re-dispatch)* |
| **SSE lag p95** | **`14 ms`** | **`15 ms`** |
| **Live `/api/ops/invariants` (`I1–I6`)** | **`ok: true`** (all `[]`) | **`ok: true`** (all `[]`) |

> **50,000 orders/day scale:** 50,000 / 86,400 s = **0.58 orders/sec** average. `eval300` sustained **2.5 orders/sec** (>4× daily average) with `0` double assignments, `0` capacity violations, and `15 ms` p95 SSE lag on a single local container.

---

## Quick Start

### Docker Compose (Recommended)

**Windows (PowerShell):**
```powershell
Copy-Item .env.example .env
docker compose up -d --build
```

**macOS / Linux:**
```bash
cp .env.example .env
docker compose up -d --build
```

Verify health:
```bash
curl http://localhost:8080/healthz
curl http://localhost:8080/readyz
```

Stop services (keeps DB volume):
```bash
docker compose down
```

### Frontend Web Client (`web/`)

Run the React + Vite dev server against the local backend:
```bash
cd web
npm install
npm run dev
```

Role routes: `/auth`, `/customer`, `/restaurant`, `/rider`, `/admin`.

### Key URLs

| Service | URL |
|---|---|
| OpenAPI 3.1 Docs UI | http://localhost:8080/docs |
| OpenAPI JSON Spec | http://localhost:8080/openapi.json |
| Live Tracking & Ops Demo UI | http://localhost:8080/demo/ |
| Liveness / Readiness | `/healthz` · `/readyz` |
| Prometheus Metrics | http://localhost:8080/metrics |

---

## Process Modes

One binary (`cmd/tomato`):
- `tomato migrate` — applies embedded goose SQL migrations, River migrations, and seeds the admin user.
- `tomato seed` — runs migrations plus seeds a demo restaurant, menu items, customer, and rider (`demo-password`).
- `tomato api` — stateless REST + SSE HTTP server.
- `tomato worker` — River workers + leader-elected periodic jobs (presence sweep, offer sweep, reconciler, surge, delay classifier, cleanup).
- `tomato all` — both API and worker in one process (still queue-driven).
- `tomato sign-webhook --order <id> --amount <n>` — prints an HMAC-signed `curl` command for webhook testing.

---

## Order State Machine

```
PLACED ──(payment ok)──▶ ACCEPTED ──▶ READY ──▶ PICKED_UP ──▶ DELIVERED
   │                        │            │           │
   └──────────────┬─────────┴────────────┴───────────┘
                  ▼
              CANCELLED
```

- Assignment is tracked separately via `dispatch_status` (`NOT_STARTED → SEARCHING → OFFERED → ASSIGNED`) and `rider_id`.
- `AUTO_ACCEPT_ON_PAYMENT=true` accepts orders automatically inside the verified `payment.succeeded` webhook transaction. Calling `ACCEPTED` again as the owning restaurant is an idempotent `200` no-op; calling `ACCEPTED` before payment returns `409 PAYMENT_REQUIRED`.

---

## Dispatch Correctness & Invariants

1. **Unique indexes:** `offers_one_pending_per_order`, `offers_one_pending_per_rider`, `offers_one_accepted_per_order`, `payments_one_success_per_order`.
2. **Global lock order:** `orders → dispatch_offers → riders`, with automatic retry on SQLSTATE `40001` / `40P01`.
3. **DB-clock deadline:** `AcceptOffer` executes `WHERE id = $1 AND status = 'PENDING' AND expires_at > now()`. Late accepts immediately expire the offer, trigger re-dispatch, and return `409 OFFER_EXPIRED`.
4. **Capacity backstop:** `CHECK (active_load >= 0 AND active_load <= capacity)`.
5. **Live verification:** `GET /api/ops/invariants` (admin JWT) executes invariants `I1–I6` directly against PostgreSQL and returns `ok: true` when all violation arrays are empty.

---

## Signed Payment Webhook

```bash
tomato sign-webhook --order <ORDER_ID> --amount 240.00 --secret whsec_aiopen_r2_test
```

Verification runs strictly against the raw request body (≤ 64 KB) using `HMAC-SHA256(key=literal secret, msg=t + "." + raw_body)` with constant-time compare (`hmac.Equal`), key-rotation support (multiple `v1` values), and a ±300 s timestamp tolerance window.

---

## Live Tracking (SSE)

```bash
curl -N "http://localhost:8080/api/orders/<ORDER_ID>/track" -H "Authorization: Bearer <TOKEN>"
```

Browser `EventSource` clients can also authenticate with `?token=<JWT>`. Events emitted: `snapshot` (first on every connect/reconnect), `status`, `location`, `eta`, and `end`, with `: keepalive` comments every 15 s.

---

## Postman Collection

Import both files from [`postman-import/`](postman-import/) (`Ctrl + O` in Postman):
- `postman-import/tomato-live.postman_collection.json`
- `postman-import/tomato-live.postman_environment.json`

Select the **`Tomato Live — Local`** environment (default `admin_password` matches `.env.example`: `change-me-admin-password`), then run folders `01 → 07` in Collection Runner with a `500 ms` delay between requests. All tokens, IDs, and HMAC webhook signatures are chained automatically.

---

## Testing & Simulation

```bash
# Unit tests
go test -race ./...

# G1 concurrency race suite (requires Postgres + Redis)
DATABASE_URL=postgres://tomato:tomato@localhost:5432/tomato?sslmode=disable \
REDIS_URL=redis://localhost:6379/0 \
go test -race -tags=integration -count=5 ./test/race/...

# Black-box rubric verifier (+ bonus rate-limit probe)
go run ./cmd/evalcheck --base-url http://localhost:8080 --bonus

# Load simulator (quick | g2 | eval300)
go run ./cmd/simulator --base-url http://localhost:8080 --profile eval300 --admin-token <ADMIN_JWT>
```

---

## Configuration

Copy `.env.example` to `.env`. Never commit `.env` (already ignored in `.gitignore`).

| Variable | Default | Purpose |
|---|---|---|
| `PROCESS_MODE` | `all` | `api` \| `worker` \| `all` |
| `DATABASE_URL` / `REDIS_URL` | local Compose | Direct Postgres URL (for River `LISTEN/NOTIFY`) + Redis URL |
| `PAYMENT_WEBHOOK_SECRET` | `whsec_aiopen_r2_test` | Literal HMAC-SHA256 signing key |
| `AUTO_ACCEPT_ON_PAYMENT` | `true` | Auto-transition `PLACED → ACCEPTED` inside payment webhook |
| `EVAL_ENDPOINTS_ENABLED` | `false` (`true` in Compose) | Gates `POST /api/eval/actors` (`404` when off) |
| `BATCHING_ENABLED` / `SURGE_ENABLED` / `RATE_LIMIT_ENABLED` | `true` | Bonus feature flags |
| `GROQ_API_KEY` / `GROQ_MODEL` | empty / `openai/gpt-oss-120b` | Primary LLM provider for AI support (`GROQ_REASONING_EFFORT=low`) |
| `ANTHROPIC_API_KEY` / `LLM_MODEL` | empty / `claude-opus-5-5` | Optional Anthropic fallback when `GROQ_API_KEY` is unset; leave both empty for template mode |
| `ADMIN_EMAIL` / `ADMIN_PASSWORD` | see `.env.example` | Seeded admin credentials |

---

## Observability & Prometheus Metrics

Scraped at `GET /metrics` (all registered in [`internal/platform/metrics/metrics.go`](internal/platform/metrics/metrics.go)):

| Metric | Type | Labels | Description |
|---|---|---|---|
| `tomato_http_requests_total` | Counter | `method`, `route`, `status` | Total HTTP requests |
| `tomato_http_request_duration_seconds` | Histogram | `method`, `route` | HTTP request latency distribution |
| `tomato_sse_active_connections` | Gauge | — | Open SSE tracking streams on this replica |
| `tomato_sse_publish_to_send_seconds` | Histogram | — | Latency from publish timestamp to SSE flush |
| `tomato_rider_pings_total` | Counter | `result` | Rider pings (`accepted`, `stale`, `error`) |
| `tomato_rider_ping_ingest_seconds` | Histogram | — | Redis Lua location ingest hot-path latency |
| `tomato_dispatch_ready_to_offer_seconds` | Histogram | — | Elapsed time from `READY` to first offer |
| `tomato_dispatch_ready_to_assigned_seconds` | Histogram | — | Elapsed time from `READY` to rider assignment |
| `tomato_dispatch_offers_total` | Counter | `outcome` | Offers by outcome (`CREATED`, `ACCEPTED`, `EXPIRED`, `REJECTED`, `RIDER_OFFLINE`) |
| `tomato_dispatch_no_candidates_total` | Counter | — | Dispatch rounds finding zero eligible riders |
| `tomato_dispatch_rider_pending_conflicts_total` | Counter | — | Unique-index conflicts prevented on simultaneous offers |
| `tomato_invariant_violations` | Gauge | `invariant` | Live invariant violation count (`I1–I6`, must be `0`) |
| `tomato_payment_webhooks_total` | Counter | `outcome` | Webhooks processed by outcome (`APPLIED`, `DUPLICATE`, `AMOUNT_MISMATCH`, etc.) |
| `tomato_support_llm_requests_total` | Counter | `mode` | Support responses by mode (`llm`, `deterministic`, `fallback`) |
| `tomato_support_llm_duration_seconds` | Histogram | — | Latency of the AI support LLM tool loop |
| `tomato_support_llm_guard_failures_total` | Counter | — | LLM answers rejected by deterministic claim verification |

Admin ops endpoints (require `ADMIN` JWT): `GET /api/ops/invariants`, `GET /api/ops/delays?window=1h`, `GET /api/ops/riders`, `GET /api/ops/surge`, `GET /api/ops/orders?late=true`, `POST /api/ops/orders/:id/reassign`.

Structured JSON logs (`log/slog`) correlate every request and job using `request_id`, `order_id`, `rider_id`, `offer_id`, and `event_id` without logging JWTs, secrets, or signatures.

---

## Design Decisions & Docs

- [Architecture Guide](ARCHITECTURE.md)
- [Architecture Overview (short)](docs/architecture.md)
- [ADR 0001: River instead of RabbitMQ + Outbox](docs/adr/0001-river-instead-of-rabbitmq.md)
- [ADR 0002: Direct HTTP Client for Anthropic Messages Tool Loop](docs/adr/0002-anthropic-http-tool-loop.md)
- [Implementation Plan v2](IMPLEMENTATION_PLAN.md)

---

## Test Logins (Seeded via `tomato seed`)

| Role | Email | Password | Notes |
|---|---|---|---|
| `ADMIN` | `admin@tomato.local` | `change-me-admin-password` *(or `ADMIN_PASSWORD` in `.env`)* | Created on `tomato migrate` |
| `RESTAURANT` | `kitchen@tomato.local` | `demo-password` | Indiranagar Tiffin House (Masala Dosa, Paneer Wrap, Filter Coffee) |
| `CUSTOMER` | `customer@tomato.local` | `demo-password` | Demo Customer (default Bengaluru dropoff) |
| `RIDER` | `rider@tomato.local` | `demo-password` | Demo Rider (capacity `2`) |

---

## Feature Status

| Area | Feature | Status |
|---|---|---|
| Core | JWT Auth & RBAC (`CUSTOMER`, `RESTAURANT`, `RIDER`, `ADMIN`) | Done |
| Core | Idempotent order creation (`Idempotency-Key`, integer-paise math + delivery fee + 18% GST) | Done |
| Core | Order state machine with DB `CHECK` constraints & error precedence | Done |
| Core | HMAC-SHA256 payment webhook (raw bytes, key rotation, ±300 s tolerance, replay protection) | Done |
| Core | Concurrency-safe dispatch (lock ordering, partial unique indexes, DB-clock 30 s offer expiry) | Done |
| Core | Zero-Postgres Redis Lua GPS ingest + EWMA speed smoothing + presence sweep | Done |
| Core | Live SSE tracking (shared pub/sub hub, subscribe-before-snapshot, back-pressure, smoothed ETA) | Done |
| Core | Deterministic stage-overrun delay classifier (`order_delays`) | Done |
| Core | Grounded AI support (`POST /api/support/ask`) with read-only tools, claim verification & template fallback | Done |
| Core | Observability (`/metrics` Prometheus, `log/slog`, live `I1–I6` invariants at `/api/ops/invariants`) | Done |
| UI | Role-based React 19 + Leaflet web client (`web/`: `/auth`, `/customer`, `/restaurant`, `/rider`, `/admin`) | Done |
| Bonus | 2-order route batching with capped detour bonus (`BATCHING_ENABLED`) | Done |
| Bonus | Geohash-5 surge priority (`SURGE_ENABLED`, optional `SURGE_PRICING_ENABLED`) | Done |
| Bonus | GCRA Redis rate limiting (`429`, `RATE_LIMIT_ENABLED`) | Done |

---

## AI Usage Log

- **Coding assistance:** Used AI coding assistants to accelerate boilerplate scaffolding, OpenAPI/Huma route wiring, React UI components, test authoring, and documentation drafting (`README.md`, `ARCHITECTURE.md`).
- **Design & verification:** All architecture invariants (lock ordering, partial unique indexes, DB-clock deadlines, Lua GPS ingest, claim verification) were explicitly designed, reviewed against `cmd/evalcheck --bonus`, `test/race`, and `cmd/simulator`, and verified directly in code.
- **Runtime AI (`internal/support`):** Calls Groq (`openai/gpt-oss-120b`) or Anthropic Messages API with strict read-only tools (`get_order_status`, `get_order_timeline`, `get_rider_location_and_eta`, `get_delay_analysis`, `list_my_recent_orders`, `submit_answer`), deterministic sampling (`temperature=0`), and claim verification with fixed template fallback when unconfigured or rejected.
