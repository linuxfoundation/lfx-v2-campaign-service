---
type: "Kubernetes Resource"
title: "RuleSet"
description: "Kubernetes RuleSet manifest for the campaign service, defined in the Helm chart."
resource: "charts/lfx-v2-campaign-service/templates/ruleset.yaml"
---

# RuleSet

Kubernetes RuleSet manifest for the campaign service, defined in the Helm chart.

See [charts/lfx-v2-campaign-service/templates/ruleset.yaml](../../../charts/lfx-v2-campaign-service/templates/ruleset.yaml).

## Rules

Rendered only when `heimdall.enabled`. Six rules (the chart↔route parity invariant — see
[httproute.md](httproute.md)):

1. **`openapi:get`** — `/_campaigns/openapi.*` docs are publicly readable
   (`oidc` + `anonymous_authenticator` → `allow_all` → `create_jwt`).
2. **`signed-creative-asset:get`** (LFXV2-2665) — the ONE explicitly anonymous rule:
   GET/HEAD only on exactly `/_campaigns/creative-assets/:projectId/:briefId/:assetId`
   (`anonymous_authenticator` → `allow_all` → `create_jwt`, no `oidc`, no wildcard). Reddit
   fetches a stored creative asset there with no LFX credential; the HMAC signature in the
   query is the authorization, verified by the service. Heimdall prefers this named-capture
   route over the placeholder's `/_campaigns/**`. See
   [signed-creative-asset-urls.md](../architecture/signed-creative-asset-urls.md);
   `signed_asset_rule_test.go` pins its scope and that no other rule is anonymous-only.
3. **`project-api`** — every project-nested endpoint (`connection-*` — including three
   provider-specific sub-path families that are ruled by their own entries rather than by
   the shared `connection-*` family: `/accounts` on each provider whose dispatcher
   implements `AccountLister` — google-ads, meta-ads, linkedin-ads, microsoft-ads,
   twitter-ads and reddit-ads (ad-account discovery; linkedin-ads and microsoft-ads added
   under LFXV2-3064, twitter-ads under LFXV2-3319, reddit-ads under LFXV2-2665) — with
   the providers with neither (hubspot, a portal-scoped connection with no ad account and so
   no `ListAdAccounts`) carrying no `/accounts` —
   `/account-monitor` on each provider whose dispatcher implements one of the orchestrator's
   monitor capabilities — google-ads, meta-ads, linkedin-ads and reddit-ads via
   `AccountMetricsReader`, microsoft-ads and twitter-ads via the report-backed
   `AccountReportReader` (per-account monitoring/pacing, LFXV2-2665) — and
   `connection-hubspot/emails` (marketing-email search, LFXV2-3197),
   `connection-hubspot/campaigns` (campaign UTM lookup and create, LFXV2-2641),
   `connection-hubspot/images` (the hero-image upload for survey and report emails) and
   `connection-hubspot/account-monitor` (the project-scoped email monitor, LFXV2-2665). The
   HTTPRoute regex spells out TWO branches for the same reason — google-ads/meta-ads/linkedin-ads/
   microsoft-ads/twitter-ads/reddit-ads with both `accounts` and `account-monitor`, and
   hubspot with `emails`/`campaigns`/`images`/`account-monitor` (reddit-ads had a third branch,
   `account-monitor` only, until LFXV2-2665) — because folding them together would rule
   `/accounts` for hubspot and `/emails` for google-ads, neither of which is served. `parity_test` fails if the
   RuleSet and the regex ever disagree, in either direction —
   `briefs` [+ nested campaigns], `jobs`, `google-ads/keywords|audience|campaign-ref|geo-targets`, `microsoft-ads/keywords|audience|campaign-ref` (LFXV2-2665), `(linkedin-ads|meta-ads|reddit-ads|twitter-ads)/audience` and `reddit-ads/keywords` (LFXV2-2665), `(meta-ads|reddit-ads|twitter-ads|linkedin-ads)/campaign-ref` (LFXV2-2665), `hubspot`, the single-path siblings of `briefs` (`fetch-event-url`, and `send-workflows`
   for a survey send series, each its own entry because `/briefs/**` does not cover a sibling),
   and the nineteen
   `audience-builder/*` leaves). The audience-builder family (LFXV2-2770) is enumerated
   entry by entry rather than covered by an `audience-builder/**` wildcard: seven of its
   leaves are two segments deep (`lists/search`, `lists/describe`, `qa/run`, `custom/interpret`,
   `custom/preview`, `custom/create`, `master-lists/plan`) so a single-segment capture
   would miss them, and `compose-master`, `custom/create` and `POST master-lists` write real contact lists into a
   production HubSpot portal and are not idempotent, so a `**` that also authorized the bare base and
   the unimplemented `signal-list` would rule paths the service does not serve.
   **There is no `{provider}/metrics` entry.** The rule used to authorize
   `/projects/:projectId/{google-ads,linkedin-ads,meta-ads,reddit-ads,twitter-ads}/metrics`,
   which no `design/` file declares, so a request was authorized here and forwarded to a
   service with no such route. The five entries were removed together with the matching
   HTTPRoute alternative (2026-10-13), and `parity_test` pins all five as rejected by both
   matchers. It still cannot tell a served path from an unserved one on its own — it
   compares the RuleSet to the regex and reads neither `design/` nor `gen/` — so a new
   entry must be checked against `design/` by hand. See the Monitoring section of
   `docs/api-catalog.md`. Gated on the project
   `campaign_manager` relation (D2 — reads AND writes; no read-only audience),
   scoped to `project:{uid}` where `{uid}` is resolved from the URL-captured
   `:projectId` slug (see "Slug-to-UID resolution" below). A single rule covers
   all families because they share the identical authorization. The exceptions are
   `google-ads/conversion-actions`, `google-ads/audiences`, `google-ads/user-lists`,
   `google-ads/shared-negative-keyword-lists`,
   `reddit-ads/custom-audiences`, `reddit-ads/pixels`, `twitter-ads/custom-audiences`,
   `microsoft-ads/remarketing-lists`, `microsoft-ads/conversion-goals`, `linkedin-ads/audiences`,
   `linkedin-ads/conversions`, `linkedin-ads/lead-forms`, `meta-ads/custom-audiences`,
   `meta-ads/lead-forms`, `meta-ads/pixels`, `meta-ads/instagram-accounts`, `meta-ads/custom-conversions`, `meta-ads/pages`, `meta-ads/publisher-block-lists` and `meta-ads/spending-limit`, ruled by `marketing-ops-api` below.
   The Meta targeting search, `meta-ads/targeting-search` (#550), stays here: it answers Meta's own
   taxonomy, the same for every token, and `TestMetaTargetingSearchIsACampaignManagerRead` pins it
   to `project-api` and off `marketing-ops-api`.
   `meta-ads/audience-estimate` (#1128, the Meta audience size before create) stays here too: it sizes
   targeting the same caller may already send in a create. Inputs that name a resource of the shared
   account (custom audiences, a lead form, block lists) are in the body, so the service checks
   `global_marketing_ops` for them, as the create does. `TestMetaAudienceEstimateIsACampaignManagerRead`
   pins it.
   `linkedin-ads/targeting-entities` (#585, the LinkedIn targeting typeahead) stays HERE: it
   answers LinkedIn's own taxonomy, the same for every token, and names nothing any ad account
   holds, so like `google-ads/geo-targets` it needs no wider audience than `campaign_manager`.
   `TestLinkedInTargetingTypeaheadIsACampaignManagerRead` pins it to this rule.
   `linkedin-ads/audience-forecast` (#985, the LinkedIn audience size before create) stays HERE
   too: a rounded member count for targeting the same caller may already send in a create, so
   `campaign_manager` like the create. Ad segment facets (`audienceMatchingSegments`,
   `dynamicSegments`) are in the body, so the service checks `global_marketing_ops` for them, as
   the create does. `TestLinkedInAudienceForecastIsACampaignManagerRead` pins it.
   `reddit-ads/targeting-search` (#870, the Reddit location and interest search) stays HERE for
   the same reason: it answers Reddit's own taxonomy, and
   `TestRedditTargetingSearchIsACampaignManagerRead` pins it to this rule and off
   `marketing-ops-api`.
4. **`marketing-ops-api`** — `GET /projects/:projectId/google-ads/conversion-actions` (#458),
   `GET /projects/:projectId/google-ads/audiences` (#496),
   `GET /projects/:projectId/google-ads/user-lists`,
   `GET /projects/:projectId/google-ads/shared-negative-keyword-lists` (#714),
   `GET /projects/:projectId/reddit-ads/custom-audiences` (#549),
   `GET /projects/:projectId/reddit-ads/pixels` (#549 gap 10),
   `GET /projects/:projectId/twitter-ads/custom-audiences` (#564),
   `GET /projects/:projectId/microsoft-ads/remarketing-lists` (#563),
   `GET /projects/:projectId/microsoft-ads/conversion-goals` (#563 gap 7),
   `GET /projects/:projectId/linkedin-ads/audiences`,
   `GET /projects/:projectId/linkedin-ads/conversions` (#552),
   `GET /projects/:projectId/linkedin-ads/lead-forms` (#664),
   `GET /projects/:projectId/linkedin-ads/campaign-groups` (#1066),
   `GET /projects/:projectId/meta-ads/custom-audiences` (#550),
   `GET /projects/:projectId/meta-ads/lead-forms` (#550),
   `GET /projects/:projectId/meta-ads/pixels` (#834),
   `GET /projects/:projectId/meta-ads/instagram-accounts` (#1130),
   `GET /projects/:projectId/meta-ads/custom-conversions` (#1138),
   `GET /projects/:projectId/meta-ads/pages` (#1148),
   `GET /projects/:projectId/meta-ads/publisher-block-lists` (#835) and
   `GET /projects/:projectId/meta-ads/spending-limit` (#1036) only. The Google four list every
   foundation's conversion actions, audiences, user lists and shared negative keyword lists on the
   shared Google Ads customer,
   the Reddit, X and Meta ones every foundation's custom audiences on the shared Reddit, X or
   Meta ad account, the Meta pixel list every foundation's pixels on the shared Meta ad account,
   the Meta Instagram account list every foundation's Instagram accounts on the same account,
   the Meta custom conversion list every foundation's custom conversions on the same account,
   the Meta Page list every foundation's Pages on the same account,
   the Meta Publisher Block List list every foundation's block lists on the same account,
   the Meta spending limit that account's limit and spend, every foundation's campaigns included,
   and the Microsoft two every foundation's remarketing lists and conversion goals
   on the shared Microsoft Advertising account; the LinkedIn three read the account a LinkedIn create uses, which is the LF system
   account for every project without its own connection, so they can list other foundations'
   segments, conversion rules and Lead Gen Forms; the Meta Instant Form list reads the Page of the connection a Meta
   create uses, the shared LF connection for every project without its own, so it can list other
   foundations' forms. In every case
   `campaign_manager` includes the project's `executive_director`, a foundation-scoped role
   (lfx-v2-helm `model.fga`). So it runs the same slug/UUID branches as `project-api`, on
   relation `global_marketing_ops`: the LF marketing team, granted on every project, so no ROOT
   project id is needed (#486). It was first ruled by a ROOT-only `root-campaign-admin:get` rule
   keyed on a chart value (`openfga.rootProjectUid`) that no environment set, so it answered 403
   to everyone; that rule and the value are gone. `TestConversionActionsIsAMarketingOpsRead`
   pins the path to this rule alone, GET only, with no ROOT check anywhere;
   `TestGoogleAudiencesIsAMarketingOpsRead` does the same for `google-ads/audiences` (and that
   the singular `google-ads/audience` performance read stays on `project-api`),
   `TestUserListsIsAMarketingOpsRead` does the same for `google-ads/user-lists` (a
   `project-api` read the service refused with 409 on the shared account until 2026-11-05),
   `TestSharedNegativeKeywordListsIsAMarketingOpsRead` does the same for
   `google-ads/shared-negative-keyword-lists` (#714),
   `TestLinkedInPickersAreMarketingOpsReads` does the same for the LinkedIn ad-segment and
   conversion-rule pickers `linkedin-ads/audiences` and `linkedin-ads/conversions` (#552) and the
   Lead Gen Form picker `linkedin-ads/lead-forms` (#664: they
   read the account a LinkedIn create uses, the LF system account for every project without its
   own connection), `TestMetaCustomAudiencesIsAMarketingOpsRead` does the same for
   `meta-ads/custom-audiences` (and that `meta-ads/audience`, the insights read, stays on
   `project-api`), `TestMetaLeadFormsIsAMarketingOpsRead` does the same for `meta-ads/lead-forms`,
   `TestMetaPublisherBlockListsIsAMarketingOpsRead` does the same for
   `meta-ads/publisher-block-lists` (#835),
   `TestMetaSpendingLimitIsAMarketingOpsRead` does the same for `meta-ads/spending-limit` (#1036),
   `TestMetaPixelsIsAMarketingOpsRead` does the same for `meta-ads/pixels` (#834),
   `TestMetaInstagramAccountsIsAMarketingOpsRead` does the same for `meta-ads/instagram-accounts` (#1130),
   `TestMetaCustomConversionsIsAMarketingOpsRead` does the same for `meta-ads/custom-conversions` (#1138),
   `TestMetaPagesIsAMarketingOpsRead` does the same for `meta-ads/pages` (#1148),
   `TestTwitterCustomAudiencesIsAMarketingOpsRead` does the same for
   `twitter-ads/custom-audiences` (and that `twitter-ads/audience`, the insights read, stays on
   `project-api`), `TestMicrosoftRemarketingListsIsAMarketingOpsRead` does the same for
   `microsoft-ads/remarketing-lists` (and that `microsoft-ads/audience` and `microsoft-ads/keywords`
   stay on `project-api`), `TestMicrosoftConversionGoalsIsAMarketingOpsRead` does the same for
   `microsoft-ads/conversion-goals` (#563 gap 7), and `TestMarketingOpsRuleHoldsExactlyItsReads` pins the rule's whole path set.
5. **`marketing-ops-write-api`** (#947, #1067, #1073, #1149, #1207, #1211, #1213, #1214) — `POST /projects/:projectId/reddit-ads/retargeting-audiences`,
   `POST /projects/:projectId/linkedin-ads/lead-form-drafts`,
   `POST /projects/:projectId/linkedin-ads/conversion-rules`,
   `POST /projects/:projectId/meta-ads/lead-form-creations`,
   `POST /projects/:projectId/meta-ads/custom-audience-creations`,
   `POST /projects/:projectId/meta-ads/conversion-events`,
   `POST /projects/:projectId/reddit-ads/conversion-events`,
   `POST /projects/:projectId/reddit-ads/customer-lists` and
   `POST /projects/:projectId/reddit-ads/customer-list-changes` only: the Reddit retargeting
   audience create, which makes an audience on the LF Reddit ad account every foundation shares,
   the LinkedIn Lead Gen Form create, which builds a form on the account a LinkedIn create
   uses (the LF system account for every project without its own), the LinkedIn conversion
   rule create on that same account, the Meta Instant Form create, which makes a live form on
   the Page a Meta create uses, the Meta custom audience create, on the ad account a Meta create uses, the
   Meta and Reddit conversion event sends, each to a pixel of the ad account a create uses, and making a Reddit customer
   list on that account or changing who is on one. Same `global_marketing_ops` relation and slug/UUID branches
   as `marketing-ops-api`, in a rule of its own so that one stays GET only and no read path
   admits a write. `TestRedditRetargetingAudienceCreateIsAMarketingOpsWrite`,
   `TestLinkedInLeadFormCreateIsAMarketingOpsWrite`, `TestLinkedInConversionCreateIsAMarketingOpsWrite`,
   `TestMetaLeadFormCreateIsAMarketingOpsWrite`, `TestMetaAudienceCreateIsAMarketingOpsWrite`, `TestMetaConversionEventsIsAMarketingOpsWrite`, `TestRedditConversionEventsIsAMarketingOpsWrite` and `TestRedditCustomerListsAreMarketingOpsWrites` pin each path to this rule alone, POST only; `parity_test`'s rule extraction and authz checks cover all three
   FGA-gated rules.
6. **`campaigns-placeholder:deny`** — the reserved `/campaigns`, `/campaigns/*`,
   and every other `/_campaigns/*` path (not openapi, not the signed asset route) are routed through Heimdall but are not
   real endpoints yet, so they **fail closed** with `deny_all`.

## Authenticator pairing

The `project-api` rule pairs `oidc` with `anonymous_authenticator`: `oidc` alone
would reject a credential-less request *before* OpenFGA runs, and it is
`openfga_check` that actually rejects the anonymous subject
(committee-service pattern). The pairing also lets the `openfga.enabled=false` branch fall back to
`allow_all` for local dev. The `deny_all` placeholder rule intentionally omits
`anonymous_authenticator` (a valid token is required, then everything is rejected).

## Slug-to-UID resolution (LFXV2-3324)

`:projectId` on every `project-api` route is usually a project **slug** —
self-serve's `campaign-service.service.ts` sends slugs on this API, never
UIDs — but OpenFGA tuples for `campaign_manager`/`global_marketing_ops` are keyed on
project **UID**. A slug-keyed `openfga_check` object would never match a
UID-keyed tuple.

`design/connection.go`'s `projectIDAttr()` also intentionally accepts a raw
project **UUID** on this rule's get/update/delete/test/set-credential routes,
to keep historical UUID-keyed connection rows (migration 000003) reachable.
`project_slug_resolver_contextualizer`'s endpoint only performs slug lookup
and 404s on a UUID, so the rule must not run it unconditionally.

When `openfga.enabled`, the rule branches on whether `:projectId` matches a
UUID regex via Heimdall's `if:` CEL guard, evaluated against
`Request.URL.Captures.projectId`:

- **Not a UUID (slug):** runs `project_slug_resolver_contextualizer` (defined
  centrally in `lfx-v2-helm`'s `charts/lfx-platform/values.yaml`), which calls
  `lfx-v2-project-service`'s `GET /projects/slug-to-uid/{slug}` endpoint, then
  `openfga_check` reads the resolved `.Outputs.project_slug_resolver_contextualizer.uid`.
  The contextualizer's `continue_pipeline_on_error: false` means a failed
  resolution denies the request rather than letting `openfga_check` run
  against an unresolved/empty object.
- **UUID:** the resolver contextualizer is skipped entirely (its own `if:`
  guard is the negation of the branch condition), and a second, mutually
  exclusive `openfga_check` entry — gated by the positive UUID match — reads
  the raw `:projectId` capture directly as the object UID.

Two separate `openfga_check` entries (one per branch), rather than one entry
whose `object` template falls back to the raw capture when the resolver's
output is empty, because whether a skipped contextualizer's `Outputs` are
safely absent vs. an error is not documented Heimdall behavior — the
mutually-exclusive `if:` guards avoid relying on it.

The Meta ad-set read and pause/resume (`campaigns/{id}/meta-ad-sets`, `campaigns/{id}/meta-ad-sets/{adSetId}/status`, LFXV2-2665) the read-only ad listing under one ad set (`campaigns/{id}/meta-ad-sets/{adSetId}/ads`) the per-ad pause/resume (`campaigns/{id}/meta-ad-sets/{adSetId}/ads/{adId}/status`, #550) the read-only ad preview (`campaigns/{id}/meta-ad-sets/{adSetId}/ads/{adId}/preview`, #1132) the preview of an ad before create (`meta-ad-draft-preview`, directly under the brief, #1185) the Meta ad add (`campaigns/{id}/meta-ads`, #1105) the Meta automated rules (`campaigns/{id}/meta-rules`, `campaigns/{id}/meta-rules/{ruleId}`, `campaigns/{id}/meta-rules/{ruleId}/status`, #1209) the Meta leads (`campaigns/{id}/meta-leads`, #1210, `global_marketing_ops` in the service) and the Reddit per-entity pause/resume (`campaigns/{id}/reddit-ad-groups/{adGroupId}/status`, `campaigns/{id}/reddit-ads/{adId}/status`, cs#900) with its read-only list (`campaigns/{id}/reddit-entities`, cs#911) the Reddit per-ad creative change (`campaigns/{id}/reddit-ads/{adId}/creative`, cs#945) the LinkedIn per-creative pause/resume (`campaigns/{id}/linkedin-creatives/{creativeId}/status`, cs#982) and the Google Ads per-ad pause/resume (`campaigns/{id}/google-ad-groups/{adGroupId}/ads/{adId}/status`, #1021) with its list (`campaigns/{id}/google-ads`) are routed and ruled by the `briefs` family with no entry of their own; `parity_test.go` pins every one of these paths.

**#564 gap 12.** `POST /projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/keyword-targeting/additions`
(`add-keyword-targeting`, the X positive keyword add) adds no route or rule of its own: like the
removal it nests under the `(briefs|jobs|hubspot)(/.*)?` HTTPRoute branch and the
`/projects/:projectId/briefs/**` `campaign_manager` rule. `parity_test.go` pins it with its own
`TestRouteRuleSetParity` row, so narrowing either matcher fails loudly.
