# Blood Port

An experimental rewrite of Vekil in [Blood](https://blood-lang.org), in [`blood/`](../blood). The Go binary remains the supported implementation. Do not deploy the port: Blood is early pre-alpha, and the TLS and cryptography it uses to carry provider credentials are unaudited.

## Build and Test

Requires Blood 0.0.26 and Clang 16 or later.

```bash
cd blood
blood test
blood lint
blood build -o vekil-blood
./vekil-blood --port 8337
```

`blood build vekil.harness.main -o vekil-harness` builds a test-only server that sends upstream traffic, including the GitHub token exchange, to `HARNESS_UPSTREAM`. The main binary has no upstream override.

## Implemented

- Zero-config GitHub Copilot over native `/chat/completions`
- `POST /v1/chat/completions` and `POST /v1/messages`, streaming and non-streaming, including function tools, images, structured output, and prompt-cache boundaries
- `GET /v1/models`, `GET /healthz`, `GET /readyz`
- `COPILOT_GITHUB_TOKEN`, an existing token directory, and GitHub CLI auto sign-in. The token directory is only read; use the Go binary for `login` and `logout`
- `--host`, `--port`, `--token-dir`, and their environment variables, plus `INBOUND_AUTH_TOKEN`

## Differences From Go

- Malformed Chat JSON is rejected with a local 400 instead of being forwarded.
- `/v1/models` returns the Copilot catalog without the synthesized Fusion model or the Codex `models` list. Results are not cached.
- Each upstream request opens a new HTTP/1.1 connection with a full TLS handshake. Go reuses connections, so the port adds about two network round trips per request.
- Each open connection holds a thread, including idle keep-alive connections. When there are more busy connections than the runtime will schedule, some clients can wait indefinitely while others are served repeatedly.
- A runtime trap in any request ends the whole process; Go recovers per request.
- Requests with a chunked body are rejected with 501.
- Models that Copilot serves only through `/responses` or native `/messages` do not work.

## Not Ported

- Responses HTTP and websocket surfaces, compaction, and Chat-over-Responses
- Gemini, count tokens, decisions, memory summaries, and web-search MCP
- Providers config, Azure, OpenAI Codex, model routes, policy routing, Fusion, and durable state
- Dashboard, stats, structured request logs, tool optimizers, launchers, service management, and the tray app
- Proxy environment variables, IPv6 listeners, and graceful shutdown
