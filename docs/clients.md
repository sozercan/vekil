# Client Usage Examples

These examples all target the same local proxy. Replace model IDs with public IDs from `/v1/models` in your deployment; client setup does not need to change when a model is backed by GitHub Copilot, Azure OpenAI, OpenAI Codex, or a generic compatible provider.

## Schema-v2 policy profile IDs

A semantic policy profile such as `coding-economy` is a narrower public model contract than a direct model ID. It accepts text/function-tool OpenAI Chat, translated Anthropic Messages and count-token probes, and bounded stateless OpenAI Responses—including structured text output—for Responses-only agents such as Codex. It is not accepted by Gemini routes (including Antigravity CLI), the Responses websocket bridge, compact/memory endpoints, images, hosted/custom tools, or stateful `previous_response_id` requests. Policy destinations may use native Chat or bounded Responses-backed Chat. `call_vekil_*` continuations are still best served by the process that owns their replay state: reasoning continuity lives there, and so does policy-tier pinning, whose route tag is keyed per process. For a policy profile that affinity is a requirement, not a preference, and on every surface: the tier is recovered from a carrier tag keyed per process, so on a replica holding none of that state no tier can be selected and the request fails with `responses_replay_state_missing` — in the planner, before Anthropic ingress could fall back. The ID-only rebuild that does survive a replica is a direct-model-route behaviour over Anthropic Messages, not a policy one. Policy continuations need sticky routing to the owning replica. Direct in-process Copilot targets satisfy the affinity requirement; an external downstream bridge, whose continuation IDs are opaque to Vekil and carry nothing, still requires a single instance or sticky ingress to the owning replica.

Chat clients and the supported translated agent surfaces may request a policy profile. The returned Chat JSON/SSE model identity remains the policy public ID; internal lightweight/powerful provider and route IDs are not a client contract. Exposed direct terminal routes and other public models remain independently requestable, so use `exposure: internal` when bypass must not be offered.

```bash
curl http://localhost:1337/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{
    "model": "coding-economy",
    "messages": [{"role": "user", "content": "Review this function"}]
  }'
```

The profile follows its YAML `mode` by default. `--policy-routing` / `POLICY_ROUTING_MODE` can explicitly lower every profile to `off` or `observe` for rollout and rollback. See [Semantic Policy Routing](policy-routing.md) before enabling observe or enforce.

## Responses-native models on Chat-compatible clients

A model whose native catalog endpoint is only `/responses` can still serve OpenAI Chat Completions, Claude Code through Anthropic Messages, and Gemini-compatible generation through Vekil's Chat-over-Responses adapter. Native Chat is preferred when a model supports both, except for discovered GitHub Copilot catalog models under vendor `Microsoft` or `Experimental` that explicitly advertise `/responses` (such as `mai-code-2`), which prefer `/responses` and lose native-Chat-only extensions such as Anthropic `cache_control` breakpoint forwarding. The model catalog intentionally remains native, so a Responses-backed model can continue to show only `/responses` in `supported_endpoints`; this does not mean the documented Vekil compatibility routes are unavailable.

The adapter is strict. It supports the mapped Chat field subset in [API Reference](api.md#responses-backed-chat-request-subset), rejects unknown fields instead of dropping them, does not emulate non-empty stop sequences, and accepts only function tools. Hosted tools such as web search, computer use, code execution, and image generation are not supported through Chat compatibility. Direct `/v1/responses` clients remain on the native path.

Tool continuations use one of three minted ID shapes, including Anthropic `tool_use.id` and Gemini `functionCall.id`: `call_vekil_v1_<15-character-nonce>_<upstream-call-id>_<4-character-checksum>`, a self-describing form whose total length never exceeds 64 characters; `call_vekil_v2_<15-character-nonce>_<22-character-base64url>_<4-character-checksum>`, the compact self-describing form for `call_<32 lowercase hex>` upstream IDs that are too long for `v1`; or `call_vekil_<22-character-base64url>`, the opaque fallback when the upstream ID cannot be embedded. The versioned forms expose the upstream provider's call ID. Its checksum distinguishes Vekil-minted IDs from plausible native IDs but is not an authorization key. Return either ID unchanged, and do not construct, edit, or parse it.

Preserve the complete assistant tool-call list in its original order; tool-result messages for a complete parallel group may be returned in any order. When only a non-empty subset of results is available, Vekil replays only the matching calls because the verified upstream rejected a complete call group paired with partial outputs; missing calls may be reissued.

Replay state is byte-bounded, process-local, and expires one hour after the tool-call response. It is lost on restart. If a continuation receives `responses_replay_state_missing`, restart that assistant tool-call turn rather than inventing or editing the call ID. Anthropic clients such as Claude Code can switch a session to a direct model ID without a `/responses` backend; the continuation keeps the IDs on native Chat, where Vekil cannot restore the earlier hidden reasoning.

Claude Code and Gemini `countTokens` calls also use the selected model's native backend. Anthropic counting requires reported upstream usage; Gemini counting retains its existing cache and can use a local estimate for transient failures or missing usage.

## Claude Code

Use [`vekil launch claude`](agent-launchers.md) to start an ephemeral proxy and Claude Code together, or configure an already-running proxy manually:

```bash
env ANTHROPIC_BASE_URL=http://localhost:1337 \
  ANTHROPIC_API_KEY=dummy \
  claude --model claude-sonnet-5 --print --output-format text "Reply with exactly PROXY_OK"
```

Name Copilot models with a dotted version in Anthropic's hyphenated spelling, for example `claude-opus-5-5` for `claude-opus-5.5`, including in `ANTHROPIC_DEFAULT_*_MODEL` overrides. Vekil's Messages endpoint resolves the alias to the same model. Claude Code shapes requests from the model ID and treats a dotted one as an older model, so side queries such as WebFetch send `thinking.type: disabled`, which adaptive-only models reject. The launcher does this for you, and checks the alias first.

Copilot also rejects the hosted web search tool behind Claude Code's built-in WebSearch. Disable WebSearch with `--disallowed-tools WebSearch` and register Vekil's [web search MCP endpoint](api.md#post-mcpweb-search) instead. Add an `Authorization` header with `--header` if the proxy requires an inbound token:

```bash
claude mcp add --transport http vekil http://localhost:1337/mcp/web-search
```

When zero-config Copilot rejects `advisor-tool-2026-03-01` as an unsupported beta header, disable Claude Code's experimental Advisor Tool for that invocation:

```bash
env CLAUDE_CODE_DISABLE_ADVISOR_TOOL=1 \
  ANTHROPIC_BASE_URL=http://localhost:1337 \
  ANTHROPIC_API_KEY=dummy \
  claude --model claude-sonnet-5 --print --output-format text "Reply with exactly PROXY_OK"
```

## OpenAI Codex CLI

Use [`vekil launch codex`](agent-launchers.md) for an ephemeral supervised session, or configure an already-running proxy manually. The manual example below uses the Responses API, so select a direct Responses-capable model rather than a v1 policy profile:

```bash
env OPENAI_API_KEY=dummy \
  codex exec --skip-git-repo-check -m gpt-5.5 \
  -c 'model_provider="openai"' \
  -c 'openai_base_url="http://localhost:1337/v1"' \
  "Reply with exactly PROXY_OK"
```

Codex resolves the built-in `openai` provider's endpoint from the `openai_base_url` config key. Set both `model_provider` and `openai_base_url` with `-c` as above, or persist both in `~/.codex/config.toml`; pinning the provider prevents an existing custom provider from bypassing Vekil. `OPENAI_BASE_URL` is not read: exporting it leaves Codex calling the upstream provider directly, with no error to indicate the proxy was bypassed. [`vekil launch codex`](agent-launchers.md) applies the same explicit routing with a generated provider: it selects that provider, sets `model_providers.<id>.base_url`, and clears `OPENAI_BASE_URL` from the child environment.

For this manual configuration, Codex's built-in `openai` provider probes the [Responses WebSocket bridge](responses-websocket.md) before falling back to HTTP streaming. When the bridge is disabled — the default — that probe logs a single `426 Upgrade Required` at startup and the session proceeds normally over HTTP. The managed launcher disables this WebSocket probe.

## Chat-only models in Codex (Responses-over-Chat)

Codex can use a Chat-only model, such as a Copilot Gemini model, only when the proxy opts it in: start Vekil with `--responses-over-chat-models gemini-3.8-flash` (or `RESPONSES_OVER_CHAT_MODELS`, which the tray app also reads). [`vekil launch codex --model gemini-3.8-flash --responses-over-chat-models gemini-3.8-flash`](agent-launchers.md#chat-only-models-in-codex-responses-over-chat) does this and applies every client restriction automatically. See [Responses-over-Chat](responses.md#responses-compatibility-over-a-native-chat-model-responses-over-chat) for the supported contract.

For a manually configured Codex, keep these models on a separate provider and profile so their restrictions do not change your normal OpenAI configuration. Codex does not fetch a model catalog from a custom provider, so save Vekil's Codex catalog entry for the model to a file and point the profile at it; without it, Codex runs the model with fallback metadata and none of the adapter's restrictions.

```toml
# ~/.codex/config.toml: the provider is inert until a profile selects it
[model_providers.vekil-chat]
name = "Vekil (Responses-over-Chat)"
base_url = "http://127.0.0.1:1337/v1"
wire_api = "responses"
requires_openai_auth = false
supports_websockets = false
```

```bash
curl -s http://127.0.0.1:1337/v1/models \
  | jq '{models: [.models[] | select(.slug == "gemini-3.8-flash")]}' \
  > ~/.codex/vekil-gemini-models.json
```

```toml
# ~/.codex/vekil-gemini.config.toml: current Codex releases read each profile from its own file
model_provider = "vekil-chat"
model = "gemini-3.8-flash"
model_catalog_json = "/absolute/path/to/.codex/vekil-gemini-models.json"
web_search = "disabled"

[features]
remote_compaction_v2 = false
code_mode = false
code_mode_only = false
```

```bash
codex -p vekil-gemini
```

The saved entry comes from the provider's `/v1/models` `models` array, where an opted-in model is listed with Responses Lite, hosted search, and reasoning summaries disabled, no freeform `apply_patch` tool, text-only input, and reasoning levels from the provider's metadata. Its `data` entry carries `vekil_responses_compatibility: "responses_over_chat"` and keeps the native `supported_endpoints`. `model_catalog_json` replaces Codex's catalog only for this profile; save the entry again after upgrading Vekil. Codex binds each session to its provider ID, so keep `vekil-chat` stable to resume sessions. Settings Codex applies to every model of a provider, rather than per model, must be set on this separate provider.

The Codex desktop app has been verified with this adapter: model selection, tool round trips, follow-up turns, resume after relaunch, and local compaction. In that run the profile's settings were placed at the top level of `config.toml` in a separate Codex home, and the app was started with `open -n -a ChatGPT --env CODEX_HOME=<dir>`, so the normal Codex setup was untouched. Selecting a profile from within the desktop app was not tested.

## GitHub Copilot CLI

Use [`vekil launch copilot`](agent-launchers.md) for an ephemeral offline/BYOK session, or configure an already-running proxy manually. The manual example below sets `COPILOT_PROVIDER_WIRE_API=responses`, so select a direct Responses-capable model. A v1 policy profile instead requires the completions wire API and a request within the v1 text/function-tool Chat contract:

```bash
env COPILOT_PROVIDER_BASE_URL=http://localhost:1337/v1 \
  COPILOT_PROVIDER_TYPE=openai \
  COPILOT_PROVIDER_WIRE_API=responses \
  COPILOT_MODEL=gpt-5.5 \
  COPILOT_OFFLINE=true \
  copilot -p "Reply with exactly PROXY_OK" -s
```

## Antigravity CLI

Use [`vekil launch agy`](agent-launchers.md#antigravity-cli) for an ephemeral supervised session, or configure an already-running proxy manually. Antigravity CLI's enterprise model gateway mode sends Gemini `streamGenerateContent` requests to Vekil and reads the model picker from `/v1/models`, so any direct public model with `/chat/completions` or `/responses` works, not only Gemini models. Gemini endpoints do not accept v1 policy profile IDs.

```bash
env AGY_LLM_GATEWAY_URL=http://localhost:1337 \
  AGY_LLM_GATEWAY_API_KEY=dummy \
  agy --settings '{"modelProvider":""}' --model gemini-3.8-flash \
  -p "Reply with exactly PROXY_OK"
```

The session-only `--settings '{"modelProvider":""}'` overlay keeps a saved `modelProvider` in `settings.json` from taking precedence over the gateway variables; it is not written to that file. The `GEMINI_API_KEY` and `GOOGLE_GEMINI_BASE_URL` mode also reaches Vekil but offers only Antigravity's built-in Gemini model list.

## Anthropic Messages API

```bash
curl http://localhost:1337/v1/messages \
  -H "Content-Type: application/json" \
  -d '{
    "model": "claude-sonnet-4",
    "max_tokens": 1024,
    "messages": [
      {"role": "user", "content": "Hello, world!"}
    ]
  }'
```

## Anthropic Messages API (Streaming)

```bash
curl http://localhost:1337/v1/messages \
  -H "Content-Type: application/json" \
  -d '{
    "model": "claude-sonnet-4",
    "max_tokens": 1024,
    "stream": true,
    "messages": [
      {"role": "user", "content": "Hello, world!"}
    ]
  }'
```

## OpenAI Chat Completions API

```bash
curl http://localhost:1337/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gpt-4o",
    "messages": [
      {"role": "user", "content": "Hello, world!"}
    ]
  }'
```

## OpenAI Responses API

Use a direct Responses-capable public model. V1 policy profile IDs fail locally on this endpoint.

```bash
curl http://localhost:1337/v1/responses \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gpt-4o",
    "input": "Hello, world!"
  }'
```

## Gemini Generate Content API

```bash
curl http://localhost:1337/v1beta/models/gemini-2.5-pro:generateContent \
  -H "Content-Type: application/json" \
  -d '{
    "contents": [
      {
        "role": "user",
        "parts": [{"text": "Hello, world!"}]
      }
    ]
  }'
```

## Gemini Stream Generate Content API

```bash
curl -N http://localhost:1337/v1/models/gemini-2.5-pro:streamGenerateContent \
  -H "Content-Type: application/json" \
  -d '{
    "contents": [
      {
        "role": "user",
        "parts": [{"text": "Stream a short answer"}]
      }
    ]
  }'
```

`-N` disables curl buffering so SSE chunks print as they arrive. The proxy accepts Gemini routes under `/v1beta/models`, `/v1/models`, and `/models`.

## Gemini Count Tokens API

```bash
curl http://localhost:1337/v1beta/models/gemini-2.5-pro:countTokens \
  -H "Content-Type: application/json" \
  -d '{
    "contents": [
      {
        "role": "user",
        "parts": [{"text": "Count these tokens"}]
      }
    ]
  }'
```
