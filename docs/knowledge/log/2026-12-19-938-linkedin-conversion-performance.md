# 2026-12-19 — LinkedIn per-conversion-rule read (#938)

**Creation** — `get-campaign-conversion-performance` (`GET .../briefs/{brief_id}/campaigns/{campaign_id}/conversion-performance?days=`)
reads one LinkedIn campaign's conversions per conversion rule with one Ad Analytics
pivot=CONVERSION request, filtered by the campaign and its recorded ad account, over the account
monitor's trailing-days window, projecting only the documented conversion fields. Rule names come
from a best-effort read of the account's conversion rules, the value's currency from the ad
account. Read-only, no flag, under the existing `briefs/**` rule. LinkedIn row L17. See
[LinkedIn Conversion Performance](../architecture/linkedin-conversion-performance.md).
