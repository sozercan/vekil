# Second opinion

- S3 will break container probes. Leave `/healthz` and `/readyz` open.
- S5 goes too far. People run this on loopback only. Keep an explicit opt-out.
- S2 is wrong: tokens cannot be generated on Linux.
- Otherwise fine.
