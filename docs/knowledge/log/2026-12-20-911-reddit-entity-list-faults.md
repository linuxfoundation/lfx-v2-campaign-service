# 2026-12-20 — Reddit entity list: failed reads are logged and counted (#911)

**Fix** — `list-reddit-campaign-entities` turned a failed per-entity read into an `unknown` entry and
dropped the error, and recorded the upstream call ok, so a full Reddit outage answered 200 with no
trace. Each entry that is not `read` is now logged at Warn (kind, id, read state, bounded error
summary; no names), and any `unknown` entry records the `list_reddit_entities` call as an error.
The Reddit levers' recovery advice now also names `list-reddit-campaign-entities`.
