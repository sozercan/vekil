# API Reference

Concise endpoint map for Vekil's public API surface. Provider routing is always by public `model` ID; target selection and model/deployment rewriting are internal. Legacy raw OpenAI Chat routes may preserve a nonempty provider-supplied `model`, while explicit routes normalize it to the route public ID. See [Provider Routing](provider-routing.md) for model routes, ownership rules, native endpoint allowlists, budgets, and failover safety, and [Semantic Policy Routing](policy-routing.md) for the narrower schema-v2 policy contract.

For an explicit `model_routes` entry, Vekil returns one proxy-owned `X-Vekil-Request-ID` for the logical HTTP operation. Every target attempt remains inside the same requested public route; `priority_failover` can switch only between ordered, semantically equivalent targets before delivery/progress/commitment becomes ambiguous and never selects another public model route. A schema-v2 policy first seals one terminal route, then uses the same executor only inside that route. Legacy provider-only routes retain their existing retry and fallback behavior.

For native Chat Completions and directly forwarded Anthropic Messages, a client disconnect during streaming cancels the upstream read even when the provider stops sending events. This does not change how ordinary requests wait for upstream headers or how non-streaming requests aggregate tool calls.

## `POST /v1/messages` (Anthropic)

Schema-v2 policy public IDs use the same bounded canonical Chat policy planner on this endpoint. The translated request must remain text/function-tool compatible; public responses and errors retain the policy ID.

Anthropic Messages compatibility for the supported content and tool subset. Except for direct `anthropic-compatible` forwarding, requests are translated to canonical OpenAI Chat Completions, resolved through the route that owns the selected public model, executed by Vekil's shared Chat layer, and translated back to Anthropic. Native `/chat/completions` is preferred when allowed (except for discovered GitHub Copilot `Microsoft`/`Experimental` catalog entries that advertise `/responses`; see [`POST /v1/chat/completions`](#post-v1chatcompletions-openai)); otherwise a native `/responses` model is served through Chat-over-Responses. For `anthropic-compatible` providers, Vekil forwards Messages requests directly to the configured `messages_path`. An explicit route can switch only among its ordered equivalent targets and only before an Anthropic protocol preamble or semantic block is committed.

The native-Chat path supports the existing text/image/tool-use subset, system messages, tool choice, stop sequences, extended thinking via `thinking.type: "enabled"`, and streaming Anthropic SSE translation. Extended thinking preserves `max_tokens` as the hard per-response limit. An interleaved thinking budget may exceed that limit only with the exact interleaved-thinking beta, active tools, and omitted or `auto` tool choice; forced `any` or named-tool choices are rejected with thinking. When the selected model is Responses-native, the translated request must also fit the strict [Responses-backed Chat field subset](#responses-backed-chat-request-subset). In particular, non-empty Anthropic `stop_sequences` are rejected because the initial adapter does not emulate stop sequences locally, unless an explicit `drop_stop_sequences: true` Chat policy removes them before conversion.

Model normalization strips dated suffixes such as `claude-sonnet-4-20250514` and maps hyphenated version numbers to dotted form, for example `claude-sonnet-4-5` to `claude-sonnet-4.5`.

Translated tool results may contain text, tool references, and base64/URL images.
Vekil renders each `tool_reference` with a nonblank `tool_name` as a line of
text in the original tool result, for example `Tool loaded: WebFetch`.
An unnamed reference contributes no text. Vekil still forwards the tool result
and its call ID. Text stays in the `tool` message, with numbered slots marking
the original image positions. Images become separate user-role attachments after
the available contiguous tool-result run, including results split across
consecutive source messages. Fixed numeric labels bind attachments to tool-result
order without copying arbitrary tool text
or client-chosen IDs into user-role instructions. This is an attachment lowering,
not native tool-role multimodality; native Messages forwarding keeps its upstream
content contract. It does not make incomplete native-Chat tool histories valid or
change Responses-backed partial-result replay. Other nested content types and
malformed image sources fail before a translated send. Policy-routed requests
remain text/function-tool only.

Tool-result URL sources require HTTP(S) with a host; scheme matching is
case-insensitive. Original URL strings are preserved, including escaped path and
query bytes. Base64 images use their separate source type; URL-typed data URLs
remain rejected.

Supported Anthropic cache hints map to Copilot message/tool
`copilot_cache_control` only when the original source-prefix boundary can be
represented exactly, including deferred images. Hints crossing reordered sibling
results or real content fail explicitly rather than moving or dropping the
boundary. Tool-output optimization retains its actual tool-role text; cache
mapping does not reconstruct the original output.

## `POST /v1/messages/count_tokens` (Anthropic)

Schema-v2 policy public IDs translate count-token input to the canonical Chat probe, select the policy terminal under the active mode, suppress normal traffic statistics for the probe, and return the selected upstream's reported prompt-token usage.

Anthropic count-tokens compatibility for clients such as Claude Code. A Copilot
model whose discovered capabilities support native Messages uses
`/v1/messages/count_tokens` directly. Model access checks and transcript
normalization still apply. For other Chat-compatible models, Vekil translates
the request to canonical Chat, sends a small non-streaming probe, and returns
reported `usage.prompt_tokens` as Anthropic `input_tokens`. A native Chat model
uses a one-output-token probe. Responses-native models require
`max_output_tokens: 16`, so Vekil uses that upstream minimum, omits unsupported
sampling controls, consumes usage only, and does not publish tool replay state
from the discarded completion. For `anthropic-compatible` providers, Vekil
forwards count-tokens requests to `{messages_path}/count_tokens`.

This endpoint is a compatibility probe rather than a local tokenizer. It can make a small upstream inference request, counts follow the owning provider's reported prompt-token usage, and missing usage is an error rather than a local estimate.

## `GET /v1/models`

The proxy builds a merged logical catalog across legacy provider models and explicit routes. It preserves OpenAI-style `data` and also adds a Codex-compatible top-level `models` array.

Vekil revalidates the default catalog with each dynamic provider's own ETag. When a multi-provider catalog includes upstream ETags, the response ETag identifies the merged representation. A query containing only `client_version`, as Codex sends, returns that same shared catalog unless a dynamic provider other than Copilot is in scope, including the last good catalog if a refresh fails. Other query variants refresh independently of those validators.

```bash
curl http://localhost:1337/v1/models
```

Each public model ID has one logical owner. Dynamic providers can be narrowed with `include_models` or `exclude_models`; static providers such as Azure OpenAI can expose a deployment under a different public ID while the proxy rewrites the upstream `model` field. A public explicit route appears exactly once in both catalog views, in route configuration order, with `owned_by` set to the route ID. Its physical target IDs and upstream deployment names are not emitted as models.

A schema-v2 policy profile also appears exactly once, with `id` equal to its `public_id`, `owned_by: "vekil-policy"`, and `supported_endpoints: ["/chat/completions"]`. Its published tool/context contract is the conservative intersection of the two terminal routes, `vision` is always false in v1, and client-selectable `reasoning_effort` metadata is always omitted. Optional private `reasoning_effort` values inside the required `lightweight` and `powerful` tier objects select the effort after effective tier selection and are not published. Internal destination and classifier routes do not appear in either catalog view and their operational IDs are not client aliases.

For an explicit route, catalog identity is configuration-owned: temporary target failure does not remove or rewrite the route entry. Endpoint metadata remains **native upstream capability metadata**. A Responses-native model continues to report only `/responses` in `supported_endpoints` even when Vekil serves `/v1/chat/completions`, Anthropic Messages, and Gemini compatibility through Chat-over-Responses.

A model opted in with `--responses-over-chat-models` that classifies as [Responses-over-Chat](responses.md#responses-compatibility-over-a-native-chat-model-responses-over-chat) gains `vekil_responses_compatibility: "responses_over_chat"` in its `data` entry; `supported_endpoints` is unchanged. Its Codex `models` entry is listed (when picker-enabled) with `use_responses_lite: false`, `supports_search_tool: false`, no reasoning summaries, and text-only input. Models that are not opted in, or that have native `/responses`, are unchanged.

The exact catalog still depends on configured routes/providers and dynamic discovery. Query `/v1/models` in your deployment instead of hard-coding one global model list.

## Copilot Fusion (`copilot-fusion`, `copilot-fusion-high`, `copilot-fusion-max`)

When GitHub Copilot is the default provider, `/v1/models` lists a synthetic `copilot-fusion` model that behaves like the Standard level of GitHub's Copilot Fusion picker entry. Vekil asks Copilot's model router (`POST /auto` with the `balance` tier) which Copilot model should serve the conversation, rewrites the request to that model, and sends the router's session token as `Copilot-Session-Token` on that model's inference requests. Responses report the selected model's ID. Only requests that name `copilot-fusion` take this path; a configured public model or route with that ID takes precedence, and an `--allowed-models` list must include it. The High and Max levels are described below.

- **Surfaces:** HTTP `POST /v1/chat/completions`, `/v1/messages`, `/v1/messages/count_tokens`, `/v1/responses`, `/v1/responses/compact`, and the Gemini `generateContent`, `streamGenerateContent`, and `countTokens` routes. The `GET /v1/responses` websocket bridge, `/v1/memories/trace_summarize`, and `/v1/decisions` reject the model locally; disable websockets for Responses clients that use it.
- **Conversation stickiness:** the first request of a conversation sends its latest user text (and whether it contains images) to the router. Later requests reuse the selection and token while the user and developer messages before the first assistant turn are unchanged, so tool loops and follow-up turns stay on one model. A new conversation or a compacted history routes again, as does a request that adds images to a text-only selection or that arrives within five minutes of the token's expiry. A request whose input carries no user text and has no earlier selection fails with `400`. `/v1/responses` and `/v1/responses/compact` reject a non-empty `previous_response_id` or `conversation` with `400` before routing, because stored upstream state belongs to the model that produced it; send the full conversation history in `input` instead. Selections are process-local, bounded to 1024 conversations, and lost on restart. A failed refresh keeps a still-valid earlier selection.
- **Selected-model contract:** the selected model must be in the Copilot catalog, must not be owned by an explicit model route, and, when `--allowed-models` is set, must be in that list too; otherwise the request fails with `502`. Gemini routes also fail with `502` when Vekil's Gemini model aliases would rename the selection. `/v1/responses` additionally needs a selection with native `/responses` or an opt-in through `--responses-over-chat-models`, and `/v1/responses/compact` always needs native `/responses`; otherwise the request fails with `400` instead of switching models. Client reasoning effort is forwarded unchanged, so prefer `low`, `medium`, or `high`.
- **Catalog metadata:** the entry advertises the surfaces above, vision, tool calls, and conservative limits (128,000 prompt tokens, 64,000 output tokens) because the serving model is unknown until a conversation starts.
- **High and Max (preview):** `copilot-fusion-high` and `copilot-fusion-max` are listed only while Copilot's tier list (`GET /meta`) reports the `hydrafusion` or `hydrafusion-max` tier as enabled for the account, and requests for a disabled tier fail with `403`. The tier list is cached per account for ten minutes, and the `403` also applies to conversations with an earlier plan when the tier list explicitly reports the tier disabled. Instead of `/auto`, the first request of a conversation asks Copilot's Fusion planner (`POST /model/fusion`) for a plan. For a single-model (`solo`) plan, the request is sent to the planned model with the plan's session token, and the planned reasoning effort replaces the client's (`reasoning_effort`, `reasoning.effort`, or `output_config.effort` on the upstream request; the client's value is kept when the plan has none). The plan, model, effort, and token are reused for the rest of the conversation under the stickiness rules above; a later user turn or an added image does not plan again. Unknown or malformed plans fail with `502`. Catalog entries do not advertise client reasoning effort.
- **High and Max cascades (preview):** a `cascade` plan names a draft, an escalation (reviewer), and a repair model. Vekil runs it only for Chat Completions, Anthropic Messages, and Gemini requests without tools (Chat `web_search_options` counts as a tool) and without Anthropic structured output (`output_config.format`), which the cascade's Chat translation cannot carry. Each turn sends the client's request to the draft model without streaming, then sends a separate tool-free review request to the escalation model with the conversation text (bounded to 64 KiB; images and tool calls are marked as omitted) and the draft, asking for an integer `score` from 1 to 5 and a `rationale`. A score of 3 or more returns the draft; a lower score sends the conversation, the draft, and the rationale to the repair model, and its answer is returned instead. A review that fails or returns an invalid verdict returns the draft unreviewed, and a draft with no text is returned without review. Every step uses the plan's token and its own planned effort. Only the final answer reaches the client: drafts, verdicts, and reasoning text are not returned, and a streaming client receives the whole answer in one burst after the last step, so the first token arrives late. Reported `usage` and `copilot_usage` sum every step. A failed draft or repair step fails the request, `n` greater than 1 or requested `logprobs` fail with `400`, every cascade model needs native `/chat/completions` or `/responses` (otherwise the plan fails with `502` and is not cached), and a client that disconnects stops the next step from starting. All steps share the request's single upstream deadline, which is five minutes for non-streaming Chat Completions requests. A cascade plan for a request with tools or Anthropic structured output, or on `/v1/responses`, and every `critique` plan, fail with `501` before any model is called; the failed plan is not cached, so a retry plans again. When such a plan arrives while refreshing a conversation whose earlier plan has not expired, that earlier plan serves the request instead, as with any planning failure. A conversation whose stored cascade plan meets a request with tools or Anthropic structured output plans again instead of reusing it. This review sees only the text, unlike Copilot's own runtime, which can also inspect the workspace.
- **Session binding:** selections are scoped to the authenticated Copilot account and the requested level. The session token is attached only to the selected model on the default Copilot provider; a request that would use it after it expires or under a different account fails with `409` instead of being sent without it.
- `vekil launch --model copilot-fusion` (or a High/Max ID) is unsupported: the launch proxy allows only the launched model, so it rejects every model Fusion selects.

## Policy reasoning effort contract

Policy profiles never advertise client-selectable reasoning effort. When both tier objects configure `reasoning_effort`, policy planning selects the effective tier and replaces any valid client value with that tier's configured value before terminal execution. When both tiers omit effort, a valid present client value is rejected before classifier or terminal dispatch. Client effort cannot force a tier; direct non-policy routes retain supported client-controlled effort.

Unset and malformed representations are surface-specific:

- OpenAI Chat treats omitted or top-level `reasoning_effort: null` as unset; a present value must be a non-empty string.
- Policy Responses treats omitted `reasoning`, `reasoning: null`, and `reasoning: {}` as unset; a present `reasoning.effort` must be a bounded non-empty string.
- Anthropic Messages and count-tokens treat omitted/null `output_config`, or an object without `effort`, as unset. A present `output_config.effort` must be a non-empty string; null, empty, and whitespace-only values fail locally. When Vekil translates the request to Chat Completions (models not served through native Messages), `output_config.format` of type `json_schema` becomes Chat `response_format` with the same schema; other format types fail with `400`.

## Gemini Compatibility Endpoints

Schema-v2 policy public IDs are unsupported on Gemini routes in v1 and fail locally. Use a direct public model/route ID for `generateContent`, `streamGenerateContent`, or `countTokens`.

The proxy accepts all three Gemini route prefixes: `/v1beta/models/{model}:...`, `/v1/models/{model}:...`, and `/models/{model}:...`.

Supported operations:

- `generateContent`
- `streamGenerateContent`
- `countTokens`

Gemini compatibility is a translation layer over canonical Chat Completions. For explicit routes, target selection and any safe failover stay inside the route that owns the requested public model. The translated request may use native `/chat/completions` or native `/responses`, following the [`POST /v1/chat/completions` backend selection order](#post-v1chatcompletions-openai). See [Gemini Compatibility](gemini.md) for the Responses-native restrictions, route commitment rules, ignored fields, explicit `501 UNIMPLEMENTED` cases, validation behavior, and streaming details.

## `POST /v1/chat/completions` (OpenAI)

When `model` resolves to a schema-v2 policy profile, Vekil applies the policy before normal route execution. Policy requests must be text-only and may use only standard function tools. Both policy destinations must support canonical Chat through native `/chat/completions` or bounded Chat-over-Responses execution. Unsupported content or fields fail locally instead of falling through to a direct route.

The policy follows its YAML `off`/`observe`/`enforce` mode by default. An explicit `--policy-routing` / `POLICY_ROUTING_MODE` value applies a process-wide ceiling. `off` and `observe` execute `baseline_tier`; observe classification is asynchronous and cannot change the response path. `enforce` selects one terminal tier synchronously, then seals that route before the first terminal send. Classifier admission/infrastructure failure uses `classifier_unavailable_tier`; abstention or invalid structured output uses `classifier_uncertain_tier`.

Physical failover remains inside the selected terminal route. A failed lightweight route never invokes powerful, a failed powerful route never downgrades, and no quality retry occurs after semantic output. Successful JSON/SSE, safe model headers, errors, and client-facing metrics retain the policy profile public ID; terminal provider/route/target/deployment IDs are not exposed. Direct public route behavior is unchanged.

For GitHub Copilot's `gemini-*` Chat models, Vekil adds `"items": {}` to
function-tool array schemas that omit `items`. This also applies to requests
translated from Anthropic Messages. The array rewrite preserves surrounding
JSON bytes, including `prefixItems`. For a simple closed 2020-12 tuple, Vekil
preserves the upper length bound with `maxItems`.
Vekil passes through schema-valued `unevaluatedItems` constraints and array
constraints that depend on annotations from composition or references. If
Copilot returns HTTP 400 for such a request, the proxy logs the number of
affected tool schemas and the upstream request ID.

Vekil resolves the public model once and chooses its native backend:

1. use native `/responses` when a discovered GitHub Copilot catalog entry with vendor `Microsoft` or `Experimental` explicitly advertises `/responses` (matching VS Code Copilot Chat for models such as `mai-code-2` that list both endpoints while serving only `/responses`);
2. otherwise use native `/chat/completions` when the provider and model allow it;
3. otherwise use native `/responses` and convert the request and result through the Chat-over-Responses adapter;
4. reject the request locally when neither native endpoint is allowed.

Provider policy plus the selected model's or explicit route's native endpoint allowlist control this choice. A `/responses`-only model is served through the adapter rather than probed at an unsupported Chat path; Vekil fails locally with `400` only when neither native endpoint is allowed. Explicit route targets remain ordered and bounded by the route's target-attempt and upstream-send budgets.

A native Chat request remains near-zero-copy. Successful non-streaming responses are conservatively normalized to strict OpenAI Chat Completions shape when upstreams omit required compatibility fields: missing `object` becomes `"chat.completion"`, missing `created`/`id`/`usage` are filled, requested `model` is used when absent, and choice `message`/`index`/`finish_reason` gaps are repaired while vendor-specific metadata is preserved. Streaming chunks are similarly repaired only for missing envelope fields such as `object: "chat.completion.chunk"`, `id`, `created`, `model`, `choices[].index`, and `choices[].delta`. Legacy raw Chat routes preserve a nonempty upstream `model`; explicit routes replace physical model/deployment values with the route public ID in supported JSON and SSE responses. When tools are present, Vekil injects `parallel_tool_calls: true`, may force upstream streaming for reliable parallel calls, and aggregates back to non-streaming JSON when the client did not request a stream. For a Google model resolved directly from its provider catalog, image parts beyond the declared limit are replaced, oldest first, by a text placeholder; see [Provider Routing](provider-routing.md).

A Responses-backed request is not passthrough. Vekil validates the supported Chat request shape, converts it to Responses input, converts the result to one canonical Chat choice, and rejects unsupported fields rather than silently dropping them. Direct `/v1/responses` behavior is separate; the adapter does not invoke the public Responses handler, compaction shims, or websocket bridge.

Streamed traffic records terminal usage when the selected backend provides it. On native Chat, Vekil may inject `stream_options.include_usage` when the client omitted it; that proxy-injected usage chunk is consumed internally and not forwarded to a client that did not request it. Responses streams use their terminal usage data directly. A client-supplied `stream_options.include_usage` is honored.

If an upstream rejects a request with HTTP 400 after Vekil added `stream_options`, Vekil can retry once without the injected field. It skips this retry when a structured error identifies a prompt limit or another recognized parameter. An ambiguous rejection still allows the compatibility retry.

When Vekil translates or aggregates a native Chat stream, a malformed Chat data chunk fails the response. Choice indices must be non-negative integers. A single choice can omit its index and defaults to zero. Text, refusal and reasoning deltas accept strings or null. Usage-only chunks can carry an empty choices array. A committed translation reports the error in the stream. Blank keepalives and valid JSON objects with extra fields remain supported. Each decoded SSE event is limited to 8 MiB.

Native Chat preserves reasoning-token details and `copilot_usage` through
forced-stream aggregation.
Accounting-only chunks remain observable even when a proxy-injected standard usage
chunk is hidden. Accounting progress prevents unsafe target failover.
Numeric accounting is included in request summaries and full-task statistics;
policy responses retain their existing public-model redaction.

### Responses-backed Chat request subset

The following matrix applies only when the selected model is executed through native `/responses`. Native Chat providers retain their existing near-zero-copy behavior, including vendor extensions.

| Behavior | Chat fields |
|---|---|
| **Mapped** | `model`, `messages`, `stream`, `temperature`, `top_p`, `max_tokens`, `max_completion_tokens`, function `tools`, `tool_choice`, `parallel_tool_calls`, `response_format`, `reasoning_effort`, `verbosity`, `metadata`, `store`, `user`, `prompt_cache_key`, `safety_identifier` |
| **Local only** | `stream_options.include_usage` |
| **Conditionally accepted** | `stop` only when omitted, `null`, `""`, or `[]`; `n` only when omitted, `null`, or `1` |
| **Rejected** | `service_tier`; non-empty `stop`; `n` other than `1`; penalties including `frequency_penalty` and `presence_penalty`; `seed`; `logit_bias`; `logprobs` and `top_logprobs`; `audio`; `modalities`; `prediction`; legacy `functions`; non-function/hosted/custom tools; `messages[].name`; unknown top-level fields |

Additional rules:

- `model` is required and `messages` must be a non-empty array.
- `max_tokens` and `max_completion_tokens` both map to `max_output_tokens`; if both are present they must be equal.
- Responses-backed routes reject output limits below 16 locally rather than exceeding the client's limit. The only exception is the Claude Code model check on `POST /v1/messages`: a non-streaming `claude-cli/` request with `max_tokens: 1`, one user message containing a single ephemeral-cache `Hi` text block, and no system prompt, tools, or generation controls. Vekil requests 16 tokens for that probe only on Responses steps, including policy and Fusion routes. Native Chat steps keep the original limit.
- Native Chat routes retain non-streaming `max_tokens: 0` prewarm requests when thinking is disabled; Vekil returns empty content with `stop_reason: "max_tokens"`, and rejects zero-token requests that enable streaming or thinking.
- `response_format` accepts `text`, `json_object`, and `json_schema`. A `json_schema` without `strict`, or with `strict: null`, is sent with `strict: false`, like function tools: some native Responses backends treat an omitted `strict` as `true`, which rejects schemas with optional properties. An explicit `strict: true` is preserved. This also covers schemas translated from Anthropic `output_config.format` and Gemini `responseSchema`.
- `tool_choice` accepts `none`, `auto`, `required`, or a declared named function.
- Message content supports text and ordered content parts. HTTP(S) images and base64 image data URLs are accepted only in user messages.
- Only function tools are supported. Hosted Responses tools such as web search, computer use, code execution, image generation, and other non-function tool types are not available through Chat compatibility.
- Vekil does not implement local stop matching in this release. Non-empty `stop` fails with `400 invalid_request_error`, `param: "stop"`. An explicit `drop_stop_sequences: true` Chat policy removes it before Responses conversion, including translated Anthropic `stop_sequences`; direct `/responses` requests are unaffected.
- Unknown top-level fields and explicitly unsupported subset fields fail with `400 invalid_request_error` and the relevant field in `error.param`.
- When Chat `store` is omitted or `null`, Vekil sends `store: false` so routing through Responses preserves Chat's non-storage default. An explicit `store: true` is preserved.
- Vekil internally requests `reasoning.encrypted_content` so storage-disabled reasoning/tool turns remain statelessly replayable; this internal include is not a public Chat field.
- A provider policy may remove an otherwise mapped sampling field when that native Responses backend does not accept it; for example, the OpenAI Codex provider removes `temperature` and `top_p`.

### Responses-backed tool continuation

Function calls returned in new responses use one of three minted shapes:

```text
call_vekil_v1_<15-character-nonce>_<upstream-call-id>_<4-character-checksum>  # self-describing; total length never exceeds 64
call_vekil_v2_<15-character-nonce>_<22-character-base64url>_<4-character-checksum>  # compact self-describing form for call_<32 lowercase hex> upstream IDs
call_vekil_<22-character-base64url>                                        # opaque fallback when the upstream ID cannot be embedded
```

Clients must return either ID unchanged and must not construct, edit, or parse it. The versioned
shapes deliberately embed the upstream `call_id`. Its per-group nonce prevents an upstream ID reused
after restart or eviction from matching a newer replay group. The checksum distinguishes
Vekil-minted replay IDs from plausible native IDs; it is not an authorization key. The opaque shape
carries no mapping. An Anthropic reasoning carrier contains encrypted reasoning, ordering
placeholders, and public call bindings, but no separate provider call ID.

Restoring hidden Responses output requires that replay state or a valid reasoning carrier. **The
carrier is a client obligation, not just the ID.** On `/v1/messages`, reasoning rides in the
`signature` of an assistant `thinking` block whose text is empty. Return assistant `thinking` blocks
in history unchanged, signature included. A direct-route continuation can use a valid carrier after
the replay store is lost to restore hidden reasoning. A self-describing ID also restores the original
upstream call mapping; an opaque ID rebuilds the function call and output under the same proxy ID. If
the client drops or rewrites the carrier, Anthropic ingress and its count-token probe may instead
rebuild only the visible transcript. That loses reasoning continuity but still uses the original
upstream mapping when the ID is self-describing. Carrier signatures are cumulatively capped at 2 MiB
of the client's replayed wire bytes; once the budget is full, or the next complete carrier would
cross it, Vekil emits no new carrier and later state loss uses the visible-transcript fallback.

Replay IDs that reach a direct-route model whose route or provider catalog offers no `/responses`
backend, such as after a session switches from a Responses-backed model to a Chat-only one, cannot be
restored by Vekil there. Anthropic ingress and its count-token probe then continue on native
`/chat/completions` with the IDs unchanged and without the hidden reasoning, and log the
continuation. A Vekil-compatible bridge behind such a route restores only the IDs it minted itself
and refuses others with `responses_replay_state_missing`. A model missing from a dynamic provider's
catalog, for example while the catalog cannot be fetched, is not known to be Chat-only and never
takes this continuation.

`/v1/chat/completions` and `/v1/responses` do not opt into either fallback. When the replay state is
unavailable they return `responses_replay_state_missing`; `/v1/chat/completions` returns it for a
direct-route model with no `/responses` backend too, while `/v1/responses` rejects such a model as
not supporting `/responses` before any replay lookup. A **policy profile** also fails on every surface
once the originating process is gone, including `/v1/messages`: its tier is recovered from a carrier
tag keyed per process, so after a restart or on another replica the planner cannot select the
original tier. A policy profile whose tiers have no `/responses` backend rejects replay IDs as
unsupported continuations, except that an `off` or `observe` single-target baseline forwards them
unchanged to a downstream Chat bridge (see [policy routing](policy-routing.md)). Carrier-backed
restoration, visible-transcript degradation, and the logged native-Chat continuation are therefore
direct-route Anthropic behaviors.

Responses-backed streams expose function calls in validated terminal output order,
with dense Chat indexes in that order. Numeric sequence discontinuities and
item-announcement arrival order do not reorder the published replay projection.

For a parallel call group, the assistant `tool_calls` projection must remain complete and in its original order. A complete set of tool-result messages may arrive in any order. If only a non-empty subset of results is available, Vekil replays only the matching prior function calls plus their outputs; this partial projection is required because the verified Responses backend rejected a complete parallel call group paired with only partial outputs. The missing calls may consequently be reissued by the model.

Replay state has an absolute one-hour lifetime and is bounded to 2,048 groups, 2 MiB per group, 64 MiB total, 256 output items per group, and 128 calls per group, with LRU eviction under group/byte pressure. It is memory-only and is lost on restart. On the surfaces that do not opt into degradation -- `/v1/chat/completions` and `/v1/responses` -- an expired, evicted, forged, cross-route, or post-restart `call_vekil_...` ID, or one sent on `/v1/chat/completions` to a direct-route model with no `/responses` backend, fails locally with:

```text
HTTP 400
error.type = invalid_request_error
error.code = responses_replay_state_missing
error.param = messages
error.message = Responses-backed tool state is no longer available; restart the assistant tool-call turn.
```

The client should restart that assistant tool-call turn rather than attempting to reconstruct hidden replay state.

## Responses Compatibility Endpoints

Schema-v2 policy public IDs are accepted by bounded stateless `POST /v1/responses` compatibility. It requires `store: false` or omitted, rejects `previous_response_id`, accepts text, bounded `text.format` (`text`, `json_object`, or `json_schema`) structured output, and function/namespace-child tools, converts the request to canonical Chat for policy planning, and converts the aggregated Chat result back to Responses JSON/SSE. Completed terminal output must honor required or forced `tool_choice` constraints. Hosted/custom tools, images, the websocket bridge, compact, memory summarization, and native Responses terminal selection remain unsupported for policy IDs. Existing direct Responses behavior is unchanged.

Opted-in Chat-only models (`--responses-over-chat-models`) are accepted on HTTP `POST /v1/responses` through the [Responses-over-Chat](responses.md#responses-compatibility-over-a-native-chat-model-responses-over-chat) adapter: full-history, `store: false`, text and function/namespace-child tools, with incremental SSE. Their native `supported_endpoints` metadata is unchanged, and models with native Responses support keep the native path.

Supported OpenAI/Codex-style routes:

- `POST /v1/responses` — near zero-copy Responses passthrough with proxy-owned compaction item expansion.
- `GET /v1/responses` — optional Codex-style websocket bridge when `--responses-ws-enabled` or `RESPONSES_WS_ENABLED=true` is set.
- `POST /v1/responses/compact` — compatibility shim that rewrites compact requests into upstream `/responses` calls and returns a proxy-owned opaque compaction item.
- `POST /v1/memories/trace_summarize` — compatibility shim for trace and memory summaries.

Responses requests are routed by public `model` ID. A version-2 `priority_failover` route may switch among equivalent targets in that same public route only while replay is definitely safe and no provider-bound state or downstream commitment prevents it. Legacy unsupported-model compatibility fallback remains distinct, stays within the selected provider/target, and never becomes configured cross-route or cross-provider fallback. For Responses-only Azure deployments, `POST /v1/responses` remains the canonical native inference path even when Chat-compatible surfaces are available through translation.

See [OpenAI Responses Compatibility](responses.md) for compaction, oversized replay, transient streaming failure, websocket semantics, and the separation between native Responses and Chat-over-Responses compatibility. See [Responses WebSocket Bridge](responses-websocket.md) for websocket tuning flags.

## `POST /v1/decisions`

A passthrough for OpenAI Decisions requests (`input` plus `questions`, answered with `answers` and `usage`). Vekil forwards the request and response bodies unchanged, except that a transient upstream failure such as a `503` that persists through Vekil's retries comes back as Vekil's standard upstream error, as on Chat and Responses, with the upstream status, error message, and `Retry-After`. A request is accepted only when the `GET /v1/models` catalog lists its `model` with `/v1/decisions` in `supported_endpoints`; other models are rejected with `400` before the request is forwarded. A model served by an `openai-compatible` provider is also rejected with `400`, even when that provider's catalog lists `/v1/decisions`, because that provider type routes only Chat Completions and Responses. The `model` key must be spelled exactly; a case variant such as `Model` is rejected, so the checked model is the one upstream receives. For example, GitHub Copilot serves `gpt-6-luna-decisions` on `/v1/decisions`. The endpoint is non-streaming, shares Copilot's rate-limit cooldowns with Chat, Messages, and Responses (see [Troubleshooting](troubleshooting.md#429-upstream-rate-limit)), is counted in traffic dashboard totals with the reported `input_tokens` and `output_tokens`, and does not accept policy public IDs or explicit schema-v2 routes.

## `POST /mcp/web-search`

A stateless, single-tool MCP server (Streamable HTTP with JSON responses) whose only tool, `web_search`, is backed by the `web_search` tool on GitHub's hosted MCP server (`https://api.githubcopilot.com/mcp/`). It exists only while Vekil uses a Copilot provider and returns `404` otherwise. Vekil calls GitHub with the Copilot provider's GitHub credential; clients authenticate to Vekil like any other route and never receive that credential. `GET` returns `405` because the server sends no unsolicited messages. Requests that carry an `Origin` header, which browsers always send, are rejected with `403` so web pages cannot spend the user's search.

- `tools/list` offers `web_search` only while GitHub's server offers it to that credential; plan or organization policy can withhold it. Vekil remembers a positive answer for up to 10 minutes per GitHub credential, so the tool can stay listed that long after GitHub stops offering it; calls still go to GitHub, and a failed call makes the next `tools/list` ask again.
- `tools/call` forwards only the `query` argument and returns GitHub's result unchanged: a search agent's Bing-grounded answer with cited sources, not page text. Upstream failures become tool results with `isError: true`; any other tool name is rejected.

GitHub does not document this tool, so treat it as best-effort. Calls are not counted in traffic dashboard totals. `vekil launch claude` registers this endpoint automatically; see [Agent launchers](agent-launchers.md#claude-code).

## `GET /healthz`

Returns `{"status":"ok"}` as soon as the HTTP listener is serving. This endpoint reports process liveness and does not wait for provider authentication.

## `GET /readyz`

Validates compiled configuration, required startup authentication/catalog initialization, admission state, policy classifier preflight where required, and shutdown state. On success it returns `{"status":"ready"}`. On failure it returns `503` with `{"status":"not_ready","error":"..."}`. Transient failure of one terminal route target does not by itself make the whole process unready. An effective policy `enforce` profile must pass live classifier preflight before startup/readiness completes; an effective `observe` profile that fails preflight is kept off and reports a readiness/configuration diagnostic.

## Traffic Dashboard Endpoints

- `GET /dashboard` — live, browser-based traffic dashboard served from the proxy (available wherever the proxy runs).
- `GET /stats.json` — in-memory traffic snapshot (client-request totals, latency percentiles, per-second series, by-model/provider/agent/route/target breakdowns, physical upstream attempts, target switches, state-binding counters, legacy upstream retries, policy eligibility/admission/decision/classifier metrics, the latest Copilot quota snapshots, and a recent-requests log) polled by the dashboard.
- `POST /dashboard/insight` — optional AI-generated traffic summary. Active only when `insight_model` is set in providers config; single-flight with a cooldown; fails open. The insight model may be native Chat or native Responses as long as Vekil can serve it through Chat compatibility.

These endpoints are unauthenticated like `/healthz` and are excluded from their own stats. See [Traffic Dashboard](dashboard.md) for the payload shape, agent classification, AI insights, and access/security notes.
