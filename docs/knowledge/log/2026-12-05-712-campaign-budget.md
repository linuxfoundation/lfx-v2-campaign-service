# 2026-12-05 — #712 The campaign resource and its index document return the recorded budget

**Update** — The campaign result type gains optional `budget_amount` (number) and `budget_type`
(`daily` | `lifetime`), read from the row's existing `budget_amount` and `budget_type` columns,
and `campaignDoc` indexes both under the same names (`omitempty`). No migration: the columns have
existed since `000002`, and `applyCampaignConfig` and `UpdateCampaignBudget` already write them.

- Pair rule: `budgetResult` returns both or neither; a row with either column NULL shows no
  budget, matching `pacingFor`.
- Currency: whole units of the ad account's own currency on Google Ads, Meta, Microsoft and X,
  USD on LinkedIn and Reddit. A request this service made, never an observation.
- Why: LFX One's Implement tab tells the user when a create returned an existing campaign
  (lfx-self-serve #6654, Google Ads reviewer finding B6). It reads the brief's campaigns from the
  Query Service, so the budget has to be on the index document to be shown there.
- Existing documents gain the fields on each campaign's next write, or on the `cmd/reindex`
  planned after the prod indexer token (#658).
