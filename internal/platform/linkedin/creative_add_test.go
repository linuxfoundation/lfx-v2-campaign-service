// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// creativeAddServer answers the dark post POST with postStatus (0: 201 urn:li:share:555) and the
// creative POST with creativeStatus (0: 201 urn:li:sponsoredCreative:901), recording each body.
func creativeAddServer(t *testing.T, postStatus, creativeStatus int) (*Client, func() map[string]map[string]any) {
	t.Helper()
	var mu sync.Mutex
	bodies := map[string]map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var b map[string]any
		_ = json.Unmarshal(raw, &b)
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/posts"):
			bodies["post"] = b
			if postStatus != 0 {
				w.WriteHeader(postStatus)
				return
			}
			w.Header().Set("x-restli-id", "urn:li:share:555")
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/adAccounts/123456789/creatives"):
			bodies["creative"] = b
			if creativeStatus != 0 {
				w.WriteHeader(creativeStatus)
				return
			}
			w.Header().Set("x-restli-id", "urn:li:sponsoredCreative:901")
			w.WriteHeader(http.StatusCreated)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()), withRetryBaseDelay(time.Millisecond))
	return c, func() map[string]map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return bodies
	}
}

func addInput() CreativeAddInput {
	return CreativeAddInput{
		CampaignID:      "777",
		CampaignName:    "Events | KubeCon EU 2027 | EMEA | Traffic | Prospecting | Static | cncf | MoFU",
		EventName:       "KubeCon EU 2027",
		RegistrationURL: "https://events.example.org/register",
		VariantIndex:    3,
		Variant:         CreativeVariant{IntroText: "Join us", Headline: "Register now", CallToAction: "REGISTER"},
	}
}

func TestAddCreative_BuildsTheCreatesVariant(t *testing.T) {
	c, bodies := creativeAddServer(t, 0, 0)
	got, err := c.AddCreative(context.Background(), addInput())
	if err != nil {
		t.Fatalf("AddCreative: %v", err)
	}
	if got.CreativeID != "901" || got.PostURN != "urn:li:share:555" {
		t.Fatalf("result = %+v", got)
	}
	b := bodies()
	article := b["post"]["content"].(map[string]any)["article"].(map[string]any)
	if src, _ := article["source"].(string); !strings.Contains(src, "utm_content=variant-3") || !strings.Contains(src, "utm_source=linkedin") {
		t.Errorf("landing page %q does not carry the create's UTM parameters for variant 3", src)
	}
	if b["post"]["contentCallToActionLabel"] != "REGISTER" {
		t.Errorf("call to action = %v", b["post"]["contentCallToActionLabel"])
	}
	cr := b["creative"]
	if cr["intendedStatus"] != "DRAFT" || cr["campaign"] != "urn:li:sponsoredCampaign:777" || cr["name"] != "KubeCon EU 2027 | variant-3" {
		t.Errorf("creative body = %v", cr)
	}
	if _, ok := cr["leadgenCallToAction"]; ok {
		t.Error("a campaign that is not lead gen must send no leadgenCallToAction")
	}
}

func TestAddCreative_LeadGenSendsTheFormButton(t *testing.T) {
	c, bodies := creativeAddServer(t, 0, 0)
	in := addInput()
	in.Variant.CallToAction = ""
	in.LeadGen = &LeadGen{FormID: "42", CallToAction: "REGISTER"}
	if _, err := c.AddCreative(context.Background(), in); err != nil {
		t.Fatalf("AddCreative: %v", err)
	}
	lg, _ := bodies()["creative"]["leadgenCallToAction"].(map[string]any)
	if lg["destination"] != "urn:li:adForm:42" || lg["label"] != "REGISTER" {
		t.Errorf("leadgenCallToAction = %v", lg)
	}
}

func TestAddCreative_Failures(t *testing.T) {
	for name, tc := range map[string]struct {
		post, creative   int
		wantPost         string
		wantUnconfirmed  bool
		wantAddError     bool
		wantCreativeSent bool
	}{
		"dark post refused":        {post: http.StatusBadRequest},
		"dark post unconfirmed":    {post: http.StatusInternalServerError, wantUnconfirmed: true, wantAddError: true},
		"creative refused":         {creative: http.StatusUnprocessableEntity, wantPost: "urn:li:share:555", wantAddError: true, wantCreativeSent: true},
		"creative unconfirmed 5xx": {creative: http.StatusBadGateway, wantPost: "urn:li:share:555", wantUnconfirmed: true, wantAddError: true, wantCreativeSent: true},
	} {
		t.Run(name, func(t *testing.T) {
			c, bodies := creativeAddServer(t, tc.post, tc.creative)
			_, err := c.AddCreative(context.Background(), addInput())
			if err == nil {
				t.Fatal("want an error")
			}
			var ae *CreativeAddError
			if errors.As(err, &ae) != tc.wantAddError {
				t.Fatalf("CreativeAddError = %v, want %v (err %v)", ae != nil, tc.wantAddError, err)
			}
			if ae != nil && (ae.PostURN != tc.wantPost || ae.Unconfirmed != tc.wantUnconfirmed) {
				t.Fatalf("CreativeAddError = %+v", ae)
			}
			if _, sent := bodies()["creative"]; sent != tc.wantCreativeSent {
				t.Fatalf("creative sent = %v, want %v", sent, tc.wantCreativeSent)
			}
		})
	}
}

// Too little of the deadline left once the media is ready: nothing is written, rather than a write
// cancelled mid-flight into an UNCONFIRMED dark post or creative.
func TestAddCreative_RefusesWithoutTimeToWrite(t *testing.T) {
	c, bodies := creativeAddServer(t, 0, 0)
	ctx, cancel := context.WithTimeout(context.Background(), CreativeAddWriteReserve/2)
	defer cancel()
	_, err := c.AddCreative(ctx, addInput())
	if !errors.Is(err, ErrCreativeAddNoTime) {
		t.Fatalf("err = %v, want ErrCreativeAddNoTime", err)
	}
	if b := bodies(); len(b) != 0 {
		t.Fatalf("sent %v, want nothing", b)
	}
	// With room left it proceeds.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*CreativeAddWriteReserve)
	defer cancel2()
	if _, err := c.AddCreative(ctx2, addInput()); err != nil {
		t.Fatalf("with time left: %v", err)
	}
}

func TestValidateCreativeAdd(t *testing.T) {
	for name, mut := range map[string]func(*CreativeAddInput){
		"dash-only headline":       func(in *CreativeAddInput) { in.Variant.Headline = " — " },
		"no intro text":            func(in *CreativeAddInput) { in.Variant.IntroText = "" },
		"unknown call to action":   func(in *CreativeAddInput) { in.Variant.CallToAction = "CLICK" },
		"video on image campaign":  func(in *CreativeAddInput) { in.Variant.VideoAssetID = "v1" },
		"image on video campaign":  func(in *CreativeAddInput) { in.Video = true },
		"cta on lead gen":          func(in *CreativeAddInput) { in.LeadGen = &LeadGen{FormID: "42", CallToAction: "REGISTER"} },
		"asset not supplied":       func(in *CreativeAddInput) { in.Variant.ImageAssetID = "a1" },
		"malformed image urn":      func(in *CreativeAddInput) { in.Variant.ImageURN = "urn:li:digitalmediaAsset:1" },
		"bad campaign id":          func(in *CreativeAddInput) { in.CampaignID = "07" },
		"variant index not set up": func(in *CreativeAddInput) { in.VariantIndex = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			in := addInput()
			mut(&in)
			if err := ValidateCreativeAdd(in); !errors.Is(err, ErrCreativeAddInvalid) {
				t.Fatalf("err = %v, want ErrCreativeAddInvalid", err)
			}
		})
	}
	if err := ValidateCreativeAdd(addInput()); err != nil {
		t.Fatalf("valid input refused: %v", err)
	}
}

func TestCheckCreativeAddFit(t *testing.T) {
	str := func(s string) *string { return &s }
	for name, tc := range map[string]struct {
		s              CampaignSettings
		video, leadGen bool
		ok             bool
	}{
		"image, nothing reported":     {s: CampaignSettings{}, ok: true},
		"image campaign":              {s: CampaignSettings{Status: str("ACTIVE"), Type: str("SPONSORED_UPDATES"), Format: str("STANDARD_UPDATE")}, ok: true},
		"video campaign":              {s: CampaignSettings{Format: str("SINGLE_VIDEO")}, video: true, ok: true},
		"video into image campaign":   {s: CampaignSettings{Format: str("STANDARD_UPDATE")}, video: true},
		"image into video campaign":   {s: CampaignSettings{Format: str("SINGLE_VIDEO")}},
		"carousel":                    {s: CampaignSettings{Format: str("CAROUSEL")}},
		"document":                    {s: CampaignSettings{Format: str("SPONSORED_UPDATE_NATIVE_DOCUMENT")}},
		"text ad type":                {s: CampaignSettings{Type: str("TEXT_AD")}},
		"archived":                    {s: CampaignSettings{Status: str("ARCHIVED")}},
		"completed":                   {s: CampaignSettings{Status: str("COMPLETED")}},
		"removed":                     {s: CampaignSettings{Status: str("REMOVED")}},
		"lead gen objective, no form": {s: CampaignSettings{ObjectiveType: str("LEAD_GENERATION")}},
		"form, other objective":       {s: CampaignSettings{ObjectiveType: str("WEBSITE_VISIT")}, leadGen: true},
		"lead gen":                    {s: CampaignSettings{ObjectiveType: str("LEAD_GENERATION")}, leadGen: true, ok: true},
	} {
		t.Run(name, func(t *testing.T) {
			err := CheckCreativeAddFit(&tc.s, tc.video, tc.leadGen)
			if tc.ok != (err == nil) {
				t.Fatalf("err = %v, want ok %v", err, tc.ok)
			}
			if err != nil && !errors.Is(err, ErrCreativeAddUnfit) {
				t.Fatalf("err = %v, want ErrCreativeAddUnfit", err)
			}
		})
	}
}

// A named thumbnail (#1059) needs a video and the stored image itself: refused, never dropped.
func TestValidateCreativeAdd_Thumbnail(t *testing.T) {
	png := ImageUpload{Data: testPNG(t, 1280, 720), MimeType: "image/png"}
	base := func() CreativeAddInput {
		in := addInput()
		in.Video = true
		in.Variant.VideoAssetID = "v1"
		in.Variant.ImageAssetID = ""
		in.Videos = map[string]VideoUpload{"v1": {Data: testMP4(80_000), MimeType: "video/mp4"}}
		in.Variant.ThumbnailAssetID = "t1"
		return in
	}
	for name, tc := range map[string]struct {
		mut  func(*CreativeAddInput)
		want string // "" = accepted
	}{
		"supplied":     {func(in *CreativeAddInput) { in.VideoThumbnails = map[string]ImageUpload{"t1": png} }, ""},
		"not supplied": {func(*CreativeAddInput) {}, `stored thumbnail asset "t1" was not supplied`},
		"not an image": {func(in *CreativeAddInput) {
			in.VideoThumbnails = map[string]ImageUpload{"t1": {Data: []byte("not a png"), MimeType: "image/png"}}
		}, `thumbnail asset "t1": linkedin: image not accepted`},
	} {
		t.Run(name, func(t *testing.T) {
			in := base()
			tc.mut(&in)
			err := ValidateCreativeAdd(in)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrCreativeAddInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want a refusal containing %q", err, tc.want)
			}
		})
	}
}
