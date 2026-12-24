---
type: "Architecture"
title: "Meta Carousel Ads"
description: "Meta carousel ads (#550 gap 10), behind META_CAROUSEL_ENABLED: metaConfig.format carousel turns the 2-10 variants into the cards of ONE ad (link_data.child_attachments, each card with its image or video (#1144), headline, description, own UTM link and button; variant 1's primaryText as the one message), checked before any request in PreflightCreate, Dispatch and the client, with one ad counted as the full result."
tags:
  - meta
  - creative
---

# Meta Carousel Ads

`metaConfig.format` is `single` (default, one ad per variant) or `carousel`. A carousel replaces
the per-variant ad loop with ONE ad whose cards are the variants, in order.

## Gate and pre-flight

`META_CAROUSEL_ENABLED` (exactly `"true"`; default off). `checkMetaFormat` runs in
`PreflightCreate` (synchronous 400) and `Dispatch` (not-created refusal): an unknown format, the
gate, a `leadFormId` alongside while its own gate is off or with a card it cannot have (below), and `meta.ValidateCarousel` — 2-10 variants, every card with an image (`imageUrl` or
`imageAssetId`) or a video (`videoAssetId`, below), variant 1's `primaryText` required and every later card's
empty or identical. A variant's `linkUrl` (#1032) has its own gate, `META_CAROUSEL_CARD_LINKS_ENABLED`
(default off), and `meta.CheckCardLinks` refuses one outside a carousel or one that breaks the
registration URL's rules (absolute https, no credentials). `format` is type-checked with the other metaConfig strings. The client
re-runs `NormalizeFormat`, `CheckCarouselLeadForm`, `ValidateCarousel` and `CheckCardLinks` before any request; refusals wrap
`domain.ErrCreateConfigInvalid` and are `domain.PreflightRefusal`s.

## Request (`internal/platform/meta/carousel.go`)

After the ad set, `createCarouselAd` uploads each stored card image through the per-campaign
`/adimages` cache, then posts one creative:

```
object_story_spec.link_data = {
  link: <registration page, card 1 UTM>, message: <variant 1 primaryText>,
  child_attachments: [{link: <card N UTM link, utm_content=variant-N>, name: headline,
                       description?, picture | image_hash,
                       call_to_action: {type, value: {link}}}, ...]}
```

Card N's link opens the registration page, or its own `linkUrl` (#1032), with the same UTM parameters
either way; the button always uses the card's link, as Meta requires on Instagram.

It then posts one ad (`<eventName> - Carousel Ad`, PAUSED). `multi_share_optimized` is not sent (Meta's
default).

## Video cards (#1144)

`META_CAROUSEL_VIDEO_ENABLED` (exactly `"true"`; default off) allows a `videoAssetId` on a card, alone or
beside image cards. `META_VIDEO_ENABLED`, and `META_VIDEO_THUMBNAIL_ENABLED` for an `imageAssetId` beside
it, are still needed, and `checkMetaVideoVariants` applies a video variant's rules. The card sends
`video_id` and exactly one of `image_hash` (its own thumbnail) or `picture` (the one Meta generates).

`createCarouselAd` runs after the ad set, in this order:

1. every stored image, thumbnails included, to `/adimages`. They go first because one failed card stops
   the ad: a refused image then leaves no video behind, and a video upload is not content-addressed;
2. `prepareVideos`, as for [video ads](meta-video-ads.md): one upload per distinct video, one shared 60 s
   wait, Meta's thumbnails;
3. the creative, then the ad.

All of it shares the two-minute provider call. No upload starts with less than 50 s left, the wait leaves
20 s, and the thumbnail reads leave 15 s for the creative and the ad. Many or large videos can run out of
that time: the ad is then not created, and Steps say which card and why. The 240 MiB bound on
distinct stored assets of one create also holds, so at most eight videos of the largest size (30 MiB).

With the Advantage+ creative setting on, a mixed carousel sends the image and the video features. One
left out would follow the ad account's default, and Meta's guide says a feature that does not fit the ad
is removed.

## Instant Form (#1166)

`META_LEAD_FORM_MEDIA_ENABLED` (exactly `"true"`; default off) allows a `leadFormId` on a carousel;
`META_LEAD_FORMS_ENABLED` is still needed, and every rule of a form (its buttons, the read before the first
write, placements, bidding) still holds. `withCarouselLeadForm` puts
`{type, value: {lead_gen_form_id}}` on `link_data.call_to_action` and on every card's `call_to_action`. Meta's
[Lead Ads guide](https://developers.facebook.com/docs/marketing-api/guides/lead-ads/create) (read 2026-12-24):
"You can only specify the same <FORM_ID> for all child attachments." `link_data.link` and each card's `link`
stay the tracked registration page.

`meta.CheckCarouselLeadForm` refuses a video card and a card's own `linkUrl` beside a form, because the guide
shows neither. `CampaignResult.LeadFormID` records the form, so the extended metrics read reports `Leads`.

## Result and failures

`AdCount` 1, `Format` `"carousel"`, `Ads[0].CardImageHashes` and, with a video card, `Ads[0].CardVideoIDs`; every
uploaded video is also in `VideoIDs`, as for video ads. `Dispatch` counts one ad as the full
request (`metaRequestedAds`), so a created carousel is `created`, not `created_degraded`. A card
upload failure (no creative sent) or a creative/ad failure is a Steps line and a degraded success
(the "create them manually" line is added only when no ad can exist, never after an ambiguous
outcome);
a cancelled caller returns the partial. One unusable video stops the whole ad; every failed card is named,
and the other videos stay in the ad account so the ad can be built by hand. Neither outcome is dispatched
again (`created_degraded` is reused, a partial keeps its claim), so a retry does not upload a video twice.
A creative error that may echo a thumbnail URL Meta signed is withheld from Steps.

## Not live-verified (blocker for the flag)

The `child_attachments` payload as sent (per-card `call_to_action`, `picture` alongside
`image_hash` cards in one carousel, card `description`, cards opening different pages) against a live ad account.

For video cards, also:

- that `video_id` with `picture` or `image_hash` is accepted, alone and beside image cards;
- whether they run on Instagram. Meta's child attachment reference says `video_id` is "Not supported for
  Instagram ads"; its Instagram carousel guide shows them. The service does not refuse the pair;
- the time several videos take to be ready, against the shared 60 s wait.

For a carousel with an Instant Form, also:

- the links. The guide is inconsistent: its text says `link` must be `https://fb.me/`, while its carousel
  example uses an ordinary site. The service sends the registration page, as a single-image lead ad does;
- that each card opens the form, and how the end card behaves (`multi_share_optimized` is left as Meta sets it).

Not checked by the service: that a video is 1:1, as Meta's ads guide asks, and placements. Meta says
carousel ads are not supported for Facebook Stories.
