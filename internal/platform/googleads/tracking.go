// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

// ---------------------------------------------------------------------------
// Click tracking: the per-channel utm_medium on every final URL this client tags (#476),
// and why no campaign sets the account tracking template's utmcampaign parameter (#828).
// ---------------------------------------------------------------------------

// The Google Ads account carries an ACCOUNT-level tracking template that every campaign
// inherits and that this client cannot change:
//
//	{lpurl}?campaignid=…&utm_term={keyword}&utm_campaign={_utmcampaign}&utm_source=google&utm_medium=ppc&utm_id={campaignid}&hsa_…
//
// Google appends the template's parameters after the final URL's own query, so on a click
// every utm_* key the final URL carries comes FIRST. buildTaggedFinalURL puts utm_source,
// utm_medium, utm_campaign, utm_term and utm_content on every final URL, and HubSpot reads
// the first value of a repeated key, so those are what attribute.
//
// utm_campaign: #476 set a campaign custom parameter `utmcampaign` (the campaign name) so the
// template's `utm_campaign={_utmcampaign}` was not empty. Since #736 every final URL carries
// its own utm_campaign — the HubSpot token, else the event slug or name, and the preflight
// refuses a create whose event name is blank — so the parameter only made each click carry a
// second, different utm_campaign. No campaign create sends it any more (#828). The template's
// key still appears, empty, after the final URL's value: the key is the account's, not ours.
//
// utm_source and utm_medium: the final URL owns them. utm_source is `google` on both sides.
// utm_medium is the channel's (below) on the final URL and `ppc` in the template; the final
// URL's comes first, so HubSpot keeps the channel's. Dropping them from the final URL is the
// only way this client could make each appear once, and it would hand attribution to the
// template's generic `ppc` and lose source and medium entirely on any click the template does
// not reach (a campaign-level template, or a change to the account's). Removing them from the
// account template is an account change, not a code one.

// The utm_medium each channel's final URLs carry, matching what the team's own
// campaigns use: `paid-search` on Search, `display` on Demand Gen, Display and Video.
// Performance Max keeps `cpc` because one campaign spans search and display inventory,
// so neither of the other two names would be true of its clicks.
const (
	utmMediumSearch  = "paid-search"
	utmMediumDisplay = "display"
	utmMediumCPC     = "cpc"
)

// utmMediumFor maps a campaign kind to the utm_medium its final URLs carry. An unknown
// kind gets `cpc`, the value every channel carried before #476, rather than a guess.
func utmMediumFor(kind string) string {
	switch kind {
	case campaignKindSearch:
		return utmMediumSearch
	case campaignKindDemandGen, campaignKindDisplay, campaignKindVideo:
		return utmMediumDisplay
	case campaignKindPerformanceMax:
		return utmMediumCPC
	default:
		return utmMediumCPC
	}
}
