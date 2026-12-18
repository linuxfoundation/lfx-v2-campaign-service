// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"fmt"
	"slices"
	"strings"
)

// ---------------------------------------------------------------------------
// Responsive search ad pinning (G11, #869): AdTextAsset.pinned_field, which fixes a
// headline or description to one position of the rendered ad. Pure validation, no
// network calls; the pins ride on the adPlan composeAdCopy built and are sent by
// createAdGroupAndAd as each asset's pinnedField.
// ---------------------------------------------------------------------------

// The settable ServedAssetFieldType values for a responsive search ad. Google's other values
// (HEADLINE_LONG, LONG_HEADLINE, …) are output-only for reporting and refused on a mutate with
// AssetLinkError.INVALID_PINNED_FIELD, so they are refused here first.
const (
	PinHeadline1    = "HEADLINE_1"
	PinHeadline2    = "HEADLINE_2"
	PinHeadline3    = "HEADLINE_3"
	PinDescription1 = "DESCRIPTION_1"
	PinDescription2 = "DESCRIPTION_2"
)

var (
	headlinePinFields    = []string{PinHeadline1, PinHeadline2, PinHeadline3}
	descriptionPinFields = []string{PinDescription1, PinDescription2}
)

// TextPin pins one line of a responsive search ad to a position. Text names the line by its
// exact text after trimming, the same text composeAdCopy keeps (a line's text is unique within
// its list, since duplicates are dropped). PinnedField is one of HEADLINE_1..3 for a headline
// and DESCRIPTION_1..2 for a description, case-insensitive.
//
// A line with no pin is unpinned and may serve in any position of its kind, which is what
// every line did before pins existed.
type TextPin struct {
	Text        string
	PinnedField string
}

// applyAdPins resolves the caller's pins onto one composed ad. No pins leaves the ad exactly
// as composeAdCopy built it, so its assets marshal to the bytes sent before G11.
func applyAdPins(ad *adPlan, headlinePins, descriptionPins []TextPin) error {
	if len(headlinePins) == 0 && len(descriptionPins) == 0 {
		return nil
	}
	var err error
	if ad.headlinePins, err = resolvePins("headline", ad.headlines, headlinePins, headlinePinFields); err != nil {
		return err
	}
	ad.descriptionPins, err = resolvePins("description", ad.descriptions, descriptionPins, descriptionPinFields)
	return err
}

// resolvePins maps each pin onto its line and checks that the pinned ad can still be filled.
// It returns the pin per line, parallel to lines ("" = unpinned), or nil when pins is empty.
//
// The fill rule is Google's, from the Responsive Search Ads guide
// (https://developers.google.com/google-ads/api/docs/responsive-search-ads/overview, "Pinning"):
// every position — HEADLINE_1..3, DESCRIPTION_1..2 — "must be fillable either by an asset
// pinned to that position or by a distinct unpinned asset"; pinning every headline to
// HEADLINE_1 "leaves HEADLINE_2 and HEADLINE_3 without eligible assets and fails with an
// AssetLinkError". An unpinned line serves at most once per impression, so the positions no
// pin names need that many unpinned lines. Checked here, before the budget mutate, because
// Google refuses it only at the ad create, after the budget, campaign and ad group exist.
func resolvePins(label string, lines []string, pins []TextPin, fields []string) ([]string, error) {
	if len(pins) == 0 {
		return nil, nil
	}
	index := make(map[string]int, len(lines))
	for i, l := range lines {
		index[l] = i
	}
	out := make([]string, len(lines))
	pinned := map[string]bool{}
	for _, p := range pins {
		text := strings.TrimSpace(p.Text)
		if text == "" {
			return nil, fmt.Errorf("google-ads: a %s pin names no text; each pin names the %s it fixes by its exact text", label, label)
		}
		field := strings.ToUpper(strings.TrimSpace(p.PinnedField))
		if !slices.Contains(fields, field) {
			return nil, fmt.Errorf("google-ads: %s %q has pinnedField %q, which a %s cannot take (want one of %s)",
				label, capForError(text), capForError(p.PinnedField), label, strings.Join(fields, ", "))
		}
		i, ok := index[text]
		if !ok {
			return nil, fmt.Errorf("google-ads: the %s pin %q names no %s of this ad (a pin matches a %s by its exact text after trimming)",
				label, capForError(text), label, label)
		}
		if out[i] != "" && out[i] != field {
			return nil, fmt.Errorf("google-ads: %s %q is pinned to both %s and %s; a line serves in one position, so keep one pin",
				label, capForError(text), out[i], field)
		}
		out[i] = field
		pinned[field] = true
	}
	unpinned := 0
	for _, f := range out {
		if f == "" {
			unpinned++
		}
	}
	if need := len(fields) - len(pinned); unpinned < need {
		return nil, fmt.Errorf("google-ads: the %s pins leave %d position(s) to unpinned %ss but only %d %s(s) are unpinned; Google needs every %s position filled by a line pinned to it or by a distinct unpinned line, so unpin a %s or add another",
			label, need, label, unpinned, label, label, label)
	}
	return out, nil
}

// pinnedTextAssets is textAssets with each line's pin; nil pins is exactly textAssets.
func pinnedTextAssets(lines, pins []string) []adTextAsset {
	out := textAssets(lines)
	for i := range out {
		if i < len(pins) {
			out[i].PinnedField = pins[i]
		}
	}
	return out
}
