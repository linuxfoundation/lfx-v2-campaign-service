# 2026-12-20 — Reddit: change one ad's creative after create (#945)

**Update** — A new lever changes the creative of ONE recorded ad of a live Reddit campaign:
`change-reddit-ad-creative` (`POST …/campaigns/{id}/reddit-ads/{ad_id}/creative`). Every input is
validated first with the create path's rules (headline, call to action, one image source — a stored
asset of the brief or an image URL — and an optional click URL). The ad is read with the status
levers' account, campaign and ad-group checks, a new IMAGE post is authored through the create's
`authorPromotedPost` (always an image post, comments off, no display URL, whatever the original
create set), and one `PATCH /ads/{id} {post_id[, click_url]}` points the ad at
it. A PATCH that fails after the post exists is a 503 naming the post and saying the ad still shows
(or may show) its old one, never a success. The ad's previous post is not deleted, and other ads
may still use it, since a split create points the ads of every ad group at the same post. On a
one-ad-per-variant create the row's `variantAds` entry for the ad records the new post; if that
write's commit is not acknowledged (`domain.ErrWriteOutcomeUnknown`) the answer is a 503 saying the
creative WAS changed, that the record and ETag may or may not have moved, and to re-read the
campaign for a fresh ETag. Gated by the new `REDDIT_AD_CREATIVE_UPDATE_ENABLED`
(default `"false"`) until a probe on a paused test campaign confirms the PATCH live; that probe must include a video- or carousel-post ad, to learn whether
Reddit lets it point at an image post.
