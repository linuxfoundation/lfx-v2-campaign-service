# 2026-12-30 — Meta and Reddit monitors pace the window and skip paused campaigns (#1235)

**Fix** — The Reddit Monitor compared the spend of the selected window with a lifetime budget's plan
since the flight started, so a campaign older than the window read as underspending, with a HIGH
item, while it was on plan. Both budgets are now paced over the days of the window the campaign ran,
as on Meta. An open-ended lifetime budget reads unknown.

Meta and Reddit also take the rules Google (#789) and Microsoft (#1122) already had: a campaign that
started today or yesterday (UTC) reads unknown, and a paused one reads unknown and raises no items.
Meta's low-CTR and no-conversions items used to fire on a paused campaign.

A Reddit campaign LFX creates ends at 00:00 UTC of its end date, so its last delivering day is the
one before. The read now carries that day (`FlightLastDay`) for pacing only; the API's `end_date` is
unchanged.
