// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"fmt"
	"regexp"
	"strings"
)

// Display creative options (C13, #1096): YouTube videos, brand colours and the format of a
// responsive display ad. Google's v26 ResponsiveDisplayAdInfo takes up to 5 youtubeVideos, a
// mainColor and accentColor in hex ("If one of main_color and accent_color is set, the other is
// required as well"), allowFlexibleColor ("Must be true if main_color and accent_color are not
// set"; default true) and formatSetting (ALL_FORMATS by default, NON_NATIVE or NATIVE). Not yet
// probed: the validateOnly probe is listed on #1096, and every option stays behind
// GOOGLE_ADS_DISPLAY_CREATIVE_OPTIONS_ENABLED (the dispatcher's gate) until it passes.

// maxDisplayVideos is Google's cap on a responsive display ad's YouTube videos.
const maxDisplayVideos = 5

// displayHexColor is the "#RRGGBB" shape Google's example uses ("#ffffff").
var displayHexColor = regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`)

// displayFormatSettings are Google's DisplayAdFormatSetting values a caller may name.
var displayFormatSettings = map[string]bool{"ALL_FORMATS": true, "NON_NATIVE": true, "NATIVE": true}

// displayCreativeOptions is the validated options half of a displayCreativePlan. The zero value
// sends nothing new.
type displayCreativeOptions struct {
	videoIDs           []string
	mainColor          string
	accentColor        string
	allowFlexibleColor *bool
	formatSetting      string
}

// colorsOrFormatSet reports whether the ad carries a colour, flexibility or format option, the
// ones the Display resume compares on an ad it finds (videos are asset references, like images,
// and are not compared).
func (o displayCreativeOptions) colorsOrFormatSet() bool {
	return o.mainColor != "" || o.allowFlexibleColor != nil || o.formatSetting != ""
}

// optionsSet reports whether the caller named any C13 option on d.
func (d DisplayCreative) optionsSet() bool {
	return len(d.YouTubeVideoIDs) > 0 || strings.TrimSpace(d.MainColor) != "" ||
		strings.TrimSpace(d.AccentColor) != "" || d.AllowFlexibleColor != nil ||
		strings.TrimSpace(d.FormatSetting) != ""
}

// validateDisplayCreativeOptions checks the C13 options on d. It refuses, never drops: a colour
// without the other, a colour not in #RRGGBB form, allowFlexibleColor false without both
// colours, a bad or repeated video id or more than 5, and an unknown format.
func validateDisplayCreativeOptions(d DisplayCreative) (displayCreativeOptions, error) {
	var o displayCreativeOptions
	if len(d.YouTubeVideoIDs) > 0 {
		ids, err := validateYouTubeVideoIDs("responsive display ad", "responsive display ad", maxDisplayVideos, d.YouTubeVideoIDs)
		if err != nil {
			return displayCreativeOptions{}, err
		}
		o.videoIDs = ids
	}
	main, accent := strings.TrimSpace(d.MainColor), strings.TrimSpace(d.AccentColor)
	if (main == "") != (accent == "") {
		return displayCreativeOptions{}, fmt.Errorf("google-ads responsive display ad needs both mainColor and accentColor, or neither (Google requires the other when one is set)")
	}
	for _, c := range []struct{ name, v string }{{"mainColor", main}, {"accentColor", accent}} {
		if c.v != "" && !displayHexColor.MatchString(c.v) {
			return displayCreativeOptions{}, fmt.Errorf("google-ads responsive display ad %s %q must be a hex colour such as #003366", c.name, capForError(c.v))
		}
	}
	o.mainColor, o.accentColor = main, accent
	if d.AllowFlexibleColor != nil {
		if !*d.AllowFlexibleColor && main == "" {
			return displayCreativeOptions{}, fmt.Errorf("google-ads responsive display ad allowFlexibleColor false needs mainColor and accentColor (Google requires it to be true when no colours are set)")
		}
		v := *d.AllowFlexibleColor
		o.allowFlexibleColor = &v
	} else if main != "" {
		// With colours, the flexibility is always sent, true when the caller left it out (Google's
		// default). An ad created with it set reads back with it present, so a resume never has to
		// guess what an absent value meant (displayOptionsDiffer).
		v := true
		o.allowFlexibleColor = &v
	}
	if f := strings.ToUpper(strings.TrimSpace(d.FormatSetting)); f != "" {
		if !displayFormatSettings[f] {
			return displayCreativeOptions{}, fmt.Errorf("google-ads responsive display ad formatSetting %q must be ALL_FORMATS, NON_NATIVE or NATIVE", capForError(d.FormatSetting))
		}
		o.formatSetting = f
	}
	return o, nil
}

// displayOptionsDiffer says how an existing ad's colours and format differ from the ones the
// create would set, "" when they match or the brief sets none. Compared only when the brief sets
// them, so a brief without options resumes exactly as before.
func displayOptionsDiffer(got responsiveDisplayAdInfo, want displayCreativeOptions) string {
	if !want.colorsOrFormatSet() {
		return ""
	}
	flex := func(p *bool) bool { return p == nil || *p }
	format := func(s string) string {
		if s == "" || s == "UNSPECIFIED" || s == "UNKNOWN" {
			return "ALL_FORMATS"
		}
		return s
	}
	// With colours, the create always sends allowFlexibleColor, so an ad that reads back without
	// it was not made by this brief, or its value cannot be told: a search may omit a false
	// boolean. Refusing is the safe reading either way.
	if want.mainColor != "" && got.AllowFlexibleColor == nil {
		return "does not report whether its colours are flexible, so it cannot be matched to this brief's creative"
	}
	if !strings.EqualFold(got.MainColor, want.mainColor) || !strings.EqualFold(got.AccentColor, want.accentColor) ||
		flex(got.AllowFlexibleColor) != flex(want.allowFlexibleColor) || format(got.FormatSetting) != format(want.formatSetting) {
		return "carries other colours or another format than this brief's creative"
	}
	return ""
}

// displayCreativeOptionsStep names the options a group's ad was created with, "" for none.
func displayCreativeOptionsStep(o displayCreativeOptions) string {
	var parts []string
	if n := len(o.videoIDs); n > 0 {
		parts = append(parts, fmt.Sprintf("%d YouTube video(s)", n))
	}
	if o.mainColor != "" {
		parts = append(parts, "brand colours "+o.mainColor+" / "+o.accentColor)
	}
	if o.allowFlexibleColor != nil && !*o.allowFlexibleColor {
		parts = append(parts, "fixed colours")
	}
	if o.formatSetting != "" {
		parts = append(parts, "format "+o.formatSetting)
	}
	return strings.Join(parts, ", ")
}

// displayVideoAssetCreate is an Asset create carrying only the youtube_video_asset arm, for a
// Display ad's videos (C13).
type displayVideoAssetCreate struct {
	YouTubeVideoAsset youTubeVideoAssetCreate `json:"youtubeVideoAsset"`
}
