# 2026-12-23 — LinkedIn creative add: deadline, gates and error causes (#1035)

**Fix** — Pre-PR review of `add-linkedin-creative`. The add now runs under its own
`creativeAddCallTimeout` (65 s) with capped media waits, and writes nothing when less than
`linkedin.CreativeAddWriteReserve` is left once the media is ready (503, nothing created), so a slow
upload can no longer cut a write short into an UNCONFIRMED result. A lead gen or video campaign
whose feature gate is off is 409 (the campaign's condition), not 400. `call_to_action` is an Enum
pinned to `linkedin.CallToActionLabels` by a drift test, and the add's error types keep the upstream
cause unexported.
