# 2026-12-18 — #873 end-date lever review round 1

**Fix** — PR #877 review round 1 for the LinkedIn end-date lever. A campaign LinkedIn reports with no
budget is refused (409), as the budget lever refuses it. The $10-a-day lifetime floor now binds only a
longer flight, so a campaign already under it may still be shortened. Widening the campaign group is
refused before any write for a campaign with no end of its own (the group's end is what stops it, so
widening first would extend its flight) and for a group LinkedIn reports without a name (the event's
group lock cannot be taken).
