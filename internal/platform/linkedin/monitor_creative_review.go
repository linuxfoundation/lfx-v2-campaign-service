// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"bytes"
	"encoding/json"
	"regexp"
	"sort"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// The creative review read (#874) takes four fields from each element of the creatives finder
// response FillCreativeCounts already walks, so it costs no extra call. Their meaning and enums
// are the Creatives API's at the LinkedIn-Version this client sends (202611):
// https://learn.microsoft.com/en-us/linkedin/marketing/integrations/ads/account-structure/create-and-manage-creatives?view=li-lms-2026-11
//
//   - review: {status: PENDING | APPROVED | REJECTED | NEEDS_REVIEW, rejectionReasons: [...]},
//     read-only, absent while the creative is a DRAFT. The finder's documented sample omits it,
//     so its absence is read as "no review", never as a failure.
//   - isServing: whether the creative is serving now.
//   - servingHoldReasons: why it is not serving; absent while it serves.
//   - intendedStatus: ACTIVE | PAUSED | DRAFT | ARCHIVED | CANCELED | PENDING_DELETION | REMOVED.

// linkedinEnumToken is the shape every value of these enums has. A value of any other shape is
// not passed on: its stable field reads "other" and its raw field is left empty, so no upstream
// text of arbitrary shape or length reaches the response.
var linkedinEnumToken = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

// linkedinReviewStatuses are review.status's documented values.
var linkedinReviewStatuses = map[string]bool{"PENDING": true, "APPROVED": true, "REJECTED": true, "NEEDS_REVIEW": true}

// linkedinHoldReasons are servingHoldReasons' documented values, each with the creative state it
// puts a non-serving creative in when nothing earlier in creativeState's order applies.
var linkedinHoldReasons = map[string]string{
	"STOPPED":                          model.LinkedInCreativePaused,
	"UNDER_REVIEW":                     model.LinkedInCreativeInReview,
	"REJECTED":                         model.LinkedInCreativeRejected,
	"FORM_HOLD":                        model.LinkedInCreativeHeld,
	"PROCESSING":                       model.LinkedInCreativeInReview,
	"PROCESSING_FAILED":                model.LinkedInCreativeHeld,
	"REFERRED_CONTENT_QUALITY_HOLD":    model.LinkedInCreativeHeld,
	"JOB_POSTING_ON_HOLD":              model.LinkedInCreativeHeld,
	"JOB_POSTING_INVALID":              model.LinkedInCreativeHeld,
	"CAMPAIGN_STOPPED":                 model.LinkedInCreativeCampaignHold,
	"ACCOUNT_TOTAL_BUDGET_HOLD":        model.LinkedInCreativeCampaignHold,
	"ACCOUNT_END_DATE_HOLD":            model.LinkedInCreativeCampaignHold,
	"CAMPAIGN_START_DATE_HOLD":         model.LinkedInCreativeCampaignHold,
	"CAMPAIGN_END_DATE_HOLD":           model.LinkedInCreativeCampaignHold,
	"CAMPAIGN_TOTAL_BUDGET_HOLD":       model.LinkedInCreativeCampaignHold,
	"CAMPAIGN_AUDIENCE_COUNT_HOLD":     model.LinkedInCreativeCampaignHold,
	"CAMPAIGN_GROUP_START_DATE_HOLD":   model.LinkedInCreativeCampaignHold,
	"CAMPAIGN_GROUP_END_DATE_HOLD":     model.LinkedInCreativeCampaignHold,
	"CAMPAIGN_GROUP_TOTAL_BUDGET_HOLD": model.LinkedInCreativeCampaignHold,
	"CAMPAIGN_GROUP_STATUS_HOLD":       model.LinkedInCreativeCampaignHold,
	"ACCOUNT_SERVING_HOLD":             model.LinkedInCreativeCampaignHold,
}

// creativeReviewFields are the raw fields of one finder element the review read uses. Each is a
// json.RawMessage, so a value of an unexpected type never fails the page's decode (and with it
// the creative count): it is read by creativeStatus as unknown instead.
type creativeReviewFields struct {
	Review             json.RawMessage `json:"review"`
	IsServing          json.RawMessage `json:"isServing"`
	ServingHoldReasons json.RawMessage `json:"servingHoldReasons"`
	IntendedStatus     json.RawMessage `json:"intendedStatus"`
}

// enumToken returns raw as a string when it is a JSON string of an enum token's shape, else "".
func enumToken(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil || !linkedinEnumToken.MatchString(s) {
		return ""
	}
	return s
}

// enumTokens reads raw as a JSON array, each element through enumToken, at most
// model.MaxLinkedInReasonTokens of them. Anything but an array reads as none.
func enumTokens(raw json.RawMessage) []string {
	var els []json.RawMessage
	if json.Unmarshal(raw, &els) != nil {
		return nil
	}
	if len(els) > model.MaxLinkedInReasonTokens {
		els = els[:model.MaxLinkedInReasonTokens]
	}
	out := make([]string, 0, len(els))
	for _, el := range els {
		out = append(out, enumToken(el))
	}
	return out
}

// creativeStatus maps one finder element's review fields to a LinkedInCreativeStatus with its
// state. creativeID is the element's numeric id.
func creativeStatus(creativeID string, f creativeReviewFields) model.LinkedInCreativeStatus {
	st := model.LinkedInCreativeStatus{CreativeID: creativeID, IntendedStatus: enumToken(f.IntendedStatus)}
	switch string(bytes.TrimSpace(f.IsServing)) {
	case "true":
		v := true
		st.IsServing = &v
	case "false":
		v := false
		st.IsServing = &v
	}
	var review struct {
		Status           json.RawMessage `json:"status"`
		RejectionReasons json.RawMessage `json:"rejectionReasons"`
	}
	if trimmed := bytes.TrimSpace(f.Review); len(trimmed) > 0 && trimmed[0] == '{' && json.Unmarshal(trimmed, &review) == nil {
		st.ReviewStatusRaw = enumToken(review.Status)
		switch {
		case linkedinReviewStatuses[st.ReviewStatusRaw]:
			st.ReviewStatus = strings.ToLower(st.ReviewStatusRaw)
		case len(review.Status) > 0 && string(review.Status) != "null":
			st.ReviewStatus = "other"
		}
		for _, r := range enumTokens(review.RejectionReasons) {
			if r != "" {
				st.RejectionReasons = append(st.RejectionReasons, r)
			}
		}
	}
	for _, raw := range enumTokens(f.ServingHoldReasons) {
		stable := "other"
		if _, known := linkedinHoldReasons[raw]; known {
			stable = strings.ToLower(raw)
		}
		st.ServingHoldReasons = append(st.ServingHoldReasons, stable)
		st.ServingHoldReasonsRaw = append(st.ServingHoldReasonsRaw, raw)
	}
	st.State = creativeState(st)
	return st
}

// creativeState is the state model.LinkedInCreative* documents, in its order.
func creativeState(st model.LinkedInCreativeStatus) string {
	if st.IsServing != nil && *st.IsServing {
		return model.LinkedInCreativeServing
	}
	switch st.IntendedStatus {
	case "ARCHIVED", "CANCELED", "PENDING_DELETION", "REMOVED":
		return model.LinkedInCreativeArchived
	}
	if st.IsServing == nil {
		return model.LinkedInCreativeUnknown
	}
	holds := make(map[string]bool, len(st.ServingHoldReasonsRaw))
	for _, raw := range st.ServingHoldReasonsRaw {
		if s, ok := linkedinHoldReasons[raw]; ok {
			holds[s] = true
		}
	}
	switch {
	case st.ReviewStatusRaw == "REJECTED" || holds[model.LinkedInCreativeRejected]:
		return model.LinkedInCreativeRejected
	// Paused ahead of in review and held: an ad its advertiser stopped will not serve when
	// LinkedIn's review or hold clears, so activating it is the first thing to do.
	case holds[model.LinkedInCreativePaused] || st.IntendedStatus == "PAUSED" || st.IntendedStatus == "DRAFT":
		return model.LinkedInCreativePaused
	case st.ReviewStatusRaw == "PENDING" || st.ReviewStatusRaw == "NEEDS_REVIEW" || holds[model.LinkedInCreativeInReview]:
		return model.LinkedInCreativeInReview
	case holds[model.LinkedInCreativeHeld]:
		return model.LinkedInCreativeHeld
	case holds[model.LinkedInCreativeCampaignHold]:
		return model.LinkedInCreativeCampaignHold
	}
	return model.LinkedInCreativeUnknown
}

// creativeListRank orders LinkedInCreativeReview.Creatives: what needs fixing first.
var creativeListRank = map[string]int{
	model.LinkedInCreativeRejected:     0,
	model.LinkedInCreativeHeld:         1,
	model.LinkedInCreativeInReview:     2,
	model.LinkedInCreativeUnknown:      3,
	model.LinkedInCreativeCampaignHold: 4,
	model.LinkedInCreativePaused:       5,
}

// summarizeCreativeReview builds a campaign's LinkedInCreativeReview from its creatives' statuses,
// as model.LinkedInServingState* documents. nil when there are none.
func summarizeCreativeReview(statuses []model.LinkedInCreativeStatus) *model.LinkedInCreativeReview {
	if len(statuses) == 0 {
		return nil
	}
	rv := &model.LinkedInCreativeReview{}
	var listed []model.LinkedInCreativeStatus
	for _, st := range statuses {
		switch st.State {
		case model.LinkedInCreativeServing:
			rv.Serving++
		case model.LinkedInCreativeRejected:
			rv.Rejected++
		case model.LinkedInCreativeInReview:
			rv.InReview++
		case model.LinkedInCreativeHeld:
			rv.Held++
		case model.LinkedInCreativePaused:
			rv.Paused++
		case model.LinkedInCreativeCampaignHold:
			rv.CampaignHold++
		case model.LinkedInCreativeArchived:
			rv.Archived++
		default:
			rv.Unknown++
		}
		if st.State != model.LinkedInCreativeServing && st.State != model.LinkedInCreativeArchived {
			listed = append(listed, st)
		}
	}
	live := len(statuses) - rv.Archived
	switch {
	case rv.Serving > 0:
		rv.ServingState = model.LinkedInServingStateServing
	case rv.Unknown > 0:
		rv.ServingState = model.LinkedInServingStateUnknown
	case live > 0 && rv.Rejected == live:
		rv.ServingState = model.LinkedInServingStateAllRejected
	case live > 0 && rv.Rejected+rv.InReview+rv.Held == live:
		rv.ServingState = model.LinkedInServingStateAdsHeld
	case rv.CampaignHold > 0:
		rv.ServingState = model.LinkedInServingStateCampaignHold
	default:
		rv.ServingState = model.LinkedInServingStateAdsPaused
	}
	sort.SliceStable(listed, func(i, j int) bool {
		a, b := listed[i], listed[j]
		if ra, rb := creativeListRank[a.State], creativeListRank[b.State]; ra != rb {
			return ra < rb
		}
		if len(a.CreativeID) != len(b.CreativeID) {
			return len(a.CreativeID) < len(b.CreativeID)
		}
		return a.CreativeID < b.CreativeID
	})
	if len(listed) > model.MaxLinkedInCreativeStatuses {
		listed = listed[:model.MaxLinkedInCreativeStatuses]
		rv.CreativesTruncated = true
	}
	rv.Creatives = listed
	return rv
}
