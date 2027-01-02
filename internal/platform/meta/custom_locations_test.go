// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

func around(lat, lon float64, distance int, unit string) CustomLocation {
	return CustomLocation{Latitude: &lat, Longitude: &lon, Distance: distance, Unit: unit}
}

// With no geoTargets the points are the whole targeting, sent as Meta's custom_locations.
func TestCreateCampaign_CustomLocationsReachTheAdSet(t *testing.T) {
	gs := newGeoServer(t, "")
	defer gs.Close()
	in := metaFieldInput()
	in.GeoTargets = nil
	slc := around(40.76720004, -111.895, 5, " Mile ")
	in.Targeting = &AudienceTargeting{CustomLocations: []CustomLocation{slc, slc, around(35.6298, 139.7942, 12, "kilometer")}}
	if _, err := biddingClient(gs.URL, 100).CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	_, _, bodies := gs.snapshot()
	targeting, _ := bodies["adsets"]["targeting"].(map[string]any)
	want := map[string]any{"custom_locations": []any{
		map[string]any{"latitude": 40.7672, "longitude": -111.895, "radius": 5.0, "distance_unit": "mile"},
		map[string]any{"latitude": 35.6298, "longitude": 139.7942, "radius": 12.0, "distance_unit": "kilometer"},
	}}
	if !reflect.DeepEqual(targeting["geo_locations"], want) {
		t.Errorf("geo_locations = %#v, want %#v", targeting["geo_locations"], want)
	}
}

// Every refusal comes before any write.
func TestCreateCampaign_CustomLocationRefusals(t *testing.T) {
	slc := around(40.7672, -111.8950, 5, "mile")
	for name, tc := range map[string]struct {
		geo       []string
		targeting AudienceTargeting
		special   bool
		want      string
	}{
		"no latitude":             {nil, AudienceTargeting{CustomLocations: []CustomLocation{{Longitude: slc.Longitude, Distance: 5, Unit: "mile"}}}, false, "customLocations[0] needs a latitude and a longitude"},
		"not on Earth":            {nil, AudienceTargeting{CustomLocations: []CustomLocation{around(-111.8950, 40.7672, 5, "mile")}}, false, "not a place on Earth"},
		"another unit":            {nil, AudienceTargeting{CustomLocations: []CustomLocation{around(40, -111, 5, "meter")}}, false, `unit "meter" is not one of`},
		"too far":                 {nil, AudienceTargeting{CustomLocations: []CustomLocation{slc, around(40, -111, 51, "mile")}}, false, "customLocations[1].distance 51 is out of range"},
		"too near":                {nil, AudienceTargeting{CustomLocations: []CustomLocation{around(40, -111, 0, "kilometer")}}, false, "use 1 to 80 with unit kilometer"},
		"open sea":                {nil, AudienceTargeting{CustomLocations: []CustomLocation{around(0, -30, 80, "kilometer")}}, false, "reaches no country"},
		"an ineligible country":   {nil, AudienceTargeting{CustomLocations: []CustomLocation{around(60.7096, 28.7491, 50, "mile")}}, false, "reaches RU"},
		"a regulated country":     {nil, AudienceTargeting{CustomLocations: []CustomLocation{around(1.4927, 103.7414, 5, "mile")}}, false, "reaches SG"},
		"no country code":         {nil, AudienceTargeting{CustomLocations: []CustomLocation{around(42.6629, 21.1655, 5, "mile")}}, false, "or one without an ISO country code"},
		"too many":                {nil, AudienceTargeting{CustomLocations: make([]CustomLocation, MaxGeoKeys+1)}, false, "at most 25 are allowed"},
		"beside a city":           {nil, AudienceTargeting{CustomLocations: []CustomLocation{slc}, Cities: []string{"2420605"}}, false, "cannot be combined with regions, cities, zips or geoMarkets"},
		"beside a metro area":     {nil, AudienceTargeting{CustomLocations: []CustomLocation{slc}, GeoMarkets: []string{"COMSCORE_MARKET:2001"}}, false, "cannot be combined with"},
		"in a targeted country":   {[]string{"US"}, AudienceTargeting{CustomLocations: []CustomLocation{slc}}, false, "geoTargets already targets as a whole country"},
		"in a targeted territory": {[]string{"BQ"}, AudienceTargeting{CustomLocations: []CustomLocation{around(12.1500, -68.2700, 5, "mile")}}, false, "itself or a territory of it"},
		"a sanctioned province":   {nil, AudienceTargeting{CustomLocations: []CustomLocation{around(48.0159, 37.8028, 5, "mile")}}, false, "reaches a sanctioned or disputed area"},
		"near one":                {[]string{"MX"}, AudienceTargeting{CustomLocations: []CustomLocation{around(32.7066, -117.1619, 25, "mile")}}, false, "reaches MX"},
		"in the EU":               {nil, AudienceTargeting{CustomLocations: []CustomLocation{around(52.3417, 4.8881, 5, "mile")}}, false, "dsaBeneficiary and dsaPayor are required"},
		"special ad category":     {nil, AudienceTargeting{CustomLocations: []CustomLocation{around(40.7672, -111.8950, 14, "mile")}}, true, "at least 15 miles or 25 kilometers"},
	} {
		t.Run(name, func(t *testing.T) {
			gs := newGeoServer(t, "")
			defer gs.Close()
			in := metaFieldInput()
			in.GeoTargets, in.Targeting = tc.geo, &tc.targeting
			if tc.special {
				in.SpecialAdCategories = []string{"HOUSING"}
			}
			_, err := biddingClient(gs.URL, 100).CreateCampaign(context.Background(), in)
			var refusal *domain.PreflightRefusal
			if !errors.As(err, &refusal) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want a refusal saying %q", err, tc.want)
			}
			if _, posts, _ := gs.snapshot(); len(posts) != 0 {
				t.Errorf("posts = %v, want none", posts)
			}
		})
	}
}

// The countries a point reaches count as the campaign's: a special ad category declares them, a list that
// leaves one out is refused, and a phone number must be from the only one.
func TestCreateCampaign_CustomLocationCountriesCount(t *testing.T) {
	create := func(t *testing.T, mutate func(*CampaignInput)) (map[string]any, []string, error) {
		t.Helper()
		gs := newGeoServer(t, "")
		defer gs.Close()
		in := metaFieldInput()
		in.GeoTargets, in.DSABeneficiary, in.DSAPayor = nil, "The Linux Foundation", "The Linux Foundation"
		in.Targeting = &AudienceTargeting{CustomLocations: []CustomLocation{around(47.5596, 7.5886, 15, "mile")}} // Basel
		mutate(&in)
		_, err := biddingClient(gs.URL, 100).CreateCampaign(context.Background(), in)
		_, posts, bodies := gs.snapshot()
		return bodies["campaigns"], posts, err
	}
	campaign, _, err := create(t, func(in *CampaignInput) { in.SpecialAdCategories = []string{"HOUSING"} })
	if want := []any{"CH", "DE", "FR"}; err != nil || !reflect.DeepEqual(campaign["special_ad_category_country"], want) {
		t.Errorf("declared countries = %v, %v; want %v", campaign["special_ad_category_country"], err, want)
	}
	_, posts, err := create(t, func(in *CampaignInput) {
		in.SpecialAdCategories, in.SpecialAdCategoryCountries = []string{"HOUSING"}, []string{"CH"}
	})
	if err == nil || !strings.Contains(err.Error(), "does not include DE") || len(posts) != 0 {
		t.Errorf("a list without DE = %v after %v, want a refusal before any write", err, posts)
	}
	_, posts, err = create(t, func(in *CampaignInput) { in.Objective, in.CallPhoneNumber = "leads", "+41612000000" })
	if err == nil || !strings.Contains(err.Error(), "this campaign targets 3") || len(posts) != 0 {
		t.Errorf("a phone number with three countries = %v after %v, want a refusal before any write", err, posts)
	}
}
