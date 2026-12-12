# 2026-12-12 — Google conversion actions carry their origin (#770)

**Update** — `ListConversionActions` now selects `conversion_action.origin`, and the
`google-ads-conversion-action` result carries it as the required `origin` attribute (Google's
ConversionOrigin, verbatim, such as `WEBSITE`). An account goal is a category and origin pair
(#763), so with both a caller can pick exactly one account goal's enabled primary actions; that
pick bids the campaign toward the account goal instead of creating an `LFX | conversion goal |
<hash>` custom goal. Self-serve uses it to seed an event campaign with the account's purchase goal
(linuxfoundation/lfx-self-serve#7140). Read only: no write path changed.
