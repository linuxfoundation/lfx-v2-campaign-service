// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	briefsrv "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/server"
	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	goahttp "goa.design/goa/v3/http"
)

// TestChangeRedditAdCreative_RouteAndWire routes POST .../reddit-ads/{ad_id}/creative through the
// real generated muxer, decoder and encoder (cs#945): the body fields decode by the names the UI
// sends, the ad id Pattern accepts exactly what reddit.ValidateEntityID accepts, and the ETag
// travels as the header and not in the body.
func TestChangeRedditAdCreative_RouteAndWire(t *testing.T) {
	const uuid = "6f9619ff-8b86-d011-b42d-00c04fc964ff"
	mux := goahttp.NewMuxer()
	decode := briefsrv.DecodeChangeRedditAdCreativeRequest(mux, goahttp.RequestDecoder)
	var routed *http.Request
	briefsrv.MountChangeRedditAdCreativeHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { routed = r }))
	post := func(id, body string) *http.Request {
		routed = nil
		req := httptest.NewRequest(http.MethodPost, "/projects/cncf/briefs/"+uuid+"/campaigns/"+uuid+"/reddit-ads/"+url.PathEscape(id)+"/creative", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("If-Match", `"3"`)
		mux.ServeHTTP(httptest.NewRecorder(), req)
		return routed
	}

	r := post("2054937812345678999", `{"headline":"New","call_to_action":"Sign Up","image_asset_id":"`+uuid+`","click_url":"https://events.example.org/r"}`)
	if r == nil {
		t.Fatal("the creative route was not routed")
	}
	p, err := decode(r)
	if err != nil {
		t.Fatal(err)
	}
	if p.AdID != "2054937812345678999" || p.Headline != "New" || p.CallToAction == nil || *p.CallToAction != "Sign Up" ||
		p.ImageAssetID == nil || *p.ImageAssetID != uuid || p.ClickURL == nil || p.ImageURL != nil || p.IfMatch == nil || *p.IfMatch != `"3"` {
		t.Fatalf("payload = %+v", p)
	}
	if r := post("2054937812345678999", `{"image_url":"https://x.org/a.png"}`); r == nil {
		t.Fatal("not routed")
	} else if _, err := decode(r); err == nil {
		t.Fatal("a body without a headline must be refused")
	}
	// The headline bounds agree with reddit.ValidateAdCreative's: at most 300 runes (a multi-byte
	// rune counts once), never empty.
	for _, tc := range []struct {
		headline string
		ok       bool
	}{{strings.Repeat("é", 300), true}, {strings.Repeat("é", 301), false}, {"", false}} {
		r := post("2054937812345678999", `{"headline":"`+tc.headline+`","image_url":"https://x.org/a.png"}`)
		if r == nil {
			t.Fatal("not routed")
		}
		if _, err := decode(r); (err == nil) != tc.ok {
			t.Errorf("headline of %d runes: design accepts=%v, want %v", len([]rune(tc.headline)), err == nil, tc.ok)
		}
	}

	for _, id := range []string{"t5_ad", "a-b", "a.b", " a", strings.Repeat("a", 64), strings.Repeat("a", 65)} {
		r := post(id, `{"headline":"h","image_url":"https://x.org/a.png"}`)
		if r == nil {
			if reddit.ValidateEntityID(id) == nil {
				t.Errorf("id %q was not routed", id)
			}
			continue
		}
		_, err := decode(r)
		if designOK, platformOK := err == nil, reddit.ValidateEntityID(id) == nil; designOK != platformOK {
			t.Errorf("id %q: design accepts=%v, reddit.ValidateEntityID accepts=%v", id, designOK, platformOK)
		}
	}

	etag, prev := `"4"`, "t3_old"
	w := httptest.NewRecorder()
	res := &briefs.RedditAdCreativeChange{CampaignID: uuid, AdID: "ad1", PostID: "t3_new", PreviousPostID: &prev, Etag: &etag}
	if err := briefsrv.EncodeChangeRedditAdCreativeResponse(goahttp.ResponseEncoder)(context.Background(), w, res); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || w.Header().Get("ETag") != etag {
		t.Fatalf("status %d, ETag %q", w.Code, w.Header().Get("ETag"))
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["etag"]; ok {
		t.Fatalf("the ETag is in the body: %s", w.Body.String())
	}
	for _, k := range []string{"campaign_id", "ad_id", "post_id", "previous_post_id", "click_url_changed"} {
		if _, ok := body[k]; !ok {
			t.Errorf("body lacks %q: %s", k, w.Body.String())
		}
	}
}
