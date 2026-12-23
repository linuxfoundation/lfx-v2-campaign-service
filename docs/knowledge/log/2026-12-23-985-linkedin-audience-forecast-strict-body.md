# 2026-12-23 — LinkedIn audience forecast: strict body (#985)

**Fix** — PR review of `forecast-linkedin-ads-audience` (cs#992). Goa's typed decode dropped an
unknown key (a misspelled `targeting.excldue`) and turned an `employer_exclusions` `null` entry
into a blank that validation removed, so the forecast could count a wider audience for input the
create refuses (dispatch `checkTargetingShape`). The connections server now decodes that route
with `middleware.ConnectionRequestDecoder`: unknown keys anywhere in the body, and trailing JSON,
are a 400 with a fixed sentence that quotes no caller key; every other route keeps
`goahttp.RequestDecoder`. Each `employer_exclusions` entry must be a non-empty string. See
[internal/middleware](../code/internal-middleware.md).
