# 2026-12-30 — #787 Email configuration: fewer list searches, contact lists only

**Update** — two follow-ups from the email configuration review.

- Resolve searched HubSpot's nine standard suppression terms twice and discarded
  the second result. `AudienceExplorer.OptionalSuppressionLists` now reads only the
  brand and event lists, and skips the standing-list lookup resolve never used.
- A company or deal list given by id passed validate and approval, and staging
  refused it later. Resolve now asks which list was meant, and validate blocks it,
  for send lists and exclusions. A list whose type HubSpot does not report is still
  accepted, as attach-existing does.
