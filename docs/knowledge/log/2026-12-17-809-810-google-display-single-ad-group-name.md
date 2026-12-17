# 2026-12-17 — googleads: name the single Display ad group, and length-check its default (#810, #809)

**Update** — `googleAdsConfig.displayAdGroupName` (`CampaignInput.DisplayAdGroupName`) names the
single Display ad group, as `demandGenAdGroupName` does for Demand Gen (#781): the whole name on
a convention-named campaign, `<event> - Display Network | <name>` otherwise. Self-serve will send
its Targeting choice after the release. `displaySingleGroupName` refuses it before the budget off
Display, beside `displayAdGroups`, when blank, or over 255 characters. No deployment flag.

**Fix** — the default `<event> - Display Network` was never length-checked. On a convention-named
campaign (#697) the campaign name comes from `NameBase`, so a long `EventName` passed the
campaign-name check and failed at `adGroups:mutate` after the budget and campaign existed. It is
now held to 255 characters in preflight whenever a Display campaign will create it (no
`displayAdGroups`), as Demand Gen's default already was.
