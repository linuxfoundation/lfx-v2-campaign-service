// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/nameregion"
)

// linkedinLabelRegion is the region of a geo target from its LinkedIn location name (#720): the
// whole name when it is a country ("Spain"), else its last comma-separated part, which is the
// country in the names LinkedIn's location search gives a city or state ("Madrid, Community of
// Madrid, Spain"), each looked up in the country table Meta and Reddit share (nameregion, #726).
// Case and surrounding space are ignored. "Global" for a name naming no listed country, such as a
// metropolitan area ("Greater Madrid Metropolitan Area") or a region ("Europe"): the segment then
// says what it always said rather than guess.
//
// The label is caller text, but it only selects one of nameregion's fixed words; it never reaches
// the name itself.
func linkedinLabelRegion(label string) string {
	if r, ok := nameregion.OfName(label); ok {
		return r
	}
	if i := strings.LastIndex(label, ","); i >= 0 {
		if r, ok := nameregion.OfName(label[i+1:]); ok {
			return r
		}
	}
	return nameregion.Global
}
