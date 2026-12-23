# 2026-12-21 — Google Ads bid strategy read and change (#954)

**Update** — new `get-google-bid-strategy` and `update-google-bid-strategy`
(`GET`/`PATCH …/campaigns/{campaign_id}/google-bid-strategy`, Google brief row G27). The read returns
the campaign's bidding strategy, target CPA or ROAS, whether a portfolio strategy governs it, and the
strategies its channel takes. The change switches the strategy and/or target in one
`campaigns:mutate`, for campaigns this service created only, under the create path's strategy and
target rules for the channel. Gated by the new `GOOGLE_ADS_BID_STRATEGY_UPDATE_ENABLED` (default
`"false"`); not probed live. See [internal/dispatch](../code/internal-dispatch.md) and
[internal/platform/googleads](../code/internal-platform-googleads.md).
