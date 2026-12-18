# 2026-12-17 — Display: editorial-policy copy refused before create, policy refusals named (#833)

**Fix** — A responsive display ad's copy was checked only for length, count and duplicates,
while Google enforces its editorial policy at `adGroupAds:mutate`, the last mutate of the
Display cascade. Copy such as `Register now!`, an emoji or `REGISTER TODAY` could be refused
after the budget, campaign, ad group and image assets existed, leaving a campaign with no ad
and a retry blocked by `refuseIfCampaignExists`.

- `DisplayCopyPolicyViolation` (`internal/platform/googleads/display_copy_policy.go`) refuses
  the documented rules — emoji/unsupported characters, an exclamation mark in a headline,
  bullets and asterisk emphasis, repeated punctuation, letters separated by periods, gimmicky
  capitals — in the pure preflight, before anything is sent. Exported and table-tested so
  self-serve can mirror it.
- A POLICY_FINDING / POLICY_ERROR from Google is parsed into `apiError.PolicyFindings` and
  surfaced as "Google Ads policy refused headline 2 [TOPIC]" in the ad error and, through
  `UpstreamReason`, in the setup-incomplete operator message. No caller copy is echoed.
- Not done: resuming a stuck Display create by adding the ad to the existing ad group (#839).

See `code/internal-platform-googleads.md` § Display campaign creation.
