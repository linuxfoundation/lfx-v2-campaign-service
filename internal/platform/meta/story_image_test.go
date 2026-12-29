// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// storyInput is a create of one variant with two stored images, Stories on beside the default feeds.
func storyInput() CampaignInput {
	in := metaFieldInput()
	in.Placements.Stories = boolp(true)
	in.Variants = []AdVariant{{PrimaryText: "Join us", Headline: "KubeCon 2026", Description: "Cloud native",
		ImageAssetID: dynamicAssetA, ImageBytes: []byte("feed"), ImageMIME: "image/png",
		StoryImageAssetID: dynamicAssetB, StoryImageBytes: []byte("story"), StoryImageMIME: "image/png"}}
	return in
}

const storyRules = `"asset_customization_rules":[` +
	`{"customization_spec":{"facebook_positions":["feed"],"instagram_positions":["stream"],"publisher_platforms":["facebook","instagram"]},"image_label":{"name":"default_image"}},` +
	`{"customization_spec":{"facebook_positions":["story"],"instagram_positions":["story"],"publisher_platforms":["facebook","instagram"]},"image_label":{"name":"story_image"}}]`

// storyCreative is the exact creative; first and second are how each image is named.
func storyCreative(first, second, description, story string) string {
	return `{"asset_feed_spec":{"ad_formats":["SINGLE_IMAGE"],` + storyRules + `,"bodies":[{"text":"Join us"}],"call_to_action_types":["LEARN_MORE"],` + description +
		`"images":[{"adlabels":[{"name":"default_image"}],` + first + `},{"adlabels":[{"name":"story_image"}],` + second + `}],` +
		`"link_urls":[{"website_url":"` + eventLink + `"}],"optimization_type":"PLACEMENT","titles":[{"text":"KubeCon 2026"}]},` +
		`"name":"KubeCon - Variant 1","object_story_spec":` + story + `}`
}

// Every allowed objective, with stored images and with URLs: the creative is exact, and the campaign, ad
// set and ad are those of the same create without the Stories image.
func TestCreateCampaign_StoryImageBodies(t *testing.T) {
	for name, edit := range map[string]func(*CampaignInput){
		"traffic":     func(*CampaignInput) {},
		"awareness":   func(in *CampaignInput) { in.Objective = "awareness" },
		"conversions": func(in *CampaignInput) { in.Objective, in.PixelID = "conversions", "4242" },
		"leads":       func(in *CampaignInput) { in.Objective = "leads" },
		"website leads": func(in *CampaignInput) {
			in.Objective, in.PixelID, in.ConversionEvent = "leads", "4242", "LEAD"
		},
	} {
		for _, byURL := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s url=%v", name, byURL), func(t *testing.T) {
				in := storyInput()
				edit(&in)
				edges := []string{"campaigns", "adsets", "adimages", "adimages", "adcreatives", "ads"}
				want, hash := storyCreative(`"hash":"hash3"`, `"hash":"hash4"`, `"descriptions":[{"text":"Cloud native"}],`, `{"instagram_user_id":"178","page_id":"987654321"}`), "hash4"
				in.InstagramUserID = "178"
				if byURL {
					in.InstagramUserID = ""
					in.Variants = []AdVariant{{PrimaryText: "Join us", Headline: "KubeCon 2026", ImageURL: "https://cdn.example.org/a.png", StoryImageURL: " https://cdn.example.org/b.png "}}
					edges = []string{"campaigns", "adsets", "adcreatives", "ads"}
					want, hash = storyCreative(`"url":"https://cdn.example.org/a.png"`, `"url":"https://cdn.example.org/b.png"`, "", `{"page_id":"987654321"}`), ""
				}
				srv, writes := dynamicServer(t, nil)
				res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
				if err != nil || res.AdCount != 1 || res.Ads[0].StoryImageHash != hash {
					t.Fatalf("CreateCampaign = %+v, %v", res, err)
				}
				sent, got := writes()
				if !slices.Equal(sent, edges) {
					t.Errorf("writes = %v, want %v", sent, edges)
				}
				if got["adcreatives"] != want {
					t.Errorf("creative = %s\nwant       %s", got["adcreatives"], want)
				}

				v := &in.Variants[0]
				v.StoryImageURL, v.StoryImageAssetID, v.StoryImageBytes = "", "", nil
				srv, writes = dynamicServer(t, nil)
				if _, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in); err != nil {
					t.Fatal(err)
				}
				_, plain := writes()
				for _, edge := range []string{"campaigns", "adsets", "ads"} {
					if got[edge] != plain[edge] {
						t.Errorf("%s = %s\nwithout the Stories image %s", edge, got[edge], plain[edge])
					}
				}
			})
		}
	}
}

// A deployment that sets the Advantage+ creative features opts this creative out of them.
func TestCreateCampaign_StoryImageOptOut(t *testing.T) {
	srv, writes := dynamicServer(t, nil)
	in := storyInput()
	in.CreativeEnrollment = EnrollOptOut
	if _, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if _, got := writes(); !strings.Contains(got["adcreatives"], `"image_touchups":{"enroll_status":"OPT_OUT"}`) || !strings.Contains(got["adcreatives"], storyRules) {
		t.Errorf("creative = %s", got["adcreatives"])
	}
}

// A variant without a Stories image keeps its ordinary creative beside one with it, in one ad set and in
// several, and each creative keeps its own link.
func TestCreateCampaign_StoryImageMixed(t *testing.T) {
	const link = "https://events.example.org/a.png"
	for _, n := range []int{0, 2} {
		t.Run(fmt.Sprint(n, " ad sets"), func(t *testing.T) {
			in := adSetsInput(n)
			if n == 0 {
				in.Budget, in.GeoTargets = 10, []string{"US"}
			}
			in.Placements.Stories = boolp(true)
			creatives := func() []map[string]any {
				s := newAdSetsServer(t, nil)
				r, err := biddingClient(s.URL, 100).CreateCampaign(context.Background(), in)
				if err != nil || r.AdCount != 2*max(1, n) {
					t.Fatalf("CreateCampaign = %+v, %v", r, err)
				}
				return s.bodies("adcreatives")
			}
			in.Variants[0].ImageURL = link
			plain := creatives()
			in.Variants[1].ImageURL, in.Variants[1].StoryImageURL = link, "https://events.example.org/b.png"
			got := creatives()
			if len(got) != 2 || !reflect.DeepEqual(got[0], plain[0]) {
				t.Fatalf("creatives = %v\nwant the first to be %v", got, plain[0])
			}
			raw, _ := json.Marshal(got[1])
			if s := string(raw); !strings.Contains(s, storyRules) || !strings.Contains(s, "utm_content=variant-2") || strings.Contains(s, "link_data") {
				t.Errorf("second creative = %s", s)
			}
		})
	}
}

// Stored images in two ad sets: each file is uploaded once, and every ad records both of its images.
func TestCreateCampaign_StoryImageSeveralAdSets(t *testing.T) {
	in := adSetsInput(2)
	in.Placements.Stories = boolp(true)
	files := storyInput().Variants[0]
	for i := range in.Variants {
		v := &in.Variants[i]
		v.ImageAssetID, v.ImageBytes, v.ImageMIME = files.ImageAssetID, files.ImageBytes, files.ImageMIME
	}
	in.Variants[1].StoryImageAssetID, in.Variants[1].StoryImageBytes, in.Variants[1].StoryImageMIME = files.StoryImageAssetID, files.StoryImageBytes, files.StoryImageMIME
	in.Variants = append(in.Variants, in.Variants[1])
	s := newAdSetsServer(t, nil)
	r, err := biddingClient(s.URL, 100).CreateCampaign(context.Background(), in)
	if err != nil || len(r.Ads) != 6 {
		t.Fatalf("CreateCampaign = %+v, %v; want 6 ads", r, err)
	}
	for i, ad := range r.Ads {
		story := "hash2"
		if ad.Variant == 1 {
			story = ""
		}
		if ad.Variant != i/2+1 || ad.AdSetID != fmt.Sprint(201+i%2) || ad.ImageHash != "hash1" || ad.StoryImageHash != story {
			t.Errorf("ad %d = %+v, want images hash1 and %q", i, ad, story)
		}
	}
	if n := len(s.bodies("adimages")); n != 2 {
		t.Errorf("%d uploads, want one per file", n)
	}
}

// Over every permitted combination of placements, the two rules together name each position of the ad set
// once, only positions Meta lists, and give Stories only its own.
func TestStoryPlacementRules_CoverTheAdSet(t *testing.T) {
	var p Placement
	p.Stories = boolp(true)
	toggles := []**bool{&p.FacebookFeed, &p.InstagramFeed, &p.FacebookRightColumn, &p.FacebookMarketplace, &p.FacebookVideoFeeds,
		&p.FacebookSearch, &p.FacebookNotification, &p.InstagramExploreHome, &p.InstagramProfileFeed, &p.InstagramSearch}
	positions := func(spec map[string]any) []string {
		var out []string
		for _, platform := range spec["publisher_platforms"].([]string) {
			named, _ := spec[platform+"_positions"].([]string)
			if len(named) == 0 {
				out = append(out, platform+" without positions")
			}
			for _, position := range named {
				out = append(out, platform+" "+position)
			}
		}
		return out
	}
	accepted := 0
	for mask := range 1 << len(toggles) {
		for i, b := range toggles {
			*b = boolp(mask&(1<<i) != 0)
		}
		if CheckPlacements(p) != nil {
			continue // Meta takes no ad set with these
		}
		targeting, err := buildPlacementTargeting(p)
		if err != nil {
			t.Fatalf("%b: %v", mask, err)
		}
		others, stories, err := storyPlacementRules(targeting)
		if err != nil {
			t.Fatalf("%b: %v", mask, err)
		}
		if (mask == 0) != (checkStoryPlacements("f", p) != nil) || (mask == 0) != (len(others) == 0) {
			t.Fatalf("%b: refused = %v, others = %v", mask, checkStoryPlacements("f", p), others)
		}
		if mask == 0 {
			continue
		}
		accepted++
		want := positions(targeting)
		first, second := positions(others), positions(stories)
		slices.Sort(second)
		if !slices.Equal(second, []string{"facebook story", "instagram story"}) {
			t.Fatalf("%b: stories = %v", mask, second)
		}
		got := slices.Concat(first, second)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) || len(slices.Compact(slices.Clone(got))) != len(got) {
			t.Fatalf("%b: rules name %v\nthe ad set %v", mask, got, want)
		}
		for _, name := range got {
			platform, position, _ := strings.Cut(name, " ")
			if !slices.Contains(storyRulePositions[platform], position) {
				t.Fatalf("%b: %s is not on Meta's list", mask, name)
			}
		}
	}
	if accepted < 500 {
		t.Errorf("only %d combinations were checked", accepted)
	}
}

// A platform the ad set names without positions is an error, never left out of the rules.
func TestStoryPlacementRules_PlatformWithoutPositions(t *testing.T) {
	targeting, err := buildPlacementTargeting(Placement{Stories: boolp(true), AudienceNetwork: boolp(true)})
	if err != nil {
		t.Fatal(err)
	}
	if others, stories, err := storyPlacementRules(targeting); err == nil || !strings.Contains(err.Error(), "no positions for audience_network") {
		t.Errorf("storyPlacementRules = %v, %v, %v; want an error naming the platform", others, stories, err)
	}
}

// Every placement field is either permitted or refused by name, so a new one cannot slip through.
func TestCheckStoryImages_EveryPlacement(t *testing.T) {
	refused := []string{"AudienceNetwork", "Reels", "MessengerInbox", "FacebookInstreamVideo", "FacebookReelsOverlay", "FacebookProfileFeed", "InstagramProfileReels", "ThreadsFeed"}
	var fields []string
	for _, typ := range []reflect.Type{reflect.TypeFor[Placement](), reflect.TypeFor[MorePlacements]()} {
		for i := range typ.NumField() {
			// InstagramExplore is refused on its own (CheckPlacements).
			if typ.Field(i).Type == reflect.TypeFor[*bool]() && typ.Field(i).Name != "InstagramExplore" {
				fields = append(fields, typ.Field(i).Name)
			}
		}
	}
	for _, f := range fields {
		in := storyInput()
		reflect.ValueOf(&in.Placements).Elem().FieldByName(f).Set(reflect.ValueOf(boolp(true)))
		err := CheckStoryImages(in)
		if !slices.Contains(refused, f) {
			if err != nil {
				t.Errorf("%s: %v", f, err)
			}
			continue
		}
		if !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), "metaConfig.placements."+f+": cannot be combined with a separate Stories image") {
			t.Errorf("%s: %v", f, err)
		}
	}
}

// Every refusal is a config error naming the field, and nothing is sent to Meta.
func TestCreateCampaign_StoryImageRefusalsSendNothing(t *testing.T) {
	const field = "metaConfig.variants[0].storyImageAssetId: "
	variant := func(edit func(*AdVariant)) func(*CampaignInput) {
		return func(in *CampaignInput) { edit(&in.Variants[0]) }
	}
	urls := func(own, story string) func(*CampaignInput) {
		return func(in *CampaignInput) {
			in.Variants[0] = AdVariant{PrimaryText: "P", Headline: "H", ImageURL: own, StoryImageURL: story}
		}
	}
	for name, tc := range map[string]struct {
		edit func(*CampaignInput)
		want string
	}{
		"both fields":   {variant(func(v *AdVariant) { v.StoryImageURL = "https://x.org/b.png" }), field + "send either"},
		"http url":      {urls("https://x.org/a.png", "http://x.org/b.png"), "variants[0].storyImageUrl: image URL must use HTTPS"},
		"credentials":   {urls("https://x.org/a.png", "https://u:p@x.org/b.png"), "variants[0].storyImageUrl: image URL must not contain embedded credentials"},
		"malformed id":  {variant(func(v *AdVariant) { v.StoryImageAssetID = "nope" }), field + `"nope" is not a valid asset id`},
		"no own image":  {variant(func(v *AdVariant) { v.ImageAssetID, v.ImageBytes = "", nil }), field + "needs the variant's own image"},
		"same asset":    {variant(func(v *AdVariant) { v.StoryImageAssetID = strings.ToUpper(v.ImageAssetID) }), field + "is the variant's own image"},
		"same url":      {urls("https://x.org/a.png", " https://x.org/a.png"), "variants[0].storyImageUrl: is the variant's own image"},
		"same file":     {variant(func(v *AdVariant) { v.StoryImageBytes = []byte("feed") }), field + "is the same image as the variant's own"},
		"not resolved":  {variant(func(v *AdVariant) { v.StoryImageBytes = nil }), field + "the image was not resolved"},
		"own not found": {variant(func(v *AdVariant) { v.ImageBytes = nil }), "variants[0].imageAssetId: the image was not resolved"},
		"video":         {variant(func(v *AdVariant) { v.VideoAssetID = dynamicAssetA }), field + "works on single-image ads only; omit it on a video variant"},
		"carousel": {func(in *CampaignInput) {
			in.Format, in.Variants = FormatCarousel, append(in.Variants, AdVariant{Headline: "H", ImageURL: "https://x.org/a.png"})
		}, field + "works on single-image ads only; omit format"},
		"boost":              {func(in *CampaignInput) { in.Format, in.BoostPost = FormatBoost, "987654321_555" }, "variants"},
		"dynamic creative":   {func(in *CampaignInput) { in.DynamicCreative = dynamicInput().DynamicCreative }, "metaConfig.dynamicCreative: cannot be combined with variants"},
		"lead form":          {func(in *CampaignInput) { in.Objective, in.LeadFormID = "leads", "5550001" }, field + "cannot be combined with leadFormId"},
		"opt-in":             {func(in *CampaignInput) { in.CreativeEnrollment = EnrollOptIn }, field + "cannot be combined with advantageCreative"},
		"engagement":         {func(in *CampaignInput) { in.Objective = "engagement" }, field + "needs one of the objectives traffic, awareness, conversions, leads"},
		"reconcile":          {func(in *CampaignInput) { in.ReconcileByName = true }, field + "cannot be reconciled by name"},
		"automatic":          {func(in *CampaignInput) { in.Placements = Placement{Automatic: true} }, field + "cannot be combined with advantagePlacements"},
		"stories by default": {func(in *CampaignInput) { in.Placements.Stories = nil }, field + "needs the Stories placement, which is off by default"},
		"stories off":        {func(in *CampaignInput) { in.Placements.Stories = boolp(false) }, field + "needs the Stories placement"},
		"stories alone": {func(in *CampaignInput) {
			in.Placements.FacebookFeed, in.Placements.InstagramFeed = boolp(false), boolp(false)
		}, field + "needs a placement besides Stories"},
		"reels":            {func(in *CampaignInput) { in.Placements.Reels = boolp(true) }, "metaConfig.placements.Reels: "},
		"audience network": {func(in *CampaignInput) { in.Placements.AudienceNetwork = boolp(true) }, "metaConfig.placements.AudienceNetwork: cannot be combined with a separate Stories image: Meta's pages do not agree on its positions, so some could get neither image; turn it off or omit variants[0].storyImageAssetId"},
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
			defer srv.Close()
			in := storyInput()
			tc.edit(&in)
			res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
			if res != nil || !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("CreateCampaign = %+v, %v; want %q", res, err, tc.want)
			}
			if n := calls.Load(); n != 0 {
				t.Errorf("%d requests, want none", n)
			}
		})
	}
}

// A failed Stories upload makes no creative, and no Step repeats a signed URL of either image.
func TestCreateCampaign_StoryImageFailures(t *testing.T) {
	srv, writes := dynamicServer(t, map[string]int{"adimages": http.StatusBadRequest})
	in := storyInput()
	in.Variants[0].ImageAssetID, in.Variants[0].ImageBytes, in.Variants[0].ImageURL = "", nil, signedImageURL
	res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
	if err != nil || res.AdCount != 0 {
		t.Fatalf("CreateCampaign = %+v, %v", res, err)
	}
	if edges, _ := writes(); slices.Contains(edges, "adcreatives") || !strings.Contains(strings.Join(res.Steps, "\n"), "image upload did not complete") {
		t.Errorf("writes = %v, steps = %v", edges, res.Steps)
	}
	for _, edge := range []string{"adcreatives", "ads"} {
		for _, own := range []bool{true, false} {
			srv, _ := dynamicServer(t, map[string]int{edge: http.StatusBadRequest})
			v := AdVariant{PrimaryText: "P", Headline: "H", ImageURL: "https://x.org/a.png", StoryImageURL: signedImageURL}
			if own {
				v.ImageURL, v.StoryImageURL = v.StoryImageURL, v.ImageURL
			}
			in.Variants = []AdVariant{v}
			res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
			if err != nil {
				t.Fatal(err)
			}
			if steps := strings.Join(res.Steps, "\n"); !strings.Contains(steps, "Ad 1 failed") || strings.Contains(steps, "s3cret") {
				t.Errorf("%s: steps = %s", edge, steps)
			}
		}
	}
}

// An added ad takes one image only.
func TestValidateAdAddVariant_StoryImage(t *testing.T) {
	err := ValidateAdAddVariant(storyInput().Variants[0], 1, "KubeCon")
	if !errors.Is(err, ErrAdAddInvalid) || !strings.Contains(err.Error(), "a separate Stories image can only be set when the campaign is created") {
		t.Errorf("ValidateAdAddVariant = %v", err)
	}
}
