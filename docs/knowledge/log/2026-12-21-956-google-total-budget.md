# 2026-12-21 — Google campaign total budget at create (G16, #956)

**Update** — `googleAdsConfig.lifetimeBudget: true` creates the campaign budget as a Google
campaign total budget (`period: CUSTOM_PERIOD`, `totalAmountMicros`) on Search, Performance Max and
Demand Gen, behind the new `GOOGLE_ADS_TOTAL_BUDGET_ENABLED` (chart default `"false"`). The
client's preflight refuses it on Display and Video, without both flight dates, or for a flight
outside 3 to 90 days (365 on Demand Gen). The row's `budget_type` is `lifetime`. The daily budget
body is unchanged (`total_budget.go`, `internal/dispatch/googleads.go`). A total-budget create whose 2xx names no budget is
refused rather than recovered by lookup, and the account monitor reads the total so it raises no
placeholder-daily-budget item for it.
