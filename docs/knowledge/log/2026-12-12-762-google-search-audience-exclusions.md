# 2026-12-12 — Google Ads: exclude user lists on Search

**Update** — a Search campaign now takes `excludedAudienceSegments`: each user list on the
campaign's own account is excluded as a campaign-level negative user-list criterion, the request
Display already sends (#475), after the observed lists and before any ad group. A list the campaign
or an ad group also observes is refused. Search's exclusions are not behind
`GOOGLE_ADS_DISPLAY_AUDIENCES_ENABLED`, as its observed lists are not, and still need
`global_marketing_ops`. The paid-media reviewer asked to keep Search spend off the event's current
registrant list (#762).
