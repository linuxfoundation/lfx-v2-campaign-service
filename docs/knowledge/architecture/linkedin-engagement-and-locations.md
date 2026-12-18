---
type: "Architecture Doc"
title: "LinkedIn Engagement Objective and Location Facet"
description: "How a LinkedIn create offers the Engagement objective for image, video and carousel ads (linkedInConfig.objective engagement: ENGAGEMENT with MAX_CLICK, CPM, automatic only, named Engagement; documents keep MAX_REACH) and permanent-only location targeting (linkedInConfig.locationFacet profileLocations instead of the default locations, one facet only, recorded in the result so the targeting update keeps it)."
resource: "internal/platform/linkedin/engagement.go"
---

# LinkedIn Engagement Objective and Location Facet

Two create-time choices from the LinkedIn gap brief (rows L6 and L7): the Engagement objective for
image, video and carousel ads (#836), and "permanent location only" targeting (#837). Code:
`internal/platform/linkedin/engagement.go`, `targeting_criteria.go` (`ValidateLocationFacet`,
`locationClause`) and `internal/dispatch/linkedin_engagement.go`, `linkedin_location_facet.go`.
Request contract: `docs/api-catalog.md` (LinkedInConfig objective table, LinkedInConfig location
facet).

## Engagement for image, video and carousel (#836)

`linkedInConfig.objective: "engagement"` creates a campaign under LinkedIn's Engagement objective:

| | value |
| --- | --- |
| `objectiveType` | `ENGAGEMENT` |
| `optimizationTargetType` | `MAX_CLICK` (LinkedIn's "Engagement clicks" goal) |
| `costType` | `CPM`, no `unitCost` |
| bidding | automatic only |
| name Objective segment | `Engagement` |
| formats | image and video (`format` omitted or `single_image`), `carousel` |

LinkedIn sources (li-lms-2026-11, consulted 2026-12-17): "Campaign Objectives", Campaign Objective
API Mapping, Engagement — Image, Carousel and Video have the optimization goal "Engagement clicks"
with MAX bidding (`MAX_CLICK`, "CPM if MAX CLICK"), TGT (`TARGET_COST_PER_CLICK`) or MAN
(`ENHANCED_CONVERSION`, CPC); Document is Reach / `MAX_REACH` / CPM. "Ad Budget Type Allowable
Combinations" — `ENGAGEMENT` ("Standard, Carousel, and Video") allows `NONE`,
`ENHANCED_CONVERSION`, `MAX_CLICK`, `TARGET_COST_PER_CLICK`, `CAP_COST_AND_MAXIMIZE_CLICKS`.

Refused with a synchronous 400 before any job: a manual bid, `bidding.targetAmount` (neither
shape has been checked under ENGAGEMENT), and `format` `text` or `boost`. A **document** create is
unchanged: ENGAGEMENT / `MAX_REACH` when the objective is omitted, `lead_generation` for a gated
document, and `"engagement"` stays refused for it (`linkedinDocumentFormat`). The settings readback
compares `objective_type` against the recorded `ENGAGEMENT` exactly as for a document create; the
bid lever treats it as the automatic `MAX_CLICK` campaign it is. The name-reuse lookup reuses a
same-name ENGAGEMENT campaign only when it reports exactly `MAX_CLICK`: another target LinkedIn
allows under Engagement (`TARGET_COST_PER_CLICK`, a cost cap, manual) or none reported aborts.

## Location facet (#837)

`linkedInConfig.locationFacet` chooses the facet `geoTargets` are sent under, as the first
`targetingCriteria.include.and` clause of both the profile and the custom criteria:

- `locations` (omitted, the default): "either a member's current IP location or his/her profile
  location can be used for matching" — Campaign Manager's "Recent or permanent location", and what
  every create sent before #837.
- `profileLocations`: "The values are the same as 'locations' facet … only the member's profile
  location should be used for matching" — Campaign Manager's "Permanent location".

Source: "Targeting Criteria Facet URNs". One value, so a create never sends both; the `geoTargets`
URN rules are the same for either. `locations` or `profileLocations` inside a `targeting` clause is
refused, since locations come from `geoTargets`.

A permanent-only create records `"locationFacet":"profileLocations"` in the row's service-owned
result blob (beside `employerExclusions`, only when this run created the campaign), and the
targeting update lever (#666) reads it from there, never from the caller-replaceable config
snapshot, so an update keeps the campaign permanent-only, and the update writes that trusted facet
into the snapshot (clearing a stale one for the default). A row whose result records the key with
any other value (`null`, `""`, another word or type) is refused (409) rather than updated under a
guessed facet, with its own 409 message; only an absent key means the default. Every case variant
of the key is cleared from the snapshot before the trusted one is written. A campaign found by name
is not given an explicit facet, either value, because the name does not tell the facets apart: the
create stops before the creatives for reconciliation, as for caller targeting and job functions
(`TargetingNotApplied`); an omitted facet keeps the earlier reuse. Two case-variant
`locationFacet` keys in one request are refused (400).

When a reused campaign group must be widened, the same-name lookup, with every reuse refusal
(objective, bidding mode, Engagement's `MAX_CLICK`) and these stops, runs before the schedule
write, so a create that stops or is refused never moves the group's schedule first. A group that
needs no write gets no early lookup: the campaign is searched once.

## Rollback

A build from before #837 does not know `locationFacet`: on create it ignores the key and sends
`locations` (recent or permanent), and with `LINKEDIN_ADS_TARGETING_UPDATE_ENABLED` on its
targeting update rebuilds a permanent-only campaign under `locations`. Either path widens a
permanent-only campaign to recent visitors. Before rolling back past #837, or while any serving
replica is older: stop sending `locationFacet: "profileLocations"` on creates, and turn
`LINKEDIN_ADS_TARGETING_UPDATE_ENABLED` off in every environment. Keep both off until every
serving replica includes #837. Campaigns already created stay permanent-only on LinkedIn; only
new writes are at risk. An older build also refuses `objective: "engagement"` outside a document
with a 400, so Engagement creates for image, video and carousel fail safely rather than change.

## Live verification

No LinkedIn call was made for either change. The paused creates that confirm them are listed in
the PR body (one image, one video, one carousel Engagement create; one image create with
`locationFacet: "profileLocations"`), each checked in Campaign Manager and archived.
