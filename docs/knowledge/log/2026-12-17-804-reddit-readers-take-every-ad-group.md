# 2026-12-17 — reddit: the readers take every recorded ad group (#804)

**Update** — #804 asks a Reddit create with both subreddits and keywords to make one ad group per
targeting type, so each is measured and optimised on its own. This first part changes no create:
it teaches the readers of the persisted result the list before any row holds one.

- `reddit.CampaignResult.AdGroups` (`AdGroupResult`: name, id, targeting type, ad ids) lists every
  ad group; `adGroupId` stays the first, and a row without the list reads as its one `adGroupId`.
- The status toggle (`UpdateCampaignTreeStatus`) lifts and pauses every ad group in the same
  children-first / campaign-first order.
- Keyword reads and removals address the `keywords` ad group; several with none of them is refused.
- A bid write and a negative-keyword add are refused for a campaign with several ad groups: each
  writes one ad group, and writing one would leave the other on the old bid or the excluded terms.
  Both refusals wrap `domain.ErrCampaignSeveralAdGroups`, which the service maps to a 409 that says
  why (before the generic unaddressable text).

See [Keyword targeting on Reddit and X](../architecture/keyword-targeting-reddit-x.md).
