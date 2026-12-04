# 2026-12-04 — LinkedIn creates resend without groups when LinkedIn refuses them beside an EEA location (#696)

**Fix** — A LinkedIn create failed with 400 `TARGETING_EEA_GEO_FOR_FACET_NOT_ALLOWED` whenever the
included locations held a European Economic Area country, because every LFX targeting profile
carries the groups facet and LinkedIn refuses groups beside an EEA geo. Seen in prod on 30 Nov 2026
(`tlf`, Confidential Computing Summit, Germany among the brief's countries). The campaign group
was created first, so the failure left an empty group behind.

`createSponsoredCampaign` now resends a profile create refused with that code once, with the
profile's skills, job functions and exclusions and no groups (`eea_groups.go`), and records a step
naming the code. Caller targeting (#552) is not resent, and neither is a groups-only profile,
which would otherwise go out with no interest facet. Separately, the LinkedIn dispatcher logs
LinkedIn's error code (`UpstreamErrorCode`: the enum-shaped `code` only, never the message) on every
failed create, with the brief's `project_id` and `brief_id`, so the next refusal is diagnosed from the
logs instead of a hand probe.

Not in this change: reusing the group on retry after a definite campaign refusal, which the issue
also asks for (its part 3), and archiving group 1259190536 and reconciling that brief's slot.

See [`internal/platform/linkedin`](../code/internal-platform-linkedin.md).
