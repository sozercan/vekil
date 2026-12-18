# Gemini Compatibility

Gemini endpoints are implemented as a translation layer, not zero-copy passthrough. Requests are translated to canonical OpenAI Chat Completions, resolved through the route that owns the selected public model, executed through native `/chat/completions` or native `/responses`, and translated back into Gemini responses. Native Chat is preferred when both native endpoints are available, except for discovered GitHub Copilot `Microsoft`/`Experimental` catalog entries that advertise `/responses`.

Schema-v2 policy profile IDs are unsupported on Gemini `generateContent`, `streamGenerateContent`, and `countTokens` routes in v1. Policy selection is entered by supported canonical-Chat ingress (OpenAI Chat, translated Anthropic, and bounded stateless Responses), but not by Gemini; use a direct public model/route ID for Gemini. Existing direct Gemini translation and failover behavior below is unchanged.

## Model routes and failover

For a schema-version-2 explicit route, Gemini `generateContent`, `streamGenerateContent`, and `countTokens` submit one canonical Chat operation. Translation and opt-in tool optimization run once on an immutable logical request; backend selection, target-specific model rewrite, URL construction, wire policy, and authentication stay behind the Chat execution and route-executor seams. Gemini routing and catalog identity remain the requested public ID; Vekil does not expose a physical deployment name in the Gemini response payload.

Generation responses preserve bounded request IDs, quota and rate-limit telemetry, and retry headers through JSON, streaming, and forced aggregation. After failover, these headers describe the selected response or provider error. Credential headers, cookies, oversized values, and ambiguous repeated values are excluded.

`primary_only` uses the first configured target. `priority_failover` can select the next equivalent target only before request delivery or semantic progress is ambiguous and before any Gemini response is committed. Native Chat attempts can switch after prewrite transport failures or adapter-certified `429`/overload rejections. Responses-backed attempts may also switch after an adapter-certified pre-output terminal admission failure that proves no semantic or tool execution occurred. This is not cross-model fallback, and one route cannot mix a native-Anthropic target with an OpenAI-translated target.

Commitment rules are surface-specific:

- A non-streaming `generateContent` may switch targets only before an upstream response or semantic/tool progress makes replay unsafe.
- When a non-streaming Gemini request is force-streamed upstream for tool reliability, observed text or tool-call progress makes a later aggregation failure ambiguous even though the downstream response is still silent; Vekil does not start a second generation.
- `streamGenerateContent` holds only a nonsemantic upstream prefix, bounded by `750 ms` and `64 KiB`, before committing Gemini SSE headers/frames. An adapter-certified admission failure inside that window may use the next target. Text, reasoning, tool activity, usage/accounting output, unknown/malformed events, either precommit bound, or a client write permanently disables target failover. Postcommit failures remain Gemini error frames on the already-committed HTTP `200`.
- Each dispatched upstream `countTokens` probe is subject to the explicit route's target/send limits. A cache hit or dependency-free local estimate does not create an upstream attempt.

The running binary validates supported provider/native-endpoint/surface/mode combinations at configuration time. Unsupported explicit-route combinations are rejected rather than silently downgraded. See [Provider Routing](provider-routing.md#supported-route-surfaces) for the current matrix and [Architecture](architecture.md#attempt-execution-and-replay-safety) for the shared safety gate.

## Responses-native model restrictions

The Gemini decoder and translation rules below run first. If the selected model is Responses-native, the resulting Chat request must also fit the strict [Responses-backed Chat subset](api.md#responses-backed-chat-request-subset). Notable Gemini consequences are:

- text, supported image `inlineData`, function declarations/calls/responses, `temperature`, `topP`, `maxOutputTokens`, structured text output, and function-calling modes map through the adapter;
- non-empty `generationConfig.stopSequences` is rejected because Vekil does not implement local stop matching;
- `generationConfig.presencePenalty`, `frequencyPenalty`, and `seed` are rejected on this route;
- only function tools are supported; the Gemini built-in tools listed under accepted-but-ignored are dropped before this path is reached; and
- unknown or unsupported translated fields fail explicitly rather than being dropped.

These extra restrictions do not apply to a model served through native Chat. Native endpoint metadata also remains unchanged: a model can report only `/responses` in `/v1/models` while serving these Gemini compatibility routes through translation.

## `POST /v1beta/models/{model}:generateContent`, `POST /v1/models/{model}:generateContent`, and `POST /models/{model}:generateContent` (Gemini)

The proxy accepts all three Gemini route prefixes: `/v1beta/models/{model}:...`, `/v1/models/{model}:...`, and `/models/{model}:...`.

The decoder accepts both standard Gemini camelCase fields and LiteLLM-style snake_case aliases such as `system_instruction`, `function_declarations`, `inline_data`, `max_output_tokens`, and `response_json_schema`.

Supported subset:

- `contents[].role`; omitted or empty roles default to `user`, while explicit roles must be `user` or `model`
- `systemInstruction.parts[].text`
- `contents[].parts[].text`
- `contents[].parts[].inlineData`: `image/*` translates to an OpenAI `image_url` data URL; non-image `inlineData` (such as `video/*`, `audio/*`, or `application/pdf`) degrades to a text omission placeholder
- `contents[].parts[].fileData`: `image/*` with an `http://` or `https://` `fileUri` translates to an OpenAI `image_url`; other URIs or non-image MIME types degrade to a text omission placeholder
- `contents[].parts[].executableCode` and `contents[].parts[].codeExecutionResult`: rendered as text blocks in conversation history
- `contents[].parts[].functionCall`
- `contents[].parts[].functionResponse`, in `user` or `model` contents (some clients, such as Antigravity, send tool results under `model`); each must match a prior `functionCall`. Results are grouped directly after the assistant turn that issued their calls, so text interleaved between results follows them. Optional `functionResponse.parts` may carry `text`, `inlineData`, and `fileData`: text is appended to the `tool` message, `image/*` `inlineData` and `http(s)://` `image/*` `fileData` are lowered to numbered placeholder slots in the `tool` message plus follow-up `user` image attachments emitted after the contiguous tool-result run, and non-image `inlineData` or non-image/non-HTTP `fileData` is replaced with a text omission placeholder in the `tool` message so tool outputs do not fail the turn
- `tools[].functionDeclarations` with `parameters` or `parametersJsonSchema`; Gemini `Schema` values in `parameters` are converted to JSON Schema by lowercasing OpenAPI types such as `OBJECT`, turning string-encoded integer bounds such as `"minLength": "1"` into numbers, and expressing `nullable: true` as a `null` type, enum value, or `anyOf` branch, while `parametersJsonSchema` is forwarded unchanged
- `tools[].googleSearch` and `tools[].googleSearchRetrieval` when a Copilot provider is configured: Vekil injects an internal web-search function tool, executes up to 3 bounded search rounds against GitHub Copilot's MCP `web_search` backend, and returns the grounded answer with `groundingMetadata.webSearchQueries` (without exposing the internal tool call). On `streamGenerateContent`, text the model streams before requesting a search stays on the same SSE stream, and the grounded answer follows it. A later round that fails is reported as a Gemini error frame. When no Copilot provider is configured, these tools return `501 UNIMPLEMENTED`
- `tools[].urlContext` with any provider: on `generateContent` and `streamGenerateContent`, Vekil fetches up to 20 `http(s)` URLs found in non-thought `user` text parts (the newest when there are more, without credentials or fragments, up to 8 KiB each) and adds one `user` message with the page text after the system instruction. The upstream model never chooses what to fetch. Fetches connect only to public unicast addresses, checked on every connection including redirects; IPv6 must be in global unicast `2000::/3`, and private, loopback, link-local, carrier-grade NAT, documentation, benchmarking, reserved `240.0.0.0/4`, the Azure WireServer address `168.63.129.16`, IPv6 transition and IETF protocol ranges, and zoned IPv6 addresses are refused, and environment HTTP proxies are not used. Each fetch is limited to 15 seconds, 5 redirects, 4 MiB of body, and 64 KiB of extracted text, with 256 KiB of text per request, failure reasons included; bodies are decoded from a declared charset or BOM, or from a detected charset when they are not valid UTF-8, HTML is reduced to text with tab-separated table cells (extraction stops, marked truncated, past 256 nested skipped regions such as `nav` or `script`), other `text/*`, JSON, and XML responses are used as-is, responses without a `Content-Type` are sniffed, and other content types (such as PDFs and images) are reported as failures. Successful fetches are cached in process for 10 minutes. The first candidate carries `urlContextMetadata.urlMetadata[]` with `URL_RETRIEVAL_STATUS_SUCCESS` or `URL_RETRIEVAL_STATUS_ERROR` per URL. `countTokens` does not fetch, so its count excludes retrieved page text
- `toolConfig.functionCallingConfig`
- `generationConfig.temperature`, `topP`, `maxOutputTokens`, `stopSequences`
- `generationConfig.mediaResolution` (`MEDIA_RESOLUTION_LOW` → `low`, `MEDIA_RESOLUTION_MEDIUM` → `auto`, `MEDIA_RESOLUTION_HIGH` → `high` on translated `image_url.detail`; `MEDIA_RESOLUTION_UNSPECIFIED` is a no-op)
- `generationConfig.thinkingConfig.thinkingLevel` (`MINIMAL`/`LOW` → `low`, `MEDIUM` → `medium`, `HIGH` → `high`) and numeric `thinkingBudget` fallback (`1..1024` → `low`, `1025..8192` → `medium`, `>8192` → `high`; `<= 0` omitted) mapped to `reasoning_effort`
- `generationConfig.responseMimeType`, `responseSchema`, `responseJsonSchema`
- `generationConfig.presencePenalty`, `frequencyPenalty`, `seed`

Accepted but ignored because upstream has no equivalent:

- `labels`, a string-to-string metadata map that Antigravity CLI sends; it is not forwarded upstream
- `safetySettings`
- `generationConfig.topK`
- `generationConfig.thinkingConfig.includeThoughts`
- `generationConfig.responseModalities` when limited to `TEXT` / `MODALITY_UNSPECIFIED`
- `generationConfig.responseLogprobs: false`
- Gemini built-in tools `codeExecution`, `googleMaps`, `computerUse`, and `enterpriseWebSearch`: each is dropped, `functionDeclarations` in the same or other `tools[]` entries are still forwarded, and `generateContent` / `streamGenerateContent` log one warning per request with `dropped_tools` and `forwarded_tools`. The model answers without the dropped capability, and the response does not report the drop. `toolConfig.functionCallingConfig` still requires at least one function declaration

Explicit `501 UNIMPLEMENTED` cases include:

- `generationConfig.candidateCount != 1`
- `generationConfig.responseModalities` containing non-text modalities (such as `AUDIO` or `IMAGE`)
- `generationConfig.speechConfig`
- `generationConfig.imageConfig`
- `generationConfig.responseLogprobs: true`
- `generationConfig.logprobs`
- `cachedContent`
- `tools[].googleSearch` and `tools[].googleSearchRetrieval` when no Copilot provider is configured

Validation failures (`400 INVALID_ARGUMENT`) include path/body model mismatches, explicit content roles other than `user` or `model`, malformed content parts, invalid function-call history, unmatched `functionResponse` parts, and `functionResponse` parts that answer a call from an earlier tool-call batch after a newer batch has started (for example `call A, call B, response A, call C, response B`), which cannot be represented as valid Chat Completions history.

`functionResponse.response` objects retain their JSON structure when translated for generic Gemini clients. For Gemini CLI requests, an exact one-field `{"output":"<text>"}` response is unwrapped to the text value; responses with metadata or non-string `output` values remain structured JSON.

## `GET /v1beta/models`, `GET /v1beta/models/{model}`, `GET /models`, and `GET /models/{model}` (Gemini)

The proxy exposes Gemini-format model discovery endpoints backed by its canonical `/v1/models` catalog (leaving `GET /v1/models` unchanged in OpenAI format). List responses return `{"models": [...]}` with `models/`-prefixed names and `supportedGenerationMethods` (`generateContent`, `streamGenerateContent`, `countTokens`). Individual lookups match with or without the `models/` prefix and return `404 NOT_FOUND` when unknown.

## `POST /v1beta/models/{model}:streamGenerateContent`, `POST /v1/models/{model}:streamGenerateContent`, and `POST /models/{model}:streamGenerateContent` (Gemini)

`streamGenerateContent` uses the same request body, translation rules, and validation behavior as `generateContent`, but returns data-only SSE frames instead of a single JSON response.

Streaming behavior:

- each SSE `data:` frame contains a partial Gemini `GenerateContentResponse` payload
- upstream reasoning deltas (`reasoning_content` / `reasoning_text`) are emitted as Gemini `candidates[].content.parts[]` with `thought: true`
- HTTP `200` and the SSE headers are flushed as soon as the upstream stream is accepted, before any output, so clients with a response-header timeout don't time out while the model reasons or a tool call is buffered
- text deltas are emitted as Gemini `candidates[].content.parts[].text` parts
- tool calls are buffered across the upstream turn and emitted as Gemini `functionCall` parts in numeric index order when the turn completes
- sparse upstream tool-call indices are ordered by their actual numeric keys without scanning missing indices; negative indices are rejected as malformed upstream data
- blank SSE keepalive frames (`\n\n`) are emitted during extended silent stalls without using SSE comment lines
- a final frame can include Gemini `finishReason` and `usageMetadata` (including `cachedContentTokenCount` and `thoughtsTokenCount` when reported upstream)

Gemini translation preserves large integer IDs in JSON tool arguments and results. In both generation modes, blank arguments on a completed function call mean an empty object. If the upstream stops for `length` or `content_filter`, Vekil omits calls with blank or truncated arguments and preserves the text, complete calls and reported usage. The finish reason is `MAX_TOKENS` or `SAFETY`, respectively.

A missing function name, malformed JSON outside that interruption case or a non-object argument (including `null`) fails the call with HTTP `502` before commitment or a Gemini error frame with code `502` after commitment.

After the SSE response has committed HTTP `200`, an upstream rate-limit frame is translated to a Gemini error frame with code `429` and status `RESOURCE_EXHAUSTED`; overload is translated to code `503` and status `UNAVAILABLE`. A truncated stream that ends before `[DONE]` produces code `502` and status `UNAVAILABLE`. The outer HTTP status remains the already-committed `200` in all three cases. When a non-streaming `generateContent` request is force-streamed upstream for tool-call reliability, the same failures are returned before the client response commits, so the HTTP status is respectively `429`, `503`, or `502`.

Use `curl -N` or another SSE-capable client so streamed frames are not buffered locally.

## `POST /v1beta/models/{model}:countTokens`, `POST /v1/models/{model}:countTokens`, and `POST /models/{model}:countTokens` (Gemini)

`countTokens` uses the same accepted route prefixes, omitted-role default, and content validation as the other Gemini compatibility routes. It normalizes the Gemini request into the same canonical Chat prompt/tool payload used by `generateContent`, performs a minimal non-streaming probe through the selected native backend (`/chat/completions` or `/responses`), and returns `usage.prompt_tokens` as Gemini `totalTokens`. Native Chat uses a one-output-token probe; Responses-backed counting uses the upstream minimum of 16 output tokens, strips probe-only sampling controls, consumes usage only, and never publishes replay state from the discarded completion. Normalized successful requests are cached for 60 seconds; expired entries are pruned globally and the cache is capped at 1,024 request hashes with deterministic oldest-entry eviction. If the probe hits a transient transport error, 429, 5xx, or a 200 response with missing usage, the proxy returns a dependency-free local token estimate instead of failing the counting request. It still surfaces permanent client/configuration failures such as 400, 401, and 403 without estimating.

### Function calling modes

Gemini `functionCallingConfig.mode: "NONE"` is translated to OpenAI `tool_choice: "none"`. For non-streaming `generateContent` requests, this lets the proxy use a non-streaming upstream request even when tool declarations are present, because the selected mode forbids tool calls.

Gemini `functionCallingConfig.mode: "VALIDATED"` is accepted and translated to OpenAI `tool_choice: "auto"`. OpenAI Chat Completions has no equivalent schema-validation-guarantee tier, so this is a lossy compatibility mapping: the model may decide whether to call a tool, but any Gemini-specific validation guarantee is not preserved by the OpenAI-shaped upstream request.
