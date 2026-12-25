# Unfinished performance prototypes

Patches against `bbbe44a`. None is ready to merge. Numbers are survey-grade. `git apply <patch>` applies each one alone.

| Patch | Effect measured on the prototype | Before it can ship |
|---|---|---|
| `state-expiry-alt-memory-hunter.patch` | In-memory state store: one bind at 256k entries 4.28 ms to 2.2 us, at 10k entries 79 to 1.5 us. Memory mode only. | Remove the test toggle, read the time inside the lock, run with `-race`. |
| `responses-delta-copilot.patch`, `responses-delta-explicit.patch` | About 3x less CPU and 6 to 8x fewer allocations per 1,000 Responses deltas (measured together) | Separate tests, realistic event hit rate. |
| `unicode-escape-gates.patch` | 4.3x less CPU for a 4 MB history containing a `\u` escape | Measure on HTTP POST, tests. |
| `dead-connection-timeouts-and-cooldown.patch` | Dead HTTP/2 connection noticed in 16 s instead of 46 s; an unreachable primary skipped for 30 s | The cooldown needs a design decision (docs/provider-routing.md). False positives on slow uplinks untested. |
| `state-store-open.patch` | Not compiled; estimated 7x less CPU at one million records | Build, corruption tests. |
| `group-commit-and-validate.patch` | 16x fewer commits only with 64 streams and a slow disk | One existing test fails; changes durability code. Not recommended. |
| `chat-stream-scan-prototype.patch` | 2 to 12x less CPU per event in single stages | See branch `perf/inspect-chat-stream-events-once`. |
