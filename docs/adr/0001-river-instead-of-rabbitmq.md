# ADR 0001: Use River (PostgreSQL) instead of RabbitMQ + Outbox

## Context
Tomato Live needs atomic job creation alongside state transitions (e.g., `ACCEPTED → READY` enqueueing `dispatch_order`, and offer creation enqueueing `expire_offer` scheduled 30 s later).

## Decision
Use **River** (`riverqueue/river` + `riverpgxv5`) on PostgreSQL behind the `internal/platform/jobs.Enqueuer` interface.

## Consequences
- **No dual-write window or outbox relay:** `InsertTx` commits atomically with the order or offer write.
- **Native scheduled & periodic jobs:** 30 s offer expiry timers, 5 s presence/offer sweepers, 10 s reconciler/surge, and 30 s delay classifier run inside River with leader election.
- **One fewer infrastructure service:** At 50k orders/day (~1 job/s), PostgreSQL has orders of magnitude of headroom.
- **Swappable boundary:** `jobs.Enqueuer` keeps RabbitMQ or Kafka possible if throughput later requires it.
