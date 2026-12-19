// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"io"
	"net/http"
	"strings"
	"testing"

	briefsclient "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/client"
	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	goahttp "goa.design/goa/v3/http"
)

// decodeCampaignTargetingRead runs a get-campaign-targeting 200 body through the generated Go
// client's decoder, which validates the result type (#912).
func decodeCampaignTargetingRead(t *testing.T, body string) (*briefs.LinkedinCampaignTargeting, error) {
	t.Helper()
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}, "Etag": {`"3"`}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
	v, err := briefsclient.DecodeGetCampaignTargetingResponse(goahttp.ResponseDecoder, false)(resp)
	if err != nil {
		return nil, err
	}
	return v.(*briefs.LinkedinCampaignTargeting), nil
}

// A Reddit row's body, which carries none of LinkedIn's members, decodes; before #912 the client
// refused it for missing geo_targets, location_facet and targeting. A LinkedIn body still decodes,
// and a Reddit body missing a required reddit_targeting member is refused.
func TestGetCampaignTargetingClientDecoder(t *testing.T) {
	res, err := decodeCampaignTargetingRead(t, `{"campaign_id":"c1","platform_campaign_id":"t3_c","version":3,"editable":true,"reddit_targeting":{`+
		`"communities":["kubernetes"],"interests":[],"geolocations":["US"],"excluded_geolocations":[],"geolocations_differ":false,`+
		`"excluded_geolocations_differ":false,"communities_editable":true,"interests_editable":true,"geolocations_editable":true,`+
		`"excluded_geolocations_editable":true}}`)
	if err != nil {
		t.Fatalf("Reddit body: %v", err)
	}
	if res.RedditTargeting == nil || res.RedditTargeting.Communities[0] != "kubernetes" || res.Targeting != nil || res.Etag == nil {
		t.Fatalf("decoded %+v", res)
	}
	res, err = decodeCampaignTargetingRead(t, `{"campaign_id":"c1","platform_campaign_id":"777","version":3,"geo_targets":["urn:li:geo:1"],`+
		`"location_facet":"locations","targeting":{"include":[]},"editable":true}`)
	if err != nil || res.LocationFacet == nil || *res.LocationFacet != "locations" || res.RedditTargeting != nil {
		t.Fatalf("LinkedIn body: %+v, %v", res, err)
	}
	if _, err := decodeCampaignTargetingRead(t, `{"campaign_id":"c1","platform_campaign_id":"t3_c","version":3,"editable":true,"reddit_targeting":{"communities":[]}}`); err == nil {
		t.Fatal("a reddit_targeting missing its required members was accepted")
	}
}
