# 2026-12-09 — A LinkedIn campaign reused by name is reported as reused

**Fix** — When LinkedIn already held a campaign of the composed name in the campaign
group, the create reused it with its old bid, budget and settings, but the job result
read as created: `CampaignResult.CampaignCreated` is not persisted, and the platform
result's `reused` was set only for the orchestrator's own row reuse (#722, LinkedIn gap
L2).

- The LinkedIn result blob records `campaignReused` and `reusedCampaign` (status,
  budget in USD with its pacing, creation time, where LinkedIn's campaign search
  reported them), read off the matched search element by `findCampaignInGroup`.
- The orchestrator's `platformReuseFromResult` sets `reused` on a fresh dispatch from
  that blob, and `reused_campaign` (new `reused-campaign` type on `PlatformResult`)
  carries the facts through GetJob. Fields outside the contract are left out.
- Every other platform's blob has neither key, so their results are unchanged.
