# 2026-12-23 — An excluded radius bounds nothing (#1075)

**Fix** — `ListCampaignLocations` counted every ENABLED radius criterion in `ProximityCount`, an
excluded (negative) one included. It now counts only ENABLED, targeted radii, so the Display
activation's live location read refuses a campaign whose only geo is an excluded radius, and the
location change's "would leave no location" check no longer treats one as bounding.
