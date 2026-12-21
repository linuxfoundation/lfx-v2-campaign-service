# 2026-12-20 — Reddit retargeting audience create: review round 1 (#947)

**Fix** — Five review fixes to `create-reddit-ads-retargeting-audience`. The flag is checked before
the generated handler decodes the body (`gateRedditAudienceCreate`), so with it off an empty or
invalid body gets the same typed 400 "not supported" as a valid one. A Reddit 401 or 403 now goes
to the connection-state arms instead of the 400 "reddit refused the audience", which stays for
other 4xx. The dispatcher keeps the credential resolution: it checks the account id before calling
the client, so no unsent POST is counted as an upstream call, and it marks a missing pixel or bad
account id on the LF system row as `ErrSystemConnectionNotUsable`. The service checks that before
the pixel 400, so the caller is not told to fix a project connection the create does not use. The
OpenAPI request example is now a valid `PIXEL_RETARGETING` body, and `docs/api-catalog.md` lists
the create under `global_marketing_ops`. See
[Reddit Custom Audiences](../architecture/reddit-custom-audiences.md).
