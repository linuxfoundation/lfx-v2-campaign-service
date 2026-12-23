# 2026-12-23 — Google Ads asset change: claim cooldown, kept campaign tags (#1069)

**Fix** — From the review of `update-google-campaign-assets`: an unconfirmed write now keeps the
campaign's write claim for `unconfirmedLockCooldown`, as the bid and budget writes do, so a following
change cannot plan against a read taken before the write lands. A sitelink whose URL already names a
`utm_campaign` keeps it byte for byte instead of taking the brief's HubSpot token, so an unchanged round
trip sends nothing. The brief's event details are read only when sitelinks are sent. `final_url` allows
the create path's 2084 bytes, and the PUT carries a whole-request example the change accepts.
