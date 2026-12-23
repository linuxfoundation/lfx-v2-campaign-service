// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	connserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_connections/server"
	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/middleware"
	goahttp "goa.design/goa/v3/http"
)

// The estimate's body goes through the decoder the server mounts (#1128): metaConfig arrives whole, and
// a key that would silently widen the estimate is refused.
func TestMetaAudienceEstimateDecoder(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		ok         bool
	}{
		{"the create's metaConfig", `{"metaConfig":{"geoTargets":["US"],"targeting":{"ageMin":25}}}`, true},
		{"targeting beside metaConfig", `{"metaConfig":{},"targeting":{"ageMin":25}}`, false},
		{"repeated metaConfig", `{"metaConfig":{"geoTargets":["US"]},"MetaConfig":{}}`, false},
		{"repeated key inside", `{"metaConfig":{"targeting":{"ageMin":25,"ageMin":18}}}`, false},
		{"no metaConfig", `{}`, false},
		{"two values", `{"metaConfig":{}}{}`, false},
	} {
		mux := goahttp.NewMuxer()
		decode := connserver.DecodeEstimateMetaAdsAudienceRequest(mux, middleware.ConnectionRequestDecoder)
		var p *conn.EstimateMetaAdsAudiencePayload
		var err error
		routed := false
		connserver.MountEstimateMetaAdsAudienceHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			routed = true
			p, err = decode(r)
		}))
		req := httptest.NewRequest(http.MethodPost, "/projects/cncf/meta-ads/audience-estimate", strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		mux.ServeHTTP(httptest.NewRecorder(), req)
		if !routed || (err == nil) != tc.ok {
			t.Errorf("%s: routed=%v err=%v, want accepted=%v", tc.name, routed, err, tc.ok)
			continue
		}
		if tc.ok {
			if m, _ := p.MetaConfig.(map[string]any); p.ProjectID != "cncf" || len(m) != 2 {
				t.Errorf("%s: payload = %+v", tc.name, p)
			}
		}
	}
}
