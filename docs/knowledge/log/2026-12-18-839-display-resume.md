# 2026-12-18 — Display: resume a stuck create by adding the ad to the existing ad group (#839)

**Update** — A Display create whose last mutate, the ad, was refused (#833) left the budget,
campaign, ad group(s), targeting and images in place, and every retry was refused as
`campaign_name_taken`. Behind the new `GOOGLE_ADS_DISPLAY_RESUME_ENABLED` (default `"false"`),
a create that meets this brief's own campaign now finishes it when read-only GAQL proves the
state: the campaign is PAUSED, DISPLAY, on the same budget at the brief's amount and of the found name; its live ad
groups are exactly the ones the brief names, matched by name; each group with a creative has no
ad or one responsive display ad, and one at least has none; and the campaign's and every ad
group's criteria match the brief's targeting by type and sign, and by value where the criterion
names a resource or URL. The images are fetched again,
the assets created and the ad added to each existing group missing one; the ad ids are recorded
on the campaign row and named in a job warning. Anything else keeps the refusal with a
`Resume not attempted` step. The reads are unprobed; the resume needs the slot's claim at the
same slot version (`display_resume.go`).
