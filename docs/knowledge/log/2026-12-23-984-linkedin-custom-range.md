# 2026-12-23 — LinkedIn creative and conversion reads take a custom date range (#984)

**Update** — `get-campaign-creative-performance` and `get-campaign-conversion-performance` accept
optional `start_date` and `end_date` (YYYY-MM-DD, UTC, inclusive) instead of the trailing `days`.
The service refuses, with 400 before LinkedIn is read, one date alone, dates with `days`, a start
after the end, an end after today and a start not inside the last 6 months, because LinkedIn rounds
an older date to its month under `timeGranularity=ALL`. Without dates nothing changes. Read-only,
so no flag. The account monitor keeps its trailing `days`.
