# 2026-12-23 — Demand Gen frequency cap behind a flag (#1106)

**Update** — `googleAdsConfig.frequencyCap` can now reach a Demand Gen campaign create as
`frequencyCaps`, the same entry Display sends (`frequency_cap.go`, `demandgen.go`). It needs
`GOOGLE_ADS_DEMAND_GEN_FREQUENCY_CAP_ENABLED` on top of `GOOGLE_ADS_FREQUENCY_CAP_ENABLED`, and both
are off by default. Off, Demand Gen refuses the cap before the budget, naming the flag. This is
C16's first setting. Google's documentation still does not place `frequency_caps` on Demand Gen,
so the flag waits on the validateOnly probe listed on #1106.

**Update** — The `FrequencyCap` type doc, the dispatch field comment and the other-channel refusal no longer call the cap Display only.
