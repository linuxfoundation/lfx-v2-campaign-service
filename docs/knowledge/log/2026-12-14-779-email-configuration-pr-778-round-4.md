# 2026-12-14 — Email configuration: PR #778 fourth review round (#779)

**Fix** — The mandatory suppression set is read with the strict standard-suppression lookup
(`AudienceExplorer.StrictStandardSuppressions`, the write path's `standardRows(strict=true)`) in
resolve, validate and stage, so a failed HubSpot search is an error rather than a standard list
that silently drops out and is then recorded by attach-existing as a deliberate partial set. A
previous newsletter issue whose send lists cannot be read is a question, not a name-search fallback
to a different audience. The guidance says to send every id chosen so far for a list field, since
each answer replaces the whole array.
