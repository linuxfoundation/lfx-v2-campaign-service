# 2026-12-13 — Abandon a stranded create orphan (#774)

**Creation** — `abandon-campaign` (`POST .../briefs/{brief_id}/campaigns/{campaign_id}/abandon`,
`If-Match`, `global_marketing_ops` only) soft-deletes a campaign whose create was left
unresolved, so its slot can be created again. Before, nothing could clear such a row: a plain
create re-claimed the version and answered "reconciliation required", `new_version` answered the
same, and `delete-campaign` returned 409.

The live case was the KubeCon EU 2027 Demand Gen slot 2 (Google campaign 24623363261). Its create
failed on `CONCURRENT_MODIFICATION` after the campaign and ad group were made (#760). The row was
left `pending` with the upstream id recorded, and it blocked every Demand Gen create for the brief.

`model.CampaignAbandonable` admits a reconciliation-marker row only when its claiming job is
terminal, or gone (retention prunes terminal jobs only). `CampaignRepo.retireCampaign` is now the
body of both `DeleteCampaign` and `AbandonCampaign`, so the locks, version gate, soft delete and
index delete are shared. Nothing is sent to the ad platform. The unmerged
`feat/LFXV2-reconciliation` release covers only claims with no upstream evidence, and this row has
one.

`delete-campaign`'s 409 for an unresolved row now names abandon as the way out.
`dbtest.TestLiveAbandonCampaignGuardsOnTheClaimingJob` drives the real repo method: it refuses
while the claiming job is queued or running, and when no job is recorded. It allows abandon once
the job has failed or been pruned.
