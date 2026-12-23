// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"fmt"
	"net/netip"
	"strings"
)

// IP and mobile app category exclusions (C14, #1100). Both are negative campaign criteria sent in
// the Step 4 campaignCriteria:mutate batch: ipBlock {ipAddress} (an address or a CIDR range) and
// mobileAppCategory {mobileAppCategoryConstant}. Not yet probed: the validateOnly probes are listed
// on #1100, and the dispatcher keeps each behind its own flag (GOOGLE_ADS_IP_EXCLUSIONS_ENABLED,
// GOOGLE_ADS_APP_CATEGORY_EXCLUSIONS_ENABLED) until they pass.

const (
	// maxIPExclusions is Google Ads' documented ceiling of IP exclusions on one campaign.
	maxIPExclusions = 500
	// maxAppCategoryExclusions bounds one create's app category exclusions. It is this client's
	// bound, well above Google's category count, so a runaway list is refused before the budget.
	maxAppCategoryExclusions = 500
)

// ipBlockInfo is IpBlockInfo.
type ipBlockInfo struct {
	IPAddress string `json:"ipAddress"`
}

// mobileAppCategoryInfo is MobileAppCategoryInfo.
type mobileAppCategoryInfo struct {
	MobileAppCategoryConstant string `json:"mobileAppCategoryConstant"`
}

// validateIPExclusions checks ExcludedIPAddresses for kind. Search, Display and Performance Max
// take them; Demand Gen and Video are refused by name until their probe passes. Each entry must
// parse as an IP address or a CIDR range, and is sent in its canonical form; exact repeats after
// that collapse.
func validateIPExclusions(kind string, in []string) ([]ipBlockInfo, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if kind != campaignKindSearch && kind != campaignKindDisplay && kind != campaignKindPerformanceMax {
		return nil, fmt.Errorf("google-ads: excludedIpAddresses are not supported on %s (this client sends IP exclusions on Search, Display and Performance Max only; the %s probe is listed on #1100); omit them", kind, kind)
	}
	out := make([]ipBlockInfo, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for i, raw := range in {
		s := strings.TrimSpace(raw)
		var canon string
		if strings.Contains(s, "/") {
			p, err := netip.ParsePrefix(s)
			if err != nil {
				return nil, fmt.Errorf("google-ads: excluded IP address %d (%q) is not an IP address or CIDR range", i, capForError(raw))
			}
			// A /0 range excludes every address, so the campaign could never serve.
			if p.Bits() == 0 {
				return nil, fmt.Errorf("google-ads: excluded IP range %d (%q) would exclude every address", i, capForError(raw))
			}
			if p.Masked() != p {
				return nil, fmt.Errorf("google-ads: excluded IP range %d (%q) has host bits set; give the range's network address (%s)", i, capForError(raw), p.Masked())
			}
			canon = p.String()
		} else {
			a, err := netip.ParseAddr(s)
			if err != nil || a.Zone() != "" {
				return nil, fmt.Errorf("google-ads: excluded IP address %d (%q) is not an IP address or CIDR range", i, capForError(raw))
			}
			canon = a.String()
		}
		if _, dup := seen[canon]; dup {
			continue
		}
		seen[canon] = struct{}{}
		out = append(out, ipBlockInfo{IPAddress: canon})
	}
	if len(out) > maxIPExclusions {
		return nil, fmt.Errorf("google-ads: a campaign takes at most %d IP exclusions, got %d", maxIPExclusions, len(out))
	}
	return out, nil
}

// validateAppCategoryExclusions checks ExcludedMobileAppCategories for kind. Display alone takes
// them, at campaign level. Each entry is a numeric mobile app category constant id, or its full
// resource name; repeats collapse.
func validateAppCategoryExclusions(kind string, in []string) ([]mobileAppCategoryInfo, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if kind != campaignKindDisplay {
		return nil, fmt.Errorf("google-ads: excludedMobileAppCategories are not supported on %s (this client sends app category exclusions on Display only; the probe is listed on #1100); omit them", kind)
	}
	out := make([]mobileAppCategoryInfo, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for i, raw := range in {
		// canonicalCampaignID, as for geo ids: the canonical base-10 spelling of a positive int64,
		// so 0, a leading zero and an overflow are refused here, before the budget exists.
		id := strings.TrimPrefix(strings.TrimSpace(raw), "mobileAppCategoryConstants/")
		if canonicalCampaignID(id) == "" {
			return nil, fmt.Errorf("google-ads: excluded mobile app category %d (%q) must be the canonical spelling of a positive mobile app category constant id", i, capForError(raw))
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, mobileAppCategoryInfo{MobileAppCategoryConstant: "mobileAppCategoryConstants/" + id})
	}
	if len(out) > maxAppCategoryExclusions {
		return nil, fmt.Errorf("google-ads: this client takes at most %d app category exclusions on one campaign, got %d", maxAppCategoryExclusions, len(out))
	}
	return out, nil
}
