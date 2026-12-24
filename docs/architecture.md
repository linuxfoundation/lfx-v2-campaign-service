# Campaign Service — Architecture

## Overview

The Campaign Service is the backend for LFX Self Serve marketing campaign operations. It acts as a broker between the LFX UI and paid advertising platforms, owning both the upstream platform API calls and the persistence layer.

The service supports the full campaign lifecycle: multi-platform campaign creation, real-time monitoring, and optimization actions. AI-powered brief generation currently runs in the Express BFF and will migrate to this service in a later phase.

## Decisions & Rationale

The key architectural decisions, stated up front so the sections below read as "how", not "whether":

| # | Decision | Rationale |
|---|----------|-----------|
| D1 | **API Gateway-brokered platform service** (not NATS-RPC-from-SSR). | Full platform idioms — Heimdall/OpenFGA authz, Query Service indexing — adopted upfront rather than deferred. |
| D2 | **No new FGA object types; only relations on `project`.** All API paths nest under `/projects/{projectId}/…`, and **every endpoint is gated on `campaign_manager`** (reads and writes), **except** the Google conversion-action, audience, user and shared negative keyword lists, the Reddit, Meta and X custom-audience lists, the Microsoft remarketing lists and conversion goals, the Meta Instant Form list and the LinkedIn ad-segment and conversion-rule pickers, which are gated on `global_marketing_ops` because they show every foundation's data (#486, #496, user lists 2026-11-05). Some body inputs are checked in-service, because the gateway sees routes, not bodies: a create-campaigns request whose `googleAdsConfig` names an existing audience, user list, custom segment, shared negative list or conversion action on the shared Google Ads account (a Demand Gen audience, a Display audience list or user-list exclusion, a Performance Max audience signal, a shared negative keyword list, Search `audienceSegments`, or `conversionActions`; `service.GoogleAdsMarketingOpsInputs`) also requires `global_marketing_ops` on the project, asked once per request of project-service and fga-sync over NATS (`internal/infrastructure/accesscheck`). | Per [entity-design.md](https://github.com/linuxfoundation/lfx-v2-helm/blob/main/docs/entity-design.md), only a top-level FGA type may be a root path. There is no read-only campaigns audience — `marketing_auditor` governs the separate Snowflake-backed Marketing Insights dashboard, not this service, so it appears in no ruleset here. |
| D3 | **Strongly-typed, one-table-and-one-collection per provider** (not a generic `channel_connections` + untyped `metadata`). | Credentials and config differ materially per provider (API key vs client_id/secret/refresh vs OAuth 1.0a pairs). Typed contracts are clearer to develop and validate against, especially for agents. |
| D4 | **Brief is the funnel unit; campaigns are a collection subordinate to the brief.** `/projects/{p}/briefs/{b}/campaigns/{id}`. Program type is a field on the brief, not a resource. | One brief drives many channel campaigns, each a `campaigns` row with the same `brief_id`, discriminated by `platform`. So the brief is the natural parent; the funnel/program context is a brief attribute. **Shared across the PAID channels, not across delivery surfaces** — migration `000030` made `delivery_type` and `stage` part of a brief's identity, because paid and email are parallel channels on one event and an email campaign is a SERIES with its own brief per stage. So an event has one paid brief driving its paid platforms, plus one brief per email send. |
| D5 | **Query Service owns lists + revision/audit history for briefs and campaigns.** No bespoke list or `*_audit` endpoints/tables. *Who* performed a write is still recorded inline on the row (`created_by` / `updated_by`), which is not a bespoke audit table — see [Persistence](#persistence). Coverage is uneven and worth stating precisely: `campaign_briefs` and `connections` carry BOTH columns; `campaign_audiences` carries `created_by` as of `000005` and `updated_by` as of `000019` (LFXV2-3055) — it needed the second column because `update-audience` is a public PATCH (`design/audience.go`) backed by an in-place `UPDATE` (`AudienceRepo.UpdateAudience`), so until `000019` an audience edit recorded *when* but not *who*. Pre-existing rows are deliberately not backfilled: the migration has no evidence anyone ever edited them, and a NULL means "not recorded", never "nobody"; `campaigns` carries BOTH as of migration `000016`, captured at `Orchestrator.Start` because dispatch is async (see [Persistence](#persistence)). **Connections are not indexed** (singleton per project, no listing/inventory consumer). | The Query Service indexes indexed resources on write and maintains revision history per (re)index; reproducing it here would duplicate platform capability. Connections have no collection to list, so indexing them would add cost with no consumer. |
| D6 | **Optimistic concurrency via a `version` column on every resource table** → ETag / `If-Match` on `PUT`. Create and replace are separate. | Idiomatic per committee-service / 2026-05-CloudNativePG. Prevents lost updates; a caller must prove awareness of the current version to replace it. |
| D7 | **Application-level AES-256-GCM credential encryption** (key from a k8s secret via env var), not pgcrypto. | Key custody: pgcrypto can do symmetric encryption (`pgp_sym_encrypt`), but that would require the key at the DB layer; encrypting in the app keeps the key out of the database entirely. Because creds are encrypted before storage, the storage backend choice is driven by query needs, not encryption. |

Full schema (DDL for every table) is in [channel-connections-schema.md](channel-connections-schema.md); the endpoint catalog with per-endpoint FGA relations is in [api-catalog.md](api-catalog.md).

### User Personas

- **Marketing Operations** — cross-foundation access to create, monitor, and optimize campaigns across all ad platforms
- **Executive Directors** — foundation-scoped access to view campaign performance and marketing KPIs
- **PR & Communications** — read-only access to marketing KPIs via the separate Marketing Insights dashboard (`marketing_auditor` role). This audience does **not** access this service; there is no read-only campaigns view.

## System Context

_Source: [Eric's marketing stack diagram](https://gist.github.com/emsearcy/6464a2b87ccb0b5d56c0d96bd1415c8c) (updated 2026-06-30)_

**Decision:** the Campaign Service is an **API Gateway-brokered platform service** (the orange path in the diagram below). It sits behind the API Gateway with Heimdall/OpenFGA authorization, adopts the Query Service for reads/indexing, and owns both the upstream platform API calls and persistence. The alternative NATS-RPC-from-SSR shape (blue) was considered and is retained in the diagram for context only; it is **not** the chosen architecture.

```mermaid
flowchart TD
    subgraph LFX Web UI
        frontend["Browser / frontend"]
        ssr["Server-side rendering\n& BFF routes"]
        frontend -->|html page loads| ssr
        frontend -->|"partial-page loads /<br />client-side rendering"| ssr
    end

    mcp["MCP Server<br />(cmd/campaign-mcp, stdio,<br />the operator's own LFX token)"]

    mobile["Mobile app<br />(theoretical)"]

    snowflake[(Snowflake)]

    ssr -->|"less ideal<br />(UI-brokered authz)"| snowflake

    subgraph Platform[LFX Platform]
        api-gw["API Gateway\n(Authorization)"]
        querysvc[Query Service]
        opensearch[(OpenSearch)]
        api-gw --> querysvc -->|searches| opensearch
        committees[Committees svc]
        %% the committees DB is currently NATS KV but will move to Postgres
        committees-db[(committees DB)]
        committees --> committees-db
        domains[Domains svc]
        lists[Mailing lists svc]
        meetings[Meetings svc]
        api-gw --> committees
        api-gw --> domains
        api-gw --> lists
        api-gw --> meetings

        subgraph campaigns-group["Campaigns Service (preferred)"]
            campaigns["Campaigns service\n(Golang)"]
            campaigns-db[("Postgres\n(stores briefs, shared-tenant mappings, etc)")]
            google-ads-helper["Google Ads TypeScript<br />helper (optional)"]
            campaigns --> campaigns-db
        end

        style campaigns-group fill:#fff4cc,stroke:#e6ac00,color:#000

        api-gw --> campaigns

        committees & domains & lists & meetings & campaigns -..->|index| opensearch
    end

    ssr ----> api-gw
    ssr & mcp & mobile --> api-gw

    domains ----> DNSimple
    lists ----> GroupsIO
    meetings ----> Zoom

    campaigns -->|NATS RPC| google-ads-helper
    campaigns --> ads[Ad platforms]
    google-ads-helper --> ads

    lists --->|"more ideal<br/>(behind platform authz)"| snowflake

    subgraph auth-service
        subsystem[UI subsystem]
    end

    subsystem --> cdp[Crowd.dev CDP]

    ssr -->|NATS RPC| subsystem

    subgraph campaigns-ui-service["Campaigns UI Microservice (alternative)"]
        campaigns-ui-subsystem["UI subsystem\n(Golang)"]
        campaigns-ui-db[("Postgres")]
        campaigns-ui-subsystem --> campaigns-ui-db
        campaigns-ui-ads-helper["Google Ads TypeScript<br />helper (optional)"]
        campaigns-ui-subsystem -->|NATS RPC| campaigns-ui-ads-helper
    end

    style campaigns-ui-service fill:#e8f4ff,stroke:#4a90d9,color:#000

    ssr -->|NATS RPC| campaigns-ui-subsystem
    campaigns-ui-ads-helper --> ads
    campaigns-ui-subsystem ------> ads
```

**Chosen architecture (orange):** authorization via Heimdall/OpenFGA at the API Gateway; routing API Gateway → Campaigns service; full platform idioms (OpenFGA relations, Query Service, OpenSearch indexing). The service adopts these upfront rather than deferring them.

## Campaign Lifecycle

The campaigns page has four tabs, each mapping to a phase of the campaign lifecycle:

```mermaid
flowchart LR
    planning["**Planning**\n(Brief)\n\nAI generates copy,\nkeywords, targeting\nstrategy"]
    impl["**Implementation**\n(Create)\n\nMulti-platform\ncampaign creation\nin parallel"]
    monitor["**Monitoring**\n(Insights)\n\nLive metrics from\nplatform APIs,\npacing analysis"]
    optimize["**Optimization**\n\nKeyword actions,\nstatus toggle"]

    planning --> impl --> monitor --> optimize
```

### Phase 1: Planning (Brief Generation)

AI-powered campaign brief generation using SSE streaming.

```mermaid
flowchart TD
    submit["User submits URL + platform selection"] --> scrape["Scrape HTML\nURL → raw HTML"]
    scrape --> extract["Extract Details (AI)\nEvent name, dates, location,\naudience, pricing, speakers"]
    extract --> hubspot["HubSpot UTM Lookup/Create\nUTM tracking token"]
    hubspot --> copy["Generate Copy (AI, streaming)\nPer-platform character limits"]
    copy --> keywords["Generate Keywords (AI)\nMatch types: exact, phrase, broad"]
    keywords --> targeting["LinkedIn Geo + Targeting Resolution\nAI recommends geos → server resolves URNs"]
    targeting --> save["Save Brief (auto-save)\nPersisted to campaign_briefs\nKeyed by project_id + event_slug\n+ delivery_type + stage"]
    save --> done["SSE stream complete → user reviews brief"]
```

**Character limits per platform:**

| Platform | Format |
|----------|--------|
| Google Search | Headlines (30ch x 15) + Descriptions (90ch x 4) |
| Google Display | Headlines (40ch x 5) + Descriptions (90ch x 5) |
| LinkedIn | Intro text (600ch) + Headline (200ch) |
| Meta | Primary (125ch) + Headline (40ch) + Description (30ch) |
| Reddit | Headline (300ch) + Body (500ch) |
| X/Twitter | Tweet text (280ch) |

**Brief Lifecycle:**
- **First visit:** new brief created (status: draft)
- **Return visit:** existing brief loaded, user can refresh or edit
- **Refresh:** re-runs AI generation, updates the brief, increments `version`
- **Edit:** a `PUT` replace (requires `If-Match`), incrementing `version`. Revision history is served by the Query Service, which indexes each write.
- **Approve:** brief reviewed and approved (status: approved), `approved_by` + `approved_at` recorded
- **Create:** approved brief used to create campaigns — each platform campaign saved as a `campaign` row (subordinate to the brief)
- **Update:** if campaigns already exist, edits UPDATE the existing campaigns on the platform (not create new ones), then update the `campaign` row. History is served by the Query Service.

**Create vs Update logic:**
- No `campaign` rows for this brief? → CREATE new campaigns
- `campaign` rows already exist? → UPDATE existing campaigns on the platform using `platform_campaign_id`, then update the row

**SSE Event Types:**
- `status` — progress messages
- `event` — extracted event/course details
- `hubspot_utm` — HubSpot UTM token
- `copy_token` — token-by-token AI output (streaming)
- `copy_done` — copy generation complete
- `copy_structured` — parsed, validated ad copy JSON
- `keywords` — keyword list
- `linkedin_strategy` — LinkedIn targeting recommendation
- `done` — stream complete

### Phase 2: Implementation (Campaign Creation)

Multi-platform campaign creation dispatched in parallel.

```mermaid
sequenceDiagram
    participant C as Client
    participant S as Campaign Service
    participant PG as PostgreSQL
    participant O as Orchestrator
    participant P as Ad Platforms

    C->>S: Submit campaign config (budget, dates, copy, platforms)
    S->>PG: Create job row (status: queued)
    S-->>C: 202 Accepted {jobId, status: queued}

    Note over S,P: Async (context.WithoutCancel)

    S->>O: Dispatch(platforms)
    O->>P: errgroup.SetLimit(5) — parallel, errors don't block others
    P-->>O: Results per platform
    O->>PG: Persist executions (one per platform, each with job_id)
    O->>PG: Update job → succeeded / partial / failed

    C->>S: GET /jobs/{id}
    S->>PG: Read job
    PG-->>C: {status: succeeded, results: [...]}
```

**Platform Creation Hierarchy:**

| Platform | Structure |
|----------|-----------|
| Google Ads (Search) | Budget -> Campaign -> Ad Group -> Keywords -> RSA Ad |
| Google Ads (Display) | Budget -> Campaign -> Ad Group -> Display Ad |
| LinkedIn | Campaign Group -> Campaign -> Dark Post -> Creative |
| Meta | Campaign -> Ad Set -> Ad |
| Reddit | Campaign -> Ad Group -> Promoted Post |
| X/Twitter | Campaign -> Line Item -> Promoted Tweet |

### Phase 3: Monitoring (Insights)

Live metrics fetched from platform APIs.

```mermaid
flowchart TD
    subgraph metrics["Monitoring Dashboard"]
        shared["**Shared Metrics Per Campaign**\nImpressions, Clicks, CTR\nSpend, CPC, CPM\nConversions, Cost per Conversion\nPacing % (actual vs expected)"]

        subgraph platforms["Per-Platform"]
            gads["Google Ads\nCampaigns + Keywords + Audience"]
            li["LinkedIn\nCampaigns"]
            meta["Meta\nCampaigns"]
            reddit["Reddit\nCampaigns"]
            x["X/Twitter\nCampaigns"]
        end

        extras["**Google Ads Extras**\nKeyword performance (top 50)\nQuality score per keyword\nAudience demographics"]

        actions["**Action Items**\nPacing alerts\nLow CTR warnings\nBudget recommendations"]
    end
```

**Pacing Calculation:**
- Daily budget campaigns: `(actual spend) / (daily budget x days) x 100`
- Lifetime budget campaigns: `(actual spend) / ((elapsed days / total flight days) x total budget) x 100`

**Pacing Thresholds:**

One ladder (`rules.StandardLadder`, product decision D2, 2026-10-13) for the brief view and
every account monitor:

| Label | Range |
|-------|-------|
| Underspending | < 50% |
| Normal | 50% to 90% (both included) |
| Constrained | above 90% to 100% (100% included) |
| Overspending | above 100% |

### Phase 4: Optimization

Actions to adjust running campaigns.

**Current:**
- **Keyword Management** (Google Ads) — bulk pause underperforming keywords, bulk remove irrelevant keywords
- **Campaign Status Toggle** (Reddit, Meta, LinkedIn, X/Twitter, Google Ads, Microsoft Ads) — ACTIVE ↔ PAUSED
- **Campaign Budget** (Google Ads, LinkedIn, Meta, Microsoft Ads, Reddit, X/Twitter) — change the amount, never the pacing model
- **Keyword Targeting** (Reddit, X) — read the keyword targeting of the one ad group / line item this service created and remove keywords from it; never the last keyword (Reddit writes default-off until exercised live)
- **Max CPC Bid** (Microsoft Ads, Reddit, Meta, X) — set the manual per-click bid on the ad group, ad set or line item this service created; refused (409) under an automated, target or non-per-click bid strategy, never a strategy switch

**Tentative:**
- **Budget & Bidding** — adjust daily/lifetime budget, change bid strategy, update keyword bids
- **Ad Copy & Creative** — A/B test variants, update copy without recreating, rotate creatives
- **Targeting** — add/remove geo targets, update audience segments, negative keywords, bid modifiers
- **Scheduling** — ad scheduling / dayparting, extend/shorten flight dates
- **Cross-Platform** — bulk status toggle, reallocate budget across platforms based on performance

## Authorization Model

```mermaid
flowchart TD
    tlf["**TLF (parent)**\n\nGlobal Teams:\n- Marketing Ops\n- PR & Comms"]

    cncf["**CNCF**\n\ncampaign_manager (this service):\n- CNCF ED\n- Marketing Ops"]

    lfai["**LF AI**\n\ncampaign_manager (this service):\n- LF AI ED\n- Marketing Ops"]

    tlf --> cncf
    tlf --> lfai
```

The service introduces **no new FGA object types** — only relations on the existing `project` type, defined in [`lfx-v2-helm/.../files/model.fga`](https://github.com/linuxfoundation/lfx-v2-helm/blob/main/charts/lfx-platform/files/model.fga#L36-L43):

| Relation | Definition (model.fga) | Used by this service? |
|----------|------------------------|-----------------------|
| `global_marketing_ops` | `[team#member]` (written on every project; no `from parent`) | **Yes — gates the Google conversion-action, audience, user and shared negative keyword lists, the Reddit, Meta and X custom-audience lists, the Microsoft remarketing lists and conversion goals, the Meta Instant Form list, the Meta pixel list (#834), the Meta Instagram account list (#1130), the Meta custom conversion list (#1138), the Meta Page list (#1148), the Meta Publisher Block List list (#835), the Meta ad account's spending limit (#1036) and the LinkedIn ad-segment and conversion-rule pickers only** (`marketing-ops-api` rule, #486, #496). Also folded into `campaign_manager`. |
| `campaign_manager` | `executive_director or global_marketing_ops` | **Yes — gates every endpoint** (reads and writes) except the Google conversion-action, audience, user and shared negative keyword lists, the Reddit, Meta and X custom-audience lists, the Microsoft remarketing lists and conversion goals, the Meta Instant Form list, the Meta pixel list (#834), the Meta Instagram account list (#1130), the Meta custom conversion list (#1138), the Meta Page list (#1148), the Meta Publisher Block List list (#835), the Meta ad account's spending limit (#1036) and the LinkedIn ad-segment and conversion-rule pickers, which need `global_marketing_ops` (see below). Does NOT cascade from parent; scoped to the project it is granted on. |
| `marketing_auditor` | `[team#member] or executive_director or global_marketing_ops or marketing_auditor from parent` | **No.** Applies to the separate Marketing Insights analytics dashboard (Snowflake-backed), which this service does not serve. Not referenced in any ruleset here. |

**Every endpoint in this service is gated on `campaign_manager`** — there is no read-only campaigns audience — **except** `GET /projects/{projectId}/google-ads/conversion-actions` (#458), `GET /projects/{projectId}/google-ads/audiences` (#496), `GET /projects/{projectId}/google-ads/user-lists`, `GET /projects/{projectId}/google-ads/shared-negative-keyword-lists` (#714), `GET /projects/{projectId}/reddit-ads/custom-audiences` (#549), `GET /projects/{projectId}/twitter-ads/custom-audiences` (#564), `GET /projects/{projectId}/microsoft-ads/remarketing-lists` and `GET /projects/{projectId}/microsoft-ads/conversion-goals` (#563), `GET /projects/{projectId}/linkedin-ads/audiences` and `GET /projects/{projectId}/linkedin-ads/conversions` (#552), `GET /projects/{projectId}/linkedin-ads/lead-forms` (#664), `GET /projects/{projectId}/meta-ads/custom-audiences` (#550), `GET /projects/{projectId}/meta-ads/lead-forms` (#550), `GET /projects/{projectId}/meta-ads/pixels` (#834), `GET /projects/{projectId}/meta-ads/instagram-accounts` (#1130), `GET /projects/{projectId}/meta-ads/custom-conversions` (#1138), `GET /projects/{projectId}/meta-ads/pages` (#1148), `GET /projects/{projectId}/meta-ads/publisher-block-lists` (#835) and `GET /projects/{projectId}/meta-ads/spending-limit` (#1036). They list every foundation's conversion actions, audiences, user lists and shared negative keyword lists on the shared Google Ads customer, custom audiences on the shared Reddit, X or Meta ad account, pixels, Instagram accounts, custom conversions, Pages, Publisher Block Lists or spend on the shared Meta ad account, or remarketing lists and conversion goals on the shared Microsoft Advertising account; the LinkedIn three read the account a LinkedIn create uses, which is the LF system account for every project without its own connection, so they can list other foundations' segments, conversion rules and Lead Gen Forms, and the Meta Instant Form list reads the Page of that same kind of shared connection. In every case `campaign_manager` includes the project's `executive_director`, a foundation-scoped role, so those reads are gated on `global_marketing_ops` of the project: the LF marketing team, granted on every project (#486). The Campaigns page is only ever accessed by campaign managers, who both read and write; the platform-metrics reads are live ad-platform data (also campaign-manager scoped), distinct from the Snowflake-backed Marketing Insights dashboard that `marketing_auditor` governs. RuleSets are evaluated against the `{projectId}` in the path; because these are project relations (not a new type), all API paths nest under `/projects/{projectId}/…` (see [api-catalog.md](api-catalog.md#api-design-rules)).

**The gateway check is project-level; data on a shared ad account is scoped in the service** —
with these exceptions, which are NOT scoped in the service: the conversion-action list (#458), the
audience list (#496), the user lists and the shared negative keyword lists (#714) are account-wide
on the shared Google Ads customer, the
custom-audience lists on the shared Reddit (#549), X (#564) and Meta (#550) ad accounts, the
Meta Publisher Block List list (#835) on the shared Meta ad account, the
Meta pixel list (#834), the Instagram account list (#1130), the custom conversion list (#1138) and the Page list (#1148) on the shared Meta ad account, that account's spending limit (#1036), the
remarketing-list and conversion-goal lists on the shared Microsoft Advertising account (#563), the
LinkedIn ad-segment and conversion-rule pickers (#552) read the shared LF LinkedIn account, and the
Meta Instant Form list (#550) reads the shared LF Page's forms; the gateway admits only
`global_marketing_ops` to them (above). A
`campaign_manager` grant on one project passes the check for that project only, but on a platform
whose single upstream account is shared by every foundation (see
[Account Tenancy](#account-tenancy)) an account-wide read would still return other foundations'
data. The account-monitor reads close that inside the service rather than at the gateway: on Google
Ads, Meta, Reddit and X they return only the campaigns this service recorded for the `{projectId}`
in the path, for every caller, ROOT included. So a direct call by a single-project
`campaign_manager`, bypassing the BFF, sees that project's own campaigns and nothing else
(lfx-self-serve-ops#897, ask 2), unless it asks for `scope=account` on a deployment with
`ACCOUNT_MONITOR_ACCOUNT_SCOPE_ENABLED` on (see below, #748).

### Indexer Resource Type Names

Resources that need cross-project listing or revision/audit history are indexed into the Query Service under a globally-unique type name (the platform maintains a single object namespace shared across services). This service declares:

| Type name | Resource |
|-----------|----------|
| `campaign_brief` | Campaign brief |
| `campaign` | Campaign execution (subordinate to a brief) |

The Query Service maintains revision history on each (re)index, so listing and audit/history for these are served from the Query Service rather than from bespoke endpoints in this service.

**Connections are intentionally *not* indexed.** Now that a connection is a singleton per provider per project, there is no collection to list and no cross-project inventory use case (the UI reads a project's connection directly via `GET /projects/{id}/connection-{provider}`). Indexing them would add cost with no consumer, so the connection tables are not declared as indexer types and are not pushed to the Query Service.

## What the Service Owns

1. **Platform connections** — CRUD for ad platform account credentials per project/foundation
2. **Upstream platform API calls** — campaign creation, status management, metrics retrieval
3. **Persistence** — campaign briefs, executions, job state, connection records
4. **Campaign orchestration** — multi-platform parallel dispatch, async job management
5. **Monitoring and analytics** — platform metrics fetch, normalization, pacing analysis, action items
6. **OAuth token management** — per-platform auth flows
7. **Rate limiting** — platform-specific write delays, retry logic (e.g. X/Twitter 1 req/sec)

## What the Service Does NOT Own

1. **AI brief generation** — stays in the UI Express layer (SSE streaming via LiteLLM). Eventually moves to this service.
2. **Issuing identity** — Heimdall at the gateway authenticates the caller and mints the
   bearer token. The service does **not** own login, the identity provider, or token issuance.
   It *does* own **verifying** that token: `internal/infrastructure/auth` checks the signature
   against Heimdall's JWKS on every authenticated request and turns the claims into the domain
   actor recorded on writes. Trusting an unverified header would make attribution forgeable by
   anything that can reach the pod.
   The claim being made here is narrow and deliberately so: **identity** is verified in
   process, **authorization** is not. The `campaign_manager` gate below is enforced by
   Heimdall RuleSets at the gateway and has no in-service equivalent, so a request that
   reaches this pod having bypassed the gateway is still treated as authorized. Verifying the
   signature buys one thing — the actor stamped on a write is the actor the token names —
   and does not turn the pod into a self-sufficient security boundary.
3. **Authorization** — OpenFGA (`campaign_manager` relation gates every endpoint except the Google conversion-action, audience, user and shared negative keyword lists, the Reddit, Meta and X custom-audience lists, the Microsoft remarketing lists and conversion goals, the Meta Instant Form list and the LinkedIn ad-segment and conversion-rule pickers, which `global_marketing_ops` gates), enforced
   at the gateway, not in this service. See the identity/authorization split in (2).
4. **Frontend** — Angular components in lfx-v2-ui
5. **Snowflake marketing KPIs** — read from the data lake via query service, not from this service
6. **HubSpot UTM integration** — owned by THIS service. Campaign lookup and create live behind
   `GET/POST /projects/{projectId}/connection-hubspot/campaigns`; the UI Express layer proxies
   them and no longer talks to HubSpot for campaign UTM itself.

## Persistence

Each resource carries a `version BIGINT` iterator (ETag/If-Match). Connections are **typed per provider** — the diagram shows `google_ads_connections` as the representative; every provider has its own analogous table (see [channel-connections-schema.md](channel-connections-schema.md)). For **briefs and campaigns**, revision history is served by the **Query Service** on each (re)index, so there are no bespoke `*_audit` tables. Attribution is not delegated to it: `campaign_briefs` (migration `000015`) and `campaigns` (migration `000016`) record the acting person inline in `created_by` / `updated_by` — see [Persistence](#persistence). **Connections are not indexed** (singleton per project, no listing/inventory consumer — see [Indexer Resource Type Names](#indexer-resource-type-names)); their `version` still powers ETag/If-Match on the connection `PUT`.

```mermaid
erDiagram
    google_ads_connections {
        UUID id PK
        UUID project_id "indexed; no cross-service FK"
        VARCHAR label
        VARCHAR account_id "customer ID"
        VARCHAR login_customer_id
        BYTEA credentials "app AES-256-GCM"
        VARCHAR status
        BIGINT version "ETag/If-Match"
        JSONB created_by "{name,email,username} — inline (not indexed)"
        JSONB updated_by "{name,email,username} — last modifier"
        TIMESTAMPTZ created_at
        TIMESTAMPTZ updated_at
    }

    campaign_briefs {
        UUID id PK
        TEXT project_id "project UUID or slug (e.g. cncf)"
        VARCHAR program_type "events/education/membership"
        VARCHAR event_slug "UNIQUE with project_id"
        TEXT url
        JSONB platforms
        JSONB event_details
        JSONB copy
        JSONB keywords
        JSONB targeting
        VARCHAR status "draft/approved/archived"
        BIGINT version "ETag/If-Match"
        JSONB approved_by "{name,email,username}"
        TIMESTAMPTZ approved_at
        JSONB created_by "{name,email,username} — inline (not indexed)"
        JSONB updated_by "{name,email,username} — last modifier"
        TIMESTAMPTZ created_at
        TIMESTAMPTZ updated_at
    }

    campaigns {
        UUID id PK
        TEXT project_id "project UUID or slug (e.g. cncf)"
        UUID brief_id FK "many campaigns share one brief"
        UUID job_id "soft ref to campaign_jobs; no FK (jobs are ephemeral, expire/purge)"
        VARCHAR platform "channel: google-ads/linkedin-ads/..."
        VARCHAR platform_campaign_id
        VARCHAR campaign_name
        VARCHAR status
        DECIMAL budget_amount
        VARCHAR budget_type "daily/lifetime"
        DATE start_date
        DATE end_date
        JSONB config_snapshot
        JSONB result
        BIGINT version "ETag/If-Match"
        JSONB created_by "{name,email,username} — captured at Orchestrator.Start (dispatch is async)"
        JSONB updated_by "{name,email,username} — last modifier"
        TIMESTAMPTZ created_at
        TIMESTAMPTZ updated_at
    }

    campaign_jobs {
        UUID id PK
        UUID brief_id FK
        VARCHAR status
        JSONB result
        TEXT error
        TIMESTAMPTZ created_at
        TIMESTAMPTZ updated_at
        TIMESTAMPTZ expires_at
    }

    campaign_briefs ||--o{ campaign_jobs : "dispatches"
    campaign_jobs ||--o{ campaigns : "creates"
    campaign_briefs ||--o{ campaigns : "drives"
```

**Tables:**
- **Per-provider connection tables** — `google_ads_connections`, `linkedin_ads_connections`, `meta_ads_connections`, `reddit_ads_connections`, `twitter_ads_connections`, `microsoft_ads_connections`, `hubspot_connections`. One strongly-typed table per provider; credentials app-encrypted; provider-specific config as first-class columns. Full definitions in [channel-connections-schema.md](channel-connections-schema.md).
- `campaign_briefs` — campaign briefs, keyed by (project_id, event_slug, delivery_type, stage) since 000030: paid and email are parallel channels on one event, and an email campaign is a SERIES with one brief per stage, so the slug alone does not name one brief. `delivery_type` names one of four surfaces, each with its own stage vocabulary: `paid-marketing`, `email`, `survey` (000052) and `newsletter` (000060, one issue of a brand's recurring HubSpot newsletter, with the single stage `Newsletter`). Tracks approval. Must be approved before campaigns can be created from it. `version` powers ETag/If-Match; edit history served by Query Service.
- `campaigns` — one row per platform campaign created or updated from a brief (subordinate to the brief). Stores campaign name, platform, platform campaign ID, budget, dates. Updated in place (not recreated) when a brief changes after campaigns exist.
- `campaign_jobs` — async job queue for multi-platform dispatch. One job per brief submission dispatches to multiple `campaigns` (one per platform).

**Database:** Tofu-provisioned PostgreSQL for shared infrastructure. CloudNativePG for local development.

## Platform Connection Management

Campaign managers can create, read, update, and remove connections to ad platforms for a given project. For the paid ad platforms in scope of this service, a connection is **singleton per provider per project** — a project holds at most one Google Ads / LinkedIn / Meta / Reddit / X / Microsoft Ads connection (enforced by `UNIQUE (project_id)` on each provider table). Where the LF runs several accounts on one provider, those accounts belong to *different projects* (e.g. TLF vs LF Events), each with its own singleton connection; there is never more than one connection of a provider on a single project. See [channel-connections-schema.md](channel-connections-schema.md#account-multiplicity-lives-at-the-project-level).

### Account Tenancy

| Tenancy | Platforms | Details |
|---------|-----------|---------|
| Shared across foundations | Google Ads, Meta Ads, Reddit, X/Twitter, HubSpot | One upstream account used by every foundation; each using project stores its own singleton connection row pointing at the shared upstream account, or resolves to the LF system connection (`model.SystemProjectID`, installed by `bootstrap-system-account`) when it has none |
| Per-foundation accounts, shared system credential | LinkedIn Ads | Several ad accounts, one per foundation (e.g. TLF, LF Events, CNCF), each under its own organization page; one singleton connection per project. Since #581 the LF system row also carries operator-installed account grants (`linkedin_ads_account_grants`, migration 000058), so one system credential serves several foundations' accounts: the account monitor is campaign-scoped like the shared platforms' |
| Not yet recorded | Microsoft Ads | No LF account is listed in [Current Platform Accounts](#current-platform-accounts), so neither grouping is asserted for it; one singleton connection per project, with an installable LF system row like every other provider |

**Where the authority lives.** Tenancy is an operational fact about how the LF runs its ad
accounts; it is not encoded in the migrations (which only enforce one live connection per provider
per project), so the "migrations are the sole authority" rule does not cover it. This section and
[Current Platform Accounts](#current-platform-accounts) below are the authority for tenancy. The
account-monitor scope guards in `internal/dispatch` cite them.

**Project scoping on shared accounts.** The Google Ads, LinkedIn (since #581), Meta, Reddit and X account monitors return
only the requesting project's own campaigns — the `platform_campaign_id`s recorded on its
`campaigns` rows for that platform — because the account they read is the one every foundation
shares. The marker is the optional dispatcher capability `service.AccountMonitorScoper`: the
dispatchers of the shared-tenancy platforms implement it (`internal/dispatch/account_monitor_scope.go`),
and `Orchestrator.ReadAccountCampaignMetrics` / `ReadReportedAccountCampaigns` filter the account
read to the project's scope before rules and totals run. Before the scope is read, the dispatcher's
credential-free precheck (`MonitorScopePrecheck`) answers the 400s its own read would: a malformed
`account_id`, and on X a monitor switched off by `TWITTER_METRICS_ENABLED`. A project with no
campaigns on the platform gets an empty monitor with no upstream call. A live recorded campaign
created under a different account than the requested one fails the read with 409 rather than a
partial picture (lfx-self-serve-ops#897). The project's campaigns deleted in this service stay in
the scope, because a local delete does not stop the upstream campaign, unless one does not fit the
requested account — recorded under a different account (on Google Ads, Reddit and X, also recording
none), or carrying an id the platform cannot read — or another project has since taken it over
(holds it live, or recorded it later even if since deleted);
such a campaign is omitted, never a 409. Microsoft does not implement the capability, so its monitor
stays account-wide. LinkedIn implements it since #581 (its system row's grants make one credential serve several
foundations' accounts), and like Google Ads it names the default account from the project's recorded campaigns
when the caller omits one. Unlike Google Ads, Reddit and X, a campaign recording no account does not fail its
monitor: it is kept, as the connection's account, when the project's own connection serves the read, and omitted
(logged) when the LF system credential serves it, since that credential is shared between foundations; a failure
resolving which credential serves the read is an error, and omitting `account_id` when no campaign records an
account is still a 409. Implementing it is how a platform is recorded as shared in code: if a platform's
tenancy changes, change its dispatcher in the same change as the tables here.

**Account-wide read (#672; every campaign manager since #748; OFF).** The five scoped monitors, and
Microsoft's since #751, also take an opt-in `scope=account`, which skips the project scope and returns
every campaign enabled now on the account (#751: served in the window or not, no paused one), whoever
created it, with the same rules and totals over those rows (so Google Ads still
hides the operator's "zz" scratch campaigns, as on every read). Each row carries
`recorded_project_id`, the project this service records the campaign for. Of the rows recording the
id (live first, else the latest binding), the first whose provenance fits the monitored account
labels it; failing that, the first that records no account (written before account stamping: still
an LFX record of that id, and the label grants nothing, unlike the scoping above, which fails closed
on it); one confirmed under a different account never does (Reddit and X ids are unique only within
an account). It is absent when none qualifies, so a caller can mark campaigns created outside LFX. It is
admitted for any caller the project-api gateway rule admits on the project (`campaign_manager`,
which also admits a foundation's executive director). Until #748 it also required
`global_marketing_ops`, at the gateway and in `ConnectionService.admitAccountWideMonitor`; on 11 Dec
2026 the product decision was that every campaign manager sees every campaign on the ad account
they pick, since foundations and ad accounts do not map one-to-one. It changes the scoping above,
so it is behind `ACCOUNT_MONITOR_ACCOUNT_SCOPE_ENABLED` (400 while off), the switch that withdraws
it; every request without `scope` keeps the project-scoped read unchanged.

**Requested-account guards.** Five platforms carry one —
`requireLinkedInManagedAccount`, `requireMetaManagedAccount`, Reddit's `resolveMonitorClient`,
`requireTwitterManagedAccount` and `requireMicrosoftManagedAccount` — each refusing a requested
`account_id` other than the one the project's own connection stores
(`domain.ErrAccountNotManagedByConnection`, 400). The check is LIVE on LinkedIn, where a project can
name another foundation's account, and DEFENSIVE on Meta, Reddit and X, where every project's stored
account is the same shared one. On Meta, Reddit and X the guard needs the stored connection, so it
runs only after project scoping: a wrong `account_id` there gets 200 empty when the project has no
campaigns recorded on the platform, and 409 when its recorded campaigns belong to another account;
only a scope that fits the requested account reaches the 400. Google Ads has no such guard and needs none for isolation: project
scoping means naming another customer returns only this project's campaigns recorded there, or a
409. Microsoft's guard runs regardless of its unrecorded tenancy. If a platform moves to an account per foundation,
or Microsoft's account is recorded, update both tables here in the same change.

> **Future organic/communication channels** (Slack workspaces, Discord servers, social accounts) may legitimately need *multiple instances per project* — a shape the current singleton `UNIQUE (project_id)` per-provider tables do **not** accommodate. Those channels are out of scope for this paid-platform migration; when they land, their tables will drop the `UNIQUE (project_id)` constraint and their API will use a collection shape (`/projects/{id}/slack-connections/{id}`). This is called out so the singleton decision here is understood as scoped to paid ad platforms, not a claim about every future channel.

## Current Platform Accounts

Each platform has a different tenancy model. Most platforms use a single shared account across all foundations (campaigns separated by naming convention). Of the recorded platforms, LinkedIn alone runs separate accounts per foundation, meaning each of those projects connects to its own ad account. Microsoft Ads appears in neither table: its LF account is not yet recorded here (see [Account Tenancy](#account-tenancy)).

**Single shared account:**

| Platform | Account | Notes |
|----------|---------|-------|
| Google Ads | Manager: 9746983954, Customer: 8666746580 | All foundations, distinguished by naming convention |
| Meta Ads | Account act_193556282970417, Page 41911143546 | All foundations, distinguished by naming convention |
| Reddit Ads | Account t2_gv9wtbfa | All foundations, distinguished by naming convention |
| X/Twitter Ads | Account 8r7gb (funding instrument pending) | All foundations, distinguished by naming convention |
| HubSpot | Single private app token (org-wide) | Per-project brand kits, footers, templates |

**Separate accounts per foundation:**

| Platform | Foundation | Account |
|----------|-----------|---------|
| LinkedIn Ads | TLF (the prod LF system row) | Account 538170226 "The Linux Foundation", Org 208777 |
| LinkedIn Ads | LF Events | Account 509430019 |

The prod LF system row's default account is confirmed (owner runbook, cs#579, 2026-11-14) as
538170226 "The Linux Foundation" with org 208777, not LF Events 509430019. #581 gives LF Events as
account 509430019 / org 208777 and CNCF as 500928401 / org 12893459; the marketing-ops LinkedIn user
manages five ad accounts in all, which are the candidates for grants. Further foundation accounts reach the system
row as grants installed with `bootstrap-system-account -linkedin-grant account:org[:label]`, each
verified with LinkedIn before it is written; a grant is the only way the system row addresses an
account other than its own.

This distinction matters for the connection CRUD, but it does **not** change the cardinality: every project has at most one connection per provider. Google Ads, Meta, Reddit and X are shared upstream accounts, so multiple projects' singleton connections may point at the same `account_id`; LinkedIn uses separate accounts, so each of those projects' singleton connection points at its own. Either way the API and schema are singleton per project (see [Platform Connection Management](#platform-connection-management)).

## Future: Organic & Communication Channels

Beyond paid ad platforms, the campaign service will manage connections to organic channels for unified marketing operations. One project can have multiple channels of the same type (e.g., multiple Slack workspaces or Discord servers).

| Paid (current) | Email | Organic | Community |
|----------------|-------|---------|-----------|
| Google Ads | Email / HubSpot | LinkedIn Org | Slack (multiple per project) |
| LinkedIn Ads | (per-project brand kits, footers, templates) | Twitter/X Org | Discord (multiple per project) |
| Meta Ads | | Bluesky | |
| Reddit Ads | | Mastodon | |
| X/Twitter Ads | | YouTube | |
| Microsoft Ads | | | |

### Database Schema

Persistence uses **strongly-typed, one-table-per-provider** schemas rather than a single generic `channel_connections` table with an untyped `metadata` blob. Credentials and configuration differ materially between providers, so folding them into untyped JSON would weaken the contract and make the API harder to develop and validate against (especially for agents). Each supported provider gets its own table with provider-specific columns.

Every table that maps to an LFX platform resource type carries a `version BIGINT` iterator that powers the platform-idiomatic **ETag / `If-Match`** optimistic-concurrency controls on `PUT`s (pattern per [2026-05-CloudNativePG](https://github.com/linuxfoundation/lfx-architecture-scratch/tree/main/2026-05-CloudNativePG)). `project_id` is a plain indexed column (owned by the project-service; no cross-service FK) typed `TEXT`, because a project is addressed by its UUID **or** its slug (e.g. `cncf`) and the API contract advertises the same — the `campaign_briefs`/`campaigns` tables use `TEXT project_id` accordingly (migration `000003`). Credentials are encrypted at the application layer (AES-256-GCM) using a key from a Kubernetes secret — not pgcrypto.

The full table definitions — per-provider connection tables **plus** `campaign_briefs` and `campaigns` — live in [channel-connections-schema.md](channel-connections-schema.md) and are not duplicated here. Revision history for briefs and campaigns is served by the Query Service on each (re)index, so this service keeps no separate revision store. Attribution is NOT delegated to it: `campaign_briefs` (migration `000015`) and `campaigns` (migration `000016`) record the acting person inline in `created_by` / `updated_by`, because campaigns execute under shared system accounts — no ad platform can report who acted — and the index is a rebuildable projection that must not be the only home of an audit trail. Connection tables are not indexed (singleton per project; no listing consumer).

## Supported Platforms

| Platform | Auth | API Style | Key Details |
|----------|------|-----------|-------------|
| Google Ads | OAuth 2.0 | gRPC | Budget in micros (write: ×1M; read: ÷1M), no GAQL date fields in v23+ |
| LinkedIn Ads | OAuth 2.0 | REST (v202611) | Targeting profiles (skills + groups), geo URN resolution, `feedDistribution: NONE` for dark posts |
| Meta Ads | Bearer token | REST (Graph API) | ISO geo codes, objective-to-parameter mapping |
| Reddit Ads | OAuth 2.0 | REST | Token refresh with expiry buffer, subreddit targeting |
| X/Twitter Ads | OAuth 1.0a (HMAC-SHA1) | REST (v12) | 1 req/sec write rate limit, exponential backoff retry |
| HubSpot | Bearer token (private app) | REST | UTM campaign lookup/create for tracking |

## Campaign-to-Project Mapping

Campaign attribution to projects is based on the campaign naming convention:

```
Program | Event Name | Region | Objective | Targeting | Ad Format | Project | Funnel | Date

Example:
Events | KubeCon NA 2025 | EMEA | Conversions | Intent | Search | cncf | MoFU | 2025-06-01
```

The data pipeline parses campaign names to attribute them to the correct foundation/project. No manual mapping entry needed once the naming convention is followed.

This service's own reads do not parse names. The project-scoped reads — the keyword and audience
insights and the Google Ads, LinkedIn (since #581), Meta, Reddit and X account monitors — attribute an
upstream campaign to a project by `campaigns.project_id`, the row this service wrote when it created
or adopted the campaign. A campaign this service neither created nor adopted is therefore not in any
project's Google Ads, LinkedIn, Meta, Reddit or X monitor, however it is named (the Microsoft monitor
stays account-wide).

## Migration Path

The existing campaign code lives in three layers in the Angular monorepo:

```mermaid
flowchart LR
    subgraph before["Current — Express BFF"]
        proxy["campaign-proxy.service.ts"]
        metrics["campaign-metrics.service.ts"]
        gads["google-ads.service.ts"]
        li["linkedin-ads.service.ts"]
        meta["meta-ads.service.ts"]
        reddit["reddit-ads.service.ts"]
        xads["x-ads.service.ts"]
    end

    subgraph after["Target — Go Service"]
        orch["Campaign orchestration"]
        platform["Platform API calls"]
        persist["Persistence layer"]
        oauth["OAuth management"]
        rate["Rate limiting"]
        norm["Metrics normalization"]
    end

    before -->|port| after

    subgraph remains["Express BFF (after)"]
        ai["AI brief generation (SSE)"]
        ctrl["campaign.controller.ts\n(thin proxy to Go service)"]
    end

    style before fill:#fee,stroke:#c00
    style after fill:#efe,stroke:#0a0
    style remains fill:#fff,stroke:#999
```

### Phase 1: Scaffold + Persistence (ships first)

Go service scaffold, database schema, repository layer. Solves the data loss problem (in-memory job map, briefs lost between sessions, state breaks across 3 replicas).

### Phase 2: Port Platform Services (one PR per platform)

Each platform ported independently. Express controller becomes thin proxy. Old TypeScript service removed per platform.

### Phase 3: Orchestration + Metrics

Campaign orchestration, multi-platform dispatch, metrics normalization moved to Go.

### Phase 4: Deployment + Cutover

Helm chart, httproute, ruleset, environment config. Express routes proxy to Go service.

## Known Limitations and Gotchas

1. **Multi-replica state loss** — current in-memory job map loses state across replicas. Persistence layer fixes this.
2. **Google Ads Go SDK gap** — no official Go client library. Need raw gRPC proto compilation or REST fallback.
3. **SSE streaming boundary** — AI brief generation stays in Express. Brief result crosses service boundary after stream completes.
4. **Platform API quirks** — LinkedIn `feedDistribution: NONE`, Reddit token expiry race, X 1 req/sec write limit. All encoded in current TypeScript and must be preserved in Go port.
5. **Campaign naming collision** — Google Ads fails on duplicate names. Retry adds timestamp suffix.
6. **Demand Gen geo targeting** — Google Demand Gen doesn't support campaign-level geo; applied at ad group level.
