// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// Ids are trimmed and uppercased, duplicates dropped (first kept), each carrying its country and
// its position in the caller's list; an empty list is nothing.
func TestNormalizeExcludedSubCountryGeoTargets_Normalizes(t *testing.T) {
	for _, tc := range []struct {
		name              string
		geo, sub, exclGeo []string
		input             []string
		want              []SubCountryGeo
	}{
		{"inside the US default", nil, nil, nil, []string{" us-ca ", "662", "US-CA"},
			[]SubCountryGeo{{ID: "US-CA", Country: "US", Entry: 1}, {ID: "662", Country: "US", Entry: 2}}},
		{"inside a targeted country", []string{" ca ", "GB"}, nil, nil, []string{"ca:6167865", "gb-lnd"},
			[]SubCountryGeo{{ID: "CA:6167865", Country: "CA", Entry: 1}, {ID: "GB-LND", Country: "GB", Entry: 2}}},
		{"beside sub-country targets elsewhere", []string{"US"}, []string{"CA:6167865"}, []string{"RU"}, []string{"US-NY"},
			[]SubCountryGeo{{ID: "US-NY", Country: "US", Entry: 1}}},
		{"empty", []string{"US"}, nil, nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeExcludedSubCountryGeoTargets(tc.geo, tc.sub, tc.exclGeo, tc.input)
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %#v, want %#v", got, tc.want)
			}
		})
	}
}

// Every rule breach is an *ExclusionError naming excludedSubCountryGeoTargets and the entry.
func TestNormalizeExcludedSubCountryGeoTargets_Refusals(t *testing.T) {
	for _, tc := range []struct {
		name              string
		geo, sub, exclGeo []string
		input             []string
		want              string
	}{
		{"blank", nil, nil, nil, []string{"US-CA", "  "}, "entry 2 is blank"},
		{"bare country", nil, nil, nil, []string{"us"}, `entry 1 ("US") is a whole country; put it in excludedGeoTargets`},
		{"postal code", nil, nil, nil, []string{"US-90210"}, `entry 1 ("US-90210") is not a Reddit region`},
		{"unassigned country", nil, nil, nil, []string{"XX-CA"}, "is not a Reddit region"},
		{"free text", nil, nil, nil, []string{"California"}, "is not a Reddit region"},
		{"also targeted", []string{"US"}, []string{"ca:6167865"}, nil, []string{"US-NY", "CA:6167865"}, `entry 2 ("CA:6167865") is also in subCountryGeoTargets`},
		{"inside an excluded country", []string{"US"}, nil, []string{"gb"}, []string{"GB:2641599"}, `entry 1 ("GB:2641599") is inside GB, which excludedGeoTargets already excludes`},
		{"country not targeted", []string{"CA"}, nil, nil, []string{"US-CA"}, `entry 1 ("US-CA") is inside US, which this create does not target`},
		{"DMA without the US targeted", []string{"GB"}, nil, nil, []string{"662"}, `entry 1 ("662") is inside US, which this create does not target`},
		{"country reached only through subCountryGeoTargets", nil, []string{"US-CA"}, nil, []string{"662"}, `entry 1 ("662") is inside US, which this create targets only through subCountryGeoTargets`},
		{"US default dropped by subCountryGeoTargets elsewhere", nil, []string{"CA:6167865"}, nil, []string{"US-NY"}, "which this create does not target"},
		{"over the cap", nil, nil, nil, make([]string, MaxExcludedSubCountryGeoTargets+1), "at most 50 geolocation ids, got 51"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NormalizeExcludedSubCountryGeoTargets(tc.geo, tc.sub, tc.exclGeo, tc.input)
			var exErr *ExclusionError
			if !errors.As(err, &exErr) || exErr.Field != FieldExcludedSubCountryGeoTargets || !strings.Contains(exErr.Msg, tc.want) {
				t.Fatalf("err = %v, want an ExclusionError on %s containing %q", err, FieldExcludedSubCountryGeoTargets, tc.want)
			}
		})
	}
}

// The ids follow the country exclusions in excluded_geolocations, and the step counts them.
func TestCreateCampaign_SendsSubCountryExclusionsAfterCountries(t *testing.T) {
	c, bodies, cleanup := newBodyCaptureServers(t)
	defer cleanup()

	in := validRedditInput()
	in.GeoTargets = []string{"us", "ca"}
	in.ExcludedGeoTargets = []string{"ru"}
	in.ExcludedSubCountryGeoTargets = []string{" us-ny ", "ca:6167865", "662"}
	res, err := c.CreateCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	_, adGroup := bodies()
	targeting, _ := adGroup["targeting"].(map[string]any)
	if got, want := targeting["excluded_geolocations"], []any{"RU", "US-NY", "CA:6167865", "662"}; !reflect.DeepEqual(got, want) {
		t.Errorf("excluded_geolocations = %#v, want %#v", got, want)
	}
	if got, want := targeting["geolocations"], []any{"US", "CA"}; !reflect.DeepEqual(got, want) {
		t.Errorf("geolocations = %#v, want %#v", got, want)
	}
	if joined := strings.Join(res.Steps, " | "); !strings.Contains(joined, "4 excluded geos") {
		t.Errorf("the Targeting step must count every exclusion; steps: %s", joined)
	}

	// Sub-country exclusions alone, inside the US default.
	c2, bodies2, cleanup2 := newBodyCaptureServers(t)
	defer cleanup2()
	in = validRedditInput()
	in.GeoTargets = nil
	in.ExcludedSubCountryGeoTargets = []string{"US-CA"}
	if _, err := c2.CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	_, adGroup = bodies2()
	targeting, _ = adGroup["targeting"].(map[string]any)
	if got, want := targeting["excluded_geolocations"], []any{"US-CA"}; !reflect.DeepEqual(got, want) {
		t.Errorf("excluded_geolocations = %#v, want %#v", got, want)
	}
}

// A rule breach is refused before any request: nothing is created.
func TestCreateCampaign_SubCountryExclusionRefusedBeforeAnyRequest(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	c := NewClient(testCreds, testAccount, WithBaseURL(srv.URL+"/api/v3"), WithTokenURL(srv.URL), WithNowFunc(fixedRedditClock()))

	in := validRedditInput()
	in.GeoTargets = []string{"CA"}
	in.ExcludedSubCountryGeoTargets = []string{"US-CA"}
	res, err := c.CreateCampaign(context.Background(), in)
	if res != nil || !isTargetingRefusal(err) || !strings.Contains(err.Error(), "excludedSubCountryGeoTargets: entry 1") {
		t.Fatalf("CreateCampaign = %v, %v; want a pre-send refusal", res, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 0 {
		t.Fatalf("%d requests were made", calls)
	}
}

func excludedSubCountryEntries(t *testing.T, geo []string, ids ...string) []SubCountryGeo {
	t.Helper()
	entries, err := NormalizeExcludedSubCountryGeoTargets(geo, nil, nil, ids)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	return entries
}

// Both lists go in ONE validations call, targeted ids first; a refusal names the list the id came
// from and its entry there.
func TestValidateGeolocations_OneCallForBothLists(t *testing.T) {
	c, seen := geoValidationServer(t, 200, `{"data":[{"geolocation":{"id":"CA:6167865","country":"CA"}},{"geolocation":{"id":"US-NY","country":"US"}},{"geolocation":{"id":"662","country":"US"}}]}`)
	targeted, err := NormalizeSubCountryGeoTargets([]string{"US"}, nil, []string{"CA:6167865"})
	if err != nil {
		t.Fatal(err)
	}
	excluded := excludedSubCountryEntries(t, []string{"US"}, "US-NY", "662")
	if err := c.ValidateGeolocations(context.Background(), targeted, excluded); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	bodies := seen()
	if len(bodies) != 1 {
		t.Fatalf("calls = %d, want 1", len(bodies))
	}
	want := map[string]any{"data": map[string]any{"geolocation_ids": []any{"CA:6167865", "US-NY", "662"}}}
	if !reflect.DeepEqual(bodies[0], want) {
		t.Errorf("body = %#v, want %#v", bodies[0], want)
	}

	// Exclusions alone are one call too.
	c, seen = geoValidationServer(t, 200, `{"data":[{"geolocation":{"id":"US-NY","country":"US"}},{"geolocation":{"id":"662"},"error_message":"<b>no</b>"}]}`)
	err = c.ValidateGeolocations(context.Background(), nil, excludedSubCountryEntries(t, nil, "us-ny", "662"))
	if !isTargetingRefusal(err) || !strings.Contains(err.Error(), `invalid redditConfig.excludedSubCountryGeoTargets: entry 2 ("662") is not a targetable Reddit geolocation`) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "<b>") {
		t.Errorf("Reddit's text leaked into the refusal: %v", err)
	}
	if n := len(seen()); n != 1 {
		t.Fatalf("calls = %d, want 1", n)
	}
}

// A refused targeted id still names subCountryGeoTargets when exclusions ride the same read, and an
// excluded id the answer omits is a plain error.
func TestValidateGeolocations_AttributesEachList(t *testing.T) {
	targeted, err := NormalizeSubCountryGeoTargets([]string{"US"}, nil, []string{"CA:6167865"})
	if err != nil {
		t.Fatal(err)
	}
	excluded := excludedSubCountryEntries(t, []string{"US"}, "US-NY")

	c, _ := geoValidationServer(t, 200, `{"data":[{"geolocation":{"id":"CA:6167865"},"error_message":"no"},{"geolocation":{"id":"US-NY","country":"US"}}]}`)
	err = c.ValidateGeolocations(context.Background(), targeted, excluded)
	if !isTargetingRefusal(err) || !strings.Contains(err.Error(), "redditConfig.subCountryGeoTargets: entry 1") {
		t.Fatalf("err = %v", err)
	}

	c, _ = geoValidationServer(t, 200, `{"data":[{"geolocation":{"id":"CA:6167865","country":"CA"}}]}`)
	err = c.ValidateGeolocations(context.Background(), targeted, excluded)
	if err == nil || isTargetingRefusal(err) || !strings.Contains(err.Error(), "does not mention US-NY") {
		t.Fatalf("err = %v, want a plain error", err)
	}

	c, seen := geoValidationServer(t, 500, `{}`)
	if err := c.ValidateGeolocations(context.Background(), nil, nil); err != nil || len(seen()) != 0 {
		t.Fatalf("no ids: err = %v, calls = %d", err, len(seen()))
	}
}
