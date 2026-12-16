# 2026-12-14 — Email configuration: PR #778 third review round (#779)

**Fix** — A subscribers audience no longer inherits only the surviving send lists of the previous
issue: when any of them is gone from HubSpot, which lists to use is a required question with the
survivors as candidates. `stage_email_draft` reports a job that reused another request's draft
(`reused: true`; the dispatcher never ran) as a failure saying the configuration was not applied;
refusing that reuse at the orchestrator's slot claim is tracked in #783.
