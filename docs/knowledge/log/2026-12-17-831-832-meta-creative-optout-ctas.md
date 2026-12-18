# 2026-12-17 — #831 #832 Meta Advantage+ creative opt-out, three CTA buttons, stale comments

**Update** — Meta queue rows E8 and E9.

#831: cs never set Advantage+ creative or multi-advertiser ads on a creative, so the ad account's
defaults applied silently. Every creative — single image, video and carousel — now sends
`degrees_of_freedom_spec.creative_features_spec.<feature>.enroll_status` for each feature an event ad
can carry (adapt_to_placement, enhance_cta, text_optimizations, plus image_animation and
image_touchups on images or video_auto_crop and video_filtering on video; the standard_enhancements
bundle is deprecated since v22) and `contextual_multi_ads: {"enroll_status": "OPT_OUT"}`. Features
are OPT_OUT unless `metaConfig.advantageCreative` is true. Create-only: whether an existing creative
can be changed is not documented. Behind `META_ADVANTAGE_CREATIVE_ENABLED` (default off): off,
nothing is sent and `advantageCreative: true` is a 400; a non-boolean is a 400 either way. Not
live-verified: the feature keys on each creative type.

#832: GET_OFFER, GET_DETAILS and FIND_OUT_MORE join the call-to-action allow-list (INTERESTED and
REGISTER_NOW are not Meta buttons; EVENT_RSVP is a Facebook Events button). Not verified per
objective. The allow-list comments now cite Graph v25.0, the version the client calls.

Cleanups: the bid lever comment no longer says every create is LOWEST_COST_WITHOUT_CAP, and the
leads comments and the package concept no longer say instant forms do not exist.

Tests: `advantage_creative_test.go` (image, video and carousel bodies, none when empty, a refusal
with no request), `meta_advantage_creative_test.go` (the flag off and on, wrong types, Dispatch to a
stub Meta) and the call-to-action table in `creative_options_test.go`.
