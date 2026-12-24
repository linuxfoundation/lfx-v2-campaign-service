// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// Video and carousel ads with an Instant Form (#1166).

func leadInput(variants ...AdVariant) CampaignInput {
	in := metaFieldInput()
	in.Objective, in.LeadFormID, in.CallToAction, in.Variants = "leads", "5550001", "SIGN_UP", variants
	return in
}

// onlyCreative is the one /adcreatives body sent.
func onlyCreative(t *testing.T, s *adSetsServer) string {
	t.Helper()
	bodies := s.bodies("adcreatives")
	if len(bodies) != 1 {
		t.Fatalf("%d creatives sent, want 1", len(bodies))
	}
	raw, err := json.Marshal(bodies[0])
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func quoteJSON(s string) string { b, _ := json.Marshal(s); return string(b) }

// The whole creative of a video with a form, with Meta's thumbnail and with its own, and of the ads this
// change must not alter: an image with a form, and a video without one.
func TestCreateCampaign_LeadFormCreativeBodies(t *testing.T) {
	own := videoVariant("Keynote")
	own.ImageAssetID, own.ImageBytes, own.ImageMIME = "still", []byte("PNG"), "image/png"
	image := AdVariant{PrimaryText: "Join us", Headline: "KubeCon 2026", ImageURL: "https://cdn.example.org/k.png"}
	noForm := leadInput(videoVariant("Keynote"))
	noForm.Objective, noForm.LeadFormID = "traffic", ""
	video := func(in CampaignInput, thumbnail, value string) string {
		return `{"name":"KubeCon - Variant 1","object_story_spec":{"page_id":"987654321","video_data":{"video_id":"501",` + thumbnail +
			`,"message":"Watch the keynote","title":"Keynote","link_description":"Cloud native","call_to_action":{"type":"SIGN_UP","value":` + value + `}}}}`
	}
	const form = `{"link":"http://fb.me/","lead_gen_form_id":"5550001"}`
	const metaStill = `"image_url":"https://scontent.example/t.jpg"`
	for _, tc := range []struct {
		name string
		in   CampaignInput
		want string
	}{
		{"video", leadInput(videoVariant("Keynote")), video(leadInput(), metaStill, form)},
		{"video with its own thumbnail", leadInput(own), video(leadInput(), `"image_hash":"HASH_OK"`, form)},
		{"video without a form", noForm, video(noForm, metaStill, `{"link":`+quoteJSON(buildUTMURL(noForm, 0))+`}`)},
		{"image", leadInput(image), `{"name":"KubeCon - Variant 1","object_story_spec":{"page_id":"987654321","link_data":{"link":` + quoteJSON(buildUTMURL(leadInput(), 0)) +
			`,"message":"Join us","name":"KubeCon 2026","picture":"https://cdn.example.org/k.png","call_to_action":{"type":"SIGN_UP","value":{"lead_gen_form_id":"5550001"}}}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newAdSetsServer(t, map[string]string{"adimages 1": `200 {"images":{"creative":{"hash":"HASH_OK"}}}`})
			var sleeps int32
			r, err := videoClient(s.URL, &sleeps).CreateCampaign(context.Background(), tc.in)
			if err != nil || r.AdCount != 1 || r.LeadFormID != tc.in.LeadFormID {
				t.Fatalf("CreateCampaign = %+v, %v; want one ad and form %q", r, err, tc.in.LeadFormID)
			}
			if got := onlyCreative(t, s); !sameJSONText(t, got, tc.want) {
				t.Errorf("creative %s\nwant %s", got, tc.want)
			}
			opens := displayMetaUTMURL(tc.in, 0)
			if strings.HasPrefix(tc.name, "video") && tc.in.LeadFormID != "" {
				opens = "Instant Form 5550001"
			}
			if steps := strings.Join(r.Steps, "\n"); !strings.Contains(steps, "→ "+opens) {
				t.Errorf("steps %s\nwant the ad to open %s", steps, opens)
			}
		})
	}
}

// Two and ten image cards: the same form is on the ad's button and on every card's, and every link stays
// the registration page. The ad set is a lead ad's, with either of its goals, and the form is recorded.
func TestCreateCampaign_LeadFormCarousel(t *testing.T) {
	const button = `"call_to_action":{"type":"SIGN_UP","value":{"lead_gen_form_id":"5550001"}}`
	for n, goal := range map[int]string{2: "", 10: OptimizationQualityLead} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			var variants []AdVariant
			for i := range n {
				variants = append(variants, AdVariant{Headline: fmt.Sprintf("Card %d", i+1), ImageURL: fmt.Sprintf("https://cdn.example.org/%d.png", i+1)})
			}
			variants[0].PrimaryText = "Meet the speakers"
			in := leadInput(variants...)
			in.Format, in.OptimizationGoal = FormatCarousel, goal
			var cards []string
			for i, v := range variants {
				cards = append(cards, `{"link":`+quoteJSON(buildUTMURL(in, i))+`,"name":`+quoteJSON(v.Headline)+`,"picture":`+quoteJSON(v.ImageURL)+`,`+button+`}`)
			}
			want := `{"name":"KubeCon - Carousel","object_story_spec":{"page_id":"987654321","link_data":{"link":` + quoteJSON(buildUTMURL(in, 0)) +
				`,"message":"Meet the speakers",` + button + `,"child_attachments":[` + strings.Join(cards, ",") + `]}}}`
			s := newAdSetsServer(t, nil)
			r, err := biddingClient(s.URL, 100).CreateCampaign(context.Background(), in)
			if err != nil || r.AdCount != 1 || r.Format != FormatCarousel || r.LeadFormID != "5550001" {
				t.Fatalf("CreateCampaign = %+v, %v; want one carousel ad and the form recorded", r, err)
			}
			if got := onlyCreative(t, s); !sameJSONText(t, got, want) {
				t.Errorf("creative %s\nwant %s", got, want)
			}
			wantGoal := goal
			if wantGoal == "" {
				wantGoal = OptimizationLeadGeneration
			}
			adSet := s.bodies("adsets")[0]
			if adSet["optimization_goal"] != wantGoal || adSet["destination_type"] != DestinationOnAd || !reflect.DeepEqual(adSet["promoted_object"], map[string]any{"page_id": "987654321"}) {
				t.Errorf("ad set = %v", adSet)
			}
		})
	}
}

// In several ad sets a video lead ad is one creative with one ad per ad set. A carousel stays refused.
func TestCreateCampaign_LeadFormVideoInSeveralAdSets(t *testing.T) {
	s := newAdSetsServer(t, nil)
	in := adSetsInput(2)
	in.Objective, in.LeadFormID, in.Variants = "leads", "5550001", []AdVariant{videoVariant("Keynote")}
	var sleeps int32
	r, err := videoClient(s.URL, &sleeps).CreateCampaign(context.Background(), in)
	if err != nil || r.AdCount != 2 || r.LeadFormID != "5550001" {
		t.Fatalf("CreateCampaign = %+v, %v; want two ads and the form recorded", r, err)
	}
	if got := onlyCreative(t, s); !strings.Contains(got, `"value":{"lead_gen_form_id":"5550001","link":"http://fb.me/"}`) {
		t.Errorf("creative = %s", got)
	}
	if n := strings.Count(strings.Join(r.Steps, "\n"), "→ Instant Form 5550001"); n != 2 {
		t.Errorf("%d ads are said to open the form, want 2: %q", n, r.Steps)
	}
	for i, adSet := range s.bodies("adsets") {
		if adSet["destination_type"] != DestinationOnAd {
			t.Errorf("ad set %d = %v", i+1, adSet)
		}
	}

	s = newAdSetsServer(t, nil)
	in.Format = FormatCarousel
	in.Variants = []AdVariant{{PrimaryText: "P", Headline: "A", ImageURL: "https://cdn.example.org/a.png"}, {Headline: "B", ImageURL: "https://cdn.example.org/b.png"}}
	r, err = biddingClient(s.URL, 100).CreateCampaign(context.Background(), in)
	var refusal *domain.PreflightRefusal
	if r != nil || !errors.As(err, &refusal) || !strings.Contains(err.Error(), "a carousel or a boost runs in one ad set") || len(s.sent("")) != 0 {
		t.Errorf("carousel = %+v, %v after %v; want a refusal and no request", r, err, s.sent(""))
	}
}

// With no ad created, Steps say to create the ads by hand only when none can exist.
func TestCreateCampaign_NoAdStepNeedsDefiniteFailures(t *testing.T) {
	const byHand = "No ads could be created — create them manually in Meta Ads Manager"
	const verify = "No ad is confirmed — check Meta Ads Manager for ads that may exist before creating any there"
	const refused = `400 {"error":{"message":"bad","type":"OAuthException","code":100}}`
	const unclear = `500 {}`
	text := []AdVariant{{PrimaryText: "A", Headline: "A"}, {PrimaryText: "B", Headline: "B"}}
	image := slices.Clone(text)
	for i := range image {
		image[i].ImageAssetID, image[i].ImageBytes, image[i].ImageMIME = "a", []byte(fmt.Sprint("PNG", i)), "image/png"
	}
	video := []AdVariant{videoVariant("Keynote")}
	for _, tc := range []struct {
		name     string
		variants []AdVariant
		fail     map[string]string
		want     string
	}{
		{"every creative refused", text, map[string]string{"adcreatives 1": refused, "adcreatives 2": refused}, byHand},
		{"every ad refused", text, map[string]string{"ads 1": refused, "ads 2": refused}, byHand},
		{"every ad unclear", text, map[string]string{"ads 1": unclear, "ads 2": unclear}, verify},
		{"unclear then refused", text, map[string]string{"ads 1": unclear, "ads 2": refused}, verify},
		{"refused then unclear", text, map[string]string{"adcreatives 1": refused, "adcreatives 2": unclear}, verify},
		{"temporary refusals", text, map[string]string{"ads 1": `400 {"error":{"message":"later","code":2}}`, "ads 2": `400 {"error":{"message":"later","code":100,"is_transient":true}}`}, verify},
		{"generic error, then a timeout", text, map[string]string{"adcreatives 1": `400 {"error":{"message":"unknown","code":1}}`, "adcreatives 2": `408 {"error":{"message":"timeout","code":100}}`}, verify},
		{"refusal without a Graph error", text[:1], map[string]string{"ads 1": `400 {}`}, verify},
		{"unclear image uploads", image, map[string]string{"adimages 1": unclear, "adimages 2": unclear}, byHand},
		{"unclear video upload", video, map[string]string{"advideos 1": unclear}, byHand},
		{"one ad created", text, map[string]string{"ads 1": unclear}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newAdSetsServer(t, tc.fail)
			in := metaFieldInput()
			in.Variants = tc.variants
			var sleeps int32
			r, err := videoClient(s.URL, &sleeps).CreateCampaign(context.Background(), in)
			if err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			for _, step := range []string{byHand, verify} {
				if got := slices.Contains(r.Steps, step); got != (step == tc.want) {
					t.Errorf("step %q present = %v; steps %q", step, got, r.Steps)
				}
			}
		})
	}
}

// Every kind of ad: a temporary refusal of its creative or ad leaves the outcome open, so nothing says to
// create the ad by hand (#1166).
func TestCreateCampaign_TemporaryRefusalIsUnclear(t *testing.T) {
	const later = `400 {"error":{"message":"later","code":2}}`
	carousel := metaFieldInput()
	carousel.Format = FormatCarousel
	carousel.Variants = []AdVariant{{PrimaryText: "P", Headline: "A", ImageURL: "https://cdn.example.org/a.png"}, {Headline: "B", ImageURL: "https://cdn.example.org/b.png"}}
	dynamic := dynamicInput()
	dynamic.DynamicCreative.Images = dynamic.DynamicCreative.Images[1:2]
	several := adSetsInput(2)
	several.Variants = several.Variants[:1]
	check := func(t *testing.T, r *CampaignResult, err error) {
		t.Helper()
		if err != nil || r.AdCount != 0 {
			t.Fatalf("CreateCampaign = %+v, %v; want a result without ads", r, err)
		}
		steps := strings.Join(r.Steps, "\n")
		if !strings.Contains(steps, "UNCONFIRMED") || strings.Contains(steps, "manually") {
			t.Errorf("steps %s\nwant an unconfirmed outcome and no advice to create the ad by hand", steps)
		}
	}
	for name, in := range map[string]CampaignInput{"carousel": carousel, "dynamic creative": dynamic, "several ad sets": several} {
		t.Run(name, func(t *testing.T) {
			s := newAdSetsServer(t, map[string]string{"ads 1": later, "ads 2": later})
			r, err := biddingClient(s.URL, 100).CreateCampaign(context.Background(), in)
			check(t, r, err)
		})
	}
	t.Run("boost", func(t *testing.T) {
		replies := boostReplies()
		replies["POST ads"] = reply{status: 400, body: later[4:]}
		_, c := startBoostServer(t, replies)
		r, err := c.CreateCampaign(context.Background(), boostInput())
		check(t, r, err)
	})
}
