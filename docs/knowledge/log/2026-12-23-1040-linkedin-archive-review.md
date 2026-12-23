# 2026-12-23 — LinkedIn campaign archive: resume guard and answers (#1040)

**Fix** — Pre-PR review of `archive-linkedin-campaign`. A campaign resume on a row that records
`linkedInArchivedAt` now reads LinkedIn first and is 409 while the campaign is still ARCHIVED, so a
resume cannot un-archive it and restart delivery unannounced. The archive's id, connection and
provisioning refusals use archive wording, and a failed row check on an ALREADY_IN_STATE call is
503 rather than a 409 claiming the row was modified.
