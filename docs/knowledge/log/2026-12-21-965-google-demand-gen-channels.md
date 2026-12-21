# 2026-12-21 — Google Demand Gen channel controls at create (G14, #965)

**Update** — `googleAdsConfig.demandGenChannels` (any of `YOUTUBE_IN_STREAM`, `YOUTUBE_IN_FEED`,
`YOUTUBE_SHORTS`, `DISCOVER`, `GMAIL`, `DISPLAY`) is sent on every Demand Gen ad group as
`demandGenAdGroupSettings.channelControls.selectedChannels`, behind the new
`GOOGLE_ADS_DEMAND_GEN_CHANNELS_ENABLED` (chart default `"false"`). Omitted means all channels, as
before. The client's preflight refuses it off Demand Gen, empty, with an unknown or repeated
value, or as `YOUTUBE_IN_STREAM` alone beside an image ad (`demandgen_channels.go`,
`demandgen.go`, `internal/dispatch/googleads.go`).
