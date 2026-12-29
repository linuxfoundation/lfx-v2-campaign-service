# 2026-12-29 — #1173, #1174, #1175 Reddit create options Reddit refused

**Fix** — paused prod creates on campaign-service 1.0.79 showed Reddit refusing three options on the
campaign request, before anything was created:

- **Per-ad-group budgets (#1173).** With campaign budget optimization off, the campaign no longer
  carries `start_time`, `end_time`, `optimization_goal` or `conversion_pixel_id`. The ad groups
  already carried them, and now also carry the objective's default `view_through_conversion_type`.
  Reddit named no field in that refusal, so the cause is read from its spec, not from its answer.
- **Lead generation (#1174).** The campaign now sends `view_through_conversion_type`
  `SEVEN_DAY_CLICKS_ONE_DAY_VIEW`, the field Reddit named.
- **Landing-page visits (#1175).** `LANDING_PAGE_VISIT` now bids CPM, as Reddit's message asked, and a
  manual cost-per-click bid is refused with it. Reddit also called the goal invalid for the objective;
  whether CPM settles that is open.

When a refusal lists no fields, the error reason now names the create fields its message mentions, by
this service's own names only (`mentionedErrorFields`). A campaign with ad-group budgets now has no flight
of its own, so its dates read unknown and the end-date lever refuses it with the budget reason. No new flags. Each option still needs one
paused live create after the release.
