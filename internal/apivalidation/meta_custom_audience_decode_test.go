// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	connserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_connections/server"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/middleware"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	goahttp "goa.design/goa/v3/http"
)

// decodeMetaAudience runs a real create request through the generated HTTP decoder (#1207).
func decodeMetaAudience(t *testing.T, raw string) error {
	t.Helper()
	mux := goahttp.NewMuxer()
	decode := connserver.DecodeCreateMetaAdsCustomAudienceRequest(mux, middleware.ConnectionRequestDecoder)
	var routed *http.Request
	connserver.MountCreateMetaAdsCustomAudienceHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { routed = r }))
	req := httptest.NewRequest(http.MethodPost, "/projects/cncf/meta-ads/custom-audience-creations", strings.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(httptest.NewRecorder(), req)
	if routed == nil {
		t.Fatal("create-meta-ads-custom-audience was not routed")
	}
	_, err := decode(routed)
	return err
}

// The design's enums are the values the meta package accepts, and nothing is dropped or defaulted.
func TestMetaAudienceDecoder(t *testing.T) {
	for _, k := range meta.AudienceKinds {
		if err := decodeMetaAudience(t, `{"name":"n","kind":"`+k+`"}`); err != nil {
			t.Errorf("the decoder refuses kind %s: %v", k, err)
		}
	}
	for _, e := range meta.AudienceEvents {
		if err := decodeMetaAudience(t, `{"name":"n","kind":"page","event":"`+e+`"}`); err != nil {
			t.Errorf("the decoder refuses event %s: %v", e, err)
		}
	}
	for name, extra := range map[string]string{
		"unknown event":     `"event":"page_liked"`,
		"misspelled field":  `"retention_day":30`,
		"null":              `"retention_days":null`,
		"731 days":          `"retention_days":731`,
		"21 percent":        `"ratio_percent":21`,
		"repeated field":    `"pixel_id":"1","pixel_id":"2"`,
		"eleven url texts":  `"url_contains":["1","2","3","4","5","6","7","8","9","10","11"]`,
		"an id as a number": `"pixel_id":1`,
	} {
		if err := decodeMetaAudience(t, `{"name":"n","kind":"page",`+extra+`}`); err == nil {
			t.Errorf("%s: the decoder accepted it", name)
		}
	}
	if err := decodeMetaAudience(t, `{"name":"","kind":"page"}`); err == nil {
		t.Error("an empty name: the decoder accepted it")
	}
}
