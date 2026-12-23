# ADR 0002: Direct HTTP Client for Anthropic Messages Tool Loop

## Context
`internal/support` calls Anthropic's Messages API with strict tool schemas (`strict: true`), `output_config.effort: "low"`, `tool_choice: auto`, a 4-round manual tool loop, a 10 s outer deadline, and server-side refusal fallback (`anthropic-beta: server-side-fallback-2026-07-01`, `fallbacks: "default"`).

## Decision
Implement `support.AnthropicClient` directly over `net/http` + `encoding/json` behind the `support.LLMClient` interface instead of coupling directly to fast-moving beta SDK struct types.

## Consequences
- Exact wire-level control over `output_config.effort`, `strict`, `fallbacks`, and beta headers.
- Fewer transitive dependencies in `go.mod`.
- Complete unit testability through `support.LLMClient` and deterministic template fallback when no API key is configured.
