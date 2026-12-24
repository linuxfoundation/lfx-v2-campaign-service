# 2026-12-23 — Microsoft account monitor reads each campaign's flight and paces from it (#1122)

**Fix** — The Microsoft Monitor now applies Google's #789 rules. Each pacable campaign's flight
is read from its ad groups (`microsoft.Client.ReadCampaignFlights`, fail-soft), and rows carry
`start_date`/`end_date`. `EvaluateMicrosoftMonitor` paces a daily budget over the days of the
saved report's window the campaign ran. A campaign that started on the window's last day or the
day before reads unknown. A manually Paused campaign reads unknown and raises no action item, so
the MED "Campaign is paused" item is gone. `dailyActiveDays` is now shared with Google.
