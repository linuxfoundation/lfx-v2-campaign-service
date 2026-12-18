# 2026-12-18 — #873 end-date lever review round 2

**Fix** — PR #877 review round 2 for the LinkedIn end-date lever. Widening the campaign group is now
refused (409, before any write) when the group holds any other campaign that can still serve and has
no end of its own, whatever its budgets: a daily-only continuous sibling stops only when the group
ends, so widening would lengthen its flight too. Before, only daily-capped lifetime siblings were
refused. The end the campaign already has is now a no-op checked before the status, ended and
past-date rules, so a retry after LinkedIn confirmed a change whose row write failed reconciles the
row; the dispatcher's account and provenance checks still run first.

**Fix** — round 3: the same-end no-op no longer needs LinkedIn to report the campaign group (no group is read
or written for it), and the operation description now names the 409 for a project connection with no
ad account selected or not usable.

**Fix** — round 4: the campaign group is re-read after the event's group lock is taken, so a group a
same-event create widened to cover the end while this call waited is left alone, with no sibling check
and no group write.

**Fix** — round 5: a campaign whose own end is later than its group's end is also stopped by the
group, so widening would extend it. The lever now refuses (409, before any write) when the target's
own end or any eligible sibling's end is later than the group's end read under the lock.
