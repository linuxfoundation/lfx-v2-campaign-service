# 2026-12-23 — Display manual CPC behind a flag (#1006)

**Update** — C9: a Display create can bid `manual-cpc` while `GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED`
is exactly `"true"` (default off). The bid (`cpcBid`, or `displayAdGroups[].cpcBid` per group) is
sent as each `DISPLAY_STANDARD` ad group's `cpcBidMicros` and is required: a group without one is
refused before the budget. A bid under an automated strategy is still refused, and the live bid
strategy change still never switches Display to manual CPC. The existing bid edit works on a
one-group Display campaign and refuses one with several groups. The Display resume refuses a group whose live bid is not the brief's. The validateOnly probe is listed on
#1006. Concepts updated: `code/internal-platform-googleads.md`, `code/internal-dispatch.md`,
`kubernetes/deployment.md`.
