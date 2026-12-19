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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	goahttp "goa.design/goa/v3/http"
)

// TestRedditEntityIDPattern_MatchesPlatformValidator routes toggle-reddit-ad-group-status and
// toggle-reddit-ad-status through the real generated muxer and decoders and asserts the design's
// id Pattern + MaxLength accept exactly the ids reddit.ValidateEntityID accepts — the rule the
// dispatcher repeats before an id is interpolated into a Reddit path (cs#900).
func TestRedditEntityIDPattern_MatchesPlatformValidator(t *testing.T) {
	const uuid = "6f9619ff-8b86-d011-b42d-00c04fc964ff"
	type route struct {
		segment string
		mount   func(goahttp.Muxer) func(*http.Request) error
	}
	routes := []route{
		{"reddit-ad-groups", func(mux goahttp.Muxer) func(*http.Request) error {
			decode := briefsrv.DecodeToggleRedditAdGroupStatusRequest(mux, goahttp.RequestDecoder)
			return func(r *http.Request) error { _, err := decode(r); return err }
		}},
		{"reddit-ads", func(mux goahttp.Muxer) func(*http.Request) error {
			decode := briefsrv.DecodeToggleRedditAdStatusRequest(mux, goahttp.RequestDecoder)
			return func(r *http.Request) error { _, err := decode(r); return err }
		}},
	}
	cases := []string{"2054937812345678901", "t5_ag", "a", "a-b", "a.b", " a", "a ", "a%2Fb",
		strings.Repeat("a", 64), strings.Repeat("a", 65)}
	for _, rt := range routes {
		mux := goahttp.NewMuxer()
		decode := rt.mount(mux)
		var routed *http.Request
		handler := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { routed = r })
		if rt.segment == "reddit-ads" {
			briefsrv.MountToggleRedditAdStatusHandler(mux, handler)
		} else {
			briefsrv.MountToggleRedditAdGroupStatusHandler(mux, handler)
		}
		for _, id := range cases {
			if id == "a%2Fb" {
				id = "a/b"
			}
			routed = nil
			path := "/projects/cncf/briefs/" + uuid + "/campaigns/" + uuid + "/" + rt.segment + "/" + url.PathEscape(id) + "/status"
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"status":"PAUSED"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("If-Match", `"1"`)
			mux.ServeHTTP(httptest.NewRecorder(), req)
			if routed == nil {
				// Not routed at all is a refusal too, which only an id the platform refuses may get.
				if reddit.ValidateEntityID(id) == nil {
					t.Errorf("%s id %q: POST %s was not routed", rt.segment, id, path)
				}
				continue
			}
			designOK := decode(routed) == nil
			if platformOK := reddit.ValidateEntityID(id) == nil; designOK != platformOK {
				t.Errorf("%s id %q: design accepts=%v, reddit.ValidateEntityID accepts=%v", rt.segment, id, designOK, platformOK)
			}
		}
	}
}
