// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"errors"
	"fmt"
	"strings"
)

// noAdConfirmedStep ends the Steps of a create without a confirmed ad when one may still exist.
const noAdConfirmedStep = "No ad is confirmed — check Meta Ads Manager for ads that may exist before creating any there"

// adOutcomeUnclear reports whether a failed creative or ad create may still have made one, as AddAd reads
// it. It is stricter than createOutcomeAmbiguous: only a refusal Meta states clearly is definite, so an
// HTTP 408, a transient error, Graph's generic codes 1 and 2, and an answer without a Graph error are not.
func adOutcomeUnclear(err error) bool {
	return ClassifyAdSetWrite(err) == AdSetWriteUnconfirmed
}

// displayDestination is what the Steps line of variant i's ad says it opens: the registration page, or the
// Instant Form for a video lead ad, which carries no other link (withLeadForm), a phone call, or
// a chat.
func displayDestination(in CampaignInput, i int, video preparedVideo) string {
	if in.LeadFormID != "" && video.videoID != "" {
		return "Instant Form " + in.LeadFormID
	}
	if in.CallPhoneNumber != "" {
		return "a phone call"
	}
	if in.MessageApp != "" {
		return messageApps[in.MessageApp].label
	}
	return displayMetaUTMURL(in, i)
}

// The Steps lines of a variant that got no ad. i is the variant's 0-based position.

// videoFailureStep is the line for a variant whose video was not uploaded or not ready.
func videoFailureStep(i int, err error) string {
	msg := fmt.Sprintf("Ad %d failed: %s, so no creative or ad was created for variant %d", i+1, err.Error(), i+1)
	var vse *videoStageError
	if errors.As(err, &vse) && vse.ambiguous {
		msg += " (re-dispatching will NOT recreate this ad: the campaign persists as created_degraded and is reused as-is, so reconcile this variant in Meta Ads Manager)"
	}
	return msg
}

// variantStepErrText is what a Step may say about err. A video variant has no ImageURL; its creative
// carries Meta's thumbnail URL instead (none when the variant brings its own image, #1031), so that is
// the URL to protect, and a non-Graph body (a proxy page that may echo the request) is dropped first.
func variantStepErrText(variant AdVariant, video preparedVideo, err error) string {
	if StoryImageField(variant) != "" { // two images, either of which may be sent by URL (#1167)
		return scrubDynamicErr(err, []DynamicImage{{ImageURL: strings.TrimSpace(variant.ImageURL)}, {ImageURL: strings.TrimSpace(variant.StoryImageURL)}})
	}
	url := variant.ImageURL
	if video.videoID != "" {
		url, err = video.thumbnail, errors.New(stepSafeErrText(err, len(err.Error())))
	}
	return scrubURLFromErr(err, url, 300)
}

// variantFailureStep is the line for a variant whose image, creative or ad failed. creativeID is the
// creative left without an ad, if one was made.
func variantFailureStep(i int, variant AdVariant, video preparedVideo, creativeID string, err error) string {
	text := variantStepErrText(variant, video, err)
	// Upload-stage first: the failure is definite about the ad and the creative (neither request was
	// sent) even when it is ambiguous about the library image, so it must not get the ad-focused
	// UNCONFIRMED wording below.
	var upErr *uploadStageError
	if errors.As(err, &upErr) {
		msg := fmt.Sprintf("Ad %d failed: image upload did not complete, so no creative or ad was created for variant %d: %s", i+1, i+1, text)
		if createOutcomeAmbiguous(upErr.err) {
			// Only the IMAGE is in doubt, and it is content-addressed, so it needs no cleanup. The
			// line must NOT promise that re-dispatching repairs the variant: the shortfall persists as
			// created_degraded, which a later dispatch reuses without running any ad step again.
			msg += " (the library image upload may have landed; it is content-addressed, so it needs no cleanup — but re-dispatching will NOT recreate this ad: the campaign persists as created_degraded and is reused as-is, so reconcile this variant in Meta Ads Manager)"
		}
		return msg
	}
	// An unclear error means Meta MAY already have created the object, so "create it manually" could
	// duplicate it: verify first. A refusal Meta states clearly created nothing and keeps the definite
	// wording.
	orphan := ""
	if creativeID != "" {
		orphan = fmt.Sprintf(" (orphaned creative: %s)", creativeID)
	}
	if adOutcomeUnclear(err) {
		return fmt.Sprintf("Ad/creative creation outcome UNCONFIRMED for variant %d; it may have been created — verify in Meta Ads Manager before recreating%s: %s", i+1, orphan, text)
	}
	return fmt.Sprintf("Ad %d failed: %s%s", i+1, text, orphan)
}
