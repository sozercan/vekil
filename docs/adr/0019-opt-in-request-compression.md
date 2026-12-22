# 0019: Compress upstream requests only where configured

## Context

Clients resend the full conversation on most HTTP turns, so uploads grow with history and compress well. HTTP lets a server advertise response encodings but gives a client no way to discover which request encodings an upstream accepts.

## Decision

- Leave compression off unless a provider sets `request_compression`. Do not infer support from the provider type or from the encoding the client used.
- Do not resend uncompressed after a rejection. That would be a second send without the proof required by [ADR 0010](0010-safe-route-attempts.md).
- Compress after every body rewrite, immediately before building the HTTP request, so translation and diagnostics always see plain JSON. Send the original body when it is small or does not shrink.
- Refuse the option for Copilot, whose native WebSocket transport reads the prepared request body, and for Azure, whose traffic admission weighs requests by body length. TypeSafe classifier requests are small and gain nothing.

## Consequences

A wrong setting fails visibly at the upstream instead of being hidden by a retry. Supporting another provider type requires handling its body consumers first. See [Generic Provider Field Reference](../provider-routing.md#generic-provider-field-reference).
