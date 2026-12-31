---
type: "Kubernetes Resource"
title: "Deployment"
description: "Helm Deployment for the campaign service, including PG*, CREDENTIAL_ENCRYPTION_KEY, SNOWFLAKE_* and the AI_PROXY_URL / AI_API_KEY credentials from lfx-v2-campaign-service-secrets, plus plain non-secret values such as AI_MODEL."
resource: "charts/lfx-v2-campaign-service/templates/deployment.yaml"
---

# Deployment

Kubernetes Deployment manifest for the campaign service, defined in the Helm
chart. Application env vars come from `values.yaml` `app.environment`,
including `PGHOST` / `PGPORT` / `PGUSER` / `PGPASSWORD` / `PGDATABASE` /
`PGENGINE` and `CREDENTIAL_ENCRYPTION_KEY` via `secretKeyRef` to
`lfx-v2-campaign-service-secrets` (keys `host`, `port`, `username`,
`password`, `dbname`, `engine`, `credential-encryption-key`). The encryption
key is required whenever a database URL is configured because startup
initializes the AES-GCM encryptor before opening the pool used by `/readyz`.

`SNOWFLAKE_ACCOUNT` / `SNOWFLAKE_USER` / `SNOWFLAKE_PRIVATE_KEY` also come via
`secretKeyRef` to `lfx-v2-campaign-service-secrets` (keys `snowflake-account`,
`snowflake-user`, `snowflake-private-key`), each marked `optional: true` — unlike
the Postgres/encryption vars, an unset Snowflake secret does not block startup:
the warehouse client is a read-only enrichment for the email channel's
past-editions audience lookup (`internal/platform/snowflake`), and its absence
just narrows a built audience to country-only rather than failing the pod.
`SNOWFLAKE_WAREHOUSE` / `SNOWFLAKE_ROLE` are plain (non-secret) values, empty by
default so a cluster with no override uses the account's default.

`AI_PROXY_URL` / `AI_API_KEY` follow the Snowflake pattern exactly: `secretKeyRef`
to `lfx-v2-campaign-service-secrets` (keys `ai-proxy-url`, `ai-api-key`), both
`optional: true`. Generated email copy is an enrichment on the same terms — a
cluster with no LiteLLM provisioning must still start, and the `GenerateEmailCopy`
endpoint returns 503 ServiceUnavailable when unconfigured. The secret is the **proxy's**
key, not a Bedrock or Anthropic credential. `AI_MODEL` is a plain (non-secret) value,
empty by default: a model id is not a credential, and empty selects `llm.DefaultModel`.
All three are printed by `Config.String()` — the model verbatim, the key through
`redactSecret`, and the URL through `redactAIProxyURL`, which keeps only the scheme,
renders the host as `xxxxx`, and masks the whole value if it will not parse or its
scheme is neither `http` nor `https`. The host is masked because it can itself BE the
pasted secret — `AI_PROXY_URL=https://sup3r-s3cret/` is a well-formed absolute URL.
That reduction is deliberate: `Config.String()` renders at startup before
`llm.NewClient` can reject a bad value, so it is the only place a pasted credential
would otherwise land in the log. What survives is enough for the thing being
diagnosed — whether a proxy and key are configured at all.

`REDDIT_KEYWORD_TARGETING_WRITES_ENABLED` is a plain feature gate, defaulting to `"false"`
(LFXV2-2665): it opts a cluster in to BOTH Reddit ad-group targeting writes — removing keywords
(`remove-keyword-targeting`) and adding negative keywords to `excluded_keywords`
(`add-negative-keywords`). Each writes the whole targeting object back, which has not been
exercised against a live ad account. Only exactly `"true"` enables them; the keyword-targeting
read is not gated.

`TWITTER_KEYWORD_ADD_ENABLED` is the same kind of gate for X, defaulting to `"false"` (#564 gap
12): it opts a cluster in to the positive keyword add on an existing X campaign
(`add-keyword-targeting`, `POST .../keyword-targeting/additions`), one `BROAD_KEYWORD` criterion
(`operator_type` `EQ`) per keyword on the line item this service created. No positive criterion
has been added to a live line item yet. Only exactly `"true"` enables it, read per call
(`twitterKeywordAddEnabled` in `internal/dispatch/twitter_keyword_add.go`); off, the endpoint
answers 400 before X is contacted. The X removal and negative add are not behind it.

`REDDIT_KEYWORD_ADD_ENABLED` is the Reddit counterpart, defaulting to `"false"` (#891): it opts a
cluster in to the positive keyword add on an existing Reddit campaign (`add-keyword-targeting`),
which appends to the `keywords` of the campaign's keyword ad group with the whole-targeting write.
It takes effect only while `REDDIT_KEYWORD_TARGETING_WRITES_ENABLED` is `"true"` too, read per call
(`redditKeywordAddEnabled` in `internal/dispatch/reddit_keyword_add.go`); off, the endpoint answers
400 before Reddit is contacted.

`REDDIT_TARGETING_UPDATE_ENABLED` defaults to `"false"` (#903): it opts a cluster in to the Reddit arm
of `update-campaign-targeting` (`PATCH .../campaigns/{id}/targeting` with `reddit_targeting`), which
replaces communities, interests, geolocations and excluded geolocations on the recorded ad groups
with the whole-targeting write. No such write has been sent to a live Reddit account. Only exactly
`"true"` enables it, read per call (`redditTargetingUpdateEnabled` in
`internal/dispatch/reddit_targeting_update.go`); off, the endpoint answers 400 for Reddit campaigns
before Reddit is contacted. It also gates the read-only Reddit arm of `get-campaign-targeting` (#912,
`GET .../campaigns/{id}/targeting`), which answers 400 while it is off.

`REDDIT_NEGATIVE_KEYWORDS_AT_CREATE_ENABLED` defaults to `"false"` (#901): it opts a cluster in to
`redditConfig.negativeKeywords`, sent at create time as the `excluded_keywords` of the create's one ad
group (keywords required, subreddits refused). It is independent of `REDDIT_KEYWORD_TARGETING_WRITES_ENABLED` (no
after-create write is involved), read per call (`redditNegativeKeywordsAtCreateEnabled` in
`internal/dispatch/reddit_negative_keywords_create.go`); off, a create naming the field is a 400
before any job exists.

`GOOGLE_ADS_KEYWORD_ADD_ENABLED` defaults to `"false"` (G28, #926): it opts a cluster in to the
positive keyword add on a live Google Ads Search campaign (`add-keyword-targeting` with
`keyword_entries`), which creates keyword criteria in an ad group this service created. Only
exactly `"true"` enables it, read per call (`googleAdsKeywordAddEnabled` in
`internal/dispatch/googleads_keyword_add.go`); off, the endpoint answers 400 before Google is
contacted.

`GOOGLE_ADS_NEGATIVE_KEYWORD_REMOVE_ENABLED` defaults to `"false"` (G29, #955): it opts a cluster
in to removing negative keyword criteria from, and attaching or detaching shared negative keyword
lists on, a live Google Ads campaign this service created. Only exactly `"true"` enables it, read
per call (`googleAdsNegativeKeywordRemoveEnabled` in
`internal/dispatch/googleads_negative_edits.go`); off, both writes answer 400 before Google is
contacted.

`GOOGLE_ADS_DEMAND_GEN_AUDIENCE_ENABLED` is a plain feature gate, defaulting to `"false"`
(#459): it opts a cluster in to `googleAdsConfig.demandGenAudience`, one existing Google Ads
Audience on a Demand Gen ad group. It is a per-deployment opt-in, turned on by setting it to
exactly `"true"` in that environment's lfx-v2-argocd overlay. The service checks the Audience
against the connected Google Ads account (same customer id). That account is shared by every
foundation and `campaign_manager` includes foundation executive directors, so create-campaigns
also requires `global_marketing_ops` on the project for any Demand Gen audience, asked of
project-service (`lfx.projects-api.slug_to_uid`) and fga-sync (`lfx.access_check.request`) over
the same NATS connection the indexer uses; with `NATS_URL` empty such a create answers 503. It also gates each
`googleAdsConfig.demandGenAdGroups[].audience` (#460), the same input on a named ad group. Only
exactly `"true"` enables them; off, a create naming one is refused before anything upstream
exists, and a Demand Gen ad group without an audience is unaffected.

`GOOGLE_ADS_DISPLAY_AUDIENCES_ENABLED` is the same kind of gate, defaulting to `"false"` (#462):
it opts a cluster in to the Display audience lists that name an account-owned segment —
`googleAdsConfig.audienceSegments` on `display`, `customAudiences` and `customAffinities`, and
since #475 the user-list exclusions `excludedAudienceSegments` and each `displayAdGroups`
entry's `audienceSegments`, `customAudiences`, `customAffinities` and
`excludedAudienceSegments`. Like the Demand Gen gate it is a per-deployment opt-in, each
segment is checked against the connected Google Ads account, and create-campaigns requires
`global_marketing_ops` on the project for any of them, by the same NATS check. Only exactly `"true"`
enables it; off, a create naming one is refused before anything upstream exists.
`userInterests` (at either level), `excludedPlacements`, Search's `audienceSegments` and
`displayAdGroups` entries without those lists are not behind the flag; Search's
`audienceSegments` still need `global_marketing_ops`. To enable it on a cluster, set
`app.environment.GOOGLE_ADS_DISPLAY_AUDIENCES_ENABLED.value` to `"true"` in that environment's
ArgoCD overlay.

`META_CALL_TO_ACTION_ENABLED` and `META_CONVERSION_EVENT_ENABLED` are the same kind of gate for
Meta, each defaulting to `"false"` (#550): they opt a cluster in to `metaConfig.callToAction` (the
ad's button) and `metaConfig.conversionEvent` (the conversions objective's `custom_event_type`).
Only exactly `"true"` enables each; off, a create carrying the field is refused with a 400 before
any job exists. Neither names an account resource, so neither is behind `global_marketing_ops`.

`META_WEBSITE_LEADS_ENABLED` is the same kind of gate, defaulting to `"false"` (#1134), for
`metaConfig.conversionEvent` on the `leads` objective, which with a `pixelId` makes an `OUTCOME_LEADS`
campaign optimizing for the event on the website. It is the only flag for the event on `leads`;
`META_CONVERSION_EVENT_ENABLED` covers only the conversions objective. The `pixelId` of such a create
needs `global_marketing_ops`.

`META_CONVERSIONS_PIXEL_ROLE_ENABLED` defaults to `"false"` too (#1171), but restricts instead of
opening a feature: at exactly `"true"`, `metaConfig.pixelId` on the `conversions` objective needs
`global_marketing_ops`. That objective needs a pixel or a custom conversion (which needs the role
already), so callers without the role can then no longer create conversions campaigns. Turn it on only
once self-serve tells them so.

`META_CUSTOM_CONVERSION_ENABLED` is the same kind of gate, defaulting to `"false"` (#1139), for
`metaConfig.customConversionId` on the `conversions` and `leads` objectives (the ad set optimizes for
that custom conversion instead of a pixel's event). It is the only flag the field needs. The field needs
`global_marketing_ops`. Meta's docs do not confirm the payload, so verify it with one paused create
before relying on it.

`META_OPTIMIZATION_GOAL_ENABLED` is the same kind of gate, defaulting to `"false"` (#550): it opts
a cluster in to `metaConfig.optimizationGoal` (`LANDING_PAGE_VIEWS` instead of `LINK_CLICKS` on a
traffic ad set). Only exactly `"true"` enables it; off, a create carrying the field is refused with
a 400 before any job exists. It names no account resource, so it is not behind
`global_marketing_ops`.

`META_MORE_OPTIMIZATION_GOALS_ENABLED` is the same kind of gate, defaulting to `"false"` (#1159): it opts a
cluster in to the goals that flag does not cover, except `VALUE`, on traffic, awareness, conversions and leads with
an Instant Form. Off, a
create carrying one is refused with a 400 before any job exists. See
[internal/platform/meta](../code/internal-platform-meta.md).

`META_AD_SETS_ENABLED` is the same kind of gate, defaulting to `"false"` (#1161), for `metaConfig.adSets` (2 to 5 ad
sets in one campaign, running the same ads). Off, a create carrying the field is refused with a 400 before any job
exists. An entry's targeting also needs the flags of the fields it uses. Pausing, resuming and reading a campaign made
this way do not need it. See [internal/platform/meta](../code/internal-platform-meta.md).

`META_CAMPAIGN_BUDGET_ENABLED` is the same kind of gate, defaulting to `"false"` (#1205), for
`metaConfig.campaignBudget` (the campaign holds the budget and bid strategy, not its ad sets). It gates create
only: the budget edit and the settings readback of a campaign made this way do not need it. See
[internal/platform/meta](../code/internal-platform-meta.md).

`META_ADVANTAGE_PLUS_ENABLED` is the same kind of gate, defaulting to `"false"` (#1233), for
`metaConfig.advantagePlus` (an Advantage+ sales or leads campaign). The settings it needs also need their own flags. See
[internal/platform/meta](../code/internal-platform-meta.md).

`META_FREQUENCY_CAP_ENABLED` is the same kind of gate, defaulting to `"false"` (#550), for
`metaConfig.frequencyCap` (an impressions-per-person cap on the awareness ad set). Only exactly
`"true"` enables it; off, a create carrying the field is refused with a 400 before any job exists.

`META_ATTRIBUTION_SETTING_ENABLED` is the same kind of gate, defaulting to `"false"` (#964), for
`metaConfig.attributionSetting` (the conversions ad set's `attribution_spec`). Only exactly `"true"`
enables it; off, a create carrying the field is refused with a 400 before any job exists.

`META_SPEND_CAP_ENABLED` and `META_BRAND_SAFETY_ENABLED` are the same kind of gate, defaulting to
`"false"` (#835), for `metaConfig.spendCap` (the campaign's `spend_cap`) and `metaConfig.brandSafety`
(the ad set's content filter levels and excluded Publisher Block Lists). The brand-safety flag also
gates `GET /projects/{p}/meta-ads/publisher-block-lists`, the block list picker, which answers 400
while it is off. Block list ids name resources of the shared ad account, so they also need
`global_marketing_ops`; the spend cap names none.

`META_SPECIAL_AD_CATEGORIES_ENABLED` is the same kind of gate, defaulting to `"false"` (#1029), for
`metaConfig.specialAdCategories` and `metaConfig.specialAdCategoryCountries` (the campaign's
`special_ad_categories` and `special_ad_category_country`). It gates create only: a campaign Meta
lists in a category keeps its targeting rules in `update-campaign-targeting` whatever the flag says.

`META_COST_CAP_ENABLED` is the same kind of gate, defaulting to `"false"` (#1038), for
`metaConfig.costCap` (the ad set's `bid_strategy: COST_CAP` and `bid_amount`). Only exactly `"true"`
enables it; off, a create carrying the field is refused with a 400 before any job exists.

`META_VALUE_BIDDING_ENABLED` is the same kind of gate, defaulting to `"false"` (#1187), for
`metaConfig.optimizationGoal` `VALUE` and `metaConfig.minRoas`, and the only flag either needs. Before it
is turned on, one paused create must pass: the ad account needs Meta's access to value optimization.

`META_AD_PAUSE_ENABLED` defaults to `"false"` (#550) and opts a cluster in to
`toggle-meta-ad-status`, the per-ad pause/resume lever; off, that endpoint is a 400. A campaign
resume honours a per-ad deliberate-pause record whatever the flag says.

`META_AD_ADD_ENABLED` defaults to `"false"` (#1105) and opts a cluster in to `add-meta-ad`, which adds
one ad to a live Meta campaign's ad set; off, that endpoint is a 400. Its replace also needs
`META_AD_PAUSE_ENABLED`.

`META_AD_RULES_ENABLED` defaults to `"false"` (#1209) and opts a cluster in to creating, turning on or off and
deleting the automated rules of one Meta campaign; off, those routes are a 400. Listing them is not gated. Before
it is turned on, one rule must be created, turned off and deleted on a live ad account, and one with
`cost_per_result` compared with Meta Ads Manager. Who changed a rule is in the
`platform_action_log` table, not in the logs.

`META_LEADS_ENABLED` defaults to `"false"` (#1210) and opts a cluster in to `list-meta-leads`, which returns the
personal data people sent through a Meta campaign's Instant Forms to a caller with `global_marketing_ops`. Off, the
route is a 400. Before it is turned on, the Meta connection needs `leads_retrieval`, and one read must be compared
with Meta's own download, consent boxes included. Who read the leads of which campaign is in the
`platform_action_log` table; the log holds the campaign, range and count, not the person.

`META_AD_DRAFT_PREVIEW_ENABLED` defaults to `"false"` (#1185) and opts a cluster in to
`preview-meta-ad-draft`, Meta's preview of an ad before it is created; off, that endpoint is a 400. It
creates no ad, but uploads a stored image to the ad account's image library.

`REDDIT_ENTITY_STATUS_ENABLED` defaults to `"false"` (cs#900) and opts a cluster in to
`toggle-reddit-ad-group-status` and `toggle-reddit-ad-status`, which pause or resume one recorded
ad group or ad of a Reddit campaign, and to their read-only list `list-reddit-campaign-entities`
(cs#911); off, all three endpoints are a 400. Read per call
(`redditEntityStatusEnabled` in `internal/service/reddit_entity_status.go`). A campaign resume
honours a deliberate-pause record whatever the flag says.

`REDDIT_AD_CREATIVE_UPDATE_ENABLED` defaults to `"false"` (cs#945) and opts a cluster in to
`change-reddit-ad-creative`, which authors a new promoted post and points one recorded ad of a
Reddit campaign at it; off, that endpoint is a 400. Read per call
(`redditAdCreativeUpdateEnabled` in `internal/service/reddit_ad_creative.go`). Turn it on only
after a probe on a paused test campaign confirms Reddit applies the PATCH.

`META_AD_SCHEDULE_ENABLED` is the same kind of gate, defaulting to `"false"` (#550), for
`metaConfig.adSchedule` (days and whole hours in the ad account's time zone, lifetime budgets
only). Only exactly `"true"` enables it; off, a create carrying the field is refused with a 400
before any job exists.

`META_ADVANTAGE_CREATIVE_ENABLED` defaults to `"false"` (#831). On, every Meta creative sets each
Advantage+ creative feature OPT_OUT (OPT_IN with `metaConfig.advantageCreative: true`) and
multi-advertiser ads OPT_OUT; off, creatives send neither and `advantageCreative: true` is a 400.

`META_ADVANTAGE_PLACEMENTS_ENABLED` defaults to `"false"` (#1037). On, `metaConfig.advantagePlacements:
true` sends the ad set without placement fields, so Meta chooses; off, it is a 400.

`META_GRAPH_V27_ENABLED` defaults to `"false"` (#1223). On, every Meta call uses Graph API v27.0 instead of v25.0,
which Meta ends for the Marketing API on 23 February 2027. It must be on everywhere, or v27.0 the default, before then.

`META_MORE_PLACEMENTS_ENABLED` defaults to `"false"` (#1145). On, `metaConfig.placements` also takes the
remaining Facebook and Instagram placements and Threads; off, naming one, `true` or `false`, is a 400.

`META_LEAD_FORMS_ENABLED` is the same kind of gate, defaulting to `"false"` (#550), for
`metaConfig.leadFormId` (an existing Instant Form that makes the `leads` objective an
`OUTCOME_LEADS` lead ad). The form is read and must be an active form of the connection's Page
before anything is created. Naming a form requires `global_marketing_ops` (403 without it, 503
when the check cannot be made), because the shared LF Page holds every foundation's forms. The
same flag gates `GET /projects/{p}/meta-ads/lead-forms`, the form picker read, which is also a
`global_marketing_ops` read.

`META_LEAD_FORM_MEDIA_ENABLED` is the same kind of gate, defaulting to `"false"` (#1166): it opts a cluster
in to a video variant, or a carousel of image cards, beside `metaConfig.leadFormId`, and to adding a video to a
lead form campaign. It adds to `META_LEAD_FORMS_ENABLED` and to `META_VIDEO_ENABLED` or `META_CAROUSEL_ENABLED`.
Off, such a create is refused with a 400 before any job exists.

`META_LEAD_FORM_CREATE_ENABLED` defaults to `"false"` (#1149) and gates the Meta Instant Form create
(`POST .../meta-ads/lead-form-creations`), which makes a live form on the connection's Page that can
never be deleted. Off, it answers 400 before the body is read. Only exactly `"true"` enables it. It
needs `global_marketing_ops`, checked at the gateway and in the service. Built from Meta's docs and
never run live.

`META_AUDIENCE_CREATE_ENABLED` defaults to `"false"` (#1207) and gates the Meta custom audience create
(`POST .../meta-ads/custom-audience-creations`) on the same terms: a 400 before the body is read while off,
only exactly `"true"` enables it, `global_marketing_ops` at the gateway and in the service. Never run live.

`META_CONVERSION_EVENTS_ENABLED` defaults to `"false"` (#1211) and gates sending website conversions to Meta
(`POST .../meta-ads/conversion-events`) on the same terms. It sends data about people to Meta. Before it is turned on:
a privacy review, and one event sent and seen in Meta Events Manager. Who sent events, and to which pixel, is in the
`platform_action_log` table, not in the logs. A
`test_event_code` is not a dry run: Meta still uses the event for targeting and measurement. So make that event a custom
name with no value, to a pixel no campaign optimizes for. Never run live.

`REDDIT_CONVERSION_EVENTS_ENABLED` defaults to `"false"` (#1213) and gates sending website conversions to Reddit
(`POST .../reddit-ads/conversion-events`) on the same terms. It sends data about people to Reddit. Before it is turned
on: a privacy review; a Reddit connection with the `adsconversions` scope (the recorded one is `adsread adsedit`, which
Reddit answers with a 403); a check of how Reddit wants an email and a phone number written before hashing, which its
API description does not say; and one event sent and seen in Reddit's Events Manager. Who sent events is in the
`platform_action_log` table. Reddit does not say whether an event with a `test_id` counts, so make that event a
custom name with no value, to a pixel no campaign optimizes for. Never run live.

`REDDIT_CUSTOMER_LISTS_ENABLED` defaults to `"false"` (#1214) and gates making a Reddit customer list and changing who is
on one (`POST .../reddit-ads/customer-lists` and `.../customer-list-changes`) on the same terms. A change sends hashed
emails to Reddit. Before it is turned on: a privacy review; a check of how Reddit wants an email written before hashing;
and one empty list made and seen in the picker read. Who made or changed a list, and so who confirmed consent for an
add, is in the `platform_action_log` table. The flag gates removals too: once a list holds people, turning it
off means taking people off in Reddit Ads Manager. Never run live.

`META_VIDEO_ENABLED` is the same kind of gate, defaulting to `"false"` (#550 gap 9): it opts a
cluster in to `metaConfig.variants[].videoAssetId` (a stored MP4 run as a Meta video ad). Off, a
create naming one is refused with a 400 before any job exists. See
[Meta Video Ads](../architecture/meta-video-ads.md).

`META_VIDEO_THUMBNAIL_ENABLED` is the same kind of gate, defaulting to `"false"` (#1031): it opts a
cluster in to an `imageAssetId` on a video variant, sent as the video's thumbnail. It adds to
`META_VIDEO_ENABLED`. Off, such a variant is refused with a 400 before any job exists.

`META_CAROUSEL_ENABLED` is the same kind of gate, defaulting to `"false"` (#550 gap 10): it opts a
cluster in to `metaConfig.format: "carousel"` (one ad whose cards are the variants). Off, a carousel
create is refused with a 400 before any job exists. See
[Meta Carousel Ads](../architecture/meta-carousel-ads.md).

`META_CAROUSEL_CARD_LINKS_ENABLED` is the same kind of gate, defaulting to `"false"` (#1032): it opts a
cluster in to `metaConfig.variants[].linkUrl`, a carousel card's own link. It adds to
`META_CAROUSEL_ENABLED`. Off, a create carrying one is refused with a 400 before any job exists.

`META_CAROUSEL_VIDEO_ENABLED` is the same kind of gate, defaulting to `"false"` (#1144): it opts a
cluster in to a `videoAssetId` on a carousel card. It adds to `META_CAROUSEL_ENABLED` and
`META_VIDEO_ENABLED` (and `META_VIDEO_THUMBNAIL_ENABLED` for a card's own thumbnail). Off, such a create is
refused with a 400 before any job exists.

`META_BOOST_POST_ENABLED` is the same kind of gate, defaulting to `"false"` (#1136): it opts a cluster
in to `metaConfig.format: "boost"` with `boostPost`, one ad promoting an existing post of the connection's
Page. Off, a create with a `boostPost`, or with that format and no `boostInstagramMedia`, is refused with a 400
before any job exists. See
[Meta Boost Ads](../architecture/meta-boost-ads.md).

`META_BOOST_INSTAGRAM_ENABLED` is the same kind of gate, defaulting to `"false"` (#1202): it opts a cluster in to
`boostInstagramMedia` with that format, an existing Instagram post, and does not need the flag above. The field also needs `global_marketing_ops`.

`META_PARTNERSHIP_ADS_ENABLED` is the same kind of gate, defaulting to `"false"` (#1224): it opts a cluster in to
`metaConfig.partnerPageId` and `partnerInstagramUserId`, a partner named on every creative. Both also need
`global_marketing_ops`.

`META_CALL_ADS_ENABLED` is the same kind of gate, defaulting to `"false"` (#1226): it opts a cluster in to
`metaConfig.callPhoneNumber`, ads on the leads objective whose button calls that number. Off, a create carrying
one is refused with a 400 before any job exists. See
[internal/platform/meta](../code/internal-platform-meta.md).

`META_MESSAGE_ADS_ENABLED` is the same kind of gate, defaulting to `"false"` (#1228): it opts a cluster in to
`metaConfig.messageApp`, ads on the engagement objective whose button opens a Messenger or Instagram chat, and to
the two goals that come with it. Off, a create carrying one is refused with a 400 before any job exists. Someone
must answer the messages before it goes on. See [internal/platform/meta](../code/internal-platform-meta.md).

`META_STORY_IMAGE_ENABLED` is the same kind of gate, defaulting to `"false"` (#1167): it opts a cluster in to
`metaConfig.variants[].storyImageAssetId` and `storyImageUrl`, a second image shown in Stories. Off, a create
carrying either is refused with a 400 before any job exists. See
[internal/platform/meta](../code/internal-platform-meta.md).

`META_DYNAMIC_CREATIVE_ENABLED` is the same kind of gate, defaulting to `"false"` (#1154): it opts a cluster
in to `metaConfig.dynamicCreative`, one ad of several images and texts. Off, a create carrying one is refused
with a 400 before any job exists. See [internal/platform/meta](../code/internal-platform-meta.md).

`META_AUDIENCE_TARGETING_ENABLED` is the same kind of gate for Meta, defaulting to `"false"`
(#550): it opts a cluster in to `metaConfig.targeting` (age, gender, custom audiences to include
and exclude, and the Advantage+ audience flag on the ad set). Each custom audience is read and must
belong to the connected Meta ad account before anything is created, and create-campaigns requires
`global_marketing_ops` on the project for the audience lists. Only exactly `"true"` enables it;
off, a create carrying a targeting block is refused with a 400 before any job exists.

`META_LOCALE_TARGETING_ENABLED` is the same kind of gate, defaulting to `"false"` (#550): it opts a
cluster in to `metaConfig.targeting.locales` (Meta locale keys on the ad set). Only exactly `"true"`
enables it; off, a create carrying the list is refused with a 400 before any job exists. A
targeting block that sets only `locales` does not need `META_AUDIENCE_TARGETING_ENABLED`. It names
no account resource, so it is not behind `global_marketing_ops`.

`META_DEVICE_TARGETING_ENABLED` is the same kind of gate, defaulting to `"false"` (#550), for
`metaConfig.targeting.devicePlatforms` (mobile or desktop only), with the same rules as
`META_LOCALE_TARGETING_ENABLED`.

`META_INTEREST_TARGETING_ENABLED` is the same kind of gate, defaulting to `"false"` (#550), for
`metaConfig.targeting.interests` (detailed targeting interest ids, validated with Meta before
anything is created), with the same rules as `META_LOCALE_TARGETING_ENABLED`.

`META_NARROW_TARGETING_ENABLED` is the same kind of gate, defaulting to `"false"` (#1052), for
`metaConfig.targeting.narrow` (groups of interests, behaviors and work positions a person must also
match). Each list in a group also needs the flag of the top-level list of that name.

`META_AUDIENCE_ESTIMATE_ENABLED` defaults to `"false"` (#1128) and gates the Meta audience estimate
(`POST .../meta-ads/audience-estimate`): the create's checks and validation reads, then one read-only
`delivery_estimate` call. Off, the endpoint answers 400 before any credential is resolved. Only exactly
`"true"` enables it, and each targeting option in the request also needs its own create flag.

`META_REGION_TARGETING_ENABLED` is the same kind of gate, defaulting to `"false"` (#550), for
`metaConfig.targeting.regions` and `targeting.cities` (Meta geo-location keys added to the country
targeting, each looked up and its parent country checked before anything is created), with the same
rules as `META_LOCALE_TARGETING_ENABLED`.

`META_LOCATION_OPTIONS_ENABLED` is the same kind of gate, defaulting to `"false"` (#1039), for
`metaConfig.targeting.zips` (postal codes added to the targeting), `excludedRegions` and
`excludedCities` (places left out of it), each looked up before anything is created, and `cityRadius`
(#1048, the distance around every targeted city).

`META_GEO_MARKET_TARGETING_ENABLED` is the same kind of gate, defaulting to `"false"` (#1181), for
`metaConfig.targeting.geoMarkets` (US metro areas added to the targeting, confirmed with one delivery
estimate before anything is created).

`META_POINT_RADIUS_ENABLED` is the same kind of gate, defaulting to `"false"` (#1229), for
`metaConfig.targeting.customLocations` (a distance around a point; the countries a circle reaches are
worked out from outlines the service carries, before any request).

`META_BEHAVIOR_TARGETING_ENABLED` is the same kind of gate, defaulting to `"false"` (#550), for
`metaConfig.targeting.behaviors` and `targeting.workPositions` (detailed targeting ids, validated
with Meta's ad account targeting validation read before anything is created), with the same rules
as `META_LOCALE_TARGETING_ENABLED`.

`META_OS_TARGETING_ENABLED` is the same kind of gate, defaulting to `"false"` (#550), for
`metaConfig.targeting.userOs` (Meta `user_os` values checked against the documented formats before
any request), with the same rules as `META_LOCALE_TARGETING_ENABLED`.

`META_TARGETING_SEARCH_ENABLED` defaults to `"false"` (#550) and opts a cluster in to
`GET /projects/{p}/meta-ads/targeting-search`, the campaign_manager picker read over Meta's
Targeting Search; while off the endpoint answers 400.

`REDDIT_TARGETING_LOOKUP_ENABLED` defaults to `"false"` (#870) and opts a cluster in to
`GET /projects/{p}/reddit-ads/targeting-search`, the campaign_manager picker read over Reddit's
geolocation and interest lists; while off the endpoint answers 400 "not supported".

`META_TARGETING_READBACK_ENABLED` defaults to `"false"` (#550) and opts a cluster in to the Meta
settings readback of the ad set's regions, cities and ad schedule (`regions`, `cities`,
`ad_schedule`, compared with the row's config snapshot); while off the readback is unchanged.

`GOOGLE_ADS_PMAX_AUDIENCE_SIGNAL_ENABLED` is the same kind of gate, defaulting to `"false"`
(#461): it opts a cluster in to `googleAdsConfig.performanceMaxAudienceSignal`, one existing
Google Ads Audience attached to a Performance Max asset group as a signal. Like the Demand Gen
gate it is a per-deployment opt-in, the Audience is checked against the connected Google Ads
account, and create-campaigns requires `global_marketing_ops` on the project for it. Only exactly `"true"` enables it; off, a create naming one is refused before
anything upstream exists. Search themes and the Performance Max extensions are not gated.

`GOOGLE_ADS_SHARED_NEGATIVE_LISTS_ENABLED` is the same kind of gate, defaulting to `"false"`
(#477): it opts a cluster in to `googleAdsConfig.sharedNegativeKeywordLists`, existing shared
negative keyword lists attached to a Search campaign. Like the Demand Gen gate it is a
per-deployment opt-in, each shared list is checked against the connected Google Ads account,
and create-campaigns requires `global_marketing_ops` on the project for any. Only exactly `"true"` enables it; off, a create naming one, on any channel, is refused before
anything upstream exists. `searchAssets` is not gated.

`GOOGLE_ADS_COUNTDOWN_ENABLED` defaults to `"false"` (G12, #916) and gates
`googleAdsConfig.headlineCountdown`, a responsive search ad headline carrying Google's
`{COUNTDOWN(...)}` ad customizer. It names no account resource; like the demographic gate below it
keeps a request shape no validateOnly probe has yet accepted off the shared account. Only exactly
`"true"` enables it; off, a create naming one, on any channel, is refused before anything upstream
exists.

`GOOGLE_ADS_PMAX_NEGATIVE_KEYWORDS_ENABLED` defaults to `"false"` (C7, #999) and gates
`googleAdsConfig.negativeKeywords` on a Performance Max create, sent as campaign-level negative
keyword criteria as on Search. Search is not gated. Not yet probed. Only exactly `"true"` enables
it; off, a PMax create naming them is refused before anything upstream exists.

`GOOGLE_ADS_DG_AUDIENCE_SEGMENTS_ENABLED` defaults to `"false"` (C28, #974) and gates user
interests, life events and detailed demographics in a Demand Gen demographic Audience. Not yet
probed. Only exactly `"true"` enables it; off, they are refused before anything upstream exists.

`GOOGLE_ADS_DG_TARGET_ROAS_ENABLED` defaults to `"false"` (C8, #1002) and adds target ROAS to
Demand Gen (`target-roas`, or a `targetRoas` under `maximize-conversion-value`), at create and on
`update-google-bid-strategy`, sent as the standalone `targetRoas` strategy. Not yet probed. Only
exactly `"true"` enables it; off, Demand Gen refuses a target ROAS before anything upstream exists.

`GOOGLE_ADS_TARGET_IMPRESSION_SHARE_ENABLED` defaults to `"false"` (C27, #1093) and gates
`target-impression-share` on a Search create, sent as `targetImpressionShare`. Not yet probed. Only
exactly `"true"` enables it; off, the strategy is refused before anything upstream exists.

`GOOGLE_ADS_DISPLAY_VIEWABLE_CPM_ENABLED` defaults to `"false"` (C27 part 2, #1104) and gates
`manual-cpm` on a Display create, sent as `manualCpm` with each ad group's `cpmBidMicros`. Not yet
probed. Only exactly `"true"` enables it; off, the strategy and any `cpmBid` are refused before
anything upstream exists.

`GOOGLE_ADS_SEARCH_SEGMENTS_ENABLED` defaults to `"false"` (C26, #1091) and gates user interests
(affinity, in-market) and custom audiences in a Search create's `audienceSegments`. Only exactly
`"true"` enables it; off, they are refused before anything upstream exists.

`GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED` defaults to `"false"` (C9, #1006) and gates manual CPC on a
Display create, whose required `cpcBid` is sent as each ad group's `cpcBidMicros`. Only exactly
`"true"` enables it; off, Display refuses `manual-cpc` and a bid before anything upstream exists.

`GOOGLE_ADS_DISPLAY_CONTENT_TARGETING_ENABLED` defaults to `"false"` (C25, #1088) and gates
positive placement, topic and keyword criteria on a Display ad group at create. Only exactly
`"true"` enables it; off, the three fields are refused before anything upstream exists.

`GOOGLE_ADS_DEMAND_GEN_OPTIMIZED_TARGETING_ENABLED` defaults to `"false"` (C16, #1106) and gates
`googleAdsConfig.demandGenOptimizedTargeting` (`optimizedTargetingEnabled` on every Demand Gen ad
group). Not yet probed. Only exactly `"true"` enables it.

`GOOGLE_ADS_PMAX_CALL_ASSETS_ENABLED`, `GOOGLE_ADS_PMAX_PROMOTION_ASSETS_ENABLED`,
`GOOGLE_ADS_PMAX_PRICE_ASSETS_ENABLED` and `GOOGLE_ADS_PMAX_LEAD_FORM_ASSETS_ENABLED` default to
`"false"` (C15, #1102). Each lets a Performance Max create link one more extension type as a
campaign asset. Not yet probed. Only exactly `"true"` enables a type; off, PMax refuses it before
anything upstream exists.

`GOOGLE_ADS_IP_EXCLUSIONS_ENABLED` and `GOOGLE_ADS_APP_CATEGORY_EXCLUSIONS_ENABLED` default to
`"false"` (C14, #1100) and gate `googleAdsConfig.excludedIpAddresses` (Search, Display,
Performance Max) and `excludedMobileAppCategories` (Display), sent as negative campaign criteria.
Not yet probed. Only exactly `"true"` enables each; off, a create naming the field is refused
before anything upstream exists.

`GOOGLE_ADS_PMAX_AGE_EXCLUSIONS_ENABLED` defaults to `"false"` (C10, #1010) and gates
`googleAdsConfig.excludedAgeRanges` on a Performance Max create, sent as negative age range
campaign criteria. Not yet probed. Only exactly `"true"` enables it; off, a PMax create naming them
is refused before anything upstream exists. Gender exclusions stay refused on PMax.

`GOOGLE_ADS_DISPLAY_CREATIVE_OPTIONS_ENABLED` defaults to `"false"` (C13, #1096) and gates the
Display creative's `youtubeVideoIds`, `mainColor`, `accentColor`, `allowFlexibleColor` and
`formatSetting`. Not yet probed. Only exactly `"true"` enables them; off, a create naming any of
them is refused before anything upstream exists, synchronously from `PreflightCreate` too.

`GOOGLE_ADS_PMAX_URL_EXCLUSIONS_ENABLED` defaults to `"false"` (C11, #1085) and gates
`googleAdsConfig.performanceMaxUrlExclusions` on a Performance Max create, sent as negative webpage
campaign criteria. Not yet probed. Only exactly `"true"` enables it; off, a create naming them is
refused before anything upstream exists.

`GOOGLE_ADS_PMAX_PAGE_FEEDS_ENABLED` defaults to `"false"` (C11 part 2, #1092) and gates
`googleAdsConfig.performanceMaxPageFeed` on a Performance Max create: PAGE_FEED assets in one
asset set linked to the campaign. Not yet probed. Only exactly `"true"` enables it.

`GOOGLE_ADS_DEMOGRAPHIC_TARGETING_ENABLED` defaults to `"false"` too (#497), but gates something
different: not an account resource, but inputs no live (persisted) create has exercised yet —
`googleAdsConfig.observedDemographics` (#497), `googleAdsConfig.displayDemographics` (#499), and
`googleAdsConfig.demandGenDemographics` (#498), whose create body a validateOnly probe accepted on
2026-11-05 but whose persisted create and read-back are not yet verified. Only exactly `"true"` enables it; off, a create naming it,
on any channel, is refused before anything upstream exists. Turn it on once the validateOnly probe
in the field's docs passes.

`LINKEDIN_ADS_TARGETING_ENABLED` defaults to `"false"` (#552) and is the same kind of gate for
LinkedIn: `linkedInConfig.targeting`, the caller's own targetingCriteria, has not been exercised
against a live LinkedIn account. Only exactly `"true"` enables it; off, a create naming it is
refused with a 400 before a job exists. Its ad-segment facets (`audienceMatchingSegments`,
`dynamicSegments`) additionally require `global_marketing_ops` on the project.

`LINKEDIN_ADS_CONVERSIONS_ENABLED` defaults to `"false"` (#552) and is the same kind of gate for
LinkedIn: `linkedInConfig.conversions` sends a Campaign Conversions PUT that has not been exercised
against a live LinkedIn account. Only exactly `"true"` enables it; off, a create naming it is
refused with a 400 before a job exists. The ids additionally require `global_marketing_ops`.

`LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED` defaults to `"false"` (#581) and gates
`linkedInConfig.adAccountId` naming one of the LF system LinkedIn row's account grants
(`bootstrap-system-account -linkedin-grant`). Only exactly `"true"` enables it; off, a create naming
any account but the connection's own is refused with a 400 before a job exists. While on, any
`adAccountId` requires `global_marketing_ops`, and the system scope's LinkedIn accounts list returns
the default account and the grants. The same flag gates adopting LinkedIn campaigns from those accounts
(adopt-campaign `account_id`, also `global_marketing_ops` only) and the
`linkedin-ads/adoptable-campaigns` candidate list; off, both answer 400. Flip it only after the release that pauses, reads and budgets
granted-account campaigns is in prod and the grants are installed.

`LINKEDIN_ADS_TEXT_ADS_ENABLED` defaults to `"false"` (#586) and is the same kind of gate for
LinkedIn: `linkedInConfig.format: "text"` creates a TEXT_AD campaign with `textAd` creatives, a
shape taken from LinkedIn's documentation and not yet exercised against a live account. Only
exactly `"true"` enables it; off, a create naming it is refused with a 400 before a job exists.

`LINKEDIN_ADS_TRAFFIC_MANUAL_BID_ENABLED` defaults to `"false"` (#675) and gates
`linkedInConfig.objective: "traffic"` with a manual bid: a `WEBSITE_VISIT` campaign with `costType`
`CPC`, `optimizationTargetType` `NONE` and the bid as `unitCost` (Text Ads included). This service
has not yet created that pairing on a live account. Only exactly `"true"` enables it; off, the
create is refused with a 400 before a job exists, as before #675. Not role-gated.

`LINKEDIN_ADS_BOOST_POST_ENABLED` defaults to `"false"` (#673) and gates
`linkedInConfig.format: "boost"`: the campaign's one creative sponsors `linkedInConfig.boostPost`,
an existing post of the organization the ad account serves. When the connection can read posts
(Posts API, `r_organization_social`), the job reads the post first and refuses it, with nothing
created, unless LinkedIn would sponsor it. Without that scope the read answers 403, LinkedIn
decides at the creative POST, and the job reads the creative back: unless the organization
authored the post, it deletes the DRAFT creative and fails, leaving a PAUSED campaign with no ad.
The reference creative, its read-back and a DRAFT creative's DELETE were probed live on 2026-11-26
(a share, on the no-read path); the post read has not been. Only exactly `"true"` enables it; off, a create naming it is refused with a 400
before a job exists. Not role-gated.

`LINKEDIN_ADS_VIDEO_ENABLED` defaults to `"false"` (#586) and gates LinkedIn video Sponsored
Content: `linkedInConfig.variants[].videoAssetId` uploads a stored MP4 through the Videos API and
posts it in a `SINGLE_VIDEO` campaign, none of which has been exercised against a live LinkedIn
account. Only exactly `"true"` enables it; off, a create naming one is refused with a 400 before
a job exists. Not role-gated.

`LINKEDIN_ADS_VIDEO_THUMBNAIL_ENABLED` defaults to `"false"` (#1044) and gates
`linkedInConfig.variants[].thumbnailAssetId`, a stored PNG or JPEG sent as the video's thumbnail:
off, a create naming one is refused with a 400 before a job exists.

`LINKEDIN_ADS_CALL_TO_ACTION_ENABLED` defaults to `"false"` (#588) and is the same kind of gate for
`linkedInConfig.variants[].callToAction`: a call to action on an article dark post has not been
sent to a live LinkedIn account. Only exactly `"true"` enables it; off, a create naming one is
refused with a 400 before a job exists.

`LINKEDIN_ADS_TARGETING_UPDATE_ENABLED` defaults to `"false"` (#666) and is the same kind of gate
for the targeting update lever (`PATCH .../campaigns/{id}/targeting`): a `targetingCriteria`
PARTIAL_UPDATE has not been sent to a live LinkedIn account. Only exactly `"true"` enables it; off,
the endpoint answers 400 before LinkedIn is contacted.

`LINKEDIN_ADS_SCHEDULE_UPDATE_ENABLED` defaults to `"false"` (#873) and is the same kind of gate for
the end-date update lever (`PATCH .../campaigns/{id}/schedule`): a `runSchedule` PARTIAL_UPDATE has not
been sent to a live LinkedIn account. Only exactly `"true"` enables it; off, the endpoint answers 400
before LinkedIn is contacted.

`LINKEDIN_ADS_CREATIVE_STATUS_ENABLED` defaults to `"false"` (cs#982) and opts a cluster in to
`toggle-linkedin-creative-status`, which pauses or resumes one creative of a LinkedIn campaign; off,
the endpoint is a 400. Read per call (`linkedInCreativeStatusEnabled` in
`internal/service/linkedin_creative_status.go`). A campaign resume honours a deliberate-pause record
whatever the flag says.

`LINKEDIN_ADS_CREATIVE_ADD_ENABLED` defaults to `"false"` (cs#1035) and opts a cluster in to
`add-linkedin-creative`, which adds one creative to a live LinkedIn campaign; off, the endpoint is a
400. Read per call (`linkedInCreativeAddEnabled` in `internal/service/linkedin_creative_add.go`). A
replace also needs `LINKEDIN_ADS_CREATIVE_STATUS_ENABLED`.

`LINKEDIN_ADS_CAMPAIGN_ARCHIVE_ENABLED` defaults to `"false"` (cs#1040) and opts a cluster in to
`archive-linkedin-campaign`, which sets a LinkedIn campaign that is not ACTIVE to ARCHIVED; off, the
endpoint is a 400. Read per call (`linkedInCampaignArchiveEnabled` in
`internal/service/linkedin_campaign_archive.go`).

`REDDIT_SCHEDULE_UPDATE_ENABLED` defaults to `"false"` (#903) and is the Reddit counterpart: it opts a
cluster in to the same endpoint for Reddit campaigns, which PATCHes `end_time` on the campaign and on
every recorded ad group. No such PATCH has been sent to a live Reddit account. Only exactly `"true"`
enables it, read per call (`redditScheduleUpdateEnabled` in
`internal/dispatch/reddit_schedule_update.go`); off, the endpoint answers 400 before Reddit is contacted.

`GOOGLE_ADS_SCHEDULE_UPDATE_ENABLED` defaults to `"false"` (#925) and is the Google Ads counterpart: it
opts a cluster in to the same endpoint for Google Ads campaigns, which sends one `campaigns:mutate` of
`end_date_time` (and `start_date_time` when a not-yet-started campaign's start moves). No such mutate has
been sent to a live Google Ads account. Only exactly `"true"` enables it, read per call
(`googleAdsScheduleUpdateEnabled` in `internal/dispatch/googleads_schedule_update.go`); off, the endpoint
answers 400 before Google is contacted.

`META_SCHEDULE_UPDATE_ENABLED` defaults to `"false"` (#979) and is the Meta counterpart: it opts a cluster
in to the same endpoint for Meta campaigns, which sends one `end_time` update to the recorded ad set. No
such update has been sent to a live Meta ad account. Only exactly `"true"` enables it, read per call
(`metaScheduleUpdateEnabled` in `internal/dispatch/meta_schedule_update.go`); off, the endpoint answers 400
before Meta is contacted.

`META_TARGETING_UPDATE_ENABLED` defaults to `"false"` (#981): it opts a cluster in to
`PATCH …/campaigns/{campaign_id}/targeting` for Meta campaigns, which replaces the recorded ad set's audience
and locations. Each non-empty member also needs the flag create gates it behind. No such update has been sent to a
live Meta ad account. Only exactly `"true"` enables it, read per call (`metaTargetingUpdateEnabled` in
`internal/dispatch/meta_targeting_update.go`); off, the endpoint answers 400 before Meta is contacted.
It also gates the read-only Meta arm of `get-campaign-targeting` (#1248), which answers 400 while it is off.

`GOOGLE_ADS_BID_STRATEGY_UPDATE_ENABLED` defaults to `"false"` (G27, #954) and gates
`update-google-bid-strategy`, which sends one `campaigns:mutate` of a live Google Ads campaign's
bidding strategy field. No such mutate has been sent to a live Google Ads account. Only exactly
`"true"` enables it, read per call (`googleAdsBidStrategyUpdateEnabled` in
`internal/dispatch/googleads_bid_strategy.go`); off, the PATCH answers 400 before Google is contacted.
The read, `get-google-bid-strategy`, is not gated.

`GOOGLE_ADS_AD_STATUS_ENABLED` defaults to `"false"` (C17, #1021) and gates
`toggle-google-ad-status`, one `adGroupAds:mutate` of ONE ad's status. Not yet probed. Only exactly
`"true"` enables it (`googleAdStatusEnabled` in `internal/service/google_ad_status.go`); off, it
answers 400 before Google is contacted. The list, `list-google-ads`, is not gated, and a campaign
resume honours an existing deliberate-pause record whatever the flag says.

`GOOGLE_ADS_AD_GROUP_STATUS_ENABLED` defaults to `"false"` (C17, #1111) and gates
`toggle-google-ad-group-status`, one `adGroups:mutate` of ONE ad group's status. Not yet probed. Only
exactly `"true"` enables it (`googleAdGroupStatusEnabled` in
`internal/service/google_ad_group_status.go`); off, it answers 400 before Google is contacted. A
campaign resume honours an existing ad group pause record whatever the flag says.

`GOOGLE_ADS_AD_GROUP_ADD_ENABLED` defaults to `"false"` (C17 step 3, #1116) and gates
`add-google-ad-group`, which creates one PAUSED ad group, its responsive search ads and its keywords on
a live Search campaign. Not yet probed. Only exactly `"true"` enables it (`googleAdGroupAddEnabled` in
`internal/service/google_ad_group_add.go`, and `googleAdsAdGroupAddEnabled` in the dispatcher); off, it
answers 400 before Google is contacted.

`GOOGLE_ADS_LOCATION_UPDATE_ENABLED` defaults to `"false"` (C18, #1060) and gates
`update-google-locations`, one `campaignCriteria:mutate` of location removes and creates on a live
Google Ads campaign. Not yet probed. Only exactly `"true"` enables it, read per call
(`googleAdsLocationUpdateEnabled` in `internal/dispatch/googleads_locations.go`); off, the PUT
answers 400 before Google is contacted. The read, `get-google-locations`, is not gated.

`GOOGLE_ADS_ASSET_UPDATE_ENABLED` defaults to `"false"` (C19, #1069) and gates
`update-google-campaign-assets`, one `googleAds:mutate` of asset creates, campaign asset link creates
and link removes on a live Google Ads campaign. Not yet probed. Only exactly `"true"` enables it,
read per call (`googleAdsAssetUpdateEnabled` in `internal/dispatch/googleads_campaign_assets.go`); off,
the PUT answers 400 before Google is contacted. The read, `get-google-campaign-assets`, is not gated.

`GOOGLE_ADS_PMAX_SEARCH_THEMES_UPDATE_ENABLED` defaults to `"false"` (C20, #1076) and gates
`update-google-search-themes`, one `assetGroupSignals:mutate` of search theme removes and creates
on a live Performance Max asset group. Not yet probed. Only exactly `"true"` enables it, read per
call (`googleAdsPMaxSearchThemesUpdateEnabled` in `internal/dispatch/googleads_search_themes.go`);
off, the PUT answers 400 before Google is contacted. The read, `get-google-search-themes`, is not
gated.

`GOOGLE_ADS_AD_SCHEDULE_UPDATE_ENABLED` defaults to `"false"` (C18, #1079) and gates
`update-google-ad-schedules`, one `campaignCriteria:mutate` of ad schedule removes, bid modifier updates
and creates on a live Google Ads campaign. Not yet probed. Only exactly `"true"` enables it, read per
call (`googleAdsAdScheduleUpdateEnabled` in `internal/dispatch/googleads_ad_schedules.go`); off, the
PUT answers 400 before Google is contacted. The read, `get-google-ad-schedules`, is not gated.

`GOOGLE_ADS_AD_TEXT_UPDATE_ENABLED` defaults to `"false"` (C17 step 2, #1101) and gates
`update-google-ad-text`, one `ads:mutate` that changes one live Google ad's text in place. Not yet
probed. Only exactly `"true"` enables it, read per call (`googleAdsAdTextUpdateEnabled` in
`internal/dispatch/googleads_ad_text.go`); off, the PUT answers 400 before Google is contacted. The
read, `get-google-ad-text`, is not gated.

`GOOGLE_ADS_RECOMMENDATIONS_APPLY_ENABLED` defaults to `"false"` (C30 part 2, #1098) and gates
`change-google-recommendation`, one `recommendations:apply` (KEYWORD only, no bid, also gated by
`GOOGLE_ADS_KEYWORD_ADD_ENABLED`) or `recommendations:dismiss` on a live Google Ads campaign. Not yet
probed. Only exactly `"true"` enables it, read per call (`googleAdsRecommendationsApplyEnabled` in
`internal/dispatch/googleads_recommendation_change.go`); off, the POST answers 400 before Google is
contacted. The read, `get-campaign-recommendations`, is not gated.

`LINKEDIN_ADS_DELIVERY_OPTIONS_ENABLED` defaults to `"false"` (#667) and is the same kind of gate
for `linkedInConfig.audienceExpansionEnabled` and `linkedInConfig.offsiteDeliveryEnabled`, the
campaign's Audience Expansion and LinkedIn Audience Network choices. Off, every create sends
`offsiteDeliveryEnabled: false` and no `audienceExpansionEnabled`, as before; a create naming
either (`false` included) is refused with a 400 before a job exists.

`LINKEDIN_ADS_CREATIVE_ROTATION_ENABLED` defaults to `"false"` (#963) and is the same kind of gate
for `linkedInConfig.creativeSelection`, the campaign's creative rotation. Off, every create sends no
`creativeSelection`, as before; a create naming one is refused with a 400 before a job exists.

`LINKEDIN_ADS_BRAND_AWARENESS_ENABLED` defaults to `"false"` (#983) and is the same kind of gate for
`linkedInConfig.objective` `"brand_awareness"` and `linkedInConfig.awarenessGoal`. Off, a create
naming either is refused with a 400 before a job exists; every other create is unchanged.

`LINKEDIN_ADS_VIDEO_VIEWS_ENABLED` defaults to `"false"` (#1000) and is the same kind of gate for
`linkedInConfig.objective` `"video_views"`. Off, a create naming it is refused with a 400 before a
job exists; every other create is unchanged.

`LINKEDIN_ADS_BID_OPTIONS_ENABLED` defaults to `"false"` (#1014) and is the same kind of gate for
`linkedInConfig.manualCostType`, `costCapUsd` and `leadOptimization`. Off, a create naming any of
them is refused with a 400 before a job exists; every other create is unchanged.

`LINKEDIN_ADS_EXTRA_TARGETING_FACETS_ENABLED` defaults to `"false"` (#975) and is the same kind of
gate for the `linkedInConfig.targeting` facets `ageRanges`, `genders` and
`yearsOfExperienceRanges`. Off, targeting accepts the facets it always has; a create naming any of
them is refused with a 400 before a job exists.

`LINKEDIN_ADS_SEARCH_TARGETING_FACETS_ENABLED` defaults to `"false"` (#1015) and gates the
`linkedInConfig.targeting` facets `schools`, `degrees`, `fieldsOfStudy`, `titlesPast`,
`employersPast` and `followedCompanies`, at create and on the targeting update: off, either naming
one is refused with a 400 before anything is sent to LinkedIn.

`LINKEDIN_ADS_LIST_TARGETING_FACETS_ENABLED` defaults to `"false"` (#1047) and gates the
`linkedInConfig.targeting` facets `memberBehaviors`, `buyerGroups`, `companyCategory` and
`growthRate` the same way.

`LINKEDIN_ADS_LEAD_GEN_ENABLED` defaults to `"false"` (#664) and gates LinkedIn Lead Gen Form
campaigns: `linkedInConfig.objective` `"lead_generation"`, `linkedInConfig.leadGenForm` and
`linkedInConfig.leadGenCallToAction`, and the `linkedin-ads/lead-forms` picker. Off, a create
naming any of them is refused with a 400 before a job exists and the picker answers 400; nothing
else changes.

`LINKEDIN_ADS_CAMPAIGN_GROUP_SELECTION_ENABLED` defaults to `"false"` (#1066) and gates
`linkedInConfig.campaignGroupId` and the `linkedin-ads/campaign-groups` picker. Off, a create
naming a group is refused with a 400 before a job exists and the picker answers 400.

`REDDIT_TEXT_ADS_ENABLED` defaults to `"false"` (#1215) and gates `redditConfig.textBody`, one Reddit text (free-form) ad.
The post shape has never been sent live, so a paused create comes first. Only exactly `"true"` enables it; off, a create
naming it is refused with a 400 before a job exists. Not role-gated.

`LINKEDIN_ADS_CAROUSEL_ENABLED` defaults to `"false"` (#665) and gates `linkedInConfig.format`
`"carousel"` with `linkedInConfig.carouselCards` and `carouselIntroText`: a CAROUSEL campaign whose
carousel dark post has not been exercised against a live LinkedIn account. Only exactly `"true"`
enables it; off, a create naming it is refused with a 400 before a job exists. Not role-gated.

`LINKEDIN_ADS_DOCUMENT_ENABLED` defaults to `"false"` (#665) and gates `linkedInConfig.format`
`"document"` with `linkedInConfig.documentAssetId`, `documentTitle` and `documentIntroText`: a
document ad whose Documents API upload and post have not been exercised against a live LinkedIn
account. Only exactly `"true"` enables it; off, a create naming it is refused with a 400 before a
job exists. Not role-gated beyond what a lead generation create already requires.

`LINKEDIN_ADS_GATED_DOCUMENT_CTA_ENABLED` defaults to `"false"` (#886). On, a gated document's
creative is sent with `leadgenCallToAction.label` `UNLOCK_FULL_DOCUMENT` (LinkedIn's one gated
document button) in place of `leadGenCallToAction`; off, the label is sent as before. Only exactly
`"true"` enables it. It changes nothing for any other format.

`LINKEDIN_ADS_TARGET_COST_ENABLED` defaults to `"false"` (#674) and is the same kind of gate for
`linkedInConfig.bidding.targetAmount`: automatic bidding with a target, sent as the campaign's
`unitCost` beside `MAX_CLICK` or `MAX_CONVERSION` with `costType` `CPM`. LinkedIn's documentation
does not describe `unitCost` on a `MAX_*` campaign and this service has not created one, so it stays
off until a paused probe create shows LinkedIn holding the amount as the target. Only exactly
`"true"` enables it; off, a create naming `targetAmount` is refused with a 400 before a job exists.

`LINKEDIN_ADS_MONITOR_CREATIVES_ENABLED` defaults to `"false"` (#693) and gates the LinkedIn
account monitor's creative counts: a read-only creatives finder walk over the account's ACTIVE
campaigns (50 per call, at most 20 calls per read) that raises the HIGH "No ad creatives" action
item. It stays off until one live monitor read shows the finder attributing each creative to its
campaign; a listing that does not is unknown and raises nothing. Only exactly `"true"` enables it;
off, the monitor makes no creatives call.

`LINKEDIN_ADS_REACH_ENABLED` defaults to `"false"` (#931) and gates LinkedIn reach and frequency:
one more read-only Ad Analytics call (`approximateMemberReach`) on the account monitor and the
per-creative read, after the main read succeeds. A failed or untrusted answer leaves reach and
frequency absent and never fails the read. Only exactly `"true"` enables it; off, no reach call is
made. The engagement counts (video, landing page, document, total engagements) are not gated.

`LINKEDIN_ADS_MEMBER_METRICS_ENABLED` defaults to `"false"` (#1008) and gates LinkedIn new follows
and profile clicks: one more read-only Ad Analytics call (`memberFollows`, `memberProfileClicks`)
on the account monitor and the per-creative read, after the main read succeeds. A rejected field,
a failed or an untrusted answer leaves both counts absent and never fails the read. Only exactly
`"true"` enables it; off, no call is made.

`LINKEDIN_ADS_AUDIENCE_VALUE_NAMES_ENABLED` defaults to `"false"` (#887) and gates naming the
LinkedIn audience read's industry and country values: after the read succeeds, one read-only
`adTargetingEntities?q=urns` call per 50 uncached URNs fills each bucket's `value_name` (names
cached 6 hours per process). A lookup that fails leaves `value_name` absent and never fails the
read. Only exactly `"true"` enables it; off, the read makes no extra call.

`LINKEDIN_ADS_AUDIENCE_FORECAST_ENABLED` defaults to `"false"` (#985) and gates the LinkedIn
audience forecast (`POST .../linkedin-ads/audience-forecast`): the create's targeting pre-flight,
then one read-only `audienceCounts` call. Off, the endpoint answers 400 before any credential is
resolved. Only exactly `"true"` enables it.

`LINKEDIN_ADS_SUGGESTED_BID_ENABLED` defaults to `"false"` (#1005) and gates the forecast's
`bid_pricing`: one read-only `adBudgetPricing` call on the create's ad account. Off, a forecast
naming `bid_pricing` answers 400 before any credential is resolved. Only exactly `"true"` enables it.

`SURVEY_SEQUENCE_WORKFLOW_ID` is a plain value defaulting to `""`, which selects the in-code
default `1841232183`: the LF Research survey-promo workflow a survey send series
(`send-workflows`) is copied from when a request names none. That id exists only in the LF
portal, so a deployment whose projects connect other portals should set its own; a request
naming `source_workflow_url` overrides it either way.

`REDDIT_METRICS_ENABLED` is likewise a plain (non-secret) value, defaulting to
`"false"`. It is a feature gate rather than a credential: the Reddit reporting
contract this service implements follows Reddit's official public OpenAPI document
but has NOT been exercised against a live ad account (LFXV2-3282) — behaviour the
schema cannot express, such as zero-activity rows and the account's attribution
window, is still unconfirmed — so the metrics read is shipped disabled and a
cluster must opt in explicitly. The gate fails closed:
any value other than exactly `"true"` (including an empty string, `"1"`, or
`"TRUE"`) leaves the capability off, so a typo in a values override cannot
accidentally enable an unverified integration. The env var is read per call
(`RedditDispatcher.ReadMetrics`), not at construction, so flipping it needs a
pod restart to pick up the new `app.environment` value but no rebuild — and the
disabled path costs one env read. With the gate off the read returns
`ErrMetricsUnsupported`, which the service maps to the same 400 a platform with
no metrics adapter at all returns. The same flag, read the same way, also gates the
Reddit audience and keyword performance reads (`GET /projects/{project_id}/reddit-ads/audience`
and `.../reddit-ads/keywords`, `RedditDispatcher.AudienceEnabled` / `KeywordsEnabled`,
LFXV2-2665), which run on the same reporting operation with breakdowns: off, each answers 400 "not supported" before the project's
campaign scope is looked up or Reddit is contacted.

`MICROSOFT_METRICS_ENABLED` is the same kind of gate on the same terms, and defaults
to `"false"` for the same reason: the Microsoft Advertising v13 Reporting contract
was implemented from Microsoft's published documentation and has NOT been exercised
against a live ad account (LFXV2-3260). It fails closed identically — only exactly
`"true"` enables the read — and is likewise read per call
(`MicrosoftDispatcher.ReadMetrics`), so flipping it needs a pod restart but no
rebuild. Microsoft's pipeline has more surface to be wrong about than any other
platform's: an asynchronous submit/poll/download returning a zipped CSV rather than
one synchronous JSON GET. With the gate off, a Microsoft metrics read returns the
same 400 as Reddit's.

`MICROSOFT_SHARED_NEGATIVE_LISTS_ENABLED` gates `microsoftConfig.sharedNegativeKeywordListIds` at
create (#563) the same way, defaulting to `"false"`: the `GetSharedEntities` pre-create read and the
`SetSharedEntityAssociations` write are built from the v13 reference and have not been sent live.
Only exactly `"true"` enables it, read per call; off, a create naming it is a 400 before any job
exists, and Dispatch refuses it again before any Microsoft call.

`MICROSOFT_AD_GROUPS_ENABLED` gates `microsoftConfig.adGroups` (#563 gap 12) on the same terms,
defaulting to `"false"`: a create with several ad groups has not been exercised live. Each
per-group field also stays behind its single-group flag.

`MICROSOFT_STRUCTURED_SNIPPETS_ENABLED` gates `microsoftConfig.structuredSnippets` at create (#563)
on the same terms, defaulting to `"false"`: the `StructuredSnippetAdExtension` shape is from the v13
reference and has not been sent live.

`MICROSOFT_LOGO_EXTENSION_ENABLED` gates `microsoftConfig.logoAssetId` and `logoBusinessName` at
create (#563) on the same terms, defaulting to `"false"`: the `Image1x1` upload and the
`LogoAdExtension` shape are from the v13 reference and have not been sent live.

`MICROSOFT_REMARKETING_LISTS_ENABLED` is a gate of the same kind on the same terms, defaulting to
`"false"` (#563): the remarketing-list picker read
(`GET /projects/{project_id}/microsoft-ads/remarketing-lists`) is built from the Campaign
Management v13 `GetAudiencesByIds` reference and has not been exercised live. Only exactly
`"true"` enables it, read per call; off, the read answers 400 "not supported" before Microsoft is
contacted.

`MICROSOFT_CONVERSION_GOALS_ENABLED` gates `microsoftConfig.conversionGoalIds`, the conversion
bidding strategies (`bidding.strategy` `maxConversions` / `targetCpa`) and the conversion-goal
picker read (#563 gap 7) on the same terms, defaulting to `"false"`: the `GetConversionGoalsByIds`
pre-create read, `Campaign.GoalIds` and `MaxConversionsBiddingScheme` are from the v13 reference and
have not been sent live. The picker route is on the gateway's `marketing-ops-api` rule.

`TWITTER_METRICS_ENABLED` is the third gate of this kind, defaulting to `"false"`, and it
covers BOTH X Ads features built on stats jobs (LFXV2-2665) — the ACCOUNT MONITOR and the
AUDIENCE READ (`twitter-ads/audience`, `twitterAudienceEnabled` in
`internal/dispatch/twitter_audience.go`, checked by the orchestrator before the scope lookup):
their asynchronous stats-jobs contract
(`active_entities`, job create, job status, a downloaded gzip results file) follows X's
published documentation and has NOT been exercised against a live X Ads account. Only exactly
`"true"` enables it, read per call (`twitterMonitorEnabled` in
`internal/dispatch/twitter_monitor.go`); off, the monitor and the audience read answer the same
400 as a platform without them. X's per-campaign metrics read is not behind it. The flag is safe
at ANY replica count. The audience read's per-account budget of outstanding stats jobs (12 of X's
100 concurrent jobs per account) is kept in a Postgres ledger every replica shares
(`postgres.XStatsJobLedger`, table `x_stats_job_slots`, migration 000064 — the Reddit reporting
ledger's design, #380), so any pod serves the read and the account-wide total holds; it fails
closed (503, `domain.ErrXStatsJobLedgerUnavailable`) when Postgres cannot be asked. The account
monitor's jobs are bounded by its saved report in Postgres (one pending report per key), collected
by its persisted id on whichever pod serves the next read, so it never needed a single owner
either; the check-then-mark race (two concurrent reads of one key both submit, the loser's up to
10 jobs left for X to expire) can now occur across pods as well as within one. The per-pod write pacer still spaces each pod's stats-job POSTs; a cross-replica burst is
answered by X with a 429 that fails that read (a stats-job POST is not retried), never by
over-spending the job budget.

History: the X stats-job features first carried a render-time `fail` above one replica, then
(#381) a `templates/NOTES.txt` warning (`lfx-v2-campaign-service.xStatsMultiReplica` in
`templates/_helpers.tpl`), because their budget was per process and a per-account Postgres
advisory LEASE (`postgres.StatsJobLease`) let only one pod create stats jobs — the others answered
the audience read 503 and skipped monitor submissions, about two thirds of requests at three
replicas. The ledger replaced the lease, and the warning and its helper were removed with it; the
chart pins that every multi-replica render with the flag on succeeds, carries the requested
`spec.replicas`, and that no template carries the old warning
(`TestDeploymentAllowsMultipleReplicasForXStatsJobs`). Nothing polls either X stats-job path (the
#381 audit still holds: no ticker, cron or subscriber in `internal/` or `cmd/` reaches
`ConnectionService.MonitorTwitterAdsAccount` or the audience read, the `lfx-self-serve`
Monitoring tab reads the X panel only on a user action, and `lfx-v2-argocd` defines no CronJob
for this service; the one loop is `cmd/verify-metrics -poll-interval`, an operator CLI).

The chart therefore has NO replica guard. A second one, refusing more than one replica
unconditionally over the Reddit reporting budget, was added and then retired; the chart pins the
opposite (`TestDeploymentAllowsMultipleReplicasForReddit`), because a render-time `fail`
stopped ArgoCD generating the manifest at all for a production deployment that runs three
replicas, holding up every unrelated change to this service.

The constraint it was protecting was real, and is now met at runtime instead (#380). The Reddit
reporting budget (`internal/platform/reddit/report_budget.go`, 45 of an ad account's 60 report
requests a minute) WAS a per-process ledger, so N replicas each carried a separate 45. It is now a
SHARED ledger in Postgres (`postgres.RedditReportLedger`, table `reddit_report_slots`, migration
000055): slot rows counted and inserted under a per-account transaction advisory lock on the
database's clock, so the 45 holds account-wide at any replica count. It fails closed — when
Postgres cannot be asked, a Reddit report attempt is refused (503) rather than sent unbudgeted. `REDDIT_METRICS_ENABLED` does not
bound it: that flag gates only the Reddit metrics and audience reads, while the Reddit account
monitor (`connection-reddit-ads/account-monitor` → `ConnectionService.MonitorRedditAdsAccount` →
`RedditDispatcher.readAccountMonitor`) is ungated and always routed. (Gating the monitor behind
the flag was rejected: it is a shipped, flag-free feature with its own alert rules,
`internal/service/rules/monitor_reddit.go`, and gating it would turn its working answer into a
400.) But always *routed* is not always *polling* — no ticker, cron or subscriber in `internal/`
or `cmd/` invokes the monitor or the insight reads, so the old per-process N-fold ceiling was
reachable only by concurrent user traffic, never a sustained rate.

The shared ledger is a sliding window of slot rows, not a refilling token bucket: a bucket of 45
refilled at 45 a minute admits up to 90 inside one 60 s window, past Reddit's 60. Two shortcuts
that were considered before it do not work and should not be proposed: a per-account lease (as the X stats
jobs once used) makes non-owner pods REFUSE, which is not tolerable on a user-facing endpoint — X
later replaced its lease with a shared ledger too; and dividing the 45 by the replica
count leaves 15 at three replicas, below the 24 a single audience read
(`MaxReportCampaigns` 8 × 3 breakdowns) already needs.

The pod template carries the Prometheus scrape annotations by default (LFXV2-3221):
`prometheus.io/scrape` and `prometheus.io/path` come from `values.yaml`, while
`prometheus.io/port` is rendered from `service.port` in the TEMPLATE rather than
hardcoded in values, so the scrape port cannot drift from the port the container
listens on. `prometheus.io/port` is RESERVED: the template omits that key from the
user's `podAnnotations` before merging, so setting it there has no effect and cannot
render a duplicate annotation whose value would win. A deployment that overrides
`podAnnotations` replaces the map and must re-declare the other scrape keys. `/metrics` is scraped on the pod IP and is deliberately
absent from the HTTPRoute and RuleSet, exactly like the health probes.

Probes: `livez` restarts a hung process (never touches the DB); `readyz` gates
traffic on DB connectivity. The `startupProbe` on `/readyz` carries a ~90s
`failureThreshold` budget for a database cold start. This budget is meaningful
because the process does NOT exit when the DB is unreachable at boot — the
container boots in 503 mode and retries the pool in the background (see the
`internal/container` concept), so `/readyz` stays 503 and the pod is kept alive
across the window rather than crash-looping.

**Rollout strategy is `Recreate`, and the chart pins `Replace=true` to make that
deployable.** The Deployment sets `strategy.type: Recreate` (not the RollingUpdate
default) because this service runs its own schema migrations at boot and a
backward-incompatible one — `000014` dropping `UNIQUE (brief_id, platform)` — must not go
live while the previous pod still serves writes; RollingUpdate surges the new pod before
terminating the old, Recreate orders it the other way.

That ordering holds at ANY replica count — the controller scales the old ReplicaSet to zero
and waits for every pod to terminate before scaling up the new one — so the guarantee does not
rest on running a single replica. What DOES scale with replica count is the cost: at the three
replicas deployments run, every rollout takes the service to zero pods for the migration
window, a full restart rather than a brief gap on the only pod. The `podDisruptionBudget`
(`minAvailable: 2` in production) does not soften this: the Deployment controller DELETES those
pods rather than evicting them, and a PDB constrains only evictions. `/readyz` gates traffic
until migrations finish, so the window is a hard outage, not a period of errors. Moving
migrations to a PreSync Job is what retires this and lets RollingUpdate return.

The catch is the cutover: flipping
an EXISTING Deployment from RollingUpdate to Recreate is rejected by the API server with
`spec.strategy.rollingUpdate: Forbidden: may not be specified when strategy type is
'Recreate'`. The old object carries a `strategy.rollingUpdate` block the API server
DEFAULTED (maxSurge/maxUnavailable 25%) when it was RollingUpdate; that block is owned by
no field manager, so ArgoCD's server-side-apply sync will not strip it, and it may not
coexist with `type: Recreate`. This failure is scoped to a **pre-existing** Deployment:
it only arises when an object first created as RollingUpdate is flipped to Recreate. A
freshly created Deployment emits `type: Recreate` directly and never gets a defaulted
`rollingUpdate` block, so `Replace=true` is a one-time need per pre-existing environment,
not a standing requirement. The metadata annotation
`argocd.argoproj.io/sync-options: Replace=true` resolves this by making ArgoCD apply the
Deployment with `kubectl replace` rather than a merge/SSA patch — a full replace discards
the orphaned defaulted field, so the flip self-heals with no manual `kubectl patch`. The
chart MERGES `Replace=true` into any operator-supplied `sync-options` (that annotation is
one comma-separated value, so a bare literal ahead of `.Values.annotations` would be a
duplicate map key an override silently wins, dropping `Replace=true` and reopening the
failure) — an operator's own options are kept and `Replace=true` is always present. The
two settings are a unit: `Recreate` without `Replace=true` reopens the forbidden-cutover
failure, so `parity_test.go` pins both: `TestDeploymentUsesRecreateStrategy` asserts
`type: Recreate` and `Replace=true` on the default render, and
`TestDeploymentMergesReplaceIntoOperatorSyncOptions` asserts the merge preserves an
operator sync-option under one key and stays idempotent. A manual
one-shot recovery, if ever needed, is
`kubectl patch ... --type=merge -p '{"spec":{"strategy":{"type":"Recreate","rollingUpdate":null}}}'`
— it must set `type` and null `rollingUpdate` in ONE write, because a bare remove of
`rollingUpdate` while `type` is still RollingUpdate is immediately re-defaulted.

**`Replace=true` is a transitional workaround, not an invariant.** A full replace makes
ArgoCD PUT this Deployment on every sync rather than apply it, which costs two things an
ordinary apply does not: a field present on the LIVE object but omitted from the rendered
manifest is removed, and server-side-apply field-ownership conflict detection is bypassed,
so a value another controller owns is overwritten rather than flagged. `spec.replicas` is
the concrete case here — the chart pins it AND the ArgoCD Application sets
`ignoreDifferences: /spec/replicas` with `RespectIgnoreDifferences=true`, so an ordinary sync
leaves an out-of-band `kubectl scale` or an external HPA's value alone, but a full replace
overwrites it back to `replicaCount` — which, since deployments set their own (production sets
three), is the value their own values file carries, not the chart default. That is low risk today
(no HPA in the chart), but nothing reminds anyone to remove it. It is
retired once schema migrations move out of pod boot into a PreSync Job, after which the
Deployment returns to RollingUpdate and both the strategy override and the annotation are
dropped — the cutover hazard the pairing exists to prevent no longer exists once no pod
migrates the shared schema at boot.

**Rolling back is not the deploy run backwards.** `pool.go` only ever calls `m.Up()`,
so reverting the image leaves the schema at whatever version the newer binary migrated it
to. That is harmless for a migration that only ADDS a column the old code ignores, and it
is not harmless for one that adds a CONSTRAINT the old code has no error mapping for: the
old binary meets a 23505 it was never written to see and answers 500 where the new one
answers 409. The audience build lease (`000018`) is the current example.

So for `000018` the order is **database first, then image**: run its `.down.sql` (via
`migrate ... goto 17`) while the new image is still serving, then roll the Deployment
back. The reverse order leaves a window whose length is however long the rollback takes
to notice. `000018`'s down uses `DROP INDEX CONCURRENTLY` precisely so the drop does not
block writes from the pod still serving during that window.

**Database-first is a property of the individual down migration, not a rule for the
repo.** It is safe exactly when the down is benign to the binary STILL SERVING during the
window — and database-first is the ordering that maximises that window, so a down that is
not benign is worst run first. `000018` qualifies: dropping the lease returns the new
binary to the old behaviour (two concurrent builds for one brief each create a full set of
HubSpot lists) without breaking any statement it issues. Others plainly do not.
`000005_create_campaign_audiences_table.down.sql` does `DROP TABLE campaign_audiences`,
and `000015_brief_actor_columns.down.sql` drops `created_by` / `updated_by` on
`campaign_briefs` — both remove schema the current binary reads and writes, so running
either ahead of the image rollback turns the whole window into 500s. (`000015`'s own
header already says it exists for migration symmetry, not as a routine operation: the
actor is recorded nowhere else, so its down destroys the audit trail outright.) Rollback
ORDER has to be decided per migration, and for a multi-version `goto` per migration
CROSSED — `goto 17` from 18 runs one down; `goto 4` runs fourteen, and the order is only
as safe as the least benign of them.

Two things this does not mean. It is not an argument for skipping the down migration and
leaving the constraint in place, which trades a documented procedure for a silent
error-surface regression. And it is not a claim that the newer schema is what makes the
old binary unsafe — the old binary's behaviour on the old schema is by definition what
rolling back is asking for, including whatever the new constraint existed to prevent.

An image-only rollback is also why a contract migration waits for the code it relies on to
be a release old, not just present. The campaigns slot index (`000022`'s
`uq_campaigns_brief_platform_variant_live`) is dropped by `000051` one release AFTER the per-slot
adopt/claim advisory lock ships (LFXV2-2023): the binary before the lock takes no slot lock, so
if the drop shipped with the lock, rolling the image back would leave that binary's adopt free
to race a slot-2 claim on a schema with nothing else to stop it. Staged a release apart, the
binary a rollback returns to either still has the index or already takes the lock. That also
means the lock release must BOOT on the contracted schema, not just behave on it: startup runs
`postgres.Migrate`, and the pool is closed on any error from its required-index check. So the
lock release lists the legacy index in `requiredIndexes` as `optional` — absent is a healthy boot —
and the release that ships `000051` removes the entry (and the `optional` mechanism) altogether.
The four-column `uq_campaigns_brief_platform_variant_slot_version_live` stays required throughout
and its absence still fails startup with `ErrMissingRequiredIndex`. Pinned live by
`TestMigrateRefusesADroppedDispatchIndex`. Rolling back `000051` itself (its down re-creates the
index) fails once any slot holds two live campaigns; resolve the extra versions by hand first.
The lock release reaches that check at all only because `postgres.Migrate` starts on a CLEAN
schema recorded exactly one version newer than the image (here `000051`, so the image rolled
back to must embed migrations through `000050`; #260's own release, which stops at `000046`, is
too far behind and refuses to boot) without migrating it or
rewriting its version — golang-migrate's `Up()` would otherwise refuse the unknown version first —
while still running the invalid- and required-index checks; a DIRTY newer schema, or a clean one
two or more versions ahead, is still refused. That leans on expand/contract — every release must
stay compatible with the next release's schema — since nothing marks a newer migration as
compatible. Pinned live by
`TestMigrateStartsOnACleanSchemaNewerThanThisImage`.

One limitation of that rollback is stated rather than engineered away. Dropping the index lets
the N-1 binary's `new_version` succeed at slot 2 and above, and that binary predates `000051`'s
allocation safeguards: it numbers from the latest LIVE row, claims without refusing a used
deleted version, and deletes without the slot lock. So while the image is rolled back to the
`000050` release, a `new_version` on a slot whose latest version was deleted reuses that version
and its platform name (on Microsoft, the name lookup returns the deleted upstream campaign).
Operators should not send `new_version` for such a slot until the image is rolled forward. First
creates, re-dispatches, and `new_version` on slots with no deleted version are unaffected.

**Rolling back past the multi-campaign release (cs-1, `000054`).** `000054` only ADDS two
nullable columns (`campaigns.funnel_stage`, `campaigns.tactic`) and their CHECKs, so the image
before it boots on the new schema (one version newer, clean — see above) and never reads or
writes them; leave the schema in place. What an image-only rollback DOES lose is the duplicate
protection this release added to `new_version`: the older binary ignores
`expected_slot_versions`, so a repeat of a `new_version` request (a double click after the job
finished, a reload, a second tab) creates ANOTHER campaign, and it ignores `funnel_stage` and
`tactic`, so campaigns it creates are unlabelled. The runbook is therefore, in order:

1. **Turn off the self-serve multi-campaign flag first** — remove every platform from
   `LFX_CUTOVER_CAMPAIGN_SERVICE_MULTI_CAMPAIGN_PLATFORMS` (argocd values) and let self-serve roll,
   so no `new_version` request is sent while the older image serves.
2. **Resolve in-flight labelled Microsoft rows.** The older image composes Microsoft names without
   the stage token, so a labelled row it later re-dispatches (a cleared stuck claim, a retained
   partial) would miss its `| ToFU |`-named upstream campaign and create a duplicate. List them —
   `SELECT id, brief_id, slot_version, status, platform_campaign_id FROM campaigns WHERE platform =
   'microsoft-ads' AND funnel_stage IS NOT NULL AND status NOT IN ('created', 'created_degraded',
   'deleted')` — and settle each (confirm the upstream campaign and record it, or delete the row)
   before the rollback, and do not clear any such claim while rolled back.
3. Then roll the campaign-service image back.
4. Do NOT run `000054`'s down unless the labels are being abandoned: it always applies, and it
   discards every stored stage and tactic (a Microsoft campaign created with a stage keeps the
   stage token in its upstream name, which is then the only record of it).

Rolling forward again needs no data step: labelled rows keep their labels, and rows created while
rolled back are unlabelled (legacy).

**Deploying `000056` (composite tenant FK on `campaigns`, #534).** Before the rollout, run
`SELECT count(*) FROM campaigns c JOIN campaign_briefs b ON b.id = c.brief_id WHERE b.project_id
<> c.project_id` against the production database; it must be 0. A nonzero count makes `000056`
refuse (it never rewrites data), and the refusal leaves the version recorded as 56 DIRTY, so every
new pod fails at boot with `ErrDirty` and a restart does not retry it. Recovery, in order: confirm
the schema still has `campaigns_brief_id_fkey` and no `campaigns_brief_project_fkey` (the file is
one transaction, so it rolled back), resolve each mismatched row by hand, run `migrate force 55`
against the database, then restart the pods. A briefly busy table does NOT cause this: the ADD
retries lock timeouts and deadlocks with a 2s lock timeout per attempt, giving up its lock-queue
place between attempts. The 2s bounds lock ACQUISITION, not total time: failed attempts add up to
about 45s at most, and on top of that the successful attempt holds SHARE ROW EXCLUSIVE on both
tables while it validates every existing `campaigns` row, so writes wait for that scan too (reads
never wait). The scan and the precheck have no time limit of their own and scale with the table,
so check `SELECT count(*) FROM campaigns` before deploying. Giving up after 15 failed attempts also leaves version 56 dirty. Recover the same way: end the blocking transaction (find it in
`pg_stat_activity`), `migrate force 55`, restart. Rolling back past `000056` needs
no schema step: the older image writes only matching pairs, so leave the composite key in place.

**Rolling back past the Google multi-campaign release (cs-2).** No migration: cs-2 only adds
`google-ads` to the `new_version` and label allowlists and makes Google's budget, campaign and ad
group names carry the claimed row's slot suffix (`<brief>-2`), stage token and tactic. The image
before it refuses `new_version`, `funnel_stage` and `tactic` for Google with a 400, and composes
every Google name with the bare brief id and no label segments. In order:

1. **Remove `google-ads` from `LFX_CUTOVER_CAMPAIGN_SERVICE_MULTI_CAMPAIGN_PLATFORMS`** (argocd
   values) and let self-serve roll, so it stops offering a second or labelled Google campaign that
   the older image would refuse.
2. **Resolve non-terminal slot ≥2 and labelled Google rows.** The older image would re-dispatch
   such a row (a cleared stuck claim, a retained partial) under slot 1's legacy names: on slot ≥2
   that is DUPLICATE_CAMPAIGN_NAME against slot 1, a DUPLICATE_NAME budget reuse looking up slot
   1's budget name, or `adoptExisting` adopting slot 1 as the second campaign; on a labelled slot 1
   it misses the `| ToFU | …`-named upstream campaign and creates a duplicate. List them —
   `SELECT id, brief_id, variant, slot_version, status, platform_campaign_id FROM campaigns WHERE
   platform = 'google-ads' AND (slot_version > 1 OR funnel_stage IS NOT NULL OR tactic IS NOT NULL)
   AND status NOT IN ('created', 'created_degraded', 'deleted')` — and settle each (confirm the
   upstream campaign and record it, or delete the row) before the rollback, and do not clear any
   such claim while rolled back. Completed rows are unaffected: they are read and toggled by id,
   and a plain retry reuses the slot's LATEST live row (slot 2 included) rather than recomposing
   a name, so they are never re-dispatched.
3. Then roll the campaign-service image back.

Rolling forward again needs no data step.

**Rolling back past the Reddit and Meta multi-campaign release (cs-3).** No migration: cs-3 only
adds `reddit-ads` and `meta-ads` to the `new_version` and label allowlists and makes their
8-segment campaign names carry the claimed row's stage (segment 8), tactic and `#<slot>` token
(segment 5). The image before it refuses `new_version`, `funnel_stage` and `tactic` for Reddit
and Meta with a 400, and composes every Reddit and Meta name in its legacy form (`Intent`, Reddit
`ToFU`, Meta `MoFU`). In order:

1. **Remove `reddit-ads` and `meta-ads` from `LFX_CUTOVER_CAMPAIGN_SERVICE_MULTI_CAMPAIGN_PLATFORMS`**
   (argocd values) and let self-serve roll, so it stops offering a second or labelled Reddit or
   Meta campaign that the older image would refuse.
2. **Resolve non-terminal slot ≥2 and labelled Reddit and Meta rows.** The older image would
   re-dispatch such a row (a cleared stuck claim, a retained partial) under the legacy name.
   Neither platform refuses a duplicate name, so that creates a second paid campaign, named exactly
   like slot 1's, which the data pipeline then merges with slot 1 (its key is a hash of the 8
   segments). List them — `SELECT id, brief_id, platform, slot_version, status,
   platform_campaign_id FROM campaigns WHERE platform IN ('reddit-ads', 'meta-ads') AND
   (slot_version > 1 OR funnel_stage IS NOT NULL OR tactic IS NOT NULL) AND status NOT IN
   ('created', 'created_degraded', 'deleted')` — and settle each (confirm in the ad account
   whether a campaign exists under the row's labelled name and record it, or delete the row)
   before the rollback, and do not clear any such claim while rolled back. Completed rows are
   unaffected: they are read and toggled by id, and a plain retry reuses the slot's LATEST live
   row rather than recomposing a name.
3. Then roll the campaign-service image back.

Rolling forward again needs no data step.

**Rolling back past the LinkedIn and X multi-campaign release (cs-4).** No migration: cs-4 only
adds `linkedin-ads` and `twitter-ads` to the `new_version` and label allowlists and makes their
8-segment campaign names carry the claimed row's stage (segment 8), tactic and `#<slot>` token
(segment 5, after `Prospecting`). The image before it refuses `new_version`, `funnel_stage` and
`tactic` for LinkedIn and X with a 400, and composes every LinkedIn and X name in its legacy form
(`Prospecting`, `MoFU`). Both clients REUSE a campaign by that name on create, so the older image
is more dangerous here than on Reddit or Meta. In order:

1. **Remove `linkedin-ads` and `twitter-ads` from `LFX_CUTOVER_CAMPAIGN_SERVICE_MULTI_CAMPAIGN_PLATFORMS`**
   (argocd values) and let self-serve roll, so it stops offering a second or labelled LinkedIn or
   X campaign that the older image would refuse.
2. **Resolve non-terminal slot ≥2 and labelled LinkedIn and X rows.** The older image would
   re-dispatch such a row (a cleared stuck claim, a retained partial) under the legacy name. On
   an UNLABELLED slot ≥2 row that name is slot 1's, so the older client's by-name lookup FINDS
   slot 1's live campaign and binds slot 2 to it — on LinkedIn it then creates slot 2's creatives
   under slot 1's campaign; on X it finds slot 1's line item by its (token-free) name under that
   campaign and attaches slot 2's promoted tweet to it. On a LABELLED row (any
   slot) the legacy name matches no labelled campaign, so it misses the campaign the row already
   created and creates a duplicate under the legacy name (which, for a labelled slot ≥2 row, can
   equal slot 1's and be reused as above). List them — `SELECT id, brief_id, platform,
   slot_version, status, platform_campaign_id FROM campaigns WHERE platform IN ('linkedin-ads',
   'twitter-ads') AND (slot_version > 1 OR funnel_stage IS NOT NULL OR tactic IS NOT NULL) AND
   status NOT IN ('created', 'created_degraded', 'deleted')` — and settle each (confirm in the ad
   account whether a campaign exists under the row's labelled or `#<slot>` name and record it, or
   delete the row) before the rollback, and do not clear any such claim while rolled back.
   Completed rows are unaffected: they are read and toggled by id, and a plain retry reuses the
   slot's LATEST live row rather than recomposing a name.
3. Then roll the campaign-service image back.

Rolling forward again needs no data step.

Independently of any rollback: before clearing a stuck claim on a labelled Google or Microsoft row,
confirm in the ad account whether that attempt created a campaign. A later request that re-claims
the cleared slot carries its OWN labels, so its name differs from the cleared attempt's and the
platform's duplicate-name refusal no longer catches the repeat. The same holds for a labelled
LinkedIn or X row, where it is the client's reuse-by-name lookup that no longer finds the cleared
attempt's campaign.

See [charts/lfx-v2-campaign-service/templates/deployment.yaml](../../../charts/lfx-v2-campaign-service/templates/deployment.yaml).
