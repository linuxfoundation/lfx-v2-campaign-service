# 2026-12-18 — #856 Reddit display URL of the authored post

**Update** — `redditConfig.displayUrl` (string, optional) sets the `display_url` of every content
item of the post the service authors for a Reddit ad (image, video or carousel), which Reddit shows
in place of the destination URL. Omitted sends none, as before. It must be an absolute http(s) URL
with no credentials on the destination's domain (the registration URL, or every carousel card's
destination; a leading `www.` ignored). Behind `REDDIT_DISPLAY_URL_ENABLED` (chart default
`"false"`): set while the flag is off, beside `postUrl`, or not a valid URL, it is the synchronous
400 from `PreflightCreate`; off the destination's domain, it fails the job at dispatch before any
Reddit call, and `CreateCampaign` checks both again. Not role-gated.
