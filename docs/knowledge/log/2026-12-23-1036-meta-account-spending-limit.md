# 2026-12-23 — #1036 Meta ad account spending limit

**Creation** — `GET /projects/{p}/meta-ads/spending-limit` (`get-meta-account-spending-limit`) reads the
ad account's `spend_cap` and `amount_spent`: the limit, the amount spent, what is left and the currency.
Gated on `global_marketing_ops`, like the other reads of the shared account. No flag, nothing persisted,
and the limit itself is never written.

Source: Meta's Ad Account reference. That the read amounts are in minor units is not verified against
a live ad account.
