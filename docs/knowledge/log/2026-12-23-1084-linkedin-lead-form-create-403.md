# 2026-12-23 — LinkedIn lead form create: LinkedIn's 403 is a 400

**Fix** — #1084. `classifyLeadFormCreateError` sent LinkedIn's 403 on `POST /rest/leadForms` to
`classifyTargetingLookupError`, whose default arm is a 503 that tells the caller to retry. A token
without `rw_ads`, or a member whose ad account role is VIEWER, never succeeds on retry, so the 403
is now a 400 naming that fix, as the LC13 conversion rule create does (#1077). A 403 is a definite
4xx, so the message does not say the form may exist.
