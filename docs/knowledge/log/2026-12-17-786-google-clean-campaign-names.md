# 2026-12-17 — Google: clean 8-part campaign names, identity by label (#786)

**Update** — Behind `GOOGLE_ADS_CLEAN_CAMPAIGN_NAMES_ENABLED` (chart default `"false"`; off keeps
the suffixed names and writes no label, as before, but refuses, by name alone, a create or adoptExisting
whose bare `campaignName` is held by a live campaign, so turning the flag off never runs a second campaign), a Google campaign created with a caller's
convention name (`campaignName`) is named exactly that name: 8 segments, no brief-id tail, and utm_term follows. Identity moves to a Google Ads
label `lfx:<brief-id>:<channel>:<slot>`, created and attached right after the campaign (never
before it, so a failed earlier step leaves no label). Before any write the create looks for the pre-#786 suffixed name (so a retry of an older row
still matches), then the clean name: a campaign carrying this slot's label is the earlier attempt
(`campaign_name_taken`, or adopted with `adoptExisting`); any other holder is refused with a message
naming its campaign id (a pre-#786 match counts only when it carries no LFX label or this slot's).
Budget and ad group names keep the suffix. A failed label attach returns the campaign as a partial
(`campaign_created_setup_incomplete`) whose row keeps the id for reconciliation; nothing claims an
unlabelled campaign of the clean name, and the refusal names the label an operator can attach. A
`campaignName` ending in a brief-id-suffix-shaped segment (short id or full brief id) is refused, so no clean name equals another
brief's pre-#786 name. REMOVED campaigns never match;
a DUPLICATE_CAMPAIGN_NAME after a clean check now says a removed campaign may hold the name (unprobed).
Legacy `LFX | ...` names are unchanged. Microsoft keeps its suffix (follow-up issue). See
`code/internal-platform-googleads.md`.
