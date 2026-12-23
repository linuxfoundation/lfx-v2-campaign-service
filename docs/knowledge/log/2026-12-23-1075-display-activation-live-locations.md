# 2026-12-23 — Display activation reads live locations (#1075)

**Fix** — A Display campaign created with no location stayed refused by the activation geo gate
after locations were added through `update-google-locations` (#1062), because the gate reads only the
row and the location change records nothing on it. With `GOOGLE_ADS_LOCATION_UPDATE_ENABLED` on, an
ACTIVATE of a Display row that records no location (`googleAdsActivationNeedsLiveGeo`) now reads the
campaign's live locations after the account check (`googleAdsLiveGeoGate`) and passes on one ENABLED
targeted location or radius target. Exclusions and paused targets keep the 409; a failed read refuses
with nothing changed. Demand Gen, other geo states, PAUSE and the flag off are unchanged and read
nothing. Mirrors the live keyword read for Search (#930).
