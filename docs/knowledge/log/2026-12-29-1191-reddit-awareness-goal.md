# 2026-12-29 — #1191 Reddit awareness campaigns send no optimization goal

**Fix** — LFX sent `optimization_goal` `IMPRESSIONS` on every Reddit awareness create. Reddit's v3 goal
enum has no such value, and two paused prod creates on campaign-service 1.0.80 were refused with a 400
that named no field: the campaign with campaign budget optimization on, the ad group with it off. The
field is now left out of both for awareness. Reddit's spec requires a goal of conversions and video
view campaigns only. Other objectives send exactly what they did before. No new flag.

The same day's paused creates also confirmed ad group budgets, a manual CPC bid, a manual CPV15 bid on
15-second video views, lead generation and a spend cap of 500 with a daily budget, and showed that `LANDING_PAGE_VISIT` is still refused on a
traffic campaign (#1175).

An awareness create still needs one paused live check after the release.
