# 2026-12-19 — Google Display frequency cap at create (G13, #918)

**Update** — `googleAdsConfig.frequencyCap` (`{impressions, timeUnit}`, 1–1000 impressions per
user per `day`, `week` or `month`) is sent on Display campaigns as `frequencyCaps`, one
`CAMPAIGN`-level `IMPRESSION` entry with `timeLength` 1, behind the new
`GOOGLE_ADS_FREQUENCY_CAP_ENABLED` (chart default `"false"`). The client's preflight refuses it
off Display, out of range or with another unit; Demand Gen stays refused until a validateOnly
probe shows Google accepts it there. A Display resume with a cap reads the campaign's
`frequency_caps` and is refused unless they match (`frequency_cap.go`, `display_resume.go`,
`internal/dispatch/googleads.go`).
