---
type: "Architecture Doc"
title: "Meta Ad Preview"
description: "A read-only endpoint that returns the address of Meta's preview of one existing ad in one ad format: the ad proven to belong to the ad set, campaign and connected ad account first, Meta's HTML reduced to one checked iframe address, and that address never logged, stored or cached."
resource: "internal/dispatch/meta_ad_preview.go"
---

# Meta Ad Preview

`GET /projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/meta-ad-sets/{ad_set_id}/ads/{ad_id}/preview?format=…`
(`get-meta-ad-preview`, #1132), `campaign_manager`. Only GETs are sent to Meta and nothing is stored, so
there is no feature flag, like [the ad listing](meta-ads.md) it sits beside. It previews ads that exist;
a preview before create would first have to upload the media.

## Order

1. Service: `ad_set_id`, `ad_id` and `format` (400), the row (the only campaign 404), the capability
   (`service.MetaAdPreviewer`, Meta only, 400), no platform campaign id (409).
2. Dispatcher: the stored campaign id (409), then `metaAdSetScope`: unknown provenance or another ad
   account is 409 with no request.
3. `GetAdState` must report this ad set, this campaign and the connection's account
   (`ErrMetaAdNotInAdSet`, 409). Adopted campaigns are allowed, and any ad status.
4. `GetAdPreview`: `GET /{ad_id}/previews?ad_format=…`.

## Formats

`model.MetaAdPreviewFormats` names them and `adPreviewFormats` maps them to Meta's values:

| `format` | `ad_format` |
|---|---|
| `facebook_feed` | `MOBILE_FEED_STANDARD` |
| `facebook_feed_desktop` | `DESKTOP_FEED_STANDARD` |
| `facebook_stories` | `FACEBOOK_STORY_MOBILE` |
| `facebook_reels` | `FACEBOOK_REELS_MOBILE` |
| `instagram_feed` | `INSTAGRAM_STANDARD` |
| `instagram_stories` | `INSTAGRAM_STORY` |
| `instagram_reels` | `INSTAGRAM_REELS` |

Audience Network and the placements of #1145, which a create can also choose, have no format here.

## The preview address

Meta answers with an HTML snippet, which is never passed on. `parseAdPreview` accepts one `iframe`
element and nothing else, and takes its unescaped `src`. That must be `https`
on `www.facebook.com`, the one host Meta's documented examples show, with no userinfo or port. `width`
and `height` are returned when they are plain pixel counts from 1 to 10000.

The address may grant access to the preview. It is in no error or log line, it is not stored, and the
response has `Cache-Control: no-store`. A Meta refusal whose message holds markup or an address, or is not
a Graph error message, is reported without the message (`withoutPreviewText`).

## Failures

`classifyMetaAdSetError` with verb `preview_ad`, log and upstream metric op `read_meta_ad_preview`. Not
exactly one row (Meta's page does not say how many a dynamic creative ad, #1154, gets), a repeated JSON key, an oversized body, an unusable snippet and any Meta refusal are 503
with a fixed message.

## From Meta's docs only (not verified against a live account)

- [Ad Preview reference](https://developers.facebook.com/docs/marketing-api/reference/adgroup/previews/):
  the edge, the `ad_format` values, and that the iframe is valid for 24 hours.
- [Ad Previews guide](https://developers.facebook.com/docs/marketing-api/generatepreview/): the
  `data[].body` iframe on `www.facebook.com`, that an ad account's previews are visible only to people
  with a role on the ad account, and that a user access token is needed. Whether the connection's token
  is accepted is not verified.
