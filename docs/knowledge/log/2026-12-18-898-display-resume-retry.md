# 2026-12-18 — Display resume: reach it from a plain retry and reserve the campaign id first (#898)

**Update** — Behind the same `GOOGLE_ADS_DISPLAY_RESUME_ENABLED` (still `"false"`), a plain retry
of a Display create whose ad was refused now reaches the resume (#839). The orchestrator asks the
dispatcher (`RetainedPartialResumer`) and, for a Display config with the flag on, reclaims the
failed create's `pending` row at the same slot version once its job has finished
(`ReclaimRetainedPartial`, the finished-job rule `abandon-campaign` uses), so the retry dispatches
with the row's campaign id and identity label and the new ad id is saved on that row. Before its
first write the resume reserves the found campaign on the dispatch's claim
(`ReserveDispatchCampaign`, adoption's binding rule), so a campaign another brief has adopted is
refused with nothing sent. A reclaimed retry only finishes the row's own campaign: if the account no
longer holds it, the create refuses before any write instead of creating a new one. A reclaimed row
is never released, and is left as it was when the retry writes nothing. With the flag off the retry's answer and the row are unchanged. The flag stays off
until the resume's GAQL reads are probed live.
