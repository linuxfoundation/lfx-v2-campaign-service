// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	exploresvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audience_builder"
	audiencesvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audiences"
	briefsvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	connsvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	svc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_svc"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/membudget"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/middleware"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

const createCampaignsRoute = "/projects/cncf/briefs/6ba7b810-9dad-11d1-80b4-00c04fd430c8/campaigns"

// repeatedLocationFacet is the create-campaigns body of cs#850: one linkedInConfig declaring
// locationFacet twice, which encoding/json resolves to the last value.
const repeatedLocationFacet = `{"input":{"platforms":["linkedin-ads"],"config":{"linkedInConfig":{"locationFacet":"profileLocations","locationFacet":"locations"}}}}`

// duplicateKeyChain is realChain with create-campaigns replaced by a recorder of the payloads it
// is handed, so a test can tell "refused before the service" from "reached the service".
func duplicateKeyChain(t *testing.T) (http.Handler, *[]*briefsvc.CreateCampaignsPayload) {
	t.Helper()
	briefEndpoints := briefsvc.NewEndpoints(service.NewBriefService(nil, nil, nil, nil))
	var got []*briefsvc.CreateCampaignsPayload
	briefEndpoints.CreateCampaigns = func(ctx context.Context, req any) (any, error) {
		// Stands in for JWTAuth, which notes the verified principal's kind the same way (service.authenticate).
		middleware.NotePrincipalKind(ctx, "jdoe")
		got = append(got, req.(*briefsvc.CreateCampaignsPayload))
		return &briefsvc.JobCreateResponse{JobID: "j", Status: "queued"}, nil
	}
	mux, err := buildMux(context.Background(), &config.Config{},
		svc.NewEndpoints(service.NewCampaignService(nil)),
		connsvc.NewEndpoints(service.NewConnectionService(nil, nil)),
		briefEndpoints,
		audiencesvc.NewEndpoints(service.NewAudienceService(nil)),
		exploresvc.NewEndpoints(service.NewAudienceExploreService(nil)), nil, nil)
	if err != nil {
		t.Fatalf("buildMux: %v", err)
	}
	return buildHandler(mux, &config.Config{}, middleware.NewInflightTracker(), membudget.New(constants.UploadMemoryBudgetFallbackBytes)), &got
}

// captureWarnings routes the default logger into a buffer for the test and returns each record.
func captureWarnings(t *testing.T) func() []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return func() []map[string]any {
		var out []map[string]any
		for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
			if len(line) == 0 {
				continue
			}
			var rec map[string]any
			if err := json.Unmarshal(line, &rec); err != nil {
				t.Fatalf("log line %q: %v", line, err)
			}
			out = append(out, rec)
		}
		return out
	}
}

func duplicateKeyRecords(recs []map[string]any) []map[string]any {
	var out []map[string]any
	for _, r := range recs {
		if r["msg"] == "request body repeats a JSON key; the decoder keeps the last value" {
			out = append(out, r)
		}
	}
	return out
}

func postJSON(h http.Handler, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestCreateCampaigns_RepeatedKeyIsLoggedAndDecodedAsBefore pins phase 1 with the flag off: the
// body reaches the service exactly as today (the last locationFacet), and one warning names the
// route and the key path but no value.
func TestCreateCampaigns_RepeatedKeyIsLoggedAndDecodedAsBefore(t *testing.T) {
	t.Setenv(constants.EnvStrictJSONDuplicateKeysEnabled, "false")
	logs := captureWarnings(t)
	h, got := duplicateKeyChain(t)

	rec := postJSON(h, createCampaignsRoute, repeatedLocationFacet)
	if rec.Code >= 400 {
		t.Fatalf("status = %d, want the request served as before; body %s", rec.Code, rec.Body)
	}
	if len(*got) != 1 {
		t.Fatalf("create-campaigns ran %d times, want 1", len(*got))
	}
	cfg, _ := (*got)[0].Input.Config.(map[string]any)
	li, _ := cfg["linkedInConfig"].(map[string]any)
	if li["locationFacet"] != "locations" {
		t.Errorf("locationFacet = %v, want the last value as encoding/json decodes it", li["locationFacet"])
	}

	recs := duplicateKeyRecords(logs())
	if len(recs) != 1 {
		t.Fatalf("got %d duplicate-key warnings, want 1: %v", len(recs), logs())
	}
	w := recs[0]
	if w["route"] != "POST /projects/{project_id}/briefs/{brief_id}/campaigns" {
		t.Errorf("route = %v", w["route"])
	}
	paths, _ := w["duplicate_key_paths"].([]any)
	if len(paths) != 1 || paths[0] != "input.config.linkedInConfig.locationFacet" {
		t.Errorf("duplicate_key_paths = %v", w["duplicate_key_paths"])
	}
	if w["refused"] != false {
		t.Errorf("refused = %v, want false", w["refused"])
	}
	// Only DuplicateKeyReport (the servers' Use) logs after the endpoint, so only it can carry the kind.
	if w["principal_kind"] != "user" {
		t.Errorf("principal_kind = %v, want the one noted after the decode", w["principal_kind"])
	}
	line, _ := json.Marshal(w)
	if bytes.Contains(line, []byte("profileLocations")) || bytes.Contains(line, []byte(`"locations"`)) || bytes.Contains(line, []byte("jdoe")) {
		t.Errorf("the warning carries a value or the principal: %s", line)
	}
}

// TestCreateCampaigns_RepeatedKeyRefusedWhenStrict is the issue's acceptance test with the flag
// on: a 400 naming the repeated key's path, and the service is never called, so no job exists.
func TestCreateCampaigns_RepeatedKeyRefusedWhenStrict(t *testing.T) {
	t.Setenv(constants.EnvStrictJSONDuplicateKeysEnabled, "true")
	logs := captureWarnings(t)
	h, got := duplicateKeyChain(t)

	rec := postJSON(h, createCampaignsRoute, repeatedLocationFacet)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `input.config.linkedInConfig.locationFacet`) {
		t.Errorf("400 does not name the repeated key path: %s", rec.Body)
	}
	if strings.Contains(rec.Body.String(), "profileLocations") {
		t.Errorf("400 carries a value: %s", rec.Body)
	}
	if len(*got) != 0 {
		t.Fatalf("create-campaigns ran %d times; a refused body must create no job", len(*got))
	}
	recs := duplicateKeyRecords(logs())
	if len(recs) != 1 || recs[0]["refused"] != true {
		t.Fatalf("want one refused warning, got %v", recs)
	}
}

// TestCreateCampaigns_NoRepeatUnchanged: a body without a repeated key is served as before and
// logs nothing, with the flag on.
func TestCreateCampaigns_NoRepeatUnchanged(t *testing.T) {
	t.Setenv(constants.EnvStrictJSONDuplicateKeysEnabled, "true")
	logs := captureWarnings(t)
	h, got := duplicateKeyChain(t)

	rec := postJSON(h, createCampaignsRoute, `{"input":{"platforms":["linkedin-ads"],"config":{"linkedInConfig":{"locationFacet":"locations"},"metaConfig":{"locationFacet":"x"}}}}`)
	if rec.Code >= 400 || len(*got) != 1 {
		t.Fatalf("status = %d, calls = %d; want served once", rec.Code, len(*got))
	}
	if recs := duplicateKeyRecords(logs()); len(recs) != 0 {
		t.Errorf("a body with no repeated key logged %v", recs)
	}
}

// TestDuplicateKeyDecoder_WiredOnAudienceAndExploreServers: the audiences and audience-builder
// servers decode with the same check (each refuses a repeat with the flag on).
func TestDuplicateKeyDecoder_WiredOnAudienceAndExploreServers(t *testing.T) {
	t.Setenv(constants.EnvStrictJSONDuplicateKeysEnabled, "true")
	captureWarnings(t)
	h, _ := duplicateKeyChain(t)
	for _, path := range []string{
		"/projects/cncf/briefs/6ba7b810-9dad-11d1-80b4-00c04fd430c8/audiences",
		"/projects/cncf/audience-builder/discover",
	} {
		rec := postJSON(h, path, `{"name":"a","name":"b"}`)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "more than once") {
			t.Errorf("POST %s: status %d body %s, want the repeated-key 400", path, rec.Code, rec.Body)
		}
	}
}

// TestCreateCampaigns_TrailingByteDoesNotHideARepeat: a byte after the value, which the decode
// ignores, neither hides the repeat (flag on: still the 400) nor changes the answer (flag off:
// served, and logged).
func TestCreateCampaigns_TrailingByteDoesNotHideARepeat(t *testing.T) {
	for _, strict := range []string{"true", "false"} {
		t.Run("strict="+strict, func(t *testing.T) {
			t.Setenv(constants.EnvStrictJSONDuplicateKeysEnabled, strict)
			logs := captureWarnings(t)
			h, got := duplicateKeyChain(t)
			rec := postJSON(h, createCampaignsRoute, repeatedLocationFacet+"!")
			if strict == "true" && (rec.Code != http.StatusBadRequest || len(*got) != 0) {
				t.Fatalf("status %d, calls %d; want the repeated-key 400 and no job", rec.Code, len(*got))
			}
			if strict == "false" && (rec.Code >= 400 || len(*got) != 1) {
				t.Fatalf("status %d, calls %d; want served as before", rec.Code, len(*got))
			}
			if recs := duplicateKeyRecords(logs()); len(recs) != 1 {
				t.Errorf("got %d warnings, want 1", len(recs))
			}
		})
	}
}
