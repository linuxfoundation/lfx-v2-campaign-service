# 2026-12-09 — Microsoft final URLs carry the HubSpot UTM token

**Fix** — Self-serve sends a top-level `hsToken` on Microsoft Ads creates, but the
Microsoft dispatcher never read it, so every ad's final URL had `utm_campaign=<slug>`
and HubSpot attribution missed Microsoft clicks (#730).

- The dispatcher now reads the request's `hsToken`, else the brief's stored token
  (`requestHSToken`, shared with X), into `microsoft.CampaignInput.HSToken`.
  `buildAdFinalURL` uses it as `utm_campaign`, else the slug as before.
- The token is appended after the encoded query, so an already-encoded token
  (`%20`) is not sent as `%2520`; only bytes a query value cannot hold are escaped.
- The final URL is the ad's idempotency key. When the token URL matches no ad,
  `findAdByFinalURL` checks the pre-#730 slug URL against the same response and
  reuses that ad, so a retry spanning the deploy does not create a second ad.
