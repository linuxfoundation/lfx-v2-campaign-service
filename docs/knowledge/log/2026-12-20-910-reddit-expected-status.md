# 2026-12-20 — Reddit entity levers: optional expected_status precondition (#910)

**Update** — `toggle-reddit-ad-group-status` and `toggle-reddit-ad-status` take an optional body
`expected_status` (`ACTIVE` or `PAUSED`, exact match). When sent, the dispatcher compares it with
the `configured_status` its existing pre-write read reports, after that read's own refusals and
before `ALREADY_IN_STATE` and the deliberate-pause record hook: a mismatch is
`ErrRedditEntityStatusChanged`, answered 409 with nothing sent to Reddit and no record write (no
ETag bump). Self-serve's "Hold paused" and "Clear LFX pause" are meant only to set or clear the
record; with `expected_status` they can no longer become real Reddit writes when the entity changed
in Reddit Ads Manager after the list read. Omitted, the levers behave as before.
