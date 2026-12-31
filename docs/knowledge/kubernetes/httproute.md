---
type: "Kubernetes Resource"
title: "HTTPRoute"
description: "Kubernetes HTTPRoute manifest for the campaign service, defined in the Helm chart."
resource: "charts/lfx-v2-campaign-service/templates/httproute.yaml"
---

# HTTPRoute

Kubernetes HTTPRoute manifest for the campaign service, defined in the Helm chart.

See [charts/lfx-v2-campaign-service/templates/httproute.yaml](../../../charts/lfx-v2-campaign-service/templates/httproute.yaml).

## Routing

The service serves its API under `/projects/{projectId}/…` (the approved contract —
every endpoint is nested under a project and gated on that project's
`campaign_manager` relation, except the Google conversion-action, audience, user and shared negative keyword lists, the Reddit, Meta and X custom-audience lists, the Microsoft remarketing lists and conversion goals, and the LinkedIn ad-segment and conversion-rule pickers, gated on
`global_marketing_ops`).
`project-service` owns `PathPrefix: /projects/`, and
the token that distinguishes a campaign-service path (`connection-*`, `briefs`,
`jobs`, `google-ads/keywords|audience|audiences|campaign-ref|geo-targets|user-lists|conversion-actions|shared-negative-keyword-lists`, `microsoft-ads/keywords|audience|campaign-ref`, `(linkedin-ads|meta-ads|reddit-ads|twitter-ads)/audience`, `reddit-ads/keywords`, `(meta-ads|reddit-ads|twitter-ads|linkedin-ads)/campaign-ref`, `hubspot`,
`audience-builder`, `fetch-event-url`, `send-workflows`)
sits *after* the variable `{projectId}` — which a `PathPrefix`/`Exact` match cannot
reach past.

**There is no `{provider}/metrics` segment.** The regex used to admit
`(google-ads|linkedin-ads|meta-ads|reddit-ads|twitter-ads)/metrics`, and the RuleSet
authorized the same five paths, but no `design/` file has ever declared the route, so
those requests were forwarded to a service that 404s them. The alternative was removed
from the regex and the five RuleSet entries together (2026-10-13), and `parity_test.go`
pins all five as REJECTED by both matchers, so re-adding the segment on one side — or on
both without a handler — is a deliberate edit rather than drift. Metrics are served per
campaign and per brief (under `briefs/`) and per account (`connection-*/account-monitor`);
see the Monitoring section of `docs/api-catalog.md`. `parity_test` still cannot by itself
tell a served path from an unserved one — it compares the regex to the RuleSet and reads
neither `design/` nor `gen/` — so a new alternative must be checked against `design/` by hand.

**The `connection-*` family is spelled out as TWO alternation branches**, not one. All
seven providers share `/test` and `/set-credential`; what differs is the extra ruled
sub-path each carries:

- `connection-(google-ads|meta-ads|linkedin-ads|microsoft-ads|twitter-ads|reddit-ads)` add
  **`/accounts`** — ad-account discovery (google-ads under LFXV2-2023, meta-ads under
  LFXV2-3062, linkedin-ads and microsoft-ads under LFXV2-3064, twitter-ads under
  LFXV2-3319, reddit-ads under LFXV2-2665) — and **`/account-monitor`** — the per-account
  monitoring/pacing endpoint (LFXV2-2665). google-ads, meta-ads, linkedin-ads and
  reddit-ads implement it via the orchestrator's optional `AccountMetricsReader`
  capability; microsoft-ads and twitter-ads via the report-backed `AccountReportReader`,
  because their metrics come from asynchronous platform reports (Microsoft's Reporting
  service, X's stats jobs). twitter-ads joined this branch with its monitor; reddit-ads
  joined it when it gained discovery (LFXV2-2665) — until then it was a third branch
  carrying `/account-monitor` only.
- `connection-hubspot` adds **`/emails`** — marketing-email search (LFXV2-3197) —
  **`/campaigns`** — campaign UTM lookup and create (LFXV2-2641) — and
  **`/account-monitor`** — the email account monitor (LFXV2-2665), which shares the ad
  monitors' path but is project-scoped (the emails this service recorded, no `account_id`).
  NOT `/accounts`: a HubSpot connection is already scoped to the portal its token
  authenticates against, so there is no account to discover. What the caller picks is which
  marketing email a campaign clones, and which existing HubSpot campaign owns the UTM token.

Folding these together would admit `/accounts` for hubspot and `/emails` for
google-ads, neither of which is served — and a path the
RuleSet does not rule is a route/rule parity violation, which is what `parity_test` exists
to catch. It has both positive and negative rows for this reason: a widened alternation
passes every positive test.

As each further provider gains a sub-path, add it to the branch that matches its SHAPE
rather than widening a shared one. Collapsing branches back together is correct only once
the providers in them carry the same sub-paths.

**The `audience-builder` family is enumerated leaf by leaf**, not admitted with a free
`(/.*)?` tail (LFXV2-2770). It is a SIBLING of `briefs`, so it inherits nothing from the
`briefs(/.*)?` branch and needs its own alternation branch here plus its own RuleSet
entries. Nineteen leaves are spelled out — `capabilities`, `events`, `discover`, `lists/search`, `lists/describe`,
`suppression-lists`, `last-sent`, `brand-newsletters`, `newsletter-brands`, `existing-master-lists`, `preview-count`,
`compose-master`, `attach-existing`, `qa/run`, `custom/interpret`, `custom/preview`,
`custom/create`, `master-lists`, `master-lists/plan` — for two reasons. `compose-master` and `custom/create` create real contact lists
in a production HubSpot portal and are not idempotent, so routing a path the service does
not serve is worse here than for a read-only family: the base path serves nothing, and
`POST /signal-list` is specified in the plan but deliberately unimplemented. And seven of
the leaves are two segments deep (`lists/search`, `lists/describe`, `qa/run`, the three `custom/*` and
`master-lists/plan`), so a single-segment
placeholder would not have covered the family anyway. Adding an endpoint to this service
therefore means editing this regex, `ruleset.yaml`, and `parity_test.go` in the same
commit.

The route therefore uses **`RegularExpression` path matches** selecting
exactly this service's project-nested subpaths; `project-service`'s `/projects/`
routes are unaffected because Traefik resolves overlap by match specificity.

**The selector is three `path` matches of one rule, not one regex.** Gateway API caps
every `HTTPPathMatch.value` at 1024 bytes (`+kubebuilder:validation:MaxLength=1024` in
`apis/v1/httproute_types.go`, enforced by the API server from the CRD schema, for
`RegularExpression` like any other type). The single regex that used to carry every family
crossed it in v1.0.44 (994 to 1052 bytes, adding `linkedin-ads/lead-forms`,
`audience-builder/lists/describe`, `brand-newsletters` and `newsletter-brands`). The API
server refused that HTTPRoute, ArgoCD applied the Deployment and RuleSet, and the cluster
KEPT the v1.0.43 route: the four new paths answered the gateway's bare 404 in production
(no JSON body, which is how an unrouted path differs from the service's own 404) while the
same release's service code served them. Nothing in the chart's checks could see it:
`helm template` renders whatever it is given and `parity_test.go` compares the regex with
the RuleSet, not with the CRD. The matches of a rule are independent (a request matches
the rule when any of them does; Traefik's Gateway provider builds one router per match, to
the same backend, with priority `10000 + 100 * len(value)` for a `RegularExpression` as for
a `PathPrefix`, so each value still outranks `project-service`'s `PathPrefix /projects/`), so
the selector is now split by family — the `connection-*` branches with the
`briefs`/`jobs`/`hubspot` trees, `fetch-event-url` and `send-workflows`; the per-provider
lookups and reads; `audience-builder` — each well under the cap, and
`TestRouteRegexValuesFitTheGatewayAPICap` fails the build on any value over it. Add a leaf
to the match of its family; when a value nears the cap, split it again rather than trim it.

`RegularExpression` path matches require **Traefik >= v3.1.0**: its Gateway API
provider translates them into a native `PathRegexp(...)` rule (RE2/Go-regexp flavor)
— verified in Traefik's `buildPathRule` source for every v3.1.0+ tag. On v3.0.x the
match is rejected as "unsupported path match", and the feature is not listed in
Traefik's Gateway API conformance report even though the code implements it. So the
route works on the platform gateway (v3.1.0+), but the render alone doesn't prove it:
after deploy, verify the HTTPRoute's `Accepted` status condition is `True`.

A second rule routes the reserved `/campaigns`, `/campaigns/`, and `/_campaigns/`
placeholder prefixes (OpenAPI docs + not-yet-built endpoints). The `/_campaigns/` prefix also
forwards the public signed creative-asset route,
`/_campaigns/creative-assets/{projectId}/{briefId}/{assetId}` (LFXV2-2665), which Reddit fetches
anonymously; it needs no branch of its own, and the RuleSet's anonymous
`signed-creative-asset:get` rule is what admits it.

## Heimdall parity

When `heimdall.enabled`, both rules attach the `heimdall-forward-body` middleware
(forwardAuth → Heimdall). **Invariant:** every path routed through that middleware
MUST have a matching rule in [ruleset.md](ruleset.md) — a routed request with no
matching Heimdall rule is rejected. The RuleSet's `project-api` rule covers every
routed project-nested family except `google-ads/conversion-actions`,
`google-ads/audiences`, `google-ads/user-lists`, `google-ads/shared-negative-keyword-lists`,
`reddit-ads/custom-audiences`, `reddit-ads/pixels`, `twitter-ads/custom-audiences`, `microsoft-ads/remarketing-lists`, `microsoft-ads/conversion-goals`,
`linkedin-ads/audiences`, `linkedin-ads/conversions`, `linkedin-ads/lead-forms`, `linkedin-ads/campaign-groups`, `meta-ads/custom-audiences`, `meta-ads/lead-forms`, `meta-ads/pixels`, `meta-ads/instagram-accounts`, `meta-ads/custom-conversions`, `meta-ads/pages`, `meta-ads/publisher-block-lists` and `meta-ads/spending-limit`, which its
`marketing-ops-api` rule covers, and `reddit-ads/retargeting-audiences`, `linkedin-ads/lead-form-drafts`, `linkedin-ads/conversion-rules`, `meta-ads/lead-form-creations`, `meta-ads/custom-audience-creations`, `meta-ads/conversion-events`, `reddit-ads/conversion-events`, `reddit-ads/customer-lists` and `reddit-ads/customer-list-changes`, which its
`marketing-ops-write-api` rule covers (#947, #1067, #1073, #1149, #1207, #1211, #1213, #1214) (`linkedin-ads/targeting-entities`, #585, and
`linkedin-ads/audience-forecast`, #985, share the
`linkedin-ads/(audiences|conversions|lead-forms|lead-form-drafts|conversion-rules|adoptable-campaigns|create-account|targeting-entities|audience-forecast)` branch
of the regex but are `project-api` paths); its
`campaigns-placeholder` rule covers the reserved prefixes, so chart↔route parity holds.

This parity is enforced by a Go test — `TestRouteRuleSetParity`
(`charts/lfx-v2-campaign-service/parity_test.go`). It renders both templates with
`helm template`, extracts the HTTPRoute's RE2 regexes (every `/projects/`-anchored path
value, unioned as the rule ORs them) and the RuleSet's project-nested
path patterns (translating Traefik `:projectId`/`*`/`**` tokens to regexps), and
asserts a curated table of accepted/rejected paths matches IDENTICALLY in both
matchers. It also runs a WITNESS check (`TestRouteRuleSetParityWitnesses`) that
couples the assertion to the matchers' own content: it enumerates concrete example
paths from the route regex's AST (via `regexp/syntax`, one witness per alternation
leaf) and requires each to be authorized by a RuleSet entry, and builds a witness
from every RuleSet pattern and requires the route to forward it. This is what
catches a ONE-SIDED matcher edit — e.g. adding `tiktok-ads/campaign-ref` to only the
route regex yields the witness `/projects/x/tiktok-ads/campaign-ref`, which matches the
route but no rule, failing the build. Heimdall is default-deny (a request matching
no rule is REJECTED), so such drift makes the routed endpoint UNREACHABLE through
the gateway — not an unauthenticated bypass; the parity test catches it before it
ships either way. (The test skips when `helm` is absent but fails on a render error.)

Path extraction is SCOPED to the two FGA-gated rule blocks, `project-api` and
`marketing-ops-api` (not "any `/projects/` path in the RuleSet"), and
`TestConversionActionsIsAMarketingOpsRead` pins that `google-ads/conversion-actions` is ruled
by `marketing-ops-api` alone, on `global_marketing_ops`, and that no rule gates on the ROOT
project; `TestGoogleAudiencesIsAMarketingOpsRead`, `TestUserListsIsAMarketingOpsRead` and
`TestSharedNegativeKeywordListsIsAMarketingOpsRead` (#714) pin `google-ads/audiences`,
`google-ads/user-lists` and `google-ads/shared-negative-keyword-lists` the same way,
`TestLinkedInPickersAreMarketingOpsReads` the two LinkedIn pickers (#552), and
`TestMetaCustomAudiencesIsAMarketingOpsRead` pins `meta-ads/custom-audiences` (#550)
(`TestMetaTargetingSearchIsACampaignManagerRead` pins its sibling `meta-ads/targeting-search` to
`project-api`, and `TestMetaAudienceEstimateIsACampaignManagerRead` does so for
`meta-ads/audience-estimate` (#1128); the route regex carries them as `meta-ads/(custom-audiences|targeting-search|audience-estimate|lead-forms|lead-form-creations|custom-audience-creations|conversion-events|pixels|instagram-accounts|custom-conversions|pages|publisher-block-lists|spending-limit)`;
`TestRedditTargetingSearchIsACampaignManagerRead` pins `reddit-ads/targeting-search` (#870) to
`project-api` the same way, carried as `reddit-ads/(keywords|custom-audiences|pixels|targeting-search)`),
`TestMetaLeadFormsIsAMarketingOpsRead` pins `meta-ads/lead-forms` (#550),
`TestMetaPublisherBlockListsIsAMarketingOpsRead` pins `meta-ads/publisher-block-lists` (#835),
`TestMetaSpendingLimitIsAMarketingOpsRead` pins `meta-ads/spending-limit` (#1036),
`TestMetaPixelsIsAMarketingOpsRead` pins `meta-ads/pixels` (#834),
`TestMetaInstagramAccountsIsAMarketingOpsRead` pins `meta-ads/instagram-accounts` (#1130),
`TestMetaCustomConversionsIsAMarketingOpsRead` pins `meta-ads/custom-conversions` (#1138),
`TestMetaPagesIsAMarketingOpsRead` pins `meta-ads/pages` (#1148),
`TestTwitterCustomAudiencesIsAMarketingOpsRead` pins `twitter-ads/custom-audiences` (#564),
`TestMicrosoftRemarketingListsIsAMarketingOpsRead` pins `microsoft-ads/remarketing-lists` (#563;
the route regex's `microsoft-ads/(keywords|audience|campaign-ref|remarketing-lists|conversion-goals)`
branch forwards it, base path only), and `TestMicrosoftConversionGoalsIsAMarketingOpsRead` pins
`microsoft-ads/conversion-goals` (#563 gap 7) through the same branch. A
separate `TestProjectAPIRuleEnforcesCampaignManager` asserts
the `project-api` rule has two `openfga_check` authorizers on relation `campaign_manager`, each
paired with the correct object: `project:{{- .Outputs.project_slug_resolver_contextualizer.uid -}}`
for the slug branch, `project:{{- .Request.URL.Captures.projectId -}}` for the UUID
branch; `TestConversionActionsIsAMarketingOpsRead` pins `marketing-ops-api` the same way
on relation `global_marketing_ops`. This matters because the invariant is not merely "some
rule matches" but "the expected FGA rule matches, with each branch's
object correctly paired to its guard": a path moved into an `allow_all` / `deny_all` /
differently-scoped rule, a downgrade of the rule's relation, or a swapped guard/object
pairing, must FAIL the security regression test rather than silently satisfy path parity.

The Meta ad-set read and pause/resume (`campaigns/{id}/meta-ad-sets`, `campaigns/{id}/meta-ad-sets/{adSetId}/status`, LFXV2-2665) the read-only ad listing under one ad set (`campaigns/{id}/meta-ad-sets/{adSetId}/ads`) the per-ad pause/resume (`campaigns/{id}/meta-ad-sets/{adSetId}/ads/{adId}/status`, #550) the read-only ad preview (`campaigns/{id}/meta-ad-sets/{adSetId}/ads/{adId}/preview`, #1132) the preview of an ad before create (`meta-ad-draft-preview`, directly under the brief, #1185) the Meta ad add (`campaigns/{id}/meta-ads`, #1105) the Meta automated rules (`campaigns/{id}/meta-rules`, `campaigns/{id}/meta-rules/{ruleId}`, `campaigns/{id}/meta-rules/{ruleId}/status`, #1209) the Meta leads (`campaigns/{id}/meta-leads`, #1210, `global_marketing_ops` in the service) and the Reddit per-entity pause/resume (`campaigns/{id}/reddit-ad-groups/{adGroupId}/status`, `campaigns/{id}/reddit-ads/{adId}/status`, cs#900) with its read-only list (`campaigns/{id}/reddit-entities`, cs#911) the Reddit per-ad creative change (`campaigns/{id}/reddit-ads/{adId}/creative`, cs#945) the LinkedIn per-creative pause/resume (`campaigns/{id}/linkedin-creatives/{creativeId}/status`, cs#982) and the Google Ads per-ad pause/resume (`campaigns/{id}/google-ad-groups/{adGroupId}/ads/{adId}/status`, #1021) with its list (`campaigns/{id}/google-ads`) are routed and ruled by the `briefs` family with no entry of their own; `parity_test.go` pins every one of these paths.

**#564 gap 12.** `POST /projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/keyword-targeting/additions`
(`add-keyword-targeting`, the X positive keyword add) adds no route or rule of its own: like the
removal it nests under the `(briefs|jobs|hubspot)(/.*)?` HTTPRoute branch and the
`/projects/:projectId/briefs/**` `campaign_manager` rule. `parity_test.go` pins it with its own
`TestRouteRuleSetParity` row, so narrowing either matcher fails loudly.
