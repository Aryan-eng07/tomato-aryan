# Tomato Live Architecture

Tomato Live is a Go modular monolith built as a single binary (`tomato`) that runs in three modes:

- `tomato api` — stateless HTTP + SSE gateway (`chi` + `Huma v2`).
- `tomato worker` — River background workers and leader-elected periodic jobs.
- `tomato all` — both in a single process for local development or single-service hosts (still strictly queue-driven).

## Correctness Invariants
1. **Lock ordering:** Every write transaction acquires row locks in order `orders → dispatch_offers → riders`.
2. **PostgreSQL constraints:** Partial unique indexes enforce at most one `PENDING` offer per order, one `PENDING` offer per rider, and one `ACCEPTED` offer per order. `CHECK (active_load >= 0 AND active_load <= capacity)` enforces rider capacity. `CHECK (status IN ('PLACED','CANCELLED') OR payment_status = 'PAID')` prevents unpaid acceptance.
3. **Database clock decides deadlines:** `AcceptOffer` executes `WHERE status = 'PENDING' AND expires_at > now()`. The expiry job only cleans up and re-dispatches.
4. **Zero-Postgres location ingest:** Every rider ping is one Redis Lua script (`GEOADD`, `rider:seen` ZSET, `rider:{id}:loc` hash, capped 120-point trail).
5. **Post-commit side effects:** Redis publishes and cache syncs execute exclusively via `tx.AfterCommit`.
6. **Grounded AI support:** Read-only caller-scoped tools + deterministic claim verification + fixed template fallback.
