// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// TestCreateCampaign_ZipsAndExclusionsReachTheAdSet: one lookup answers every key, the postal code
// joins geo_locations and the excluded places are sent as excluded_geo_locations.
func TestCreateCampaign_ZipsAndExclusionsReachTheAdSet(t *testing.T) {
	gs := newGeoServer(t, `{"data":{
		"regions":{"3847":{"key":"3847","type":"region","country_code":"US"}},
		"cities":{"2420605":{"key":"2420605","type":"city","country_code":"US","region_id":3886}},
		"zips":{"GB:SW1A 1AA":{"key":"GB:SW1A 1AA","type":"zip","country_code":"GB","region_id":9,"primary_city_id":8}}}}`)
	defer gs.Close()
	in := metaFieldInput()
	in.GeoTargets = []string{"US"}
	in.Targeting = &AudienceTargeting{Zips: []string{"gb:sw1a 1aa", "GB:SW1A 1AA"}, ExcludedRegions: []string{"3847"}, ExcludedCities: []string{"2420605"}}
	if _, err := biddingClient(gs.URL, 100).CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	lookups, _, bodies := gs.snapshot()
	if want := []string{`adgeolocationmeta regions=["3847"] cities=["2420605"] zips=["GB:SW1A 1AA"]`}; !reflect.DeepEqual(lookups, want) {
		t.Errorf("lookups = %v, want %v", lookups, want)
	}
	targeting, _ := bodies["adsets"]["targeting"].(map[string]any)
	if want := (map[string]any{"countries": []any{"US"}, "zips": []any{map[string]any{"key": "GB:SW1A 1AA"}}}); !reflect.DeepEqual(targeting["geo_locations"], want) {
		t.Errorf("geo_locations = %#v, want %#v", targeting["geo_locations"], want)
	}
	if want := (map[string]any{"regions": []any{map[string]any{"key": "3847"}}, "cities": []any{map[string]any{"key": "2420605"}}}); !reflect.DeepEqual(targeting["excluded_geo_locations"], want) {
		t.Errorf("excluded_geo_locations = %#v, want %#v", targeting["excluded_geo_locations"], want)
	}
}

// TestCreateCampaign_NoExclusionSendsNoExcludedLocations: absent, the targeting is as before.
func TestCreateCampaign_NoExclusionSendsNoExcludedLocations(t *testing.T) {
	gs := newGeoServer(t, "")
	defer gs.Close()
	in := metaFieldInput()
	in.GeoTargets = []string{"US"}
	if _, err := biddingClient(gs.URL, 100).CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	lookups, _, bodies := gs.snapshot()
	targeting, _ := bodies["adsets"]["targeting"].(map[string]any)
	if _, has := targeting["excluded_geo_locations"]; has || len(lookups) != 0 {
		t.Fatalf("excluded_geo_locations = %v after lookups %v, want neither", targeting["excluded_geo_locations"], lookups)
	}
}

// TestCreateCampaign_ZipOnlyDropsTheUSDefault: with no geoTargets, a postal code is the whole targeting.
func TestCreateCampaign_ZipOnlyDropsTheUSDefault(t *testing.T) {
	gs := newGeoServer(t, `{"data":{"zips":{"US:94304":{"key":"US:94304","type":"zip","country_code":"US"}}}}`)
	defer gs.Close()
	in := metaFieldInput()
	in.GeoTargets = nil
	in.Targeting = &AudienceTargeting{Zips: []string{"US:94304"}}
	if _, err := biddingClient(gs.URL, 100).CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	_, _, bodies := gs.snapshot()
	targeting, _ := bodies["adsets"]["targeting"].(map[string]any)
	if want := (map[string]any{"zips": []any{map[string]any{"key": "US:94304"}}}); !reflect.DeepEqual(targeting["geo_locations"], want) {
		t.Errorf("geo_locations = %#v, want %#v", targeting["geo_locations"], want)
	}
}

// TestCreateCampaign_UnusableZipOrExclusionCreatesNothing: an overlapping postal code and an
// exclusion that would do nothing are refusals; a key left unanswered, or a comparison that cannot
// be made, is an error. No POST.
func TestCreateCampaign_UnusableZipOrExclusionCreatesNothing(t *testing.T) {
	const zip, region, city = "US:94304", "3847", "2420605"
	answer := func(zipCountry, zipRegion, zipCity, regionCountry, cityCountry, cityRegion string) string {
		return fmt.Sprintf(`{"data":{"zips":{%q:{"key":%q,"type":"zip","country_code":%q,"region_id":%q,"primary_city_id":%q}},
			"regions":{%q:{"key":%q,"type":"region","country_code":%q}},
			"cities":{%q:{"key":%q,"type":"city","country_code":%q,"region_id":%q}}}}`,
			zip, zip, zipCountry, zipRegion, zipCity, region, region, regionCountry, city, city, cityCountry, cityRegion)
	}
	for _, tc := range []struct {
		name, answer string
		geo          []string
		t            AudienceTargeting
		want         string
		refusal      bool
	}{
		{"zip in a targeted country", answer("US", "", "", "US", "US", ""), []string{"US"}, AudienceTargeting{Zips: []string{zip}}, "already targets as a whole country", true},
		{"zip in a sanctioned country", answer("IR", "", "", "US", "US", ""), nil, AudienceTargeting{Zips: []string{zip}}, "not eligible for Meta ad targeting", true},
		{"zip in a listed region", answer("US", region, "", "US", "US", ""), nil, AudienceTargeting{Zips: []string{zip}, Regions: []string{region}}, `zip "US:94304" is in region`, true},
		{"zip in a listed city", answer("US", "9", city, "US", "US", "9"), nil, AudienceTargeting{Zips: []string{zip}, Cities: []string{city}}, `zip "US:94304" is in city`, true},
		{"zip with no region beside one", answer("US", "", "", "US", "US", ""), nil, AudienceTargeting{Zips: []string{zip}, Regions: []string{region}}, "named no region for zip", false},
		{"zip with no main city beside a city", answer("US", "9", "", "US", "US", "9"), nil, AudienceTargeting{Zips: []string{zip}, Cities: []string{city}}, "named no main city for zip", false},
		{"zip answered in another country", answer("CA", "9", "8", "US", "US", "9"), nil, AudienceTargeting{Zips: []string{zip}}, "not the country its key names", false},
		{"zip unanswered", `{"data":{}}`, nil, AudienceTargeting{Zips: []string{zip}}, "did not answer for zip", false},
		{"excluded region elsewhere", answer("US", "", "", "CA", "US", ""), []string{"US"}, AudienceTargeting{ExcludedRegions: []string{region}}, "is in CA, which geoTargets does not target", true},
		{"excluded region also targeted", answer("US", "", "", "US", "US", ""), nil, AudienceTargeting{Regions: []string{region}, ExcludedRegions: []string{region}}, "is in US, which geoTargets does not target", true},
		{"excluded city elsewhere", answer("US", "", "", "US", "CA", "9"), []string{"US"}, AudienceTargeting{ExcludedCities: []string{city}}, "outside every targeted country and region", true},
		{"excluded city in an excluded region", answer("US", "", "", "US", "US", region), []string{"US"}, AudienceTargeting{ExcludedRegions: []string{region}, ExcludedCities: []string{city}}, "which excludedRegions already excludes", true},
		{"excluded city with no region beside one", answer("US", "", "", "US", "US", ""), nil, AudienceTargeting{Regions: []string{region}, ExcludedCities: []string{city}}, "named no region for city", false},
		{"excluded city with no region beside an excluded one", answer("US", "", "", "US", "US", ""), []string{"US"}, AudienceTargeting{ExcludedRegions: []string{region}, ExcludedCities: []string{city}}, "named no region for city", false},
		{"excluded city with no region, only region abroad", answer("US", "", "", "US", "CA", ""), nil, AudienceTargeting{Regions: []string{region}, ExcludedCities: []string{city}}, "outside every targeted country and region", true},
		{"excluded region unanswered", `{"data":{}}`, []string{"US"}, AudienceTargeting{ExcludedRegions: []string{region}}, "did not answer for region", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gs := newGeoServer(t, tc.answer)
			defer gs.Close()
			in := metaFieldInput()
			in.GeoTargets, in.Targeting = tc.geo, &tc.t
			res, err := biddingClient(gs.URL, 100).CreateCampaign(context.Background(), in)
			var refusal *domain.PreflightRefusal
			if res != nil || err == nil || !strings.Contains(err.Error(), tc.want) || errors.As(err, &refusal) != tc.refusal {
				t.Fatalf("result %+v, err = %v; want nil and an error naming %q (refusal %v)", res, err, tc.want, tc.refusal)
			}
			if _, posts, _ := gs.snapshot(); len(posts) != 0 {
				t.Fatalf("posts = %v, want none", posts)
			}
		})
	}
}

// TestCreateCampaign_ExcludedCityWithoutARegionBesideOneAbroad: a region in another country cannot
// hold the city, so Meta naming no region for the city does not stop the create.
func TestCreateCampaign_ExcludedCityWithoutARegionBesideOneAbroad(t *testing.T) {
	gs := newGeoServer(t, `{"data":{"regions":{"3847":{"key":"3847","type":"region","country_code":"US"}},
		"cities":{"296875":{"key":"296875","type":"city","country_code":"CA"}}}}`)
	defer gs.Close()
	in := metaFieldInput()
	in.GeoTargets = []string{"US", "CA"}
	in.Targeting = &AudienceTargeting{ExcludedRegions: []string{"3847"}, ExcludedCities: []string{"296875"}}
	if _, err := biddingClient(gs.URL, 100).CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
}

// TestCreateCampaign_CityExcludedFromAListedRegion: a listed region is a targeted place too.
func TestCreateCampaign_CityExcludedFromAListedRegion(t *testing.T) {
	gs := newGeoServer(t, `{"data":{"regions":{"3847":{"key":"3847","type":"region","country_code":"US"}},
		"cities":{"2420605":{"key":"2420605","type":"city","country_code":"US","region_id":3847}}}}`)
	defer gs.Close()
	in := metaFieldInput()
	in.GeoTargets = nil
	in.Targeting = &AudienceTargeting{Regions: []string{"3847"}, ExcludedCities: []string{"2420605"}}
	if _, err := biddingClient(gs.URL, 100).CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
}

func TestNormalizeZips(t *testing.T) {
	for _, bad := range []string{"94304", "US:", "USA:94304", "US:94304&x=1", "US:-94304", "US:94304 ,", ""} {
		if _, err := normalizeZips([]string{bad}); !errors.Is(err, domain.ErrCreateConfigInvalid) {
			t.Errorf("normalizeZips(%q) = %v, want ErrCreateConfigInvalid", bad, err)
		}
	}
	many := make([]string, MaxZips+1)
	for i := range many {
		many[i] = fmt.Sprintf("US:%05d", i)
	}
	if _, err := normalizeZips(many); err == nil || !strings.Contains(err.Error(), "at most 100") {
		t.Errorf("%d zips: err = %v, want the limit", len(many), err)
	}
	if got, err := normalizeZips(many[:MaxZips]); err != nil || len(got) != MaxZips {
		t.Errorf("%d zips: %d, %v", MaxZips, len(got), err)
	}
}

// TestCheckSpecialAdCategoryTargeting_LocationOptions: a special ad category takes none of them.
func TestCheckSpecialAdCategoryTargeting_LocationOptions(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		targeting  AudienceTargeting
	}{
		{"zips", "zips are not allowed", AudienceTargeting{Zips: []string{"US:94304"}}},
		{"excluded regions", "excluded locations are not supported", AudienceTargeting{ExcludedRegions: []string{"3847"}}},
		{"excluded cities", "excluded locations are not supported", AudienceTargeting{ExcludedCities: []string{"2420605"}}},
	} {
		if err := CheckSpecialAdCategoryTargeting(&tc.targeting); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
}

// TestPlanTargetingUpdate_KeepsExcludedPlaces: an update that names no location keeps them, and an
// empty exclusion does not stop a location change.
func TestPlanTargetingUpdate_KeepsExcludedPlaces(t *testing.T) {
	const cur = `{"geo_locations":{"countries":["US"]},"excluded_geo_locations":{"regions":[{"key":"3847"}]}}`
	p, err := planFrom(t, cur, TargetingUpdate{Locales: []int{6}})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if got := string(p.members["excluded_geo_locations"]); got != `{"regions":[{"key":"3847"}]}` {
		t.Errorf("excluded_geo_locations = %s, want it kept", got)
	}
	if _, err := planFrom(t, `{"geo_locations":{"countries":["US"]},"excluded_geo_locations":{"regions":[],"location_types":["home"]}}`, TargetingUpdate{Countries: []string{"CA"}}); err != nil {
		t.Errorf("empty exclusion: %v, want no refusal", err)
	}
}

// TestCreateCampaign_CityRadiusReachesEveryCity: the radius is sent on each city (#1048); without it
// a city is its key alone, as before.
func TestCreateCampaign_CityRadiusReachesEveryCity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		radius *CityRadius
		want   []any
	}{
		{"radius", &CityRadius{Distance: 40, Unit: " Kilometer "}, []any{
			map[string]any{"key": "2420605", "radius": float64(40), "distance_unit": "kilometer"},
			map[string]any{"key": "2430536", "radius": float64(40), "distance_unit": "kilometer"}}},
		{"none", nil, []any{map[string]any{"key": "2420605"}, map[string]any{"key": "2430536"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gs := newGeoServer(t, `{"data":{"cities":{
				"2420605":{"key":"2420605","type":"city","country_code":"US","region_id":3886},
				"2430536":{"key":"2430536","type":"city","country_code":"US","region_id":3847}}}}`)
			defer gs.Close()
			in := metaFieldInput()
			in.GeoTargets = nil
			in.Targeting = &AudienceTargeting{Cities: []string{"2420605", "2430536"}, CityRadius: tc.radius}
			if _, err := biddingClient(gs.URL, 100).CreateCampaign(context.Background(), in); err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			_, _, bodies := gs.snapshot()
			targeting, _ := bodies["adsets"]["targeting"].(map[string]any)
			if want := (map[string]any{"cities": tc.want}); !reflect.DeepEqual(targeting["geo_locations"], want) {
				t.Errorf("geo_locations = %#v, want %#v", targeting["geo_locations"], want)
			}
		})
	}
}

// TestNormalizeCityRadius: Meta's limits per unit, and a radius with no city to apply to.
func TestNormalizeCityRadius(t *testing.T) {
	city := []string{"2420605"}
	for _, tc := range []struct {
		radius CityRadius
		cities []string
		want   string // "" accepted
	}{
		{CityRadius{10, "mile"}, city, ""},
		{CityRadius{50, "mile"}, city, ""},
		{CityRadius{17, "kilometer"}, city, ""},
		{CityRadius{80, "kilometer"}, city, ""},
		{CityRadius{9, "mile"}, city, "cityRadius.distance 9 is out of range; Meta accepts 10 to 50 with unit mile"},
		{CityRadius{51, "mile"}, city, "out of range"},
		{CityRadius{16, "kilometer"}, city, "Meta accepts 17 to 80 with unit kilometer"},
		{CityRadius{81, "kilometer"}, city, "out of range"},
		{CityRadius{25, ""}, city, "is not one of mile, kilometer"},
		{CityRadius{25, "km"}, city, "is not one of mile, kilometer"},
		{CityRadius{25, "mile"}, nil, "needs at least one entry in cities"},
	} {
		_, err := NormalizeAudienceTargeting(&AudienceTargeting{Cities: tc.cities, CityRadius: &tc.radius})
		if tc.want == "" {
			if err != nil {
				t.Errorf("%+v refused: %v", tc.radius, err)
			}
			continue
		}
		var refusal *domain.PreflightRefusal
		if err == nil || !strings.Contains(err.Error(), tc.want) || !errors.As(err, &refusal) {
			t.Errorf("%+v with %d cities: %v, want a refusal containing %q", tc.radius, len(tc.cities), err, tc.want)
		}
	}
}
