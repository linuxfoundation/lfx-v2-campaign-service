# 2026-12-15 — meta: the interest search offers only interests Meta will target (#795)

**Fix** — The Implement tab's interest picker offered **Kubernetes** (`164167310623435`) from
`GET /search?type=adinterest`, and a paused prod create on 15 Dec was refused before anything was
created, because `checkInterests`' `adinterestvalid` read answers that id as not valid. `SearchTargeting`
now reads `adinterestvalid` once for each interest page and drops the rows Meta answers `valid` false,
so the picker offers only interests a create accepts. Like the search, that read is sent once, and a
failed read fails the search rather than answering (and caching) an unfiltered page. `checkInterests`
still runs at create, since interests are retired over time. Both share
`readInterestValidation`, and `checkInterests`' error wording is unchanged. Because an interest search now sends two requests
in sequence, the service bounds it at twice the one-request deadline (`metaInterestSearchCallTimeout`,
20s; other kinds keep 10s). See
[internal-platform-meta](../code/internal-platform-meta.md).
