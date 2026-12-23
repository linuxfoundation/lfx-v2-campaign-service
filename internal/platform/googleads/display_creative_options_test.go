// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func boolPtr(b bool) *bool { return &b }

// The C13 options reach the ad: the videos are created in the images' assets:mutate, after them,
// and referenced as youtubeVideos; the colours, flexibility and format go on the ad as given.
func TestCreateDisplayCampaign_CreativeOptionsReachTheAd(t *testing.T) {
	adGroupH, _ := capturedMutate(1, displayAdGroupResource)
	assetH, readAssets := capturedMutate(5, func(i int) string {
		return "customers/1234567890/assets/" + []string{"900", "901", "902", "903", "904"}[i]
	})
	adH, readAd := capturedMutate(1, displayAdResource)
	srv := demandGenTLSServer(t, displayCascade(t, displayImages(t), adGroupH, assetH, adH))
	c := demandGenClient(t, srv)

	in := displayInput(srv.URL)
	cr := in.DisplayCreative
	cr.YouTubeVideoIDs = []string{"dQw4w9WgXcQ", "abcdefghijk"}
	cr.MainColor, cr.AccentColor = "#003366", "#ffcc00"
	cr.AllowFlexibleColor = boolPtr(false)
	cr.FormatSetting = "non_native"
	in.DisplayCreative = cr

	res, err := c.CreateDisplayCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(res.CreativeAssetIDs) != 5 {
		t.Errorf("CreativeAssetIDs = %v, want 3 images and 2 videos", res.CreativeAssetIDs)
	}
	assets := readAssets()
	if !strings.Contains(assets, `"youtubeVideoAsset":{"youtubeVideoId":"dQw4w9WgXcQ"}`) ||
		!strings.Contains(assets, `"youtubeVideoAsset":{"youtubeVideoId":"abcdefghijk"}`) {
		t.Errorf("assets:mutate is missing the YouTube video assets: %s", assets)
	}
	ad := readAd()
	for _, want := range []string{
		`"youtubeVideos":[{"asset":"customers/1234567890/assets/903"},{"asset":"customers/1234567890/assets/904"}]`,
		`"mainColor":"#003366"`, `"accentColor":"#ffcc00"`, `"allowFlexibleColor":false`, `"formatSetting":"NON_NATIVE"`,
	} {
		if !strings.Contains(ad, want) {
			t.Errorf("ad payload is missing %s: %s", want, ad)
		}
	}
	// The videos are not images: none lands in an image slot.
	if strings.Contains(ad, `"marketingImages":[{"asset":"customers/1234567890/assets/903"}`) {
		t.Errorf("a video asset landed in an image slot: %s", ad)
	}
}

// Without options the ad sends exactly what it always has.
func TestCreateDisplayCampaign_NoOptionsSendsNone(t *testing.T) {
	adGroupH, _ := capturedMutate(1, displayAdGroupResource)
	assetH, readAssets := displayAssets()
	adH, readAd := capturedMutate(1, displayAdResource)
	srv := demandGenTLSServer(t, displayCascade(t, displayImages(t), adGroupH, assetH, adH))
	c := demandGenClient(t, srv)

	if _, err := c.CreateDisplayCampaign(context.Background(), displayInput(srv.URL)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(readAssets(), "youtubeVideoAsset") {
		t.Errorf("assets:mutate carries a video with none asked for")
	}
	ad := readAd()
	for _, key := range []string{"youtubeVideos", "mainColor", "accentColor", "allowFlexibleColor", "formatSetting"} {
		if strings.Contains(ad, key) {
			t.Errorf("ad payload carries %s with none asked for: %s", key, ad)
		}
	}
}

func TestValidateDisplayCreative_OptionRefusals(t *testing.T) {
	cases := []struct {
		name string
		set  func(*DisplayCreative)
		want string
	}{
		{"main colour alone", func(d *DisplayCreative) { d.MainColor = "#003366" }, "both mainColor and accentColor"},
		{"accent colour alone", func(d *DisplayCreative) { d.AccentColor = "#003366" }, "both mainColor and accentColor"},
		{"colour not hex", func(d *DisplayCreative) { d.MainColor, d.AccentColor = "navy", "#ffffff" }, "must be a hex colour"},
		{"short hex", func(d *DisplayCreative) { d.MainColor, d.AccentColor = "#fff", "#ffffff" }, "must be a hex colour"},
		{"fixed colours without colours", func(d *DisplayCreative) { d.AllowFlexibleColor = boolPtr(false) }, "allowFlexibleColor false needs"},
		{"unknown format", func(d *DisplayCreative) { d.FormatSetting = "TEXT_ONLY" }, "must be ALL_FORMATS, NON_NATIVE or NATIVE"},
		{"six videos", func(d *DisplayCreative) {
			d.YouTubeVideoIDs = []string{"aaaaaaaaaa1", "aaaaaaaaaa2", "aaaaaaaaaa3", "aaaaaaaaaa4", "aaaaaaaaaa5", "aaaaaaaaaa6"}
		}, "at most 5 YouTube videos"},
		{"video url", func(d *DisplayCreative) { d.YouTubeVideoIDs = []string{"https://youtu.be/dQw4w9WgXcQ"} }, "looks like a URL"},
		{"repeated video", func(d *DisplayCreative) { d.YouTubeVideoIDs = []string{"dQw4w9WgXcQ", "dQw4w9WgXcQ"} }, "more than once"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := fullDisplayCreative()
			tc.set(&d)
			_, err := validateDisplay(t, d)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestValidateDisplayCreative_OptionsAccepted(t *testing.T) {
	d := fullDisplayCreative()
	d.MainColor, d.AccentColor = " #003366 ", "#FFCC00"
	d.AllowFlexibleColor = boolPtr(true)
	d.FormatSetting = "native"
	plan, err := validateDisplay(t, d)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if plan.options.mainColor != "#003366" || plan.options.formatSetting != "NATIVE" || !*plan.options.allowFlexibleColor {
		t.Errorf("options = %+v", plan.options)
	}
	if !strings.Contains(displayCreativeStep(plan), "brand colours #003366 / #FFCC00") {
		t.Errorf("step = %q", displayCreativeStep(plan))
	}
	// allowFlexibleColor true without colours is Google's default and allowed.
	d = fullDisplayCreative()
	d.AllowFlexibleColor = boolPtr(true)
	if _, err := validateDisplay(t, d); err != nil {
		t.Errorf("allowFlexibleColor true alone: %v", err)
	}
}

// An option alone does not make the creative empty: it is refused for its missing images rather
// than dropped.
func TestValidateDisplayCreative_OptionAloneIsNotEmpty(t *testing.T) {
	_, err := validateDisplay(t, DisplayCreative{FormatSetting: "NATIVE"})
	if err == nil {
		t.Fatal("a creative with only a format was accepted as absent")
	}
}

// Colours without allowFlexibleColor send it as true, Google's default, so the ad reads back with
// the value present and a resume can compare it.
func TestValidateDisplayCreativeOptions_ColoursSendTheFlexibility(t *testing.T) {
	o, err := validateDisplayCreativeOptions(DisplayCreative{MainColor: "#003366", AccentColor: "#FFCC00"})
	if err != nil {
		t.Fatal(err)
	}
	if o.allowFlexibleColor == nil || !*o.allowFlexibleColor {
		t.Errorf("allowFlexibleColor = %v, want an explicit true with colours", o.allowFlexibleColor)
	}
	o, err = validateDisplayCreativeOptions(DisplayCreative{FormatSetting: "NATIVE"})
	if err != nil {
		t.Fatal(err)
	}
	if o.allowFlexibleColor != nil {
		t.Errorf("allowFlexibleColor = %v, want none without colours", *o.allowFlexibleColor)
	}
}

func TestDisplayOptionsDiffer(t *testing.T) {
	want := displayCreativeOptions{mainColor: "#003366", accentColor: "#FFCC00", allowFlexibleColor: boolPtr(false), formatSetting: "NATIVE"}
	same := responsiveDisplayAdInfo{MainColor: "#003366", AccentColor: "#ffcc00", AllowFlexibleColor: boolPtr(false), FormatSetting: "NATIVE"}
	if why := displayOptionsDiffer(same, want); why != "" {
		t.Errorf("matching ad differs: %q", why)
	}
	other := same
	other.FormatSetting = "ALL_FORMATS"
	if displayOptionsDiffer(other, want) == "" {
		t.Error("another format was not reported")
	}
	other = same
	other.AllowFlexibleColor = nil
	if displayOptionsDiffer(other, want) == "" {
		t.Error("flexible colours were not reported")
	}
	// With colours, an absent flexibility cannot be read either way, even for a flexible brief.
	flexible := want
	flexible.allowFlexibleColor = boolPtr(true)
	if why := displayOptionsDiffer(other, flexible); why == "" || !strings.Contains(why, "does not report whether its colours are flexible") {
		t.Errorf("absent flexibility with colours: %q, want refused", why)
	}
	// A brief with no colour or format options compares nothing.
	if why := displayOptionsDiffer(other, displayCreativeOptions{videoIDs: []string{"x"}}); why != "" {
		t.Errorf("options-free brief differs: %q", why)
	}
	// A format-only brief: an ad with no colours and the default flexibility matches.
	if why := displayOptionsDiffer(responsiveDisplayAdInfo{FormatSetting: "NON_NATIVE"}, displayCreativeOptions{formatSetting: "NON_NATIVE"}); why != "" {
		t.Errorf("format-only brief differs: %q", why)
	}
}

// optionsResumeInput is the two-group Display resume brief with C13 colours and a format on the
// first group's creative.
func optionsResumeInput(base string) CampaignInput {
	in := twoDisplayGroupInput(base)
	in.DisplayResume = true
	in.ReserveCampaignID = acceptReservation
	cr := in.DisplayAdGroups[0].Creative
	cr.MainColor, cr.AccentColor = "#003366", "#FFCC00"
	cr.FormatSetting = "NON_NATIVE"
	in.DisplayAdGroups[0].Creative = cr
	return in
}

// The resume reads the option fields when a group sets them, and adopts an existing ad whose
// colours and format are the brief's.
func TestCreateDisplayCampaign_ResumeAdoptsAnAdWithTheBriefsOptions(t *testing.T) {
	acct := stuckAccount(t, optionsResumeInput)
	acct.ads = []resumeFakeAd{acct.placedAd(t, "333", "444")}
	s, c, base := newResumeServer(t, acct, twoDisplayGroupImages(t))
	res, err := c.CreateDisplayCampaign(context.Background(), optionsResumeInput(base))
	if err != nil {
		t.Fatalf("resume: %v (steps %q)", err, res.Steps)
	}
	if !s.searched("responsive_display_ad.main_color") || !s.searched("responsive_display_ad.format_setting") {
		t.Error("the ads read must select the colour and format fields when the brief sets them")
	}
	if got := strings.Join(s.mutated(), ","); got != "assets:mutate,adGroupAds:mutate" {
		t.Errorf("mutates = %s, want the second group's ad alone", got)
	}
}

// An existing ad with another format or other colours is not this brief's ad: the resume is
// refused, with no write.
func TestCreateDisplayCampaign_ResumeRefusesAnAdWithOtherOptions(t *testing.T) {
	for _, tc := range []struct {
		name  string
		alter func(map[string]any)
	}{
		{"format", func(ad map[string]any) { ad["formatSetting"] = "NATIVE" }},
		{"colour", func(ad map[string]any) { ad["mainColor"] = "#000000" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acct := stuckAccount(t, optionsResumeInput)
			placed := acct.placedAd(t, "333", "444")
			body := map[string]any{}
			for k, v := range placed.body {
				body[k] = v
			}
			rda := map[string]any{}
			for k, v := range body["responsiveDisplayAd"].(map[string]any) {
				rda[k] = v
			}
			tc.alter(rda)
			body["responsiveDisplayAd"] = rda
			placed.body = body
			acct.ads = []resumeFakeAd{placed}
			s, c, base := newResumeServer(t, acct, twoDisplayGroupImages(t))
			res, err := c.CreateDisplayCampaign(context.Background(), optionsResumeInput(base))
			assertResumeRefused(t, res, err, s, "carries other colours or another format")
		})
	}
}

// A brief without options sends the ads read it always has.
func TestCreateDisplayCampaign_ResumeWithoutOptionsReadsNoOptionFields(t *testing.T) {
	acct := stuckAccount(t, resumeInput)
	s, c, base := newResumeServer(t, acct, displayImages(t))
	if _, err := c.CreateDisplayCampaign(context.Background(), resumeInput(base)); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if s.searched("main_color") || s.searched("format_setting") {
		t.Error("an options-free brief must not select the option fields")
	}
}

// A 5xx on the assets:mutate names the videos it may have created, not only the images.
func TestCreateDisplayCampaign_UnconfirmedAssetsCountTheVideos(t *testing.T) {
	adGroupH, _ := capturedMutate(1, displayAdGroupResource)
	assetH := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }
	adH, _ := capturedMutate(1, displayAdResource)
	srv := demandGenTLSServer(t, displayCascade(t, displayImages(t), adGroupH, assetH, adH))
	c := demandGenClient(t, srv)
	in := displayInput(srv.URL)
	cr := in.DisplayCreative
	cr.YouTubeVideoIDs = []string{"dQw4w9WgXcQ", "abcdefghijk"}
	in.DisplayCreative = cr
	_, err := c.CreateDisplayCampaign(context.Background(), in)
	if err == nil || !strings.Contains(err.Error(), "3 image(s) and 2 YouTube video asset(s) may exist") {
		t.Fatalf("err = %v, want the UNCONFIRMED text to count the videos", err)
	}
}

// A result id repeated across an image and a video is unaccounted for, not a reuse.
func TestCreateDisplayCampaign_VideoRepeatingAnImageIDIsUnconfirmed(t *testing.T) {
	adGroupH, _ := capturedMutate(1, displayAdGroupResource)
	assetH, _ := capturedMutate(4, func(i int) string {
		return "customers/1234567890/assets/" + []string{"900", "901", "902", "900"}[i]
	})
	adH, _ := capturedMutate(1, displayAdResource)
	srv := demandGenTLSServer(t, displayCascade(t, displayImages(t), adGroupH, assetH, adH))
	c := demandGenClient(t, srv)
	in := displayInput(srv.URL)
	cr := in.DisplayCreative
	cr.YouTubeVideoIDs = []string{"dQw4w9WgXcQ"}
	in.DisplayCreative = cr
	_, err := c.CreateDisplayCampaign(context.Background(), in)
	if err == nil || !strings.Contains(err.Error(), "UNCONFIRMED") {
		t.Fatalf("err = %v, want UNCONFIRMED for a video result repeating an image's id", err)
	}
}
