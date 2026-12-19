# 2026-12-19 — Google countdown headline (#916)

**Update** — `googleAdsConfig.headlineCountdown` (G12) adds one headline counting down to the event
to every responsive search ad of a Search create: Google's `{COUNTDOWN(yyyy-MM-dd 00:00:00,N)}` (or
`{GLOBAL_COUNTDOWN(...)}`) built from `eventStartDate`, placed where the caller's `text` has
`{COUNTDOWN}`. Length is counted as Google documents (the countdown as 8 characters toward the 30),
the line is added unpinned on top of each ad's own headlines, and every refusal lands before the
budget. Behind `GOOGLE_ADS_COUNTDOWN_ENABLED`, default `"false"`, until a validateOnly probe passes.
