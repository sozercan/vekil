# Rollout: inbound auth on by default

- **S1** Log a warning for one release when no caller token is set.
- **S2** Generate a token on first `vekil service install`.
- **S3** Require the token on every route, including `/healthz`.
- **S4** Update the client snippets in docs/clients.md.
- **S5** Remove the option to run without a token.
