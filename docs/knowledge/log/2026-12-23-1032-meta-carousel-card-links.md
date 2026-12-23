# 2026-12-23 — #1032 Meta carousel: a link per card

**Update** — A carousel variant may carry a `linkUrl`, the page its card opens instead of the
registration page. It gets the same UTM parameters, and the card's button uses the same link. Behind
`META_CAROUSEL_CARD_LINKS_ENABLED` (default off); refused on any other format. The end card and the
message keep opening the registration page. The config snapshot keeps the link's
scheme and host only.

Details: `architecture/meta-carousel-ads.md`. Source: Meta's Ad Creative Link Data Child Attachment
reference. Not verified against a live ad account.
