# 2026-12-20 — In-process LockAll refuses an ended request (#910)

**Fix** — the in-process keyword-targeting lock's `LockAll` tried the slots before checking the
request's context, so a request that had already ended could be granted a set whose members were
all free; the deadline's last try did the same. Each attempt now checks the context first and
returns the lock's context error, dropping the slot references. The Postgres lock was not
affected: its try-lock runs a query on the request's context. Raised by Copilot on #937.
