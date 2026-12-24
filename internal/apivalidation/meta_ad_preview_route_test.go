// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	briefsrv "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/server"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	goahttp "goa.design/goa/v3/http"
)

// TestMetaAdPreviewRequest_MatchesTheRuntimeRules routes get-meta-ad-preview (#1132) through the real
// generated muxer and decoder: ad_set_id, ad_id and format are accepted exactly when the runtime
// accepts them.
func TestMetaAdPreviewRequest_MatchesTheRuntimeRules(t *testing.T) {
	mux := goahttp.NewMuxer()
	decode := briefsrv.DecodeGetMetaAdPreviewRequest(mux, goahttp.RequestDecoder)
	var routed *http.Request
	briefsrv.MountGetMetaAdPreviewHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { routed = r }))
	const brief = "6f9619ff-8b86-d011-b42d-00c04fc964ff"
	check := func(adSet, ad, query string, want bool) {
		t.Helper()
		routed = nil
		path := "/projects/cncf/briefs/" + brief + "/campaigns/" + brief + "/meta-ad-sets/" + url.PathEscape(adSet) + "/ads/" + url.PathEscape(ad) + "/preview" + query
		mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
		if routed == nil {
			t.Fatalf("GET %s was not routed", path)
		}
		if _, err := decode(routed); (err == nil) != want {
			t.Errorf("GET %s: design accepts=%v (%v), runtime accepts=%v", path, err == nil, err, want)
		}
	}
	for _, id := range []string{"120210000000000888", "1", "0", "01", "12a", " 1", "act_1", "-1", strings.Repeat("9", 32), strings.Repeat("9", 33)} {
		check(id, "901", "?format=facebook_feed", meta.ValidateAdSetID(id) == nil)
		check("888", id, "?format=facebook_feed", meta.ValidateAdID(id) == nil)
	}
	for _, f := range append(model.MetaAdPreviewFormats(), "", "INSTAGRAM_STORY", "Facebook_Feed", "audience_network") {
		check("888", "901", "?format="+f, model.IsMetaAdPreviewFormat(f))
	}
	check("888", "901", "", false)
}
