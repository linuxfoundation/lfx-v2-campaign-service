# 2026-12-23 — Google account monitor reads each campaign's flight and paces from it (#932, #789)

**Fix** — The Google account-monitor read now selects `campaign.start_date_time` and
`campaign.end_date_time`, and every Google row carries `start_date`/`end_date` (account-local
YYYY-MM-DD, empty when Google sent none). They used to be empty on every Google row (#932).

`EvaluateGoogleMonitor` paces a daily budget over the days of the window the campaign was
running, not the whole window, so a campaign that started this month no longer reads as
underspending. Less than one full day reads unknown. A PAUSED campaign reads unknown and no
longer raises the MED "Campaign is paused" item that every campaign LFX created paused got
(#789). The Microsoft port keeps its paused rule and whole-window pacing for now.
