# 2026-12-10

**Fix** — `TestLiveXStatsJobLedger_HeldLockIsRetried` (from #743) rolled back its lock-holding transaction from both a timer and a deferred cleanup, which can run at once; pgx transactions are not safe for concurrent use, so the race detector failed `main`'s Build and Test. The rollback now runs once under a `sync.Once`. Test-only: the ledger itself is unchanged.
