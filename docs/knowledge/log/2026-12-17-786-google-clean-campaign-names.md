# 2026-12-17 — Google: clean 8-part campaign names, identity by label (#786)

**Update** — A Google campaign created with a caller's convention name (`campaignName`) is now named
exactly that name: 8 segments, no brief-id tail, and utm_term follows. Identity moves to a Google Ads
label `lfx:<brief-id>:<channel>:<slot>`, created and attached right after the campaign (never
before it, so the label's existence proves a campaign was created). Before any write the create looks for the pre-#786 suffixed name (so a retry of an older row
still matches), then the clean name: a campaign carrying this slot's label is the earlier attempt
(`campaign_name_taken`, or adopted with `adoptExisting`); any other holder is refused with a message
naming its campaign id. Budget and ad group names keep the suffix. A failed label attach returns the
campaign as a partial (`campaign_created_setup_incomplete`); a later create recognises the unlabelled
campaign when this slot's label exists on no campaign, and attaches it. REMOVED campaigns never match;
a DUPLICATE_CAMPAIGN_NAME after a clean check now says a removed campaign may hold the name (unprobed).
Legacy `LFX | ...` names are unchanged. Microsoft keeps its suffix (follow-up issue). See
`code/internal-platform-googleads.md`.
