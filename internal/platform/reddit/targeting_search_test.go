// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

// Response bodies follow Reddit's published v3 OpenAPI document (ListGeolocationsResponse,
// ListInterestsResponse: {"data":[...]}). They prove the reads' handling of that shape, not that
// Reddit sends it; targeting_search.go records that.

import (
	"context"
	"errors"
	"strings"
	"testing"
)

const (
	geolocationsPath = "/api/v3/targeting/geolocations"
	interestsPath    = "/api/v3/targeting/interests"
)

func strPtr(s string) *string { return &s }

func TestNormalizeTargetingSearch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		kind    string
		country *string
		query   *string
		limit   int
		want    TargetingSearch
		wantErr bool
	}{
		{name: "location, lower-case country, default limit", kind: "location", country: strPtr(" us "), want: TargetingSearch{Kind: "location", Country: "US", Limit: 25}},
		{name: "location with trimmed query", kind: "location", country: strPtr("CA"), query: strPtr("  Toronto "), limit: 5, want: TargetingSearch{Kind: "location", Country: "CA", Query: "Toronto", Limit: 5}},
		{name: "interest with query", kind: "interest", query: strPtr("tech"), limit: 100, want: TargetingSearch{Kind: "interest", Query: "tech", Limit: 100}},
		{name: "unknown kind", kind: "community", wantErr: true},
		{name: "location without country", kind: "location", wantErr: true},
		{name: "location, unassigned country", kind: "location", country: strPtr("ZZ"), wantErr: true},
		{name: "location, three-letter country", kind: "location", country: strPtr("USA"), wantErr: true},
		{name: "interest with country", kind: "interest", country: strPtr("US"), wantErr: true},
		{name: "blank query", kind: "interest", query: strPtr("   "), wantErr: true},
		{name: "control character", kind: "interest", query: strPtr("a\x07b"), wantErr: true},
		{name: "query too long", kind: "interest", query: strPtr(strings.Repeat("é", 101)), wantErr: true},
		{name: "limit too large", kind: "interest", limit: 101, wantErr: true},
		{name: "negative limit", kind: "interest", limit: -1, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeTargetingSearch(tc.kind, tc.country, tc.query, tc.limit)
			if tc.wantErr {
				if !errors.Is(err, ErrTargetingSearchInvalid) {
					t.Fatalf("err = %v, want ErrTargetingSearchInvalid", err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got (%+v, %v), want %+v", got, err, tc.want)
			}
		})
	}
}

// One read sends country and, when given, cities_search, never postal_code; maps every field;
// derives the kind from the id; drops postal-code entries.
func TestListGeolocations_MapsKindsAndDropsPostalCodes(t *testing.T) {
	stub := &discoveryStub{respond: func(*discoveryStub, string, int) (int, string) {
		return 200, `{"data":[
			{"id":"US","name":"United States","country":"US"},
			{"id":"US-VA","name":" Virginia ","country":"US","region":"VA"},
			{"id":"511","name":"Washington DC (Hagerstown MD)","country":"US","dma":511},
			{"id":"US:4744709","name":"Arlington, Virginia, United States","country":"US","region":"VA","dma":511,"city":"Arlington"},
			{"id":"US-22201","name":"22201","country":"US","postal_code":"22201"},
			{"id":"US-90210","name":"90210","country":"US"}
		]}`
	}}
	c := newDiscoveryClient(t, stub)
	got, truncated, dropped, err := c.ListGeolocations(context.Background(), "US", "arlington")
	if err != nil || truncated || dropped != 2 {
		t.Fatalf("ListGeolocations: truncated=%v dropped=%d err=%v", truncated, dropped, err)
	}
	wantKinds := map[string]string{"US": GeoKindCountry, "US-VA": GeoKindRegion, "511": GeoKindDMA, "US:4744709": GeoKindCity}
	if len(got) != len(wantKinds) {
		t.Fatalf("got %d rows, want %d: %+v", len(got), len(wantKinds), got)
	}
	for _, g := range got {
		if g.Kind != wantKinds[g.ID] || g.Country != "US" {
			t.Errorf("%s: kind %q country %q", g.ID, g.Kind, g.Country)
		}
	}
	if g := got[1]; g.Name != "Virginia" || g.Region != "VA" || g.DMA != nil {
		t.Errorf("region row = %+v", g)
	}
	if g := got[3]; g.DMA == nil || *g.DMA != 511 || g.Region != "VA" {
		t.Errorf("city row = %+v", g)
	}
	seen := stub.seen()
	if len(seen) != 1 || seen[0] != geolocationsPath+"?cities_search=arlington&country=US" {
		t.Errorf("requests = %v", seen)
	}
}

func TestListGeolocations_NoSearchSendsOnlyCountry(t *testing.T) {
	stub := &discoveryStub{respond: func(*discoveryStub, string, int) (int, string) { return 200, `{"data":[]}` }}
	got, _, _, err := newDiscoveryClient(t, stub).ListGeolocations(context.Background(), "CA", "")
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("got (%v, %v), want an empty non-nil list", got, err)
	}
	if seen := stub.seen(); len(seen) != 1 || seen[0] != geolocationsPath+"?country=CA" {
		t.Errorf("requests = %v", seen)
	}
}

// A failed cities_search read never quotes the operator's query, though the request path carries
// it, and still classifies as the status or malformed answer it was.
func TestListGeolocations_FailedCitiesSearchHidesTheQuery(t *testing.T) {
	const query = "Springfieldzzq"
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		malformed bool
	}{
		{"500", 500, `{}`, false},
		{"429 that outlasts the retry", 429, `{}`, false},
		{"malformed answer", 200, `{"pagination":{}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &discoveryStub{respond: func(*discoveryStub, string, int) (int, string) { return tc.status, tc.body }}
			got, _, _, err := newDiscoveryClient(t, stub).ListGeolocations(context.Background(), "US", query)
			if got != nil || err == nil {
				t.Fatalf("got (%v, %v), want nil and an error", got, err)
			}
			if strings.Contains(err.Error(), query) || strings.Contains(err.Error(), "cities_search") {
				t.Errorf("error %q quotes the query", err)
			}
			if errors.Is(err, ErrTargetingListMalformed) != tc.malformed {
				t.Errorf("errors.Is(err, ErrTargetingListMalformed) = %v, want %v", !tc.malformed, tc.malformed)
			}
			var apiErr *apiError
			if !tc.malformed && (!errors.As(err, &apiErr) || apiErr.StatusCode != tc.status) {
				t.Errorf("err %v does not unwrap to a %d apiError", err, tc.status)
			}
		})
	}
}

// Every answer the read cannot believe fails it with nothing partial and no upstream text.
func TestListGeolocations_UntrustedAnswersFail(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"duplicate key", `{"data":[{"id":"US-VA","name":"Virginia","name":"Texas"}]}`},
		{"no data list", `{"pagination":{}}`},
		{"null data", `{"data":null}`},
		{"unusable id", `{"data":[{"id":"us-va","name":"Virginia"}]}`},
		{"id with a path", `{"data":[{"id":"US-VA/../x","name":"Virginia"}]}`},
		{"control character in name", `{"data":[{"id":"US-VA","name":"Virg\u0007inia"}]}`},
		{"blank name", `{"data":[{"id":"US-VA","name":"  "}]}`},
		{"name too long", `{"data":[{"id":"US-VA","name":"` + strings.Repeat("a", 201) + `"}]}`},
		{"repeated id", `{"data":[{"id":"US-VA","name":"Virginia"},{"id":"US-VA","name":"Virginia"}]}`},
		{"another country's id", `{"data":[{"id":"CA-ON","name":"Ontario"}]}`},
		{"country field disagrees", `{"data":[{"id":"US-VA","name":"Virginia","country":"CA"}]}`},
		{"dma out of range", `{"data":[{"id":"US-VA","name":"Virginia","dma":1000}]}`},
		{"dma not a number", `{"data":[{"id":"US-VA","name":"Virginia","dma":"511"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &discoveryStub{respond: func(*discoveryStub, string, int) (int, string) { return 200, tc.body }}
			got, _, _, err := newDiscoveryClient(t, stub).ListGeolocations(context.Background(), "US", "")
			if got != nil || !errors.Is(err, ErrTargetingListMalformed) {
				t.Fatalf("got (%v, %v), want nil and ErrTargetingListMalformed", got, err)
			}
			if strings.Contains(err.Error(), "Virginia") || strings.Contains(err.Error(), "Ontario") {
				t.Errorf("error %q quotes upstream text", err)
			}
		})
	}
}

func TestListInterests_MapsInRedditsOrder(t *testing.T) {
	stub := &discoveryStub{respond: func(*discoveryStub, string, int) (int, string) {
		return 200, `{"data":[{"id":"technology_v3","name":" Technology ","category":"Tech"},{"id":"animals_v2","name":"Animals"}]}`
	}}
	got, err := newDiscoveryClient(t, stub).ListInterests(context.Background())
	if err != nil || len(got) != 2 || got[0] != (Interest{ID: "technology_v3", Name: "Technology"}) || got[1].ID != "animals_v2" {
		t.Fatalf("got (%+v, %v)", got, err)
	}
	if seen := stub.seen(); len(seen) != 1 || seen[0] != interestsPath {
		t.Errorf("requests = %v", seen)
	}
}

func TestListInterests_UntrustedAnswersFail(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"duplicate key", `{"data":[{"id":"animals_v2","id":"tech_v1","name":"Animals"}]}`},
		{"no data list", `{}`},
		{"unusable id", `{"data":[{"id":"animals v2","name":"Animals"}]}`},
		{"blank id", `{"data":[{"id":"","name":"Animals"}]}`},
		{"id too long", `{"data":[{"id":"` + strings.Repeat("a", 65) + `","name":"Animals"}]}`},
		{"control character in name", `{"data":[{"id":"animals_v2","name":"Ani\nmals"}]}`},
		{"repeated id ignoring case", `{"data":[{"id":"animals_v2","name":"Animals"},{"id":"Animals_V2","name":"Pets"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &discoveryStub{respond: func(*discoveryStub, string, int) (int, string) { return 200, tc.body }}
			got, err := newDiscoveryClient(t, stub).ListInterests(context.Background())
			if got != nil || !errors.Is(err, ErrTargetingListMalformed) {
				t.Fatalf("got (%v, %v), want nil and ErrTargetingListMalformed", got, err)
			}
		})
	}
}
