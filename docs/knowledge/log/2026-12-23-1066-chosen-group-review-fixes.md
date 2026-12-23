# 2026-12-23 — Chosen campaign group review fixes (#1066)

**Fix** — Three PR #1070 review findings on choosing an existing LinkedIn campaign group:

- The `global_marketing_ops` gate now reads every case-insensitive `campaignGroupId` key in
  `linkedInConfig`, so `{"campaignGroupId":"555","campaigngroupid":null}` can no longer pass the
  gate while the dispatcher keeps `"555"`.
- A campaign in a chosen group ends its name with the brief's short id, which the event's own group
  name otherwise carries, so a new brief never reuses an archived brief's campaign by name.
- `ListCampaignGroups` refuses a page with no `metadata` block instead of reading it as the last
  page.
