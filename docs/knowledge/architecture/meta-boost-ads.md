---
type: "Architecture"
title: "Meta Boost Ads"
description: "Meta ads from an existing Page post (#1136), behind META_BOOST_POST_ENABLED: metaConfig.format boost with boostPost makes one paused campaign, ad set and ad whose creative names the post (object_story_id) with the create's UTM parameters as url_tags, after one read proves the connected Page published it, it is public and Meta can promote it; boostInstagramMedia (#1202), behind META_BOOST_INSTAGRAM_ENABLED, does the same for an Instagram post."
tags:
  - meta
  - creative
---

# Meta Boost Ads

`metaConfig.format: "boost"` with `metaConfig.boostPost` (`<page id>_<post id>`) promotes a post that is
already on the connection's Page. The campaign and ad set are the ordinary ones; the variant loop is
replaced by ONE ad. Code: `internal/platform/meta/boost.go` and `internal/dispatch/meta_boost.go`; Meta's
pages are cited in `boost.go`.

## Gate and pre-flight

`META_BOOST_POST_ENABLED` (exactly `"true"`; default off), independent of `META_CAROUSEL_ENABLED`.
`meta.CheckBoost` runs in `PreflightCreate` (synchronous 400), `Dispatch` and the client. It refuses what
an existing post cannot honour, rather than dropping it:

| Input | Why |
|---|---|
| `variants` (copy, images, video, `linkUrl`) | the post is promoted as it is |
| `leadFormId`, `callToAction` | a form and a button are parts of a new post |
| `conversionEvent`, `pixelId`, `customConversionId`, objective `conversions` | nothing proves the post leads to the pixel's site |
| objective `leads` | it sends people to a form or the registration page |
| manual `bidding` | it pays per link click, which Meta allows only with a `call_to_action` |
| `advantageCreative` true | Meta would change the post |

Objectives are `traffic` (default), `engagement` and `awareness`. Targeting, budget, caps, schedule, brand
safety, DSA disclosures, `instagramUserId` and special ad categories are the campaign's or ad set's and
work as before.

## The post read

The Page part of `boostPost` must be the connection's Page, checked before any request. Then one GET, with
the other pre-write reads, asks for the post's id, author and promotion state, never its content. The
create stops with nothing created unless the Page published it, it is published, not made inline for an ad,
not expired and eligible for promotion under this id. A missing answer is not taken as a yes.

A read the token may not make also stops the create. LinkedIn's boost goes on after a 403 because its
creative names the post's author, which is checked afterwards. Meta's creative names only the post id, so
nothing later could show who published the post or that it is public.

## Request

```
POST /act_X/adcreatives  {name, object_story_id, url_tags, instagram_user_id?,
                           degrees_of_freedom_spec?, contextual_multi_ads?}
GET  /{creative}?fields=id,object_story_id,url_tags
POST /act_X/ads          {name, adset_id, creative: {creative_id}, status: PAUSED}
```

`url_tags` holds the UTM parameters, since the post's link is its own. The last two creative fields are
sent, all `OPT_OUT`, only while `META_ADVANTAGE_CREATIVE_ENABLED` is on. Meta documents that it may answer
with an existing creative of the post, hence the read-back: another post, or an answer that does not
confirm this one, means no ad, and other UTM parameters are a warning in Steps.

## Names, reuse and retries

The campaign's Ad Format segment is `Boost`, not `Social`, so a by-name lookup never takes a dark-post
campaign for a boost. A retry of a recorded create is answered from its row, as for every Meta create.
By-name reuse (`ReconcileByName`, set by nothing today) reads the ad set's ads: the ad already promoting
the post is returned, an empty ad set gets one, anything else is refused, and an unreadable list keeps the
partial.

`add-meta-ad` refuses a boost campaign (409). The audience estimate reads the ad set only, so it neither
needs nor judges the format. The ad preview works by ad id.

## Role

`boostPost` is not in `MetaMarketingOpsInputs`. Only a post already public on the Page passes, and every
caller may already publish ads of any copy as that Page. LinkedIn's `boostPost` is not gated either. On the
shared LF Page this lets a project promote another foundation's public post.

`boostInstagramMedia` is not gated either, and its check is weaker: the post's owner is compared with
`instagramUserId`, which comes from the same request, not with anything the connection records. It proves that the two
ids agree, not that the account is this project's, so on the shared connection it reaches any foundation's Instagram
posts that the token can read and Meta accepts.

## Instagram posts (#1202)

`metaConfig.boostInstagramMedia` (a numeric IG Media id) replaces `boostPost`, behind
`META_BOOST_INSTAGRAM_ENABLED`, which does not need `META_BOOST_POST_ENABLED`. It needs `instagramUserId` and a
placement on Instagram, and is refused beside `boostPost` (`checkBoostInstagramInput`). The rest of the refusal table,
the names, reuse and the read-back are shared; `boostRef` carries which creative field names the post.

`checkBoostInstagramMedia` reads `id,owner,media_product_type,boost_eligibility_info` before the first write. The create
stops unless `owner` is `instagramUserId`, the product type is `FEED` or `REELS`, and `eligible_to_boost` is true. Meta's
page does not show the shape of `boost_eligibility_info`; its two fields are from Meta's Business SDK. The reason for an
ineligible post is Meta's text and is not reported.

```
POST /act_X/adcreatives  {name, object_id: <page>, instagram_user_id, source_instagram_media_id, url_tags,
                           degrees_of_freedom_spec?, contextual_multi_ads?}
```

Not live-verified, and a blocker for its flag:

- Whether the connection's token can read the post (Meta lists `instagram_basic` and `pages_read_engagement`), and
  whether `owner` is returned to it: Meta returns it only when the app user created the post.
- Whether `url_tags` apply to an Instagram post, and whether the creative reads them back.
- Whether Meta refuses an Instagram account that is not linked to the ad account, and whether `boostInstagramMedia`
  should need `global_marketing_ops` on the shared connection (see Role). Decide this before the flag goes on.
- Whether Facebook placements accept such a creative, and which of the three objectives do.

## Not live-verified (blocker for META_BOOST_POST_ENABLED)

- Whether the connection's token can read these post fields, and whether `is_published` and
  `is_inline_created` tell an ad-only post from a published one.
- Whether a published post limited to part of the audience is reported as eligible. Its audience is not read.
- Whether `awareness` (REACH) accepts an existing post, and what `traffic` does with a post without a link.
- Whether `instagram_user_id`, `degrees_of_freedom_spec` and `contextual_multi_ads` may accompany
  `object_story_id`.
- Whether a creative Meta reuses keeps its own `url_tags`, and whether the read-back returns
  `object_story_id` (without it no boost gets its ad).
