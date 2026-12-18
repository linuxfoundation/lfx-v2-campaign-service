# 2026-12-18 — linkedin: creative review state order and mixed-state items (#874)

**Fix** — pre-PR review of the LinkedIn creative review read. A creative its advertiser paused
(STOPPED, or intended PAUSED / DRAFT) now reads `paused` ahead of `in_review` and `held`, since it
would not serve once LinkedIn's review or hold cleared; `rejected` still comes first. The
`ads_paused` action item no longer says "every ad is paused" when some ads are rejected, held or in
review: it names the counts and the rejection reasons. A campaign under a campaign-level hold or with
an unknown read now also gets the MED "ad(s) rejected" item when it has rejected ads.
