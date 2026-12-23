// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"errors"
	"fmt"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// Creative rotation at create time (#963).
//
// SOURCE. LinkedIn Marketing API, "Create and Manage Campaigns" (li-lms-2026-11, the version this
// client sends), campaign schema, consulted 2026-12-21:
//
//   - creativeSelection (CampaignCreativeSelection, optional, default OPTIMIZED):
//     ROUND_ROBIN "Rotate through available creatives to serve them as evenly as possible";
//     OPTIMIZED "Bias selection taking into account such as expected performance. Not available
//     for Message and Conversation Ads (type=SPONSORED_INMAILS)". Connected TV campaigns take
//     ROUND_ROBIN only.
//
// This service creates only SPONSORED_UPDATES and TEXT_AD campaigns (campaignTypeFor), never
// Message, Conversation or Connected TV ones, and the page states no objective rule for either
// type, so both values are allowed on every create this client makes. Omitted, nothing is sent
// and LinkedIn applies its default, as every create before #963 did.

// FieldCreativeSelection is the option's name, as linkedInConfig spells it and as the campaign
// body does.
const FieldCreativeSelection = "creativeSelection"

// The two CampaignCreativeSelection values.
const (
	CreativeSelectionOptimized  = "OPTIMIZED"
	CreativeSelectionRoundRobin = "ROUND_ROBIN"
)

// ErrCreativeSelectionInvalid marks a creativeSelection this client refuses before any request.
var ErrCreativeSelectionInvalid = errors.New("linkedin: creative selection not accepted")

// ValidateCreativeSelection refuses a value outside the two LinkedIn documents. "" means not
// chosen and is accepted. The value must be spelled exactly as LinkedIn spells it. The rejected
// value is echoed only through domain.CallerValue, so a pasted token or signed URL is withheld.
func ValidateCreativeSelection(v string) error {
	switch v {
	case "", CreativeSelectionOptimized, CreativeSelectionRoundRobin:
		return nil
	}
	return fmt.Errorf("%w: %s %s: must be %s", ErrCreativeSelectionInvalid, FieldCreativeSelection, domain.CallerValue(v),
		strings.Join([]string{CreativeSelectionOptimized, CreativeSelectionRoundRobin}, " or "))
}

// applyCreativeSelection writes the choice into a campaign create body, only when one was made.
func applyCreativeSelection(body map[string]any, v string) {
	if v != "" {
		body[FieldCreativeSelection] = v
	}
}
