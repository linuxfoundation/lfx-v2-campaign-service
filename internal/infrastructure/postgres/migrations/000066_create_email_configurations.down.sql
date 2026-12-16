-- Copyright The Linux Foundation and each contributor to LFX.
-- SPDX-License-Identifier: MIT

-- Dropping the table discards every email configuration: the instruction, the resolved
-- sender, copy, audience, footer and schedule, and the approval record. What SURVIVES is what
-- left this service -- a staged HubSpot draft and the campaign and audience rows staging wrote
-- through the ordinary model. Roll the binary back first: a binary that still binds the
-- email-config repository answers its routes with errors once the table is gone.
DROP TABLE IF EXISTS email_configurations;
