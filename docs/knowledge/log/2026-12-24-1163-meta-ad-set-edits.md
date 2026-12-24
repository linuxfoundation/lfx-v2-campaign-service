# 2026-12-24 — #1163 Editing one of several Meta ad sets

**Update** — On a campaign with several ad sets, the budget, targeting and add-ad requests take an `ad_set_id` that names
the one to change; without it they still answer 409. A new budget also updates the campaign's recorded total. A new end
date goes to every ad set not deleted or archived on Meta, and a change that stops part-way says which ad sets have it. The bid is shared and stays a 409.

A campaign with one ad set sends the same requests as before. No new flag: these campaigns exist only behind
`META_AD_SETS_ENABLED`. Not verified against a live ad account. See
[Meta ad sets](../architecture/meta-ad-sets.md) and [internal/dispatch](../code/internal-dispatch.md).
