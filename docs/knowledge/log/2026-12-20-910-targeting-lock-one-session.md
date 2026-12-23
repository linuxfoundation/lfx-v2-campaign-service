# 2026-12-20 — Reddit targeting update: ad-group locks on one session (#910)

**Fix** — the Reddit targeting update (#909) took one keyword-targeting lock per ad group it
touched, each on its own pooled connection, on top of the campaign claim: a split geography update
held three connections at once, so on a small pool (pgxpool's default is max(4, CPUs)) a few
concurrent updates could starve each other into the bounded, retryable 409. The lock interface
gains `LockAll(ctx, scopes)`: the whole set, all or none, as one hold. The Postgres lock checks out
one connection per attempt, try-locks the keys in ascending order, and on the first one held
elsewhere unlocks the ones it took and returns the connection before polling, so it never holds
part of the set while waiting; the in-process lock does the same with its slots. Wait (10 s),
errors and release (including the UNCONFIRMED cooldown) are `Lock`'s. The update now holds the
claim plus one connection. `Lock` is the one-key case of the same Postgres code, so the X keyword
add and the Reddit keyword writes behave as before; no migration. Concept files updated:
`code/internal-dispatch.md`, `code/internal-infrastructure-postgres.md`.
