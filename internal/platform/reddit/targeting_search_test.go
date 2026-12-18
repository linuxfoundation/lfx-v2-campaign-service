// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

// Response bodies follow Reddit's published v3 OpenAPI document (ListGeolocationsResponse,
// ListInterestsResponse: {"data":[...]}). They prove the reads' handling of that shape, not that
// Reddit sends it; targeting_search.go records that.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
)

const (
	geolocationsPath = "/api/v3/targeting/geolocations"
	interestsPath    = "/api/v3/targeting/interests"
)

func strPtr(s string) *string { return &s }
func intPtr(n int) *int       { return &n }

func TestNormalizeTargetingSearch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		kind    string
		country *string
		query   *string
		limit   *int
		want    TargetingSearch
		wantErr bool
	}{
		{name: "location, lower-case country, default limit", kind: "location", country: strPtr(" us "), want: TargetingSearch{Kind: "location", Country: "US", Limit: 25}},
		{name: "location with trimmed query", kind: "location", country: strPtr("CA"), query: strPtr("  Toronto "), limit: intPtr(5), want: TargetingSearch{Kind: "location", Country: "CA", Query: "Toronto", Limit: 5}},
		{name: "interest with query", kind: "interest", query: strPtr("tech"), limit: intPtr(100), want: TargetingSearch{Kind: "interest", Query: "tech", Limit: 100}},
		{name: "unknown kind", kind: "community", wantErr: true},
		{name: "location without country", kind: "location", wantErr: true},
		{name: "location, unassigned country", kind: "location", country: strPtr("ZZ"), wantErr: true},
		{name: "location, three-letter country", kind: "location", country: strPtr("USA"), wantErr: true},
		{name: "interest with country", kind: "interest", country: strPtr("US"), wantErr: true},
		{name: "blank query", kind: "interest", query: strPtr("   "), wantErr: true},
		{name: "control character", kind: "interest", query: strPtr("a\x07b"), wantErr: true},
		// Controls are checked before trimming: TrimSpace would otherwise remove these.
		{name: "trailing newline", kind: "location", country: strPtr("US"), query: strPtr("Boston\n"), wantErr: true},
		{name: "leading tab", kind: "interest", query: strPtr("\ttech"), wantErr: true},
		{name: "spaces and a no-break space are not controls", kind: "interest", query: strPtr(" tech\u00a0"), want: TargetingSearch{Kind: "interest", Query: "tech", Limit: 25}},
		{name: "query too long", kind: "interest", query: strPtr(strings.Repeat("é", 101)), wantErr: true},
		// The length is counted after trimming: 100 characters with padding is in bounds.
		{name: "100 characters with padding", kind: "interest", query: strPtr("  " + strings.Repeat("é", 100) + " "), want: TargetingSearch{Kind: "interest", Query: strings.Repeat("é", 100), Limit: 25}},
		{name: "101 characters with padding", kind: "interest", query: strPtr(" " + strings.Repeat("é", 101) + " "), wantErr: true},
		{name: "limit too large", kind: "interest", limit: intPtr(101), wantErr: true},
		{name: "negative limit", kind: "interest", limit: intPtr(-1), wantErr: true},
		{name: "explicit limit 0 is refused, not the default", kind: "interest", limit: intPtr(0), wantErr: true},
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

// Matching folds case the way strings.EqualFold does: final and medial sigma are one letter.
func TestNameMatches_FoldsCase(t *testing.T) {
	for _, tc := range []struct {
		name, query string
		want        bool
	}{
		{"Ρόδος", "ΡΌΔΟΣ", true},
		{"ΡΌΔΟΣ", "δος", true},
		{"Virginia Beach", "BEACH", true},
		{"Virginia", "", true},
		{"Virginia", "texas", false},
	} {
		if got := NameMatches(tc.name, tc.query); got != tc.want {
			t.Errorf("NameMatches(%q, %q) = %v, want %v", tc.name, tc.query, got, tc.want)
		}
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
			if !tc.malformed && !strings.Contains(err.Error(), fmt.Sprintf("upstream status %d", tc.status)) {
				t.Errorf("error %q does not name the upstream status %d", err, tc.status)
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
		// Checked raw, before trimming: a trailing control character, and 200 characters only
		// once the padding is trimmed.
		{"trailing control character in name", `{"data":[{"id":"US-VA","name":"Virginia\u0007"}]}`},
		{"trailing newline in region", `{"data":[{"id":"US-VA","name":"Virginia","region":"VA\n"}]}`},
		{"over 200 characters only with padding", `{"data":[{"id":"US-VA","name":" ` + strings.Repeat("a", 200) + ` "}]}`},
		// A name of only invisible characters would be an option with no label.
		{"name of a lone zero-width joiner", `{"data":[{"id":"US-VA","name":"\u200d"}]}`},
		{"name of a lone combining grapheme joiner", `{"data":[{"id":"US-VA","name":"\u034f"}]}`},
		{"name of only format characters and spaces", `{"data":[{"id":"US-VA","name":" \u00ad\u200c\u00a0 "}]}`},
		{"repeated id", `{"data":[{"id":"US-VA","name":"Virginia"},{"id":"US-VA","name":"Virginia"}]}`},
		{"another country's id", `{"data":[{"id":"CA-ON","name":"Ontario"}]}`},
		{"country field disagrees", `{"data":[{"id":"US-VA","name":"Virginia","country":"CA"}]}`},
		{"dma out of range", `{"data":[{"id":"US-VA","name":"Virginia","dma":1000}]}`},
		{"dma row whose code disagrees with its id", `{"data":[{"id":"511","name":"Washington DC (Hagerstown MD)","dma":544}]}`},
		{"name of only a variation selector", `{"data":[{"id":"US-VA","name":"\ufe0f"}]}`},
		{"name of only supplementary variation selectors", `{"data":[{"id":"US-VA","name":" \udb40\udd00\udb40\udd01 "}]}`},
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

// Only control characters are refused: a no-break space, a zero-width non-joiner, a soft hyphen or
// a variation selector after an emoji is ordinary text in a name, and refusing one would fail the
// whole listing.
func TestListTargeting_AcceptsNonControlFormatCharacters(t *testing.T) {
	for _, name := range []string{"Saint\u00a0Louis", "Mi\u200cami", "Ham\u00adburg", "I \u2764\ufe0f NY"} {
		t.Run(name, func(t *testing.T) {
			geo := &discoveryStub{respond: func(*discoveryStub, string, int) (int, string) {
				return 200, `{"data":[{"id":"US-VA","name":"` + name + `","region":"V\u00a0A"}]}`
			}}
			if got, _, _, err := newDiscoveryClient(t, geo).ListGeolocations(context.Background(), "US", ""); err != nil || len(got) != 1 {
				t.Errorf("ListGeolocations: (%v, %v), want one row", got, err)
			}
			interests := &discoveryStub{respond: func(*discoveryStub, string, int) (int, string) {
				return 200, `{"data":[{"id":"animals_v2","name":"` + name + `"}]}`
			}}
			if got, err := newDiscoveryClient(t, interests).ListInterests(context.Background()); err != nil || len(got) != 1 {
				t.Errorf("ListInterests: (%v, %v), want one row", got, err)
			}
		})
	}
}

// A walk still paging at the 10-page cap: a location read returns what it read, truncated; an
// interest read fails, because its list is cached and a cut list would hide interests.
func TestListTargeting_PageCap(t *testing.T) {
	endless := func(path string) *discoveryStub {
		return &discoveryStub{respond: func(s *discoveryStub, _ string, n int) (int, string) {
			next := path + "?page.token=p" + strconv.Itoa(n+1)
			if path == geolocationsPath {
				next = path + "?country=US&page.token=p" + strconv.Itoa(n+1)
			}
			id := "US:" + strconv.Itoa(1000+n)
			if path == interestsPath {
				id = "interest_" + strconv.Itoa(n)
			}
			return 200, `{"data":[{"id":"` + id + `","name":"Item"}],"pagination":` + s.next(next) + `}`
		}}
	}
	geo := endless(geolocationsPath)
	rows, truncated, _, err := newDiscoveryClient(t, geo).ListGeolocations(context.Background(), "US", "")
	if err != nil || !truncated || len(rows) != targetingLookupMaxPages {
		t.Fatalf("ListGeolocations: %d rows, truncated=%v, err=%v; want %d rows, truncated", len(rows), truncated, err, targetingLookupMaxPages)
	}
	if n := len(geo.seen()); n != targetingLookupMaxPages {
		t.Errorf("geolocation pages read = %d, want %d", n, targetingLookupMaxPages)
	}
	interests := endless(interestsPath)
	if got, err := newDiscoveryClient(t, interests).ListInterests(context.Background()); got != nil || err == nil {
		t.Fatalf("ListInterests: (%d rows, %v), want nil and an error", len(got), err)
	}
}

// Every followed geolocation page keeps the first request's country and cities_search and asks for
// no postal codes; a next_url that drifts fails the read with fixed text.
func TestListGeolocations_NextPageMustKeepTheFilters(t *testing.T) {
	const query = "Springfieldzzq"
	for _, tc := range []struct {
		name, next string
		wantErr    bool
	}{
		{"same filters, page token added", "?cities_search=" + query + "&country=US&page.token=p2", false},
		{"cities_search changed", "?cities_search=Other&country=US&page.token=p2", true},
		{"cities_search dropped", "?country=US&page.token=p2", true},
		{"country changed", "?cities_search=" + query + "&country=CA&page.token=p2", true},
		{"cities_search repeated", "?cities_search=" + query + "&cities_search=Other&country=US&page.token=p2", true},
		{"postal_code added", "?cities_search=" + query + "&country=US&postal_code=22201&page.token=p2", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &discoveryStub{respond: func(s *discoveryStub, _ string, n int) (int, string) {
				if n == 1 {
					return 200, `{"data":[{"id":"US:1","name":"Springfield, IL"}],"pagination":` + s.next(geolocationsPath+tc.next) + `}`
				}
				return 200, `{"data":[{"id":"US:2","name":"Springfield, MO"}]}`
			}}
			got, _, _, err := newDiscoveryClient(t, stub).ListGeolocations(context.Background(), "US", query)
			if !tc.wantErr {
				if err != nil || len(got) != 2 || len(stub.seen()) != 2 {
					t.Fatalf("got (%v, %v) after %d requests, want both pages", got, err, len(stub.seen()))
				}
				return
			}
			if got != nil || !errors.Is(err, ErrTargetingListMalformed) {
				t.Fatalf("got (%v, %v), want nil and ErrTargetingListMalformed", got, err)
			}
			if len(stub.seen()) != 1 {
				t.Errorf("requests = %v, want the drifted page never sent", stub.seen())
			}
			if msg := err.Error(); strings.Contains(msg, query) || strings.Contains(msg, "Other") || strings.Contains(msg, "page.token") {
				t.Errorf("error %q quotes the URL or query", msg)
			}
		})
	}
	// A bad continuation on the last page the cap allows fails the read, not a truncated 200.
	atCap := &discoveryStub{respond: func(s *discoveryStub, _ string, n int) (int, string) {
		next := geolocationsPath + "?country=US&page.token=p" + strconv.Itoa(n+1)
		if n == targetingLookupMaxPages {
			next = geolocationsPath + "?country=US&postal_code=22201&page.token=p" + strconv.Itoa(n+1)
		}
		return 200, `{"data":[{"id":"US:` + strconv.Itoa(1000+n) + `","name":"Item"}],"pagination":` + s.next(next) + `}`
	}}
	if got, truncated, _, err := newDiscoveryClient(t, atCap).ListGeolocations(context.Background(), "US", ""); got != nil || truncated || !errors.Is(err, ErrTargetingListMalformed) {
		t.Errorf("bad continuation at the cap: (%d rows, truncated=%v, %v), want nil and ErrTargetingListMalformed", len(got), truncated, err)
	}
	if n := len(atCap.seen()); n != targetingLookupMaxPages {
		t.Errorf("pages read = %d, want %d", n, targetingLookupMaxPages)
	}

	// So does a continuation on that page that points back to an earlier page: a cycle, not a
	// truncation (an error ListGeolocations returns as-is, which the service maps to 503).
	cycle := &discoveryStub{respond: func(s *discoveryStub, _ string, n int) (int, string) {
		next := geolocationsPath + "?country=US&page.token=p" + strconv.Itoa(n+1)
		if n == targetingLookupMaxPages {
			next = geolocationsPath + "?country=US&page.token=p2"
		}
		return 200, `{"data":[{"id":"US:` + strconv.Itoa(1000+n) + `","name":"Item"}],"pagination":` + s.next(next) + `}`
	}}
	if got, truncated, _, err := newDiscoveryClient(t, cycle).ListGeolocations(context.Background(), "US", ""); got != nil || truncated || err == nil || !strings.Contains(err.Error(), "repeated an earlier page") {
		t.Errorf("repeated continuation at the cap: (%d rows, truncated=%v, %v), want nil and the repeated-page error", len(got), truncated, err)
	}
	// The same repeat with its parameters reordered is still a repeat, not a new page.
	reordered := &discoveryStub{respond: func(s *discoveryStub, _ string, n int) (int, string) {
		next := geolocationsPath + "?country=US&page.token=p" + strconv.Itoa(n+1)
		if n == targetingLookupMaxPages {
			next = geolocationsPath + "?page.token=p2&country=US"
		}
		return 200, `{"data":[{"id":"US:` + strconv.Itoa(1000+n) + `","name":"Item"}],"pagination":` + s.next(next) + `}`
	}}
	if got, truncated, _, err := newDiscoveryClient(t, reordered).ListGeolocations(context.Background(), "US", ""); got != nil || truncated || err == nil || !strings.Contains(err.Error(), "repeated an earlier page") {
		t.Errorf("reordered repeat at the cap: (%d rows, truncated=%v, %v), want nil and the repeated-page error", len(got), truncated, err)
	}
	// A reordered continuation to a NEW page is followed, and requested exactly as Reddit sent it.
	fresh := &discoveryStub{respond: func(s *discoveryStub, _ string, n int) (int, string) {
		if n == 1 {
			return 200, `{"data":[{"id":"US:1","name":"One"}],"pagination":` + s.next(geolocationsPath+"?page.token=p2&country=US") + `}`
		}
		return 200, `{"data":[{"id":"US:2","name":"Two"}]}`
	}}
	if got, _, _, err := newDiscoveryClient(t, fresh).ListGeolocations(context.Background(), "US", ""); err != nil || len(got) != 2 {
		t.Errorf("reordered new page: (%v, %v), want both pages", got, err)
	}
	if seen := fresh.seen(); len(seen) != 2 || seen[1] != geolocationsPath+"?page.token=p2&country=US" {
		t.Errorf("requests = %v, want the continuation sent as Reddit spelled it", seen)
	}

	// Without a query, a next page must not add cities_search either.
	stub := &discoveryStub{respond: func(s *discoveryStub, _ string, n int) (int, string) {
		return 200, `{"data":[{"id":"US-VA","name":"Virginia"}],"pagination":` + s.next(geolocationsPath+"?cities_search=x&country=US") + `}`
	}}
	if _, _, _, err := newDiscoveryClient(t, stub).ListGeolocations(context.Background(), "US", ""); !errors.Is(err, ErrTargetingListMalformed) {
		t.Errorf("cities_search added: err = %v, want ErrTargetingListMalformed", err)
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
		{"trailing control character in name", `{"data":[{"id":"animals_v2","name":"Animals\t"}]}`},
		{"over 200 characters only with padding", `{"data":[{"id":"animals_v2","name":"` + strings.Repeat("a", 200) + `  "}]}`},
		{"name of a lone zero-width joiner", `{"data":[{"id":"animals_v2","name":"\u200d"}]}`},
		{"name of a lone combining grapheme joiner", `{"data":[{"id":"animals_v2","name":"\u034f"}]}`},
		{"name of only a variation selector", `{"data":[{"id":"animals_v2","name":"\ufe0f"}]}`},
		{"name of only format characters and spaces", `{"data":[{"id":"animals_v2","name":"\u00ad \u200b\u00a0"}]}`},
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
