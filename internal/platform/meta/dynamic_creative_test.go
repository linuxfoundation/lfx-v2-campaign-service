// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

const (
	dynamicAssetA = "11111111-1111-4111-8111-11111111111a"
	dynamicAssetB = "22222222-2222-4222-8222-222222222222"

	signedImageURL = "https://cdn.example.org/a.png?sig=s3cret"
)

func dynamicInput() CampaignInput {
	in := metaFieldInput()
	in.Objective, in.PixelID, in.Variants = "conversions", "4242", nil
	in.DynamicCreative = &DynamicCreative{
		Images: []DynamicImage{
			{ImageAssetID: dynamicAssetA, ImageBytes: []byte("one"), ImageMIME: "image/png"},
			{ImageURL: "https://cdn.example.org/two.png"},
			{ImageAssetID: dynamicAssetB, ImageBytes: []byte("three"), ImageMIME: "image/png"},
		},
		PrimaryTexts: []string{" Join us ", "See you there"},
		Headlines:    []string{"KubeCon 2026", "Register now"},
		Descriptions: []string{"Cloud native"},
	}
	return in
}

// dynamicServer answers a create and records every write in order, with its body. fail maps an edge to
// the status it answers with, in a message that repeats a signed image URL.
func dynamicServer(t *testing.T, fail map[string]int) (srv *httptest.Server, writes func() (edges []string, bodies map[string]string)) {
	t.Helper()
	var mu sync.Mutex
	var edges []string
	bodies := map[string]string{}
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		edge := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		edges = append(edges, edge)
		bodies[edge] = string(raw)
		if status := fail[edge]; status != 0 {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"error":{"message":"refused `+signedImageURL+`","code":100}}`)
			return
		}
		if edge == "adimages" {
			_, _ = fmt.Fprintf(w, `{"images":{"creative":{"hash":"hash%d"}}}`, len(edges))
			return
		}
		_, _ = io.WriteString(w, `{"id":"120100000000123"}`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() ([]string, map[string]string) {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(edges), bodies
	}
}

const dynamicFeed = `"asset_feed_spec":{"ad_formats":["SINGLE_IMAGE"],"bodies":[{"text":"Join us"},{"text":"See you there"}],"call_to_action_types":["LEARN_MORE"],` +
	`"descriptions":[{"text":"Cloud native"}],"images":[{"hash":"hash3"},{"url":"https://cdn.example.org/two.png"},{"hash":"hash4"}],` +
	`"link_urls":[{"website_url":"` + eventLink + `"}],"titles":[{"text":"KubeCon 2026"},{"text":"Register now"}]}`

// One campaign, one ad set marked is_dynamic_creative, one creative and one ad, for conversions and
// both kinds of website leads.
func TestCreateCampaign_DynamicCreativeBodies(t *testing.T) {
	const end = `"end_time":"2026-08-31T23:59:59+0000","is_dynamic_creative":true,`
	for name, tc := range map[string]struct {
		edit               func(*CampaignInput)
		label, odax, adSet string
		event, custom      string
	}{
		"conversions": {func(*CampaignInput) {}, "Conversions", "OUTCOME_SALES",
			end + `"name":"KubeCon - Conversions","optimization_goal":"OFFSITE_CONVERSIONS","promoted_object":{"custom_event_type":"PURCHASE","pixel_id":"4242"},`, "PURCHASE", ""},
		"website leads": {func(in *CampaignInput) { in.Objective, in.ConversionEvent = "leads", "LEAD" }, "Leads", "OUTCOME_LEADS",
			`"destination_type":"WEBSITE",` + end + `"name":"KubeCon - Leads","optimization_goal":"OFFSITE_CONVERSIONS","promoted_object":{"custom_event_type":"LEAD","pixel_id":"4242"},`, "LEAD", ""},
		"website leads on a custom conversion": {func(in *CampaignInput) { in.Objective, in.PixelID, in.CustomConversionID = "leads", "", "777" }, "Leads", "OUTCOME_LEADS",
			`"destination_type":"WEBSITE",` + end + `"name":"KubeCon - Leads","optimization_goal":"OFFSITE_CONVERSIONS","promoted_object":{"custom_conversion_id":"777"},`, "", "777"},
	} {
		t.Run(name, func(t *testing.T) {
			srv, writes := dynamicServer(t, nil)
			in := dynamicInput()
			tc.edit(&in)
			res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
			if err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			if !res.DynamicCreative || res.AdCount != 1 || len(res.Ads) != 1 || res.ConversionEvent != tc.event || res.CustomConversionID != tc.custom || !res.BidApplied ||
				!slices.Equal(res.Ads[0].DynamicImageHashes, []string{"hash3", "", "hash4"}) {
				t.Errorf("result = %+v", res)
			}
			edges, got := writes()
			if want := []string{"campaigns", "adsets", "adimages", "adimages", "adcreatives", "ads"}; !slices.Equal(edges, want) {
				t.Errorf("writes = %v, want %v", edges, want)
			}
			for edge, want := range map[string]string{
				"campaigns":   fmt.Sprintf(campaignPost, tc.label, tc.odax),
				"adsets":      fmt.Sprintf(adSetPost, tc.adSet),
				"adcreatives": `{` + dynamicFeed + `,"name":"KubeCon - Dynamic Creative","object_story_spec":{"page_id":"987654321"}}`,
				"ads":         adPost,
			} {
				if got[edge] != want {
					t.Errorf("%s body = %s\nwant %s", edge, got[edge], want)
				}
			}
		})
	}
}

// The Instagram account goes inside object_story_spec, no description sends no key, and a deployment
// that sets the Advantage+ features opts this creative out.
func TestDynamicCreativeBody_Options(t *testing.T) {
	in := dynamicInput()
	in.InstagramUserID, in.CreativeEnrollment, in.CallToAction = "178", EnrollOptOut, "SIGN_UP"
	in.DynamicCreative.Descriptions = nil
	body := dynamicCreativeBody(in, "9", []string{"a", "", "b"})
	story, _ := body["object_story_spec"].(map[string]any)
	feed, _ := body["asset_feed_spec"].(map[string]any)
	if story["instagram_user_id"] != "178" || body["instagram_user_id"] != nil {
		t.Errorf("body = %v", body)
	}
	if _, has := feed["descriptions"]; has || !slices.Equal(feed["call_to_action_types"].([]string), []string{"SIGN_UP"}) {
		t.Errorf("asset_feed_spec = %v", feed)
	}
	if text := fmt.Sprint(body["degrees_of_freedom_spec"]); !strings.Contains(text, EnrollOptOut) || strings.Contains(text, EnrollOptIn) {
		t.Errorf("degrees_of_freedom_spec = %s, want every feature opted out", text)
	}
	in.CreativeEnrollment = ""
	if _, has := dynamicCreativeBody(in, "9", []string{"a", "", "b"})["degrees_of_freedom_spec"]; has {
		t.Error("degrees_of_freedom_spec sent while the deployment sends none")
	}
}

// Without the option every body is byte for byte what it was before #1154, and the result does not
// name it.
func TestCreateCampaign_NoDynamicCreativeChangesNothing(t *testing.T) {
	srv, sent := rawPosts(t)
	in := metaFieldInput()
	in.Objective, in.PixelID = "conversions", "4242"
	res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
	if err != nil || res.DynamicCreative || res.Ads[0].DynamicImageHashes != nil {
		t.Fatalf("CreateCampaign = %+v, %v", res, err)
	}
	got := sent()
	for edge, want := range map[string]string{
		"campaigns": fmt.Sprintf(campaignPost, "Conversions", "OUTCOME_SALES"),
		"adsets": fmt.Sprintf(adSetPost, `"end_time":"2026-08-31T23:59:59+0000","name":"KubeCon - Conversions","optimization_goal":"OFFSITE_CONVERSIONS",`+
			`"promoted_object":{"custom_event_type":"PURCHASE","pixel_id":"4242"},`),
		"adcreatives": fmt.Sprintf(creativePost, linkValue),
		"ads":         adPost,
	} {
		if got[edge] != want {
			t.Errorf("%s body = %s\nwant %s", edge, got[edge], want)
		}
	}
}

func manyTexts(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprint("text ", i)
	}
	return out
}

func manyImages(n int) []DynamicImage {
	out := make([]DynamicImage, n)
	for i := range out {
		out[i].ImageURL = fmt.Sprintf("https://cdn.example.org/%d.png", i)
	}
	return out
}

func TestCreateCampaign_DynamicCreativeLimitsAccepted(t *testing.T) {
	srv, _ := dynamicServer(t, nil)
	in := dynamicInput()
	in.DynamicCreative = &DynamicCreative{Images: manyImages(10), PrimaryTexts: manyTexts(5), Headlines: manyTexts(5), Descriptions: manyTexts(5)}
	in.DynamicCreative.PrimaryTexts[0] = strings.Repeat("é", 1024)
	in.DynamicCreative.Headlines[0] = strings.Repeat("é", 255)
	in.DynamicCreative.Descriptions[0] = strings.Repeat("é", 255)
	in.Format, in.OptimizationGoal = "single", ""
	if res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in); err != nil || res.AdCount != 1 {
		t.Fatalf("CreateCampaign = %+v, %v", res, err)
	}
}

// Every refusal comes before the first write.
func TestCreateCampaign_DynamicCreativeRefusalsWriteNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(*CampaignInput)
		want string
	}{
		"variants":               {func(in *CampaignInput) { in.Variants = metaFieldInput().Variants }, "cannot be combined with variants"},
		"carousel":               {func(in *CampaignInput) { in.Format = FormatCarousel }, "makes one single-image ad"},
		"lead form":              {func(in *CampaignInput) { in.Objective, in.LeadFormID = "leads", "5550001" }, "cannot be combined with leadFormId"},
		"advantage creative":     {func(in *CampaignInput) { in.CreativeEnrollment = EnrollOptIn }, "cannot be combined with advantageCreative"},
		"traffic":                {func(in *CampaignInput) { in.Objective = "traffic" }, "needs the conversions objective"},
		"default objective":      {func(in *CampaignInput) { in.Objective = "" }, "needs the conversions objective"},
		"plain leads":            {func(in *CampaignInput) { in.Objective = "leads" }, "needs the conversions objective"},
		"no image":               {func(in *CampaignInput) { in.DynamicCreative.Images = nil }, ".images: needs 1 to 10 images; got 0"},
		"eleven images":          {func(in *CampaignInput) { in.DynamicCreative.Images = manyImages(11) }, ".images: needs 1 to 10 images; got 11"},
		"image without a source": {func(in *CampaignInput) { in.DynamicCreative.Images[1] = DynamicImage{ImageURL: " "} }, ".images[1]: needs exactly one of"},
		"image with both":        {func(in *CampaignInput) { in.DynamicCreative.Images[1].ImageAssetID = dynamicAssetA }, ".images[1]: needs exactly one of"},
		"http image":             {func(in *CampaignInput) { in.DynamicCreative.Images[1].ImageURL = "http://x.org/a.png" }, ".images[1]: image URL must use HTTPS"},
		"image credentials":      {func(in *CampaignInput) { in.DynamicCreative.Images[1].ImageURL = "https://u:p@x.org/a.png" }, ".images[1]: image URL must not contain embedded credentials"},
		"malformed asset":        {func(in *CampaignInput) { in.DynamicCreative.Images[0].ImageAssetID = "nope" }, ".images[0].imageAssetId: "},
		"asset twice":            {func(in *CampaignInput) { in.DynamicCreative.Images[2].ImageAssetID = strings.ToUpper(dynamicAssetA) }, ".images[2]: is the same image as images[0]"},
		"same file twice":        {func(in *CampaignInput) { in.DynamicCreative.Images[2].ImageBytes = []byte("one") }, ".images[2]: is the same image as images[0]"},
		"unresolved asset":       {func(in *CampaignInput) { in.DynamicCreative.Images[2].ImageBytes = nil }, ".images[2]: the image was not resolved"},
		"URL twice": {func(in *CampaignInput) {
			in.DynamicCreative.Images[2] = DynamicImage{ImageURL: " https://cdn.example.org/two.png"}
		}, ".images[2]: is the same image as images[1]"},
		"no primary text":     {func(in *CampaignInput) { in.DynamicCreative.PrimaryTexts = nil }, ".primaryTexts: needs 1 to 5"},
		"six primary texts":   {func(in *CampaignInput) { in.DynamicCreative.PrimaryTexts = manyTexts(6) }, ".primaryTexts: needs 1 to 5 entries; got 6"},
		"long primary text":   {func(in *CampaignInput) { in.DynamicCreative.PrimaryTexts[1] = strings.Repeat("é", 1025) }, ".primaryTexts[1]: is 1025 characters"},
		"blank primary text":  {func(in *CampaignInput) { in.DynamicCreative.PrimaryTexts[1] = "  " }, ".primaryTexts[1]: is blank"},
		"repeated text":       {func(in *CampaignInput) { in.DynamicCreative.PrimaryTexts[1] = "Join us" }, ".primaryTexts[1]: is the same text as primaryTexts[0]"},
		"no headline":         {func(in *CampaignInput) { in.DynamicCreative.Headlines = nil }, ".headlines: needs 1 to 5"},
		"long headline":       {func(in *CampaignInput) { in.DynamicCreative.Headlines[0] = strings.Repeat("x", 256) }, ".headlines[0]: is 256 characters"},
		"six descriptions":    {func(in *CampaignInput) { in.DynamicCreative.Descriptions = manyTexts(6) }, ".descriptions: needs 0 to 5"},
		"blank description":   {func(in *CampaignInput) { in.DynamicCreative.Descriptions[0] = "" }, ".descriptions[0]: is blank"},
		"long description":    {func(in *CampaignInput) { in.DynamicCreative.Descriptions[0] = strings.Repeat("x", 256) }, ".descriptions[0]: is 256 characters"},
		"event name too long": {func(in *CampaignInput) { in.EventName = strings.Repeat("x", 240) }, "dynamic ad-creative name is 259 characters"},
	} {
		t.Run(name, func(t *testing.T) {
			srv, writes := dynamicServer(t, nil)
			in := dynamicInput()
			tc.edit(&in)
			res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
			if res != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CreateCampaign = %+v, %v; want %q", res, err, tc.want)
			}
			if edges, _ := writes(); len(edges) != 0 {
				t.Errorf("writes = %v, want none", edges)
			}
		})
	}
}

// Boost and optimization goal are refused by the option's own rule, whatever refuses them elsewhere.
func TestNormalizeDynamicCreative_OwnRules(t *testing.T) {
	for want, edit := range map[string]func(*CampaignInput){
		"cannot be combined with boostPost":               func(in *CampaignInput) { in.BoostPost = "1_2" },
		"cannot be combined with boostInstagramMedia":     func(in *CampaignInput) { in.BoostInstagramMedia = "1" },
		"needs the OFFSITE_CONVERSIONS optimization goal": func(in *CampaignInput) { in.OptimizationGoal = "LANDING_PAGE_VIEWS" },
	} {
		in := dynamicInput()
		edit(&in)
		if _, err := NormalizeDynamicCreative(in); !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), want) {
			t.Errorf("NormalizeDynamicCreative = %v, want %q", err, want)
		}
	}
	in := dynamicInput()
	in.Objective, in.PixelID, in.CustomConversionID = "leads", "", "777"
	if _, err := NormalizeDynamicCreative(in); err != nil {
		t.Errorf("website leads on a custom conversion: %v", err)
	}
}

// A failure after the ad set leaves the campaign with no ad, says what exists, and is recorded as a
// dynamic creative. Nothing is deleted.
func TestCreateCampaign_DynamicCreativeFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		fail   map[string]int
		last   string
		want   string
		byHand bool
	}{
		"upload refused":       {map[string]int{"adimages": 400}, "adimages", "the upload of image 1 did not complete", true},
		"creative refused":     {map[string]int{"adcreatives": 400}, "adcreatives", "Dynamic creative ad failed: ", true},
		"creative unknown":     {map[string]int{"adcreatives": 500}, "adcreatives", "outcome UNCONFIRMED", false},
		"ad refused":           {map[string]int{"ads": 400}, "ads", "Dynamic creative ad failed (orphaned creative: 120100000000123)", true},
		"ad outcome not known": {map[string]int{"ads": 500}, "ads", "before recreating (orphaned creative: 120100000000123)", false},
	} {
		t.Run(name, func(t *testing.T) {
			srv, writes := dynamicServer(t, tc.fail)
			res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), dynamicInput())
			if err != nil || res.AdCount != 0 || !res.DynamicCreative || res.CampaignID == "" || res.AdSetID == "" {
				t.Fatalf("CreateCampaign = %+v, %v", res, err)
			}
			steps := strings.Join(res.Steps, "\n")
			if !strings.Contains(steps, tc.want) || strings.Contains(steps, "create the ad manually") != tc.byHand {
				t.Errorf("steps = %s", steps)
			}
			if edges, _ := writes(); edges[len(edges)-1] != tc.last {
				t.Errorf("writes = %v, want the last to be %s", edges, tc.last)
			}
		})
	}
}

func TestCreateCampaign_DynamicCreativeCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
		case strings.HasSuffix(r.URL.Path, "/adimages"):
			_, _ = io.Copy(io.Discard, r.Body)
			cancel()
			<-r.Context().Done()
		default:
			_, _ = io.WriteString(w, `{"id":"120100000000123"}`)
		}
	}))
	defer srv.Close()
	res, err := biddingClient(srv.URL, 100).CreateCampaign(ctx, dynamicInput())
	if !errors.Is(err, context.Canceled) || res == nil || !res.DynamicCreative || res.CampaignID == "" {
		t.Errorf("CreateCampaign = %+v, %v; want the partial result with the cancellation", res, err)
	}
}

// The stored steps never repeat a signed image URL that Meta's error names, whichever write failed.
func TestCreateCampaign_DynamicCreativeStepsHideASignedURL(t *testing.T) {
	for _, edge := range []string{"adimages", "adcreatives", "ads"} {
		t.Run(edge, func(t *testing.T) {
			srv, _ := dynamicServer(t, map[string]int{edge: http.StatusBadRequest})
			in := dynamicInput()
			in.DynamicCreative.Images[1].ImageURL = signedImageURL
			res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
			if err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			steps := strings.Join(res.Steps, "\n")
			if !strings.Contains(steps, "Dynamic creative ad failed") || strings.Contains(steps, "s3cret") {
				t.Errorf("steps = %s", steps)
			}
		})
	}
}

// A signed image URL is never repeated from an upstream error.
func TestScrubDynamicErr(t *testing.T) {
	images := []DynamicImage{{ImageAssetID: dynamicAssetA}, {ImageURL: signedImageURL}}
	if got := scrubDynamicErr(errors.New("bad sig=s3cret"), images); strings.Contains(got, "s3cret") {
		t.Errorf("scrubDynamicErr = %q", got)
	}
}

// An ad set found by name may already hold its one ad, so the dynamic creative ad is not added to it.
func TestCreateCampaign_DynamicCreativeNotAddedToAFoundAdSet(t *testing.T) {
	in := dynamicInput()
	in.DynamicCreative.Images = manyImages(2)
	first, c := startBoostServer(t, boostReplies())
	if _, err := c.CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("first create: %v", err)
	}
	_, bodies := first.sent()
	replies := boostReplies()
	replies["GET campaigns"] = reply{body: `{"data":[` + strings.Replace(bodies[0], "{", `{"id":"120100000000123",`, 1) + `]}`}
	replies["GET adsets"] = reply{body: `{"data":[` + strings.Replace(bodies[1], "{", `{"id":"120200000000456",`, 1) + `]}`}
	s, c := startBoostServer(t, replies)
	in.ReconcileByName = true
	res, err := c.CreateCampaign(context.Background(), in)
	if res != nil || !errors.Is(err, errLookupConflict) || !strings.Contains(err.Error(), "meta dynamic creative: ad set 120200000000456") || s.posts() != 0 {
		t.Errorf("CreateCampaign = %+v, %v after %d writes; want a conflict and no write", res, err, s.posts())
	}
}
