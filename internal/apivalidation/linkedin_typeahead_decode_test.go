// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	connserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_connections/server"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	goahttp "goa.design/goa/v3/http"
)

// decodeLinkedInTypeahead runs a real targeting-entities request through the generated HTTP
// decoder (#585).
func decodeLinkedInTypeahead(t *testing.T, query url.Values) (facet, q string, err error) {
	t.Helper()
	mux := goahttp.NewMuxer()
	decode := connserver.DecodeSearchLinkedinAdsTargetingEntitiesRequest(mux, goahttp.RequestDecoder)
	var routed *http.Request
	connserver.MountSearchLinkedinAdsTargetingEntitiesHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { routed = r }))
	req := httptest.NewRequest(http.MethodGet, "/projects/cncf/linkedin-ads/targeting-entities?"+query.Encode(), nil)
	mux.ServeHTTP(httptest.NewRecorder(), req)
	if routed == nil {
		t.Fatal("search-linkedin-ads-targeting-entities was not routed")
	}
	p, derr := decode(routed)
	if derr != nil {
		return "", "", derr
	}
	if p.Query == nil {
		return p.Facet, "", nil
	}
	return p.Facet, *p.Query, nil
}

// The design's facet enum is exactly the facets the linkedin package serves, and its query
// bounds are MinTypeaheadQueryLen to MaxTypeaheadQueryLen characters.
func TestLinkedInTypeaheadDecoder_MirrorsThePlatform(t *testing.T) {
	for _, f := range linkedin.TypeaheadFacetKeys() {
		if _, _, err := decodeLinkedInTypeahead(t, url.Values{"facet": {f}, "query": {"go"}}); err != nil {
			t.Errorf("decoder refuses facet %s, which the platform serves: %v", f, err)
		}
	}
	// The list facets (#1047) decode with or without a query.
	for _, f := range linkedin.ListTargetingFacetKeys() {
		if _, _, err := decodeLinkedInTypeahead(t, url.Values{"facet": {f}}); err != nil {
			t.Errorf("decoder refuses list facet %s without a query: %v", f, err)
		}
		if _, _, err := decodeLinkedInTypeahead(t, url.Values{"facet": {f}, "query": {"go"}}); err != nil {
			t.Errorf("decoder refuses list facet %s with a query: %v", f, err)
		}
	}
	facet, q, err := decodeLinkedInTypeahead(t, url.Values{"facet": {"locations"}, "query": {strings.Repeat("é", linkedin.MaxTypeaheadQueryLen)}})
	if err != nil || facet != "locations" || len([]rune(q)) != linkedin.MaxTypeaheadQueryLen {
		t.Errorf("a %d-character query: facet=%q len=%d err=%v", linkedin.MaxTypeaheadQueryLen, facet, len([]rune(q)), err)
	}
	if _, q, err := decodeLinkedInTypeahead(t, url.Values{"facet": {"skills"}, "query": {strings.Repeat("é", linkedin.MinTypeaheadQueryLen)}}); err != nil {
		t.Errorf("a %d-character query %q was refused: %v", linkedin.MinTypeaheadQueryLen, q, err)
	}
	if _, _, err := decodeLinkedInTypeahead(t, url.Values{"facet": {"skills"}, "query": {strings.Repeat("é", linkedin.MinTypeaheadQueryLen-1)}}); err == nil {
		t.Errorf("a %d-character query was accepted", linkedin.MinTypeaheadQueryLen-1)
	}
	// Ordinary text with inner spaces and punctuation stays accepted by the tightened pattern.
	if _, _, err := decodeLinkedInTypeahead(t, url.Values{"facet": {"titles"}, "query": {"  C++ (dev) & R&D  "}}); err != nil {
		t.Errorf("an ordinary query was refused: %v", err)
	}
}

func TestLinkedInTypeaheadDecoder_RefusesWhatTheServiceWouldRefuse(t *testing.T) {
	cases := map[string]url.Values{
		"no facet": {"query": {"go"}},
		// "no query" for a typeahead facet is the service's refusal since #1047: the list facets
		// take no query, so the decoder no longer requires one (TestSearchLinkedinAdsTargetingEntities_ListFacets).
		"segment facet":       {"facet": {"dynamicSegments"}, "query": {"go"}},
		"non-typeahead facet": {"facet": {"seniorities"}, "query": {"go"}},
		"blank query":         {"facet": {"skills"}, "query": {"   "}},
		"1-character query":   {"facet": {"skills"}, "query": {"g"}},
		"101-character query": {"facet": {"skills"}, "query": {strings.Repeat("é", linkedin.MaxTypeaheadQueryLen+1)}},
		// Control characters, which NormalizeTypeaheadQuery refuses (invalid UTF-8 is refused
		// only at runtime).
		"newline":      {"facet": {"skills"}, "query": {"go\nlang"}},
		"tab":          {"facet": {"skills"}, "query": {"go\tlang"}},
		"NUL":          {"facet": {"skills"}, "query": {"go\x00lang"}},
		"DEL":          {"facet": {"skills"}, "query": {"go\x7flang"}},
		"C1 control":   {"facet": {"skills"}, "query": {"go\u0085lang"}},
		"only control": {"facet": {"skills"}, "query": {"\x00\x01"}},
	}
	for name, v := range cases {
		t.Run(name, func(t *testing.T) {
			if _, _, err := decodeLinkedInTypeahead(t, v); err == nil {
				t.Error("decoder accepted a request the contract forbids")
			}
		})
	}
}
