# 2026-12-09 — Reddit 4xx errors name the refused fields

**Fix** — A Reddit 4xx gave no reason anywhere: `apiError.Error()` reported only
`reddit API POST … -> 400`, because the body can echo `destination_url` (#703, ask 2;
ask 1, the $5/day budget floor, shipped in #704).

- `request()` now reads Reddit's error envelope into `apiError.Reason` (`safeErrorReason`):
  the `code` and the `fields[].field` names, each held to an identifier shape, deduplicated,
  at most 8 names. Messages are never kept.
- `apiError.Error()` appends the reason in parentheses when there is one, so the create
  path's log line and job error say, for example,
  `reddit API POST /ad_accounts/…/campaigns -> 400 (reddit error code 400; refused fields: goal_value)`.
- `domain.UpstreamReasonCarrier` / `domain.UpstreamReason` carry it to the async job message:
  `DispatchFailureMessage` appends it after the HTTP status on its status branches, and only when
  the whole reason passes an identifier-and-separator shape (Copilot on #719).
- Tests: `TestSafeErrorReason` (shapes, dropped values, the cap) and
  `TestRequest_4xxErrorCarriesTheSafeReason` (a message that echoes a secret stays out).
