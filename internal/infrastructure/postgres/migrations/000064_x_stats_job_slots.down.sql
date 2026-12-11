-- Copyright The Linux Foundation and each contributor to LFX.
-- SPDX-License-Identifier: MIT

-- Drop x_stats_job_slots, the X stats-job budget's shared ledger.
--
-- Always applies and loses nothing durable: every row is a job hold that expires within about an
-- hour. A binary that still binds postgres.XStatsJobLedger then refuses every X stats job (the
-- table is gone; fail closed), so roll the binary back first.

DROP TABLE IF EXISTS x_stats_job_slots;
