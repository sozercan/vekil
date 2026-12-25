# Review of the usage export plan

- A2: 90 days in a second database is a new durability surface. Reuse the existing state store and cap it at 30 days.
- A4: drop. The proxy has no mail credentials and should not gain any.
- A6: drop. Storing prompts breaks the privacy rule in docs/policy-routing.md.
- A1: the CSV must neutralise values that start with `=` or `+`, since spreadsheet apps run them as formulas.
- A5: `dashboard.html` does not exist, so this cannot be built.
