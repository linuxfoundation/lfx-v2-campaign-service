// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	briefsserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/server"
	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	goahttp "goa.design/goa/v3/http"
)

// decodeKeywordTargetingAdd runs a real add-keyword-targeting request through the generated HTTP
// decoder (G28, #926).
func decodeKeywordTargetingAdd(t *testing.T, body string) (*briefs.AddKeywordTargetingPayload, error) {
	t.Helper()
	mux := goahttp.NewMuxer()
	decode := briefsserver.DecodeAddKeywordTargetingRequest(mux, goahttp.RequestDecoder)
	var routed *http.Request
	briefsserver.MountAddKeywordTargetingHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { routed = r }))
	req := httptest.NewRequest(http.MethodPost,
		"/projects/cncf/briefs/6f9619ff-8b86-d011-b42d-00c04fc964ff/campaigns/6f9619ff-8b86-d011-b42d-00c04fc964fe/keyword-targeting/additions",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(httptest.NewRecorder(), req)
	if routed == nil {
		t.Fatal("add-keyword-targeting was not routed")
	}
	return decode(routed)
}

// Each platform's body decodes with the other platform's field absent: keywords alone (X, Reddit)
// and keyword_entries alone (Google Ads). The 1..20 minimum is the service's, per platform
// (twitter.NormalizeKeywordAdditions, googleads.ValidateKeywordAdditions); the schema keeps the 20 cap.
func TestAddKeywordTargetingDecoder_EachPlatformsBody(t *testing.T) {
	p, err := decodeKeywordTargetingAdd(t, `{"keywords":["kubernetes"]}`)
	if err != nil || len(p.Keywords) != 1 || p.KeywordEntries != nil {
		t.Fatalf("keywords-only body: (%+v, %v)", p, err)
	}
	p, err = decodeKeywordTargetingAdd(t, `{"keyword_entries":[{"text":"kubecon","match_type":"Exact","cpc_bid":1.5}],"ad_group_id":"158201342877"}`)
	if err != nil || len(p.KeywordEntries) != 1 || p.Keywords != nil || p.AdGroupID == nil {
		t.Fatalf("keyword_entries-only body: (%+v, %v)", p, err)
	}
	if _, err := decodeKeywordTargetingAdd(t, `{"keyword_entries":[{"text":"kubecon","match_type":"EXACT"}]}`); err == nil {
		t.Fatal("an upper-case match_type was accepted")
	}
	over := `{"keywords":[` + strings.TrimSuffix(strings.Repeat(`"k",`, 21), ",") + `]}`
	if _, err := decodeKeywordTargetingAdd(t, over); err == nil {
		t.Fatal("21 keywords were accepted")
	}
}
