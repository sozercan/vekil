# Responses WebSocket Bridge

These settings affect the Codex-style `GET /v1/responses` websocket bridge. The bridge is disabled by default; when disabled, websocket upgrade attempts receive `426 Upgrade Required` so Codex-style clients can fall back to HTTP `/v1/responses`.

Schema-v2 policy profile IDs are unsupported on this bridge in v1. Policy selection begins only on the public OpenAI Chat surface, although the selected internal terminal route may use process-owned Chat-over-Responses. Policy profiles provide no websocket first-turn selection, affinity, or shared session state. Use a direct Responses-capable public model/route for websocket clients; its exact-target pinning rules below remain unchanged.

Important:

- This websocket bridge is proxy-owned and forwards upstream over HTTP `/responses` by default.
- It is separate from Azure OpenAI's native `/realtime` websocket and WebRTC APIs.
- For a schema-version-2 route, the first provider-backed `response.create` may try the next ordered target only after a definitely replay-safe rejection and before websocket metadata, a Responses event, semantic output, or provider-bound state is exposed.
- By default, once a target is committed, the session is pinned to that exact `{route_id, target_id}`. Every later turn, delta replay, full-replay fallback, automatic compaction call, and protocol recovery stays on that target. Selected Azure/Copilot routes can opt into [conversation migration](conversation-migration.md), which reconstructs complete saved history before changing targets.
- If a pinned Azure target returns an authoritative pre-execution `429` with a valid reset, the bridge can wait and retry the same turn on that target within its send budget and deadline. An eligible migration takes priority when enabled. Progress on the current turn prevents retry. Other unavailable-target failures remain closed to migration unless the route is opted in and the failure proves non-execution. See [Azure recovery and route budgets](provider-routing.md#routing-modes-and-budgets).
- Each websocket session is serialized: one active turn is processed at a time, with at most one additional request queued. Vekil does not multiplex turns or implement Copilot-style request superseding; clients that try to queue more than one request receive a WebSocket policy-violation close.
- A dedicated session reader continues handling close and pong control frames while inference or automatic compaction is in progress. Client close/read failure, missed pong deadlines, the shared turn deadline, and server shutdown cancel the active upstream inference or compaction promptly, close retry admission, and prevent a secondary target or other new turn work from starting.
- Each provider-backed `response.create` is one logical operation with one target-attempt budget and one physical upstream-send budget. Initial selection, any safe first-turn failover, Azure rate-limit retries, replay/compaction child calls, and same-target protocol recovery share those bounds; attempts remain serialized.
- Explicit-route websocket operation IDs use one connection ID plus a monotonically increasing turn sequence and are exposed as `X-Vekil-Request-ID` metadata/error headers.
- Response IDs, trusted `X-Codex-Turn-State`, opaque encrypted/session artifacts, and other adapter-marked state are bound immediately before exposure. Known state and committed session history require the exact session target; unknown or conflicting explicit-route state is rejected locally.
- `response.completed` and `response.incomplete` are terminal for the current upstream SSE response. After forwarding and recording the response ID, output, and usage, Vekil closes the upstream body immediately; trailing bytes, a held-open body, or a later transport reset do not delay the turn. Terminal output is the authoritative ordered replay snapshot, including an explicitly empty output array. Incomplete responses preserve partial output and may be continued with their response ID. Both `response.cancelled` and `response.canceled` terminate the turn and preserve reported usage without publishing replay history. `response.failed`, top-level Responses `error` events, and streams that end without a terminal response remain errors. A classified `response.failed` or top-level `error` that is the first semantic event is replaced by the bridge's wrapped error frame. An unclassified first `response.failed`, or any failure after another semantic event has already been relayed (including `response.created`, `response.in_progress`, or output), keeps the upstream event and is then followed by the wrapped frame.
- Dashboard client accounting is per provider-backed client `response.create`: a structurally valid terminal provider outcome is recorded immediately and exactly once; a client-first abort without a terminal outcome is recorded once as 499, while shutdown-first lifecycle cancellation is excluded. Physical sends and target switches are recorded separately. Tokens spent by proxy-internal auto-compaction or oversized replay compaction are added to that create's usage rather than recorded as synthetic client requests, including usage collected before a later compaction parse/merge failure. Post-terminal auto-compaction amends the existing record without delaying its request/status visibility. Failed provider turns keep terminal partial usage and remain attributed to the public model, final provider, and original agent; target-level public stats expose attempt counts rather than per-attempt token usage.

Schema-v2 explicit routes use [durable state recovery](state-recovery.md) by
default. The providers file controls storage, with a default capacity of
8,388,608 retained records and no automatic expiry or eviction.
`state_bindings.mode: memory` opts out and retains the process-local index with
a default 262,144-entry limit and 24-hour absolute TTL.

Durable ownership alone does not recover websocket history or upstream connections.
Reconnect with full client-held input without the old connection-local
`previous_response_id`; retained encrypted input must still match its owner.
Concurrent clients can share one proxy, but each database has one writer.
Separate proxies need ingress affinity. Drain sessions before rollback or
downgrade. Shared bindings and signed target hints are not implemented.

On a migration-enabled Azure route, reconnect with a saved `previous_response_id`
and only new input, including after a Vekil restart. Matching full input is also
supported. Per-turn `headers: {"X-Vekil-History-Complete": "true"}` imports an
independent complete history. Successful completions carry `vekil.history: saved`
and the answering target; `vekil.migration: completed` identifies the switch.
Incomplete turns remain blocked. Automatic compaction is disabled on these
routes so saved original history remains available. Local `generate: false`
staging is still connection-local and is not recoverable after reconnect.

| Flag | Env Var | Default | Description |
|------|---------|---------|-------------|
| `--responses-ws-enabled` | `RESPONSES_WS_ENABLED` | `false` | Enable the proxy-owned Codex websocket bridge on `GET /v1/responses` |
| `--responses-ws-native-upstream` | `RESPONSES_WS_NATIVE_UPSTREAM` | `true` | Persistent upstream Copilot Responses websocket for models that advertise it; applies only when the bridge is enabled |
| `--responses-ws-turn-state-delta` | `RESPONSES_WS_TURN_STATE_DELTA` | `false` | Experimental: if the pinned upstream returns `X-Codex-Turn-State`, try replaying only the newest delta input on the next turn; rejection falls back to full replay on the same target |
| `--responses-ws-disable-auto-compact` | `RESPONSES_WS_DISABLE_AUTO_COMPACT` | `false` | Disable automatic session-history compaction |
| `--responses-ws-auto-compact-max-items` | `RESPONSES_WS_AUTO_COMPACT_MAX_ITEMS` | `8` | Auto-compact when history item count exceeds this threshold |
| `--responses-ws-auto-compact-max-bytes` | `RESPONSES_WS_AUTO_COMPACT_MAX_BYTES` | `32768` | Auto-compact when raw history byte size exceeds this threshold |
| `--responses-ws-auto-compact-keep-tail` | `RESPONSES_WS_AUTO_COMPACT_KEEP_TAIL` | `4` | Keep this many most recent items verbatim after websocket auto-compaction and as the starting tail for replay-like `POST /v1/responses` compaction; the replay fallback aligns tool/call boundaries and may halve this per request if compacted retries are still too large |
| `--compact-upstream-chunk-bytes` | `COMPACT_UPSTREAM_CHUNK_BYTES` | `4194304` | Initial target body size for chunked compaction retries after an upstream `413` (`/v1/responses/compact` and `POST /v1/responses` replay compaction). Default sized below the empirically observed Copilot `/responses` payload cap of `5 MiB` (`5,242,880` bytes); `4 MiB` leaves headroom for proxy-owned overhead. Halved on each recursive `413` (and eagerly halved when a sub-target body still 413s) down to a `64 KiB` floor. Learned smaller targets are cached in memory for 30 minutes per provider/model/endpoint so later compaction fallbacks skip known-doomed larger chunks; tune up for providers like Azure that accept larger bodies, or down if your upstream's payload cap is below `4 MiB` |
| `--compact-upstream-chunk-concurrency` | `COMPACT_UPSTREAM_CHUNK_CONCURRENCY` | `4` | Maximum number of sibling chunk compaction calls to run concurrently after the first chunk succeeds. Explicit model routes serialize these sends to preserve attempt cleanup and target pinning. Lower this to reduce upstream burst pressure; raise it only for legacy routes whose upstream can safely handle more parallel `/responses` compaction calls |
| `--compact-upstream-max-attempts` | `COMPACT_UPSTREAM_MAX_ATTEMPTS` | `48` | Maximum logical compaction calls an oversized compact/replay fallback may issue per inbound request. Each call may add one extra HTTP POST when the configured model is unsupported (model-fallback) and is independently subject to the shared transport-retry policy on transient upstream failures (429/502/503/504). Sized to the documented 64 MiB inbound ceiling at the default 4 MiB chunk target with one round of recursive halving plus headroom; meant as a runaway-fanout safety net rather than gatekeeping legitimate large requests or duplicating the transport retry budget. On exhaustion Vekil returns the upstream rejection |

For a continuation with `previous_response_id`, the HTTP bridge can compact saved history after a full replay receives `413` or a [recognized context-window `400`](responses.md). It keeps the new input intact and retries with a smaller history tail if needed. This fallback does not resend native websocket turns or turn-state deltas.

## Request envelopes

`response.create.input` accepts a string or an item array. A string becomes one
user input message. Per-turn `headers` accept supported attribution and client
metadata, with at most 32 entries, 8 KiB per value, and 16 KiB total. Credentials,
integration overrides, and server-issued continuation state are not caller
metadata. `stream_id` fails explicitly because sessions are serialized.
Multiplexing and request superseding are unsupported. Local `generate: false`
staging does not dispatch inference.

## Native upstream transport

When the bridge is enabled, Copilot-backed sessions keep one upstream Responses
websocket open by default; `--responses-ws-native-upstream=false` keeps every turn
on upstream HTTP. After
the first turn, continuations send new input with the last response ID, reducing
history uploads. Other providers retain the HTTP bridge. This option does not
enable Azure `/realtime`.

A session opens a native connection only when the Copilot catalog entry for the
selected target's upstream model lists `ws:/responses` in `supported_endpoints`.
For explicit routes this is the target's `upstream_model`, not the public route
ID. Copilot models without that entry, such as ones listing only `/responses`
or `/chat/completions`, keep the HTTP bridge and its input limits. If Vekil has
not loaded the provider's catalog yet, the first turn waits for one bounded
catalog fetch; when capability is still unknown, the turn uses HTTP. The
per-turn debug log `responses websocket request completed` reports
`transport` (`native` or `http`) and, for native turns, the handshake's
GitHub `upstream_request_id`. A debug line `responses websocket using HTTP
upstream transport` gives the `reason` when a turn that could go native uses
HTTP.

Vekil keeps the session's full history for native sessions, as it does for the
HTTP bridge. The native connection only avoids uploading it again: a
continuation sends the items the connection has not seen plus the new input,
with the connection's last response ID. Any turn the connection cannot continue
carries the full history instead, which is valid on either transport:

- the first native turn of a session, including after HTTP turns;
- after Copilot closes the connection, which it does after 5 minutes without
  traffic even when pinged, or after a failed turn or credential change; the next
  turn opens a new connection;
- a new conversation with another model, which gets its own connection;
- the turn after a compaction.

A `compaction_trigger` request, which is how Codex's built-in provider asks for
remote compaction, is summarized from Vekil's copy of the history over HTTP. The
next turn sends the compacted history to the native connection. The HTTP
bridge's automatic compaction does not run after native turns: the client
manages its context, and nothing is re-uploaded that compaction would shrink.

Custom `client_metadata.ws_request_header_<name>` values are forwarded in each
native turn's `headers`, subject to the header limits above. Credentials,
provider-managed headers, connection headers, and server-issued continuation
state are excluded.

The connection stays bound to its source credential, provider, target, and model.
Refreshing a service token for the same source credential preserves it. A turn
for another source credential or target closes it and uses HTTP; a continuation
that depends on it fails with a 409 error that asks the client to resend. New
service-token caches retain a fingerprint of the issuing credential across
restarts. Older caches without this metadata remain usable, but their first
refresh can require a new connection because Vekil cannot verify their issuing
credential. Once a create has been sent, Vekil does not resend it or fail over
after a failure. The failed turn returns an error; the client's next request
continues from Vekil's history on a new connection.

While a turn is active, Vekil checks that the native connection still works, so
a network change that silently drops packets does not leave the client waiting
for the operating system to give up. It sends a WebSocket ping right after the
create and another about every 5 seconds once the previous one is answered. If
nothing arrives for 25 seconds, it closes the connection and the turn fails like
any other upstream disconnect. A connection lost mid-turn is therefore noticed
within about 30 seconds. Some healthy connections also look quiet, so:

- the limit applies only after the upstream has answered a ping during a turn on
  that connection; an upstream that ignores pings keeps the operating system's
  timeouts;
- a turn that uploads a large create waits longer, by one second per 32 KiB,
  until its first ping is answered;
- time spent waiting for a slow client to read does not count.

Idle connections between turns are not pinged. A connection that died while idle
is noticed by the next turn.

A native frame holds at most 4,096 input items and 10 MiB of input. A turn that
would exceed either limit uses HTTP with the full history. Downstream messages
retain the 10 MiB limit; upstream messages must fit below 8 MiB including SSE
framing. The session remains serialized and honors cancellation, shutdown,
provider TLS and proxy configuration, and shared admission limits.

Local warm-transport benchmarks with a fixed 400-message history reduced
continuation uploads from 140,921 bytes to 176 bytes. This measures local
transport and payload work, not provider latency or quota savings. See
[benchmark coverage](development.md#native-responses-transport-benchmark).

## Suggested Debug Run

```bash
./vekil \
  --log-level debug \
  --responses-ws-enabled \
  --responses-ws-turn-state-delta \
  --responses-ws-auto-compact-max-items 64 \
  --responses-ws-auto-compact-max-bytes 524288 \
  --responses-ws-auto-compact-keep-tail 16
```

With `--log-level debug`, websocket bridge logs include `delta_attempted`, `delta_fallback`, `auto_compacted`, `history_items`, `history_bytes`, and compaction before/after sizes.
