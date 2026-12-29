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

// optOutCatalogProducts keeps a new creative free of catalog products (#1223). From Graph v27.0 Meta may
// turn product_extensions on for a creative that does not set it, when a product set of the account's
// catalog matches the ad, so there every creative sets it OPT_OUT, whatever its enrollment, in the form
// Meta's v27.0 changelog gives. On v25.0 the body is left as it was.
func (c *Client) optOutCatalogProducts(body map[string]any) {
	if !c.graphV27 {
		return
	}
	freedom, _ := body["degrees_of_freedom_spec"].(map[string]any)
	if freedom == nil {
		freedom = map[string]any{}
		body["degrees_of_freedom_spec"] = freedom
	}
	features, _ := freedom["creative_features_spec"].(map[string]any)
	if features == nil {
		features = map[string]any{}
		freedom["creative_features_spec"] = features
	}
	features["product_extensions"] = map[string]any{"enroll_status": EnrollOptOut, "action_metadata": map[string]any{"type": "MANUAL"}}
}
