-- Copyright The Linux Foundation and each contributor to LFX.
-- SPDX-License-Identifier: MIT

-- email_configurations: the complete configuration of ONE email send, built from a
-- natural-language instruction by the campaign MCP (cmd/campaign-mcp) and the briefs
-- service's email-config methods: sender, copy, audience, mandatory and extra suppressions,
-- footer, schedule and the template it is cloned from. One row per brief (brief_id UNIQUE):
-- a brief IS one send, so a second configuration for it would be a second, conflicting answer
-- to the same question.
--
-- WHY A TABLE OF ITS OWN. The brief's event_details is the obvious place and the wrong one:
-- the BFF overwrites it on every save, so a configuration stored there would be lost by the
-- next edit in the UI. wizard_sessions is the other candidate and carries the legacy wizard's
-- vocabulary and phases. This row is a version-gated state machine
-- (draft -> validated -> approved -> staged) whose approval is server-owned provenance, which
-- is the shape 000033 already argues for.
--
-- hierarchy: Project -> Brief -> EmailConfiguration (at most one).
CREATE TABLE IF NOT EXISTS email_configurations (
    id               UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    -- TEXT, matching campaign_briefs.project_id: slugs as often as UUIDs.
    project_id       TEXT        NOT NULL,
    brief_id         UUID        NOT NULL UNIQUE,
    -- TEXT with a CHECK, not an ENUM, for the reason 000033 gives: widening a CHECK is an
    -- ordinary migration. The order is the lifecycle; any resolve moves the row back to draft.
    status           TEXT        NOT NULL DEFAULT 'draft'
                     CHECK (status IN ('draft','validated','approved','staged')),
    -- The operator's own words. Personal data in practice (it names a sender), so it is
    -- scrubbed with the rest when the brief is deleted.
    instruction      TEXT,
    -- config holds sender, copy, audience, footer, schedule and template with each field's
    -- provenance. JSONB for the type check on write; nothing in SQL queries into it.
    config           JSONB       NOT NULL DEFAULT '{}',
    -- missing is the server's open questions; warnings are advisory lines; validation is the
    -- last validate's result (counts, QA, blocking reasons). DEFAULT '[]' so a reader never
    -- has to tell "none" from "unset".
    missing          JSONB       NOT NULL DEFAULT '[]',
    warnings         JSONB       NOT NULL DEFAULT '[]',
    validation       JSONB,
    -- Approval is SERVER-OWNED: approved_by comes from the caller's JWT, never a payload, and
    -- approved_version records exactly which version of the row was approved.
    approved_at      TIMESTAMPTZ,
    approved_by      JSONB,
    approved_version BIGINT,
    -- The campaign-creation job that staged the HubSpot draft. A draft only: LFX never sends.
    staged_job_id    UUID,
    staged_at        TIMESTAMPTZ,
    version          BIGINT      NOT NULL DEFAULT 1,
    created_by       JSONB,
    updated_by       JSONB,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- COMPOSITE parent FK for the reason 000007 and 000033 give: this row copies project_id
    -- and every read trusts the copy for tenant scoping.
    FOREIGN KEY (brief_id, project_id) REFERENCES campaign_briefs (id, project_id)
);

-- No further index: brief_id's UNIQUE constraint is the only lookup path. Growth is bounded by
-- briefs (one row each), and rows are never deleted -- a deleted brief's row is scrubbed of its
-- personal data and kept as the record that a draft was staged.
