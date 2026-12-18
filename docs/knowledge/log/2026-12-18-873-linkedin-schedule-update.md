# 2026-12-18 — #873 LinkedIn end-date update lever

**Update** — LinkedIn end-date update lever (#873, LinkedIn brief row L20). New
`PATCH /projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/schedule`
(`update-campaign-schedule`) moves a live LinkedIn campaign's end date with one `runSchedule`
PARTIAL_UPDATE that sends the campaign's own start back (LinkedIn makes it immutable), widening the
campaign group's end first when it ends earlier, through the create path's
`ensureCampaignGroupCoversEnd` and under the event's group lock. Refused: an end past or not after the
start, a lifetime total the longer flight would put under the $10-a-day floor (#633) (all 400); ended,
archived, completed or terminal campaigns, daily-capped lifetime campaigns (continuous schedule only),
adopted rows, and a group holding a daily-capped campaign that widening would extend (all 409). The row
records the new `end_date` and snapshot `endDate`. New optional `ScheduleWriter` capability; LinkedIn
implements it, every other platform answers 400. Behind `LINKEDIN_ADS_SCHEDULE_UPDATE_ENABLED`, off by
default. Not probed live.
