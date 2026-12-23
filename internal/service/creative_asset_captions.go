// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
)

// SRT caption uploads (#1068).
//
// A stored SRT file is the English captions of a LinkedIn video variant
// (linkedInConfig.variants[].captionsAssetId), uploaded with the video through LinkedIn's Videos
// API at dispatch. Like an MP4 or a PDF it is checked STRUCTURALLY: linkedin.ValidateCaptionsSRT
// (UTF-8, at most linkedin.MaxVideoCaptionsBytes, one or more cues each with an index, a forward
// timing line and text), the same check the dispatch path repeats before any byte is sent. An SRT
// is stored with no width or height.

// validateSRTUpload reports whether b is a structurally valid SRT caption file. Its error is a
// ready-to-return Goa 400 that never quotes the bytes.
func validateSRTUpload(b []byte) error {
	if err := linkedin.ValidateCaptionsSRT(b); err != nil {
		return &briefs.BadRequestError{Code: "400", Message: "the uploaded bytes are not a usable SRT caption file: " + err.Error()}
	}
	return nil
}
