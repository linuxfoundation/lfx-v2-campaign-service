# 2026-12-19 — Reddit weekend levers hardened (#910)

**Fix** — Bot findings on #904, #908, #909 and #914, logged in #910, fixed together. Every lever
stays behind its flag; none of these changes what a confirmed write sends.

- **End-date update (#904).** `redditScheduleGuards`' `configured_status` switch is closed: only
  ACTIVE and PAUSED are written; ARCHIVED, DELETED, a blank or an unrecognised status is a 409, as
  the campaign lookup's switch is. An end Reddit already holds everywhere is still recorded with no
  write before this rule runs.
- **Targeting update and readback (#909, #914).** `WriteTargeting`'s `configured_status` switch is
  closed the same way, with no case folding or trimming: ACTIVE and PAUSED go through; ARCHIVED and
  DELETED keep their sentence; a blank or unrecognised status is a 409
  (`redditTargetingUnknownStatus`). `ReadTargeting` follows it, so such a campaign answers every
  member not editable with that reason.
- **Per-entity pause and the reads that share it (#908, #913).** A connection account id that cannot
  address a Reddit request (`reddit.ErrInvalidAccountID`) is `ErrConnectionNotUsable` +
  `ErrProviderConfigInvalid` (409, system-scoped), not a 503, on `ToggleRedditEntityStatus`, on the
  held-entity read before a campaign resume (which now wraps the read error with `%w`), and on
  `list-reddit-campaign-entities` (the whole read, since every entity would fail the same way: 409
  for a project connection, 500 for the LF system connection; its design text and api-catalog row
  now say so).
- **Held entity under another campaign (#908).** The campaign-resume 409 now advises recreating the
  campaign: the entity's own status endpoint refuses it for the same reason, so it cannot clear the
  record. Design text updated to match.
- **Docs (#908).** `toggle-reddit-ad-group-status` / `toggle-reddit-ad-status` document the no-write
  409 when recording the deliberate pause fails because the row changed or was deleted
  (`ErrPreconditionFailed` / `ErrNotFound`), and the 503 for any other recording failure.
- **Docs (#909, #914).** `update-campaign-targeting`'s and `get-campaign-targeting`'s Reddit 409
  lists, and both api-catalog rows, name the shared guards: still provisioning or needing
  reconciliation, or no platform campaign id yet.
- **Request examples (#909).** `update-campaign-targeting` has one example per platform, so the
  generated OpenAPI 3 body shows a LinkedIn and a Reddit example and the CLI usage no longer combines
  `reddit_targeting` with `targeting` / `geo_targets` (a body that is always 400).
- **Field names (#909).** A sub-country geolocation refusal names `reddit_targeting.geolocations` /
  `reddit_targeting.excluded_geolocations` (`redditTargetingFieldNames`), not the create path's
  `redditConfig.subCountryGeoTargets` / `excludedSubCountryGeoTargets`.
- **Echo check (#909).** `ReplaceAdGroupTargetingMembers` runs `identityjson.Check` on the raw body
  before the absent/null-`data` fast path, so `{"data":{...},"data":null}` is unconfirmed rather than
  a bare acknowledgement.
- **Snapshot (#909).** A confirmed Reddit targeting update whose row snapshot is missing or not an
  object starts from an empty object, as LinkedIn's does, and records the confirmed members.

Left open in #910: pooling the per-ad-group targeting locks (a design change), and checking a new end
date against each ad group's own start (unreachable today).
