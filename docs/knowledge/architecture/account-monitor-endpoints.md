---
type: "Architecture Doc"
title: "Account-Monitor Endpoints"
description: "Seven monitor endpoints: six ad-platform ones, one per ad platform (four ported from the LFX One BFF's rule engines and read live, Microsoft Ads and X served from saved asynchronous reports because their metrics cannot be read inside one request), of which Google Ads, LinkedIn, Meta, Reddit and X return only the campaigns this service recorded for the project because their ad account is shared across foundations (LinkedIn's LF system credential through its operator-installed grants) while Microsoft stays account-scoped, and a project-scoped HubSpot email monitor that reads only the marketing emails this service recorded for the project."
resource: "internal/service/connection_monitor.go"
---

# Account-Monitor Endpoints

`GET /projects/{project_id}/connection-{google,linkedin,meta,reddit,microsoft,twitter}-ads/account-monitor?account_id=&days=`

Microsoft Ads and X joined later and are the two REPORT-BACKED monitors — see
[Microsoft: a report-backed monitor](#microsoft-a-report-backed-monitor) and
[X: a second report-backed monitor](#x-a-second-report-backed-monitor). HubSpot's
`GET /projects/{project_id}/connection-hubspot/account-monitor?days=` is the seventh, the only
one with no `account_id`, and project-scoped — see
[HubSpot: a project-scoped email monitor](#hubspot-a-project-scoped-email-monitor). Everything
below that is not in those sections describes the four live reads.

Ports the LFX One BFF's `/api/campaigns/monitor` family (Google, LinkedIn,
Meta, Reddit — Meta ships with a pagination fix, not a verbatim port; see
below). `{project_id}` means "whose credential do I resolve," the same way
it already does for the existing `connection-*-ads/accounts` discovery
endpoints. On Microsoft these are *account*-scoped reads (every
campaign the credential reaches). On Google Ads, Meta, Reddit and X, whose
one ad account every foundation shares, and on LinkedIn, whose LF system
credential reaches several foundations' accounts through its grants (#581),
`{project_id}` also limits the response to the campaigns this service recorded for the project — see
[Project scoping on shared accounts](#project-scoping-on-shared-accounts-lfx-self-serve-ops897).

## Shape

- `days` is a plain `Int` (7–90), not `model.MetricsWindow` — the BFF
  computes an explicit date range rather than snapping to a fixed enum, and
  the port preserves that so the numbers match exactly.
- One shared `AccountMonitor` result type (`design/connection.go`); Google's
  richer per-campaign field (`campaign_url`, a direct link built by
  `buildGoogleAdsCampaignURL` in `internal/dispatch/googleads.go`, mirroring
  the BFF's `buildGoogleAdsUrl`) is `Optional` and documented Google-only. An
  earlier draft also declared a speculative `ad_groups`/`AccountMonitorAdGroup`
  nesting; removed (2026-09-18) once the BFF source showed no ad-group/keyword
  data exists anywhere in the monitor response being ported — only in a
  wholly separate `getKeywords` endpoint.
- **Published examples are per operation** (`design/account_monitor_examples.go`). The six
  platforms' rows differ (status literals, `campaign_url`, search channel, flight dates, lifetime
  budget, conversions, pacing formula, the report-window fields), so `AccountMonitor` and
  `AccountMonitorCampaign` carry no example and each monitor method's 200 body is a type of its
  own that takes `AccountMonitor`'s fields — same fields and wire tags, so the service still returns
  the shared result — published as `GoogleAdsAccountMonitor`, `LinkedinAdsAccountMonitor`, … with
  an example in that platform's shape. The body types take the fields by `Reference`, so the
  property examples that differ by platform are set per type: `account_id` in that platform's id
  format, and the four report-window fields only on Microsoft and X (the shared type carries
  none). Each needs an explicit `openapi:typename` (type and body),
  because OpenAPI 3 deduplicates identical shapes and would otherwise point all six operations at
  Google's. OpenAPI 2 has no per-operation response example, so there the six definitions carry
  none. `TestPublishedAccountMonitorExamplesMatchTheirOperation` maps each operation id to its
  handler's evaluator (live platforms read at the examples' `2026-10-05T14:30:00Z`, X on its
  report window), recomputes pacing and action items, checks the platform's row shape and the
  totals, and fails on an unmapped monitor operation or an account-monitor example not attached
  to one. `TestPublishedAccountMonitorSchemaExamplesMatchTheirPlatform` checks the 200 schema's
  property examples in all four specs: `account_id` must match that operation's own `account_id`
  parameter pattern, `days` its bounds, and report-window examples appear only where the
  platform sets the fields.
- `internal/service/orchestrator.go`'s `AccountMetricsReader` capability +
  `Orchestrator.ReadAccountCampaignMetrics` follow the same optional-capability,
  type-assertion pattern as `AccountLister`/`MetricsReader`.
- Each monitor dispatcher except Google Ads, LinkedIn, Meta and Reddit (`internal/dispatch/{microsoft_monitor,twitter_monitor}.go`)
  resolves its monitor read's credential via `credsSource.resolveOwned` —
  the project's own connection only, never the LF system-account fallback
  chain (`resolve` → `resolveWithFallback` → `systemConn` → forced-system)
  that account discovery still uses. This is deliberately narrower than
  discovery: see the Trust boundary section below for why (round-16/17
  review). Google Ads (`internal/dispatch/googleads.go`), LinkedIn, Meta and Reddit instead read
  `account_id` with the stored credential configured for it, which can be the
  LF system row (`credsSource.monitorResolver`; #591 and #615, below; LinkedIn through
  `resolveLinkedInMonitorCredentials`, #581), Google and Meta
  building an account-agnostic client the same way discovery does; Reddit, LinkedIn, Meta, Microsoft and X additionally scope
  the requested `account_id` to their own resolved connection's single account. A
  connection is bound to exactly one ad account (`account_id TEXT NOT NULL` on
  every provider table, one LIVE row per project via a `(project_id)` unique
  index partial to `WHERE status <> 'deleted'`), so
  a request naming any other account is a request mismatch and answers
  `domain.ErrAccountNotManagedByConnection` (400) before any upstream call.
  That 400 is for whichever connection resolved being the project's own. On
  Google Ads, LinkedIn, Meta and Reddit, when the project has no connection of
  its own (absent, or disconnected) and the LF system row is usable, naming an
  account that row neither is configured for nor (on LinkedIn) grants gets 404
  (`noOwnConnection`) instead, also before any upstream call. A project row that
  is present but unusable keeps its own error (400) whenever the system row does
  not serve the account
  (`TestLinkedIn_AccountMonitor_SystemFallbackRefusesOtherAccounts` and its
  Google, Meta and Reddit siblings). On Google Ads, Meta and Reddit, a system row
  whose stored account id fails the provider's validator is not that 404: it is
  the stored-connection defect (`ErrConnectionNotUsable` +
  `ErrProviderConfigInvalid`, system-scoped; `ErrAccountNotSelected` instead when
  the id is blank), also before any upstream call
  (#709, `TestMonitorResolver_MalformedSystemAccountIsAStoredDefect`).
  Reddit checked this first (round-18 review); LinkedIn and Meta followed,
  and Microsoft and X were built with it, since the property is the shared
  schema's and not a Reddit quirk. Google
  Ads is the remaining gap and is tracked separately — it is one shared
  customer id across every foundation, so there is no second account to
  cross into today, and the change collides with an open PR.

  Refusing the LF system fallback does **not** make this check redundant:
  that is about whose CREDENTIAL resolves the client, this is about which
  ACCOUNT the request named. A project with its own active connection passes
  the fallback check and can still name a sibling project's account — and one
  LinkedIn token reaches several ad accounts (that is what `ListAccounts`
  enumerates), so the token is not the boundary either.

  LinkedIn is the one platform where this is LIVE rather than defensive: it
  genuinely runs several ad accounts across foundations (`tlf` and `lf-events`
  are two of them), so a project naming another project's account is a real,
  reachable request. Meta, Reddit and X share a single account across
  foundations today, so their stored `account_id` IS the shared account and a
  legitimate request matches it — the guard is carried there against a future
  split, and never fires meanwhile. Microsoft Ads' tenancy is "not yet
  recorded" in the Account Tenancy table and it has no row in Current Platform
  Accounts, so whether its guard is live or defensive is not asserted; it
  refuses a mismatch either way. `docs/architecture.md`'s "Account Tenancy" and "Current
  Platform Accounts" tables are the authority for which platforms are shared
  and which run an account per foundation; issue #243 corrected both
  (2026-10-13), which had listed Meta/Reddit/X as per-foundation.

  LinkedIn keeps the empty stored account DISTINCT from a mismatch
  (`ErrAccountNotSelected` vs `ErrAccountNotManagedByConnection`) because its
  owned-discovery resolver deliberately returns success on
  `ErrAccountNotSelected` so `VerifyAccountOrg` can report a half-configured
  pairing itself. Reddit can use a plain equality check because its resolver
  already refused an empty stored account upstream. Meta layers its mismatch
  check onto the existing `requireMetaAccountID` so the two cannot drift.
- The four rule engines (`internal/service/rules/monitor_*.go`) were ported as
  four separate files so the empty-diff proof against the legacy BFF path
  stayed meaningful. That diff is no longer the plan of record, so what the
  four genuinely share now lives in `monitor_shared.go` — one pacing ladder
  (`pacingLabelFor`), one priority rank (`priorityRank`/`sortByPriority`),
  one unknown-pacing row. Each `EvaluateXMonitor` keeps its own guard for
  whether a campaign has a pacing figure worth placing at all, because the
  platforms report budget differently. The ladder's arithmetic is now one
  implementation for both read paths, `PacingLadder.Label` in
  `internal/service/rules/ladder.go`, and so are its numbers: product
  decision **D2** (2026-10-13) set the pacing ladder to 50/90/100 everywhere,
  so `pacingLabelFor` and the single-campaign brief path
  (`pacing.go`/`actions.go`) both place on `StandardLadder` (50/90/100). The
  brief path's former 50/100/130 ladder is gone; the monitors' bands did not
  move.
- `internal/service/connection_monitor.go`'s `monitorAccount` is the shared
  handler body: validate → resolve backend → `ReadAccountCampaignMetrics` →
  per-platform `evaluate` closure → `monitorTotals`, which sums the
  post-`evaluate` rows on every platform, so the aggregate always describes
  exactly the campaigns array returned beside it.

## Currency

`AccountMonitor.currency` (optional, `Pattern ^[A-Z]{3}$`) is the ad account's ISO 4217 code:
every `spend`, `budget_day` and `total_budget` in the response is in it, unconverted. Absent
means the platform did not report one this service can vouch for — never a default — so a
renderer formats with a symbol when it is present and without one otherwise.

| Platform | Source | Extra call? |
| -------- | ------ | ----------- |
| Meta | `account_currency` on each row of the insights read (`meta.Client.ListAccountCampaignsWithCurrency`); every row must agree; withheld unless it is the ad account's currency the budgets were converted in, with a known minor-unit offset. With no insights rows in the window (no delivery yet) the budgets' own `?fields=currency` read is published, under the same offset rule | No |
| LinkedIn | `currencyCode` on every `dailyBudget`/`totalBudget` in the campaign list (`linkedin.Client.ListAccountCampaignsWithCurrency`); spend is `costInLocalCurrency`, in the same currency | No |
| Reddit | `GET /ad_accounts/{id}` (`reddit.Client.readMonitorAccountCurrency`), beside the report fan-out, 3s budget, no 429 retry | One |
| X | the `GET accounts/:account_id` the monitor already makes for the timezone, cached with it (`twitter.Client.AccountCurrency`) | No (within the cache's minute) |
| Microsoft | Customer Management `Account/Query` (`microsoft.Client.AccountCurrency`), `CurrencyCode` (a three-letter code from Microsoft's v13 value set) published only if `microsoftPublishableCurrencies` lists it as a current ISO 4217 code; no 429 retry; a recognised code cached on the client 6h, an unrecognised answer 5m | One per account per 6h |
| Google Ads | `customer.currency_code`, selected on the monitor's own campaign GAQL query (`googleads.AccountCampaignRow.CurrencyCode`); every row must carry the same well-formed code (`dispatch.googleAdsAccountCurrency`) (#454) | No |

- **Plumbing.** The live reads go through a new optional capability, `AccountMonitorReader`
  (`ReadAccountMonitor` → `model.AccountMonitorRead{Rows, Currency}`), which
  `Orchestrator.ReadAccountCampaignMetrics` prefers over `AccountMetricsReader`; Google Ads (since
  #454), LinkedIn, Meta and Reddit implement it, and their `ListAccountCampaignMetrics` is now a
  wrapper returning its rows. The report-backed
  read calls the optional `AccountCurrencyReader` (`ReadAccountCurrency`) LAST in
  `ReadReportedAccountCampaigns`, on what is left of the shared budget and capped at
  `accountCurrencyReadTimeout` (3s), instrumented as `read_account_currency`; the currency is
  never saved with a report (`ReportedAccountRead.Currency`). The Reddit and Microsoft reads are
  sent without the 429 back-off, so a throttle answers "no currency" at once.
- **Off the critical path.** A slow, hung or throttled currency read costs a monitor read at most
  3s — Reddit's runs beside the report fan-out, so usually nothing — and never a row or the
  response. `RedditDispatcher.ListAccountCampaignMetrics` (the rows-only reader) makes no
  ad-account read at all; only `ReadAccountMonitor` pays for it.
- **The money rules are sized in it (#454).** The placeholder-budget rule (Google, Microsoft, X:
  daily budget at or below about 1 USD), the high-CPC rule (Google, Microsoft: average CPC
  above about 5 USD) and LinkedIn's paused-with-real-budget rule (lifetime budget above about
  10 USD or daily above about 1 USD; #547 — its currency is the budgets' own `currencyCode`, no
  extra read, and its skipped item is due only when a measured, budgeted, paused campaign was
  there to check) take the read's currency and scale their USD values through
  `rules.monitorUnitsPerUSD`, a table of rounded units-per-dollar magnitudes — no amount is
  converted or shown with it. In a currency the table does not list, or when `currency` is absent,
  neither rule fires on an amount (Google and Microsoft still call a zero daily budget a
  placeholder) and the response carries one account-wide LOW item saying the checks were
  skipped (`rules.moneyRulesSkippedItem`): an unsized threshold is not guessed at in dollars, which is the misfire this
  removed (a ¥50 click read as expensive, a 1 KWD/day budget — about $3 — read as a placeholder).
- **Validation.** `model.NormalizeCurrencyCode` keeps a value only if it is exactly three ASCII
  upper-case letters — no trimming, no case folding — and is applied in each client, in the
  orchestrator, and in `buildAccountMonitor`. A malformed code is dropped, not an error.
- **Decoded on its own, from a trusted page.** Every currency field — X's account `currency`,
  Meta's `account_currency`, LinkedIn's budget `currencyCode`, Reddit's ad-account `currency`
  and Microsoft's `Account/Query` `CurrencyCode` — is read
  RAW and decoded as a string separately, so a value of the wrong JSON type (a number, object,
  array, boolean) or `null` costs only the currency — never the rows, the timezone, the read or
  the account-id check that trusts the answer. Meta's insights pages and
  LinkedIn's campaign-list pages are checked with `identityjson` before decoding, as the Meta
  audience read's pages are; a repeated key (exact or case-folded) would otherwise let
  encoding/json keep the last value and publish it. Unlike the audience read, an untrusted page
  does not fail the monitor — its rows were read this way before the currency existed — it
  withholds the currency, and on LinkedIn an untrusted element (or a budget code of the wrong type
  or `null`) also makes that campaign's pacing unknown.
- **Agreement.** Meta and LinkedIn read the code off many elements; a missing code (LinkedIn), a
  malformed one (Meta) or two that disagree makes the whole set unusable rather than picking one,
  since one account has one currency.
- **LinkedIn spends in the account's currency.** The monitor's Ad Analytics read asks for
  `costInLocalCurrency`, not `costInUsd`, so spend is in the currency its budgets' `currencyCode`
  names and pacing compares like with like on any account (before this, a EUR account's USD spend
  was paced against its EUR budgets). For a USD account the numbers are unchanged. When the
  budgets name two different codes, `currency` is absent and every row whose budget named one is
  `PacingUnknown` (`linkedin.AccountCampaignRow.PacingUnknown`, honoured by
  `rules.EvaluateLinkedInMonitor`): which budgets are in the spend's currency cannot be told. Since
  #821 the single-campaign metrics read and the audience read report `costInLocalCurrency` too,
  and name the code (`currency`, `account_currency`) from the ad account
  (`linkedin.Client.CachedAccountCurrency`, memoized on the cached client: a LinkedIn account's
  currency is fixed at creation), so all three panels agree.
- **Meta publishes the currency its budgets were converted in.** Budgets are converted with the
  account currency's own offset (one `?fields=currency` read per request, `minorToWhole`), so
  `monitorPublishableCurrency` publishes the insights code for every currency `currencyOffsetFor`
  knows — offset 1 (JPY, KRW, …) as well as 100 — when it equals that read's currency. It
  withholds, and logs, a code outside `currencyMinorUnitOffset` (budgets left unconverted; no
  three-decimal currency is in the map) and one the two reads disagree on, which would label
  budgets converted at another currency's scale. That disagreement — any row's readable code
  other than the account read, even when the rows also disagree among themselves — also leaves every budget
  unknown — no campaign budget converted, no ad-set fallback read — so pacing is unknown while
  delivery is kept: spend is in the insights currency (PR #316 review). The offset-100-only
  restriction of #338 is gone.
- **Identity and failure.** The two new reads (Reddit, Microsoft) and X's currency are taken only
  from a body `identityjson` trusts that names the requested account. Any failure — transport,
  status, untrusted body, another account's id — leaves `currency` absent and never fails the
  monitor; errors carry no upstream text (Reddit's also redact the account id). On X, the
  timezone's own rules are unchanged: a currency problem cannot fail the timezone read. The
  Microsoft read is unverified against a live account, like the rest of that monitor. Microsoft's
  v13 `CurrencyCode` value set is three-letter codes (an earlier version of this change wrongly
  mapped enum names such as `USDollar`, which turned every real answer into "absent"); its
  withdrawn or non-ISO codes — AZM, BGL, BYB, EEK, LTL, LVL, ROL, RUR, SIT, SKK, VEF, YUN, ZWD —
  are withheld because their scale is ambiguous, while HRK is kept as the accurate label for an
  account Microsoft still reports in kuna.
- **Published examples.** Every body type but Google's carries a `currency` example (`USD`), and
  both example tests check `currency` is present exactly on the non-Google operations.

## Ported BFF quirks, and where each one now stands

Five threshold/labeling bugs from the BFF were carried over on purpose, so the
OLD-vs-NEW differential diff stayed a meaningful faithfulness check rather
than a mix of "moved" and "fixed". **That diff is no longer the plan of
record**, which removes the reason to preserve them, so each is being fixed
against its own filed issue rather than frozen — and the "do not fix this"
comments come out with each fix.

| Ported quirk | Issue | Status |
| --- | --- | --- |
| LinkedIn's `MED`-vs-`MEDIUM` sort-map key mismatch sorted MED action items *behind* LOW ones | `linuxfoundation/lfx-self-serve#3018` | **Fixed** — one shared `priorityRank` |
| Google/Reddit's local pacing literals rather than a shared constant | `linuxfoundation/lfx-self-serve#3019` | **Fixed** — one shared `pacingLabelFor` |
| Reddit's hardcoded `conversions: 0` in its rule input | `linuxfoundation/lfx-self-serve#3020` | **Fixed** — absent, not a measured 0, on the row **and** in the account totals |
| Reddit's underspend threshold/label mismatch (fires at `<40`, labeled `<50`) | `linuxfoundation/lfx-self-serve#3021` | **Fixed** — the alert is keyed off the label |
| Reddit's account totals from an independent upstream call rather than a row sum | `linuxfoundation/lfx-self-serve#3022` | **Fixed** — every platform sums its rows on the project-scoped read; the account-wide read takes an account-level figure (#784) |

**Google Ads status, impression share and conversion value (#814–#818).** The Google monitor
select also reads `metrics.conversions_value`. `campaign.primary_status` and
`primary_status_reasons` come from an attribute-only query of their own (no `segments.date`) over the
read's campaign ids, so if Google refuses them the monitor still works and only the status is
absent. The account-wide totals query reads
`conversions_value` too. They return as the Optional `primary_status` (v23 enum, `UNKNOWN` for
anything else), `primary_status_reasons`, `conversion_value` on each row and `conversion_value` on
the totals — absent, never 0, when not reported, and on every other platform. The BFF's "Campaign
limited by Google" rule compared `campaign.status` to `limited`, which Google never sets, so it
never fired; it now reads `primary_status` `LIMITED` and lists the reasons (#815). The item is
`MED`, not `HIGH`: Google marks campaigns LIMITED often and most still serve, so `HIGH` stays for
items where something the operator must fix does not serve at all — the whole campaign, or (below)
one disapproved ad (#826). A campaign limited
by `BUDGET_CONSTRAINED` is advised to raise its budget, and when that is its only reason and the
constrained-pacing item fires for it, the LIMITED item is left out rather than said twice. A
campaign whose `primary_status_reasons` include `HAS_ADS_DISAPPROVED` gets a `HIGH` item to fix and
resubmit or appeal the ad, unless its `primary_status` is `PAUSED`, `REMOVED` or `ENDED` (it does
not serve anyway); when that is its only reason, it replaces the LIMITED item, whose bid and
keyword advice is the wrong fix, and the LIMITED advice never offers that fix for it (#847). Advice to add or
change keywords (the limited, underspending and high-CPC items) is given to SEARCH campaigns only;
other channels get audience/placement/bid advice (#816). Search impression share
(`search_impression_share`, `search_budget_lost_impression_share`,
`search_rank_lost_impression_share`, fractions 0–1) is read by a separate query over the same window
naming only the read's SEARCH campaign ids, because those metrics are Search-only (#817). Both optional
queries are best effort: a failure logs a warning and leaves only their fields absent. Each runs
under its own deadline (at most 4 s, and at most a quarter of what remains of the caller's), so a
stalled one cannot use up the time the account totals read that follows needs.

**LinkedIn's "No ad creatives" (#693, off).** The BFF's first LinkedIn action-item branch, a HIGH
"No ad creatives — campaign cannot deliver" for an ACTIVE campaign with zero creatives, was left out
of the port with the per-creative metrics breakdown it was computed from. It is restored without
that breakdown: behind `LINKEDIN_ADS_MONITOR_CREATIVES_ENABLED`, `linkedin.Client.FillCreativeCounts`
reads the creatives finder (`/adAccounts/{id}/creatives?q=criteria`, 50 ACTIVE campaigns per
`campaigns=List(...)`, at most 20 calls per read, pages included) and counts each campaign's
creatives from the `campaign` its elements name. The BFF counted creatives with delivery in the
window, so a campaign whose creatives had not served read as having none; the finder counts every
creative. A listing that fails, repeats a key, lacks metadata or names a campaign it was not asked
about leaves that chunk's `CreativeCount` nil, which raises nothing and never fails the read. As in
the BFF, the item replaces the campaign's Underspending item rather than adding to it. Since #819
the count is also published on the row as `creative_count` (absent when not read, a present 0
when measured), so the UI's Creatives column can show it; #820 adds `leads` and
`lead_form_opens` (oneClickLeads / oneClickLeadFormOpens) to LinkedIn rows on the same
absent-means-not-read terms.

**LinkedIn engagement (#931).** The same pivot=CAMPAIGN read also projects `videoViews`,
`videoCompletions`, `landingPageClicks`, `totalEngagements`, `documentFirstQuartileCompletions` and
`documentCompletions` (13 fields, within the finder's 20-metric limit), published on LinkedIn rows
as the `engagement` object on the same terms: an omitted, null, negative, fractional or non-numeric count is absent (it never fails the read), a row
LinkedIn left out of the pivot has no `engagement`. LinkedIn's API has no "document opened" metric;
the 25% read is the nearest. Reach (`approximateMemberReach`) is read by `FillAccountReach` in its
own best-effort call, over the rows' exact window, only where `LINKEDIN_ADS_REACH_ENABLED` is
`"true"`; `frequency` is impressions / reach. LinkedIn documents reach only for date ranges of at
most 92 days, so a longer window is not asked for. A failed or untrusted reach answer (a repeated
key, a next page, the 15,000-element ceiling, an element naming no single campaign or one twice)
leaves reach and frequency absent and never fails the read. Member-profile follows and clicks
(`memberFollows`, `memberProfileClicks`, #1008) are read the same way by `FillAccountMemberCounts`,
in their own call, only where `LINKEDIN_ADS_MEMBER_METRICS_ENABLED` is `"true"`, so a field
LinkedIn rejects costs only those two counts; each is absent, never 0, when not reported.

**LinkedIn ad review (#874).** The finder elements `FillCreativeCounts` already reads also carry
each creative's `review` (`status` PENDING / APPROVED / REJECTED / NEEDS_REVIEW, `rejectionReasons`),
`isServing`, `servingHoldReasons` and `intendedStatus` ([Creatives API, li-lms-2026-11](https://learn.microsoft.com/en-us/linkedin/marketing/integrations/ads/account-structure/create-and-manage-creatives?view=li-lms-2026-11)),
so at no extra call each row with a non-zero `creative_count` also carries `creative_review`. Each
creative gets a state, first that applies: serving, archived, unknown (no `isServing`), rejected,
paused (STOPPED, or intended PAUSED / DRAFT: it would not serve once a review cleared either),
in_review, held (a LinkedIn-side hold such as FORM_HOLD or PROCESSING_FAILED), campaign_hold (only
campaign, group or account holds). The campaign's
`serving_state` over its non-archived creatives is serving, unknown, all_rejected, ads_held (every
ad rejected, in review or held), campaign_hold or ads_paused, so a campaign LinkedIn will not serve
reads apart from one whose ads are merely paused. Up to 20 not-serving creatives are listed with
stable fields (lower-case enums, `other` for an unknown value) beside the raw LinkedIn values; a raw
value that is not an enum token is never passed on. The documented finder sample omits `review`, so
a missing review is read as none, and the REJECTED and UNDER_REVIEW holds carry the same verdict.
On an ACTIVE campaign, all_rejected and ads_held raise a HIGH item (MED when every ad is only in
review), ads_paused a MED one (naming any rejected, held or in-review ads beside the paused ones),
and any other state with rejected ads a MED one naming up to five reasons;
the not-serving items replace Underspending, as "No ad creatives" does.

Three further defects were found in this code rather than carried across it, so
none has a BFF-side ticket: a campaign with no budget at all presented as
though its pacing were known, which turned out to affect all four platforms in
two different ways. Google and Meta reported it as `underspending` outright, and
so did Reddit for a campaign that had a flight but no total budget. LinkedIn's
`hasBudget` guard genuinely held the row off the ladder but did not *say* so:
it went out as `normal` with `PacingUnknown` left false, which a consumer reads
as "on plan" — a quieter version of the same claim (**fixed**; all four now
route a budget-less campaign through `unknownPacingRow`; see the two log entries
of 2026-09-28) — and the
Google `zz`-prefix name filter, which dropped any campaign whose name merely
began with those two letters rather than only those using the operator's
`zz` scratch-naming convention (**fixed**; the prefix must now be followed
by a separator, or be the whole name, to count). The third is LinkedIn's
low-CTR rule, which was gated on `ctr > 0 && ctr < 0.3` — excluding a 0% CTR,
the worst case of the very thing it detects, with no "impressions but no
clicks" rule to catch it instead (**fixed**; gated on an impressions floor
like the other three platforms, so a 0% CTR now fires and an unserved
campaign does not).

Meta has three deliberate departures rather than the usual verbatim port. Its
pagination is the first — the legacy BFF silently truncates past 100
campaigns, which is a data-completeness defect rather than a threshold
quirk, so the port paginates fully instead of copying the bug. Its insights
window is the second: the BFF's `getMetaAnalytics` hardcoded
`date_preset=last_30d`, ignoring its own caller-supplied `days` entirely (a
`days=7` request silently got 30 days of spend) — a data-correctness bug,
not a threshold/labeling quirk, so the port renders an explicit
`time_range` from the caller's `days` instead. Its campaign filter is the
third (#707): the BFF kept a campaign only when it delivered or was ACTIVE,
which hid every PAUSED campaign this service creates, so the port lists
PAUSED campaigns too. The account-wide read keeps only ACTIVE ones (#751,
`Orchestrator.keepEnabledAccountWideRows`). A PAUSED
campaign is never sent to the ad-set budget fallback, which counts only
ACTIVE ad sets.

A third, caught by local review rather than the differential diff: the Meta
client's monitor path originally read the bare wall clock (`time.Now()`)
rather than the client's injected clock to compute that `time_range`,
making the request non-deterministic and untestable — LinkedIn's equivalent
`monitor.go` path already used the injected clock. Fixed in `1061e662` to
read the injected clock, with a test (`internal/platform/meta/monitor_test.go`)
pinning the request against a fixed clock the way LinkedIn's
`monitor_test.go` does.

A fourth, caught by round-16 local review: the explicit `time_range` fix
above also silently changed which calendar days a default-window request
covers. Meta's own `last_30d` preset **excludes today** — it is the trailing
30 days as of Meta's last completed reporting day — but the explicit range
`{since: today-(days-1), until: today}` **includes today**, so a `days=30`
request now returns 29 full days plus one partial trailing day instead of
30 full days, biasing pacing toward "underspending" for that partial day.
This is a deliberate, documented divergence, not a defect to fix: it is kept
because it matches the days-1-ending-today convention Google/Reddit's
monitor dispatchers already use, so all four platforms answer "last N days"
identically rather than Meta alone excluding today the way its removed
preset did. (Until 2026-10-05 Reddit only claimed this convention: its
monitor rendered `ends_at` as today's `T00:00:00Z`, copied from the BFF,
which stops the range as today begins, so a `days=N` read covered about
N-1 days. It now renders through `reportRange`, the same renderer
`GetCampaignMetrics` uses, ending at today's 23:00 hour — see the Reddit
scope audit below.) See `fetchAccountCampaignInsights`'s doc comment in
`internal/platform/meta/monitor.go` for the same note next to the code.

A fifth and sixth, both pacing-correctness bugs inherited from the BFF and fixed on
2026-10-13 (LFXV2-2665). **Ad-set budgets**: the BFF read only the CAMPAIGN's
`daily_budget`/`lifetime_budget`, but `CreateCampaign` puts the budget on the AD SET, so
every campaign this service creates had no budget, read `pacing_unknown`, and could never
raise an under- or overspend item. When an admitted campaign has neither campaign-level
budget, the read now makes ONE account-level paged call,
`GET /act_{id}/adsets?fields=id,campaign_id,daily_budget,lifetime_budget,effective_status,start_time,end_time,updated_time,created_time`,
and sums the ad sets' budgets per campaign when every one of them is `ACTIVE` (a CBO campaign
keeps its own budget). Any ad set in another `effective_status` — paused, under a paused campaign,
archived, in review — makes its campaign `pacing_unknown`: the campaign's Insights spend still
includes what that ad set spent in the window before it stopped, and when it stopped is not on the
read, so summing only the active budgets compared spend from more ad sets than the expectation
covered (a false overspend). It fails closed: daily and
lifetime ad sets mixed under one campaign, an active ad set with no budget or an explicit
`null` one, and any answer that cannot be trusted whole — the 20 × 500 page cap hit, a body
that fails `identityjson`, an unattributable or repeated row — leave the campaigns that
needed it `pacing_unknown`, never paced against a partial sum — a syntax-invalid 2xx body
included, which the client hands back undecoded (`rawBody`) so it lands here rather than as a
transport error; only a failed request fails the endpoint. **Account currency**: the BFF divided every minor-unit budget by 100, so a
JPY/KRW budget read 100x too small (and its campaign as wildly overspending). One
`?fields=currency` read per request now supplies the offset the create path uses (1 for
zero-decimal currencies); a currency outside the supported map leaves budgets unknown.
The FLIGHT is on the ad set too, so the same read supplies it: when every active ad set
shares one `start_time`/`end_time` window it becomes the row's flight and a lifetime budget is
paced on it; differing or unreadable windows leave the budget `pacing_unknown`, daily or
lifetime, since both are paced against the flight's days. An unknown budget arrives as 0/0, which the rules already report
as not computable, and a negative campaign-level budget is unreadable rather than "no budget".
Meta's action-item text now prints money as "N.NN in account currency", like X's, instead of `$`;
since #435 Google, Microsoft and Reddit do too, all through the shared `rules.accountMoney`.
**Lifetime pacing paces the window** (CBO and ABO alike): spend is the last `days` only, so the
expectation is now the lifetime budget spread over the flight (end date inclusive — a Meta
`stop_time`/`end_time` at exactly midnight ends the flight on the day before, `endDateOnly`) times the
window's flight days — LinkedIn's proration — instead of the plan since the flight started, which
read a 9,000 / 90-day campaign on day 60 with `days=7` at ~12% when it was on plan. A window the
flight does not overlap is `pacing_unknown`, and so is an open-ended lifetime flight (no end date:
no length to spread the budget over — reading it as "ends today" expected the whole budget at
once). **Daily pacing counts the flight's days too**: `BudgetDay` times the days of the window the
flight ran on (start and end inclusive; an unreported date is the window's own edge), not
`BudgetDay × days` — a campaign started 7 days ago at full budget read ~23% on `days=30`. **One
window**: the read stamps the Insights `since`/`until` it SENT on every row
(`MetricsWindowStart`/`MetricsWindowEnd`), and `EvaluateMetaMonitor` takes no clock and paces
against exactly those days; it used to take a `now` captured before the read, which a request
crossing UTC midnight put one day away from the spend. A row with no window is
`pacing_unknown`. Flight timestamps are parsed whole (Graph's `-0700` layout or RFC 3339) and
anything else — `"2026-10-01garbage"` included — is an unreadable date. See
[2026-10-13-LFXV2-2665-meta-monitor-budget-currency.md](../log/2026-10-13-LFXV2-2665-meta-monitor-budget-currency.md).

**Reddit's lifetime pacing paces the window too since #1235**, and Meta and Reddit now share
Google's and Microsoft's two other rules: a PAUSED campaign reads `pacing_unknown` and raises no
item, and so does the pacing of a campaign that started today or yesterday (UTC). See
[Service Rules](../code/internal-service-rules.md).

## Correctness bugs found during local differential verification

Local OLD-vs-NEW verification (Google only, so far) surfaced three real port
defects, since fixed:

1. `internal/platform/googleads/monitor.go`'s `ListAccountCampaigns` GAQL
   query was missing the `advertising_channel_type`, `status`, and
   `metrics.impressions > 0` filters that
   `campaign-metrics.service.ts`'s `getMonitorData` applies — without them
   the query returns every campaign the account has ever run (including
   years of `REMOVED` history), not just currently active ones. That
   `impressions > 0` filter also hid a project's own recorded campaigns
   until they served, and every create starts PAUSED, so the
   project-scoped read now goes through `ListAccountCampaignsIn` instead
   (#744): only the recorded ids, with unserved ones returned at zero.
   The account-wide read dropped the filter too (#751): it asks for
   `campaign.status = 'ENABLED'` and adds the unserved enabled campaigns the
   same way.
2. `monitorAccount`'s totals fallback summed the raw pre-rule-engine rows
   (`metricsRows`) instead of the post-filter rows the response's
   `campaigns` array actually contains (`rows`) — a rule engine like
   `EvaluateGoogleMonitor` drops "zz"-prefixed campaigns, so the two counts
   disagreed by exactly that many campaigns.
3. `AccountMonitorTotals.conversions` was declared `Int64` in both the Goa
   design and the domain model, truncating every row's fractional
   conversions before summing. The per-campaign `conversions` attribute was
   already `Float64` — the totals field is now `Float64` too, matching the
   BFF's plain float sum in `aggregateTotals`.

**LinkedIn does not have the Google-class defect.** Its campaign list,
`fetchAccountCampaignList` in `internal/platform/linkedin/monitor.go`, already
scopes the finder to `search=(status:(values:List(ACTIVE,PAUSED)))`, so it
never returns the account's archived or removed history. What has NOT been
done for LinkedIn is a full Reddit-style audit (below) of the rest of the read
against the BFF — window, endpoint and rule-input classes — so treat that as
outstanding rather than as a clean bill.

**Reddit has (2026-10-05, LFXV2-2665 Track M3).** Outcome: no Google-class
scope defect. The read's only campaign filter — `configured_status` ACTIVE
or PAUSED — matches the BFF's `activeCampaigns` filter exactly, and the
report is scoped per campaign. The audit did find, and fixed, five defects
of other classes in `internal/platform/reddit/monitor.go` and
`internal/service/rules/monitor_reddit.go`:

1. **Window.** `ends_at` was today's midnight (the BFF's rendering), so the
   read stopped as today began and contradicted the inclusive-of-today
   convention claimed above. Now rendered by `reportRange`, ending at the
   final day's 23:00 hour (the spec allows only hourly granularity; whether
   Reddit treats that hour as inclusive is still unverified, as it is for
   `GetCampaignMetrics`). Pinned by a fixed-clock test.
2. **Unverified endpoint.** The per-campaign report used the BFF's nested
   `POST /ad_accounts/{a}/campaigns/{c}/reports`, which nothing in this repo
   verifies. It now uses the one spec-verified operation,
   `POST /ad_accounts/{a}/reports`, with `GetCampaignMetrics`' own body
   (`CAMPAIGN_ID` as a field and a breakdown (#167), `filter: campaign:id==<id>`),
   one call per campaign at the existing concurrency limit of 5. One account
   report broken down by `CAMPAIGN_ID` was considered and not taken: it
   would depend on report pagination for completeness, and this repo has not
   verified the pagination envelope's fields, so an unfollowed page would
   read as a campaign's zero. Each row is attributed by its returned
   `campaign_id` (the shared `sumReportRows` provenance check), an
   unattributable row fails that campaign (`FetchFailed`) rather than being
   credited, and every row is summed — it used to read `metrics[0]` only.
3. **Campaign-list pagination.** `apiResponse` dropped the pagination
   envelope, so only the first page of campaigns was ever monitored. The list
   (and each report) now follows `pagination.next_url` — same-origin only,
   since following it sends the bearer token — and fails with an error, never
   a truncated list, at a 50-page cap, on a repeated page, or on a campaign
   returned twice. Mirrors Meta's pagination fix above. `next_url` itself is
   Reddit's v3 convention but is **not** verified by this repo; a response
   without it is a single page, which is the old behaviour.
4. **goal_type.** `goal_value` was read as a lifetime budget whatever
   `goal_type` said, so a `DAILY_SPEND` campaign's daily cap was prorated
   across its flight and spending exactly the cap read as overspending.
   `LIFETIME_SPEND` now sets `TotalBudget`, `DAILY_SPEND` sets `BudgetDay`
   (paced as `BudgetDay` × the window's days clipped to the flight, as
   LinkedIn's daily branch does), and any other or absent `goal_type`
   sets neither, so the row is `PacingUnknown` rather than a guess.
5. **Duplicate HIGH alert.** Keying the underspend item off the label
   (`#3021`) made a zero-delivery campaign raise both the zero-delivery HIGH
   item and an "Underspending at 0%" HIGH item. The underspend item is now
   suppressed exactly when the zero-delivery item fired at 0%. This is
   narrower than the BFF's `pacingPct > 0`: a CPC campaign with impressions,
   no clicks and so no spend paces at 0% without triggering zero-delivery,
   and still alerts as underspending.

Deviations from the BFF kept on purpose: `days` is validated strictly
(7–90, 400 outside it) rather than clamped; account totals are the row sum,
which excludes ARCHIVED/DELETED campaigns the BFF's account-wide report
counted (`#3022`); report numbers are strictly typed (a non-integer or
missing metric fails the campaign rather than reading as 0); and every
upstream campaign id must pass the `accountIDRe` charset guard before it is
interpolated into the report filter.

A fourth issue, flagged by automated PR review rather than the differential
diff: the four `account_id` payload attributes had no `MinLength`, `Pattern`,
or `MaxLength` — `Required()` only gates JSON-key presence, not shape — so an
empty or malformed id passed Goa's own validation and reached the platform
client, which fails with an opaque upstream error instead of a clean 400.
Verified reachable on three of the four dispatchers: LinkedIn's and Meta's
`ListAccountCampaignMetrics` pass `account_id` straight to the platform
client with no check at all, and Reddit's `resolveMonitorClient` mismatch
guard (`internal/dispatch/reddit.go`) skipped its own check entirely when the
incoming id was empty (`want != "" && got != "" && ...`) — no longer true as
of round-17 review: both sides are now guaranteed non-empty before this guard
runs (`reddit.ValidateAccountID` upstream, `resolveRedditClientWithCreds`'s
own empty-account-id refusal), so the emptiness conditions were dropped as
dead code and the guard is now a plain equality check. Google is the one
exception — `gaqlSearchForCustomer` already rejects non-digit ids downstream
with a clear error — but still gained the same design-layer guard for
symmetry. Fix: `MaxLength(64)` on all four. LinkedIn (`^[0-9]+$`) and Meta
(`^act_[0-9]+$`) get `Pattern` instead, reusing the same patterns their
existing `*ConnectionConfig` types already enforce — the regex itself already
rejects an empty string, so a separate `MinLength(1)` would be redundant
there.

Google and Reddit initially got `MinLength(1)` rather than a design-layer
`Pattern`, on the reasoning that their regexes — Google's `customerIDRE`
(`internal/platform/googleads/client.go`, `^[0-9]+$`) and Reddit's
`accountIDRe` (`internal/platform/reddit/client.go`, `^[A-Za-z0-9_]+$`) —
were owned and enforced inside the platform client package itself, and that
duplicating them at the Goa design layer would create two definitions of
"valid Google/Reddit account id" that could drift apart silently. Under that
design, their `MinLength`/`MaxLength`-only attributes still admitted a
malformed-but-nonempty id (e.g. `"abc"` for Google, which is digits-only
upstream) past Goa entirely, unlike LinkedIn/Meta's `Pattern`. Rather than
leave that id to reach `gaqlSearchForCustomer`'s or Reddit's own unsentineled
shape error — which `classifyDiscoveryError`'s default arm maps to an opaque
503 — each dispatcher's `ListAccountCampaignMetrics` validated the shape
itself (`googleads.ValidateCustomerID`; Reddit's existing `accountIDRe` check
inside `ListAccountCampaigns`) and wrapped the failure in a new sentinel,
`domain.ErrAccountIDMalformed`, which `classifyDiscoveryError` maps to 400.

A follow-up local review round closed the equivalent gap for LinkedIn/Meta's
non-HTTP callers: `LinkedInDispatcher.ListAccountCampaignMetrics` and
`MetaDispatcher.ListAccountCampaignMetrics` previously relied entirely on
Goa's `Pattern` and passed `account_id` straight to their platform clients
with no dispatcher-level check, so a caller that bypasses the HTTP layer
(a test, or a future non-HTTP entry point) hit the same unsentineled 503
Google/Reddit had. Both dispatchers now call a new exported
`linkedin.ValidateAccountID` / `meta.ValidateAccountID` (each reusing that
package's existing `accountIDRE`) before resolving any credential, wrapping
a shape failure in `domain.ErrAccountIDMalformed` — the same defense-in-depth
pattern Google/Reddit already had.

A later round reversed the "ownership, not precedent" decision above: Google
Ads and Reddit's `account_id` attributes now carry `Pattern(`^[0-9]+$`)` and
`Pattern(`^[A-Za-z0-9_]+$`)` respectively, mirroring `customerIDRE`/
`accountIDRe` exactly and dropping `MinLength(1)` (the pattern itself already
rejects the empty string). The drift risk the original reasoning worried
about is real, but the fix is a guard, not avoidance: none of the four
attributes carries `MinLength` any more, and
`internal/apivalidation/monitor_account_id_drift_test.go` asserts each design
`Pattern` and its platform-package counterpart classify the same ids
identically, so the two copies cannot silently separate.

Net effect: all four platforms answer a malformed id with a clean 400 at the
Goa design layer for an ordinary HTTP caller (Goa never calls the handler).
Every dispatcher's own shape check — `googleads.ValidateCustomerID`,
`linkedin.ValidateAccountID`, `meta.ValidateAccountID`,
`reddit.ValidateAccountID` — still runs too, wrapping a failure in the same
`domain.ErrAccountIDMalformed`; it is now uniform defense-in-depth for a
non-HTTP caller that bypasses Goa entirely on any of the four platforms,
not the primary gate for two of them.

## Trust boundary: `{project_id}` no longer means "or the system fallback"

Google Ads (since #591), LinkedIn (since #581), Meta and Reddit (since #615) are the exceptions:
see "Google Ads: read with the credential configured for the account", "Meta and Reddit: the same
rule" and "LinkedIn: campaign-scoped, served from the system row's grants" below.

Round 15 documented, without fixing, a credential-scope gap: `{project_id}`
in these URLs meant "whose credential resolves the platform client," and
that resolution walked the same fallback chain (`resolve` →
`resolveWithFallback` → `systemConn`) discovery already used — so a project
with no connection of its own for a platform was served the shared LF system
credential, and could read another project's spend/budget/campaign data for
any account id that credential reaches. Round 16 escalated this to Critical
because these four endpoints are externally routed (this branch's
`httproute.yaml`/`ruleset.yaml` chart changes), and fixed it for
Google/LinkedIn/Meta by adding a parallel "owned discovery" resolver per
platform (`resolveOwnedGoogleAdsDiscoveryClient`, since replaced by
`resolveGoogleAdsMonitorClient` in #591, `resolveLinkedInOwnedDiscoveryCredentials`,
`resolveOwnedMetaDiscovery`)
that refuses the system fallback the way `resolveOwned`
(`internal/dispatch/creds.go`) already does for the adoption flow. At the time,
a project with no connection of its own got `domain.ErrNotFound` → 404 via the
existing `classifyDiscoveryError` arm, before any account id was even
considered. That refusal is history for the monitors that became project-scoped:
Google's (#591), LinkedIn's (`resolveLinkedInMonitorCredentials`, #581) and
Meta's (`resolveMetaMonitorClient`, #615) now ALLOW the system fallback for the
monitored account, and keep the 404 only for an account the system row does not
serve (sections below).

Round 17 review found the round-16 fix incomplete: Reddit's
`resolveMonitorClient` still resolved via `d.creds.resolve` (the fallback-
permitting resolver), relying solely on an accountID-equality check against
the resolved connection's own account to constrain access. That check
constrains *which* account is read, not *whose* credential is lent — a
project with no Reddit connection of its own that supplied the shared LF
system account's id (recoverable from its own past campaigns'
`redditCreationAccountID`, if it ever dispatched through the fallback) still
satisfied the equality check and was served every campaign on that shared
account. Fixed the same way as the other three: `resolveMonitorClient` now
calls `d.creds.resolveOwned` instead of `d.creds.resolve` (until #615, which
moved it to `credsSource.monitorResolver` once the read was project-scoped).

**Residual exposure, by design, left open:** this fix is scoped to the four
monitor reads only. `ListAccountCampaignMetrics`'s sibling paths — dispatch
(campaign creation) and per-campaign `ReadMetrics` — still resolve *with* the
system fallback on every platform, so a project operating entirely on the LF
system ad account can still create campaigns and read their per-campaign
metrics; it is only the account-wide monitor read that now refuses to serve
that project at all, rather than scoping to what it created (except on Google
Ads since #591, LinkedIn since #581 and Meta and Reddit since #615, which scope to what it created instead). This mirrors
the adoption flow's own precedent and its stated limit: a project on a
shared credential has no "own" account to monitor, the same way it has no
"own" account to adopt into. Google Ads carries a further, unavoidable
residual even for a project WITH its own connection: Google Ads is one shared
customer across every foundation, so the fix closes the system-fallback gap but
cannot by itself make the endpoint project-scoped. Project scoping, below, is
what closes that residual — and, once it existed, what let Google Ads drop the
refusal again (#591, below).

### Project scoping on shared accounts (lfx-self-serve-ops#897)

Resolving the project's own credential decides whose credential reads the
account; it does not decide which campaigns come back. On Google Ads, Meta,
Reddit and X every foundation's connection points at the same upstream
account, so an account-wide read handed a `campaign_manager` of one project
every other foundation's campaigns, budgets and spend. That was true through
the BFF and on a direct call alike: the gateway check is `campaign_manager`
on `project:{project_id}` and nothing else, and this service only verified
identity.

The four monitors (five since LinkedIn joined with #581) are now project-scoped inside the service, for every
caller (ROOT included), at one choke point mirroring
`Orchestrator.ReadKeywordPerformance`:

1. `scopeAccountMonitor` first runs the dispatcher's `MonitorScopePrecheck`:
   the credential-free refusals its own read would answer with 400 — every
   platform's `account_id` shape check, and on X the `TWITTER_METRICS_ENABLED`
   gate (`twitterMonitorPrecheck`, shared with `resolveTwitterMonitorClient`).
   Without it a disabled X monitor answered 200 empty or 409 depending on what
   the project had recorded. Then it reads the project's campaign scope from
   SQL (`projectCampaignScope` → `ListProjectPlatformCampaignIDs`, filtered on
   `project_id`). The requested-account guards on Meta, Reddit and X need the
   stored connection, so they still run after the scope: a wrong `account_id`
   there gets 200 empty or 409 before it can reach their 400. LinkedIn orders
   this differently: with a non-empty scope, `scopeAccountMonitor` resolves the
   read's connection (`MonitorScoperForConnection`, i.e.
   `resolveLinkedInMonitorCredentials`) BEFORE `MonitorScopeForAccount`, so any
   refusal of that resolution comes before a recorded-account 409. Which refusal
   depends on the connection that resolves for `account_id`: the project's own
   when it is configured for it, else the LF system row when that row's default
   account or a grant is `account_id` (so a project with its own account can
   still read a granted one), else the project's own row again, which then
   refuses a different account with its 400; the system row resolving for an
   account it does not serve is the 404 (`TestLinkedInMonitorScopeByConnection`).
   An empty scope is still 200 empty on LinkedIn too.
2. An empty scope answers 200 with an empty monitor before any upstream call
   and before the connection is resolved — so a project with no campaigns and
   no connection gets 200, not 404, as the insight reads already do. On X it
   also skips the saved-report read, the campaign list and any submission.
3. The dispatcher's `MonitorScopeForAccount` checks each entry's recorded
   creation account against `account_id` with the same provenance helpers the
   insight reads use (`googleAdsScopeForCustomer`, `metaScopeForAccount`,
   `redditScopeForAccount`, `twitterScopeForAccount`). On Google Ads and X the
   monitor is stricter than those reads: `requireRecordedMonitorProvenance`
   also refuses a row that records no creating account, as Reddit's helper
   does, because their ids are unique only within an account and the monitor
   may read an account the row was never created under. ANY mismatch fails the
   read closed — a partly matching scope is never reduced to the matching ids,
   because the response has no field that could disclose the omission.
   The project's SOFT-DELETED campaigns (`ListProjectPlatformDeletedCampaignIDs`)
   join the set too, because a local delete does not stop the upstream campaign
   and the monitor is where one still spending shows up. Each is checked on its
   own, by the same helper and the same rule as the live rows: it is kept
   unless it does not fit `account_id` — a recorded account that differs (on
   Google Ads, Reddit and X, also none recorded; Meta treats an unrecorded
   account as unknown and proceeds), or an id the platform cannot read — and
   then it is dropped and logged, never a 409: a deleted row cannot be
   re-dispatched or reconciled, so that refusal would have no remedy. A
   deleted campaign another project has taken over is left out in SQL (the
   query's `NOT EXISTS`): the per-platform binding indexes cover live rows only,
   so another project can adopt a campaign after this one deleted it, and from
   then on it is that project's. Another project's row takes it over when it is
   live OR bound the id later whatever its status, so the adopter deleting its
   own row too does not hand the campaign back. "Bound later" compares
   `platform_bound_at` (migration `000048`), falling back to `created_at` for
   rows with no stamp; `created_at` alone is the dispatch CLAIM time, and a
   dispatch that binds an existing upstream campaign can claim before another
   project's adopt-then-delete and bind after it. The empty-scope answer in step 2 therefore needs both lists empty.
4. The unchanged account read runs. After ALL upstream work (including the
   report-backed monitor's best-effort currency read), `revalidateAccountMonitorScope`
   reads live and eligible deleted bindings together with
   `ListProjectPlatformMonitorCampaignIDs`: one SQL statement, hence one database
   snapshot, with the same latest-owner predicate as the deleted precheck. Repeating
   the two precheck queries would keep an originally live id if a delete/adopt
   committed between them. A lookup error fails closed, without returning rows.
   Revalidation also returns an error, rather than panicking, if the dispatcher is
   missing or does not implement `AccountMonitorScoper`; it never authorizes ids
   without a scoper, even if a caller bypasses the normal `scoped` guard.
   The dispatcher rechecks each candidate's account provenance; an entry it now
   refuses is omitted. The final set is intersected with the initial authorization,
   never widened to campaigns acquired during the read. Only rows in that
   intersection are kept, BEFORE the rule engine and `monitorTotals`, so action
   items and totals describe the same rows. Regression coverage blocks both monitor
   paths during the upstream read, transfers ownership, then completes the read;
   it also covers a transfer between precheck queries and during X's currency read.
   This catches transfers committed before the final snapshot; it does not lock
   ownership until response delivery or claim to serialize reads with transfers.
5. Migration `000049` adds the non-unique, all-status
   `idx_campaigns_platform_campaign_history (platform, platform_campaign_id)`
   concurrently. The existing live-only binding indexes cannot support the
   historical takeover lookup. Binding uniqueness and soft-delete semantics stay
   unchanged.

The 409s are mapped by `classifyMonitorError` (`connection_monitor.go`), with
`classifyInsightsErrorFor`'s arm order and remedies: provenance mixed, then
unknown (Google Ads, Reddit and X — they refuse a row that records no creating
account), then mismatch, then an unreadable stored id. Google, LinkedIn, Meta and Reddit
answer `AccountMonitorScopeConflictError` and X its own
`AccountMonitorConflictError`, each with a required `reason`
`campaign_account_mismatch` or `campaign_scope_invalid`. Neither is the shared
`ConflictError`, whose published example (`already_exists`, a connection
collision) is a response no monitor returns. The arms apply only
to those five platforms, so Microsoft can never produce a 409 its design does
not declare.

The shared-tenancy marker is the OPTIONAL capability
`service.AccountMonitorScoper`, implemented in
`internal/dispatch/account_monitor_scope.go` by the five shared-tenancy
dispatchers (LinkedIn since #581, whose LF system credential reaches several
foundations' accounts through its grants) and by no others. Microsoft's tenancy
is not yet recorded
([architecture.md § Account Tenancy](../../architecture.md#account-tenancy)),
so it keeps the account-wide read. X's saved report
(`account_monitor_reports`) still stores the account-wide rows; only the
response is filtered, and the report's `metrics_as_of`, window and
`metrics_pending` are returned unchanged.

### Account-wide read (#672; every campaign manager since #748; ENABLED only since #751)

`scope=account` on the five scoped monitors skips the project scope, and on
Microsoft (which has no project scope) selects the same view (#751): every
campaign ENABLED now on the account comes back, whether or not it served in the
window, with rules over all of them and totals over the whole account (#784,
below) (Google Ads still hides the
operator's "zz" scratch campaigns), and
each row carries `recorded_project_id` from
`CampaignRepository.RecordedCampaignOwners`. Of the rows recording the id
(live, else the latest binding), the first whose provenance fits the account
labels it, else the first recording no account (a pre-stamping LFX row); one
confirmed under a different account never does, since Reddit and X ids are
unique only within an account. Each record is classified by the dispatcher's
`AccountMonitorProvenanceClassifier` (match / unknown / foreign), not inferred
from its scoper's errors, and `service.RecordedProjectsByID` ranks them.
Absent for a campaign created outside LFX. A
failed label lookup fails the read rather than labelling every row
"outside LFX". The precheck still runs.

**Enabled only (#751).** On 11 Dec 2026 Shiv and Misha decided that Monitor and
Optimize show every campaign enabled now on the picked account, whoever created
it, and no paused one. `Orchestrator.keepEnabledAccountWideRows` keeps a row
only when its status is the platform's enabled status
(`accountWideEnabledStatus`, compared case-insensitively): `ENABLED` on Google
Ads, `ACTIVE` on LinkedIn, Meta, Reddit and X, `Active` on Microsoft (so
`Paused`, `BudgetPaused`, `BudgetAndManualPaused` and `Suspended` are left
out). A row whose fetch failed is kept or dropped by its status like any other.
Both the live and the report-backed account-wide reads apply it before labelling.
Google Ads also asks for ENABLED campaigns upstream: `ListAccountCampaigns`
replaced `metrics.impressions > 0` with `campaign.status = 'ENABLED'` and
`campaign.serving_status != 'ENDED'` (an ended campaign stays ENABLED; Meta and X
list theirs as before) and adds
an attribute-only query (no `segments.date`), as `ListAccountCampaignsIn` does
for the scoped read (#744), so an enabled campaign with no delivery in the
window is returned at zero. This replaced Meta's `dropUndeliveredPausedMetaRows`
(#707), which left out only PAUSED campaigns that had not delivered. The
project-scoped read is unchanged and still lists the project's own paused
campaigns, and Microsoft's read without `scope` still lists every live campaign.
Microsoft's `scope=account` is admitted exactly as on the other platforms, and its
labels are ranked by `MicrosoftDispatcher.MonitorProvenanceOf`
(`microsoftCreationAccountID`): Microsoft campaign ids are unique only within an
account, so a same-id record from another account never labels the row.

**Totals cover the whole account (#784).** The list stays enabled-only, but on
14 Dec 2026 Misha decided that the account-wide KPI totals cover all of the
account's delivery in the window, whatever each campaign's status now, so they
match the platform's own UI. (Prod case: LinkedIn LF Events, 30 days, listed no
campaign and totalled $0 while Campaign Manager showed $969.81 from two
COMPLETED ad sets.) Each dispatcher puts an account-level figure on
`AccountMonitorRead.AccountTotals` / `ReportedAccountRead.AccountTotals`
(`model.AccountDeliveryTotals`), read before any status filter;
`Orchestrator.filterAccountWideRead` keeps it on the account-wide read and
`buildAccountMonitor` uses it for `spend`, `impressions`, `clicks`,
`conversions` and `unmeasured_campaigns`. `campaign_count` stays the length of
`campaigns`, and the rule engine and action items still see only the listed
rows. A project-scoped read drops the figure (on a shared account it holds
other foundations' spend) and still sums its own rows.

| Platform | Totals source | Extra upstream call |
|---|---|---|
| LinkedIn | the whole Ad Analytics pivot=CAMPAIGN map the read already makes (filtered by account only), including campaigns missing from the ACTIVE/PAUSED list (`linkedin_analytics_pivot`) | none |
| Meta | every row of the account-level Insights read (`level=campaign`, unfiltered), including campaigns the campaign list does not return; an unparseable row counts as unmeasured (`meta_insights`). `conversions` only behind `META_MONITOR_CONVERSIONS_ENABLED`, summed over every campaign `ReadAccountConversions` measured (#1183) | none; with that flag, one paged ad set read and one paged Insights `actions` read, both best-effort |
| Google Ads | `SELECT customer.currency_code, metrics.* FROM customer` over the same window, every status and channel (`google_customer_metrics`); the account read itself asks only for ENABLED, not-ENDED campaigns | one GAQL query, account-wide read only |
| Reddit | one report with the CAMPAIGN_ID breakdown and no campaign filter (`reddit_account_report`); the account-wide read's own reports cover ACTIVE campaigns only (#1178), so its `listed_rows` fallback leaves out what paused campaigns delivered. Its completeness rests on the report's unverified pagination envelope (see the guard below) | one report, account-wide read only |
| Microsoft Ads, X | every row of the finished account-scoped report (`account_report`) | none |

Google's and Reddit's extra read is the optional
`service.AccountDeliveryTotalsReader`, which the orchestrator calls only on the
account-wide read (recorded as `read_account_delivery_totals`), over the window
the account read reported (`AccountMonitorRead.Window`, resolved once by the
dispatcher), so rows and totals cover the same days even across UTC midnight. It
is best-effort: on failure it is logged and the orchestrator falls back to
summing every listed row before the status filter (`listed_rows`), as it does
whenever a dispatcher supplies no figure, and on a report-backed platform before
the first report finishes. An account-level figure below the listed rows' own
sum (fewer impressions or clicks, or less spend) is distrusted the same way, so
a short Reddit report can never undercut the campaigns the read measured.
`unmeasured_campaigns` never under-reports: an accepted figure keeps its own
count; the listed sum standing in for a distrusted figure takes the larger of
the two counts and at least 1, and standing in for a failed Google/Reddit read
at least 1. When no campaign is listed, the response currency comes from the
account-level read (Google's `customer.currency_code`), else from the
dispatcher's `AccountCurrencyReader` (LinkedIn's `GET /adAccounts/{id}`
`currency`, read only in that case), best-effort. Each account-wide read logs
one INFO line, "account monitor: account-wide read", with the platform,
project, rows listed, a count per status, rows kept, the totals source and its
unmeasured count; like the other monitor logs it leaves the account id out. Self-serve reads `totals` for the KPI strip, but at
lfx-self-serve v1.0.366 every panel shows its empty state instead of the KPI
strip when `campaigns` is empty, so an account with no enabled campaign needs a
self-serve change to show these totals.

Admission (`ConnectionService.admitAccountWideMonitor`): 400 while
`ACCOUNT_MONITOR_ACCOUNT_SCOPE_ENABLED` is not exactly `true` or `scope` has
another value; otherwise admitted for any caller the project-api gateway rule
admitted (`campaign_manager`). Until #748 it also required `global_marketing_ops`,
in the service and as two extra gateway checks on any `/account-monitor`
request carrying a `scope` key. #748 dropped both: on 11 Dec 2026 Shiv and
Misha decided that self-serve's Monitor and Optimize tabs show every campaign
on the ad account the operator picks, to everyone with campaign access, since
foundations and ad accounts do not map one-to-one. That knowingly widens #897's
project scoping. The flag is the switch that withdraws the read.

### Google Ads: read with the credential configured for the account (#591)

The refusal above left every campaign created through the LF system account —
every campaign of a project with no Google Ads connection of its own, and every
campaign while `LFX_FORCE_SYSTEM_ADS_ACCOUNT` is on — impossible to monitor: the
create used the system row, the monitor refused it, and a project with campaigns
got a 404. Project scoping removed the reason for the refusal on Google Ads: the
read is reduced to the campaigns this service recorded for the project, and
`MonitorScopeForAccount` refuses any recorded under a different customer than
`account_id` or under none. That is the footing `ReadKeywordPerformance` and
`ReadAudienceInsights` already accept the fallback on.

- **Credential.** `resolveGoogleAdsMonitorClient` resolves through
  `credsSource.resolveExisting` with `account_id` as the creation account, the
  rule every operation on an existing campaign follows: the project's own row
  when it is configured for `account_id`; otherwise the LF system row when that
  one is; otherwise the project's own row again, as before #591 (scoped like any
  read). The system credential reads no other customer: when the fallback row is
  what resolved, for a customer it is not configured for, the read keeps the 404
  and makes no upstream call. Because `resolveExisting` does not consult
  `forceSystemPaidAds`, the same customer resolves the same way with the flag on
  or off.
- **Disconnected projects.** `resolveExisting` falls back to the system row when
  it is configured for `account_id` even after a project explicitly disconnected
  its own connection, so such a project can still monitor its own
  system-created campaigns. Pause and per-campaign metrics already behave this
  way, and the read is still reduced to the project's own campaigns.
- **Optional `account_id`.** Self-serve takes the account id from the project's
  connection, which a project on the system account does not have. Omitted,
  `Orchestrator.DefaultMonitorAccount` names it from this service's own rows: the
  one customer the project's live campaigns record (its soft-deleted ones only
  when it has no live ones), through the optional `AccountMonitorDefaulter`
  capability, which Google Ads and LinkedIn (#581) implement. The response's `account_id`
  names it. No campaigns gives an empty monitor with an empty `account_id` and no
  upstream call. Live campaigns under more than one customer, or none recording
  one, give the 409 `campaign_account_mismatch` — the same 409 naming either
  customer gives, so the remedy is re-dispatching or reconciling them onto one.
  LinkedIn differs when no live campaign records an account: omitting `account_id`
  is that 409, but naming the account recovers the read, because LinkedIn's scope
  keeps unrecorded campaigns on the project's own connection and omits them on the
  LF system credential (below).
  Soft-deleted campaigns (consulted only when there are no live ones) are judged
  one at a time, as `scopeAccountMonitor` judges them: one recording no customer
  is skipped, and with several customers the one recorded most is named (ties to
  the lowest id). A deleted row cannot be re-dispatched, so it never causes a 409.
- LinkedIn followed with #581 once its monitor was campaign-scoped, and Meta and
  Reddit in #615 (both below).

### Meta and Reddit: the same rule (#615)

Creates on Meta and Reddit fall back to the LF system account too, so the same
refusal left every campaign a project without a connection of its own created
there unmonitorable (prod `tlf`, 17 Nov: 404 on both). Both monitors were already
project-scoped (`metaScopeForAccount`, `redditScopeForAccount`, with the 409 on a
provenance mismatch), so the Google rule applies unchanged:

- **Credential.** `resolveMetaMonitorClient` (Meta) and `resolveMonitorClient`
  (Reddit) resolve through `credsSource.monitorResolver(account_id)`, which Google's
  `resolveGoogleAdsMonitorClient` now shares: `resolveExisting` keyed on the
  monitored account, plus the 404 (`noOwnConnection`, before any client is built
  or request sent) when the LF system row is what resolved for an account it is
  not configured for. Same behaviour with `LFX_FORCE_SYSTEM_ADS_ACCOUNT` on or off,
  and for a disconnected project, as on Google.
- **Account guard.** `requireMetaManagedAccount` and Reddit's equality check still
  run, now against whichever row resolved; an account neither row is configured
  for resolves the project's own row and is refused by them as before.
- **Unchanged.** A project with its own connection on `account_id` reads with its
  own credential. A project with nothing recorded gets the empty 200 with no
  upstream call (the orchestrator answers before the dispatcher runs).
  `account_id` stays required: only Google and LinkedIn implement `AccountMonitorDefaulter`.
- Tests: `internal/dispatch/{meta,reddit}_monitor_fallback_test.go`, modelled on
  `googleads_monitor_fallback_test.go`, including a read through the orchestrator
  where the shared account also holds another foundation's campaign, which is not
  returned.

### LinkedIn: campaign-scoped, served from the system row's grants (#581)

LinkedIn joined the project-scoped monitors with #581. The LF system LinkedIn row now carries
operator-installed account grants (migration 000058), so one system credential reaches several
foundations' ad accounts, and an account-wide read through it would show one foundation another's
campaigns. `LinkedInDispatcher` implements `service.AccountMonitorScoper` and
`AccountMonitorDefaulter` (`account_monitor_scope.go`), mirroring Google Ads:

- `ReadAccountMonitor` resolves through `resolveLinkedInMonitorCredentials`: `resolveExisting` keyed
  on `account_id`, so the project's own connection serves its own account, and the system row serves
  its default account or a grant (a grant-scoped copy). The system credential naming any other
  account keeps the 404; a project's own connection naming another account keeps
  `ErrAccountNotManagedByConnection`.
- `MonitorScopeForAccount` refuses a recorded campaign from another account and a malformed id.
  `account_id` is optional; omitted, it is the one account the campaigns record.
- A campaign that records no creation account (created before accounts were stamped) depends on
  the connection serving the read (#628), through `service.AccountMonitorConnectionScoper`:
  `MonitorScoperForConnection` resolves the read's credential once, before the scope is judged and
  again for the post-read revalidation. On the project's OWN connection such a campaign is kept, as
  belonging to that connection's account: `requireLinkedInManagedAccount` has proven the account
  is `account_id`, and that is what the monitor assumed before #581, when it read the own account
  whole. On the LF system row it is omitted and logged, not a 409: the shared credential cannot
  prove the id is this project's, and the response has no field to report omitted campaigns in. A
  recorded mismatch still fails either way. A credential that cannot be resolved fails the read
  with the error `ReadAccountMonitor` would return (no connection 404, connection not usable,
  account not managed by the connection), at the scope step and again at revalidation; it no
  longer falls back to the system rule, which omitted every unrecorded campaign and so answered an
  empty monitor before the read could report the failure. A project with no campaigns still gets
  its empty monitor before any credential is resolved.
  Omitting `account_id` when no live campaign records one stays a 409
  (`MonitorAccountForScope` has no ctx to resolve a connection); a caller on its own connection
  names its account, as it had to before #581.
- The method declares `AccountMonitorScopeConflictError` (409) and `classifyMonitorError` answers it.
- Behaviour change for a project with its OWN LinkedIn connection: its monitor now shows only the
  campaigns this service recorded for it, not every campaign on its account. Hand-built campaigns
  reach the monitor by adoption (#581 decision memo, Q3): `global_marketing_ops` lists them with
  `GET .../linkedin-ads/adoptable-campaigns?account_id=` and binds one with adopt-campaign's
  `account_id`, which reads through the system row's default account or a grant and records that
  account, so the scope then includes it (behind `LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED`).
- LinkedIn audience insights follow the same resolution, keyed on the account the scope records
  (`linkedInScopeAccount`); served from the system row, every campaign must record that account.
- #615's acceptance is pinned end to end in `internal/dispatch/linkedin_monitor_fallback_test.go`,
  through the real dispatcher, orchestrator and `ConnectionService`: two projects with no
  connection of their own on the shared system account each get only their own campaigns and
  metrics, with `account_id` omitted and named in the response; nothing recorded is an empty
  monitor with no upstream call.

### Expected interaction with `LFX_FORCE_SYSTEM_ADS_ACCOUNT`

Google Ads (since #591), LinkedIn (since #581), Meta and Reddit (since #615) no
longer behave this way (above); the rest of this section applies to the other platforms.

The `resolveOwned*` resolvers above never consult `forceSystemPaidAds`
(`internal/dispatch/creds.go`) — deliberately: an account-monitor read must
never answer with another tenant's spend, so it resolves only the project's
own connection regardless of that flag. In a deployment running with
`LFX_FORCE_SYSTEM_ADS_ACCOUNT=true` this means monitor reads behave
differently from the create path on the same project: a project with no
connection of its own still gets the endpoint's ordinary no-connection
404 rather than falling through to the system account the create path uses,
and a project WITH its own connection resolves credentials for its own
account, which will not see campaigns actually living on the forced system
account (on Microsoft and X the account-id guard turns this into a
400 `ErrAccountNotManagedByConnection` instead). Neither outcome is a
monitor-endpoint bug — read it as this flag's forced-system deployments
trading monitor visibility for the create path's convenience, not as a
regression to chase (round-19 review).

## Correctness bugs found during PR review

Three more real defects, caught by automated PR review rather than the
differential diff, since fixed:

1. All four `EvaluateGoogleMonitor`/`EvaluateLinkedInMonitor`/
   `EvaluateMetaMonitor`/`EvaluateRedditMonitor` ran a `FetchFailed` row's
   placeholder zero-value metrics through pacing/action-item evaluation
   instead of skipping it — fabricating findings (a bogus "underspending" or
   "no delivery" HIGH item) against a campaign whose metrics call to the
   platform actually failed. Each now checks `FetchFailed` at the top of its
   loop and returns the row unevaluated (still present in the response's
   `campaigns` array, with the flag intact, but excluded from pacing/action
   items). See `AccountCampaignMetrics.FetchFailed`'s doc comment
   (`internal/domain/model/monitor.go`) for the contract this enforces.
2. `googleActionItems`' underspending item text hardcoded a 30-day window
   (`m.BudgetDay*30`) even though the pacing percentage right next to it was
   already computed from the caller's real `days` parameter — a `days=7`
   request would show a pacing number for 7 days next to expected-spend text
   for 30. Now `m.BudgetDay*float64(days)`.
3. `monitorAccount` (`internal/service/connection_monitor.go`) aborted the
   whole endpoint with an error whenever Reddit's separate account-totals
   call (`AccountTotalsReader.ReadAccountTotals`) failed, discarding the
   per-campaign rows and action items already fetched successfully. A
   totals-call error fell back to the row sum the same way the
   capability-absent (`!ok`) arm already did — the per-campaign data is
   the response's primary content, and the account-wide totals are a
   secondary, derivable figure not worth a 5xx over. (That whole call, and
   the `AccountTotalsReader` capability behind it, were later removed by
   `#3022`; Reddit now sums its rows like everyone else.)
4. Three more false-absence/false-zero defects, found by Copilot's second PR
   review pass and fixed in round 24: Google Ads'
   `internal/platform/googleads/monitor.go` converted a present-but-unparseable
   `campaign_budget.amount_micros` into a trusted real `$0` budget instead of
   `FetchFailed`; LinkedIn's `internal/platform/linkedin/monitor.go` treated an
   absent campaign-list `metadata` block the same as an exhausted cursor,
   silently returning a partial campaign list as complete; and the same file's
   analytics decode used a value-typed `elements` slice, so a null/absent/empty
   analytics response was indistinguishable from a genuine zero-activity
   response and was read as measured zero delivery rather than a failed
   fetch. See
   [2026-09-19-215-monitor-account-endpoints-round24-fixes.md](../log/2026-09-19-215-monitor-account-endpoints-round24-fixes.md)
   for the fixes and their pinning tests.
5. Round 24's own budget fix (item 4) had two more defects, caught by the
   next local review pass: `microsToUSD` treated *any* negative
   `amount_micros`, not just Google's exact `-1` sentinel, as a legitimate
   zero budget, so a genuinely malformed negative value was silently
   accepted instead of marking `FetchFailed`; and the budget/`FetchFailed`
   check only ran on a campaign id's first-sighting GAQL row, missing a
   malformed value on a later row of the same multi-row-per-campaign query.
   See
   [2026-09-19-215-monitor-account-endpoints-round25-fixes.md](../log/2026-09-19-215-monitor-account-endpoints-round25-fixes.md).
6. Round 24's budget fix (item 4) also left `FetchFailed`'s published
   contract — the doc comment on `model.AccountCampaignMetrics.FetchFailed`,
   the `fetch_failed` design attribute description, and its
   `docs/api-catalog.md` row — describing only the metrics-fetch-failure
   case, which implies zero metrics whenever the flag is set. That's
   inaccurate for the budget case: a row can have `FetchFailed=true` with
   genuinely non-zero metrics if only its budget was unparseable. All three
   texts now describe both causes. See
   [2026-09-19-215-monitor-account-endpoints-round26-fixes.md](../log/2026-09-19-215-monitor-account-endpoints-round26-fixes.md).
7. Round 26 (item 6) widened `model.AccountCampaignMetrics.FetchFailed`'s
   contract but missed three more texts describing the same field from a
   different angle, caught by the next local review pass:
   `googleads.AccountCampaignRow.FetchFailed`'s own doc comment (the
   platform-layer type, distinct from the domain-layer type item 6 fixed);
   `rules.fetchFailedRow`'s doc comment, which also mis-cited its GAQL
   metrics-parse line number after item 4's insertion and didn't mention that
   `monitor_reddit.go` reuses the same builder for its empty-`StartDate`
   case; and `monitorTotalsFallback`'s doc comment, which still claimed a
   `FetchFailed` row always contributes zero-value metrics to the account
   totals sum. All three now describe both causes. Also documented, as a
   comment only (no behavior change): `monitor_google.go` excludes a
   budget-only-failed row from every action item, not just the
   budget-dependent ones, unlike `monitor_reddit.go`'s empty-`StartDate`
   branch, which still runs its metrics-only action items. See
   [2026-09-19-215-monitor-account-endpoints-round27-fixes.md](../log/2026-09-19-215-monitor-account-endpoints-round27-fixes.md).
8. Round 27's own doc widening (item 7) left one sentence in
   `fetchFailedRow`'s comment inaccurate for the case it had just added to
   that comment's scope: it said the row "still" carries its `FetchFailed`
   flag regardless of cause, but `monitor_reddit.go`'s empty-`StartDate` row
   never sets `FetchFailed` — only `PacingUnknown`. Also fixed:
   `fetchAccountCampaignList`'s absent-`metadata` guard comment claimed full
   parity with `accounts.go`'s adAccount picker, which additionally dedups
   repeated page cursors; this loop does not, so the comment now says so
   instead of overclaiming. And `microsToUSD` checked for an empty
   `amount_micros` before trimming whitespace, so a whitespace-only value
   took the malformed-data path instead of the legitimate-zero path the
   empty string gets — now trims once, up front. Plus: a pre-existing,
   repo-wide convention of naming a human reviewer by GitHub handle was
   redacted in the two places it appeared in this feature's own round-24 log
   entry, since that file is new within this review range (unlike the
   dozen other pre-existing files elsewhere in the repo, redacting here
   needed no wider sweep to keep the range clean). See
   [2026-09-19-215-monitor-account-endpoints-round28-fixes.md](../log/2026-09-19-215-monitor-account-endpoints-round28-fixes.md).
9. Round 25's later-row budget check (item 5) only ever *marked* a
   later-row budget parse failure; it never let a later-row parse
   *success* overwrite a first row's failed one, so `BudgetDailyUSD` stayed
   stuck at `0` even when a good value was available on a later row for the
   same campaign — the mirror image of the bug item 5 fixed. `FetchFailed`
   is still set whenever any row's budget fails to parse, but the numeric
   value is no longer discarded once a good one is seen. Also: item 8's
   tip-tree redaction of the reviewer-handle privacy issue never reached the
   *history* that would be pushed — the original commit still carried the
   handle twice in its patch and once in its own message. Since this branch
   had never been pushed, an interactive rebase rewrote that commit in place
   (same "a human reviewer" phrasing item 8 already used forward) and
   replayed the later commits on top unchanged; only their SHAs moved. See
   [2026-09-19-215-monitor-account-endpoints-round29-fixes.md](../log/2026-09-19-215-monitor-account-endpoints-round29-fixes.md).
10. Five defects named on PR #215's own GitHub review threads (distinct from
    the local review trio rounds above), fixed in round 30: Reddit's
    `decodeCampaignList` treated a malformed/unrecognized campaign-list
    response the same as a legitimately empty one; LinkedIn's
    `parseUSDAmount` and Meta's `minorUnitsToWhole` both silently trusted a
    non-empty, unparseable budget string as a real `$0` instead of marking
    `FetchFailed` (the same class rounds 24/25 fixed for Google Ads and for
    LinkedIn's `costInUsd`); fixing LinkedIn's also surfaced a latent
    overwrite bug where a successful analytics read would clear an
    already-set budget-parse `FetchFailed`; Meta's `dateOnly` sliced a
    timestamp's first 10 characters without validating they formed a real
    calendar date; and the shared `sortByPriority` ran an O(n²) insertion
    sort, replaced with `sort.SliceStable` (pure efficiency, no output
    change). See
    [2026-09-19-215-monitor-account-endpoints-round30-fixes.md](../log/2026-09-19-215-monitor-account-endpoints-round30-fixes.md).
11. Three more doc-only inaccuracies named on PR #215's review threads,
    fixed in round 31 (no behavior change): the `monitor-google-ads-account`
    design description claimed `{project_id}` resolves credentials "exactly
    as" the `/accounts` picker does — untrue since the round-16/17 trust-
    boundary fix above made the monitor path `resolveOwned`-only with no
    system fallback, unlike `/accounts`; `AccountMonitorActionItem`'s doc
    comment (`internal/domain/model/monitor.go`) still said Meta's insights
    read was single-page, contradicting this same file's already-documented
    pagination fix; and `linkedin.AccountCampaignRow.FetchFailed`'s field
    comment described the flag as marking a campaign the analytics pivot
    omitted, the inverse of its actual contract — an omitted-but-successful
    pivot row is a legitimate zero (see `ListAccountCampaigns`'s own comment
    just above it), and `FetchFailed` is set only for a malformed budget or
    unparseable `costInUsd`. See
    [2026-09-21-215-monitor-account-endpoints-round31-doc-fixes.md](../log/2026-09-21-215-monitor-account-endpoints-round31-doc-fixes.md).
12. Two "previously missed" findings on the same review that submitted round
    31's docs threads, fixed in round 32: LinkedIn's
    `fetchAccountCampaignAnalyticsRaw` (`internal/platform/linkedin/monitor.go`)
    silently `continue`'d past an analytics row with an empty or malformed
    `pivotValues` — dropping it from the returned map entirely rather than
    rejecting the read — and Meta's `fetchAccountCampaignInsights`
    (`internal/platform/meta/monitor.go`) stored (or, for a parse failure,
    tracked as failed) an insights row keyed by `campaign_id` without first
    checking that field was non-empty. Both are the same false-zero bug class
    as item 10 above, one step earlier in the pipeline: a row absent from a
    *successful* response is read by `ListAccountCampaigns` as a legitimate
    "no activity" zero (see item at the top of this list and each file's own
    `ListAccountCampaigns` comment), so a row that exists but can't be
    attributed to a campaign id must not be silently dropped — that makes an
    unattributable upstream row indistinguishable from a real omitted-because-
    inactive campaign. Neither malformed-id row carries an id to key a
    per-campaign `FetchFailed` on (unlike a parse-failure row, which does),
    so both fixes reject the whole analytics/insights read instead of
    dropping just the one row. See
    [2026-09-21-215-monitor-account-endpoints-round32-unattributable-rows.md](../log/2026-09-21-215-monitor-account-endpoints-round32-unattributable-rows.md).
13. The widenings in items 6 and 7 each fixed the texts by naming the one
    platform that had the partial case at the time — "(Google Ads only) a
    present-but-unparseable budget". That binding is what went stale: LinkedIn,
    Meta, Microsoft Ads and X have since grown the same budget case, X a flight
    case, and LinkedIn an unparseable `costInLocalCurrency` that leaves spend
    unknown beside real impressions and clicks — a shape none of the texts
    described at all. So the `fetch_failed` contract was back to overstating
    what a set flag says about the numerics (#219). Fixed in every text that
    describes the field: the `fetch_failed` design attribute, its
    `docs/api-catalog.md` sentence, `model.AccountCampaignMetrics.FetchFailed`,
    `rules.fetchFailedRow` and `monitorTotals`. Each now states the general rule
    — which part failed is not conveyed, and it is not always the metrics — and
    gives the shapes as **examples rather than a closed set**, so a seventh
    platform's own partial case cannot make them false again. The
    per-platform-client doc comments (for example
    `googleads.AccountCampaignRow.FetchFailed`) keep their specific wording:
    they describe one client, where an exhaustive list is correct and stays so.
    One more overstatement sits inside the first example and was fixed with it:
    a failed per-campaign metrics fetch zeroes that read's delivery metrics, not
    *every* numeric field — Reddit fills `TotalBudget`/`DailyBudget` from the
    account-level campaign list before the per-campaign report call, so the
    budget on a report-failed Reddit row is real.

## Unmeasured rows: the totals signal and the failure-class summary

`totals.unmeasured_campaigns` (required, `Int`, minimum 0; #218) is how many of the
`campaign_count` rows carry `fetch_failed=true`, counted in `monitorTotals` over the same
post-`evaluate` rows the sums cover (on the account-wide read, #784, it is instead the account-level figure's count of campaigns whose delivery could not be fully read). The sums still include those rows at whatever they carry —
zero, or partial delivery, for a row whose metrics could not be fully read (the Google Ads
client sums any repeated GAQL rows for a campaign, so if one of several fails, the others'
contribution stays) — so a non-zero count means the totals may UNDERSTATE the returned campaigns
by up to that many campaigns' delivery. Decisions:

- **An upper bound, not an exact count.** `fetch_failed` also marks a row whose budget or flight
  alone was unreadable while its metrics were read and summed (Google, LinkedIn, Meta, Microsoft,
  X). Splitting that out would need a second row flag on every platform, Google's included, whose
  client is owned elsewhere; the count is documented as an upper bound instead.
- **`pacing_unknown` alone does not count.** Every `fetch_failed` row also carries it
  (`fetchFailedRow`), but most `pacing_unknown` rows — no budget, no flight — were read in full,
  and the totals sum no pacing input.
- **Report-backed platforms**: before the first report finishes every row counts.

Why a row failed (#220) is carried as `model.MonitorFailureClass` on
`AccountCampaignMetrics.FailureClass` — a closed set, never upstream text, and NOT in the response:

| Class | Set by |
|---|---|
| `auth` | Reddit: 401/403 on the report, or `ErrCredentialRejected` from the token refresh |
| `throttle` | Reddit: 429 after the bounded retry (an over-cap `Retry-After` abort is a `transportError` → `other`) |
| `upstream_5xx` | Reddit: 5xx, or the token endpoint unavailable |
| `decode` | Reddit: a 2xx body that is not valid JSON (`errUndecodable2xxResponse`, inside the `transportError` `request()` returns), an undecodable/misattributed report, page cap, an id it will not interpolate; LinkedIn and Meta: every failed row (unparseable budget, `costInUsd`, insights counter); Microsoft/X dispatchers: unparseable budget or flight |
| `no_report` | `mergeAccountReport`, when no report has finished (a dispatcher's class is kept) |
| `other` | anything else, and every Google row (its client sets no class; `NormalizeMonitorFailureClass`) |
| `unknown` | never set by a client: `NormalizeMonitorFailureClass` maps a NON-EMPTY class outside this set to it, so a client emitting a new or misspelled class shows up as drift instead of inside `other` |

`reportUnmeasuredRows` (service layer) then emits, per request: ONE `WARN`
"account monitor: some campaigns could not be measured; totals may understate the account" with
`project_id`, `platform`, `campaign_count`, `unmeasured_campaigns` and an `unmeasured_by_class`
group (every class, zeros included), and one `campaign_monitor_unmeasured_rows_total{platform,class}`
Add per class present. The account id is not logged, matching the report-backed monitor's logs
and the clients' own redaction of it. The warning is skipped when every failed row is `no_report`
(the expected first read); the metric still counts them.

Reddit's fan-out also checks the caller's context after `g.Wait()`: if it is done and a row
failed on a context error, the read fails (503) instead of returning rows the deadline made
unmeasured. A row that failed on its own while the context was live keeps `fetch_failed`.

## Microsoft: a report-backed monitor

Microsoft Advertising cannot be read like the other four. Its delivery metrics come only
from the Reporting v13 service — submit, poll, download a zipped CSV — and Microsoft's own
guidance is that reports "complete within minutes" and should be polled at 2–15 minute
intervals. The monitor read runs inside `accountsCallTimeout` (20s); a synchronous port would
essentially never see a finished report. (The same arithmetic is why the per-campaign
Microsoft metrics read is default-OFF; see `internal/platform/microsoft/metrics.go`.)

So the read is split, and the state between requests is saved:

- **Capability.** `MicrosoftDispatcher` implements `service.AccountReportReader`
  (`ListAccountCampaigns`, `SubmitAccountReport`, `CheckAccountReport`), not
  `AccountMetricsReader`. All three resolve the project's OWN connection (`resolveOwned`)
  and refuse an account the connection is not bound to
  (`ErrAccountNotManagedByConnection`) — the trust boundary below applies unchanged.
- **Orchestration.** `Orchestrator.ReadReportedAccountCampaigns`, inside ONE
  `accountsCallTimeout` budget: read the campaign list live (its failure is the call's
  failure); check a pending report once — store it if finished (however late), drop it if
  Microsoft failed it, or if it is STILL pending or uncheckable past
  `accountReportAbandonAfter` (60m, Microsoft's own "consider trying again later" point);
  submit a new one when nothing is pending and the last finished report's as-of is missing or
  older than `accountReportFreshFor` (30m); fill each live campaign's metrics from the last
  finished report. The saved snapshot is read first, on the request context, so a slow list
  cannot turn the store read into a 503. A check, submit or save that fails is logged and
  never fails the read. Recording a submission that completed (`MarkAccountReportPending`)
  runs on its OWN short budget — `accountReportMarkTimeout` (5s) on a context detached from the
  read's cancellation — not on the shared, possibly spent, call budget: a report built upstream
  but not recorded would be resubmitted on every read and never collected. A submission the
  dispatcher declines for lack of budget (`domain.ErrAccountReportBudgetTooShort`) is logged as
  a skip and retried on a later read. Checking BEFORE abandoning matters: an age-only abandon threw away
  every report on an account viewed less than hourly, so it never showed metrics.
- **Store.** `account_monitor_reports` (migration `000035`), one row per
  (project, platform, account, days) with a READY half (served, possibly stale) and a
  PENDING half (building upstream). Completing or failing a report is a compare-and-set on
  its report id, so a request that collected an older report cannot clear a newer one's
  pending marker. Platform-neutral on purpose, and now SHARED: X's monitor keeps its rows in
  the same table under `platform = 'twitter-ads'`, with no schema change (see below).
- **Response.** Same `AccountMonitor` type, plus two fields set only by the report-backed
  platforms, Microsoft and X:
  `metrics_as_of` (when the report was REQUESTED — the point in time the data describes, never
  the later moment it was collected, which would overstate freshness; absent before the first
  one finishes) and
  `metrics_pending` (a newer report is building; always set on Microsoft and X, omitted on
  the live four), and
  `metrics_window_start` / `metrics_window_end` (`YYYY-MM-DD`, the first and last calendar day
  the metrics cover, both inclusive, from the saved report's own window — not re-derived from
  `days`, which is the request echoed and can differ: X covers 89 days of a 90-day request
  across a DST fall-back). The days are in the timezone the report is built in: the account's
  on X; on Microsoft the report's GMT (Europe/London) zone, named by the UTC dates sent as
  `CustomDateRangeStart` / `CustomDateRangeEnd` (inclusive). Both are omitted before the first
  report finishes and on the live four, which cover exactly the requested days. Before any
  report has finished, every row is `fetch_failed` and therefore skipped by the rules —
  unavailable metrics never read as a campaign spending nothing.
- **Report scope.** The submission is scoped by `AccountIds` — the account-wide union the
  per-campaign read deliberately avoids is exactly what this read wants — so a campaign
  absent from a finished report served nothing (spend/impressions/clicks zero, conversions
  left nil). A report Microsoft flags "Potential Incomplete Data" is ACCEPTED here, unlike the
  per-campaign read: the monitor's window always includes today, and `metrics_as_of` already
  tells the reader the numbers are as of a point in time.
- **Rules.** `rules.EvaluateMicrosoftMonitor`, on the shared ladder/rank/unknown-row helpers.
  Daily budgets only (v13 has no lifetime budget), so pacing follows Google's daily model (#789,
  #1122): the days of the saved report's window the campaign ran, from its flight. The v13
  Campaign has no dates, so the dispatcher's `FillAccountCampaignFlights`
  (`service.AccountFlightReader`) reads each pacable campaign's ad groups
  (`AdGroups/QueryByCampaignId`, `ReadCampaignFlights`): earliest start, latest end, open-ended
  when any ad group is. The orchestrator calls it last, on the rows the response returns, and
  only when a finished report exists. Fail-soft, bounded (4 s, 4 at a time), and skipped for
  Paused, shared-budget and FetchFailed rows; a row with no dates paces the whole window. A Paused
  campaign reads unknown and raises no item. A
  shared-budget campaign arrives with `PacingUnknown` and is neither paced nor called a
  placeholder budget. Microsoft-specific HIGH findings: `Suspended`, and `BudgetPaused` /
  `BudgetAndManualPaused` (budget exhausted).
- **Gate and boundary.** Behind `MICROSOFT_METRICS_ENABLED` like the per-campaign read, until
  the Reporting contract is exercised against a live account; disabled, the endpoint answers
  the same 400 as a platform with no monitor. `account_id` is checked by the design `Pattern`
  `^[1-9][0-9]{0,17}$` and, identically, by `microsoft.ValidateMonitorAccountID` — not by the
  create path's `ValidateAccountID`, which trims and admits a 19th digit — and the drift test
  covers it, length included.

## X: a second report-backed monitor

X reuses the Microsoft machinery unchanged — `service.AccountReportReader`,
`Orchestrator.ReadReportedAccountCampaigns`, `account_monitor_reports`, the same freshness
(30m) and abandon (60m) timings, the same `metrics_as_of` / `metrics_pending` /
`metrics_window_start` / `metrics_window_end` response fields —
with `TwitterDispatcher` as a second implementation. Nothing was forked.

- **Why report-backed, for every `days`.** X's synchronous stats are capped at 7 days per
  request and share a 250-requests-per-15-minutes budget across every foundation on the shared
  LF token; the asynchronous stats-jobs API covers up to 90 days per job and is limited by
  concurrent jobs per account instead (https://docs.x.com/x-ads-api/analytics). One path for
  every window, so a 7-day and a 30-day view never differ in how they were read.
- **List (live).** `campaigns` and `line_items` (with_deleted=false, with_draft=false,
  count=1000, line items filtered by ≤200 `campaign_ids`), on the strict cursor rule: anything
  short of X's documented null `next_cursor` fails the read. Status is `entity_status`
  verbatim; budgets are `*_local_micro` ÷ 1e6 in the account's currency (malformed →
  `fetch_failed`); the flight is the line items' dates in the ACCOUNT's timezone (read from
  the account resource). Two shapes travel together: the envelope `StartDate`/`EndDate`
  (earliest start, latest end, open-ended if any line item is) and `FlightRanges`, the UNION of
  the line items as sorted, disjoint day ranges — overlapping or touching line items merge,
  disjoint ones stay apart. The rules judge on the ranges, so a window in the gap between two
  line items (Sep 1–5 and Oct 1–5, window Sep 15–21) is not "scheduled".
- **Submit.** `active_entities` for the window, then one stats job per ≤20 active campaigns
  (`entity=CAMPAIGN`, `granularity=TOTAL`, `placement=ALL_ON_TWITTER`,
  `metric_groups=ENGAGEMENT,BILLING`), paced on the client's write pacer and never retried on
  a 429. The window is today-(days-1) 00:00 to the next midnight in the ACCOUNT's timezone
  (where a DST spring-forward skips a midnight — America/Santiago — that day starts at its first
  existing instant, so the window is never dated a day early), and the window QUERIED is
  exactly the window SAVED — nothing is floored or trimmed. An
  account whose local midnight is not a whole UTC hour (Asia/Kolkata, Asia/Kathmandu,
  America/St_Johns …) cannot be queried on its own days, since X takes whole-hour bounds only,
  so the submission is refused before any stats request (`twitter.ErrReportWindowNotWholeHours`
  → `domain.ErrAccountTimezoneUnsupported` → **409**, reason `account_timezone_unsupported`).
  A 90-day window across a DST fall-back is 90 days and an hour, over X's 90-day cap, so its
  earliest local day is dropped: it covers the trailing 89 whole days and its saved first day
  says so — the response echoes `days: 90` (the request) and states the 89 covered days in
  `metrics_window_start` / `metrics_window_end` (an earlier draft trimmed one hour off the start, querying a window that began an
  hour into the first saved day). Before the first job POST the time left on the call budget is
  checked against one pacer interval per job plus a 2s margin; if it cannot fit, the
  submission is declined whole (`twitter.ErrStatsJobBudget` → `domain.ErrAccountReportBudgetTooShort`)
  rather than stranding half-created jobs in X's 100 concurrent-job slots. The account timezone
  is cached on the shared client for a minute, so one read (list, then submit) reads the
  account once. The saved report id is ONE composite value — the jobs' `id_str`s
  comma-joined (≤10 jobs, ~210 bytes in a TEXT column). No active campaign gives the sentinel
  `none`, which Check answers as a finished empty report without calling X. An account with
  more than 200 campaigns active in the window (`twitter.MaxMonitorActiveCampaigns`, ten jobs
  of 20) — counted on the whole shared account, every project's campaigns included, because the
  report is read account-wide and only the response is scoped — is refused before any job is created rather than half-reported
  (`twitter.ErrTooManyActiveCampaigns` → `domain.ErrAccountTooManyActiveCampaigns` → **409**,
  reason `account_too_many_active_campaigns`).
- **Permanent refusals fail the read.** Unlike a transient submit failure (logged, retried on
  the next read), those two refusals cannot succeed later, so
  `ReadReportedAccountCampaigns` returns them and `classifyDiscoveryError` maps each to a 409
  `AccountMonitorConflictError` with its `reason` and fixed text — the method's own body,
  not the shared `ConflictError`, whose example (`already_exists`, a connection collision) is
  a response this method can never return; `reason` is required and has exactly these two
  values. A fresh saved report is still served,
  because no submission is attempted while it is fresh.
- **Check.** ONE job-status read for every job. Any failed or cancelled job fails the report
  (and so does a finished job whose file is gone); any job still building, or missing from
  X's answer, leaves it pending; otherwise every file is downloaded — unsigned, because X says
  the URL needs no authentication and our credentials must not go to a storage host — then
  gunzipped, bounded, and folded per campaign. The file URL is upstream data, so it is fetched
  only over https from exactly `ton.twimg.com`, the host X's documented job example serves
  results from (or the client's own API origin); any other host is refused with an error that
  does not echo the URL. Spend is `billed_charge_local_micro` ÷ 1e6;
  `Partial` is always true because X's billed charge settles over days.
- **Absence.** A campaign absent from a finished report served nothing, exactly as on
  Microsoft — and here that rests on `active_entities` too: a campaign it did not list had no
  activity in the window.
- **Conversions are never reported.** X splits them per event type under metric groups the
  monitor does not request, and reports nothing at all for an account with no conversion tag,
  which is indistinguishable from a measured zero. Every row's `conversions` is absent.
- **Rules.** `rules.EvaluateTwitterMonitor`: a daily budget paced as `BudgetDay` × the window
  days a line item is scheduled on (window closed by the exclusive midnight after its last
  day, as Reddit's daily branch settled); otherwise a total budget prorated over the scheduled
  days (the sum of `FlightRanges`, gaps excluded); otherwise unknown. The zero-delivery HIGH
  needs at least one scheduled day in the window. Amounts in item text are printed as
  "12.50 in account currency" — no currency symbol, since X's `*_local_micro` figures are in the
  account's own currency and the rule text is built without it; the response's `currency`
  field names it when X reported one (see [Currency](#currency)). The window is the SAVED REPORT's own — its first and last day in the account's
  timezone, carried to the service as `ReportedAccountRead.MetricsWindowStart/End` — so the
  rules, the stats jobs and the line items' flight dates all count the account's calendar
  days. (An earlier draft derived "today" from the service's UTC clock: on a US/Pacific
  account every evening it counted a flight starting the next local day as scheduled and
  raised a false zero-delivery HIGH.) With no window the pacing and zero-delivery judgements
  are skipped. Microsoft's rules take no date at all (daily budget × days), so they did not
  have this flaw and are unchanged.
- **Boundary.** `resolveOwned` only, the bound account only
  (`ErrAccountNotManagedByConnection`), and `account_id` checked by the design `Pattern`
  `^[A-Za-z0-9]+$` + `MaxLength(64)` and identically by `twitter.ValidateMonitorAccountID` —
  the connection's own rule, so every storable id can be monitored. Every refusal makes zero
  upstream calls.
- **Gate.** Behind `TWITTER_METRICS_ENABLED` (chart default `"false"`), on the same terms as
  Microsoft's and Reddit's gates: only exactly `"true"` enables it, and disabled, all three
  `AccountReportReader` methods answer `ErrAccountMetricsUnsupported` — the same 400 as a
  platform with no monitor — before any credential is resolved. The same flag also gates
  the X audience read (`twitter-ads/audience`), the other feature on X's stats-jobs contract; X's
  per-campaign metrics read is a different endpoint and is not affected.
- **Unverified.** The whole X contract here follows docs.x.com and has not been exercised
  against a live X account; the specific open points (the queued and failed status spellings,
  whether job creation counts as a write) are marked UNVERIFIED in
  `internal/platform/twitter/monitor.go`.

## HubSpot: a project-scoped email monitor

`monitor-hubspot-account` (LFXV2-2665),
`GET /projects/{project_id}/connection-hubspot/account-monitor?days=`, `campaign_manager`.
Same route shape and `days` rule (7–90, 400 outside it, re-checked by the dispatcher) as the six
ad monitors, and the same handler guards (`rejectSystemScope`, `validateMonitorDays`,
`resolveBackendWithOrch`, `classifyDiscoveryError` with an `"account monitor"` descriptor). What
differs, and why:

- **No `account_id`; the scope is the project's own emails.** A HubSpot portal is shared across
  projects and has no per-project account, so an account-scoped read would report other
  projects' sends. The scope is the emails THIS SERVICE recorded for the project:
  `CampaignReader.ListRecentProjectPlatformCampaigns` (project_id and platform in the SQL,
  rows with an upstream id, soft-deleted included, `created_at DESC, id DESC`, `LIMIT` cap+1) — each row's own
  email plus its recorded A/B variant (`Result.abTestVariant`). The cap is
  `hubspotMonitorMaxCampaigns` = 50 campaigns (≤ 100 emails); the 50 newest are read, and
  `emails_truncated` is set whenever there were more: nothing stored records when an email was
  sent, so any unchecked one — an old draft sent late included — could be missing from the
  totals. Soft-deleted campaigns are INCLUDED (rows carry `deleted: true`): a local delete
  neither stops nor deletes the HubSpot email, so its sends are still the project's; they get
  the same portal check, and an email on both a deleted and a live row belongs to the live one.
- **Empty scope** → 200 with empty `emails`/`action_items`, zero totals, and NO
  `metrics_as_of`/window, without resolving a connection or calling HubSpot — the same early
  return the project-scoped keyword and audience reads make.
- **Upstream.** One token-info call (`POST /oauth/v2/private-apps/get/access-token-info`, the
  token's portal), then per email `GET /marketing/v3/emails/statistics/list?startTimestamp&
  endTimestamp&emailIds=<one id>` — the endpoint the per-campaign metrics read already uses,
  through the same `readEmailCounters` guards (filter must cover exactly that id, recognised
  counter vocabulary, rename signature, no negative). At most two in flight
  (`hubspotMonitorConcurrency`), inside `accountsCallTimeout` (20s), at most 101 logical
  calls (100 emails + token-info), each retried at most 3 times on a 429 (`retryMax`), so at most
  404 HTTP attempts.
  Nothing proves that fits a private app's burst allowance — HubSpot limits are per app and
  shared with every caller of the token (100 per 10s on the lowest tiers) — so a throttled
  portal, a 429 outlasting the client's retries, answers 503 with no partial result. The client
  has no pacer, and none was added.
- **Window.** `hubspot.Client.MonitorSpan`: the trailing `days` UTC days including today, from
  the client's injected clock. HubSpot's span selects emails by SEND date and the counters are
  each email's totals to the read, so the response states `metrics_as_of` — when the LAST HubSpot
  response arrived, an upper bound on when every counter was read (with no email to ask about,
  when token-info answered) and
  `metrics_window_start`/`_end` (the send-date span) — the latter mean "sent in", not "events
  in".
- **Attribution.** An email id means something only inside the portal that minted it. A row
  whose recorded `portalId` is absent or differs from the token's portal, or whose id is not a
  canonical positive integer, is counted in `emails_unattributable` and never sent upstream.
  An email HubSpot reports no send of inside the span (`ErrNoSentEmailInWindow`) is counted in
  `emails_not_sent_in_window`, never reported as zeros. `emails_checked` = rows + not-sent.
- **Definite or nothing.** Any failure — transport, 5xx, a 429 still refused after the client's
  retries, 401/403, malformed JSON, a filter-violating response, a null counter, or bytes
  `identityjson.Check` refuses (duplicate keys, bad UTF-8, unpaired surrogates — checked on the
  raw bytes of every statistics AND token-info response before decoding) — fails the whole read:
  503 via the default arm, fixed text, no partial rows — except a 401/403 on token-info or
  statistics, a credential HubSpot refused (revoked token, missing scope): tagged
  `ErrConnectionNotUsable` like the other HubSpot reads, so 400 for the project's own token and
  500 (attributed to the operator-owned row) for the LF fallback token. The raw check is scoped to how each level
  decodes: exact duplicates everywhere, case-folded duplicates only on the struct-decoded
  envelope and `aggregate` (open maps like `deviceBreakdown` are keyed exactly by the decoder).
  The connection resolves like Dispatch and ReadMetrics — the project's own, else the LF system
  row — because, unlike the account-wide ad monitors, this read never widens past the project's
  recorded ids and the per-email portal check is the boundary; refusing the fallback would 404
  the projects whose emails went out through the LF portal. Neither connection is 404; an
  unusable connection is 400 when it is the project's own and 500 when it is the LF system
  fallback's (`ErrSystemConnectionNotUsable`, an operator-owned row); a decryption failure 500.
- **Counters and rates.** `sent`, `delivered`, `opens`, `clicks`, `bounces`, `unsubscribes`,
  `spam_reports` (`spamreport`, now watched by the rename guard for this read only). An ABSENT
  counter is HubSpot's omitted zero (the existing rule); an explicit `null` is refused. Rates are
  fractions computed after summing — open/click/unsubscribe over delivered, bounce over sent —
  plus `spam_rate` (spam reports / delivered) — and ABSENT when the denominator is 0; totals' rates come from the summed counters. No cost
  field: HubSpot bills nothing per send.
- **Rules.** `rules.EvaluateHubSpotMonitor` (no pacing: an email has no budget), on the shared
  HIGH/MED/LOW `sortByPriority`. Thresholds are heuristics, named constants in
  `internal/service/rules/monitor_hubspot.go`: sent > 0 with 0 delivered HIGH; bounce rate >5%
  HIGH, >2% MED (≥100 sent); spam rate ≥0.3% with ≥5 reports HIGH, >0.1% with ≥3 reports MED (the counts keep one
  complaint on a small send from firing); unsubscribe rate >1% MED; open
  rate <15% MED; click rate <1% LOW (all ≥100 delivered). A finding's `campaign_id` is the
  service campaign UUID, as on the rows, and its `email_id` (an optional field on the shared
  action-item type, absent on the ad monitors) is the HubSpot email id that joins it to its row.
- **Types.** `HubSpotEmailMonitor`, `HubSpotEmailMonitorEmail`, `HubSpotEmailMonitorTotals`
  (type-level examples; `TestPublishedHubSpotMonitorExamplesArePossible` walks every published
  example in all four specs and requires rates to follow from counters, totals to be the sum,
  completeness counts to add up, the window to cover `days`, no cost field, and the published
  findings to be exactly what the rules produce).
- **Unverified.** Built from HubSpot's published v3 statistics contract and the existing client's
  verified behaviour; not exercised against a live portal for multi-email reads or `spamreport`.
