# 2026-12-23 — LinkedIn daily trend read (#984)

**Creation** — `get-campaign-daily-performance` reads a LinkedIn campaign's delivery per UTC day
with one `timeGranularity=DAILY` Ad Analytics request, over trailing days or a custom range within
LinkedIn's 6 months of daily data. LinkedIn caps a response at 15,000 elements with no paging, so an
answer at the ceiling is refused (503) rather than returned in part, as are ambiguous elements.
Read-only, no flag.
