// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	briefsrv "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/server"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	goahttp "goa.design/goa/v3/http"
)

// TestUploadCreativeAssetRole_DecoderMatchesTheModel routes upload-creative-asset through the
// real generated muxer and decoder and asserts the design's role Enum accepts exactly the values
// model.IsCreativeAssetRole accepts, plus an absent role (#716). The table's CHECK (000063) is the
// same allow-list, so a value the decoder admits and the model refuses would reach the database.
func TestUploadCreativeAssetRole_DecoderMatchesTheModel(t *testing.T) {
	mux := goahttp.NewMuxer()
	decode := briefsrv.DecodeUploadCreativeAssetRequest(mux, goahttp.RequestDecoder)
	var routed *http.Request
	briefsrv.MountUploadCreativeAssetHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { routed = r }))
	const brief = "6f9619ff-8b86-d011-b42d-00c04fc964ff"

	for _, tc := range []struct {
		name  string
		field string
		ok    bool
	}{
		{"absent", ``, true},
		{"logo", `,"role":"logo"`, model.IsCreativeAssetRole("logo")},
		{"image", `,"role":"image"`, model.IsCreativeAssetRole("image")},
		{"wrong case", `,"role":"Logo"`, model.IsCreativeAssetRole("Logo")},
		{"unknown", `,"role":"banner"`, model.IsCreativeAssetRole("banner")},
		{"empty", `,"role":""`, model.IsCreativeAssetRole("")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routed = nil
			body := `{"content_type":"image/png","bytes":"iVBORw0KGgo="` + tc.field + `}`
			req := httptest.NewRequest(http.MethodPost, "/projects/cncf/briefs/"+brief+"/creative-assets", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			mux.ServeHTTP(httptest.NewRecorder(), req)
			if routed == nil {
				t.Fatal("upload was not routed")
			}
			_, err := decode(routed)
			if (err == nil) != tc.ok {
				t.Errorf("decoder accepts=%v (%v), want %v", err == nil, err, tc.ok)
			}
		})
	}
}
