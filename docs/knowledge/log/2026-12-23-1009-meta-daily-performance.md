# 2026-12-23 — Meta daily trend and custom date range (#1009)

**Update** — `get-campaign-daily-performance` serves Meta campaigns too, with one Insights `time_increment=1` read.
A Meta range may be one day and may start up to 37 months back. LinkedIn's rules are unchanged, but the window is now
validated after the campaign is found, because the rules depend on its platform. Not verified live. See
[Meta Daily Performance](../architecture/meta-daily-performance.md).
