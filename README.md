# LFX V2 Campaign Service

A collection of service endpoints to support Marketing Operations
campaign creation and management.

## API Endpoints

- `/livez`: `GET` — checks that the service is alive (liveness
  probe). Returns `200` with a `text/plain` body of `OK`. Does not
  depend on database availability.
- `/readyz`: `GET` — checks that the service is able to take inbound
  requests (readiness probe), including a PostgreSQL connectivity
  check. Returns `200` with a `text/plain` body of `OK` when ready,
  or `503` when not ready.
- `/metrics`: `GET` — Prometheus metrics in the text exposition
  format. Served on the same port as the API, and available in
  no-database mode and during a cold start (a scrape target that only
  appears once the database is up is exactly backwards). See
  [Metrics](#metrics) below.

These three endpoints are unauthenticated and are excluded from the
generated public API documentation. They are also absent from the Helm
chart's `HTTPRoute` and Heimdall `RuleSet`, so they are reachable only
in-cluster (kubelet probes and the Prometheus scraper), never through
the public gateway.

## Metrics

`GET /metrics` serves the Prometheus text exposition format. The
endpoint takes **no configuration** — there is no environment variable
to enable it and no separate metrics port. It is independent of the
`OTEL_*` settings below: `OTEL_METRICS_EXPORTER` defaults to `none`, so
wiring these instruments to the OTLP pipeline would leave `/metrics`
empty in the default deployment.

Service metrics:

| Metric | Type | Labels | What it answers |
| --- | --- | --- | --- |
| `campaign_dispatch_total` | counter | `platform`, `outcome` | Are campaigns actually landing on each ad platform? `outcome` is one of `success`, `skipped`, `failure`, `panic` — `panic` is separate because it is a bug in this service, not an upstream refusal. |
| `campaign_job_transitions_total` | counter | `status` | Dispatch jobs reaching each state (`running`, `succeeded`, `partial`, `failed`). A growing gap between `running` and the terminal states means jobs are getting stuck — the terminal transition is recorded only when the status write actually persisted, so a job stuck by a failed write leaves the gap open rather than closing it. |
| `campaign_upstream_calls_total` | counter | `platform`, `operation`, `outcome` | Upstream ad-platform API call volume and error rate. |
| `campaign_upstream_call_duration_seconds` | histogram | `platform`, `operation`, `outcome` | Upstream ad-platform latency. Timed only after the pre-platform guards pass, so local refusals do not drag the quantiles toward zero. Bucketed on the service's own call budgets (10ms…45s, with edges on the 20s/30s/45s ceilings) rather than the OTel default, whose ms-scale boundaries would collapse every healthy call into one bucket. |
| `campaign_monitor_unmeasured_rows_total` | counter | `platform`, `class` | Account-monitor campaign rows returned with `fetch_failed=true` — why the monitor's totals may understate an account. `class` is one of `auth`, `throttle`, `upstream_5xx`, `decode`, `no_report` (a report-backed account with no finished report yet — expected on a first read), `other` (a failure the client did not classify) or `unknown` (a client reported a class outside that set, i.e. classification drift). |
| `campaign_db_pool_*` | gauge / counter | none | Database pool health: acquired, idle, total, max and newly-established connections, plus canceled and empty acquires. Exported only when a pool is actually wired — see below. |

Plus the standard Go runtime and process collectors.

**Label cardinality.** No metric here carries a campaign id, brief id,
project id, job id, account id or URL as a label value — an unbounded
label creates one retained time series per distinct value and is the
classic way to take a Prometheus server down. `platform` is mapped
through a closed provider set and anything outside it collapses to
`unknown`; the outcome and monitor failure-class labels are closed enums; and `operation` passes a
shape guard that admits short lower-snake tokens and degrades anything
id-shaped or derived to `unknown`. No metric name, label
or help string carries a credential, DSN or token.

**Absent pool metrics are meaningful.** When no database is wired (no-DB
mode, or a cold start before the pool opens) the `campaign_db_pool_*`
series are **not exported at all**, rather than exported as zeroes. A
zero is a measurement: reporting `max_connections=0` for a service
running without a database is indistinguishable from a pool that has
collapsed, and would fire a false exhaustion alert.

**Scraping.** The chart sets `prometheus.io/scrape`,
`prometheus.io/path` and `prometheus.io/port` on the pod template by
default, so a discovery-based collector picks the pod up with no further
configuration. `prometheus.io/port` is derived from `service.port` in
the template rather than hardcoded in `values.yaml`, so the scrape port
cannot drift from the port the container listens on. A deployment that
overrides `podAnnotations` replaces the map, so it must re-declare
`prometheus.io/scrape` and `prometheus.io/path` to keep being scraped.

## Environment variables

Configuration priority: CLI flags > environment variables > defaults.

### Required (startup)

When any PostgreSQL setting is supplied, the set must be complete or
the process exits non-zero. Fully omitting all database settings is
allowed for unit tests / metadata-only local runs (no-DB mode; `/readyz`
stays process-ready without a pool). In-cluster they are typically
injected from the ExternalSecret-managed Kubernetes secret
(`lfx-v2-campaign-service-secrets` in namespace
`lfx-v2-campaign-service`; keys `host`, `port`, `username`,
`password`, `dbname`, `engine`, `credential-encryption-key`).

- `PGHOST` (secret key `host`) — PostgreSQL hostname
- `PGUSER` (secret key `username`) — PostgreSQL username
- `PGPASSWORD` (secret key `password`) — PostgreSQL password
  (never logged)
- `PGDATABASE` (secret key `dbname`) — PostgreSQL database name
- `CREDENTIAL_ENCRYPTION_KEY` (secret key
  `credential-encryption-key`) — base64-encoded 32-byte AES-256
  key used to encrypt ad-platform connection credentials at rest.
  Required whenever a database is configured. **Rollout
  prerequisite:** provision this key on
  `lfx-v2-campaign-service-secrets` (via ExternalSecret sync)
  before deploying the chart revision that references it; otherwise
  the pod stays in `CreateContainerConfigError`.

The service composes the DSN in-process from these fields (no
`DATABASE_URL` env var required).

#### Local / test sample key

For laptop runs against the RDS tunnel (or any local Postgres), you
can use this **non-production** sample (base64 of the 32-byte ASCII
string `LFX-campaign-local-dev-aes-256!!`):

```sh
# !!! WARNING !!!
# This is a *TEST/EXAMPLE* key for local/dev use only.
# NEVER use this in production or shared environments!
# -----------------------------------------------------
# (test/dev/example: base64-encoded 'LFX-campaign-local-dev-aes-256!!')
# Example (use printf so the *plaintext* stays exactly 32 bytes — a trailing
# newline from echo would make it 33 and break AES-256 key length):
#   printf '%s' 'LFX-campaign-local-dev-aes-256!!' | base64
export CREDENTIAL_ENCRYPTION_KEY='TEZYLWNhbXBhaWduLWxvY2FsLWRldi1hZXMtMjU2ISE='
```

Again, do **not** use this value in shared, staging, or production clusters.
Generate a real key for those environments, for example:

```sh
openssl rand -base64 32
```

### Optional (with defaults)

- `PGPORT` (default `5432`; secret key `port`) — PostgreSQL port
- `PGENGINE` (default empty) — when set, must be `postgres` or
  `postgresql`
- `PORT` (default `8080`) — HTTP listen port (CLI flag `-p`)
- `HOST` (default `*`) — bind interface; `*` means all interfaces
  (CLI flag `-bind`)
- `DEBUG` (unset) — set to `true` to enable debug logging
  (CLI flag `-d`)
- `JWKS_URL` — key set every bearer token is verified against (defaults
  to the in-cluster Heimdall JWKS URL). Set but not an absolute URL
  fails startup rather than degrading verification.
- `JWT_AUDIENCE` (default `lfx-v2-campaign-service`) — required audience
- `JWT_ISSUER` (default `heimdall`) — required issuer
- `JWT_AUTH_DISABLED_MOCK_LOCAL_PRINCIPAL` (default unset) — local
  development only: when non-empty it **disables JWT verification** and
  attributes every request to this principal, logging a `WARN` on every
  boot that sets it. Two independent guards keep it out of a deployed
  environment: the chart refuses to render it, and at runtime the pod fails
  startup rather than degrading whenever it detects it is running in a
  cluster — so the failure is a crash-loop, not a silently unauthenticated
  service. Worth knowing before debugging a rollout that will not come up.
  The runtime guard is a detection, not a proof: it looks for
  `KUBERNETES_SERVICE_HOST` and the service-account directory, so a manifest
  applied outside the chart that both sets this variable and suppresses those
  two signals (an explicit empty `KUBERNETES_SERVICE_HOST` plus
  `automountServiceAccountToken: false`) is not caught. That combination is
  three deliberate, visible changes rather than one env line, which is the
  bar the guard is built to — see `internal/infrastructure/config/config.go`.
- `NATS_URL` — NATS server URL (reserved for messaging; defaults to
  in-cluster NATS URL)
- `EVENT_URL_NAT64_PREFIXES` (default unset) — comma-separated
  RFC 6052 §2.2 **network-specific** NAT64 prefixes this cluster uses,
  e.g. `2a01:4f8:1::/48`. Only `/32`, `/40`, `/48`, `/56`, `/64` and
  `/96` are valid lengths; a malformed value or a wrong length
  **panics at startup**, deliberately, so a typo stops the pod rather
  than decoding at the wrong offset for its lifetime.

  Unset is correct for a cluster with no NAT64, and the well-known
  `64:ff9b::/96` is decoded regardless. It cannot be discovered
  in-process: a network-specific prefix is carved from the operator's
  own global unicast space and is indistinguishable from any other
  public prefix. On a cluster that uses one, leaving it undeclared is a
  live SSRF hole — the translator, not this service, makes the IPv4
  connection, so an address encoding `169.254.169.254` passes every
  check here and the fetch reaches the cloud metadata endpoint.
- `REDDIT_METRICS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to Reddit Ads metrics reads. Only the exact value
  `true` enables them; unset or any other value (including `TRUE` or
  a typo) fails closed, and
  `GET .../campaigns/{campaign_id}/metrics` answers 400 "not
  supported for this campaign's platform" for a Reddit campaign. It
  also gates the Reddit audience and keyword performance reads
  (`GET /projects/{project_id}/reddit-ads/audience` and
  `.../reddit-ads/keywords`), which answer 400 "not supported" while off.
  Off by default because no request has yet been made against a live
  Reddit ad account (LFXV2-3282). The request and response shapes now
  follow Reddit's official public OpenAPI document, but behaviour a
  schema cannot express — zero-activity rows, the account's attribution
  window — is still unconfirmed, and a read returning 200 would look
  authoritative to every consumer. The chart
  sets it to `"false"`
  (`charts/lfx-v2-campaign-service/values.yaml`); flip it only after
  the contract is verified against a live Reddit ad account.
- `REDDIT_AUDIENCE_EXTRA_DIMENSIONS_ENABLED` (default unset, i.e. OFF) —
  opts a deployment IN to the Reddit audience read's `placement`,
  `region`, `dma` and `interest` dimensions
  (`GET /projects/{project_id}/reddit-ads/audience?dimensions=...`,
  #863). Only the exact value `true` enables them; while off, a read
  naming any of them answers 400 "not supported" before any credential
  is resolved, and the default `gender`, `country`, `community` read is
  unaffected. `REDDIT_METRICS_ENABLED` still gates the whole read. Off by
  default because these four breakdowns follow Reddit's published
  OpenAPI document but have not been read from a live ad account. The
  chart sets it to `"false"`
  (`charts/lfx-v2-campaign-service/values.yaml`).
- `REDDIT_AUDIENCE_DATE_DIMENSION_ENABLED` (default unset, i.e. OFF) —
  opts a deployment IN to the Reddit audience read's `date` dimension
  (`GET /projects/{project_id}/reddit-ads/audience?dimensions=date`,
  #878): Reddit's `DATE` report breakdown, a daily trend with one bucket
  per UTC day of the window that Reddit reported delivery for, oldest
  first; days with no rows are absent, not zero. Only the exact value `true`
  enables it; while off, a read naming `date` answers 400 "not
  supported" before any credential is resolved, and every other
  dimension is unaffected. Independent of
  `REDDIT_AUDIENCE_EXTRA_DIMENSIONS_ENABLED`; `REDDIT_METRICS_ENABLED`
  still gates the whole read. Off by default because `DATE` follows
  Reddit's published OpenAPI document but has not been read from a live
  ad account. The chart sets it to `"false"`
  (`charts/lfx-v2-campaign-service/values.yaml`).
- `REDDIT_AUDIENCE_AD_DIMENSIONS_ENABLED` (default unset, i.e. OFF) —
  opts a deployment IN to the Reddit audience read's `ad_group` and `ad`
  dimensions (`GET /projects/{project_id}/reddit-ads/audience?dimensions=ad_group`,
  `dimensions=ad`, #890): Reddit's `AD_GROUP_ID` and `AD_ID` report
  breakdowns, one bucket per ad group or ad with the id as its value, so
  the ad groups a split create makes (#807) can be measured one by one.
  Only the exact value `true` enables them; while off, a read naming
  either answers 400 "not supported" before any credential is resolved,
  and every other dimension is unaffected. Independent of the extra and
  date flags; `REDDIT_METRICS_ENABLED` still gates the whole read. Off by
  default because both breakdowns follow Reddit's published OpenAPI
  document but have not been read from a live ad account. The chart sets
  it to `"false"` (`charts/lfx-v2-campaign-service/values.yaml`).
- `CAMPAIGN_JOB_RETENTION` (default `4320h`, i.e. 180 days) — how long a
  **terminal** campaign job (`succeeded`, `partial`, `failed`) is kept
  before the retention sweeper deletes it. A Go duration string.

  `campaign_jobs` is otherwise append-only: nothing else in the service
  deletes a row, so without the sweeper the table grows with every brief
  dispatch forever, and the stuck-job recovery sweep pays for that
  growth on every pass. One bounded, ordered batch is deleted per pass
  (see `JobRepo.PruneTerminalJobs`), so a large backlog drains over
  several passes rather than in one long transaction. Every replica runs
  it without leader election, exactly as the stuck-job sweeper does —
  overlapping passes are harmless because the delete is bounded and
  idempotent.

  Only **terminal** jobs are ever eligible, enumerated as an allow-list
  rather than as "not queued/running". A queued or running row is never
  deleted at any age: an old non-terminal row is a **stuck job**, which
  is precisely the record needed to investigate a dispatch that never
  finished. (The recovery sweeper fails those out after 15m, at which
  point they become terminal and their retention window starts from that
  transition.) Age is measured on `updated_at` — when the job reached
  its terminal state — so a job created months ago but completed
  yesterday counts as recent history.

  The default is deliberately long because these rows are the audit
  trail of real ad spend. Unset, empty, unparseable (`30 days` and `7d`
  are **not** valid Go durations) and non-positive values all fall back
  to the 180-day default rather than to a short window, so a typo cannot
  cause early deletion — the rejected value is logged at startup.

- `REDDIT_KEYWORD_TARGETING_WRITES_ENABLED` (default unset, i.e. OFF) —
  opts a deployment IN to BOTH Reddit ad-group targeting writes: removing
  keywords (`POST .../campaigns/{campaign_id}/keyword-targeting/removals`)
  and adding negative keywords to `excluded_keywords`
  (`POST .../campaigns/{campaign_id}/negative-keywords`). Enabling it
  enables both. Only the exact value `true` enables them; anything else
  fails closed and both endpoints answer 400 for a Reddit campaign. Off by default because
  Reddit replaces an ad group's targeting as a whole, so the write sends
  back every dimension it read, and that round trip has not been
  exercised against a live ad account. The read
  (`GET .../keyword-targeting`) is not gated. The chart sets it to
  `"false"`.
- `REDDIT_CONVERSION_EVENT_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `redditConfig.conversionEvent` (#549), the pixel event a
  conversions campaign optimizes toward (sent as `optimization_goal` on the
  campaign and the ad group instead of the default `PURCHASE`). Only the
  exact value `true` enables it; anything else fails closed, and a create
  that sets the field is refused with a 400 before any job exists. Off by
  default because no live create has yet confirmed Reddit accepts a goal
  other than `PURCHASE` on a CONVERSIONS campaign under budget optimization.
  The chart sets it to `"false"`.
- `REDDIT_CUSTOM_AUDIENCES_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to Reddit custom audiences (#549): the create inputs
  `redditConfig.customAudienceIds` / `excludedCustomAudienceIds` (the ad
  group's `targeting.custom_audience_ids` / `excluded_custom_audience_ids`)
  and the picker read `GET /projects/{project_id}/reddit-ads/custom-audiences`.
  Only the exact value `true` enables them; anything else fails closed: a
  create setting either list is refused with 400 before any job exists, and
  the read answers 400. Off by default because both shapes come from Reddit's
  public v3 OpenAPI document and have not been exercised against a live ad
  account. The audiences live on the ad account every foundation shares, so
  the create inputs also need `global_marketing_ops` on the project (403
  otherwise) and the read is gated on it at the gateway. The chart sets it to
  `"false"`.
- `REDDIT_TARGETING_RESOLUTION_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to resolving `redditConfig.subreddits` and `interests` before
  create (#549): each community is confirmed with `GET /targeting/communities`
  and each interest resolved to its id with `GET /targeting/interests`. An
  unknown value is a synchronous 400 (the pre-check fails open when the read
  cannot run) and, at dispatch, a job failure with nothing created (fail
  closed). Only the exact value `true` enables it; anything else keeps the
  create as before. Not role-gated. The chart sets it to `"false"`.
- `REDDIT_VIDEO_ENABLED` (default unset, i.e. OFF) — opts a deployment IN
  to Reddit VIDEO posts (#549): `redditConfig.videoAssetId` (a stored
  `video/mp4`) and `thumbnailAssetId` (a stored PNG or JPEG), authored as a
  VIDEO post whose video and thumbnail Reddit fetches from short-lived signed
  URLs; the video's URL serves only `video/mp4`. It also needs the signed
  creative-asset URLs configured. Only the exact value `true` enables it;
  anything else fails closed, and a create naming either field is refused
  with a 400 before any job exists. It names no account resource; it keeps a
  post shape no live create has sent off the shared ad account. The chart
  sets it to `"false"` (`app.environment.REDDIT_VIDEO_ENABLED.value`).
- `REDDIT_CAROUSEL_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to Reddit CAROUSEL posts (#661): `redditConfig.carouselCards`, 2 to 6
  cards each naming a stored PNG or JPEG (`imageAssetId`), a `headline` and a
  `destinationUrl`, authored as one CAROUSEL post whose images Reddit fetches
  from short-lived signed URLs. It also needs the signed creative-asset URLs
  configured. Only the exact value `true` enables it; anything else fails
  closed, and a create naming `carouselCards` is refused with a 400 before any
  job exists. It names no account resource; it keeps a post shape no live
  create has sent off the shared ad account. The chart sets it to `"false"`
  (`app.environment.REDDIT_CAROUSEL_ENABLED.value`).
- `REDDIT_TEXT_ADS_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to `redditConfig.textBody` (#1215): one Reddit TEXT post, a free-form ad
  with a headline and a plain text body (at most 40,000 characters) and no
  media. Only the exact value `true` enables it; anything else fails closed,
  and a create naming `textBody` is refused with a 400 before any job exists.
  It names no account resource; it keeps a post shape no live create has sent
  off the shared ad account. The chart sets it to `"false"`
  (`app.environment.REDDIT_TEXT_ADS_ENABLED.value`).
- `REDDIT_TARGETING_EXCLUSIONS_ENABLED` (default unset, i.e. OFF) — opts
  a deployment IN to `redditConfig.excludedSubreddits` and
  `redditConfig.excludedGeoTargets` (#549), sent at create time as the ad
  group's `excluded_communities` and `excluded_geolocations`. Only the
  exact value `true` enables them; anything else fails closed, and a
  create naming either is refused with a 400 before any job exists. It
  names no account resource; it keeps a shape no live create has sent
  off the shared ad account. The chart sets it to `"false"`
  (`app.environment.REDDIT_TARGETING_EXCLUSIONS_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once a live create confirms it.
- `REDDIT_SUBCOUNTRY_GEO_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `redditConfig.subCountryGeoTargets` (#549 gap 11): Reddit
  region, city and DMA geolocation ids (`US-CA`, `CA:6167865`, `662`), each
  confirmed with `POST /targeting/geolocations_validations` before anything is
  created and sent in the ad group's `targeting.geolocations` after the
  countries. Only the exact value `true` enables it; anything else fails
  closed, and a create naming the field is refused with a 400 before any job
  exists. Not role-gated. Neither the read nor a sub-country create has been
  exercised live. The chart sets it to `"false"`.
- `REDDIT_SUBCOUNTRY_EXCLUSIONS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `redditConfig.excludedSubCountryGeoTargets` (#865): Reddit
  region, city and DMA geolocation ids to exclude inside a country the create
  targets as a whole (`geoTargets`, or the `US` default), confirmed with the
  same `POST /targeting/geolocations_validations` read as
  `subCountryGeoTargets` before anything is created and sent in the ad group's
  `targeting.excluded_geolocations` after the country exclusions. Only the
  exact value `true` enables it; anything else fails closed, and a create
  naming the field is refused with a 400 before any job exists. Not
  role-gated. No live create has sent one yet. The chart sets it to
  `"false"`.
- `REDDIT_NEGATIVE_KEYWORDS_AT_CREATE_ENABLED` (default unset, i.e. OFF) — opts
  a deployment IN to `redditConfig.negativeKeywords` (#901): 1 to 60 Broad
  negative keywords sent at create time as the `targeting.excluded_keywords`
  of the create's one ad group. A create with negative keywords and no
  `keywords`, or with `subreddits` (a split create would leave the subreddit
  ad group serving on the excluded terms), is refused. Only the exact value `true` enables it; anything else fails
  closed, and a create naming the field is refused with a 400 before any job
  exists. Separate from `REDDIT_KEYWORD_TARGETING_WRITES_ENABLED`, which
  gates the after-create write. Not role-gated. No live create has sent one
  yet. The chart sets it to `"false"`.
- `REDDIT_PLACEMENT_TARGETING_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `redditConfig.placements`, `platforms` and
  `expandTargeting` (#549 gap 7), sent at create time as the ad group's
  `targeting.locations`, `platforms` and `expand_targeting` in place of the
  fixed `FEED` + `COMMENTS_PAGE`, `ALL` and `true`. Only the exact value
  `true` enables them; anything else fails closed, and a create naming any of
  them is refused with a 400 before any job exists. Not role-gated. No live
  create has sent a non-default value yet. The chart sets it to `"false"`.
- `REDDIT_ALLOW_COMMENTS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `redditConfig.allowComments` (#852), sent as the
  `allow_comments` of the post the service authors for the ad (image, video,
  carousel or text) in place of the fixed `false`. Only the exact value `true`
  enables it; anything else fails closed, and a create naming the field
  (either value) is refused with a 400 before any job exists. It is refused
  with `postUrl` too, whose existing post is not changed. Not role-gated.
  Comments on a sponsored post are public, so enable it only where someone
  moderates them. The chart sets it to `"false"`.
- `REDDIT_EVENT_TRACKERS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `redditConfig.eventTrackers` (#861), the third-party
  trackers sent as `event_trackers` on every ad the create makes (CLICK or
  VIEW, https URLs on a domain Reddit accepts, read from
  `GET /third_party_trackers` before any write). Only the exact value `true`
  enables it; anything else fails closed, and a create naming the field is
  refused with a 400 before any job exists. Not role-gated. The chart sets
  it to `"false"`.
- `REDDIT_BID_STRATEGIES_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `redditConfig.bidding.strategy` `"targetCost"` (Reddit
  `TARGET_CPX`) and `"costCap"` (`MAXIMIZE_VOLUME`) (#880), each with
  `bidAmount` as the target cost or cost cap. Under campaign budget
  optimization the amount is the campaign's `bid_value` and the campaign and
  every ad group carry the strategy and the objective's bid type. Objectives
  `awareness`, `traffic` and `conversions` only; `"targetCost"` is refused
  with `traffic` (#1192) and `"costCap"` with `conversions` (#1196), which
  Reddit does not support. Only the exact value `true` enables it; anything
  else fails closed, and a create naming either strategy is refused with a 400
  before any job exists. Not role-gated. Paused prod creates with a target cost
  on `conversions` and a cost cap on `traffic` were accepted (2026-12-29);
  `awareness` is untried. The chart sets it to `"false"`.
- `REDDIT_MANUAL_CPM_CPV_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to manual bids beyond traffic (#943): with
  `redditConfig.adGroupBudgets` (campaign budget optimization off), which every
  manual bid needs (#881), `bidding.strategy` `"manual"` also works on
  `awareness` (CPM, 3.50 to 100) and on `video_views` with `videoGoal` `VIDEO_VIEW_15S` (CPV15). Each ad
  group carries `MANUAL_BIDDING`, the bid type and `bid_value`. Only the exact
  value `true` enables it; off, such a bid keeps the CPC-only 400. Not
  role-gated. No live create has sent one yet. The chart sets it to `"false"`.
- `REDDIT_VIDEO_CPV15_ENABLED` (default unset, i.e. OFF) — makes a
  `video_views` create with `videoGoal` `VIDEO_VIEW_15S` send `bid_type`
  `CPV15` on the campaign and ad groups (#882), which Reddit's spec says that
  goal requires. Off, it keeps `CPM` as before. Only the exact value `true`
  enables it. The chart sets it to `"false"`.
- `REDDIT_LEAD_GENERATION_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `redditConfig.objective` `"lead_generation"` (#946):
  Reddit's `LEAD_GENERATION` objective as an offsite lead campaign, with
  `optimization_goal` `LEAD` on the account pixel and a CPM bid. No lead form
  (Reddit retired form create). Only the exact value `true` enables it; off,
  that objective is refused with a 400 before any job exists. Not
  role-gated. The chart sets it to `"false"`.
- `REDDIT_ATTRIBUTION_WINDOW_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `redditConfig.attributionWindow` (#854), sent as a
  conversions campaign's `view_through_conversion_type`: `SEVEN_DAY_CLICKS`
  or `SEVEN_DAY_CLICKS_ONE_DAY_VIEW` (the default when omitted). Only the
  exact value `true` enables it; anything else fails closed, and a create
  naming the field (either value) is refused with a 400 before any job
  exists. It is refused with any other objective too. Not role-gated. The
  chart sets it to `"false"`.
- `REDDIT_TRAFFIC_GOAL_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to `redditConfig.trafficGoal` (#942), sent as a traffic campaign's and
  its ad group's `optimization_goal`: `CLICKS`, the default when omitted.
  `LANDING_PAGE_VISIT` is refused with the flag on or off, because Reddit takes it
  on no traffic campaign (#1175). Only the exact value `true` enables the
  field; anything else fails closed, and a create naming it (any value) is
  refused with a 400 before any job exists. It is refused with any other objective too.
  Not role-gated. The chart sets it to `"false"`.
- `REDDIT_ADGROUP_BUDGETS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `redditConfig.adGroupBudgets` (#902): campaign budget
  optimization off, the campaign created with no budget and each ad group with
  its own `goal_type` and `goal_value` (`{"communities": n, "keywords": n}` for
  a create with subreddits and keywords, else `{"adGroup": n}`; `budgetUsd`
  must be their total). Refused with `attributionWindow`, `schedule` or a
  `targetCost`/`costCap` bidding. Only the exact value `true` enables it;
  anything else fails closed, and a create naming the field is refused with a
  400 before any job exists. Not role-gated. Every Reddit manual bid
  needs this flag too (#881). Reddit has not accepted a create with it yet
  (#1173). The chart sets it to `"false"`.
- `REDDIT_SPEND_CAP_ENABLED` (default unset, i.e. OFF) — opts a deployment IN
  to `redditConfig.spendCap` (#902), sent as the campaign's `spend_cap` in
  micro-units. Without `adGroupBudgets` it needs `budgetType` `"daily"`,
  as Reddit's v3 spec says (#1176). Keep it off until a
  paused live create confirms it. Only the exact value `true` enables it;
  anything else fails closed, and a create naming the field is refused with a
  400 before any job exists. Not role-gated. The chart sets it to `"false"`.
- `REDDIT_DISPLAY_URL_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to `redditConfig.displayUrl` (#856), sent as the `display_url` of the
  post the service authors for the ad (image, video, carousel or text), which
  Reddit shows in place of the destination URL. It must be on the
  destination's domain. Only the exact value `true` enables it; anything
  else fails closed, and a create naming the field is refused with a 400
  before any job exists. Not role-gated. The chart sets it to `"false"`.
- `REDDIT_DAILY_BUDGET_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to `redditConfig.budgetType` (#549 gap 9): `"daily"` creates the campaign
  with `goal_type` `DAILY_SPEND`, so `budgetUsd` is a per-day cap, and
  `"lifetime"` keeps `LIFETIME_SPEND`. Only the exact value `true` enables
  it; anything else fails closed, and a create that sets the field is
  refused with a 400 before any job exists. Not role-gated. No live create
  has sent `DAILY_SPEND` yet. The chart sets it to `"false"`.
- `REDDIT_GENDER_LANGUAGE_DAYPARTING_ENABLED` (default unset, i.e. OFF) —
  opts a deployment IN to `redditConfig.gender`, `languages` and `schedule`
  (#549 gap 13): the ad group's `targeting.gender` / `targeting.languages`
  and the campaign's weekly delivery `schedule`. Only the exact value `true`
  enables them; anything else fails closed, and a create naming any of them
  is refused with a 400 before any job exists. Not role-gated. No live
  create has sent any of them yet. The chart sets it to `"false"`.
- `REDDIT_PIXEL_LIST_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to the Reddit pixel picker read `GET /projects/{project_id}/reddit-ads/pixels`
  (#549 gap 10; Reddit `GET /ad_accounts/{id}/pixels`), gated at the gateway
  on `global_marketing_ops`. Only the exact value `true` enables it;
  anything else answers 400 "not supported" without contacting Reddit. Not
  yet exercised live. The chart sets it to `"false"`.
- `REDDIT_AUDIENCE_CREATE_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the Reddit retargeting audience create
  `POST /projects/{project_id}/reddit-ads/retargeting-audiences` (#947;
  Reddit `POST /ad_accounts/{id}/custom_audiences`): a website-visitor
  (`PIXEL_RETARGETING`, always the connection's `conversion_pixel_id`) or
  campaign-engager (`ENGAGEMENT_RETARGETING`) audience whose id then goes into
  `redditConfig.customAudienceIds`. Gated at the gateway on
  `global_marketing_ops` (the `marketing-ops-write-api` rule), because the
  audience is made on the ad account every foundation shares. Only the exact
  value `true` enables it; anything else answers 400 "not supported" without
  contacting Reddit. Not yet exercised live. The chart sets it to `"false"`.
- `REDDIT_TARGETING_LOOKUP_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the Reddit targeting search
  `GET /projects/{project_id}/reddit-ads/targeting-search` (#870; Reddit
  `GET /targeting/geolocations` and `GET /targeting/interests`), the
  campaign_manager picker read that finds Reddit locations and interests by
  name. Only the exact value `true` enables it; anything else answers 400 "not
  supported" without contacting Reddit. Not yet exercised live. The chart sets
  it to `"false"`.
- `REDDIT_AD_PER_VARIANT_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to one ad per variant (#549 gap 6): a Reddit create that
  authors its post (`imageUrl` or `imageAssetId`, no `postUrl`) and carries
  2-5 `variants` authors one post and one ad per variant, recording every ad
  id (`adIds`) on the campaign. A failed variant leaves the others in place
  and the campaign `created_degraded`. While on, more than 5 variants or a
  blank or over-long variant headline is a 400 before any job exists. Only
  the exact value `true` enables it. Not role-gated. No live create has put
  more than one ad in an ad group yet. The chart sets it to `"false"`.
- `TWITTER_CREATE_TARGETING_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `twitterConfig.geoTargets`, `languages`, `keywords`,
  `interestIds`, `conversationTopics`, `platforms`, `devices`, `ageBucket`
  and `gender` (#564), country, language, broad keyword, interest,
  conversation topic, device platform, device, age and gender targeting
  criteria added to the line item an X create makes. Only the
  exact value `true` enables them; anything else fails closed, and a create
  naming any of them is refused with a 400
  before any job exists. It names no account resource; it keeps a shape no
  live create has sent off the shared ad account. The chart sets it to
  `"false"` (`app.environment.TWITTER_CREATE_TARGETING_ENABLED.value`);
  enable it per-environment in the ArgoCD overlay once a live create
  confirms it.
- `TWITTER_AUDIENCE_EXPANSION_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `twitterConfig.audienceExpansion` (#564 gap 11): the line
  item an X create makes is sent with `audience_expansion` `BROAD`, `DEFINED`
  or `EXPANDED`. Only the exact value `true` enables it; anything else fails
  closed, and a create setting it is refused with a 400 before any job
  exists. It names no account resource; it keeps a line-item parameter no
  live create has sent off the shared ad account. The chart sets it to
  `"false"` (`app.environment.TWITTER_AUDIENCE_EXPANSION_ENABLED.value`).
- `TWITTER_WEBSITE_CONVERSIONS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `twitterConfig.goal` and `twitterConfig.primaryWebEventTag`
  (#564 gap 5): the line item an X create makes is sent with `goal`
  `WEBSITE_CONVERSIONS` and its `primary_web_event_tag`, so X optimizes toward
  the conversions that web event tag records. Only the exact value `true`
  enables it; anything else fails closed, and a create setting either field is
  refused with a 400 before any job exists. It keeps line-item parameters no
  live create has sent off the shared ad account. The chart sets it to
  `"false"` (`app.environment.TWITTER_WEBSITE_CONVERSIONS_ENABLED.value`).
- `TWITTER_FOLLOWER_LOOKALIKES_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `twitterConfig.followerLookalikeUserIds` (#564 gap 4c):
  each numeric X user id becomes a `SIMILAR_TO_FOLLOWERS_OF_USER` criterion on
  the line item an X create makes. Only the exact value `true` enables it;
  anything else fails closed, and a create setting it is refused with a 400
  before any job exists. X has no user lookup, so an id X refuses fails at its
  criterion POST and leaves a PAUSED partial for reconciliation (accepted
  risk). The chart sets it to `"false"`
  (`app.environment.TWITTER_FOLLOWER_LOOKALIKES_ENABLED.value`).
- `TWITTER_TWEET_VARIANTS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `twitterConfig.variants` (#564 gap 10): one authored,
  promoted tweet per variant (at most 5) on the line item an X create makes.
  Only the exact value `true` enables it; anything else fails closed, and a
  create setting it is refused with a 400 before any job exists. A variant
  that fails after another was published leaves the row `created_degraded`;
  nothing is rolled back. The chart sets it to `"false"`
  (`app.environment.TWITTER_TWEET_VARIANTS_ENABLED.value`).
- `TWITTER_WEBSITE_CARD_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to `twitterConfig.card` (#564 gap 6): a website card (the creative image,
  a headline, the UTM'd registration URL; `POST accounts/:id/cards`) attached
  by `card_uri` to the tweet(s) an X create authors. Only the exact value
  `true` enables it; anything else fails closed, and a create setting it is
  refused with a 400 before any job exists. The chart sets it to `"false"`
  (`app.environment.TWITTER_WEBSITE_CARD_ENABLED.value`).
- `TWITTER_VIDEO_ENABLED` (default unset, i.e. OFF) — opts a deployment IN to
  `twitterConfig.videoAssetId` (#564 gap 7): a stored MP4 uploaded as
  `amplify_video` (chunked initialize/append/finalize, then STATUS polled for at
  most 30 s) and attached to the tweet(s) an X create authors. Only the exact
  value `true` enables it; anything else fails closed, and a create setting it
  is refused with a 400 before any job exists. Before enabling, measure X's
  processing time for a 20-30 MiB MP4 against the 30 s bound. The chart sets it
  to `"false"` (`app.environment.TWITTER_VIDEO_ENABLED.value`).
- `TWITTER_KEYWORD_ADD_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the positive keyword add lever on an existing X campaign
  (#564 gap 12): `POST .../campaigns/{campaign_id}/keyword-targeting/additions`
  (`add-keyword-targeting`), one `BROAD_KEYWORD` targeting criterion
  (`operator_type` `EQ`) per keyword on the line item this service created.
  Only the exact value `true` enables it; anything else fails closed, and the
  endpoint answers 400 before X is contacted. It names no account resource
  (role gating is the removal's: `campaign_manager`); it keeps a write no live
  call has made off the shared ad account. The chart sets it to `"false"`
  (`app.environment.TWITTER_KEYWORD_ADD_ENABLED.value`).
- `REDDIT_KEYWORD_ADD_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to the positive keyword add on an existing Reddit campaign (#891):
  `POST .../campaigns/{campaign_id}/keyword-targeting/additions`
  (`add-keyword-targeting`) appends the keywords to the `keywords` of the
  campaign's keyword ad group, with the whole-targeting write
  `REDDIT_KEYWORD_TARGETING_WRITES_ENABLED` gates, which must be `true` as
  well. Only the exact value `true` enables it; otherwise the endpoint answers
  400 before Reddit is contacted. A campaign with no keyword ad group
  (subreddits only) is refused with a 409; none is created. The chart sets it
  to `"false"` (`app.environment.REDDIT_KEYWORD_ADD_ENABLED.value`).
- `GOOGLE_ADS_KEYWORD_ADD_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the positive keyword add on a live Google Ads Search
  campaign (G28, #926): `POST .../campaigns/{campaign_id}/keyword-targeting/additions`
  (`add-keyword-targeting`) with `keyword_entries` (text, match type, optional
  Manual CPC bid) and an optional `ad_group_id` creates keyword criteria in an
  ad group this service created for the campaign, one `adGroupCriteria:mutate`
  per keyword, each with its own outcome. Only the exact value `true` enables
  it; otherwise the endpoint answers 400 before Google is contacted. With it on,
  activating a Search campaign whose row records no keyword also reads its ad
  groups' live keywords and allows the activation if one is ENABLED (#930); a
  failed read refuses it. The chart
  sets it to `"false"` (`app.environment.GOOGLE_ADS_KEYWORD_ADD_ENABLED.value`).
- `GOOGLE_ADS_NEGATIVE_KEYWORD_REMOVE_ENABLED` (default unset, i.e. OFF) — opts
  a deployment IN to the negative keyword edits on a live Google Ads campaign
  this service created (G29, #955): `POST .../negative-keywords/removals`
  (`remove-google-negative-keywords`) removes negative keyword criteria the
  campaign holds, and `POST .../shared-negative-lists`
  (`change-google-shared-negative-lists`, global_marketing_ops only) attaches
  or detaches shared negative keyword lists. Only the exact value `true`
  enables them; otherwise both answer 400 before Google is contacted. The read
  (`GET .../google-negatives`) is not gated. The chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_NEGATIVE_KEYWORD_REMOVE_ENABLED.value`).
- `REDDIT_TARGETING_UPDATE_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the Reddit arm of `update-campaign-targeting` (#903):
  `PATCH /projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/targeting`
  with `reddit_targeting` replaces the `communities` and `interests` of the
  subreddit ad group (or the single ad group) and the `geolocations` and
  `excluded_geolocations` of every ad group the create recorded, each ad group
  by one whole-targeting PATCH that sends every other member back as read.
  Only the exact value `true` enables it; otherwise the endpoint answers 400
  for Reddit campaigns before Reddit is contacted. Sub-country locations and
  exclusions still need the create flags that gate them. It also gates the
  Reddit arm of `get-campaign-targeting` (#912), the read the editor opens on
  (400 while off). The chart sets it to
  `"false"` (`app.environment.REDDIT_TARGETING_UPDATE_ENABLED.value`); enable
  it per-environment in the ArgoCD overlay once a paused probe campaign passes.

- `REDDIT_ENTITY_STATUS_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to pausing or resuming ONE ad group or ONE ad of a Reddit campaign
  (cs#900): `POST .../campaigns/{campaign_id}/reddit-ad-groups/{ad_group_id}/status`
  (`toggle-reddit-ad-group-status`) and
  `POST .../campaigns/{campaign_id}/reddit-ads/{ad_id}/status`
  (`toggle-reddit-ad-status`), only on the ad groups and ads the create
  recorded, and their read-only list
  `GET .../campaigns/{campaign_id}/reddit-entities`
  (`list-reddit-campaign-entities`, cs#911). A deliberate pause is recorded on
  the campaign row, and a campaign resume leaves it PAUSED, as on Meta. Only the
  exact value `true` enables them; otherwise all three answer 400 before Reddit
  is contacted. A campaign
  resume honours an existing record whatever the flag says. The chart sets it
  to `"false"` (`app.environment.REDDIT_ENTITY_STATUS_ENABLED.value`).
- `REDDIT_AD_CREATIVE_UPDATE_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to changing the creative of ONE ad of a Reddit campaign
  (cs#945): `POST .../campaigns/{campaign_id}/reddit-ads/{ad_id}/creative`
  (`change-reddit-ad-creative`) authors a new promoted post (headline, call to
  action and an image from a stored asset of the brief or an image URL; always
  an image post, with comments off and no display URL, whatever the original
  create set) and points the ad at it with
  `PATCH /ads/{id} {post_id[, click_url]}`, only on an ad the create recorded.
  Every input is validated before any request. The old post is not deleted, and
  other ads of a split create may still use it. Only
  the exact value `true` enables it; otherwise it answers 400 before Reddit is
  contacted. Unverified live: turn it on only after a probe on a paused test
  campaign, including a video- or carousel-post ad. The chart sets it to `"false"`
  (`app.environment.REDDIT_AD_CREATIVE_UPDATE_ENABLED.value`).
- `REDDIT_CONVERSIONS_METRICS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to conversions in the Reddit metrics read (#857): for a
  campaign this service created with the conversions objective, the report
  also requests `CONVERSION_<EVENT>_CLICKS` for the conversion event the create
  recorded on the campaign's result (never the editable config)
  (`PURCHASE`, the objective's default goal, when none was recorded) and
  reports the sum over the rows as `conversions` (#175 statuses: a row
  without the value, or with `null`, leaves conversions `unavailable`; an
  empty report is a measured zero, `no_conversions` when there were no clicks
  either). Only the exact value `true` enables it;
  anything else keeps the read as before (conversions `unavailable`). It
  needs `REDDIT_METRICS_ENABLED` as well. Read-only, but the field has not
  been read against a live account and a wrong one would publish a false
  zero. The chart sets it to `"false"`.
- `REDDIT_EXTENDED_METRICS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the extended Reddit metrics read (#868): the report also
  requests `REACH`, `FREQUENCY`, `ENGAGED_CLICK`, `VIDEO_STARTED`,
  `VIDEO_WATCHED_3_SECONDS` and `VIDEO_WATCHED_25/50/75/100_PERCENT`, and the
  metrics response carries `reach`, `frequency`, `engaged_clicks` and the
  `video_*` counters. The counters are summed over the report rows and are
  absent when any row lacks the value or sends `null`; reach and frequency do
  not add up, so they are reported only when the report is a single row for
  the campaign over the window. Only the exact value `true` enables it;
  anything else keeps the request and response as before. It needs
  `REDDIT_METRICS_ENABLED` as well. Read-only, but the fields have not been
  read against a live account. The chart sets it to `"false"`.
- `META_EXTENDED_METRICS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the extended Meta metrics read (#987): the Insights request
  also asks for `reach`, `frequency`, `actions`,
  `video_thruplay_watched_actions` (#1201), `results` and `cost_per_result`
  (#1204), and the metrics response carries `reach`, `frequency`,
  `landing_page_views`, `thruplays`, `results`, `result_indicator`,
  `cost_per_result_micros` and, for a campaign
  created with an instant form, `leads` (on-Facebook leads). A value that
  cannot be read is left out. Only the exact value `true` enables it; anything
  else keeps the request and response as before. Read-only, but the action
  types have not been read against a live account. The chart sets it to
  `"false"`.
- `META_CONVERSIONS_METRICS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to conversions in the Meta metrics read (#550) and the daily
  performance read (#1009): for a
  campaign this service created with the conversions objective or as a
  website leads campaign (#1134), the Insights
  read also requests `actions` and reports the action type of the recorded
  conversion event, or of the recorded custom conversion (#1139), as
  `conversions` (#175 statuses). Only the exact value `true`
  enables it; anything else keeps the read as before (conversions
  `unavailable`, no `actions` requested). Read-only, but the event-to-action
  mapping is unverified live and a wrong one would count another action, or
  leave conversions `unavailable` and hide real ones. The chart sets it to
  `"false"`.
- `TWITTER_CUSTOM_AUDIENCES_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to X custom audiences (#564): the create inputs
  `twitterConfig.customAudienceIds` / `excludedCustomAudienceIds`
  (`CUSTOM_AUDIENCE` targeting criteria, `EQ` and `NE`, on the new line item)
  and the picker read `GET /projects/{project_id}/twitter-ads/custom-audiences`.
  Only the exact value `true` enables them; anything else fails closed: a
  create setting either list is refused with 400 before any job exists, and
  the read answers 400. Off by default because both shapes come from X's
  published v12 reference and have not been exercised against a live ad
  account. The audiences live on the ad account every foundation shares, so
  the create inputs also need `global_marketing_ops` on the project (403
  otherwise) and the read is gated on it at the gateway. The chart sets it to
  `"false"`.
- `MICROSOFT_AD_EXTENSIONS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `microsoftConfig.sitelinks` and `microsoftConfig.callouts`
  (#563), created at create time as `SitelinkAdExtension` and
  `CalloutAdExtension` entries associated with the new Search campaign. Only
  the exact value `true` enables them; anything else fails closed, and a
  create naming either is refused with a 400 before any job exists. It names
  no account resource; it keeps a shape no live create has sent off the
  shared ad account. The chart sets it to `"false"`
  (`app.environment.MICROSOFT_AD_EXTENSIONS_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once a live create confirms it.
- `MICROSOFT_AUDIENCES_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `microsoftConfig.audienceIds`, `excludedAudienceIds` and
  `audienceBidAdjustment` (#563): remarketing lists checked with
  `GetAudiencesByIds` before anything is created, then attached to the new ad
  group as observed (bid-only) and excluded audience criteria. Only the exact
  value `true` enables them; anything else fails closed, and a create naming
  any of the three is refused with a 400 before any job exists. The lists live
  on the account every foundation shares, so they also need
  `global_marketing_ops` on the project (403 otherwise). The chart sets it to
  `"false"` (`app.environment.MICROSOFT_AUDIENCES_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once a live create confirms it.
- `MICROSOFT_CREATE_TARGETING_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `microsoftConfig.excludedGeoTargets`, `proximityTargets`
  and `languages` (#563): excluded countries (negative location criteria) and
  radius targets attached to the new campaign before its ad group, and the
  campaign's ad languages. Only the exact value `true` enables them; anything
  else fails closed, and a create naming any of the three is refused with a
  400 before any job exists. They name no account resource; the flag keeps a
  shape no live create has sent off the shared account. The chart sets it to
  `"false"` (`app.environment.MICROSOFT_CREATE_TARGETING_ENABLED.value`).
- `MICROSOFT_SEARCH_NETWORK_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `microsoftConfig.searchPartners` (#563): the new ad group's
  search network (`AdGroup.Network`), with or without Microsoft's syndicated
  search partners. Only the exact value `true` enables it; anything else fails
  closed, and a create naming it is refused with a 400 before any job exists.
  It names no account resource; the flag keeps a shape no live create has sent
  off the shared account. The chart sets it to `"false"`
  (`app.environment.MICROSOFT_SEARCH_NETWORK_ENABLED.value`).
- `MICROSOFT_AD_SCHEDULE_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `microsoftConfig.adSchedules` (#563): day-time windows
  (dayparting, with an optional bid adjustment each) attached to the new
  campaign before its ad group. Only the exact value `true` enables it;
  anything else fails closed, and a create naming it is refused with a 400
  before any job exists. It names no account resource; the flag keeps a shape
  no live create has sent off the shared account. The chart sets it to
  `"false"` (`app.environment.MICROSOFT_AD_SCHEDULE_ENABLED.value`).
- `MICROSOFT_BID_ADJUSTMENTS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `microsoftConfig.deviceBidAdjustments`, `ageBidAdjustments`
  and `genderBidAdjustments` (#563): device, age and gender bid adjustments on
  the new campaign, attached before its ad group. Only the exact value `true`
  enables them; anything else fails closed, and a create naming any of them is
  refused with a 400 before any job exists. They name no account resource; the
  flag keeps shapes no live create has sent off the shared account. The chart
  sets it to `"false"`
  (`app.environment.MICROSOFT_BID_ADJUSTMENTS_ENABLED.value`).
- `MICROSOFT_SHARED_NEGATIVE_LISTS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `microsoftConfig.sharedNegativeKeywordListIds` (#563):
  existing account-level negative keyword lists, verified by a
  `GetSharedEntities` read before anything is created and associated with the
  confirmed campaign. Only the exact value `true` enables it; anything else
  fails closed, and a create naming it is refused with a 400 before any job
  exists. The lists belong to the shared account, so the field also needs
  `global_marketing_ops`. The chart sets it to `"false"`
  (`app.environment.MICROSOFT_SHARED_NEGATIVE_LISTS_ENABLED.value`).
- `MICROSOFT_AD_GROUPS_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to `microsoftConfig.adGroups` (#563 gap 12): up to five ad groups under
  one Microsoft campaign, each with its own name suffix, keywords, negative
  keywords, remarketing lists and ad copy. Each per-group field also stays
  behind its single-group flag, and a group's remarketing lists need
  `global_marketing_ops`. Only the exact value `true` enables it; anything else
  fails closed, and a create naming it is refused with a 400 before any job
  exists. The chart sets it to `"false"`
  (`app.environment.MICROSOFT_AD_GROUPS_ENABLED.value`).
- `MICROSOFT_STRUCTURED_SNIPPETS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `microsoftConfig.structuredSnippets` (#563): structured
  snippet extensions (a predefined header and 3-10 values) created at create
  time and associated with the confirmed campaign. Only the exact value `true`
  enables it; anything else fails closed, and a create naming it is refused
  with a 400 before any job exists. It names no account resource; the flag
  keeps a shape no live create has sent off the shared account. The chart sets
  it to `"false"`
  (`app.environment.MICROSOFT_STRUCTURED_SNIPPETS_ENABLED.value`).
- `MICROSOFT_LOGO_EXTENSION_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `microsoftConfig.logoAssetId` and `logoBusinessName` (#563):
  a stored square PNG/JPEG creative asset uploaded as an `Image1x1` media and
  attached to the confirmed campaign as a `LogoAdExtension`. Only the exact
  value `true` enables it; anything else fails closed, and a create naming
  either field is refused with a 400 before any job exists. A newly uploaded
  image names no account resource; the flag keeps a shape no live create has
  sent off the shared account. The chart sets it to `"false"`
  (`app.environment.MICROSOFT_LOGO_EXTENSION_ENABLED.value`).
- `MICROSOFT_REMARKETING_LISTS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the remarketing-list picker read (#563,
  `GET /projects/{project_id}/microsoft-ads/remarketing-lists`): every
  remarketing list on the account a Microsoft create uses, for picking
  `microsoftConfig.audienceIds` / `excludedAudienceIds`. Only the exact value
  `true` enables it; anything else answers the read 400 "not supported" before
  Microsoft is contacted. It lists every foundation's lists on the shared
  account, so the gateway admits only `global_marketing_ops` to the route. The
  chart sets it to `"false"`
  (`app.environment.MICROSOFT_REMARKETING_LISTS_ENABLED.value`).
- `MICROSOFT_CONVERSION_GOALS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `microsoftConfig.conversionGoalIds` and the conversion
  bidding strategies `bidding.strategy` `"maxConversions"` and `"targetCpa"`
  (#563 gap 7), plus the conversion-goal picker read
  (`GET /projects/{project_id}/microsoft-ads/conversion-goals`). The goals must
  already exist on the shared account (marketing ops owns the UET tag and the
  goals); one `GetConversionGoalsByIds` read verifies them before anything is
  created, and they are set as the new campaign's `GoalIds`. Only the exact
  value `true` enables it; anything else fails closed, a create naming any of
  it is refused with a 400 before any job exists, and the picker answers 400.
  The goals belong to the shared account, so `conversionGoalIds` also needs
  `global_marketing_ops`. The chart sets it to `"false"`
  (`app.environment.MICROSOFT_CONVERSION_GOALS_ENABLED.value`).
- `GOOGLE_ADS_DEMAND_GEN_AUDIENCE_ENABLED` (default unset, i.e. OFF) —
  opts a deployment IN to `googleAdsConfig.demandGenAudience`, one
  existing Google Ads Audience on a Demand Gen ad group (#459). Only the
  exact value `true` enables it; anything else fails closed, and a create
  naming one is refused before the budget. It is a per-deployment opt-in:
  the Audience is checked against the connected Google Ads account (same
  customer id). That account is shared by every foundation, and
  `campaign_manager` includes foundation executive directors, so
  create-campaigns also requires `global_marketing_ops` on the project for
  any Demand Gen audience: 403 without it, 503 when the check cannot be made
  (it asks project-service and fga-sync over NATS). The same flag gates each
  `demandGenAdGroups[].audience` (#460), the same input on a named ad
  group, `demandGenDemographics.audienceSegments` (#498) and
  `demandGenDemographics.customAudiences` (#516), existing user lists and
  custom audiences put in the demographic Audience, and the same two lists
  in any `demandGenAdGroups[].demographics` (#518): off, a create naming any
  is refused before the budget, and each needs `global_marketing_ops` like
  the audiences above. The rest of Demand Gen, including ad groups without
  an audience, is not gated. The chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_DEMAND_GEN_AUDIENCE_ENABLED.value`); enable
  both per-environment by setting it to `"true"` in the ArgoCD overlay.
- `GOOGLE_ADS_DISPLAY_AUDIENCES_ENABLED` (default unset, i.e. OFF) —
  opts a deployment IN to the Display audience lists that name an
  account-owned segment (#462): `googleAdsConfig.audienceSegments` on the
  `display` channel, `customAudiences` and `customAffinities`, and since
  #475 the user-list exclusions `excludedAudienceSegments` on `display`
  (a Search campaign's, #762, are not behind it) and, on each
  `displayAdGroups` entry, its `audienceSegments`, `customAudiences`,
  `customAffinities` and `excludedAudienceSegments`. Only the exact value
  `true` enables them; anything else fails closed, and a create naming
  one is refused before the budget, naming the fields to omit. Like
  `GOOGLE_ADS_DEMAND_GEN_AUDIENCE_ENABLED`, it is a per-deployment opt-in,
  each segment is checked against the connected Google Ads account, and
  create-campaigns requires `global_marketing_ops` on the project for any
  of these fields (403 without it, 503 when the check cannot be made).
  `userInterests` (Google's own categories, at either level),
  `excludedPlacements` (public domains), Search's observation-only
  `audienceSegments` and `displayAdGroups` entries without those lists
  are not behind the flag. Search's `audienceSegments` (campaign level
  and each `adGroups` entry) still name the shared account's user lists,
  so they too require `global_marketing_ops`. The chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_DISPLAY_AUDIENCES_ENABLED.value`); enable
  it per-environment by setting it to `"true"` in the ArgoCD overlay.
- `GOOGLE_ADS_CLEAN_CAMPAIGN_NAMES_ENABLED` (default unset, i.e. OFF) —
  opts a deployment IN to clean Google campaign names (#786). A create with
  `googleAdsConfig.campaignName` names the campaign exactly that (8 segments,
  no brief-id suffix; utm_term follows), and its identity becomes a Google
  Ads campaign label `lfx:<brief-id>:<channel>:<slot>`, attached right after
  the campaign is created. A name held by a campaign without this slot's
  label is refused before any write. Budget and ad group names keep the
  suffix. Off until the label calls (`labels:mutate`,
  `campaignLabels:mutate`, GAQL `FROM label` / `campaign_label`) are probed
  live; while off, every name keeps the `<campaignName> | <suffix>` tail and
  no label is written, as before #786, except that a create (or
  `adoptExisting`) whose bare `campaignName` is already held by a live
  campaign, perhaps one made while the flag was on, is refused before any
  write and with no label call, so turning the flag off never runs a second
  campaign beside it. Only the exact value `true`
  enables it. The chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_CLEAN_CAMPAIGN_NAMES_ENABLED.value`); enable
  it per-environment in the ArgoCD overlay.
- `GOOGLE_ADS_DISPLAY_RESUME_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to finishing a stuck Display create (#839). When a Display
  create meets this brief's own campaign (by name, and with clean names its
  identity label), and read-only GAQL shows it is PAUSED and DISPLAY, its live
  ad groups are exactly the ones the brief names, its budget amount and its
  campaign and ad-group criteria are all enabled and match the brief by value,
  its geo targeting type, optimized targeting and audience setting match, any
  ad already in place has the brief's landing page and text, the budget is
  non-shared DAILY and the flight dates are the brief's (bidding is not
  compared, and a warning says so), and at least one ad group
  with a creative has no ad, the create fetches the images again, creates the
  assets and adds the responsive display ad to each EXISTING ad group missing
  one, and records the ad ids on the campaign row (and a warning naming them on
  the job). Anything else keeps the `campaign_name_taken` refusal, with a step
  saying why. A plain retry reaches it (#898): once the failed create's job
  has finished, the retry takes over its pending row at the same slot version,
  and the campaign id is reserved on that claim before any write, so a
  campaign another brief has adopted is refused with nothing sent. With the
  flag off a retry still answers "reconciliation required". Keep it off until
  the reads are probed live.
  Only the exact value `true` enables it. The chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_DISPLAY_RESUME_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay.
- `GOOGLE_ADS_DEMAND_GEN_CHANNELS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `googleAdsConfig.demandGenChannels` (G14, #965): the
  channels a Demand Gen campaign's ad groups serve on (`YOUTUBE_IN_STREAM`,
  `YOUTUBE_IN_FEED`, `YOUTUBE_SHORTS`, `DISCOVER`, `GMAIL`, `DISPLAY`), sent
  on every ad group as `demandGenAdGroupSettings.channelControls.selectedChannels`.
  Omitted means all channels, as before. Demand Gen only. While off, a create
  carrying the field is refused before anything is sent. Only the exact value
  `true` enables it. The chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_DEMAND_GEN_CHANNELS_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay.
- `GOOGLE_ADS_FREQUENCY_CAP_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `googleAdsConfig.frequencyCap` (G13, #918): at most
  `impressions` (1–1000) impressions per user per `timeUnit` (`day`, `week`
  or `month`), sent as the Display campaign's `frequencyCaps` (one
  `CAMPAIGN`-level `IMPRESSION` entry). Display, and Demand Gen while
  `GOOGLE_ADS_DEMAND_GEN_FREQUENCY_CAP_ENABLED` is also on; refused on every
  other channel. While off, a create carrying the field is refused before anything
  is sent. Only the exact value `true` enables it. The chart sets it to
  `"false"` (`app.environment.GOOGLE_ADS_FREQUENCY_CAP_ENABLED.value`); enable
  it per-environment in the ArgoCD overlay.
- `GOOGLE_ADS_DEMAND_GEN_FREQUENCY_CAP_ENABLED` (default unset, i.e. OFF) —
  opts a deployment IN to `frequencyCap` on a Demand Gen create too (C16,
  #1106), sent as that campaign's `frequencyCaps` exactly as on Display. It
  stacks on `GOOGLE_ADS_FREQUENCY_CAP_ENABLED`: both must be exactly `true`.
  While off, a Demand Gen create with a cap is refused before anything is
  sent. The chart sets it to `"false"`; enable it in the ArgoCD overlay once
  the validateOnly probe on #1106 passes.
- `GOOGLE_ADS_COMBINED_AUDIENCES_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `googleAdsConfig.combinedAudiences` and each
  `displayAdGroups` entry's `combinedAudiences` (#972): existing Google
  combined audiences (`customers/{id}/combinedAudiences/{id}` on the
  campaign's own account) sent as `combinedAudience` ad group criteria.
  Display only; refused on every other channel. While off, a create carrying
  a non-empty list is refused before anything is sent. Only the exact value
  `true` enables it. The chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_COMBINED_AUDIENCES_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay.
- `GOOGLE_ADS_IP_EXCLUSIONS_ENABLED` and
  `GOOGLE_ADS_APP_CATEGORY_EXCLUSIONS_ENABLED` (default unset, i.e. OFF) — opt
  a deployment IN to `googleAdsConfig.excludedIpAddresses` (Search, Display,
  Performance Max) and `googleAdsConfig.excludedMobileAppCategories` (Display)
  respectively (C14, #1100), sent as negative campaign criteria. Only the
  exact value `true` enables each; anything else refuses its field before the
  budget. The chart sets both to `"false"`; enable each per-environment in the
  ArgoCD overlay once its probe on #1100 passes.
- `GOOGLE_ADS_CONTENT_SUITABILITY_ENABLED` (default unset, i.e. OFF) — opts
  a deployment IN to `googleAdsConfig.excludedContentLabels` (G15, #966):
  Google content labels (`SEXUALLY_SUGGESTIVE`, `TRAGEDY`, `SOCIAL_ISSUES`,
  `PROFANITY`, `VIDEO_RATING_DV_MA`, `LIVE_STREAMING_VIDEO`, …) sent as
  negative `CONTENT_LABEL` campaign criteria. Display and Demand Gen only;
  refused on every other channel, Performance Max included. While off, a
  create carrying a non-empty list is refused before anything is sent. Only
  the exact value `true` enables it. The chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_CONTENT_SUITABILITY_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay.
- `GOOGLE_ADS_TOTAL_BUDGET_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `googleAdsConfig.lifetimeBudget` (G16, #956): `budget` is a
  campaign total budget for the whole flight (`period: CUSTOM_PERIOD`,
  `totalAmountMicros`) instead of an average daily one. Search, Performance Max
  and Demand Gen only; it needs `startDate` and `endDate`, a flight of 3 to 90
  days (Demand Gen: up to 365). A total-budget create never reuses a left-over
  budget of the same name; remove it in Google Ads before a retry. While off, a
  create asking for it is refused before anything is sent. Only the exact value `true` enables it. The chart
  sets it to `"false"` (`app.environment.GOOGLE_ADS_TOTAL_BUDGET_ENABLED.value`);
  enable it per-environment in the ArgoCD overlay.
- `GOOGLE_ADS_TRACKING_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to `googleAdsConfig.trackingUrlTemplate`, `finalUrlSuffix` and
  `urlCustomParameters` (G34, #953): the campaign's tracking template, final
  URL suffix and custom parameters, set at create on every channel. The
  automatic UTMs on every final URL are unchanged; a template or suffix that
  sets `utm_source`, `utm_medium`, `utm_campaign`, `utm_term` or `utm_content`
  is refused. While off, a create carrying any of them is refused before
  anything is sent. Only the exact value `true` enables it. The chart sets it
  to `"false"` (`app.environment.GOOGLE_ADS_TRACKING_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay.
- `META_CALL_TO_ACTION_ENABLED` and `META_CONVERSION_EVENT_ENABLED` (default
  unset, i.e. OFF) — opt a deployment IN to `metaConfig.callToAction` (the
  button on every Meta ad: `SIGN_UP`, `BUY_TICKETS`, … instead of
  `LEARN_MORE`) and `metaConfig.conversionEvent` (the conversions objective's
  `custom_event_type`: `COMPLETE_REGISTRATION`, `LEAD`, … instead of
  `PURCHASE`), #550. Only the exact value `true` enables each; anything else
  fails closed, and a create carrying the field is refused with a 400 before
  any job exists. The chart sets both to `"false"`; enable them
  per-environment in the ArgoCD overlay.
- `META_WEBSITE_LEADS_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to `metaConfig.conversionEvent` on the `leads` objective (#1134): with a
  `pixelId` it makes an `OUTCOME_LEADS` campaign that optimizes for the event
  on the website, instead of website traffic. It is the only flag for the
  event on `leads`; `META_CONVERSION_EVENT_ENABLED` covers only the
  conversions objective. Only the exact value `true` enables it; anything
  else fails closed, and a create carrying the event on `leads` is refused
  with a 400 before any job exists. The `pixelId` of such a create needs
  `global_marketing_ops`. The chart sets it to `"false"`; enable it
  per-environment in the ArgoCD overlay.
- `META_CONVERSIONS_PIXEL_ROLE_ENABLED` (default unset, i.e. OFF) — makes
  `metaConfig.pixelId` on the `conversions` objective need
  `global_marketing_ops` (#1171), as it does on a website leads campaign: 403
  without the role, 503 when it cannot be checked, on the create and the
  audience estimate. Unlike the flags around it, it restricts: `conversions`
  needs a pixel or a custom conversion, which needs the role already, so
  callers without the role can no longer create conversions campaigns. Only the
  exact value `true` enables it; anything else leaves the pixel open. The chart
  sets it to `"false"`; enable it per-environment in the ArgoCD overlay once
  self-serve tells those callers.
- `META_CUSTOM_CONVERSION_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `metaConfig.customConversionId` on the `conversions` and
  `leads` objectives (#1139): the ad set optimizes for that custom conversion
  instead of a pixel's event. It is the only flag the field needs. Only the
  exact value `true` enables it; anything else fails closed, and a create
  carrying the field is refused with a 400 before any job exists. The field
  needs `global_marketing_ops`. The payload is not confirmed by Meta's docs or
  verified live. The chart sets it to `"false"`; enable it per-environment in
  the ArgoCD overlay.
- `META_OPTIMIZATION_GOAL_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `metaConfig.optimizationGoal` (#550):
  `LANDING_PAGE_VIEWS` instead of `LINK_CLICKS` as the traffic objective's
  ad set optimization goal. Only the exact value `true` enables it;
  anything else fails closed, and a create carrying the field is refused
  with a 400 before any job exists. The chart sets it to `"false"`; enable
  it per-environment in the ArgoCD overlay.
- `META_MORE_OPTIMIZATION_GOALS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the further `metaConfig.optimizationGoal` values (#1159):
  `REACH` and `IMPRESSIONS` on traffic; `REACH`, `IMPRESSIONS`,
  `AD_RECALL_LIFT` and `THRUPLAY` on awareness; `LEAD_GENERATION` and
  `QUALITY_LEAD` on leads with an Instant Form; `OFFSITE_CONVERSIONS` on
  conversions. It is the only goal flag those
  values need. Only the exact value `true` enables it; anything else fails
  closed, and a create carrying one of them is refused with a 400 before any
  job exists. The chart sets it to `"false"`; enable it per-environment in the
  ArgoCD overlay.
- `META_AD_SETS_ENABLED` (default unset, i.e. OFF) — opts a deployment IN to
  `metaConfig.adSets` (#1161): 2 to 5 ad sets in one campaign, each with its own
  name, budget and audience, all running the same ads. Only the exact value
  `true` enables it; anything else fails closed, and a create carrying the field
  is refused with a 400 before any job exists. An entry's targeting also needs
  the flags of the fields it uses. The chart sets it to `"false"`; enable it
  per-environment in the ArgoCD overlay.
- `META_CAMPAIGN_BUDGET_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to `metaConfig.campaignBudget` (#1205): the campaign holds the budget and
  bid strategy, and Meta shares the budget out across its ad sets. Only the
  exact value `true` enables it; anything else fails closed, and a create with
  `campaignBudget: true` is refused with a 400 before any job exists. It gates
  create only. The chart sets it to `"false"`; enable it per-environment in
  the ArgoCD overlay.
- `META_ADVANTAGE_PLUS_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to `metaConfig.advantagePlus` (#1233): an Advantage+ sales or leads
  campaign, refused unless its settings are the ones Meta counts as one, and
  read back after the create. Only the exact value `true` enables it; anything
  else fails closed, and a create with `advantagePlus: true` is refused with a
  400 before any job exists. It also needs `META_CAMPAIGN_BUDGET_ENABLED`,
  `META_ADVANTAGE_PLACEMENTS_ENABLED` and `META_AUDIENCE_TARGETING_ENABLED`.
  The chart sets it to `"false"`; enable it per-environment in the ArgoCD
  overlay.
- `META_FREQUENCY_CAP_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to `metaConfig.frequencyCap` (#550): `maxImpressions` per person every
  `intervalDays` (1–90 each) on the awareness objective's ad set, sent as
  `frequency_control_specs`. Only the exact value `true` enables it;
  anything else fails closed, and a create carrying the field is refused
  with a 400 before any job exists. The chart sets it to `"false"`; enable
  it per-environment in the ArgoCD overlay.
- `META_ATTRIBUTION_SETTING_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `metaConfig.attributionSetting` (#964): the conversions
  objective's ad set attribution window, sent as `attribution_spec`
  (click-through 1 or 7 days, view-through none or 1 day, engaged-view none
  or 1 day and only with view-through). Only the exact value `true` enables
  it; anything else fails closed, and a create carrying the field is refused
  with a 400 before any job exists. The chart sets it to `"false"`; enable
  it per-environment in the ArgoCD overlay.
- `META_SPEND_CAP_ENABLED` (default unset, i.e. OFF) — opts a deployment IN
  to `metaConfig.spendCap` (#835): the campaign's cap, in whole units of
  the ad account's currency like `budget` (the service converts it to
  Meta's `spend_cap` in minor units). Only the exact value `true` enables it;
  anything else fails closed, and a create carrying the field is refused
  with a 400 before any job exists. The chart sets it to `"false"`; enable
  it per-environment in the ArgoCD overlay.
- `META_SPECIAL_AD_CATEGORIES_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `metaConfig.specialAdCategories` and
  `metaConfig.specialAdCategoryCountries` (#1029): the campaign's
  `special_ad_categories` (`HOUSING`, `EMPLOYMENT`,
  `FINANCIAL_PRODUCTS_SERVICES`) and `special_ad_category_country`. Only the
  exact value `true` enables it; anything else fails closed, and a create
  carrying either field is refused with a 400 before any job exists. The
  chart sets it to `"false"`; enable it per-environment in the ArgoCD
  overlay.
- `META_COST_CAP_ENABLED` (default unset, i.e. OFF) — opts a deployment IN
  to `metaConfig.costCap` (#1038): the average cost per result to aim for,
  in whole units of the ad account's currency, sent as the ad set's
  `bid_strategy: COST_CAP` and `bid_amount`. Only the exact value `true`
  enables it; anything else fails closed, and a create carrying the field is
  refused with a 400 before any job exists. The chart sets it to `"false"`;
  enable it per-environment in the ArgoCD overlay.
- `META_VALUE_BIDDING_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to `metaConfig.optimizationGoal` `VALUE` and `metaConfig.minRoas`
  (#1187): a conversions ad set that aims for the highest total purchase
  value, with an optional floor on the return on ad spend
  (`bid_strategy: LOWEST_COST_WITH_MIN_ROAS`). Only the exact value `true`
  enables it; anything else fails closed, and a create carrying either is
  refused with a 400 before any job exists. The chart sets it to `"false"`;
  enable it per-environment in the ArgoCD overlay.
- `META_BRAND_SAFETY_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to `metaConfig.brandSafety` (#835): the ad set's
  `brand_safety_content_filter_levels` and `excluded_publisher_list_ids`,
  and the `GET /projects/{p}/meta-ads/publisher-block-lists` picker (400
  while off). Only the exact value `true` enables it; anything else fails
  closed, and a create carrying the field is refused with a 400 before any
  job exists. A non-empty `excludedPublisherListIds` needs
  `global_marketing_ops` (403), and each id must be a block list of the ad
  account, read before anything is created. The chart sets it to
  `"false"`; enable it per-environment in the ArgoCD overlay.
- `META_AD_PAUSE_ENABLED` (default unset, i.e. OFF) — opts a deployment IN
  to `toggle-meta-ad-status` (#550), the per-ad pause/resume lever
  (`POST .../meta-ad-sets/{ad_set_id}/ads/{ad_id}/status`). Off, the
  endpoint answers 400. A campaign resume honours a per-ad deliberate-pause
  record whatever this says. The chart sets it to `"false"`; enable it
  per-environment in the ArgoCD overlay.
- `META_AD_ADD_ENABLED` (default unset, i.e. OFF) — opts a deployment IN to
  `add-meta-ad` (#1105, `POST .../campaigns/{id}/meta-ads`): one new ad,
  created PAUSED, in the ad set this service created for a Meta campaign,
  optionally activated. Replacing (pausing) another ad also needs
  `META_AD_PAUSE_ENABLED`. Only the exact value `true` enables it; off, the
  endpoint answers 400. It has not run against a live ad account. The chart
  sets it to `"false"`; enable it per-environment in the ArgoCD overlay.
- `META_AD_RULES_ENABLED` (default unset, i.e. OFF) — opts a deployment IN to
  `create-meta-rule`, `set-meta-rule-status` and `delete-meta-rule` (#1209,
  `.../campaigns/{id}/meta-rules`): Meta's automated rules, which can only pause
  that one campaign, its ad sets or its ads. Only the exact value `true` enables
  them; off, they answer 400. `list-meta-rules` is not gated. No rule has been
  written against a live ad account. The chart sets it to `"false"`; enable it
  per-environment in the ArgoCD overlay.
- `META_LEADS_ENABLED` (default unset, i.e. OFF) — opts a deployment IN to
  `list-meta-leads` (#1210, `.../campaigns/{id}/meta-leads`): the leads people sent
  through the Instant Forms of one Meta campaign's ads. They are personal data, so
  the service requires `global_marketing_ops`, stores no lead, logs only a count,
  records who asked before it reads (`platform_action_log`), and answers with `Cache-Control: no-store`. Only the exact value `true` enables it.
  No lead has been read through this service. The chart sets it to `"false"`; enable
  it per-environment in the ArgoCD overlay.
- `META_AD_DRAFT_PREVIEW_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to `preview-meta-ad-draft` (#1185, `POST .../briefs/{id}/meta-ad-draft-preview`):
  Meta's preview of an ad before it is created. It creates no ad, but uploads a
  stored image to the ad account's image library. Only the exact value `true`
  enables it; off, the endpoint answers 400. It has not run against a live ad
  account. The chart sets it to `"false"`; enable it per-environment in the
  ArgoCD overlay.
- `META_AD_SCHEDULE_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to `metaConfig.adSchedule` (#550): days and whole hours, in the ad
  account's time zone, sent as the ad set's `adset_schedule` with
  `pacing_type: ["day_parting"]`. Lifetime budgets only. Only the exact
  value `true` enables it; anything else fails closed, and a create
  carrying the field is refused with a 400 before any job exists. The chart
  sets it to `"false"`; enable it per-environment in the ArgoCD overlay.
- `META_ADVANTAGE_CREATIVE_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to setting Advantage+ creative and multi-advertiser ads on
  every Meta creative (#831): each Advantage+ creative feature in
  `degrees_of_freedom_spec.creative_features_spec` is OPT_OUT, or OPT_IN
  when `metaConfig.advantageCreative` is true, and `contextual_multi_ads` is
  OPT_OUT. Off, creatives send neither and `advantageCreative: true` is
  refused with a 400. Only the exact value `true` enables it. The chart sets
  it to `"false"`; enable it per-environment in the ArgoCD overlay.
- `META_ADVANTAGE_PLACEMENTS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `metaConfig.advantagePlacements` (#1037): the ad set is
  sent without placement fields, so Meta chooses among all its placements.
  Off, `advantagePlacements: true` is refused with a 400. Only the exact
  value `true` enables it. The chart sets it to `"false"`; enable it
  per-environment in the ArgoCD overlay.
- `META_GRAPH_V27_ENABLED` (default unset, i.e. OFF) — moves every Meta call
  from Graph API v25.0 to v27.0 (#1223). Meta ends Marketing API v25.0 on
  23 February 2027, so it must be on in every environment, or v27.0 the
  default, before then. Only the exact value `true` enables it, read once at
  startup. The chart sets it to `"false"`; enable it per-environment in the
  ArgoCD overlay.
- `META_MORE_PLACEMENTS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the remaining manual placements of
  `metaConfig.placements` (#1145), such as `FacebookMarketplace`,
  `InstagramExploreHome` and `ThreadsFeed`. Off, naming one, `true` or `false`,
  is refused with a 400. Only the exact value `true` enables it. The chart
  sets it to `"false"`; enable it per-environment in the ArgoCD overlay.
- `META_LEAD_FORMS_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to `metaConfig.leadFormId` (#550): an existing Instant Form (created in
  Ads Manager, with the Page's lead terms accepted) that turns the `leads`
  objective into an `OUTCOME_LEADS` lead ad with the form on every creative.
  The form is read before anything is created and must be an active form of
  the connection's Page. Only the exact value `true` enables it; anything
  else fails closed, and a create carrying the field is refused with a 400
  before any job exists. It also gates the `GET /projects/{p}/meta-ads/lead-forms`
  picker read (a `global_marketing_ops` read; 400 while off). The chart sets
  it to `"false"`; enable it per-environment in the ArgoCD overlay.
- `META_LEAD_FORM_MEDIA_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to Meta video and carousel ads with an Instant Form (#1166): a
  `videoAssetId`, or `metaConfig.format: "carousel"` with image cards, beside
  `metaConfig.leadFormId`. Needs `META_LEAD_FORMS_ENABLED`, and
  `META_VIDEO_ENABLED` or `META_CAROUSEL_ENABLED`, too. It also lets a video be
  added to a live lead form campaign. Only the exact value `true` enables it;
  anything else fails closed, and such a create is refused with a 400 before
  any job exists. The chart sets it to `"false"`; enable it per-environment in
  the ArgoCD overlay.
- `META_LEAD_FORM_CREATE_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the Meta Instant Form create
  `POST /projects/{project_id}/meta-ads/lead-form-creations` (#1149; Meta
  `POST /{page_id}/leadgen_forms`): a form on the Facebook Page of the
  connection a Meta create uses, whose id then goes into
  `metaConfig.leadFormId`. The form is live at once and can be archived but
  never edited or deleted, so every field is checked before anything is sent
  and the create is never retried. Gated on `global_marketing_ops` at the
  gateway (`marketing-ops-write-api`) and in the service. Only the exact value
  `true` enables it; anything else answers 400 before the body is read. Built
  from Meta's docs and never run live. The chart sets it to `"false"`.
- `META_AUDIENCE_CREATE_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the Meta custom audience create
  `POST /projects/{project_id}/meta-ads/custom-audience-creations` (#1207; Meta
  `POST /act_{id}/customaudiences`): website visitors, people who engaged with
  the connection's Page, an Instagram business account or an Instant Form, and
  lookalikes, whose id then goes into `metaConfig.targeting.customAudiences`.
  No personal data is sent. The create is never retried. Gated on
  `global_marketing_ops` at the gateway (`marketing-ops-write-api`) and in the
  service. Only the exact value `true` enables it; anything else answers 400
  before the body is read. Built from Meta's docs and never run live. The chart
  sets it to `"false"`.
- `META_CONVERSION_EVENTS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to sending website conversions to Meta,
  `POST /projects/{project_id}/meta-ads/conversion-events` (#1211; Meta's
  Conversions API, `POST /{pixel_id}/events`). It sends data about people:
  contact details as SHA-256 hashes only, and the browser's IP address, user
  agent and Meta cookies as they are. Nothing from an event is stored or
  logged. The send is never retried. Gated on `global_marketing_ops` at the
  gateway (`marketing-ops-write-api`) and in the service. Only the exact value
  `true` enables it; anything else answers 400 before the body is read. Get a
  privacy review before turning it on. Built from Meta's docs and never run
  live. The chart sets it to `"false"`.
- `REDDIT_CONVERSION_EVENTS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to sending website conversions to Reddit,
  `POST /projects/{project_id}/reddit-ads/conversion-events` (#1213; Reddit's
  Conversions API, `POST /pixels/{pixel_id}/conversion_events`). It sends data
  about people: contact details as SHA-256 hashes only, and the browser's IP
  address, user agent, click id and Reddit cookie as they are. Nothing from an
  event is stored or logged. The send is never retried. Gated on
  `global_marketing_ops` at the gateway (`marketing-ops-write-api`) and in the
  service. Only the exact value `true` enables it; anything else answers 400
  before the body is read. Before turning it on, get a privacy review and check
  that the Reddit connection has the `adsconversions` scope. Built from Reddit's
  API description and never run live. The chart sets it to `"false"`.
- `REDDIT_CUSTOMER_LISTS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to Reddit customer list audiences (#1214): making an empty one,
  `POST /projects/{project_id}/reddit-ads/customer-lists`, and adding or
  removing people, `POST /projects/{project_id}/reddit-ads/customer-list-changes`.
  A change sends the SHA-256 hashes of people's emails to Reddit; no hash is
  stored or logged. Gated on `global_marketing_ops` at the gateway
  (`marketing-ops-write-api`) and in the service. Only the exact value `true`
  enables it; anything else answers 400 before the body is read. Before turning
  it on, get a privacy review. Built from Reddit's API description and never run
  live. The chart sets it to `"false"`.
- `META_VIDEO_ENABLED` (default unset, i.e. OFF) — opts a deployment IN to
  Meta video ads (#550): `metaConfig.variants[].videoAssetId`, a stored MP4
  uploaded to `/act_<id>/advideos`, awaited until encoded (one 60 s wait
  inside the two-minute provider call) and run as a `video_data` creative.
  Only the exact value `true` enables it; anything else fails closed, and a
  create naming a `videoAssetId` is refused with a 400 before any job exists.
  The chart sets it to `"false"`; enable it per-environment in the ArgoCD
  overlay once Meta's encoding time for a 20-30 MiB MP4 is measured.
- `META_VIDEO_THUMBNAIL_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to an `imageAssetId` on a Meta video variant (#1031): the
  stored image is the video's thumbnail (`video_data.image_hash`) instead of
  the one Meta generates. Needs `META_VIDEO_ENABLED` too. Only the exact
  value `true` enables it; anything else fails closed, and such a variant is
  refused with a 400 before any job exists. The chart sets it to `"false"`;
  enable it per-environment in the ArgoCD overlay.
- `META_CAROUSEL_ENABLED` (default unset, i.e. OFF) — opts a deployment IN
  to `metaConfig.format: "carousel"` (#550): one Meta ad whose 2-10 cards are
  the variants (`link_data.child_attachments`) instead of one ad per variant.
  Only the exact value `true` enables it; anything else fails closed, and a
  carousel create is refused with a 400 before any job exists. The chart sets
  it to `"false"`.
- `META_CAROUSEL_CARD_LINKS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `metaConfig.variants[].linkUrl` (#1032): the page one
  Meta carousel card opens instead of the registration page, with the same
  UTM parameters. Needs `META_CAROUSEL_ENABLED` too. Only the exact value
  `true` enables it; anything else fails closed, and a create carrying the
  field is refused with a 400 before any job exists. The chart sets it to
  `"false"`; enable it per-environment in the ArgoCD overlay.
- `META_CAROUSEL_VIDEO_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to video cards in a Meta carousel (#1144): a `videoAssetId` on a variant
  of `metaConfig.format: "carousel"`. Needs `META_CAROUSEL_ENABLED` and
  `META_VIDEO_ENABLED` too, and `META_VIDEO_THUMBNAIL_ENABLED` for a card's own
  thumbnail. Only the exact value `true` enables it; anything else fails
  closed, and such a create is refused with a 400 before any job exists. The
  chart sets it to `"false"`; enable it per-environment in the ArgoCD overlay.
- `META_BOOST_POST_ENABLED` (default unset, i.e. OFF) — opts a deployment IN
  to `metaConfig.format: "boost"` (#1136): one Meta ad that promotes
  `metaConfig.boostPost`, an existing post of the connection's Page, instead
  of new copy. Only the exact value `true` enables it; anything else fails
  closed, and a create with a `boostPost`, or with that format and no
  `boostInstagramMedia`, is refused with a 400 before any job exists. The
  chart sets it to `"false"`; enable it per-environment in the ArgoCD overlay.
- `META_BOOST_INSTAGRAM_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to `metaConfig.boostInstagramMedia` with `format: "boost"` (#1202): one
  Meta ad that promotes an existing Instagram post of the account in
  `metaConfig.instagramUserId`. It does not need `META_BOOST_POST_ENABLED`.
  The caller also needs `global_marketing_ops`.
  Only the exact value `true` enables it; anything else fails closed, and a
  create carrying it is refused with a 400 before any job exists. The chart
  sets it to `"false"`; enable it per-environment in the ArgoCD overlay.
- `META_PARTNERSHIP_ADS_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to `metaConfig.partnerPageId` and `partnerInstagramUserId` (#1224): every
  creative of a Meta create names a partner beside the connection's Page. The
  caller also needs `global_marketing_ops`, because Meta may ask the partner
  for permission. Only the exact value `true` enables it; anything else fails
  closed, and a create carrying either is refused with a 400 before any job
  exists. The chart sets it to `"false"`; enable it per-environment in the
  ArgoCD overlay.
- `META_STORY_IMAGE_ENABLED` (default unset, i.e. OFF) — opts a deployment IN
  to `metaConfig.variants[].storyImageAssetId` and `storyImageUrl` (#1167): a
  second image of a single-image Meta variant, shown in Stories. It cannot be
  combined with Audience Network, Reels or Threads placements. Only the exact
  value `true` enables it; anything else fails closed, and a create carrying
  either is refused with a 400 before any job exists. The chart sets it to
  `"false"`; enable it per-environment in the ArgoCD overlay.
- `META_DYNAMIC_CREATIVE_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `metaConfig.dynamicCreative` (#1154): one Meta ad carrying
  several images, primary texts, headlines and descriptions, from which Meta
  picks the combination, instead of `metaConfig.variants`. Only the exact value
  `true` enables it; anything else fails closed, and a create carrying one is
  refused with a 400 before any job exists. The chart sets it to `"false"`;
  enable it per-environment in the ArgoCD overlay.
- `META_CALL_ADS_ENABLED` (default unset, i.e. OFF) — opts a deployment IN to
  `metaConfig.callPhoneNumber` (#1226): Meta ads on the leads objective whose
  button calls that number, shown on phones in the one country the number is
  from. Only the exact value `true` enables it; anything else fails closed, and
  a create carrying one is refused with a 400 before any job exists. The chart
  sets it to `"false"`; enable it per-environment in the ArgoCD overlay.
- `META_MESSAGE_ADS_ENABLED` (default unset, i.e. OFF) — opts a deployment IN
  to `metaConfig.messageApp` (#1228): Meta ads on the engagement objective
  whose button opens a Messenger or Instagram chat, and the CONVERSATIONS and
  LINK_CLICKS goals that come with it. Turn it on only once someone answers
  the messages. Only the exact value `true` enables it; anything else fails
  closed, and a create carrying one is refused with a 400 before any job
  exists. The chart sets it to `"false"`; enable it per-environment in the
  ArgoCD overlay.
- `META_AUDIENCE_TARGETING_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `metaConfig.targeting` (#550): `ageMin`/`ageMax`,
  `genders`, `customAudiences`, `excludedCustomAudiences` and
  `advantageAudience` on the Meta ad set. Only the exact value `true`
  enables it; anything else fails closed, and a create carrying a
  `targeting` block is refused with a 400 before any job exists. Each
  custom audience is read and must belong to the connected Meta ad account
  before anything is created, and create-campaigns requires
  `global_marketing_ops` on the project for the two audience lists (403
  without it, 503 when the check cannot be made). The chart sets it to
  `"false"` (`app.environment.META_AUDIENCE_TARGETING_ENABLED.value`);
  enable it per-environment by setting it to `"true"` in the ArgoCD overlay.
- `META_LOCALE_TARGETING_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `metaConfig.targeting.locales` (#550), Meta locale keys
  sent as the ad set's `targeting.locales`. Only the exact value `true`
  enables it; anything else fails closed, and a create carrying the list is
  refused with a 400 before any job exists. A targeting block that sets only
  `locales` does not need `META_AUDIENCE_TARGETING_ENABLED`. The chart sets
  it to `"false"`; enable it per-environment in the ArgoCD overlay.
- `META_DEVICE_TARGETING_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `metaConfig.targeting.devicePlatforms` (#550), `mobile`
  or `desktop` only, sent as the ad set's `targeting.device_platforms`.
  Same rules as `META_LOCALE_TARGETING_ENABLED`. The chart sets it to
  `"false"`; enable it per-environment in the ArgoCD overlay.
- `META_INTEREST_TARGETING_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `metaConfig.targeting.interests` (#550), detailed
  targeting interest ids sent as the ad set's `flexible_spec`, each
  validated with Meta's interest validation read before anything is
  created. Same rules as `META_LOCALE_TARGETING_ENABLED`. The chart sets it
  to `"false"`; enable it per-environment in the ArgoCD overlay.
- `META_REGION_TARGETING_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `metaConfig.targeting.regions` and `targeting.cities`
  (#550), Meta geo-location keys added to the ad set's country targeting.
  Every key is looked up before anything is created, and its parent country
  must pass the sanctioned, regulated, overlap and EU DSA rules. Same rules as
  `META_LOCALE_TARGETING_ENABLED`. The chart sets it to `"false"`; enable it
  per-environment in the ArgoCD overlay.
- `META_NARROW_TARGETING_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `metaConfig.targeting.narrow` (#1052): groups of interests,
  behaviors and work positions a person must also match. Each list in a group
  also needs the flag of the top-level list of that name. Same rules as
  `META_LOCALE_TARGETING_ENABLED`. The chart sets it to `"false"`; enable it
  per-environment in the ArgoCD overlay.
- `META_AUDIENCE_ESTIMATE_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the Meta audience estimate (#1128):
  `POST /projects/{id}/meta-ads/audience-estimate` checks and builds the
  targeting a create would send with the create's own code, then reads Meta's
  estimated audience size for it. Read only. Each targeting option also needs
  its own create flag. Off, the endpoint answers 400. Same rules as
  `META_LOCALE_TARGETING_ENABLED`. The chart sets it to `"false"`; enable it
  per-environment in the ArgoCD overlay.
- `META_LOCATION_OPTIONS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `metaConfig.targeting.zips`, `targeting.excludedRegions`
  and `targeting.excludedCities` (#1039): postal codes added to the ad set's
  targeting, and regions or cities left out of it. It also covers
  `targeting.cityRadius` (#1048), the distance around every targeted city.
  Every key is looked up
  before anything is created, and an excluded place must lie inside a targeted
  one. Same rules as `META_LOCALE_TARGETING_ENABLED`. The chart sets it to
  `"false"`; enable it per-environment in the ArgoCD overlay.
- `META_GEO_MARKET_TARGETING_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `metaConfig.targeting.geoMarkets` (#1181): US metro areas
  (Comscore Market keys) added to the ad set's targeting, confirmed with one
  delivery estimate before anything is created. Refused beside the US as a
  country or a US region, city or postal code. Same rules as
  `META_LOCALE_TARGETING_ENABLED`. The chart sets it to `"false"`; enable it
  per-environment in the ArgoCD overlay.
- `META_POINT_RADIUS_ENABLED` (default unset, i.e. OFF) — opts a deployment IN
  to `metaConfig.targeting.customLocations` (#1229): a distance around a point.
  The countries a circle reaches are worked out from outlines the service
  carries, before any request. Same rules as `META_LOCALE_TARGETING_ENABLED`.
  The chart sets it to `"false"`; enable it per-environment in the ArgoCD
  overlay.
- `META_BEHAVIOR_TARGETING_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `metaConfig.targeting.behaviors` and
  `targeting.workPositions` (#550), detailed targeting ids sent in the ad
  set's `flexible_spec` beside the interests, each validated with Meta's ad
  account targeting validation read before anything is created. Same rules
  as `META_LOCALE_TARGETING_ENABLED`. The chart sets it to `"false"`; enable
  it per-environment in the ArgoCD overlay.
- `META_OS_TARGETING_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to `metaConfig.targeting.userOs` (#550), Meta `user_os` values (iOS,
  Android, optionally with a version) checked against Meta's documented
  formats and combination rule before any request. Same rules as
  `META_LOCALE_TARGETING_ENABLED`. The chart sets it to `"false"`; enable it
  per-environment in the ArgoCD overlay.
- `META_TARGETING_SEARCH_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `GET /projects/{p}/meta-ads/targeting-search` (#550), the
  campaign_manager picker read over Meta's Targeting Search (interests,
  behaviors, work positions). While off it answers 400. The chart sets it to
  `"false"`; enable it per-environment in the ArgoCD overlay.
- `META_TARGETING_READBACK_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the Meta settings readback of the ad set's regions,
  cities and ad schedule (#550): `get-campaign-settings` then reports
  `regions`, `cities` and `ad_schedule`, compared with the row's config
  snapshot. While off the readback is unchanged. The chart sets it to
  `"false"`; enable it per-environment in the ArgoCD overlay.
- `GOOGLE_ADS_PMAX_AUDIENCE_SIGNAL_ENABLED` (default unset, i.e. OFF) —
  opts a deployment IN to `googleAdsConfig.performanceMaxAudienceSignal`,
  one existing Google Ads Audience attached to a Performance Max asset
  group as a signal (#461). Only the exact value `true` enables it;
  anything else fails closed, and a create naming one is refused before
  the budget. Like `GOOGLE_ADS_DEMAND_GEN_AUDIENCE_ENABLED`, it is a
  per-deployment opt-in, the Audience is checked against the connected
  Google Ads account, and create-campaigns requires `global_marketing_ops`
  on the project for it. `performanceMaxSearchThemes` (free text) and the Performance Max
  sitelinks, callouts and structured snippets are not gated. The chart
  sets it to `"false"`
  (`app.environment.GOOGLE_ADS_PMAX_AUDIENCE_SIGNAL_ENABLED.value`); enable
  it per-environment by setting it to `"true"` in the ArgoCD overlay.
- `GOOGLE_ADS_SHARED_NEGATIVE_LISTS_ENABLED` (default unset, i.e. OFF) —
  opts a deployment IN to `googleAdsConfig.sharedNegativeKeywordLists`,
  existing shared negative keyword lists attached to a Search campaign
  (#477). Only the exact value `true` enables it; anything else fails
  closed, and a create naming one, on any channel, is refused before the
  budget. Like `GOOGLE_ADS_DEMAND_GEN_AUDIENCE_ENABLED`, it is a
  per-deployment opt-in, each shared list is checked against the
  connected Google Ads account, and create-campaigns requires
  `global_marketing_ops` on the project for any. `searchAssets` (the
  caller's own images, logo and business name) is not gated. The chart
  sets it to `"false"`
  (`app.environment.GOOGLE_ADS_SHARED_NEGATIVE_LISTS_ENABLED.value`);
  enable it per-environment by setting it to `"true"` in the ArgoCD
  overlay.
- `GOOGLE_ADS_COUNTDOWN_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `googleAdsConfig.headlineCountdown` (G12, #916), a
  responsive search ad headline counting down to the event start date with
  Google's `{COUNTDOWN(...)}` ad customizer. Search only. Only the exact
  value `true` enables it; anything else fails closed, and a create naming
  one, on any channel, is refused before the budget. It names no account
  resource; it keeps an unprobed shape off the shared account. The chart
  sets it to `"false"` (`app.environment.GOOGLE_ADS_COUNTDOWN_ENABLED.value`);
  enable it per-environment in the ArgoCD overlay once the probe passes.
- `GOOGLE_ADS_PMAX_NEGATIVE_KEYWORDS_ENABLED` (default unset, i.e. OFF) —
  opts a deployment IN to `googleAdsConfig.negativeKeywords` on a Performance
  Max create (C7, #999), sent as campaign-level negative keyword criteria as on
  Search. Search is not gated. Only the exact value `true` enables it; anything
  else fails closed, and a PMax create naming them is refused before the
  budget. The chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_PMAX_NEGATIVE_KEYWORDS_ENABLED.value`); enable
  it per-environment in the ArgoCD overlay once the probe passes.
- `GOOGLE_ADS_DG_AUDIENCE_SEGMENTS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `userInterests`, `lifeEvents` and `detailedDemographics` in
  `demandGenDemographics` and `demandGenAdGroups[].demographics` (C28, #974),
  sent in the demographic Audience's `audienceSegments` dimension. Only the
  exact value `true` enables it; anything else refuses them before the budget.
  The chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_DG_AUDIENCE_SEGMENTS_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once the probe passes.
- `GOOGLE_ADS_DG_TARGET_ROAS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to target ROAS on Demand Gen (C8, #1002): `biddingStrategy`
  `target-roas`, or a `targetRoas` under `maximize-conversion-value`, at create
  and on `update-google-bid-strategy`, sent as the standalone `targetRoas`
  strategy. Only the exact value `true` enables it; anything else keeps Demand
  Gen refusing a target ROAS before the budget. The chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_DG_TARGET_ROAS_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once the probe passes.
- `GOOGLE_ADS_TARGET_IMPRESSION_SHARE_ENABLED` (default unset, i.e. OFF) — opts
  a deployment IN to `biddingStrategy: "target-impression-share"` on a Search
  create (C27, #1093), with its required `impressionShareLocation`,
  `impressionSharePercent` and `maxCpcBidLimit`, sent as
  `targetImpressionShare`. Only the exact value `true` enables it; anything else
  refuses the strategy before the budget. The live bid strategy change does not
  offer it. The chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_TARGET_IMPRESSION_SHARE_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once the probe passes.
- `GOOGLE_ADS_DISPLAY_VIEWABLE_CPM_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `biddingStrategy: "manual-cpm"` (viewable CPM) on a Display
  create (C27 part 2, #1104), sent as `manualCpm`, with a required `cpmBid`
  (overridable per `displayAdGroups[].cpmBid`) sent as each ad group's
  `cpmBidMicros`. Only the exact value `true` enables it; anything else refuses
  the strategy and any `cpmBid` before the budget. The live bid strategy change
  does not offer it. The chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_DISPLAY_VIEWABLE_CPM_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once the probe passes.
- `GOOGLE_ADS_SEARCH_SEGMENTS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to affinity and in-market (`customers/{id}/userInterests/{id}`)
  and custom (`customers/{id}/customAudiences/{id}`) segments in a Search
  create's `audienceSegments` and `adGroups[].audienceSegments` (C26, #1091),
  observed on the ad group like user lists. Only the exact value `true`
  enables it; anything else refuses them before the budget. The chart sets it
  to `"false"` (`app.environment.GOOGLE_ADS_SEARCH_SEGMENTS_ENABLED.value`);
  enable it per-environment in the ArgoCD overlay once the probe on #1091 passes.
- `GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `biddingStrategy: "manual-cpc"` on a Display create (C9,
  #1006), with a required `cpcBid` (or `displayAdGroups[].cpcBid` per group)
  sent as each ad group's `cpcBidMicros`. Only the exact value `true` enables
  it; anything else keeps Display refusing manual CPC and a bid before the
  budget. The chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once the probe passes.
- `GOOGLE_ADS_DISPLAY_CONTENT_TARGETING_ENABLED` (default unset, i.e. OFF) —
  opts a deployment IN to `googleAdsConfig.displayPlacements`, `displayTopics`
  and `displayKeywords` on a Display create (C25, #1088): positive placement,
  topic and contextual keyword criteria on the Display ad group. Only the exact
  value `true` enables it; anything else refuses the three before the budget.
  The chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_DISPLAY_CONTENT_TARGETING_ENABLED.value`); enable
  it per-environment in the ArgoCD overlay once the probe on #1088 passes.
- `GOOGLE_ADS_DEMAND_GEN_OPTIMIZED_TARGETING_ENABLED` (default unset, i.e.
  OFF) — opts a deployment IN to `googleAdsConfig.demandGenOptimizedTargeting`
  (C16, #1106): `true` sends `optimizedTargetingEnabled: true` on every Demand
  Gen ad group. While off, a create asking for it is refused before anything
  is sent; `false` needs no flag. Only the exact value `true` enables it. The
  chart sets it to `"false"`; enable it in the ArgoCD overlay once the
  validateOnly probe on #1106 passes.
- `GOOGLE_ADS_PMAX_AGE_EXCLUSIONS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `googleAdsConfig.excludedAgeRanges` on a Performance Max
  create (C10, #1010), sent as negative age range campaign criteria. Gender
  exclusions stay refused on PMax, and excluding every age range is refused.
  Only the exact value `true` enables it; anything else keeps PMax refusing
  them before the budget. The chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_PMAX_AGE_EXCLUSIONS_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once the probe passes.
- `GOOGLE_ADS_DISPLAY_CREATIVE_OPTIONS_ENABLED` (default unset, i.e. OFF) —
  opts a deployment IN to the Display creative's `youtubeVideoIds`,
  `mainColor`, `accentColor`, `allowFlexibleColor` and `formatSetting` (C13,
  #1096). Only the exact value `true` enables them; anything else refuses them
  before the budget. The chart sets it to `"false"`; enable it per-environment
  in the ArgoCD overlay once the probe on #1096 passes.
- `GOOGLE_ADS_PMAX_URL_EXCLUSIONS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `googleAdsConfig.performanceMaxUrlExclusions` on a
  Performance Max create (C11, #1085), sent as negative webpage campaign
  criteria. The create must also set `performanceMaxFinalUrlExpansion: true`.
  Only the exact value `true` enables it; anything else refuses the field
  before the budget. The chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_PMAX_URL_EXCLUSIONS_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once the probe passes.
- `GOOGLE_ADS_PMAX_CALL_ASSETS_ENABLED`, `GOOGLE_ADS_PMAX_PROMOTION_ASSETS_ENABLED`,
  `GOOGLE_ADS_PMAX_PRICE_ASSETS_ENABLED` and `GOOGLE_ADS_PMAX_LEAD_FORM_ASSETS_ENABLED`
  (default unset, i.e. OFF) — each opts a deployment IN to one extension type
  on a Performance Max create (C15, #1102): `callExtensions`, `promotions`,
  `prices` or `leadForms`, linked as campaign assets as on Search. Only the
  exact value `true` enables a type; anything else keeps PMax refusing it
  before the budget. The chart sets all four to `"false"`; enable each in the
  ArgoCD overlay once its probe on #1102 passes.
- `GOOGLE_ADS_PMAX_PAGE_FEEDS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `googleAdsConfig.performanceMaxPageFeed` on a Performance
  Max create (C11 part 2, #1092): the pages become PAGE_FEED assets in one asset
  set linked to the campaign, before the asset group. Only the exact value
  `true` enables it; anything else refuses the field before the budget. The
  chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_PMAX_PAGE_FEEDS_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once the probe passes.
- `GOOGLE_ADS_DEMOGRAPHIC_TARGETING_ENABLED` (default unset, i.e. OFF) —
  opts a deployment IN to the Google Ads demographic inputs not yet
  exercised by a live (persisted) create:
  `googleAdsConfig.observedDemographics` (#497),
  `googleAdsConfig.displayDemographics` (#499),
  `googleAdsConfig.demandGenDemographics` (#498; its create body was
  accepted by a validateOnly probe on 2026-11-05, but a persisted create
  and the read-back its reuse relies on are not yet verified) and each
  `demandGenAdGroups[].demographics` (#518, the same object building that
  ad group its own Audience). Only the exact value
  `true` enables it; anything else fails closed, and a create naming one,
  on any channel, is refused before the budget. It names no account
  resource; it keeps an unverified shape off the shared account. The chart
  sets it to `"false"`
  (`app.environment.GOOGLE_ADS_DEMOGRAPHIC_TARGETING_ENABLED.value`);
  enable it per-environment in the ArgoCD overlay once the probe passes.
- `LINKEDIN_ADS_TARGETING_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `linkedInConfig.targeting` (#552), the caller's own
  LinkedIn targetingCriteria (facets, matched and retargeting audiences,
  excludes) in place of the targeting profile. Only the exact value `true`
  enables it; anything else fails closed, and a create naming it is refused
  with a 400 before a job exists. Its `audienceMatchingSegments` and
  `dynamicSegments` also require `global_marketing_ops`. The chart sets it to
  `"false"` (`app.environment.LINKEDIN_ADS_TARGETING_ENABLED.value`); enable
  it per-environment in the ArgoCD overlay once the probe under "Probe
  before enabling" in `docs/api-catalog.md` (LinkedInConfig targeting)
  passes.
- `LINKEDIN_ADS_CONVERSIONS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `linkedInConfig.conversions` (#552), conversion rule ids
  associated with the campaign through Campaign Conversions once it exists.
  Only the exact value `true` enables it; anything else fails closed, and a
  create naming it is refused with a 400 before a job exists. The ids also
  require `global_marketing_ops`. The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_CONVERSIONS_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once the probe passes.
- `LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED` (default unset, i.e. OFF) — opts
  a deployment IN to `linkedInConfig.adAccountId` naming one of the LF system
  LinkedIn row's account grants (#581; installed with `bootstrap-system-account
  -linkedin-grant account:org[:label]`). The campaign is created in that account
  under the grant's org. Only the exact value `true` enables it; anything else
  fails closed, and a create naming any account but the connection's own is
  refused with a 400 before a job exists. While on, any `adAccountId` requires
  `global_marketing_ops`. The same flag gates adopting LinkedIn campaigns
  from those accounts (adopt-campaign `account_id`, `global_marketing_ops`
  only) and `GET /projects/{project_id}/linkedin-ads/adoptable-campaigns`.
  The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED.value`).
- `ACCOUNT_MONITOR_ACCOUNT_SCOPE_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `scope=account` on the Google Ads, LinkedIn, Meta, Reddit,
  X and (since #751) Microsoft `account-monitor` reads (#672): every campaign
  enabled now on the account, whether or not it served in the window, whoever
  created it, and no paused one (#751), each row carrying `recorded_project_id`
  (absent when no project records it). Any `campaign_manager` of the project may ask for it (#748;
  `global_marketing_ops` only before that). Only the exact value `true` enables
  it; anything else refuses `scope=account` with a 400, so this flag is the
  switch that withdraws the read. It widens the project scoping of
  lfx-self-serve-ops#897, as agreed on 11 Dec 2026. The chart
  sets it to `"false"` (`app.environment.ACCOUNT_MONITOR_ACCOUNT_SCOPE_ENABLED.value`).
- `LINKEDIN_ADS_TEXT_ADS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `linkedInConfig.format: "text"` (#586), a LinkedIn Text
  Ad (TEXT_AD) campaign built from `linkedInConfig.textAds` instead of
  single-image dark posts. Only the exact value `true` enables it; anything
  else fails closed, and a create naming it is refused with a 400 before a
  job exists. The default single-image create is unaffected. The chart sets
  it to `"false"` (`app.environment.LINKEDIN_ADS_TEXT_ADS_ENABLED.value`);
  enable it per-environment in the ArgoCD overlay once the probe passes.
- `LINKEDIN_ADS_TRAFFIC_MANUAL_BID_ENABLED` (default unset, i.e. OFF) — opts
  a deployment IN to `linkedInConfig.objective: "traffic"` with a manual bid
  (#675): a `WEBSITE_VISIT` campaign with `costType` `CPC`,
  `optimizationTargetType` `NONE` and the bid as `unitCost`, Text Ads
  included. Only the exact value `true` enables it; anything else fails
  closed, and traffic with a manual bid is refused with a 400 before a job
  exists, as before. The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_TRAFFIC_MANUAL_BID_ENABLED.value`); enable
  it per-environment in the ArgoCD overlay once a paused live probe passes.
- `LINKEDIN_ADS_BOOST_POST_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `linkedInConfig.format: "boost"` (#673): the campaign's
  one creative sponsors `linkedInConfig.boostPost`, an existing post of the
  organization the ad account serves, instead of a dark post per variant.
  When the connection can read posts (`r_organization_social`), the job reads
  the post first and refuses it, with nothing created, unless that
  organization authored it and LinkedIn would sponsor it. Without that scope
  the read answers 403 and LinkedIn decides at the creative POST; the job then
  reads the creative back and, unless that organization authored the post,
  deletes the DRAFT creative and fails, leaving a PAUSED campaign with no ad,
  recorded as `pending` for reconciliation. Only the
  exact value `true` enables it; anything else fails closed, and a create
  naming it is refused with a 400 before a job exists. The chart sets it to
  `"false"` (`app.environment.LINKEDIN_ADS_BOOST_POST_ENABLED.value`);
  enable it per-environment in the ArgoCD overlay once a paused live probe
  passes.
- `LINKEDIN_ADS_VIDEO_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to LinkedIn video Sponsored Content (#586):
  `linkedInConfig.variants[].videoAssetId`, a stored MP4 uploaded through
  LinkedIn's Videos API and posted as a `SINGLE_VIDEO` campaign's dark post.
  Only the exact value `true` enables it; anything else fails closed, and a
  create naming a `videoAssetId` is refused with a 400 before a job exists.
  The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_VIDEO_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once the live probe passes,
  including a measurement of real processing time for a 20-30 MiB MP4.
- `LINKEDIN_ADS_VIDEO_THUMBNAIL_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `linkedInConfig.variants[].thumbnailAssetId` (#1044), a
  stored PNG or JPEG (at most 2,000,000 bytes) uploaded as the thumbnail of
  the variant's video. Only the exact value `true` enables it; anything else
  fails closed, and a create naming one is refused with a 400 before a job
  exists. Without one, a video is uploaded exactly as before. The chart sets
  it to `"false"` (`app.environment.LINKEDIN_ADS_VIDEO_THUMBNAIL_ENABLED.value`).
- `LINKEDIN_ADS_VIDEO_CAPTIONS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `linkedInConfig.variants[].captionsAssetId` and the
  add-creative `captions_asset_id` (#1068), a stored SRT file (at most
  1,000,000 bytes) uploaded as the English captions of the variant's video.
  Only the exact value `true` enables it; anything else fails closed, and a
  request naming one is refused with a 400 before anything is sent to
  LinkedIn. The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_VIDEO_CAPTIONS_ENABLED.value`).
- `LINKEDIN_ADS_CALL_TO_ACTION_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `linkedInConfig.variants[].callToAction` (#588), the
  dark post's call-to-action button. Only the exact value `true` enables it;
  anything else fails closed, and a create naming one is refused with a 400
  before a job exists. The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_CALL_TO_ACTION_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once the probe passes.
- `LINKEDIN_ADS_DELIVERY_OPTIONS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `linkedInConfig.audienceExpansionEnabled` and
  `linkedInConfig.offsiteDeliveryEnabled` (#667), the campaign's Audience
  Expansion and LinkedIn Audience Network choices. Only the exact value `true`
  enables them; anything else fails closed, and a create naming either (`false`
  included) is refused with a 400 before a job exists. Off, every create sends
  `offsiteDeliveryEnabled: false` and no `audienceExpansionEnabled`, as before.
  The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_DELIVERY_OPTIONS_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once the probe passes.
- `LINKEDIN_ADS_CREATIVE_ROTATION_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `linkedInConfig.creativeSelection` (#963), the campaign's
  creative rotation (`OPTIMIZED` or `ROUND_ROBIN`). Only the exact value `true`
  enables it; anything else fails closed, and a create naming one is refused
  with a 400 before a job exists. Off, every create sends no
  `creativeSelection` (LinkedIn's default), as before. The chart sets it to
  `"false"` (`app.environment.LINKEDIN_ADS_CREATIVE_ROTATION_ENABLED.value`).
- `LINKEDIN_ADS_BRAND_AWARENESS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `linkedInConfig.objective` `"brand_awareness"` with
  `linkedInConfig.awarenessGoal` `"reach"` (`MAX_REACH`) or `"impressions"`
  (`MAX_IMPRESSION`) (#983): LinkedIn's Brand awareness objective, CPM,
  automatic bidding. Only the exact value `true` enables it; anything else fails
  closed, and a create naming either is refused with a 400 before a job exists.
  The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_BRAND_AWARENESS_ENABLED.value`); enable it once
  the paused probe on #983 passes.
- `LINKEDIN_ADS_VIDEO_VIEWS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `linkedInConfig.objective` `"video_views"` (#1000):
  LinkedIn's Video views objective for a video create (`VIDEO_VIEW` /
  `MAX_VIDEO_VIEW`, costType `CPV`, automatic bidding). Only the exact value
  `true` enables it; anything else fails closed, and a create naming it is
  refused with a 400 before a job exists. The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_VIDEO_VIEWS_ENABLED.value`); enable it once the
  paused probe on #1000 passes.
- `LINKEDIN_ADS_BID_OPTIONS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the LinkedIn bidding options of #1014:
  `linkedInConfig.manualCostType` `"CPM"` (a manual bid charged per 1,000
  impressions, website visits and conversions) and `linkedInConfig.costCapUsd`
  (cost cap bidding, `CAP_COST_AND_MAXIMIZE_*`, costType `CPM`).
  `linkedInConfig.leadOptimization` `"qualified_leads"` (MAX_QUALIFIED_LEAD) is
  refused either way. Only the exact value `true` enables it; anything else
  fails closed, and a create naming any of them is refused with a 400 before a
  job exists. The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_BID_OPTIONS_ENABLED.value`); enable it once the
  paused probe on #1014 passes.
- `LINKEDIN_ADS_EXTRA_TARGETING_FACETS_ENABLED` (default unset, i.e. OFF) —
  opts a deployment IN to the `linkedInConfig.targeting` facets `ageRanges`,
  `genders` and `yearsOfExperienceRanges` (#975), at create only. Only the
  exact value `true` enables them; anything else fails closed, and a create
  naming any of them is refused with a 400 before a job exists. The targeting
  update lever never accepts them. The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_EXTRA_TARGETING_FACETS_ENABLED.value`).
- `LINKEDIN_ADS_SEARCH_TARGETING_FACETS_ENABLED` (default unset, i.e. OFF) —
  opts a deployment IN to the `linkedInConfig.targeting` facets `schools`,
  `degrees`, `fieldsOfStudy`, `titlesPast`, `employersPast` and
  `followedCompanies` (#1015), at create and on the targeting update lever.
  Only the exact value `true` enables them; anything else fails closed, and a
  create or an update naming any of them is refused with a 400 before
  anything is sent to LinkedIn. The targeting typeahead serves them either
  way (it is a read). The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_SEARCH_TARGETING_FACETS_ENABLED.value`).
- `LINKEDIN_ADS_LIST_TARGETING_FACETS_ENABLED` (default unset, i.e. OFF) —
  opts a deployment IN to the `linkedInConfig.targeting` facets
  `memberBehaviors`, `buyerGroups`, `companyCategory` and `growthRate`
  (#1047), at create and on the targeting update lever. Only the exact value
  `true` enables them; anything else fails closed, and a create or an update
  naming any of them is refused with a 400 before anything is sent to
  LinkedIn. The targeting-entities read lists them either way (it is a read).
  The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_LIST_TARGETING_FACETS_ENABLED.value`).
- `LINKEDIN_ADS_TARGETING_UPDATE_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the LinkedIn targeting update lever (#666),
  `PATCH /projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/targeting`,
  which replaces a live campaign's `targetingCriteria` with the same builder
  and rules as `linkedInConfig.targeting`. Only the exact value `true` enables
  it; anything else fails closed and the endpoint answers 400 before LinkedIn
  is contacted. The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_TARGETING_UPDATE_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once a paused probe campaign passes.
- `LINKEDIN_ADS_SCHEDULE_UPDATE_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the LinkedIn end-date update lever (#873),
  `PATCH /projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/schedule`,
  which moves a live campaign's end date (a `runSchedule` PARTIAL_UPDATE that
  sends its own start back unchanged) and widens its campaign group first when
  the group ends earlier. Only the exact value `true` enables it; anything else
  fails closed and the endpoint answers 400 before LinkedIn is contacted. The
  chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_SCHEDULE_UPDATE_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once a paused probe campaign passes.
- `LINKEDIN_ADS_CREATIVE_STATUS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to pausing or resuming ONE creative of a LinkedIn campaign
  (cs#982), `POST .../campaigns/{campaign_id}/linkedin-creatives/{creative_id}/status`
  (`toggle-linkedin-creative-status`). A deliberate pause is recorded on the
  campaign row, and a campaign resume leaves that creative PAUSED, as on
  Reddit and Meta. Only the exact value `true` enables the lever; otherwise it
  answers 400 before LinkedIn is contacted. A campaign resume honours an
  existing record whatever the flag says. The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_CREATIVE_STATUS_ENABLED.value`).
- `LINKEDIN_ADS_CREATIVE_ADD_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to adding ONE creative to a live LinkedIn campaign (cs#1035),
  `POST .../campaigns/{campaign_id}/linkedin-creatives` (`add-linkedin-creative`):
  a dark post and a DRAFT creative built as the create builds a variant,
  matching the campaign's format, optionally activated, optionally replacing
  another creative (paused through `toggle-linkedin-creative-status`, so that
  flag must be on too). Only the exact value `true` enables it; otherwise it
  answers 400 before LinkedIn is contacted. The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_CREATIVE_ADD_ENABLED.value`).
- `LINKEDIN_ADS_CAMPAIGN_ARCHIVE_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to archiving a LinkedIn campaign (cs#1040),
  `POST .../campaigns/{campaign_id}/linkedin-archive`
  (`archive-linkedin-campaign`): one status `ARCHIVED` write on a campaign
  LinkedIn does not report ACTIVE (pause it first), recorded on the row as
  `linkedInArchivedAt`. Only the exact value `true` enables it; otherwise it
  answers 400 before LinkedIn is contacted. The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_CAMPAIGN_ARCHIVE_ENABLED.value`).
- `REDDIT_SCHEDULE_UPDATE_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the Reddit arm of the same end-date lever (#903),
  `PATCH /projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/schedule`,
  which moves `end_time` (00:00 UTC of `end_date`, as at create) on the
  campaign and on every ad group its create recorded. Only the exact value
  `true` enables it; anything else fails closed and the endpoint answers 400
  for Reddit campaigns before Reddit is contacted. The chart sets it to
  `"false"` (`app.environment.REDDIT_SCHEDULE_UPDATE_ENABLED.value`); enable
  it per-environment in the ArgoCD overlay once a paused probe campaign passes.
- `GOOGLE_ADS_SCHEDULE_UPDATE_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the Google Ads arm of the same lever (#925),
  which moves a live campaign's `end_date_time` (23:59:59 of `end_date` in the
  ad account's time zone, as at create) and, with the optional `start_date`,
  its `start_date_time` while the campaign has not started. Only the exact
  value `true` enables it; anything else fails closed and the endpoint answers
  400 for Google Ads campaigns before Google is contacted. The chart sets it to
  `"false"` (`app.environment.GOOGLE_ADS_SCHEDULE_UPDATE_ENABLED.value`);
  enable it per-environment in the ArgoCD overlay once a paused probe campaign
  passes.
- `META_SCHEDULE_UPDATE_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to the Meta arm of the same lever (#979), which moves `end_time` (23:59:59
  UTC of `end_date`, as at create) on the ad set the campaign's create
  recorded. Only the exact value `true` enables it; anything else fails closed
  and the endpoint answers 400 for Meta campaigns before Meta is contacted. The
  chart sets it to `"false"`
  (`app.environment.META_SCHEDULE_UPDATE_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once a paused probe campaign passes.
- `META_TARGETING_UPDATE_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to the Meta arm of `PATCH .../campaigns/{campaign_id}/targeting` (#981),
  which replaces the audience members and locations named in `meta_targeting`
  on the ad set the campaign's create recorded. Each non-empty member also
  needs the flag create gates it behind (`META_AUDIENCE_TARGETING_ENABLED`,
  `META_LOCALE_TARGETING_ENABLED`, `META_INTEREST_TARGETING_ENABLED`,
  `META_BEHAVIOR_TARGETING_ENABLED`, `META_REGION_TARGETING_ENABLED`). Only the
  exact value `true` enables it; anything else fails closed and the endpoint
  answers 400 for Meta campaigns before Meta is contacted. It also gates the
  Meta arm of `get-campaign-targeting` (#1248), the read the editor opens on
  (400 while off). The chart sets it to
  `"false"` (`app.environment.META_TARGETING_UPDATE_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once a paused probe campaign passes.
- `GOOGLE_ADS_BID_STRATEGY_UPDATE_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the Google Ads bid strategy lever (G27, #954):
  `PATCH .../campaigns/{campaign_id}/google-bid-strategy` switches a live
  campaign between the strategies the create path offers on its channel, or
  changes its target CPA or ROAS, in one `campaigns:mutate`. Only the exact
  value `true` enables it; anything else fails closed and the PATCH answers 400
  before Google is contacted. The GET of the same path is a read and is not
  gated. The chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_BID_STRATEGY_UPDATE_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once a paused probe campaign passes.
- `GOOGLE_ADS_AD_STATUS_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to pausing or resuming ONE ad of a Google Ads campaign (C17, #1021),
  `POST .../campaigns/{campaign_id}/google-ad-groups/{ad_group_id}/ads/{ad_id}/status`
  (`toggle-google-ad-status`). A deliberate pause is recorded on the campaign
  row, and a campaign resume leaves that ad PAUSED, as on LinkedIn, Reddit and
  Meta. Only the exact value `true` enables the lever; otherwise it answers 400
  before Google is contacted. The list read (`list-google-ads`) and a campaign
  resume's honouring of an existing record are not gated. The chart sets it to
  `"false"` (`app.environment.GOOGLE_ADS_AD_STATUS_ENABLED.value`).
- `GOOGLE_ADS_AD_GROUP_STATUS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to pausing or resuming ONE ad group of a Google Ads campaign
  (C17, #1111), `POST .../campaigns/{campaign_id}/google-ad-groups/{ad_group_id}/status`
  (`toggle-google-ad-group-status`). A resume passes the campaign resume's
  activation gates (Search keywords, Display and Demand Gen locations). A
  deliberate pause is recorded on the campaign row, and a campaign resume leaves
  that ad group PAUSED. Only the exact value `true` enables the lever; otherwise
  it answers 400 before Google is contacted. The chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_AD_GROUP_STATUS_ENABLED.value`).
- `GOOGLE_ADS_AD_GROUP_ADD_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to adding ONE ad group to a live Google Ads Search campaign
  (C17 step 3, #1116), `POST .../campaigns/{campaign_id}/google-ad-groups`
  (`add-google-ad-group`). The group is created PAUSED with its keywords and 1-3
  responsive search ads, by the campaign create's rules and cascade, and recorded
  on the campaign row as deliberately paused, so it goes live only through
  `toggle-google-ad-group-status`. Only the exact value `true` enables it;
  otherwise it answers 400 before Google is contacted. The chart sets it to
  `"false"` (`app.environment.GOOGLE_ADS_AD_GROUP_ADD_ENABLED.value`).
- `GOOGLE_ADS_LOCATION_UPDATE_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to changing a live Google Ads campaign's locations (C18, #1060):
  `PUT .../campaigns/{campaign_id}/google-locations` (`update-google-locations`)
  reads the current location criteria and sends what to remove and what to
  create in one `campaignCriteria:mutate`. Search, Display, Performance Max and
  Video; Demand Gen is refused (its locations sit on the ad group). A change
  that would leave no location is refused. Only the exact value `true` enables
  it; otherwise the PUT answers 400 before Google is contacted. The GET is not
  gated. With it on, activating a Display campaign created with no location
  reads its live locations and passes on an ENABLED target or radius (#1075).
  The chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_LOCATION_UPDATE_ENABLED.value`).
- `GOOGLE_ADS_ASSET_UPDATE_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to changing a live Google Ads campaign's sitelinks, callouts
  and structured snippets (C19, #1069): `PUT .../campaigns/{campaign_id}/google-campaign-assets`
  (`update-google-campaign-assets`) sets each type sent to its full new list in
  one `googleAds:mutate` (new assets and links first, then the old links'
  removes), under the create path's asset rules. Search and Performance Max take
  all three, Demand Gen sitelinks only. Only the exact value `true` enables it;
  otherwise the PUT answers 400 before Google is contacted. The GET is not
  gated. The chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_ASSET_UPDATE_ENABLED.value`).
- `GOOGLE_ADS_PMAX_SEARCH_THEMES_UPDATE_ENABLED` (default unset, i.e. OFF) —
  opts a deployment IN to changing a live Performance Max asset group's search
  themes (C20, #1076): `PUT .../campaigns/{campaign_id}/google-asset-groups/{asset_group_id}/search-themes`
  (`update-google-search-themes`) reads the group's current themes and sends
  what to remove and what to create in one `assetGroupSignals:mutate`. The
  create's theme rules apply, including at most 50 per asset group. Only the
  exact value `true` enables it; otherwise the PUT answers 400 before Google is
  contacted. The GET (`get-google-search-themes`) is not gated. The chart sets
  it to `"false"`
  (`app.environment.GOOGLE_ADS_PMAX_SEARCH_THEMES_UPDATE_ENABLED.value`).
- `GOOGLE_ADS_AD_SCHEDULE_UPDATE_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to changing a live Google Ads campaign's ad schedule (C18,
  #1079): `PUT .../campaigns/{campaign_id}/google-ad-schedules`
  (`update-google-ad-schedules`) reads the current AD_SCHEDULE criteria and
  sends the removes, bid modifier updates and creates in one
  `campaignCriteria:mutate`, under the create path's ad schedule rules. Search,
  Display, Performance Max and Demand Gen (no bid modifier). Only the exact
  value `true` enables it; otherwise the PUT answers 400 before Google is
  contacted. The GET is not gated. The chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_AD_SCHEDULE_UPDATE_ENABLED.value`).
- `GOOGLE_ADS_AD_TEXT_UPDATE_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to changing one live Google ad's text (C17 step 2, #1101):
  `PUT .../campaigns/{campaign_id}/google-ad-groups/{ad_group_id}/ads/{ad_id}/text`
  (`update-google-ad-text`) changes a responsive search, responsive display or
  Demand Gen image ad's headlines, descriptions, long headline, business name
  or display paths in place, in one `ads:mutate` whose mask names only the
  changed fields. Only the exact value `true` enables it; otherwise the PUT
  answers 400 before Google is contacted. The GET (`get-google-ad-text`) is not
  gated. The chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_AD_TEXT_UPDATE_ENABLED.value`).
- `GOOGLE_ADS_RECOMMENDATIONS_APPLY_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to applying or dismissing one Google recommendation on a live
  campaign this service created (C30 part 2, #1098):
  `POST .../campaigns/{campaign_id}/recommendations/changes`
  (`change-google-recommendation`). Apply is allowed for KEYWORD
  recommendations only, needs `GOOGLE_ADS_KEYWORD_ADD_ENABLED` too, and sends no
  bid; every budget and bidding type is refused. Any type may be dismissed. Only
  the exact value `true` enables it; otherwise the POST answers 400 before Google
  is contacted. The read is not gated. The chart sets it to `"false"`
  (`app.environment.GOOGLE_ADS_RECOMMENDATIONS_APPLY_ENABLED.value`).
- `LINKEDIN_ADS_LEAD_FORM_CREATE_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the LinkedIn Lead Gen Form create
  `POST /projects/{project_id}/linkedin-ads/lead-form-drafts` (#1067; LinkedIn
  `POST /rest/leadForms`, `rw_ads`): a DRAFT form on the ad account a LinkedIn
  create uses, whose id then goes into `linkedInConfig.leadGenForm`. A privacy
  policy link is required and every field is checked against LinkedIn's
  documented limits before anything is sent. Gated on `global_marketing_ops`
  at the gateway (`marketing-ops-write-api`) and in the service. Only the exact
  value `true` enables it; anything else answers 400 before the body is read.
  Not yet exercised live. The chart sets it to `"false"`.
- `LINKEDIN_ADS_CONVERSION_CREATE_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the LinkedIn conversion rule create
  `POST /projects/{project_id}/linkedin-ads/conversion-rules` (#1073; LinkedIn
  `POST /rest/conversions`): an Insight Tag conversion rule on the ad account a
  LinkedIn create uses, whose id then goes into `linkedInConfig.conversions`.
  The type, attribution type, windows (1, 7 or 30 days), value (against
  `value_type` and the account's currency) and URL rules are checked before
  anything is sent. Gated on `global_marketing_ops` at the gateway
  (`marketing-ops-write-api`) and in the service. Only the exact value `true`
  enables it; anything else answers 400 before the body is read. Verify the
  token's scope first (#1073); not yet exercised live. The chart sets it to
  `"false"`.
- `LINKEDIN_ADS_LEAD_GEN_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to LinkedIn Lead Gen Form campaigns (#664): `linkedInConfig.objective`
  `"lead_generation"` with `linkedInConfig.leadGenForm` (and the optional
  `linkedInConfig.leadGenCallToAction`), and the form picker
  `GET /projects/{project_id}/linkedin-ads/lead-forms`. Only the exact value
  `true` enables them; anything else fails closed: a create naming any of them
  is refused with a 400 before a job exists, and the picker answers 400. The
  chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_LEAD_GEN_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once the paused probe passes.
- `LINKEDIN_ADS_CAMPAIGN_GROUP_SELECTION_ENABLED` (default unset, i.e. OFF) —
  opts a deployment IN to `linkedInConfig.campaignGroupId` (#1066), an
  existing campaign group of the ad account the campaign is created in instead
  of the event's own, and the picker
  `GET /projects/{project_id}/linkedin-ads/campaign-groups`. Only the exact
  value `true` enables them; anything else fails closed: a create naming a
  group is refused with a 400 before a job exists, and the picker answers 400.
  The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_CAMPAIGN_GROUP_SELECTION_ENABLED.value`).
- `LINKEDIN_ADS_CAROUSEL_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `linkedInConfig.format: "carousel"` (#665), a LinkedIn
  CAROUSEL campaign whose one creative is a carousel dark post built from
  `linkedInConfig.carouselCards` (2 to 10 stored images of the brief, each
  with a headline and an optional destination) and
  `linkedInConfig.carouselIntroText`. Only the exact value `true` enables it;
  anything else fails closed, and a create naming it is refused with a 400
  before a job exists. The default single-image create is unaffected. The
  chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_CAROUSEL_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once the paused probe passes.
- `LINKEDIN_ADS_DOCUMENT_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `linkedInConfig.format: "document"` (#665), a LinkedIn
  document ad whose one creative is a dark post carrying a stored PDF
  (`linkedInConfig.documentAssetId`, uploaded with content_type
  `application/pdf`) sent through LinkedIn's Documents API. The campaign is
  ENGAGEMENT by default, or LEAD_GENERATION with `objective:
  "lead_generation"` and a Lead Gen Form (a gated document); Website Visits and
  Website Conversions are refused. Only the exact value `true` enables it;
  anything else fails closed, and a create naming it is refused with a 400
  before a job exists. The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_DOCUMENT_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once the paused probe passes.
- `LINKEDIN_ADS_GATED_DOCUMENT_CTA_ENABLED` (default unset, i.e. OFF) — sends
  `UNLOCK_FULL_DOCUMENT` as a gated document's Lead Gen button (#886), in
  place of `linkedInConfig.leadGenCallToAction` (REGISTER by default).
  LinkedIn's Document Ads guide names "Unlock full document" as the CTA of a
  Lead Gen document campaign, and a gated document create sent with REGISTER
  was refused with a 400 after its campaign was created. Only the exact value
  `true` enables it. The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_GATED_DOCUMENT_CTA_ENABLED.value`).
- `LINKEDIN_ADS_TARGET_COST_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `linkedInConfig.bidding.targetAmount` (#674): automatic
  bidding with a target, sent as the campaign's `unitCost` (USD, whole
  cents) beside `MAX_CLICK` or `MAX_CONVERSION` with `costType` `CPM`. Only
  the exact value `true` enables it; anything else fails closed, and a
  create naming `targetAmount` is refused with a 400 before a job exists.
  The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_TARGET_COST_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once a paused live probe passes.
- `LINKEDIN_ADS_MONITOR_CREATIVES_ENABLED` (default unset, i.e. OFF) — opts
  a deployment IN to the LinkedIn account monitor's creative counts (#693):
  a read-only creatives finder walk over the account's ACTIVE campaigns (50
  per call, at most 20 calls per read) that raises the HIGH "No ad
  creatives" action item for an ACTIVE campaign holding none. A count that
  cannot be read is unknown and raises nothing, and the monitor never fails
  on it. Only the exact value `true` enables it; off, the monitor makes no
  creatives call. The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_MONITOR_CREATIVES_ENABLED.value`); enable
  it per-environment in the ArgoCD overlay once one live monitor read passes.
- `LINKEDIN_ADS_REACH_ENABLED` (default unset, i.e. OFF) — opts a deployment
  IN to LinkedIn reach and frequency (#931): one more read-only Ad Analytics
  call (`approximateMemberReach`) on the account monitor and on the
  per-creative read, after the main read succeeds. Frequency is impressions /
  reach. A window over LinkedIn's 92-day reach limit is not asked for, and a
  failed or untrusted answer leaves reach and frequency absent without failing
  the read. Only the exact value `true` enables it. The chart sets it to
  `"false"` (`app.environment.LINKEDIN_ADS_REACH_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once one live read passes.
- `LINKEDIN_ADS_MEMBER_METRICS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to LinkedIn member-profile follows and clicks (#1008): one more
  read-only Ad Analytics call (`memberFollows`, `memberProfileClicks`;
  202610, Thought Leader Ads only) on the account monitor and on the
  per-creative read, after the main read succeeds. Its own call, so a field
  LinkedIn rejects cannot fail the monitor read; a failed or untrusted answer
  leaves both counts absent, never 0. Each enabled side read (this one, reach)
  can add up to its own 5 s wait. Only the exact value `true` enables it.
  The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_MEMBER_METRICS_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once one live read passes.
- `LINKEDIN_ADS_AUDIENCE_VALUE_NAMES_ENABLED` (default unset, i.e. OFF) —
  opts a deployment IN to naming the LinkedIn audience read's industry and
  country values (#887): after the read succeeds, one read-only
  `adTargetingEntities?q=urns` call per 50 uncached URNs (sent once, 3 s cap;
  names cached 6 hours per process, an unnamed URN 30 minutes) fills each
  bucket's `value_name`. A failed lookup leaves `value_name` absent and never
  fails the read. Only the exact value `true` enables it; off, the read makes
  no extra call. The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_AUDIENCE_VALUE_NAMES_ENABLED.value`); enable
  it per-environment in the ArgoCD overlay once one live audience read shows
  the names.
- `LINKEDIN_ADS_AUDIENCE_FORECAST_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the LinkedIn audience forecast (#985):
  `POST /projects/{id}/linkedin-ads/audience-forecast` checks the targeting a
  create would send by the create's own pre-flight, then makes one read-only
  `audienceCounts` call (with the create's en_US interface locale). Under 300 members is answered `below_minimum`, never
  0. Off, the endpoint answers 400 before any credential is resolved. Only the
  exact value `true` enables it. The chart sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_AUDIENCE_FORECAST_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once one live forecast passes.
- `LINKEDIN_ADS_SUGGESTED_BID_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the forecast's `bid_pricing` (#1005): the bidding is checked
  by the create's own rules, then one read-only `adBudgetPricing` call on the
  create's ad account answers the suggested bid, bid limits and daily budget
  limits. Off, a forecast naming `bid_pricing` answers 400 before any
  credential is resolved. Only the exact value `true` enables it. The chart
  sets it to `"false"`
  (`app.environment.LINKEDIN_ADS_SUGGESTED_BID_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once one live read passes.
- `REDDIT_MONITOR_AD_REVIEW_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the Reddit account monitor's ad review read (#858): one
  read-only `GET /ad_accounts/{id}/ads?effective_status=REJECTED,PENDING_APPROVAL`
  per monitor read (every page, capped like the campaign list), reported per
  campaign as `ads_rejected`, `ads_pending_review` and `ad_rejection_reasons`,
  with a HIGH action item for an ACTIVE campaign whose ads were rejected. A
  read that fails leaves the fields absent and the monitor never fails on it.
  Only the exact value `true` enables it; off, the monitor makes no ad list
  call. The chart sets it to `"false"`; enable it per environment in the
  ArgoCD overlay once one live monitor read passes.
- `META_MONITOR_AD_REVIEW_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to the Meta account monitor's ad review read (Meta brief E4):
  one read-only `GET /act_{id}/ads?effective_status=["DISAPPROVED","PENDING_REVIEW","WITH_ISSUES"]`
  per monitor read (every page, at most 20 of 500), reported per campaign as
  `ads_rejected`, `ads_pending_review`, `ad_rejection_reasons`,
  `ads_with_issues` and `ad_issue_summaries`, with a HIGH action item for an
  ACTIVE campaign with disapproved ads and MED ones for ads in review or with
  issues. A read that fails leaves the fields absent and the monitor never
  fails on it. Only the exact value `true` enables it; off, the monitor makes
  no ad list call. The chart sets it to `"false"`; enable it per environment
  in the ArgoCD overlay once one live monitor read passes.
- `META_MONITOR_CONVERSIONS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `conversions` on the Meta account monitor (#1183): one
  read-only `GET /act_{id}/adsets` for the result each campaign is optimized
  for (a pixel event, a custom conversion or an Instant Form lead) and one
  campaign-level Insights `actions` read that counts it over the same days as
  the spend. A campaign with no single countable result, or a read that fails,
  leaves the field absent and the monitor never fails on it. Only the exact
  value `true` enables it. The chart sets it to `"false"`; enable it per
  environment in the ArgoCD overlay once one live monitor read matches Ads
  Manager.
- `SURVEY_SEQUENCE_WORKFLOW_ID` (default unset) — the HubSpot workflow
  `POST /projects/{project_id}/send-workflows` copies when a request
  names no `source_workflow_url`. Unset or empty selects the in-code
  default `1841232183`, the LF Research survey-promo workflow, which
  exists only in the LF portal. The chart sets it to `""`.
- `MICROSOFT_METRICS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to Microsoft Advertising (Bing Ads) metrics reads.
  Only the exact value `true` enables them; unset or any other value
  (including `TRUE` or a typo) fails closed, and
  `GET .../campaigns/{campaign_id}/metrics` answers 400 "not
  supported for this campaign's platform" for a Microsoft campaign.
  Off by default because the v13 Reporting contract was implemented
  from Microsoft's published documentation and has NOT been exercised
  against a live Microsoft Advertising account. Microsoft's pipeline
  is also unlike every other platform's — an asynchronous
  submit/poll/download returning a zipped CSV rather than one JSON
  GET — so there is more surface to be wrong about. The chart sets it
  to `"false"` (`charts/lfx-v2-campaign-service/values.yaml`); flip it
  only after the contract is verified against a live Microsoft ad
  account.
- `MICROSOFT_AD_COPY_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to `microsoftConfig.headlines`, `descriptions`, `path1`
  and `path2` (#563), the caller copy of the responsive search ad sent
  instead of the auto-composed copy. Only the exact value `true` enables
  them; anything else fails closed, and a create naming any of them is
  refused with a 400 before any job exists. It names no account
  resource; it keeps a shape no live create has sent off the shared ad
  account. The chart sets it to `"false"`
  (`app.environment.MICROSOFT_AD_COPY_ENABLED.value`); enable it
  per-environment in the ArgoCD overlay once a live create confirms it.

- `MICROSOFT_CREATE_NEGATIVE_KEYWORDS_ENABLED` (default unset, i.e.
  OFF) — opts a deployment IN to `microsoftConfig.negativeKeywords`
  (#563), campaign-level negative keywords attached right after a
  Microsoft Advertising campaign is created, through the same
  `AddNegativeKeywordsToEntities` call the `add-negative-keywords`
  lever makes. Only the exact value `true` enables it; anything else
  fails closed, and a create naming a non-empty list is refused with a
  400 before any job exists. It names no account resource; it keeps a
  create-path call no live create has made off the shared ad account.
  The chart sets it to `"false"`
  (`app.environment.MICROSOFT_CREATE_NEGATIVE_KEYWORDS_ENABLED.value`);
  enable it per-environment in the ArgoCD overlay once a live create
  confirms it.

- `TWITTER_METRICS_ENABLED` (default unset, i.e. OFF) — opts a
  deployment IN to BOTH X (Twitter) Ads features built on X's
  asynchronous stats-jobs API: the account monitor
  (`GET /projects/{project_id}/connection-twitter-ads/account-monitor`)
  and the audience read (`GET /projects/{project_id}/twitter-ads/audience`).
  Only the exact value `true` enables them; unset or any other value
  fails closed and both endpoints answer 400 "not supported". Off by
  default because the stats-jobs contract (active_entities, job create,
  job status, a downloaded gzip results file, segmentation) was
  implemented from X's published documentation and has NOT been
  exercised against a live X Ads account. X's per-campaign metrics read
  (a synchronous endpoint) is unaffected. Any replica
  count works: the audience read's per-account budget of outstanding
  stats jobs (12 of X's 100) is kept in a Postgres ledger every replica
  shares (`x_stats_job_slots`), so any pod serves the read, and it fails
  closed (503) when Postgres cannot be asked. The account monitor's jobs
  are bounded by its saved report in Postgres (one pending report per
  project, account and window) and collected on any pod. The chart sets
  it to `"false"` (`charts/lfx-v2-campaign-service/values.yaml`); flip
  it only after the contract is verified against a live X ad account.

- `LFX_FORCE_SYSTEM_ADS_ACCOUNT` (default unset, i.e. OFF) — makes the
  LF-owned system account (`system:linuxfoundation`) the PRIMARY
  credential source when a paid-ads campaign is CREATED, so every new
  campaign authenticates as the marketing-ops account regardless of any
  per-project connection (the system row is otherwise only a fallback
  for projects that have connected no account of their own). Only the
  exact value `true` enables it; unset or any other value (including
  `TRUE` or a typo) leaves the default resolution.

  It governs **creation and account discovery only**. Pausing, resuming
  and reading metrics for a campaign that ALREADY EXISTS keep using the
  account it was created under, so campaigns created before the flag was
  turned on stay controllable while it is on — forcing them onto the
  system account would trip each adapter's account-provenance guard and
  leave a live, spending campaign the service cannot pause.

  While it is on, an ad account id cannot be SAVED onto a project's
  connection (400); discovery is resolving the LF credential, so the ids
  it returns are LF-owned and persisting one would outlive the flag.
  Clearing a selection stays allowed, as is re-sending the id already
  stored — the guard refuses a CHANGED id, not a present one. This is
  what keeps the rollout reversible by flipping the flag back.

  One consequence to plan around: `linkedin-ads` and `reddit-ads`
  declare `account_id` as REQUIRED on their create payloads, so a create
  body cannot omit it and those two providers cannot be connected at all
  while the flag is on. `google-ads`, `meta-ads`, `twitter-ads` (as of
  LFXV2-3319) and `microsoft-ads` (as of issue #181) are
  credentials-first and can still be created. (X's `funding_instrument_id` is still
  required; credentials-first defers the ACCOUNT choice only.) The
  per-endpoint status contract is in
  [`docs/api-catalog.md`](docs/api-catalog.md) under Platform
  Connections.

  HubSpot/email is never forced (the path gates on the paid-ads channel
  kind). A missing or unusable system row fails the dispatch closed
  rather than falling through to the project connection; a MISSING one is
  reported as an operator-owned configuration fault (500), not as "connect
  your project" (404). It shares the exact-match
  `true` parse with `REDDIT_METRICS_ENABLED` but not its lifecycle: this
  flag is read ONCE, when the credentials source is constructed, so
  changing it requires a restart, whereas `REDDIT_METRICS_ENABLED` is
  re-read from the environment on every metrics read. Enable
  per-environment via the ArgoCD overlay. See
  `specs/006-force-system-ads-account`.
- `STRICT_JSON_DUPLICATE_KEYS_ENABLED` (default unset, i.e. OFF) — the
  briefs, audiences and audience-builder routes walk each JSON request body
  for a key that one object declares twice (cs#850), which `encoding/json`
  would silently resolve to the last value. Off, such a body is decoded as
  before and logged once (warning `request body repeats a JSON key`, with
  `route`, `duplicate_key_paths`, `refused`, `user_agent` (first 200
  bytes) and, once authenticated, `principal_kind` (`system` for a
  client-credentials principal, else `user`); never a value or the
  principal itself). Exactly `true` refuses it with a
  `decode_payload` 400 naming the first repeated key's path. Read per
  request. The chart sets it to `"false"`
  (`app.environment.STRICT_JSON_DUPLICATE_KEYS_ENABLED.value`) for one
  release of logs before it is turned on.

### Snowflake (optional, audience building)

Read-only warehouse access, used ONLY to resolve an event's past editions when
building an audience (LFXV2-2774). These are OPTIONAL as a GROUP: unless
`SNOWFLAKE_ACCOUNT`, `SNOWFLAKE_USER` and `SNOWFLAKE_PRIVATE_KEY` are ALL set,
the warehouse is treated as unconfigured and audience building still works —
it produces a country-only audience and records the narrower scope in the
audience's inclusion summary. A partial or unusable configuration degrades the
same way rather than failing startup, because past editions ENRICH an audience
rather than making it correct.

- `SNOWFLAKE_ACCOUNT` — account identifier
- `SNOWFLAKE_USER` — user for key-pair auth
- `SNOWFLAKE_PRIVATE_KEY` — PEM private key for key-pair auth
- `SNOWFLAKE_WAREHOUSE` — optional warehouse; the account default is used when
  omitted
- `SNOWFLAKE_ROLE` — optional role; the user's default is used when omitted

### LLM / email copy (optional, `AI_*`)

The LF **LiteLLM proxy**, used ONLY to generate email copy — subject, preheader,
body and CTA — via the POST `/projects/{id}/briefs/{id}/email-copy` endpoint
(LFXV2-2775). Optional as a GROUP: unless BOTH `AI_PROXY_URL` and `AI_API_KEY`
are set, the endpoint returns 503 (service unavailable). The pod starts successfully
with or without these values configured.

- `AI_PROXY_URL` — LiteLLM proxy base URL; `/chat/completions` is appended
- `AI_API_KEY` — the **proxy's** key, not a Bedrock or Anthropic credential (the
  proxy holds those), so it cannot be replayed against a model provider directly
- `AI_MODEL` — optional, not a secret; the model id the proxy routes on. Empty
  selects `llm.DefaultModel`.

In-cluster the two secrets come from the same ExternalSecret-managed secret as
the rest; `AI_MODEL` is a plain chart value.

### Signed creative-asset URLs for Reddit (optional, `CREATIVE_ASSET_*`)

Lets a Reddit campaign use an image stored through `upload-creative-asset`
(`redditConfig.imageAssetId`). Reddit only accepts a **public** image URL that it
fetches, so the service serves the stored bytes at a short-lived HMAC-signed URL
(`GET|HEAD /_campaigns/creative-assets/{project}/{brief}/{asset}?exp=…&sig=…`,
anonymous by design) and hands that URL to Reddit (LFXV2-2665). Optional as a
PAIR: with either of the first two unset the feature is OFF — the route returns
404 and a Reddit config naming `imageAssetId` is refused with a 400. A value that
is set but unusable stops the pod at startup — each supplied value is validated even
while the other half is still missing.

- `CREATIVE_ASSET_URL_SIGNING_KEY` — **secret**; standard base64 of at least 32
  random bytes (`openssl rand -base64 32`). In-cluster it comes from
  `creative-asset-url-signing-key` on the ExternalSecret-managed secret.
- `CREATIVE_ASSET_PUBLIC_BASE_URL` — the `https` origin of the public gateway
  Reddit can reach (e.g. `https://lfx-api.<domain>`); no path, query or userinfo.
- `CREATIVE_ASSET_URL_TTL` — optional Go duration, default `10m`, allowed `5m`..`60m`
  (the floor covers the promoted-post request plus Reddit's fetch and clock skew).

See `docs/knowledge/architecture/signed-creative-asset-urls.md` for the security model.

### Upload memory budget (`UPLOAD_MEMORY_BUDGET_BYTES`)

Creative-asset uploads draw on ONE per-pod memory budget: each upload's wire side (body buffer,
base64 string, decoded bytes; charged before the body is read) and its decoded pixel buffer
(charged before the image is decoded) come out of the same budget, so concurrent uploads cannot
exceed it in total.

- `UPLOAD_MEMORY_BUDGET_BYTES` — optional; a byte count or a binary quantity (`256Mi`, `1Gi`).
  Unset (the default), the budget is **40% of the container memory limit** read from the cgroup
  (v2 `memory.max`, else v1 `memory.limit_in_bytes`), or 40% of 512Mi (~205Mi) when no limit is
  readable. It is never below 192Mi, the cost of one maximum-size upload (a smaller value is
  raised and logged). A malformed value stops the service at startup.

The wire side may use the budget only up to its size less 80Mi, which is kept so an upload that
has already been admitted can always get its pixel charge. When the budget is exhausted an upload
waits up to 250ms at each of the two stages (so at most ~500ms), then gets `503` with
`Retry-After: 1`.
The budget's size and current use are exported at `/metrics` as
`campaign_upload_memory_budget_bytes` and `campaign_upload_memory_budget_in_use_bytes`.

### Observability (`OTEL_*`)

OpenTelemetry is opt-in. Exporters default to `none` (no collector
required for local runs).

- `OTEL_SERVICE_NAME` (default `lfx-v2-campaign-service`)
- `OTEL_SERVICE_VERSION` (default: build version)
- `OTEL_EXPORTER_OTLP_PROTOCOL` (default `grpc`) — `grpc` or `http`
- `OTEL_EXPORTER_OTLP_ENDPOINT` — collector endpoint
- `OTEL_EXPORTER_OTLP_INSECURE` (default `false`) — insecure when
  `true`
- `OTEL_TRACES_EXPORTER` (default `none`) — `otlp` or `none`
- `OTEL_METRICS_EXPORTER` (default `none`) — `otlp` or `none`
- `OTEL_LOGS_EXPORTER` (default `none`) — `otlp` or `none`
- `OTEL_PROPAGATORS` (default `tracecontext,baggage`) —
  comma-separated; `jaeger` supported
- `OTEL_TRACES_SAMPLER` (default `parentbased_traceidratio` when
  unset) — sampler type (`always_on`, `always_off`, `traceidratio`,
  `parentbased_*`, …)
- `OTEL_TRACES_SAMPLER_ARG` (default `1.0`) — sampler argument; for
  ratio-based samplers, a value in `[0.0, 1.0]`

### Build and run locally (against lfx-v2-dev)

In **lfx-v2-dev**, Postgres is RDS. The cluster exposes it as an
`ExternalName` Service (`lfx/rds-postgres`). A plain
`kubectl port-forward svc/rds-postgres …` does **not** work
(ExternalName has no endpoints). Use a short-lived jump pod with
`socat`, then port-forward to that pod.

Credentials live in secret
`lfx-v2-campaign-service-secrets` (namespace
`lfx-v2-campaign-service`), keys: `host`, `port`, `username`,
`password`, `dbname`, `engine`.

```sh
# 0) Point kubectl at development (example path; adjust if needed)
export KUBECONFIG="${KUBECONFIG:-$HOME/.kube/lfx-v2-dev}"

# 1) Confirm the secret exists (do not print the password)
kubectl -n lfx-v2-campaign-service get secret \
  lfx-v2-campaign-service-secrets

# 2) Read the RDS hostname from the secret (safe: host only)
RDS_HOST="$(kubectl -n lfx-v2-campaign-service get secret \
  lfx-v2-campaign-service-secrets \
  -o jsonpath='{.data.host}' | base64 -d)"
RDS_PORT="$(kubectl -n lfx-v2-campaign-service get secret \
  lfx-v2-campaign-service-secrets \
  -o jsonpath='{.data.port}' | base64 -d)"
RDS_PORT="${RDS_PORT:-5432}"

# Both must be non-empty before creating the jump pod
if [ -z "$RDS_HOST" ] || [ -z "$RDS_PORT" ]; then
  echo "RDS_HOST/RDS_PORT empty — refuse to create broken tunnel" >&2
  exit 1
fi
echo "tunnel target ${RDS_HOST}:${RDS_PORT}"

# 3) Start a jump pod that listens on 5432 and dials RDS.
#    Do NOT use --command (replaces the socat entrypoint →
#    "tcp-listen:…: executable file not found").
#    Do NOT use -it (Gatekeeper blocks interactive TTYs).
#    Do NOT use --rm until you are done (you need the pod alive
#    for port-forward).
#    Delete any prior failed pod first if needed:
#      kubectl -n lfx-v2-campaign-service delete pod pg-tunnel \
#        --ignore-not-found
kubectl -n lfx-v2-campaign-service delete pod pg-tunnel \
  --ignore-not-found
kubectl -n lfx-v2-campaign-service run pg-tunnel \
  --restart=Never --image=alpine/socat -- \
  tcp-listen:5432,fork,reuseaddr \
  "tcp-connect:${RDS_HOST}:${RDS_PORT}"

kubectl -n lfx-v2-campaign-service wait --for=condition=Ready \
  pod/pg-tunnel --timeout=60s

# Confirm args include the real host (not tcp-connect::)
kubectl -n lfx-v2-campaign-service get pod pg-tunnel \
  -o jsonpath='{.spec.containers[0].args}{"\n"}'
```

In a **second** terminal (leave this running — stopping it causes
`connection refused` on `/readyz`):

```sh
export KUBECONFIG="${KUBECONFIG:-$HOME/.kube/lfx-v2-dev}"

# 4) Forward laptop:5432 -> jump pod:5432
kubectl -n lfx-v2-campaign-service port-forward \
  pod/pg-tunnel 5432:5432
# Expect:
#   Forwarding from 127.0.0.1:5432 -> 5432
# Later, when the service pings, you may also see:
#   Handling connection for 5432
```

In a **third** terminal — build, load creds, run:

```sh
export KUBECONFIG="${KUBECONFIG:-$HOME/.kube/lfx-v2-dev}"

# Always use the tunnel endpoint on the laptop, not the RDS FQDN.
# If you export PGHOST from the secret's `host` key, readyz will
# time out (laptop cannot reach private RDS directly).
export PGHOST=127.0.0.1
export PGPORT=5432
export PGUSER="$(kubectl -n lfx-v2-campaign-service get secret \
  lfx-v2-campaign-service-secrets \
  -o jsonpath='{.data.username}' | base64 -d)"
export PGPASSWORD="$(kubectl -n lfx-v2-campaign-service get secret \
  lfx-v2-campaign-service-secrets \
  -o jsonpath='{.data.password}' | base64 -d)"
export PGDATABASE="$(kubectl -n lfx-v2-campaign-service get secret \
  lfx-v2-campaign-service-secrets \
  -o jsonpath='{.data.dbname}' | base64 -d)"
# **Note**: This is a Local-dev sample only (see "Local / test sample key" above).
# NEVER use this in production or shared environments!
export CREDENTIAL_ENCRYPTION_KEY='TEZYLWNhbXBhaWduLWxvY2FsLWRldi1hZXMtMjU2ISE='


# Sanity-check before starting (must be 127.0.0.1, not the RDS FQDN)
echo "PGHOST=$PGHOST PGPORT=$PGPORT PGDATABASE=$PGDATABASE"
# optional: confirm the tunnel accepts TCP
nc -z 127.0.0.1 5432 && echo "tunnel port open"

make build
make run
# On startup, the log line "dependency container initialized" must
# show database=127.0.0.1:5432/<dbname> — if it shows the RDS
# hostname, stop and fix PGHOST.
```

Smoke-check readiness (expects `200` / `OK` while the tunnel is up):

```sh
curl -sS -w "\nHTTP %{http_code}\n" http://127.0.0.1:8080/readyz
# expect body OK and HTTP 200

curl -sS -w "\nHTTP %{http_code}\n" http://127.0.0.1:8080/livez
# expect body OK and HTTP 200 (even if readyz would be 503)
```

Cleanup: stop the port-forward (Ctrl-C), then delete the jump pod:

```sh
kubectl -n lfx-v2-campaign-service delete pod pg-tunnel \
  --ignore-not-found
```

#### Troubleshooting

- **`tcp-listen:…: executable file not found`** — used `--command`.
  Recreate with `run … -- args` (no `--command`).
- **Gatekeeper TTY warning / blocked** — used `-it`. Omit `-it`.
- **Pod args show `tcp-connect::`** — `RDS_HOST`/`RDS_PORT` were
  empty at create. Re-export from secret, delete pod, recreate.
- **Startup log shows RDS FQDN as database** — `PGHOST` was taken
  from secret `host`. Use `export PGHOST=127.0.0.1` and restart.
- **`connection refused` on 127.0.0.1:5432** — port-forward not
  running. Restart Terminal 2.
- **`context deadline exceeded` with `PGHOST=127.0.0.1`** — jump
  pod dialing wrong/empty target, or tunnel stalled. Check pod
  args; recreate tunnel.

#### Alternatives

- **VPN / direct RDS access** — if your laptop can reach the RDS
  FQDN, skip the jump pod; set `PGHOST`/`PGPORT` from the secret
  `host`/`port` keys and `make run`.
- **Local Docker / Homebrew Postgres** — no tunnel; use
  `PGHOST=127.0.0.1` with local credentials.
- **CloudNativePG ClusterIP Service** — `kubectl port-forward
  svc/<cnpg-rw-service> 5432:5432` works without a jump pod.

See also `specs/002-db-conn-check/quickstart.md` for readiness /
liveness validation scenarios.

### Run in a local Kubernetes cluster

Prefer `make run` (above) for day-to-day Go iteration. To exercise the
Helm chart — probes, secret refs, and env wiring — build an image and
install with the local values override.

`make helm-install-local` installs into namespace `lfx` (see
`HELM_NAMESPACE` in the Makefile). The chart still requires secret
`lfx-v2-campaign-service-secrets` (keys: `host`, `port`, `username`,
`password`, `dbname`) in that same namespace for the required `PG*`
env refs. Without it the pod stays in `CreateContainerConfigError`.

Pick one of these before installing. Set `HELM_NAMESPACE` once and
pass it to the final `make helm-install-local` (Makefile assigns
`HELM_NAMESPACE=lfx` with `=`, so an env prefix does not override).

```sh
# Default local release namespace (Option A / C)
HELM_NS=lfx

# Option A — copy the secret from lfx-v2-dev into a local cluster.
# Use distinct source and destination contexts (adjust names to match
# `kubectl config get-contexts`). Rebuild a clean Secret so server-
# managed fields (uid, resourceVersion, …) are not re-applied.
SRC_CONTEXT="${SRC_CONTEXT:-lfx-v2-dev}"
DST_CONTEXT="${DST_CONTEXT:-kind-kind}"

kubectl --context="$SRC_CONTEXT" get secret \
  lfx-v2-campaign-service-secrets \
  -n lfx-v2-campaign-service -o json \
  | jq '{
      apiVersion: .apiVersion,
      kind: .kind,
      type: .type,
      metadata: { name: .metadata.name, namespace: "lfx" },
      data: .data
    }' \
  | kubectl --context="$DST_CONTEXT" apply -f -

# Option B — install into the namespace that already has the secret
HELM_NS=lfx-v2-campaign-service

# Option C — point PG* at a local database in values.local.yaml
# (override PGHOST/PGPORT/PGUSER/PGPASSWORD/PGDATABASE with `value:`
#  entries instead of secretKeyRef; see values.yaml for the keys)
```

Then:

```sh
# 1) Copy the example override (gitignored once renamed)
cp charts/lfx-v2-campaign-service/values.local.example.yaml \
   charts/lfx-v2-campaign-service/values.local.yaml
# Edit values.local.yaml as needed (encryption key sample is included).

# 2) Build the image (pullPolicy: Never in the local values file)
make docker-build

# 3) Load the image into your local cluster if needed (kind example):
#    kind load docker-image \
#      ghcr.io/linuxfoundation/lfx-v2-campaign-service/campaign-service:latest

# 4) Install / upgrade the chart (uses HELM_NS from above)
make helm-install-local HELM_NAMESPACE="$HELM_NS"
```

`values.local.example.yaml` documents the copy path and
`make helm-install-local` target. Uninstall with `make helm-uninstall`.

## Development

Common workflow targets (see the `Makefile` for the full list):

```sh
make all           # clean → apigen → fmt → lint → test → build
make clean         # remove bin/ and coverage.out
make apigen        # generate API code from design/ (required before first build)
make fmt           # format Go code (gofmt + simplify)
make check-fmt     # verify formatting (used in CI)
make lint          # run golangci-lint
make test          # run tests with race detector and coverage
make build         # build a local binary
make build-release # build a static release binary for Linux
make run           # build and run locally (needs PG* env; see above)
```

### Verifying a gated metrics read (`cmd/verify-metrics`)

Before flipping `REDDIT_METRICS_ENABLED`, `MICROSOFT_METRICS_ENABLED` or
`TWITTER_METRICS_ENABLED`, run the gated read against a live account with the
same database and key settings as `make run`:

```sh
go run ./cmd/verify-metrics -provider reddit-ads -project <slug|lf-system> \
  -campaign <platform campaign id> -window last_7_days [-raw]
```

It resolves the connection and calls the dispatcher's `ReadMetrics` exactly as
the service does, forces the flag on in its own process only, is read-only
(read-only DB session; non-read upstream requests refused before sending) and
redacts every secret. `google-ads` is refused. See
[docs/knowledge/code/cmd-verify-metrics.md](docs/knowledge/code/cmd-verify-metrics.md).

### Campaign MCP server (stdio, `cmd/campaign-mcp`)

`campaign-mcp` serves the audience-builder and brief endpoints as MCP tools over
stdio for one operator's MCP client (Claude Code, Claude Desktop, ...). It is a
plain HTTP client of the service with the operator's own LFX bearer token: no
HubSpot credential, no database, and neither Heimdall nor OpenFGA is bypassed.

```sh
make build-mcp                      # bin/campaign-mcp
make smoke-mcp                      # protocol smoke test, no service needed
CAMPAIGN_MCP_API_URL=https://<lfx api gateway> \
CAMPAIGN_MCP_LFX_TOKEN="$(lfx auth token)" ./bin/campaign-mcp
CAMPAIGN_MCP_API_URL=http://localhost:8080 CAMPAIGN_MCP_LFX_TOKEN=local ./bin/campaign-mcp   # local service with JWT_AUTH_DISABLED_MOCK_LOCAL_PRINCIPAL
```

| Variable / flag | Meaning |
| --- | --- |
| `CAMPAIGN_MCP_API_URL` / `-api_url` | Service origin, scheme and host only. Required. |
| `CAMPAIGN_MCP_LFX_TOKEN` / `-lfx_token` | The caller's LFX bearer token. Required; the variable wins over the flag (a flag shows in process listings). An expired JWT is refused at startup. |
| `CAMPAIGN_MCP_TOOLS` / `-tools` | Comma-separated allowlist; default every tool. An unknown name refuses to start. |
| `CAMPAIGN_MCP_TIMEOUT` / `-timeout` | A ceiling on every request (default and maximum `150s`, the longest per-tool deadline). It can shorten the per-tool deadlines, never lengthen them. |
| `CAMPAIGN_MCP_DEBUG` / `-debug` | DEBUG logging, including the SDK's session events. Logs are JSON on stderr. |

Tools (all read-only except the last): `list_upcoming_events`,
`list_audience_lists`, `discover_audience_lists`, `get_audience_suppressions`,
`get_event_registrants`, `describe_audience_lists`, `preview_audience_count`,
`find_brief`, and **`attach_audience_lists`**, which records lists as a brief's
audience and can create the project's standing suppression list and an
edition's current-registrants list in the real HubSpot portal. It makes no
request unless `confirm` is `true`; the default is a dry run to show the
operator first.

Email-configuration tools (natural-language email): `read_email_guidance` (the
procedure the model follows; read it first), `generate_email_copy`,
`get_email_configuration` (read-only), `resolve_email_configuration` and `validate_email_configuration` (write only the
brief's configuration row), **`approve_email_configuration`** (refused without
`confirm: true`, which the guidance allows only on the operator's explicit yes)
and **`stage_email_draft`** (creates a HubSpot DRAFT and may create the same
standing lists as an attach). Nothing sends or schedules an email: the schedule
is recorded only, and a human sends the draft in HubSpot. See
[docs/knowledge/architecture/email-configuration.md](docs/knowledge/architecture/email-configuration.md).

Claude Code configuration (`.mcp.json` in the project you work from, or
`claude mcp add`); leave `CAMPAIGN_MCP_TOOLS` out to include the write tools:

```json
{
  "mcpServers": {
    "campaign": {
      "command": "/path/to/lfx-v2-campaign-service/bin/campaign-mcp",
      "env": {
        "CAMPAIGN_MCP_API_URL": "https://<lfx api gateway>",
        "CAMPAIGN_MCP_LFX_TOKEN": "<lfx auth token>",
        "CAMPAIGN_MCP_TOOLS": "list_upcoming_events,list_audience_lists,discover_audience_lists,get_audience_suppressions,get_event_registrants,describe_audience_lists,preview_audience_count,find_brief"
      }
    }
  }
}
```

Pass the project **slug** as `project_id`: the standing suppression list is named
from the exact string, and a UUID can answer 503 when the HubSpot connection is
keyed on the slug. An HTTP (Streamable) mode with its own token exchange and
Helm resources is a follow-up; see
[docs/knowledge/code/cmd-campaign-mcp.md](docs/knowledge/code/cmd-campaign-mcp.md).

### MegaLinter (local)

CI runs MegaLinter on pull requests and merge-queue entries
(`.github/workflows/mega-linter.yaml`, Go flavor `v10.2.0`). Config lives in
`.mega-linter.yml`. To reproduce
locally with Docker or OrbStack:

```sh
docker pull ghcr.io/oxsecurity/megalinter-go:v10.2.0
docker run --rm \
  -e DEFAULT_WORKSPACE=/tmp/lint \
  -e GOTOOLCHAIN=auto \
  -e MEGALINTER_CONFIG=.mega-linter.yml \
  -v "$PWD:/tmp/lint:rw" \
  ghcr.io/oxsecurity/megalinter-go:v10.2.0
```

Reports are written under `megalinter-reports/` (gitignored). The first
pull is large; a full run often takes several minutes.

For a faster secrets-only check matching the CI betterleaks step, which
reads the gitleaks-format config:

```sh
betterleaks dir -c .gitleaks.toml --redact \
  --report-format=template --report-template=.betterleaks-report.tmpl --report-path=- .
```

Note: if this checkout is a git worktree, the containerized `git_diff`
linter may fail because the worktree `.git` path is not visible inside
the container. That does not affect GitHub Actions (normal
`actions/checkout`).

## Knowledge Base (OKF)

`docs/knowledge/` is an [Open Knowledge Format (OKF)](https://github.com/GoogleCloudPlatform/knowledge-catalog/tree/main/okf)
bundle — plain markdown with YAML frontmatter — that gives humans and AI
agents a structured map of this repo's architecture, Kubernetes resources,
Go packages, and feature specs. Start at
[`docs/knowledge/index.md`](docs/knowledge/index.md).

**When to update it:** after merging a feature PR, changing an API
endpoint, adding or modifying a Helm resource, or changing a package's
responsibility.

**How to update it:**

1. Edit the relevant existing concept file under `docs/knowledge/**`, or add
   a new one with OKF frontmatter (`type`, `title`, `description`) if no
   existing concept covers the change. Do **not** regenerate with
   `go run ./cmd/okfgen` — that tool bootstraps new subtrees and will
   overwrite hand-edited concept files.
2. Add or update the concept's `* [Title](url) - description` bullet in the
   relevant `index.md`.
3. Add a new file `docs/knowledge/log/YYYY-MM-DD-<slug>.md` (slug = ticket +
   short description), with a first H1 dated to match the filename followed
   by `**Update** — <what changed and why>.` One file per entry — this keeps
   concurrent PRs from ever editing the same log file.

**Validate before pushing:**

```sh
go run ./cmd/okfvalidate ./docs/knowledge
```

This is the same check `.github/workflows/validate-okf.yml` runs in CI.

Agents are expected to do this bookkeeping automatically (see `CLAUDE.md`);
developers making manual changes should follow the same convention.
