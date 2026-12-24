# 2026-12-24 — #1166 Meta: video and carousel ads with an Instant Form

**Update** — A video variant or a carousel of image cards may carry `metaConfig.leadFormId`. Behind
`META_LEAD_FORM_MEDIA_ENABLED` (default off), on top of the lead form, video and carousel flags. A video sends
the form beside Meta's `http://fb.me/` link; a carousel sends the same form on the ad's button and on every
card's. A video card and a card's own link stay refused with a form. A single-image lead ad sends what it sent
before.

Also: when no ad was created and one may still exist, a create with one ad set now says to check Ads Manager
first, not to create the ads by hand. For every kind of ad, a failed create now counts as definite only when Meta
states a clear refusal.

Details: `architecture/meta-video-ads.md`, `architecture/meta-carousel-ads.md`. Source: Meta's Lead Ads guide.
Not verified against a live ad account.
