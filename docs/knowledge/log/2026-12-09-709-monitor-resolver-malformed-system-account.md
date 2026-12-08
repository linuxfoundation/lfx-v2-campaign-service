# 2026-12-09 — Malformed LF system account id on the monitor resolver

**Fix** — `credsSource.monitorResolver` refused the LF system credential with
`noOwnConnection` (404) whenever the system row's account did not match the
monitored account. A malformed stored `account_id` (for example `bad id`) never
matches, so every read on the resolver answered "no connection" for what is a
defect on the stored system row (#709, raised on #706).

- The mismatch branch now asks `storedAccountIDDefect` first: Google Ads
  (`googleads.ValidateCustomerID`), Meta (`meta.ValidateAccountID` on the canonical
  `act_` form, so a bare-digit row keeps the 404, as `matchesAccount` reads it) and Reddit
  (`reddit.ValidateAccountID`). A failing id returns `ErrConnectionNotUsable` +
  `ErrProviderConfigInvalid`, system-scoped (`ErrSystemConnectionNotUsable`,
  `ErrSystemConnectionOrigin`). The message leaves the stored value out.
- A well-formed id for another account keeps the 404. A blank stored id is the same
  defect with the adapters' reason for it, `ErrAccountNotSelected` instead of
  `ErrProviderConfigInvalid` (Cursor Bugbot on #718).
- Affected reads: the Google Ads (#591), Meta and Reddit (#615) account monitors
  and the Reddit audience and keyword reads (#705). One regression case each, in
  both fallback modes: `TestMonitorResolver_MalformedSystemAccountIsAStoredDefect`.
