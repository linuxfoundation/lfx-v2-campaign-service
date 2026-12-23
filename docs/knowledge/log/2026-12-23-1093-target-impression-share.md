# 2026-12-23 — Search target impression share behind a flag (#1093)

**Update** — C27 part 1: a Search create can bid `target-impression-share`, with required
`impressionShareLocation`, `impressionSharePercent` (1..100) and `maxCpcBidLimit`, sent as
`campaign.targetImpressionShare`, while `GOOGLE_ADS_TARGET_IMPRESSION_SHARE_ENABLED` is exactly
`"true"` (default off). Refused off Search, with the flag off, and on the live bid strategy change;
the three fields are refused under any other strategy. Not probed; the probe is listed on #1093.
Concepts updated: `code/internal-platform-googleads.md`, `code/internal-dispatch.md`,
`kubernetes/deployment.md`.
