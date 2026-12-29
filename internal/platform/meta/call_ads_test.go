// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

const callButton = `"call_to_action":{"type":"CALL_NOW","value":{"link":"tel:+14155550100"}}`

func callInput() CampaignInput {
	in := metaFieldInput()
	in.Objective, in.CallPhoneNumber = "leads", " +14155550100 "
	return in
}

// The whole of what a phone call campaign sends, and what its result records.
func TestCreateCampaign_PhoneCallBodies(t *testing.T) {
	srv, sent := rawPosts(t)
	res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), callInput())
	if err != nil || res.CallPhoneNumber != "+14155550100" {
		t.Fatalf("CreateCampaign = %+v, %v; want the number recorded", res, err)
	}
	if steps := strings.Join(res.Steps, "\n"); !strings.Contains(steps, "→ a phone call") {
		t.Errorf("steps = %s", steps)
	}
	adSet := fmt.Sprintf(adSetPost, `"destination_type":"PHONE_CALL","end_time":"2026-08-31T23:59:59+0000","name":"KubeCon - Leads","optimization_goal":"QUALITY_CALL","promoted_object":{"page_id":"987654321"},`)
	got := sent()
	for edge, want := range map[string]string{
		"campaigns":   fmt.Sprintf(campaignPost, "Leads", "OUTCOME_LEADS"),
		"adsets":      strings.Replace(adSet, `"targeting":{`, `"targeting":{"device_platforms":["mobile"],`, 1),
		"adcreatives": strings.Replace(fmt.Sprintf(creativePost, linkValue), `"call_to_action":{"type":"LEARN_MORE","value":`+linkValue+`}`, callButton, 1),
		"ads":         adPost,
	} {
		if got[edge] != want {
			t.Errorf("%s body = %s\nwant %s", edge, got[edge], want)
		}
	}
}

// A video ad's button calls too, and its creative carries no other link.
func TestCreateCampaign_PhoneCallVideo(t *testing.T) {
	vs := newVideoServer(t, "ready")
	srv := httptest.NewServer(vs.handler())
	defer srv.Close()
	var sleeps int32
	in := callInput()
	in.Variants = []AdVariant{videoVariant("Keynote")}
	if res, err := videoClient(srv.URL, &sleeps).CreateCampaign(context.Background(), in); err != nil || res.AdCount != 1 {
		t.Fatalf("CreateCampaign = %+v, %v", res, err)
	}
	vs.mu.Lock()
	defer vs.mu.Unlock()
	data, _ := vs.creatives[0]["object_story_spec"].(map[string]any)["video_data"].(map[string]any)
	if got := fmt.Sprint(data["call_to_action"]); got != "map[type:CALL_NOW value:map[link:tel:+14155550100]]" {
		t.Errorf("call_to_action = %s", got)
	}
}

func TestNormalizeCallAd(t *testing.T) {
	on, off, adult := true, false, 18
	if got, err := NormalizeCallAd(CampaignInput{CallPhoneNumber: "  ", Objective: "traffic", CallToAction: "SIGN_UP"}); got != "" || err != nil {
		t.Errorf("blank = %q, %v; want no phone call ad", got, err)
	}
	for name, edit := range map[string]func(*CampaignInput){
		"plain":                    func(*CampaignInput) {},
		"single":                   func(in *CampaignInput) { in.Format = " Single " },
		"adults":                   func(in *CampaignInput) { in.Targeting = &AudienceTargeting{AgeMin: &adult} },
		"on phones":                func(in *CampaignInput) { in.Targeting = &AudienceTargeting{DevicePlatforms: []string{" Mobile "}} },
		"cost cap":                 func(in *CampaignInput) { in.CostCap = new(12.5) },
		"desktop ad placement off": func(in *CampaignInput) { in.Placements.FacebookRightColumn = &off },
		"every placement Meta lists": func(in *CampaignInput) {
			in.Placements = Placement{Stories: &on, Reels: &on, MorePlacements: MorePlacements{FacebookMarketplace: &on, FacebookVideoFeeds: &on}}
		},
	} {
		in := callInput()
		edit(&in)
		if got, err := NormalizeCallAd(in); got != "+14155550100" || err != nil {
			t.Errorf("%s = %q, %v", name, got, err)
		}
	}
	for name, tc := range map[string]struct {
		edit func(*CampaignInput)
		want string
	}{
		"objective":           {func(in *CampaignInput) { in.Objective = "" }, "applies only to the leads objective"},
		"no country code":     {func(in *CampaignInput) { in.CallPhoneNumber = "4155550100" }, "such as +14155550100"},
		"dashes":              {func(in *CampaignInput) { in.CallPhoneNumber = "+1-415-555-0100" }, "no spaces or dashes"},
		"too long":            {func(in *CampaignInput) { in.CallPhoneNumber = "+1234567890123456" }, "phone number"},
		"another scheme":      {func(in *CampaignInput) { in.CallPhoneNumber = "+14155550100;ext=1" }, "phone number"},
		"carousel":            {func(in *CampaignInput) { in.Format = FormatCarousel }, "omit format"},
		"dynamic creative":    {func(in *CampaignInput) { in.DynamicCreative = &DynamicCreative{} }, "dynamicCreative"},
		"several ad sets":     {func(in *CampaignInput) { in.AdSets = []AdSetInput{{}, {}} }, "adSets"},
		"form":                {func(in *CampaignInput) { in.LeadFormID = "555" }, "leadFormId"},
		"event":               {func(in *CampaignInput) { in.ConversionEvent = "LEAD" }, "conversionEvent"},
		"custom conversion":   {func(in *CampaignInput) { in.CustomConversionID = "7788" }, "customConversionId"},
		"goal":                {func(in *CampaignInput) { in.OptimizationGoal = "REACH" }, "omit the goal"},
		"button":              {func(in *CampaignInput) { in.CallToAction = "SIGN_UP" }, "omit callToAction"},
		"bid cap":             {func(in *CampaignInput) { in.BidCap = 1 }, "automatic bidding"},
		"Stories image":       {func(in *CampaignInput) { in.Variants[0].StoryImageURL = "https://example.org/s.png" }, "Stories image"},
		"automatic placement": {func(in *CampaignInput) { in.Placements.Automatic = true }, "advantagePlacements"},
		"Audience Network":    {func(in *CampaignInput) { in.Placements.AudienceNetwork = &on }, "placements.AudienceNetwork"},
		"right column":        {func(in *CampaignInput) { in.Placements.FacebookRightColumn = &on }, "placements.FacebookRightColumn"},
		"Threads":             {func(in *CampaignInput) { in.Placements.ThreadsFeed = &on }, "placements.ThreadsFeed"},
		"both devices": {func(in *CampaignInput) {
			in.Targeting = &AudienceTargeting{DevicePlatforms: []string{"mobile", "desktop"}}
		}, "phones only"},
	} {
		in := callInput()
		in.Variants = slices.Clone(in.Variants)
		tc.edit(&in)
		_, err := NormalizeCallAd(in)
		if _, ok := domain.AsPreflightRefusal(err); !ok || !strings.Contains(err.Error(), "metaConfig.callPhoneNumber: ") || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v; want a refusal of callPhoneNumber saying %q", name, err, tc.want)
		}
	}
}

func TestCallCountries(t *testing.T) {
	for country := range iso3166Alpha2 {
		if len(callingCodes[country]) == 0 {
			t.Errorf("%s has no calling code", country)
		}
	}
	for number, want := range map[string]string{
		"+14155550100":  "CA UM US",
		"+18765550100":  "JM",
		"+18095550100":  "DO",
		"+18295550100":  "DO",
		"+442079460000": "GB GG IM JE",
		"+4930123456":   "DE",
		"+77012345678":  "KZ RU",
		"+390612345678": "IT VA",
		"+35312345678":  "IE",
		"+80012345678":  "",
	} {
		if got := strings.Join(callCountries(number), " "); got != want {
			t.Errorf("callCountries(%s) = %q, want %q", number, got, want)
		}
	}
}

func TestCheckCallTargets(t *testing.T) {
	for _, tc := range []struct {
		name, number string
		geo          []string
		targeting    *AudienceTargeting
		want         string
	}{
		{"no number", "", []string{"DE", "FR"}, nil, ""},
		{"the default country", "+14155550100", nil, nil, ""},
		{"Canada", "+14165550100", []string{"ca"}, nil, ""},
		{"Germany", "+4930123456", []string{"DE", "de"}, nil, ""},
		{"a place, checked later", "+4930123456", nil, &AudienceTargeting{Regions: []string{"3847"}}, ""},
		{"two countries", "+14155550100", []string{"US", "CA"}, nil, "exactly one target country, the one the number is from; this campaign targets 2"},
		{"another country", "+4930123456", []string{"US"}, nil, "not a phone number of the target country US"},
		{"a neighbour with its own area code", "+18765550100", []string{"US"}, nil, "not a phone number of the target country US"},
		{"toll free", "+80012345678", []string{"US"}, nil, "not a phone number of the target country US"},
		{"no usable country", "+14155550100", []string{"IR"}, nil, "IR"},
	} {
		err := CheckCallTargets(tc.number, tc.geo, tc.targeting)
		if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}

// Meta's lookup names a region's country, which the number must match: the create stops before its first
// write, and the estimate before it asks.
func TestPhoneCall_RegionOfAnotherCountry(t *testing.T) {
	for number, want := range map[string]string{"+14155550100": "", "+4930123456": "not a phone number of the target country US"} {
		in := callInput()
		in.CallPhoneNumber, in.GeoTargets, in.Targeting = number, nil, &AudienceTargeting{Regions: []string{"3847"}}
		es := newEstimateServer(t, http.StatusOK, readyEstimate)
		_, err := biddingClient(es.URL, 100).CreateCampaign(context.Background(), in)
		if (want == "") != (err == nil) || (err != nil && (!strings.Contains(err.Error(), want) || es.sent().posts != 0)) {
			t.Errorf("%s: create = %v after %d writes, want %q", number, err, es.sent().posts, want)
		}
		q, err := PrepareAudienceEstimate(in, "987654321")
		if err != nil {
			t.Fatalf("%s: PrepareAudienceEstimate: %v", number, err)
		}
		es = newEstimateServer(t, http.StatusOK, readyEstimate)
		_, err = biddingClient(es.URL, 100).EstimateAudience(context.Background(), q)
		if (want == "") != (err == nil) || (err != nil && (!strings.Contains(err.Error(), want) || len(es.sent().estimate) != 0)) {
			t.Errorf("%s: estimate = %v, want %q", number, err, want)
		}
	}
}

// Stories and Reels each switch on one position Meta does not list for these ads; it is left out.
func TestCallPlacementTargeting(t *testing.T) {
	on, off := true, false
	for name, tc := range map[string]struct {
		p    Placement
		want string
	}{
		"defaults": {Placement{}, "map[facebook_positions:[feed] instagram_positions:[stream] publisher_platforms:[facebook instagram]]"},
		"all": {Placement{Stories: &on, Reels: &on, MorePlacements: MorePlacements{FacebookMarketplace: &on}},
			"map[facebook_positions:[feed facebook_reels marketplace] instagram_positions:[stream story] publisher_platforms:[facebook instagram]]"},
		"Stories only": {Placement{FacebookFeed: &off, InstagramFeed: &off, Stories: &on}, "map[instagram_positions:[story] publisher_platforms:[instagram]]"},
		"Reels only":   {Placement{FacebookFeed: &off, InstagramFeed: &off, Reels: &on}, "map[facebook_positions:[facebook_reels] publisher_platforms:[facebook]]"},
	} {
		got, err := buildPlacementTargeting(tc.p)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		callPlacementTargeting(got)
		if fmt.Sprint(got) != tc.want {
			t.Errorf("%s = %v, want %s", name, got, tc.want)
		}
	}
}
