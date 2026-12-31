// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	briefsserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/server"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	goahttp "goa.design/goa/v3/http"
)

// encodeTargetingReadback renders a readback through the service's result builder and the
// generated get-campaign-targeting response encoder: the bytes a client receives.
func encodeTargetingReadback(t *testing.T, c *model.Campaign, rb *model.CampaignTargetingReadback) (string, string) {
	t.Helper()
	w := httptest.NewRecorder()
	enc := briefsserver.EncodeGetCampaignTargetingResponse(goahttp.ResponseEncoder)
	if err := enc(context.Background(), w, targetingReadbackResult(c, rb)); err != nil {
		t.Fatalf("encode: %v", err)
	}
	return strings.TrimSpace(w.Body.String()), w.Header().Get("ETag")
}

// #912 made geo_targets, location_facet and targeting optional so a Reddit row can omit them. A
// LinkedIn readback's response must not change: these are the exact bytes main answered before
// (every LinkedIn readback has at least one geo URN — ParseTargetingCriteria refuses a targeting
// without a non-empty location clause — and a location facet, so omitempty never drops them).
func TestGetCampaignTargeting_LinkedInResponseBytesUnchanged(t *testing.T) {
	cases := []struct {
		name string
		rb   *model.CampaignTargetingReadback
		want string
	}{
		{
			name: "full",
			rb: &model.CampaignTargetingReadback{
				PlatformCampaignID: "777", GeoTargets: []string{"urn:li:geo:1"}, LocationFacet: "locations",
				Include:          []map[string][]string{{"skills": {"urn:li:skill:17"}}},
				Exclude:          map[string][]string{"seniorities": {"urn:li:seniority:1"}},
				InterfaceLocales: []string{"urn:li:locale:en_US"}, CampaignLocale: "en_US",
				EmployerExclusions: []string{"urn:li:organization:208777"}, Editable: true,
			},
			want: `{"campaign_id":"c1","platform_campaign_id":"777","version":3,"geo_targets":["urn:li:geo:1"],"location_facet":"locations",` +
				`"targeting":{"include":[{"skills":["urn:li:skill:17"]}],"exclude":{"seniorities":["urn:li:seniority:1"]}},` +
				`"interface_locales":["urn:li:locale:en_US"],"campaign_locale":"en_US","employer_exclusions":["urn:li:organization:208777"],"editable":true}`,
		},
		{
			name: "not editable, nothing optional",
			rb: &model.CampaignTargetingReadback{
				PlatformCampaignID: "777", GeoTargets: []string{"urn:li:geo:1", "urn:li:geo:2"}, LocationFacet: "profileLocations",
				NotEditableReason: "adopted",
			},
			want: `{"campaign_id":"c1","platform_campaign_id":"777","version":3,"geo_targets":["urn:li:geo:1","urn:li:geo:2"],"location_facet":"profileLocations",` +
				`"targeting":{"include":[]},"editable":false,"not_editable_reason":"adopted"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, etag := encodeTargetingReadback(t, targetingCampaign(), tc.rb)
			if got != tc.want {
				t.Errorf("LinkedIn response changed:\n got %s\nwant %s", got, tc.want)
			}
			if etag != `"3"` {
				t.Errorf("ETag = %q", etag)
			}
		})
	}
}

// A Reddit readback answers reddit_targeting and none of LinkedIn's members.
func TestGetCampaignTargeting_RedditResponseShape(t *testing.T) {
	rb := &model.CampaignTargetingReadback{PlatformCampaignID: "t3_c", Editable: true, Reddit: &model.RedditTargetingReadback{
		Communities: []string{"kubernetes"}, Geolocations: []string{"US", "CA"}, GeolocationsDiffer: true,
		NotEditable: map[string]string{"interests": "why"},
	}}
	got, etag := encodeTargetingReadback(t, targetingCampaign(), rb)
	want := `{"campaign_id":"c1","platform_campaign_id":"t3_c","version":3,"editable":true,"reddit_targeting":{` +
		`"communities":["kubernetes"],"interests":[],"geolocations":["US","CA"],"excluded_geolocations":[],` +
		`"geolocations_differ":true,"excluded_geolocations_differ":false,` +
		`"communities_editable":true,"interests_editable":false,"geolocations_editable":true,"excluded_geolocations_editable":true,` +
		`"not_editable_reasons":{"interests":"why"}}}`
	if got != want || etag != `"3"` {
		t.Errorf("Reddit response:\n got %s (ETag %q)\nwant %s", got, etag, want)
	}
}

// A Meta readback (#1248) answers meta_targeting, one entry per ad set, and none of the other platforms'
// members. An empty list is sent as [], and what Meta did not say is left out.
func TestGetCampaignTargeting_MetaResponseShape(t *testing.T) {
	on := true
	rb := &model.CampaignTargetingReadback{PlatformCampaignID: "555", Editable: true, Meta: &model.MetaTargetingReadback{AdSets: []model.MetaAdSetTargetingReadback{
		{AdSetID: "777", Name: "Europe", AgeMin: 25, AgeMax: 65, Genders: []string{"female"}, AdvantageAudience: &on, Locales: []int{6},
			Interests: []model.MetaTargetingRef{{ID: "11", Name: "Kubernetes"}, {ID: "12"}}, Countries: []string{"DE"},
			NotEditable: map[string]string{"cities": "why"}, ClearOnly: map[string]string{"genders": "flag"}},
		{AdSetID: "778", AgeMin: 18, AgeMax: 65},
	}}}
	got, etag := encodeTargetingReadback(t, targetingCampaign(), rb)
	want := `{"campaign_id":"c1","platform_campaign_id":"555","version":3,"editable":true,"meta_targeting":{"ad_sets":[` +
		`{"ad_set_id":"777","name":"Europe","age_min":25,"age_max":65,"genders":["female"],"custom_audiences":[],"excluded_custom_audiences":[],` +
		`"advantage_audience":true,"locales":[6],"interests":[{"id":"11","name":"Kubernetes"},{"id":"12"}],"behaviors":[],"work_positions":[],` +
		`"countries":["DE"],"regions":[],"cities":[],"not_editable_reasons":{"cities":"why"},"clear_only_reasons":{"genders":"flag"}},` +
		`{"ad_set_id":"778","age_min":18,"age_max":65,"genders":[],"custom_audiences":[],"excluded_custom_audiences":[],` +
		`"locales":[],"interests":[],"behaviors":[],"work_positions":[],"countries":[],"regions":[],"cities":[]}]}}`
	if got != want || etag != `"3"` {
		t.Errorf("Meta response:\n got %s (ETag %q)\nwant %s", got, etag, want)
	}
}
