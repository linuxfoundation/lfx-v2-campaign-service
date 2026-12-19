// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	briefsrv "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/server"
	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	goahttp "goa.design/goa/v3/http"
)

// TestListRedditCampaignEntities_RouteAndWire routes GET .../reddit-entities through the real
// generated muxer, decoder and encoder (cs#911): the path decodes to the campaign triple, the
// ETag the levers take as If-Match travels as the header and not in the body, and the entry
// field names are the ones the UI reads.
func TestListRedditCampaignEntities_RouteAndWire(t *testing.T) {
	const uuid = "6f9619ff-8b86-d011-b42d-00c04fc964ff"
	mux := goahttp.NewMuxer()
	decode := briefsrv.DecodeListRedditCampaignEntitiesRequest(mux, goahttp.RequestDecoder)
	var payload *briefs.ListRedditCampaignEntitiesPayload
	var decodeErr error
	briefsrv.MountListRedditCampaignEntitiesHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		payload, decodeErr = decode(r)
	}))
	mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/projects/cncf/briefs/"+uuid+"/campaigns/"+uuid+"/reddit-entities", nil))
	if decodeErr != nil || payload == nil || payload.ProjectID != "cncf" || payload.BriefID != uuid || payload.CampaignID != uuid {
		t.Fatalf("payload = %+v, err = %v", payload, decodeErr)
	}

	etag, status, paused, kind, state := `"7"`, "PAUSED", true, "ad", "read"
	parent := "ag1"
	res := &briefs.RedditCampaignEntities{CampaignID: uuid, PlatformCampaignID: "t3_c", ReadAt: "2026-12-19T09:30:00Z",
		Entities:    []*briefs.RedditCampaignEntity{{ID: "ad1", Kind: kind, ParentAdGroupID: &parent, ReadState: state, ConfiguredStatus: &status, DeliberatelyPaused: paused}},
		EntityCount: 1, Etag: &etag}
	w := httptest.NewRecorder()
	encode := briefsrv.EncodeListRedditCampaignEntitiesResponse(goahttp.ResponseEncoder)
	if err := encode(context.Background(), w, res); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || w.Header().Get("ETag") != etag {
		t.Fatalf("status %d, ETag %q", w.Code, w.Header().Get("ETag"))
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["etag"]; ok {
		t.Fatalf("the ETag is in the body: %s", w.Body.String())
	}
	for _, k := range []string{"campaign_id", "platform_campaign_id", "read_at", "entities", "entity_count", "truncated"} {
		if _, ok := body[k]; !ok {
			t.Errorf("body lacks %q: %s", k, w.Body.String())
		}
	}
	entry := body["entities"].([]any)[0].(map[string]any)
	for _, k := range []string{"id", "kind", "parent_ad_group_id", "read_state", "configured_status", "deliberately_paused"} {
		if _, ok := entry[k]; !ok {
			t.Errorf("entry lacks %q: %v", k, entry)
		}
	}
}
