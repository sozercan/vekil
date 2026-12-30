# Traffic Dashboard

Vekil serves a live, browser-based traffic dashboard from the proxy itself. Because it is part of the HTTP server, it is available **wherever the proxy runs** — the macOS/Linux tray app, a headless `vekil` server, or a container — not just the desktop app.

Open it at:

```
http://<host>:<port>/dashboard
```

For a default local run that is <http://localhost:1337/dashboard>. In the tray app, **Open Dashboard** launches the same URL in your browser once Vekil is running.

## What it shows

While visible, the dashboard polls `GET /stats.json` every second, skipping ticks while a request is pending. It cancels a poll after 10 seconds or when the tab is hidden. Polling resumes immediately when the tab becomes visible.

The dashboard shows:

- **Cards** — in-flight requests, requests/sec, tokens/sec, error rate, latency p50/p95, upstream retries, and cumulative tokens.
- **Provider state** shows storage mode, entry count, configured capacity, and database size, with capacity and storage-failure warnings.
- **Time series** — requests/sec (with an errors/sec overlay) and tokens/sec (prompt vs. completion) over a rolling window, drawn with [uPlot](https://github.com/leeoniya/uPlot).
- **Total usage** — cumulative requests, total/prompt/completion tokens, cached-prompt %, reasoning tokens, average tokens per request, and errors.
- **Upstream activity** shows physical sends, in-flight sends, errors, reported tokens and the number of sends that reported usage. These totals include retries and background work and overlap client usage. The panel also shows target switches, requests with failover, failovers with a recorded request status below 400 and route exhaustions. If a handler records a stream failure after sending HTTP 200, the failure status takes precedence in this count. Check the final attempt in **Recent requests** for the stream outcome.
- **Copilot quota** appears when Copilot supplies a quota snapshot. It shows the latest balance for each provider and category, with reset times in your browser's time zone.
- **Breakdowns** — top models, providers, and agents, each with request count, token volume, error count, and average latency. A controls bar lets you **sort by** requests / tokens / errors / latency and **filter** by name (e.g. `gpt-5.4-pro` to inspect one model). Sorting by errors or latency hides rows with none. The JSON snapshot additionally includes `by_route` client-request rows and `by_target` physical-attempt rows for external tooling.
- **Policy routing JSON telemetry** — `GET /stats.json` exposes per-profile eligibility, observe sampling/admission, capacity drops, classifier outcomes/latency/token usage, selected/fallback tier distribution, and classifier-route health for schema-v2 policy profiles. The browser dashboard does not yet render a dedicated policy-routing panel.
- **Errors** — a status-class distribution (2xx/3xx/4xx/5xx) plus exact error status codes and error-by-provider/model attribution.
- **Recent requests** shows status, model, final target or provider, agent, latency, tokens and upstream request ID, newest first. Failed requests and requests with multiple sends show the available attempts and retry decisions in order. The *errors only* filter includes a failed final attempt even when the upstream already returned HTTP 200. Successful failovers and canceled streams with HTTP 200 stay out of the error list. Filter by model, agent, provider, endpoint, route or final target, toggle *errors only*, or click a request ID to copy it. Each JSON row also carries `operation_id`, `route_id`, `final_target`, `upstream_sends`, and `target_switches` when route data exists.

**Agents** are classified from the request `User-Agent` (for example Claude Code, Codex CLI, Antigravity CLI, Gemini CLI, GitHub Copilot, curl) so you can see which client is driving traffic. Only the friendly label is retained, never the raw `User-Agent`.

**Upstream retries** retain their existing meaning: same-target retries performed by legacy provider routes on transient upstream failures. A version-2 route target switch is counted separately in `target_switches`; it does not redefine or inflate `retries`.

Route/failover metrics are additive in `GET /stats.json`: `upstream_attempts`, `target_switches`, `requests_with_failover`, `successful_failovers`, `route_exhaustions`, `state_binding_hits`, `state_binding_misses`, and `state_binding_evictions`. `by_route` adds client-request aggregates plus failover counters; `by_target` reports physical send counts. The websocket bridge still records each provider-backed `response.create` once in client totals, but its route-level client row/recent-row enrichment is limited: websocket physical sends and switches appear in `upstream_attempts`, `target_switches`, and `by_target`, while `requests_with_failover`, `successful_failovers`, and `by_route` are populated from HTTP request summaries.

### Provider-state storage

The provider-state panel uses the `state_bindings` object in `GET /stats.json`:

| Field | Meaning |
|-------|---------|
| `mode` | Active `durable` or `memory` storage |
| `status` | `ready`, `frozen` after a storage failure, `closed` after shutdown, or `unavailable` when metrics cannot be read |
| `entries` | Current retained logical records, including conflict tombstones |
| `max_entries` | Configured logical record limit |
| `database_bytes` | Actual database file length, including free pages; zero in memory mode |
| `capacity_usage_percent` | `entries / max_entries * 100` |
| `capacity_status` | `ok` below 80%, `warning` at 80%, `critical` at 95%, or `exhausted` at 100%; `unknown` when the count is unavailable |

Unavailable counts and sizes are `null`, so shutdown and failed reads do not
look like an empty database. A frozen store can still report its committed
count and file size when those reads succeed. Polling reads a stored count and
the file size without scanning all records or changing retention. Memory-mode
counts include expired entries until normal store activity removes them.

Durable entries remain until explicit offline pruning. At capacity, new state
is withheld and existing records stay in place. Increase `max_entries` in the
providers config and restart, or stop the proxy and explicitly prune entries
whose continuity can be retired. Pruning breaks continuations that need those
records and does not shrink the database file. The capacity limit does not
preallocate disk space. See [State recovery](state-recovery.md) for storage,
shutdown and pruning procedures.

The panel shows a separate warning for frozen storage. Preserve the database,
resolve the storage failure, and restart. Storage failures never select memory
mode. Database paths, state tokens, provider-owner identifiers, and credentials
are excluded from these metrics.

### Policy-routing telemetry (`GET /stats.json`)

Policy telemetry is currently JSON-only; the browser dashboard does not render a dedicated policy panel. It is additive and bounded. It is grouped by policy profile plus declared request-size and tool-count traffic buckets, and reports:

- eligible, deterministically sampled, and admitted requests;
- exact not-sampled and non-blocking capacity-drop reasons;
- classifier completion, infrastructure failure, timeout, abstention, and invalid-output categories;
- baseline, lightweight, powerful, unavailable-fallback, and uncertain-fallback decisions;
- classifier latency and usage/cost; and
- classifier-route breaker state and health outcomes.

Observe mode always dispatches the baseline tier and therefore cannot establish causal quality improvement by itself. Its rollout analysis is valid only when classifier admission is at least 95% in every declared traffic bucket or the missing population is evaluated separately.

Classifier calls are auxiliary policy operations: they have separate admission/send budgets and cost accounting rather than appearing as synthetic client inference requests. For a policy-served request, aggregate model identity remains the policy profile's public ID. Internal classifier/destination route IDs, target IDs, provider deployment names, raw prompts, raw classifier output, tool arguments, credentials, and classifier rationale are not exposed as policy metric labels or recent-request fields.

Bounded decision provenance includes config, profile, classifier, and binary generation hashes plus enums/counts/latency/failure categories. Secret values do not enter generation hashes. See [Semantic Policy Routing](policy-routing.md#metrics-and-decision-provenance) for the generation definitions and operator gates.

### Task usage

`GET /stats.json` includes an independent `task_usage` ledger for every
upstream inference send across legacy and explicit routes. It includes retries,
token-count requests, compaction, memory summaries, policy classification and
preflight, and dashboard insight generation.

`task_usage.totals` reports sends, completed sends, errors, throttles, summed
duration, reported token usage, and numeric `copilot_usage` totals.
`task_usage.by_kind` breaks those values down into `inference`, `token_count`,
`compaction`, `memory`, `classifier`, and `insight`.
`task_usage.inflight` includes header wait and response consumption.
Local validation and admission rejections do not create upstream sends.
The top-level `auxiliary_inflight` counts registered background workers,
including classifiers waiting to dispatch, through completion. These workers
may overlap active sends; their count is separate from the usage ledger.

`reported_usage_sends` counts sends whose responses supplied inference usage.
Missing usage is not estimated. Native token-count responses describe input
size, so their counts do not become spent tokens. Failed and canceled sends
retain any reported usage, and repeated terminal observations do not double
count it. A successful HTTP reply containing a `response.incomplete`,
`response.cancelled`, or `response.canceled` terminal completes the send without
adding a task error. Reaching an output-token limit does not fail the send.
Transport cancellation before a terminal still counts as an error.
Numeric accounting retains only `total_nano_aiu` and `compute_units`;
provider model details and response content are excluded.
Billing is collected from Chat, Responses, and native Anthropic replies,
including SSE and native Responses WebSocket streams. Repeated cumulative
billing totals count once per send; totals from separate sends are added.

These totals overlap the existing client and route ledgers and must not be
added to them. They provide a complete scope for comparing task configurations
when providers report usage. The launcher includes them in its session summary;
the browser's traffic cards continue to use client-request totals.

### Copilot quota

`GET /stats.json` includes a `copilot_quota` array built from the
`X-Quota-Snapshot-<category>` headers that GitHub Copilot returns on its
responses. Vekil records the latest value per category for each Copilot
provider, whatever the response status. The array is empty until a Copilot
response carries these headers, and it resets when the process restarts.

```json
"copilot_quota": [ { "provider": "copilot", "observed_at": 1797000000, "status_code": 200,
  "snapshots": [ { "category": "premium_interactions", "entitlement": 1000000, "credits_used": 990129,
                   "percent_remaining": 0.9, "total_remaining": 9811.3, "overage": 0,
                   "overage_permitted": true, "resets_at": "2027-01-01T00:00:00Z" } ] } ]
```

Categories are the lowercased header suffix, such as `premium_interactions`,
`chat`, and `completions`. An `entitlement` of `-1` means the category is
unlimited. Fields the header omits or that fail to parse are left out. Only snapshots
from the Copilot account Vekil is currently signed in with are reported:
Vekil discards all retained snapshots when a stats read or Copilot response
first observes an account change. Late responses from the previous account
are ignored. While the current account cannot be read, such as
during a token refresh, the array is empty. Credentials and account fingerprints are never exposed.

## AI insights (optional)

When an insight model is configured, the dashboard shows a **Generate insights** button. Clicking it sends the current traffic snapshot to that model — through Vekil's own `/v1/chat/completions` path — and renders a short natural-language analysis in a block below the live narrative. The model is told what the static narrative already shows and asked to add to it (error concentration, cost shape, trends, a recommendation) rather than repeat it. The configured public model may be native Chat or native Responses; Responses-only models are served through the same Chat-over-Responses compatibility layer used by external Chat clients.

Enable it by setting `insight_model` in your providers config to a public model ID the config serves:

```yaml
insight_model: claude-opus-4.8
providers:
  - id: anthropic
    # ...serves claude-opus-4.8
```

See [`examples/anthropic-with-insights.yaml`](../examples/anthropic-with-insights.yaml) for a complete example. When `insight_model` is unset the button is hidden and `GET /stats.json` reports `insights_enabled: false`.

To run the example, export `ANTHROPIC_API_KEY`, start `vekil --providers-config examples/anthropic-with-insights.yaml`, and open the local `/dashboard` to generate insights. The example maps the public ID `claude-opus-4.8` to the upstream model `claude-opus-4-8`.

Notes:

- **Opt-in.** No model is called unless you configure one. The button does not appear otherwise. The model must be servable through native Chat or Chat-over-Responses; native `/v1/models` endpoint metadata is not expanded just for insights.
- **Internal routes are ineligible.** Schema-v2 internal policy destinations and classifier routes never appear in the model picker and cannot be selected as `insight_model`.
- **It spends tokens.** Each click is one short chat-completion against the configured model.
- **Rate-limited.** The endpoint is single-flight (one generation at a time) with a short cooldown between generations, so repeat or concurrent clicks cannot fan out billable calls.
- **Fails open.** Any error (no model, timeout, upstream failure, rate-limit) returns a soft error and the dashboard keeps showing its templated narrative.
- **Self-excluded from traffic.** The insight call runs in-process and does not pass through the stats middleware. Its upstream usage appears in `task_usage` under `insight`.

## Data model

The existing routing ledgers keep their meanings alongside the task ledger:

1. The **client-request ledger** records exactly one row/outcome for an inbound HTTP request or WebSocket `response.create` turn. It owns client-visible status, latency, requested public model, provider, and accepted-turn usage. HTTP explicit-route summaries also carry route, final target, send count, and switch count; websocket turns currently expose their route topology through the physical-attempt counters instead.
2. The **physical-attempt ledger** increments `upstream_attempts` for each explicit-route inference send and `by_target[].attempts` for the selected route/target/provider. Target switches and route exhaustion are separate from legacy same-target retries. `physical_usage` records usage reported by those sends, while `wasted_usage` is the subset from attempts that did not become the accepted client result. A separately bounded `recent_attempts` trace retains normalized outcome, delivery/progress/commitment, retry decision, TTFT, sanitized retry timing, cleanup state, reported usage, and per-attempt request IDs for diagnostics.

A successful failover still increments client request totals once. Existing token totals remain client-request/accepted-turn accounting rather than physical-send totals; failed-attempt usage is kept in the physical ledger instead of being attributed to the final provider. The recent-request row exposes only the final/canonical upstream request ID.

Traffic metrics are aggregated in memory in the proxy and reset when the process restarts. Provider-state storage gauges describe the current store, including records recovered after a durable-mode restart. Only inference and compatibility endpoints that produce model completions, including the `POST /v1/decisions` passthrough, are counted in traffic totals. The dashboard's own requests (`/dashboard`, its assets, `/stats.json`, `/dashboard/insight`) and the `/healthz` and `/readyz` probes are excluded so the dashboard does not measure itself. Also excluded are non-generating or metadata routes whose traffic would otherwise dilute completion-oriented metrics: model-catalog reads (`GET /v1/models`), token-counting probes (`POST /v1/messages/count_tokens` and Gemini `:countTokens`, which may still call an upstream model and incur latency or cost), and the proxy-owned compatibility shims (`POST /v1/responses/compact`, `POST /v1/memories/trace_summarize`). These standalone exclusions apply to both the client-request and physical-attempt ledgers. Internal compaction, replay, and protocol-recovery sends spawned under a counted inference request remain attributed to that owning operation and stay in the physical-attempt ledger.

Policy classifier telemetry is maintained alongside, not inside, the ordinary client-request ledger. This preserves one client request and one selected terminal operation while still accounting for classifier admission, latency, usage/cost, decisions, and failures.

Token usage is captured across all inference surfaces: OpenAI chat completions (streaming and non-streaming), Anthropic messages, Gemini, the OpenAI Responses API used by Codex — including the proxy-owned `GET /v1/responses` websocket bridge — and the `POST /v1/decisions` passthrough, whose `input_tokens`/`output_tokens` map to prompt/completion tokens. Chat-compatible requests executed through native Responses retain their public endpoint label (`openai_chat`, `anthropic`, or `gemini`), while provider attribution comes from the immutable route that actually served the request. A structurally valid provider terminal outcome is recorded immediately and exactly once; a client-first abort without a terminal outcome is one 499, while shutdown-first lifecycle cancellation is intentionally excluded from provider traffic. The Responses `input_tokens`/`output_tokens` shape (with cached and reasoning details) is mapped onto the same prompt/completion fields as chat. Tokens spent by proxy-internal websocket auto-compaction or oversized replay compaction are folded into the owning create turn, including spend accumulated before a later compaction parse/merge failure; post-terminal auto-compaction amends the existing turn instead of creating another request. Failed provider turns retain terminal partial usage, and provider attribution remains tied to the route that actually served the turn even if a dynamic catalog changes before completion. The long-lived `GET /v1/responses` websocket connection itself is not counted as a request (it would otherwise pin the in-flight gauge and skew latency); its individual turns are.

`GET /stats.json` returns a snapshot:

```json
{
  "uptime_seconds": 1234,
  "inflight": 3,
  "totals": {
    "requests": 5000, "errors": 12,
    "prompt_tokens": 1000000, "completion_tokens": 500000, "total_tokens": 1500000,
    "cached_tokens": 300000, "reasoning_tokens": 80000,
    "latency_p50_ms": 240, "latency_p95_ms": 1300, "latency_p99_ms": 2100
  },
  "status": { "2xx": 4988, "4xx": 8, "5xx": 4 },
  "status_codes": [ { "label": "429", "count": 6 }, { "label": "400", "count": 2 } ],
  "errors": [ { "label": "copilot / gpt-5.4", "count": 8 } ],
  "series": [ { "t": 1718900000, "req": 2, "err": 0, "prompt": 1500, "completion": 800 } ],
  "by_model":    [ { "model": "claude-sonnet-4.5", "requests": 200, "tokens": 500000, "errors": 3, "avg_ms": 320 } ],
  "by_provider": [ { "provider": "copilot", "kind": "copilot", "requests": 4000, "tokens": 1200000, "errors": 9, "avg_ms": 300 } ],
  "by_route":    [ { "route": "gpt-5-4-route", "requests": 200, "tokens": 80000, "errors": 2, "avg_ms": 410,
                      "target_switches": 12, "requests_with_failover": 10, "successful_failovers": 8, "route_exhaustions": 2 } ],
  "by_target":   [ { "route": "gpt-5-4-route", "target": "secondary", "provider": "azure-east", "kind": "azure-openai", "attempts": 12,
                       "physical_usage": { "prompt_tokens": 8500, "completion_tokens": 4200, "total_tokens": 12700, "cached_tokens": 1200, "reasoning_tokens": 900 },
                       "wasted_usage": { "prompt_tokens": 500, "completion_tokens": 0, "total_tokens": 500, "cached_tokens": 0, "reasoning_tokens": 0 } } ],
  "by_agent":    [ { "agent": "Claude Code", "requests": 3200, "tokens": 900000, "avg_ms": 310 } ],
  "retries": 14,
  "retries_by_code": [ { "label": "429", "count": 12 }, { "label": "transport", "count": 2 } ],
  "physical_usage": { "prompt_tokens": 1012000, "completion_tokens": 504000, "total_tokens": 1516000, "cached_tokens": 301000, "reasoning_tokens": 81000 },
  "wasted_usage": { "prompt_tokens": 12000, "completion_tokens": 4000, "total_tokens": 16000, "cached_tokens": 1000, "reasoning_tokens": 1000 },
  "upstream_attempts": 5012,
  "target_switches": 12,
  "requests_with_failover": 10,
  "successful_failovers": 8,
  "route_exhaustions": 2,
  "state_binding_hits": 120,
  "state_binding_misses": 3,
  "state_binding_evictions": 1,
  "state_bindings": {
    "mode": "durable", "status": "ready", "entries": 2048, "max_entries": 8388608,
    "database_bytes": 1048576, "capacity_usage_percent": 0.0244140625, "capacity_status": "ok"
  },
  "recent": [ { "t": 1718900000, "endpoint": "openai_chat", "model": "gpt-5.4",
               "operation_id": "5dc6cb8d-3e12-43a5-a822-5e89c68c7a40", "route_id": "gpt-5-4-route", "final_target": "secondary",
               "provider": "azure-east", "agent": "Codex CLI", "status": 200, "dur_ms": 1234,
               "total_tokens": 900, "upstream_sends": 2, "target_switches": 1,
               "upstream_request_id": "req-abc" } ],
  "recent_attempts": [ { "t": 1718900000, "operation_id": "5dc6cb8d-3e12-43a5-a822-5e89c68c7a40",
                          "route_id": "gpt-5-4-route", "target_id": "primary", "provider_id": "azure-west",
                          "provider_kind": "azure-openai", "sequence": 1, "attempt_kind": "normal",
                          "status": "429", "status_code": 429, "outcome": "rejected",
                          "delivery": "explicitly_rejected", "semantic_progress": "terminal_failure",
                          "downstream_commitment": "none", "retry_decision": "switch_target",
                          "ttft_ms": 42, "retry_after_seconds": 7, "upstream_request_id": "req-primary",
                          "cleanup_complete": true,
                          "reported_usage": { "prompt_tokens": 500, "completion_tokens": 0, "total_tokens": 500, "cached_tokens": 0, "reasoning_tokens": 0 } } ],
  "copilot_quota": [ { "provider": "copilot", "observed_at": 1718900000, "status_code": 200,
                       "snapshots": [ { "category": "premium_interactions", "percent_remaining": 42.5 } ] } ],
  "insights_enabled": true
}
```

Breakdowns return up to 25 rows (so the client can re-sort/filter and still see rows outside the top-by-requests); the client-request log holds the last ~80 requests and the physical trace holds the last 256 attempts; latency percentiles are computed over a bounded recent sample. Breakdown maps are capped in cardinality — a client sending unbounded distinct model names or User-Agents folds into an `other` bucket rather than growing memory without limit. Route, target, and provider labels come only from bounded validated configuration.

Failure/suppression reasons are closed enums. Raw error text, provider state, response/turn-state IDs, upstream request IDs, credentials, and actual version strings are never aggregate labels. Per-attempt request IDs appear only in the bounded `recent_attempts` diagnostic trace; provider error/header detail is redacted and length-bounded before logging. Attempt topology and per-attempt request IDs are omitted from the optional dashboard insight prompt.

## Endpoints

| Method | Path | Purpose |
|--------|------|---------|
| `GET` | `/dashboard` | The dashboard HTML page |
| `GET` | `/dashboard/{asset}` | Vendored uPlot assets (`uPlot.min.js`, `uPlot.min.css`) |
| `GET` | `/stats.json` | The traffic snapshot above |
| `POST` | `/dashboard/insight` | Generate an AI insight (only when `insight_model` is configured) |

## Access and security

Unless [caller authentication](configuration.md#caller-authentication) is enabled, `/dashboard`, `/stats.json`, and `/dashboard/insight` are **unauthenticated**, like `/healthz`. Setting `INBOUND_AUTH_TOKEN` protects all three, but browsers do not send the required header, so the page then needs an authenticating proxy in front of it. Vekil binds to `127.0.0.1` by default, so they are reachable only from the local machine. If you bind to a non-loopback address (for example `0.0.0.0` in a container with a published port), these become reachable by anyone who can reach that port — put it behind your own network controls in that case. This matters most for `/dashboard/insight`, which spends tokens; it is rate-limited but still unauthenticated, so do not expose it publicly without your own access controls. Policy `observe`/`enforce` additionally requires the explicit remote-single-tenant acknowledgement, but that acknowledgement does not authenticate these endpoints or provide tenant isolation.

## Charting dependency

The charts use uPlot, vendored as two static files (`uPlot.min.js` + `uPlot.min.css`) embedded into the binary via `go:embed` and served same-origin from `/dashboard/`. There is no CDN dependency (the dashboard works offline), no build step, and no entry in `go.mod`. uPlot is MIT licensed.
