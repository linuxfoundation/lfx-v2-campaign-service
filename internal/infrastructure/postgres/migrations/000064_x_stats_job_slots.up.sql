-- Copyright The Linux Foundation and each contributor to LFX.
-- SPDX-License-Identifier: MIT

-- Add x_stats_job_slots: the SHARED ledger of X stats jobs that may still be running on an ad
-- account. X allows 100 concurrent stats jobs per account, shared by every foundation on the LF
-- system account and by the X account monitor. Before this the X audience read's outstanding-job
-- budget was kept in each process's memory, so a per-account Postgres advisory LEASE made one pod
-- the only one allowed to create jobs and every other pod answered 503. With one row per job here,
-- every replica counts every replica's jobs, so any pod may create them and the account-wide
-- budget still holds (the Reddit reporting ledger's design, 000055).
--
-- WRITTEN ONLY by postgres.XStatsJobLedger: Reserve counts the account's unexpired rows and
-- inserts one per planned job when there is room, under a per-account transaction advisory lock,
-- stamping expires_at from the database's clock (clock_timestamp()) so replicas with skewed
-- clocks agree. A reserved row has no job_id. Settle replaces a read's reserved rows with one row
-- per job it left running (job_id set, or NULL when the create may have committed with no usable
-- id); Finished deletes the rows of jobs X reports finished. Expired rows are pruned by every
-- Reserve, so the table holds roughly an hour of abandoned jobs at most.
--
-- No foreign key: ad_account_id is X's id, not a row in this database.
--
-- EXPAND-only: a new table no existing code reads. The N-1 binary never touches it (its budget is
-- in memory, behind the lease), so a rolling deploy is safe in both directions.

CREATE TABLE IF NOT EXISTS x_stats_job_slots (
    id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    ad_account_id TEXT NOT NULL,
    job_id TEXT,
    expires_at TIMESTAMPTZ NOT NULL
);

-- Reserve's count and Abandoned/Finished are per account, over unexpired rows.
CREATE INDEX IF NOT EXISTS x_stats_job_slots_account_expires_at_idx
    ON x_stats_job_slots (ad_account_id, expires_at);

-- Reserve's prune is across all accounts, by expiry.
CREATE INDEX IF NOT EXISTS x_stats_job_slots_expires_at_idx
    ON x_stats_job_slots (expires_at);
