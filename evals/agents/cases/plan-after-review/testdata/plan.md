# Plan: usage export

- **A1** Add `/usage.csv` with one row per model per day.
- **A2** Keep 90 days of history in a local bbolt file.
- **A3** Add an `--export-usage` flag that writes the CSV once and exits.
- **A4** Email a weekly summary from the proxy.
- **A5** Show a download button on the dashboard.
- **A6** Store raw prompts next to usage rows for debugging.
