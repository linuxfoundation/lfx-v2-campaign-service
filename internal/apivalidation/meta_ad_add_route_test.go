// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	briefsrv "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/server"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	goahttp "goa.design/goa/v3/http"
)

// TestAddMetaAdRoute_ReplacesAdIDMatchesPlatformValidator routes add-meta-ad (#1105) through the real
// generated muxer and decoder: its replaces_ad_id Pattern + MaxLength must accept exactly the ids
// meta.ValidateAdID accepts, since the id is interpolated into a Graph path.
func TestAddMetaAdRoute_ReplacesAdIDMatchesPlatformValidator(t *testing.T) {
	mux := goahttp.NewMuxer()
	decode := briefsrv.DecodeAddMetaAdRequest(mux, goahttp.RequestDecoder)
	var routed *http.Request
	briefsrv.MountAddMetaAdHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { routed = r }))
	const brief = "6f9619ff-8b86-d011-b42d-00c04fc964ff"
	for _, id := range []string{"120210000000000999", "1", "0", "01", "12a", " 1", "../1", "", strings.Repeat("9", 32), strings.Repeat("9", 33)} {
		body, err := json.Marshal(map[string]any{"primary_text": "Join", "headline": "Register", "activate": true, "replaces_ad_id": id})
		if err != nil {
			t.Fatal(err)
		}
		routed = nil
		req := httptest.NewRequest(http.MethodPost, "/projects/cncf/briefs/"+brief+"/campaigns/"+brief+"/meta-ads", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("If-Match", `"1"`)
		mux.ServeHTTP(httptest.NewRecorder(), req)
		if routed == nil {
			t.Fatalf("id %q: the request was not routed", id)
		}
		_, derr := decode(routed)
		if designOK, platformOK := derr == nil, meta.ValidateAdID(id) == nil; designOK != platformOK {
			t.Errorf("id %q: design accepts=%v (%v), meta.ValidateAdID accepts=%v", id, designOK, derr, platformOK)
		}
	}
}
