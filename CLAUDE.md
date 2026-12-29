# Contributor Guide

## Project

Go reverse proxy that exposes Anthropic, Gemini, and OpenAI-compatible APIs behind one local endpoint. Vekil can run in zero-config mode against GitHub Copilot, or use explicit provider routing to send selected models to configured upstreams such as Azure OpenAI and OpenAI Codex. The public API surface stays the same while provider ownership of models is configured behind the proxy.

## Build & Test

```bash
make build   # build binary
make test    # full suite, with ./proxy split across processes
make test RUN='Conversation|WebSocket'       # matching tests only, still split
make test-race RUN='Conversation|WebSocket'  # same, with the race detector
make vet     # go vet ./...
make lint    # vet + prose-comment ban (see docs/development.md)
```

Run bare `go` commands with `GOFLAGS=-trimpath`, as `make` does, so worktrees share one build cache.

`go test ./proxy` runs its tests one after another, so use `make test` or `make test-race` with `RUN` for anything wider than a few tests.

Other targets are in the `Makefile`. Scoped suites, race matrices, and benchmark baselines are in [`docs/development.md`](docs/development.md) — load it before running anything narrower than `make test`, because the suite-name regexes are not guessable.

Do not add prose comments to first-party source. Use clear code, tests, or an [ADR](docs/adr/README.md). Lint permits required directives and exact release labels on SHA-pinned GitHub Actions. Use the `delete-comment` skill to audit branches that still contain prose comments.

## Working Agreement

- **Look for existing work first.** Before you recommend an improvement, report a bug, or explain a red check, search the tracker: `gh issue list --search '<term>'` and `gh pr list --search '<term>'`. Cite the numbers you find. A check that also fails on `main` often has an issue already.
- **Say what the final commit has not been through.** When you call a change or PR done or ready, name every check that did not run or that last passed on an older commit: live provider smokes, the macOS app smoke, an independent review. Name unresolved review threads too. Put this in the summary, not only in the details.
- **Keep answers short.** Answer a one-line question in under 200 words, conclusion first. Offer the details instead of listing them.
- **Finish a plan review with the revised plan.** Give one list that covers every original item, marked keep, change, or drop.
- **Quote globs in shell commands**, as in `grep -rn --include='*.go'`. To check whether a file exists, use `git ls-files '.golangci*'`, not `ls .golangci*`. In zsh an unquoted glob with no match aborts the whole command, and `2>/dev/null` does not help.

## Documentation

[`docs/README.md`](docs/README.md) is the authoritative doc map: per-doc scope, update triggers, and the documentation conventions themselves. Read it before changing documented behavior, adding docs, or restructuring docs, and keep its index current whenever docs are added or removed.

## Architecture

`proxy/` is a flat package of ~75 non-test files containing several near-homonyms (`state_binding.go` vs `route_state_binding.go`, `chat_over_responses_*.go` vs `responses_chat_*.go`). The table calls out the responsibility clusters most likely to be confused; it is intentionally selective, not a complete ownership map.

| Area | Purpose |
|------|---------|
| root `main` package, `server/`, `auth/`, `logger/`, `models/`, `cmd/menubar/` | CLI/server lifecycle, GitHub auth, structured logging, data-only API structs, tray app |
| `launch/` | Ephemeral proxy supervision, agent adapters, child environment sanitization, and session summaries |
| `proxy/chat_handlers.go`, `proxy/translator.go`, `proxy/streaming.go`, `proxy/openai_stream_reader.go` | Anthropic/OpenAI chat translation, native-Chat forced-stream aggregation, SSE translation and passthrough |
| `proxy/chat_execution.go`, `proxy/chat_route*.go`, `proxy/chat_over_responses_*.go`, `proxy/responses_chat_*.go`, `proxy/chat_stream_events.go` | Deep Chat execution seam, native-Chat/Responses selection, strict Chat-to-Responses conversion, typed canonical stream events, and bounded tool replay |
| `proxy/responses_over_chat*.go` (not `responses_chat_*.go`) | Opt-in Responses-over-Chat: public `/v1/responses` for Chat-only models, execution-mode resolver, incremental Chat-to-Responses stream adapter |
| `proxy/gemini*.go` | Gemini-native handlers plus Gemini↔OpenAI request/response and streaming translation |
| `proxy/providers.go`, `proxy/model_routes.go`, `proxy/model_routes_config.go`, `proxy/route_executor.go`, `proxy/provider_endpoint_policy.go`, `proxy/upstream_http.go`, `proxy/openai_codex_auth.go`, `proxy/azure_identity_auth.go` | Provider config, logical route ownership, ordered target execution, endpoint allowlists, model rewrite, provider auth, upstream request construction |
| `proxy/responses_handler.go`, `proxy/responses_websocket.go`, `proxy/responses_failure_translate.go`, `proxy/response_model_normalization.go`, `proxy/route_state_binding.go`, `proxy/state_binding.go`, `proxy/compaction.go` | OpenAI Responses passthrough, compact/memory shims, proxy-owned websocket bridge, exact target state binding, compaction/replay behavior, Responses failure translation |
| `proxy/tool_optimizer*.go`, `proxy/optimizer_*.go`, `proxy/tool_output_context.go`, `proxy/tool_shapes.go`, `proxy/filter_hint.go` | Optional fail-open tool command/output optimizers and tool-shape/context helpers |
| `proxy/retry.go`, `proxy/upstream_error_detail.go`, shared helpers in `proxy/handler.go` | Retry/backoff, upstream error summaries, request body limits, headers, health/ready/models handlers, caches |

When adding `proxy/*.go`, follow the nearest existing responsibility and naming pattern. Extend this table only when another high-confusion cluster would materially improve navigation.

## Key Design Decisions

- **No frameworks**: Pure `net/http` with Go 1.22+ `ServeMux` method routing. Do not add web frameworks.
- **Vekil is a multi-provider proxy**: zero-config startup currently targets GitHub Copilot, but explicit JSON/YAML provider configs can extend or replace that default behind the same public API surface.
- **Public model IDs are global across providers**: Model ownership is explicit and startup must fail on collisions rather than silently shadowing one provider with another.
- **Deep Chat execution seam**: OpenAI Chat plus translated Anthropic, Gemini, count-token, and dashboard-insight traffic submits canonical Chat requests to one executor. Prefer native `/chat/completions`; otherwise use native `/responses` when allowed. Keep Responses concepts out of the public protocol handlers.
- **Policy YAML is authoritative by default**: `policy_profiles[].mode` controls each profile unless an explicit process-wide `--policy-routing` / `POLICY_ROUTING_MODE` ceiling lowers it. Keep `off` as the emergency rollback, not as a second required opt-in.
- **Copilot can own pinned internal policy targets**: Schema-v2 policy destinations and classifiers may target `type: copilot` directly with a pinned `upstream_model`. Responses-only Copilot models execute through the same process-owned Chat-over-Responses and replay seams; do not reintroduce a loopback proxy requirement.
- **Forced streaming for reliable parallel tool calls**: Non-streaming requests with tools may be force-streamed upstream then aggregated back before returning to the client. This applies to both native Chat and Responses-backed Chat execution.
- **Gemini is a translation layer**: Gemini endpoints are implemented like Anthropic, not as zero-copy passthrough. Keep Gemini-specific protocol logic in `proxy/gemini*.go`.
- **Responses compatibility is proxy-owned**: `/v1/responses/compact` and `/v1/memories/trace_summarize` are compatibility shims implemented on top of the upstream `/responses` API. Preserve this behavior for Codex-style clients.
- **Durable ownership defaults to one local writer**: Schema-v2 explicit routes use a private Linux or macOS APFS bbolt store configured through the providers file; `state_bindings.mode: memory` opts out. Capture the actual authenticated owner before dispatch and commit proof before exposure. Durable records never expire/evict automatically; capacity limits logical records, including tombstones, without preallocation. Explicit offline pruning breaks affected continuity. Preserve legacy/zero-config defaults and keep Chat replay/websocket connection history process-local. See `docs/state-recovery.md`.
- **OpenAI passthrough is near-zero-copy, not literal zero-copy**: chat completions may inject `parallel_tool_calls`, force streaming, and omit the oldest images beyond a Google catalog model's limit; `/v1/responses` may rewrite proxy-owned compaction items before forwarding, normalize rotating Copilot stream item IDs, and rewrite ChatGPT-style `cite` markers in streamed output text as Markdown links.
- **Provider endpoint support is native and explicit**: `models[].endpoints` and rendered `supported_endpoints` describe verified upstream routes only. Do not add `/chat/completions` merely because Vekil can serve Chat compatibility through `/responses`; the Azure `gpt-5.4-pro` example remains `/responses`-only metadata.
- **Responses-over-Chat is opt-in and native-Chat-only**: `--responses-over-chat-models` lists public IDs that may serve `/v1/responses` through native `/chat/completions` when they have no native `/responses`. Native Responses models stay native, `supported_endpoints` is never expanded, policy IDs are rejected at startup, and the adapter must never reach a Responses backend. Streaming is incremental; do not aggregate and replay.
- **Responses-backed Chat is strict**: Unsupported/unknown fields fail explicitly, non-empty `stop` is rejected (no local stop emulation), and only function tools are supported. Hosted tools are not translated through this path. Preserve Chat's non-storage default with `store: false` when omitted, and request encrypted reasoning internally for stateless tool replay. The main request-contract tests are in `proxy/chat_over_responses_request_test.go`; function-tool `strict` semantics are covered separately in `proxy/chat_over_responses_request_tool_strict_test.go`. Read both before relaxing this path.
- **Responses-backed tool replay is process-local**: Mint `call_vekil_v1_<15-character-nonce>_<upstream-call-id>_<4-character-checksum>` IDs when they fit Anthropic's 64-character limit, `call_vekil_v2_<15-character-nonce>_<22-character-base64url>_<4-character-checksum>` for longer `call_<32 lowercase hex>` upstream IDs; otherwise mint opaque `call_vekil_<22-character-base64url>` IDs. Require clients to return either ID unchanged. Preserve the full ordered assistant tool-call projection; accept complete results in any order and use per-call replay for non-empty partial result sets. Replay expires after one hour, is byte/item/group bounded while stream deltas are consumed, and is lost on restart.
- **Responses-backed streams use typed internal events**: Do not synthesize Chat SSE only to parse it again. Convert Responses events once and feed canonical events directly to OpenAI, Anthropic, and Gemini adapters.
- **Azure support is OpenAI-compatible provider routing, not a separate public surface**: Azure deployment names stay internal to provider config, Azure auth is provider-configured as either API-key or SDK-backed Entra auth, and Azure `/models` probing is only a best-effort metadata overlay for configured models.
- **OpenAI Codex support is file-auth-backed provider routing**: Codex models use the CLI ChatGPT auth file, dynamic `/models` discovery, and `/responses`-only routing.
- **Proxy websocket bridging is not upstream realtime**: `GET /v1/responses` keeps Copilot sessions on a persistent Responses websocket for models advertising `ws:/responses` (native upstream, on by default) and uses upstream HTTP `/responses` otherwise. Native turns skip the bridge's automatic HTTP compaction; the proxy still holds the history for recovery. Do not describe either transport as native Azure websocket or `/realtime` support.
- **Tool optimizers are opt-in and fail-open**: keep them disabled by default. External optimizer errors, timeouts, invalid JSON, or invalid replacements must fall back to the original payload and preserve default passthrough behavior.
- **Minimal dependencies**: Keep third-party deps minimal and justify new production dependencies by the feature boundary they support.
- **Distroless container**: Single static binary, `CGO_ENABLED=0`.

## Code Conventions

- Error handling: return errors up, log at boundaries (main, handlers). Use `logger.Err(err)` for structured fields.
- Use `auth.NewTestAuthenticator()` for mock auth in handler tests.
- `models/` package is data-only — put all logic in `proxy/` or `auth/`.
- Model name normalization: strip date suffixes, map hyphens to dots (e.g. `claude-sonnet-4-5` → `claude-sonnet-4.5`).

## CI

[`.github/workflows/ci.yaml`](.github/workflows/ci.yaml) is the deterministic core CI workflow; `golangci-lint` reports findings on changed lines. Live provider smokes remain separate so the core workflow does not depend on provider credentials or availability.

Never switch a live smoke workflow to `pull_request_target`. Credentialed smokes must never execute pull-request-controlled code or data in a privileged context, and credential-free smokes do not need the privileged base-repository context.

Core-job summaries plus per-workflow credential and skip rules are in [`docs/development.md`](docs/development.md).
