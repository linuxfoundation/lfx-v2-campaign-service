-- Copyright The Linux Foundation and each contributor to LFX.
-- SPDX-License-Identifier: MIT

-- platform_action_log: who asked this service to do something sensitive on an ad platform that no
-- other row records (#1209). The first writer is Meta's automated rules, which change nothing on
-- the campaign or its row, on an ad account several foundations share.
--
-- A row is written BEFORE the platform is called, so an action never happens unrecorded; its
-- outcome is filled in afterwards. A row left at 'started' means the outcome was not recorded, not
-- that nothing happened.
CREATE TABLE IF NOT EXISTS platform_action_log (
    id             UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    -- TEXT, matching campaign_briefs.project_id: slugs as often as UUIDs.
    project_id     TEXT        NOT NULL,
    -- No foreign key: the record must outlive whatever happens to the campaign. NULL for an action
    -- on no one campaign.
    campaign_id    TEXT,
    platform       TEXT        NOT NULL,
    action         TEXT        NOT NULL,
    -- The platform's own id of what was changed; NULL until a create reports one.
    target_id      TEXT,
    -- TEXT with a CHECK, not an ENUM, for the reason 000033 gives.
    outcome        TEXT        NOT NULL DEFAULT 'started'
                   CHECK (outcome IN ('started','done','failed','unconfirmed')),
    -- The LFID username from the caller's verified token, never a payload. Name and email are left
    -- out on purpose: the username is enough to identify who acted.
    actor_username TEXT        NOT NULL CHECK (actor_username <> ''),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at    TIMESTAMPTZ
);

-- No further index: rows are written by id and read by an operator, and there is one per action a
-- person takes.
