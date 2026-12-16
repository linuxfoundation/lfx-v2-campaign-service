# 2026-12-16 — reddit: custom audience ids may hold dots (#802)

**Fix** — the Reddit custom audiences picker read answered 503 in prod for the LF account. The log
said `custom audience list could not be confirmed: page 1: an audience has an unusable id`.
`ValidCustomAudienceID` allowed only letters, digits and underscores (the account-id charset), and
Reddit issues dotted audience ids such as `ca.129482487242828`. A single refused id fails the whole
read, so the picker could not list any audience.

The rule is now `customAudienceIDRe`: letters, digits and underscores in dot-separated runs, 1-64
characters. A dot only sits between two runs, so `.`, `..`, a leading or trailing dot and a dot run
are still refused. The create rules (`ValidateCustomAudienceIDs`) use the same rule, so a picked
dotted id is accepted on create too. Self-serve keeps its own copy of the rule
(`REDDIT_CUSTOM_AUDIENCE_ID_PATTERN`) and needs the same change. See
[Reddit Custom Audiences](../architecture/reddit-custom-audiences.md).
