# 2026-12-15 — googleads: name the single Demand Gen ad group; default stops saying "- Display" (#781)

**Update** — LF Ads asked for Demand Gen ad groups to be named by targeting type (Prospecting,
Retargeting). The single Demand Gen ad group was always `<event> - Display`, a leftover from when
Demand Gen was the Display channel, and a one-entry `demandGenAdGroups` list could not stand in for
it because a named list refuses the campaign-level creative and Audience.
`googleAdsConfig.demandGenAdGroupName` (`CampaignInput.DemandGenAdGroupName`) now names that group:
the whole name on a convention-named campaign, `<event> - Demand Gen | <name>` otherwise.
`demandGenSingleGroupName` refuses it before the budget off Demand Gen, beside `demandGenAdGroups`,
when blank or over 255 characters. With no name the default is `<event> - Demand Gen`, through
`sanitizeNamePart`, and it is length-checked too when a Demand Gen campaign will create it (the
new suffix is three characters longer, so an `EventName` that fit before can pass 255). Nothing looks a Demand Gen ad group up by name, so campaigns already created keep
theirs; the comments that claimed a name-based reconciliation are corrected. Self-serve's side is
linuxfoundation/lfx-self-serve#7206.
