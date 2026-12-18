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
	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	goahttp "goa.design/goa/v3/http"
)

// decodeRedditTargetingSearch runs a real targeting-search request through the generated HTTP
// decoder (#870).
func decodeRedditTargetingSearch(t *testing.T, query url.Values) (*conn.SearchRedditAdsTargetingPayload, error) {
	t.Helper()
	mux := goahttp.NewMuxer()
	decode := connserver.DecodeSearchRedditAdsTargetingRequest(mux, goahttp.RequestDecoder)
	var routed *http.Request
	connserver.MountSearchRedditAdsTargetingHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { routed = r }))
	req := httptest.NewRequest(http.MethodGet, "/projects/cncf/reddit-ads/targeting-search?"+query.Encode(), nil)
	mux.ServeHTTP(httptest.NewRecorder(), req)
	if routed == nil {
		t.Fatal("search-reddit-ads-targeting was not routed")
	}
	return decode(routed)
}

// The design's type enum is exactly the kinds the reddit package serves, its limit defaults to
// DefaultTargetingSearchLimit, and its query and limit bounds are the platform's.
func TestRedditTargetingSearchDecoder_MirrorsThePlatform(t *testing.T) {
	for _, k := range reddit.TargetingSearchKinds() {
		if _, err := decodeRedditTargetingSearch(t, url.Values{"type": {k}}); err != nil {
			t.Errorf("decoder refuses type %s, which the platform serves: %v", k, err)
		}
	}
	p, err := decodeRedditTargetingSearch(t, url.Values{"type": {"location"}, "country": {"us"},
		"query": {strings.Repeat("é", reddit.MaxTargetingQueryLen)}, "limit": {"100"}})
	if err != nil || p.Limit != reddit.MaxTargetingSearchLimit || *p.Country != "us" {
		t.Fatalf("(%+v, %v)", p, err)
	}
	if p, err = decodeRedditTargetingSearch(t, url.Values{"type": {"interest"}}); err != nil || p.Limit != reddit.DefaultTargetingSearchLimit || p.Query != nil {
		t.Fatalf("defaults: (%+v, %v)", p, err)
	}
}

func TestRedditTargetingSearchDecoder_RefusesWhatTheServiceWould(t *testing.T) {
	for name, v := range map[string]url.Values{
		"no type":              {"query": {"go"}},
		"unknown type":         {"type": {"community"}},
		"three-letter country": {"type": {"location"}, "country": {"USA"}},
		"blank query":          {"type": {"interest"}, "query": {"   "}},
		"101-character query":  {"type": {"interest"}, "query": {strings.Repeat("é", reddit.MaxTargetingQueryLen+1)}},
		"control character":    {"type": {"interest"}, "query": {"go\nlang"}},
		"limit 0":              {"type": {"interest"}, "limit": {"0"}},
		"limit 101":            {"type": {"interest"}, "limit": {"101"}},
	} {
		if _, err := decodeRedditTargetingSearch(t, v); err == nil {
			t.Errorf("%s: the decoder accepted %v", name, v)
		}
	}
}
