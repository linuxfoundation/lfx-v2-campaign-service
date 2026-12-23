# 2026-12-23 — Display videos, brand colours and format (#1096)

**Update** — A Display creative (`displayCreative` and each `displayAdGroups[].creative`) now
takes `youtubeVideoIds` (at most 5), `mainColor` and `accentColor` (both or neither),
`allowFlexibleColor` and `formatSetting`, sent on the responsive display ad. The videos are created
in the images' `assets:mutate` (`display_creative.go`, `display_creative_options.go`). The Display
resume compares the colours and format when the brief sets them. Behind
`GOOGLE_ADS_DISPLAY_CREATIVE_OPTIONS_ENABLED`, off by default. A `validateOnly` probe, listed on
#1096, is still needed before the flag goes on.

**Update** — With colours, `allowFlexibleColor` is always sent, so a resume never has to read an
absent value. An ad with colours that reads back without it is refused. `PreflightCreate` decodes
each option value instead of matching its text, so `[ ]` counts as unset.

**Update** — The preflight also runs Dispatch's typed decode, so a case-variant duplicate key whose later null hides an earlier value is still refused while the flag is off.
