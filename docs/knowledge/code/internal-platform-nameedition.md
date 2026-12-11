---
type: "Go Package"
title: "internal/platform/nameedition"
description: "The one rule for the edition year in the Event segment of the LinkedIn, Microsoft Ads and X campaign names: the year joins the event name only when the name carries none."
resource: "internal/platform/nameedition"
tags:
  - platform-client
  - campaign-naming
  - go-package
timestamp: "2026-12-09T00:00:00Z"
---

# internal/platform/nameedition

`EventName(eventName, year)` is the Event segment of a campaign name: the event name with the
edition year appended (`KubeCon Europe` and `2027` give `KubeCon Europe 2027`), unless the name
already names a 19xx/20xx year as a whole word, or `year` is not a 19xx/20xx year (then the name is
unchanged). The year is trimmed, and being digits only it cannot add a name segment.

LinkedIn introduced the rule in #721 (`editionEventName`, now a thin wrapper). #731 moved it here so
Microsoft Ads (`composeName`) and X (`composeTwitterCampaignName`) apply the same rule. Each client
takes the year as `CampaignInput.EditionYear`, which the dispatcher reads from the stored brief
(`briefEditionYear`: the year segment of `event_slug`, else the first year in
`event_details.dates`), so a retry composes the same name. Pinned by `TestEventName`.
