# 2026-12-02 — #697 Google Ads: name campaigns by the marketing convention

**Update** — A Google Ads create can carry `googleAdsConfig.campaignName`, the caller's name in the
marketing convention (`Events | <event> | <region> | <objective> | <targeting> | <ad format> |
<foundation> | <funnel>`), which self-serve composes and shows before Create. It was raised in the
Google Ads reviewer walkthrough on 24 Nov (finding I1). Until now every Google campaign was named
`LFX | Search Campaign | <project> | <event> | <brief id>`, which the team's naming-based reporting
cannot read.

- `googleads.CampaignInput.NameBase` takes it. `ComposeName` splits it on `|`, cleans each segment
  with `sanitizeNamePart` and drops empty ones. The campaign is `<base> | <suffix>`; the budget and
  the Search ad group keep their kind before the suffix, so the three names stay distinct.
- `googleAdsNameSuffix`: with a name, the suffix is the brief id's first 8 hex characters instead
  of the full UUID, with the slot version folded in as before (`model.SlotNameSuffix`).
- Absent or blank keeps every name byte for byte, so existing campaigns, their retries and
  `adoptExisting` are unchanged.
- Read from the request, unlike the stage and tactic labels, which come from the claimed row. The
  claim is what stops a blind re-dispatch: a pending or partial slot answers "reconciliation
  required", so an edited name can only follow a create that failed cleanly.
- `campaignName` is listed as an ungated shared-account field: it is the caller's own text and names
  no account resource.
- Docs: the GoogleAdsConfig field in the API catalog; the composed-name paragraph in the googleads
  code page.

Tests: `internal/platform/googleads/campaign_test.go` (`TestComposeName_NameBase`,
`TestComposeName_NameBaseSegmentsAreSanitized`, `TestComposeName_BlankNameBaseKeepsLegacyNames`),
`internal/dispatch/googleads_name_test.go` (`TestGoogleAdsNameSuffix`),
`internal/dispatch/googleads_multi_campaign_test.go` (`TestGoogleAds_ConventionNameReachesGoogle`).
