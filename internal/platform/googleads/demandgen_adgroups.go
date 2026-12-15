// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"fmt"
	"strings"
)

// ---------------------------------------------------------------------------
// More than one Demand Gen ad group (#460)
// ---------------------------------------------------------------------------
//
// A Demand Gen campaign used to get exactly one ad group, built from the campaign-level
// DemandGenCreative and DemandGenAudience. CampaignInput.DemandGenAdGroups lets a caller
// name several, each with its own creative and its own Audience — the shape of a live
// campaign split into, say, Retargeting and Prospecting. Two Demand Gen ad groups under
// one campaign, each with its own video ad, were accepted by a validateOnly probe on
// 2026-11-03.
//
// The cascade walks ONE shape either way: without the list, the preflight builds a
// single group from the campaign-level fields, named and targeted exactly as before, so
// a caller that omits the list sends the same requests and gets the same result.

// maxDemandGenAdGroups caps the list. A SERVICE bound, not Google's: every group's images
// are fetched and held in memory before the budget mutate, and every group adds four or
// more sequential mutates after the campaign exists — each one a point where a failure
// leaves a partial campaign to reconcile. Five covers the audience splits an event
// campaign uses (the live one has two) with room to spare.
const maxDemandGenAdGroups = 5

// DemandGenAdGroup is one named Demand Gen ad group in CampaignInput.DemandGenAdGroups.
//
// Geo and languages are NOT per group: CampaignInput.GeoTargets/ExcludedGeoTargets and
// Languages are attached to EVERY group, because Demand Gen takes both only at the ad
// group level (geo.go, demandgen_targeting.go) and a group created without them would
// serve worldwide in every language — a split by audience is not meant to also be a
// split by geography. Per-group targeting is a separate feature with its own refusals.
type DemandGenAdGroup struct {
	// Name labels the group. It is sanitized like every other name part. On a convention-named
	// campaign it is the whole ad group name (#766); otherwise it is appended to the campaign's
	// ad group name ("<event> - Demand Gen | <Name>"; "- Display" before #781), as on the Search ad-group list
	// (namedAdGroupName); two names equal under simple case folding (adGroupNameKey, as
	// on the Search and Display lists) are refused, because Google refuses
	// DUPLICATE_ADGROUP_NAME only after the earlier groups exist.
	Name string
	// Audience is this group's single Google Ads Audience, under the same rules as
	// CampaignInput.DemandGenAudience. Optional.
	Audience string
	// Demographics builds a NEW Audience for this group alone (#518), the same object and the
	// same rules as CampaignInput.DemandGenDemographics, created before the budget and
	// attached as this group's one Audience. Optional, refused beside Audience, and it
	// overrides a campaign-level DemandGenDemographics for this group. See
	// validateDemandGenGroupDemographics.
	Demographics *DemandGenDemographics
	// Creative and VideoCreative are this group's ad: exactly one of them, or Ads instead.
	// A named group with no ad cannot serve, and the list is new, so no caller depends on
	// that shape.
	Creative      DemandGenCreative
	VideoCreative DemandGenVideoCreative
	// Ads gives the group several ads (#474), each its own image or video creative, in
	// place of Creative/VideoCreative. See demandgen_ads.go.
	Ads []DemandGenAd
}

// demandGenGroupPlan is one validated Demand Gen ad group and its ads — none for the
// single group of a campaign created without a creative.
type demandGenGroupPlan struct {
	name     string
	audience string
	ads      []demandGenAdPlan
	// demographics is the group's own Audience to create (#518); nil when the entry sets no
	// Demographics. Set by validateDemandGenGroupDemographics.
	demographics *demandGenDemographicPlan
}

// validateDemandGenAdGroups resolves the groups the Demand Gen cascade creates. base is
// the single group the campaign-level fields describe; it is the whole answer when the
// list is absent. Pure, and run in preflightCampaignKind, so every refusal lands before
// the budget mutate.
func validateDemandGenAdGroups(kind, customerID string, in CampaignInput, base demandGenGroupPlan) ([]demandGenGroupPlan, error) {
	if len(in.DemandGenAdGroups) == 0 {
		if kind != campaignKindDemandGen {
			if len(in.DemandGenAds) > 0 {
				return nil, fmt.Errorf("google-ads: Demand Gen ads are not supported on %s; omit DemandGenAds", kind)
			}
			return nil, nil
		}
		// DemandGenAds (#474) replaces the single ad the two creative fields describe.
		if len(in.DemandGenAds) > 0 {
			if !in.DemandGenCreative.empty() || !in.DemandGenVideoCreative.empty() {
				return nil, fmt.Errorf("google-ads: DemandGenAds replaces the single Demand Gen ad, so DemandGenCreative and DemandGenVideoCreative must be empty; set each ad's creative instead")
			}
			ads, err := validateDemandGenAds("the campaign", base.name, in.DemandGenAds, in.ResolvedImages)
			if err != nil {
				return nil, err
			}
			base.ads = ads
		} else if len(base.ads) > 0 && base.ads[0].video.present {
			if err := validateDemandGenVideoAdName(demandGenVideoAdName(base.name)); err != nil {
				return nil, err
			}
		}
		return []demandGenGroupPlan{base}, nil
	}
	if kind != campaignKindDemandGen {
		return nil, fmt.Errorf("google-ads: Demand Gen ad groups are not supported on %s; omit "+
			"DemandGenAdGroups (%s)", kind, adGroupShapeHint(kind))
	}
	// The campaign-level creative and Audience describe the ONE group the list replaces;
	// with a list there is no single group for them to go on, and guessing would put an ad
	// or an Audience on a group the caller did not name.
	if !in.DemandGenCreative.empty() || !in.DemandGenVideoCreative.empty() || len(in.DemandGenAds) > 0 || strings.TrimSpace(in.DemandGenAudience) != "" {
		return nil, fmt.Errorf("google-ads: DemandGenAdGroups replaces the single ad group, so DemandGenCreative, DemandGenVideoCreative, DemandGenAds and DemandGenAudience must be empty; set the creative and Audience on each ad group instead")
	}
	if len(in.DemandGenAdGroups) > maxDemandGenAdGroups {
		return nil, fmt.Errorf("google-ads: %d Demand Gen ad groups requested, limit %d", len(in.DemandGenAdGroups), maxDemandGenAdGroups)
	}

	plans := make([]demandGenGroupPlan, 0, len(in.DemandGenAdGroups))
	seen := make(map[string]struct{}, len(in.DemandGenAdGroups))
	for i, g := range in.DemandGenAdGroups {
		label := sanitizeNamePart(g.Name)
		if label == "" {
			return nil, fmt.Errorf("google-ads: Demand Gen ad group %d has no name; each ad group needs a distinct label", i+1)
		}
		name := namedAdGroupName(in, base.name, label)
		if err := namedAdGroupNameTooLong(i+1, name, namedAdGroupBaseFields(in, adGroupBaseFieldsEventName)); err != nil {
			return nil, fmt.Errorf("google-ads: Demand Gen %w", err)
		}
		// Simple case folding, the key the Search and Display lists use (adGroupNameKey).
		key := adGroupNameKey(name)
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("google-ads: Demand Gen ad group name %q is used more than once; Google refuses duplicate ad group names (DUPLICATE_ADGROUP_NAME)", name)
		}
		seen[key] = struct{}{}

		plan := demandGenGroupPlan{name: name}
		var err error
		// The same check as the campaign-level DemandGenAudience: shape and THIS account's
		// customer id. The dispatch adapter refuses a group's Audience under DemandGenAudience's
		// per-deployment opt-in (GOOGLE_ADS_DEMAND_GEN_AUDIENCE_ENABLED, see
		// dispatch.googleAdsDemandGenAdGroupAudiencesSet).
		if plan.audience, err = validateDemandGenAudienceField(kind, customerID, fmt.Sprintf("the Audience of Demand Gen ad group %q", name), g.Audience); err != nil {
			return nil, err
		}
		owner := fmt.Sprintf("Demand Gen ad group %q", name)
		var creative demandGenCreativePlan
		var video demandGenVideoPlan
		switch hasImage, hasVideo, hasAds := !g.Creative.empty(), !g.VideoCreative.empty(), len(g.Ads) > 0; {
		case hasAds && (hasImage || hasVideo):
			return nil, fmt.Errorf("google-ads: %s sets Ads beside Creative or VideoCreative; Ads replaces the single ad, so set each ad's creative there instead", owner)
		case hasAds:
			if plan.ads, err = validateDemandGenAds(owner, name, g.Ads, in.ResolvedImages); err != nil {
				return nil, err
			}
		case hasImage && hasVideo:
			return nil, errDemandGenTwoCreatives(owner)
		case hasImage:
			if creative, err = validateDemandGenCreativeSpec(g.Creative, in.ResolvedImages); err != nil {
				return nil, fmt.Errorf("google-ads: Demand Gen ad group %q: %w", name, err)
			}
			plan.ads = singleDemandGenAd(name, creative, video)
		case hasVideo:
			if video, err = validateDemandGenVideoSpec(g.VideoCreative, in.ResolvedImages); err != nil {
				return nil, fmt.Errorf("google-ads: Demand Gen ad group %q: %w", name, err)
			}
			if err := validateDemandGenVideoAdName(demandGenVideoAdName(name)); err != nil {
				return nil, err
			}
			plan.ads = singleDemandGenAd(name, creative, video)
		default:
			return nil, fmt.Errorf("google-ads: %s has no creative; set its Creative (image), VideoCreative or Ads, because an ad group with no ad cannot serve", owner)
		}
		plans = append(plans, plan)
	}
	return plans, nil
}

// demandGenAdImages is one ad's fetched images: the image ad's, slot-indexed into
// demandGenImageSlots, or the video ad's logo.
type demandGenAdImages struct {
	images []fetchedImage
	logos  []fetchedImage
}

// fetchDemandGenGroupImages fetches every ad's images in every group in ONE
// fetchSlotImages walk, so the whole campaign shares one wall-clock budget and one
// maxCreativeTotalImageBytes total rather than one per group or ad — N groups or ads must
// not multiply what one create may hold in memory or spend fetching. Runs before the
// budget mutate, like every image fetch. The result is indexed [group][ad].
//
// For a single image-ad group the walk is exactly the one this cascade made before #460:
// the same five slots and the same URLs.
func (c *Client) fetchDemandGenGroupImages(ctx context.Context, groups []demandGenGroupPlan) ([][]demandGenAdImages, error) {
	type owner struct {
		group int
		ad    int
		base  int
		logo  bool
	}
	var (
		slots  []imageSlot
		urls   [][]string
		owners []owner
		// Every plan carries the same CampaignInput.ResolvedImages, so any present one's
		// map is the map.
		resolved map[string][]byte
	)
	out := make([][]demandGenAdImages, len(groups))
	for gi, g := range groups {
		out[gi] = make([]demandGenAdImages, len(g.ads))
		for ai, a := range g.ads {
			if a.creative.present {
				resolved = a.creative.resolved
				base := len(slots)
				for si, s := range demandGenImageSlots {
					slots = append(slots, s)
					urls = append(urls, a.creative.urls[si])
					owners = append(owners, owner{group: gi, ad: ai, base: base})
				}
			}
			if a.video.present {
				resolved = a.video.resolved
				slots = append(slots, demandGenVideoLogoSlot)
				urls = append(urls, a.video.logos)
				owners = append(owners, owner{group: gi, ad: ai, base: len(slots) - 1, logo: true})
			}
		}
	}
	if len(slots) == 0 {
		return out, nil
	}
	fetched, err := c.fetchSlotImages(ctx, slots, urls, resolved)
	if err != nil {
		return nil, err
	}
	for _, img := range fetched {
		o := owners[img.slot]
		// Re-indexed to the slot's position within ITS creative, which is what
		// createDemandGenAd's per-slot bucketing reads.
		img.slot -= o.base
		if o.logo {
			out[o.group][o.ad].logos = append(out[o.group][o.ad].logos, img)
		} else {
			out[o.group][o.ad].images = append(out[o.group][o.ad].images, img)
		}
	}
	return out, nil
}

// demandGenGroupStep tags a step line with its ad group when the caller named several, so
// the step list says which group each line is about. Empty for the single group, whose
// step lines are unchanged.
func demandGenGroupStep(multi bool, name string) string {
	if !multi {
		return ""
	}
	return fmt.Sprintf(" [ad group %q]", name)
}
