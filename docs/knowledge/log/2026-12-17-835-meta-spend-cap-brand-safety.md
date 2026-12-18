# 2026-12-17 — #835 Meta spend cap, brand safety and block list picker (E7)

**Creation** — Three optional Meta create inputs and one picker read, each behind a default-off flag
until a paused probe:

- `metaConfig.spendCap` → the campaign's `spend_cap` (Meta: an integer in the currency's subunit,
  minimum 100 USD or the local equivalent; a campaign field, not an ad set one). Whole
  account-currency units like `budget`, encoded with the create's own offset. Not positive is a 400;
  under 100 USD on a USD account fails the job before any write. `META_SPEND_CAP_ENABLED`.
- `metaConfig.brandSafety` → the ad set's `targeting.brand_safety_content_filter_levels` (one level
  per tier: FACEBOOK_, AN_, FEED_ × RELAXED, STANDARD, STRICT) and
  `targeting.excluded_publisher_list_ids` (numeric, at most 200). `META_BRAND_SAFETY_ENABLED`. A
  non-empty `excludedPublisherListIds` names resources of the shared ad account, so it is on the
  marketing-ops create gate (`MetaMarketingOpsInputs`).
- `GET /projects/{p}/meta-ads/publisher-block-lists` (`list-meta-publisher-block-lists`) reads
  `/act_{id}/publisher_block_lists?fields=id,name`, gated on `global_marketing_ops` like the other
  shared-account pickers, and off (400) while `META_BRAND_SAFETY_ENABLED` is not "true".

Docs: Ad Account campaigns edge (`spend_cap`), adsets edge (no `spend_cap`), Placement Targeting
reference (both targeting fields), Ad Account `publisher_block_lists` edge and the Publisher Block
Lists API.

Pre-PR review follow-up: excluded block list ids are now read against the ad account's lists before
the first write (an unknown id orphaned a campaign at the ad set POST), a spend cap at or above
Meta's remove-the-cap value 922337203685478 is refused, and the spend-cap error no longer calls the
amount a "budget".

PR #848 review: a create that reuses a campaign by name (ReconcileByName) used to drop a requested
spend cap with only a step. It now reads the reused campaign's `spend_cap` and refuses before any
write unless it matches. The README and values.yaml now say the input is in whole currency units.
