# 2026-12-15 — Email configuration: PR #778 code-owner review (#779)

**Fix** — The email configuration refuses the shared LF HubSpot connection (409) in resolve,
validate and stage, as the wizard does: HubSpot's email namespace is portal-wide, so on the
fallback row a stated or inherited template can be another project's email. A configuration is
bound to a fingerprint of the brief fields it was resolved from (delivery type, stage, event
name, dates, newsletter brand, reference emails; a row without one fails closed); validate, approve and stage refuse once those change, while re-approving the brief alone
keeps it. Stage re-runs validate's standing-list check before the claim, and both include the
project's standing list among the exclusions checked. A failed list search is a retry question,
never "no list was found". An empty scalar input changes nothing; only `clear` withdraws. The
approve tool is marked destructive so MCP clients put it to the operator. Contract fixes: the
routes publish the slug pattern, list ids and free-text inputs have per-item length bounds, named
lists are capped at ten, the count and QA types carry their sibling's descriptions and enum, and
the unused `generated` and `mandatory` provenances are gone.
