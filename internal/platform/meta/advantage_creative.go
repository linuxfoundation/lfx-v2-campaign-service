// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// Enroll statuses of an Advantage+ creative feature and of multi-advertiser ads (#831).
const (
	EnrollOptIn  = "OPT_IN"
	EnrollOptOut = "OPT_OUT"
)

// Advantage+ creative features set one by one in
// degrees_of_freedom_spec.creative_features_spec.<feature>.enroll_status (Marketing API v25.0).
// Since v22 the standard_enhancements bundle is deprecated and each feature is set on its own
// (Advantage+ creative get-started guide; v22 note, 17 Jan 2025). Meta applies image_touchups and
// image_animation to image ads only, video_auto_crop and video_filtering to video ads only; the
// rest apply to both. Only the features an LFX event ad can carry are listed, so the account's
// default no longer decides them silently.
var (
	advantageCreativeCommonFeatures = []string{"adapt_to_placement", "enhance_cta", "text_optimizations"}
	advantageCreativeImageFeatures  = []string{"image_animation", "image_touchups"}
	advantageCreativeVideoFeatures  = []string{"video_auto_crop", "video_filtering"}
)

// NormalizeCreativeEnrollment returns the enroll status to send for the Advantage+ creative
// features: "" (send nothing, the account defaults apply as before #831), OPT_IN or OPT_OUT,
// upper-cased and trimmed. Anything else is a refusal raised before any request.
func NormalizeCreativeEnrollment(status string) (string, error) {
	switch v := strings.ToUpper(strings.TrimSpace(status)); v {
	case "", EnrollOptIn, EnrollOptOut:
		return v, nil
	default:
		return "", creativeOptionInvalid("advantageCreative", "enroll status %s is not %s or %s", domain.CallerValue(status), EnrollOptIn, EnrollOptOut)
	}
}

// applyCreativeEnrollment sets degrees_of_freedom_spec and contextual_multi_ads on an adcreative
// body (#831). status is NormalizeCreativeEnrollment's result: "" leaves the body untouched. Every
// feature listed for the creative's media (image, video, or both in a mixed carousel) gets status, as a
// feature left out follows the account's default; Meta's guide says one that does not fit the ad is
// removed. Multi-advertiser ads are always OPT_OUT
// (Meta opts a creative in when contextual_multi_ads is absent). Both are create-time fields:
// whether an existing creative can be changed is not documented, so no update path sends them.
func applyCreativeEnrollment(body map[string]any, status string, image, video bool) {
	if status == "" {
		return
	}
	features := append([]string{}, advantageCreativeCommonFeatures...)
	if image {
		features = append(features, advantageCreativeImageFeatures...)
	}
	if video {
		features = append(features, advantageCreativeVideoFeatures...)
	}
	spec := make(map[string]any, len(features))
	for _, f := range features {
		spec[f] = map[string]any{"enroll_status": status}
	}
	body["degrees_of_freedom_spec"] = map[string]any{"creative_features_spec": spec}
	body["contextual_multi_ads"] = map[string]any{"enroll_status": EnrollOptOut}
}
