// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	briefsclient "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/client"
	briefsserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/server"
	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	goahttp "goa.design/goa/v3/http"
)

// decodeCampaignTargetingUpdate runs a real update-campaign-targeting request through the generated
// HTTP decoder (#903).
func decodeCampaignTargetingUpdate(t *testing.T, body string) (*briefs.UpdateCampaignTargetingPayload, error) {
	t.Helper()
	mux := goahttp.NewMuxer()
	decode := briefsserver.DecodeUpdateCampaignTargetingRequest(mux, goahttp.RequestDecoder)
	var routed *http.Request
	briefsserver.MountUpdateCampaignTargetingHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { routed = r }))
	req := httptest.NewRequest(http.MethodPatch,
		"/projects/cncf/briefs/6f9619ff-8b86-d011-b42d-00c04fc964ff/campaigns/6f9619ff-8b86-d011-b42d-00c04fc964fe/targeting",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("If-Match", "3")
	mux.ServeHTTP(httptest.NewRecorder(), req)
	if routed == nil {
		t.Fatal("update-campaign-targeting was not routed")
	}
	return decode(routed)
}

// A reddit_targeting-only body decodes, including one naming a single member (an unnamed member is
// left as Reddit holds it), and keeps an empty list apart from an absent one. The minimums the
// schema no longer states are the service's (targetingPayloadShape, reddit.NormalizeTargetingUpdate).
func TestUpdateCampaignTargetingDecoder_AcceptsRedditBodies(t *testing.T) {
	p, err := decodeCampaignTargetingUpdate(t, `{"reddit_targeting":{"geolocations":["US"],"interests":[]}}`)
	if err != nil {
		t.Fatalf("reddit_targeting without communities: %v", err)
	}
	r := p.RedditTargeting
	if r == nil || r.Communities != nil || r.Interests == nil || len(r.Interests) != 0 || len(r.Geolocations) != 1 || p.Targeting != nil || p.GeoTargets != nil {
		t.Fatalf("decoded %+v (reddit %+v)", p, r)
	}
	if _, err := decodeCampaignTargetingUpdate(t, `{"reddit_targeting":{"communities":["kubernetes"]}}`); err != nil {
		t.Fatalf("reddit_targeting without geolocations: %v", err)
	}
	if _, err := decodeCampaignTargetingUpdate(t, `{"reddit_targeting":{"interests":["`+strings.Repeat("x", 101)+`"]}}`); err == nil {
		t.Fatal("an interest over 100 characters was accepted")
	}
}

// A LinkedIn body still decodes; one missing geo_targets now reaches the service, which refuses it
// (TestUpdateCampaignTargeting_PayloadShapeRefusals in internal/service).
func TestUpdateCampaignTargetingDecoder_LinkedInBodies(t *testing.T) {
	p, err := decodeCampaignTargetingUpdate(t, `{"targeting":{"include":[{"skills":["urn:li:skill:17"]}]},"geo_targets":["urn:li:geo:103644278"]}`)
	if err != nil || p.Targeting == nil || len(p.GeoTargets) != 1 {
		t.Fatalf("(%+v, %v)", p, err)
	}
	if p, err := decodeCampaignTargetingUpdate(t, `{"targeting":{"include":[{"skills":["urn:li:skill:17"]}]}}`); err != nil || len(p.GeoTargets) != 0 {
		t.Fatalf("targeting without geo_targets: (%+v, %v)", p, err)
	}
	if _, err := decodeCampaignTargetingUpdate(t, `{"geo_targets":["not-a-urn"]}`); err == nil {
		t.Fatal("a malformed geo_targets URN was accepted")
	}
}

// The generated Go client keeps a clear apart from an omission (#903): an empty interests or
// excluded_geolocations goes on the wire as [] and decodes as an empty list, a nil one as null,
// which decodes as absent.
func TestUpdateCampaignTargetingClient_SendsAnEmptyListAsAClear(t *testing.T) {
	im := "3"
	p := &briefs.UpdateCampaignTargetingPayload{
		ProjectID: "cncf", BriefID: "6f9619ff-8b86-d011-b42d-00c04fc964ff", CampaignID: "6f9619ff-8b86-d011-b42d-00c04fc964fe", IfMatch: &im,
		RedditTargeting: &briefs.RedditTargetingUpdate{Geolocations: []string{"US"}, ExcludedGeolocations: []string{}},
	}
	req := httptest.NewRequest(http.MethodPatch, "/", nil)
	if err := briefsclient.EncodeUpdateCampaignTargetingRequest(goahttp.RequestEncoder)(req, p); err != nil {
		t.Fatalf("encode: %v", err)
	}
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"excluded_geolocations":[]`) || strings.Contains(string(raw), `"interests":[]`) {
		t.Fatalf("encoded body = %s", raw)
	}
	got, err := decodeCampaignTargetingUpdate(t, string(raw))
	if err != nil {
		t.Fatalf("decode the client's body: %v", err)
	}
	r := got.RedditTargeting
	if r == nil || r.ExcludedGeolocations == nil || len(r.ExcludedGeolocations) != 0 || r.Interests != nil || r.Communities != nil {
		t.Fatalf("round trip = %+v", r)
	}
}
