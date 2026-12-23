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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	goahttp "goa.design/goa/v3/http"
)

// TestLinkedInCreativeIDPattern_MatchesPlatformValidator routes toggle-linkedin-creative-status
// through the real generated muxer and decoder and asserts the design's creative_id Pattern +
// MaxLength accept exactly the ids linkedin.ValidateCreativeID accepts — the rule the dispatcher
// repeats before an id is interpolated into a LinkedIn path (cs#982). A regexp cannot state int64's
// bound, so the design may accept a 19-digit id the platform refuses; the dispatcher's check is the
// one that holds, and that one direction is allowed.
func TestLinkedInCreativeIDPattern_MatchesPlatformValidator(t *testing.T) {
	const uuid = "6f9619ff-8b86-d011-b42d-00c04fc964ff"
	mux := goahttp.NewMuxer()
	decode := briefsrv.DecodeToggleLinkedinCreativeStatusRequest(mux, goahttp.RequestDecoder)
	var routed *http.Request
	briefsrv.MountToggleLinkedinCreativeStatusHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { routed = r }))
	cases := []string{"412345678", "1", "0", "0412", "-1", "1a", " 1", "1 ", "a/b",
		"9223372036854775807", "9223372036854775808", strings.Repeat("1", 20)}
	for _, id := range cases {
		routed = nil
		path := "/projects/cncf/briefs/" + uuid + "/campaigns/" + uuid + "/linkedin-creatives/" + url.PathEscape(id) + "/status"
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"status":"PAUSED"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("If-Match", `"1"`)
		mux.ServeHTTP(httptest.NewRecorder(), req)
		platformOK := linkedin.ValidateCreativeID(id) == nil
		if routed == nil {
			if platformOK {
				t.Errorf("creative id %q: POST %s was not routed", id, path)
			}
			continue
		}
		_, derr := decode(routed)
		designOK := derr == nil
		if platformOK && !designOK {
			t.Errorf("creative id %q: the platform accepts it but the design refuses it", id)
		}
		if designOK && !platformOK && id != "9223372036854775808" {
			t.Errorf("creative id %q: the design accepts it but linkedin.ValidateCreativeID refuses it", id)
		}
	}
}
