// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import "strings"

// Partnership ads (#1224): a second name in the ad's header, beside the connection's Page. From Meta's
// partnership ads guides, read 2026-12-30, never run live:
// https://developers.facebook.com/documentation/ads-commerce/marketing-api/ad-creative/partnership-ads/ads-creation
//
//   - The creative names the partner in facebook_branded_content.sponsor_page_id,
//     instagram_branded_content.sponsor_id, or both. Meta links the other account to the one given; when
//     the two are not linked, the ad does not run on that platform.
//   - Without the partner's permission Meta still accepts the ad and holds it pending, and asks the partner.
//     Two accounts of the same business need none.
//   - The guide's example also sends standard_enhancements, which Meta withdrew in v22.0. It is left out.

// partnerStep tells the caller why an ad naming a partner may not run.
const partnerStep = "The ads name a partner. Unless the partner has already given permission, Meta holds them pending and asks it; check their status in Meta Ads Manager"

// NormalizePartner trims and checks the partner in names. pageID is the connection's Page, "" where it is not
// known yet. A boost is refused: its creative is an existing post, which this does not cover.
func NormalizePartner(in CampaignInput, pageID string) (partnerPage, partnerInstagram string, err error) {
	partnerPage, partnerInstagram = strings.TrimSpace(in.PartnerPageID), strings.TrimSpace(in.PartnerInstagramUserID)
	for _, f := range []struct{ field, id, own, ownName string }{
		{"partnerPageId", partnerPage, strings.TrimSpace(pageID), "the connection's own Page"},
		{"partnerInstagramUserId", partnerInstagram, strings.TrimSpace(in.InstagramUserID), "instagramUserId"},
	} {
		switch {
		case f.id == "":
			continue
		case !numericIDRE.MatchString(f.id) || len(f.id) > maxMetaIDDigits:
			return "", "", creativeOptionInvalid(f.field, "must be the partner's numeric id, not a name or a link")
		case f.id == f.own:
			return "", "", creativeOptionInvalid(f.field, "is %s; name the partner's account", f.ownName)
		case IsBoostFormat(in.Format):
			return "", "", creativeOptionInvalid(f.field, "cannot be combined with format %s", FormatBoost)
		}
	}
	return partnerPage, partnerInstagram, nil
}

// applyPartner names in's partner on an adcreative body. in holds NormalizePartner's output.
func applyPartner(body map[string]any, in CampaignInput) {
	if in.PartnerPageID != "" {
		body["facebook_branded_content"] = map[string]any{"sponsor_page_id": in.PartnerPageID}
	}
	if in.PartnerInstagramUserID != "" {
		body["instagram_branded_content"] = map[string]any{"sponsor_id": in.PartnerInstagramUserID}
	}
}
