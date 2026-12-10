# 2026-12-04 — A newsletter issue can carry a subject-line A/B variant

**Update** — `abTestEnabled` on a newsletter issue that kept the previous issue's header and
footer was declined with a warning ("No A/B variant was created…"), because the only variant
writer, `createABTestVariantWithHero`, applies the variant's copy by the full rebuild, which
would have given variant B the standard footer the clone had just been spared. Product asked
for subject-line tests on newsletters (2026-12-03 feedback).

- **`createNewsletterABVariant`** (`hubspot_newsletter.go`) replaces the refusal in `Dispatch`'s
  STEP 3B for the chrome-kept case. HubSpot creates the variant as a copy of the content-applied
  clone, so the brand's chrome is already the variant's own: `subjectB` is one settings patch
  (`patchEmailSubject`), and `previewTextB` or `bodyHtmlB`, when supplied, goes between the kept
  header and footer through `ReplaceEmailBodyKeepingChrome` (the issue's own body, or body B in
  its place). With neither, nothing but the subject is written. Best-effort like the event
  variant: a failed create or write is logged and the issue proceeds as a single email.
- **Link tagging** applies the newsletter rule to the variant as well: none without a named
  `utmCampaign`, and then `tagOnly` (the staged modules), so the kept footer's links are left
  alone in both halves of the test.

No Goa change: `abTestEnabled`, `subjectB`, `previewTextB` and `bodyHtmlB` were already in
`hubspotConfig`. The `PreflightCreate` A/B pre-check (LOCALTIME sources) runs for newsletters as
it does for event emails. Tests: `hubspot_newsletter_test.go`
(`TestHubSpot_NewsletterABVariantKeepsTheChrome`,
`TestHubSpot_NewsletterABVariantBySubjectAloneWritesNoContent`); the fake portal now hands the
variant a copy of the clone's widgets and layout at create-variation, one section per widget,
as HubSpot does.
