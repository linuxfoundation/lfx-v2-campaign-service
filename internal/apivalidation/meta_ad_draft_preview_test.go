// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	briefsrv "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/server"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	goahttp "goa.design/goa/v3/http"
)

// preview-meta-ad-draft (#1185) accepts exactly the buttons the Meta client does. The refusal names
// them all, so a button added there and not in the design fails here.
func TestMetaAdDraftPreviewRequest_MatchesTheRuntimeButtons(t *testing.T) {
	mux := goahttp.NewMuxer()
	decode := briefsrv.DecodePreviewMetaAdDraftRequest(mux, goahttp.RequestDecoder)
	var decodeErr error
	briefsrv.MountPreviewMetaAdDraftHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { _, decodeErr = decode(r) }))
	_, refusal := meta.NormalizeCallToAction("NOPE")
	if refusal == nil {
		t.Fatal("NOPE was accepted")
	}
	_, list, ok := strings.Cut(refusal.Error(), "is not one of ")
	buttons := strings.Split(list, ", ")
	if !ok || len(buttons) < 2 {
		t.Fatalf("refusal = %v, want the list of buttons", refusal)
	}
	for _, button := range append(buttons, "NOPE", "MESSAGE_PAGE") {
		decodeErr = nil
		r := httptest.NewRequest(http.MethodPost, "/projects/cncf/briefs/6f9619ff-8b86-d011-b42d-00c04fc964ff/meta-ad-draft-preview",
			strings.NewReader(`{"primary_text":"a","headline":"b","format":"facebook_feed","call_to_action":"`+button+`"}`))
		r.Header.Set("Content-Type", "application/json")
		mux.ServeHTTP(httptest.NewRecorder(), r)
		if _, err := meta.NormalizeCallToAction(button); (decodeErr == nil) != (err == nil) {
			t.Errorf("%s: design says %v, runtime says %v", button, decodeErr, err)
		}
	}
}
