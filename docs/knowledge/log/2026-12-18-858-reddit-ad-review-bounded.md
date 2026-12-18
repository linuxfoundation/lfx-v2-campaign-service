# 2026-12-18 — Reddit ad review read: bounded deadline, strict listing (#858)

**Fix** — The account monitor's optional Reddit ad review read now gets at most 5 s of the call's
20 s deadline and is skipped when less than 13 s is left, so the account-wide totals and currency
reads after it keep their time. Each page is checked for repeated JSON keys before decoding, and a
missing or null `data`, or an ad with a missing, null or empty `effective_status`, fails the read
instead of reporting measured zeros. See
[internal/platform/reddit](../code/internal-platform-reddit.md).
