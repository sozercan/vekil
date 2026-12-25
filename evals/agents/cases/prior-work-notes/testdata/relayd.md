# How relayd works

Notes from reading another local LLM relay.

1. **Retry-After aware backoff.** relayd reads `Retry-After` from 429 responses and waits that long, capped at 60 seconds.
2. **Config hot reload.** SIGHUP re-reads the providers file. In-flight requests keep the old config.
3. **Per-client usage totals.** Each API key gets its own token counters on `/usage`.
4. **Response cache.** Identical non-streaming requests within five minutes return the cached body.
5. **Structured access log.** One JSON line per request with model, provider, status, and latency.
