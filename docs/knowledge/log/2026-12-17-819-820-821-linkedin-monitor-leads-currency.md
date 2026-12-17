# 2026-12-17 — linkedin: creative count, leads and one spend currency on the reads (#819, #820, #821)

**Update** — three LinkedIn monitor-read gaps from the Google/LinkedIn gap briefs (rows L1, L3, L4b).

- **#819 creative count.** `account-monitor-campaign.creative_count` publishes the count
  `FillCreativeCounts` already read for ACTIVE campaigns (`model.AccountCampaignMetrics.CreativeCount`).
  Absent when not read (a PAUSED campaign, the flag off, a failed listing), a present 0 when measured.
- **#820 leads.** The monitor and the per-campaign metrics reads project `oneClickLeads` and
  `oneClickLeadFormOpens`. They reach `account-monitor-campaign.leads` / `lead_form_opens` and
  `campaign-metrics.leads` / `lead_form_opens`, absent when not measured. The metrics read
  publishes each total only when every element carried it; a negative fails the read (the monitor
  read leaves that campaign's count absent instead).
- **#821 one spend currency.** The per-campaign metrics read and the audience read switch from
  `costInUsd` to `costInLocalCurrency`, the unit the account monitor already used, and name the
  code: `campaign-metrics.currency` and `linkedin-ads-audience.account_currency`, from the ad
  account (`Client.CachedAccountCurrency`, memoized per account on the cached client — LinkedIn
  fixes an account's currency at creation). A failed currency read leaves the code absent and
  does not fail the read. On a USD account (LF Events, the only one granted in prod) every number is
  unchanged.
- **#821 bid currency.** `UpdateCampaignUnitCost` takes the currency, and the bid lever sends the
  one the campaign's current `unitCost` reports instead of `USD`; guard 5 refuses only an
  unreported or malformed code (it used to refuse every currency but USD). The create path still
  sends budgets and any create-time `unitCost` in USD.
