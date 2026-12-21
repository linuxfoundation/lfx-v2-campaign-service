// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	exploresvcsvr "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_audience_builder/server"
	audiencesvcsvr "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_audiences/server"
	briefsvcsvr "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/server"
	connsvcsvr "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_connections/server"
	svcsvr "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_svc/server"
	exploresvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audience_builder"
	audiencesvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audiences"
	briefsvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	connsvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	svc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_svc"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"

	goahttp "goa.design/goa/v3/http"
	goa "goa.design/goa/v3/pkg"
)

// failingEndpoint is an endpoint that returns err without running a service method, so a
// test can put any named error a design declares in front of the generated encoder.
func failingEndpoint(err error) goa.Endpoint {
	return func(context.Context, any) (any, error) { return nil, err }
}

// TestNamedErrorBodies_AreTheGeneratedBodies drives named service errors — the ones a design
// declares with their own code/message (and, for conflicts, reason) fields — through the REAL
// mux and asserts the response is byte for byte what the generated encoder writes with a nil
// formatter: the generated New<Method><Error>ResponseBody, encoded by goahttp.ResponseEncoder.
// The generated Encode<Method>Error functions hand a named error to the server's formatter
// INSTEAD of building that body whenever the formatter is non-nil, and the named error types'
// Error() returns "" — so a formatter on the generated servers turns every one of these into a
// generic {name,id,message,...} body with an empty message and no reason. This fails whenever
// buildMux builds a generated server with a non-nil formatter.
func TestNamedErrorBodies_AreTheGeneratedBodies(t *testing.T) {
	reason := "campaign_already_adopted"
	adoptConflict := &briefsvc.ConflictError{Code: "409", Message: "campaign 123 is already adopted by another brief", Reason: &reason}
	monitorConflict := &connsvc.AccountMonitorConflictError{Code: "409", Message: "too many active campaigns for one report", Reason: "account_too_many_active_campaigns"}
	badRequest := &connsvc.BadRequestError{Code: "400", Message: "platform_campaign_id must be the numeric Microsoft Ads campaign id"}
	connUnavailable := &connsvc.ConnServiceUnavailableError{Code: "503", Message: "connection store is not configured"}
	notFound := &audiencesvc.NotFoundError{Code: "404", Message: "audience not found"}
	readyUnavailable := &svc.ServiceUnavailableError{Code: "503", Message: "database is not reachable"}
	// ComposePartial carries the reconciliation fields a caller needs NOT to retry a compose that
	// already created platform state: the list that exists, and the deterministic names to search.
	suppressionName := "LFX suppression cncf 2026-q4"
	composeSize := int64(42)
	composePartial := &exploresvc.AudienceComposePartialError{
		Code: "500", Message: "compose failed after creating the suppression list; do not retry",
		Suppression:     &exploresvc.AudienceComposedList{ListID: "1001", Name: "LFX suppression", HubspotURL: "https://app.hubspot.com/contacts/1/objectLists/1001", Size: &composeSize},
		SuppressionName: &suppressionName,
	}

	// An X-Sync write that committed names the resource, and its version unless it was deleted.
	syncVersion := int64(4)
	indexPending := &briefsvc.IndexPendingError{Code: "504", Message: "saved, but the search index did not confirm the update within 10s; it will appear shortly", ID: "6f1c1c1e-3c55-4a8e-9a43-2f1d0f8b7a10", Version: &syncVersion}
	indexRejected := &briefsvc.IndexRejectedError{Code: "502", Message: "saved, but the search index rejected the update: ERROR: rejected: index: missing object_id; it will not be retried", ID: "1d2e3f40-5a6b-4c7d-8e9f-0a1b2c3d4e5f"}

	connEndpoints := connsvc.NewEndpoints(service.NewConnectionService(nil, nil))
	connEndpoints.ResolveMicrosoftAdsCampaign = failingEndpoint(badRequest)
	connEndpoints.MonitorTwitterAdsAccount = failingEndpoint(monitorConflict)
	connEndpoints.GetMicrosoftAds = failingEndpoint(connUnavailable)
	briefEndpoints := briefsvc.NewEndpoints(service.NewBriefService(nil, nil, nil, nil))
	briefEndpoints.AdoptCampaign = failingEndpoint(adoptConflict)
	briefEndpoints.ApproveBrief = failingEndpoint(indexPending)
	briefEndpoints.DeleteCampaign = failingEndpoint(indexRejected)
	// change-google-shared-negative-lists (G29, #955) refuses a caller without global_marketing_ops
	// with briefs.ForbiddenError, which must reach the wire as the declared 403, not a 500.
	sharedNegativesForbidden := &briefsvc.ForbiddenError{Code: "403", Message: "global_marketing_ops is required to change shared negative keyword lists"}
	briefEndpoints.ChangeGoogleSharedNegativeLists = failingEndpoint(sharedNegativesForbidden)
	audienceEndpoints := audiencesvc.NewEndpoints(service.NewAudienceService(nil))
	audienceEndpoints.GetAudience = failingEndpoint(notFound)
	campaignEndpoints := svc.NewEndpoints(service.NewCampaignService(nil))
	campaignEndpoints.Readyz = failingEndpoint(readyUnavailable)
	exploreEndpoints := exploresvc.NewEndpoints(service.NewAudienceExploreService(nil))
	exploreEndpoints.ComposeAudienceMaster = failingEndpoint(composePartial)

	mux, err := buildMux(context.Background(), &config.Config{},
		campaignEndpoints, connEndpoints, briefEndpoints, audienceEndpoints,
		exploreEndpoints,
		nil, nil)
	if err != nil {
		t.Fatalf("buildMux: %v", err)
	}

	const (
		briefID    = "6f1c1c1e-3c55-4a8e-9a43-2f1d0f8b7a10"
		audienceID = "0b7e5f0e-8a7d-4a51-9a3e-5c2f3b1d9e21"
	)
	cases := []struct {
		name, method, target, body string
		wantStatus                 int
		wantGoaError               string
		wantBody                   any
	}{
		{"connections bad request", http.MethodGet, "/projects/cncf/microsoft-ads/campaign-ref?platform_campaign_id=123", "",
			http.StatusBadRequest, "BadRequest", connsvcsvr.NewResolveMicrosoftAdsCampaignBadRequestResponseBody(badRequest)},
		{"connections account-monitor conflict reason", http.MethodGet, "/projects/cncf/connection-twitter-ads/account-monitor?account_id=abc123&days=30", "",
			http.StatusConflict, "Conflict", connsvcsvr.NewMonitorTwitterAdsAccountConflictResponseBody(monitorConflict)},
		{"briefs adopt conflict reason", http.MethodPost, "/projects/cncf/briefs/" + briefID + "/campaigns/adopt", `{"platform":"microsoft_ads","platform_campaign_id":"123"}`,
			http.StatusConflict, "Conflict", briefsvcsvr.NewAdoptCampaignConflictResponseBody(adoptConflict)},
		{"briefs x-sync index pending", http.MethodPost, "/projects/cncf/briefs/" + briefID + "/approve", "",
			http.StatusGatewayTimeout, "IndexPending", briefsvcsvr.NewApproveBriefIndexPendingResponseBody(indexPending)},
		{"briefs x-sync index rejected", http.MethodDelete, "/projects/cncf/briefs/" + briefID + "/campaigns/" + audienceID, "",
			http.StatusBadGateway, "IndexRejected", briefsvcsvr.NewDeleteCampaignIndexRejectedResponseBody(indexRejected)},
		{"briefs shared negative lists forbidden", http.MethodPost, "/projects/cncf/briefs/" + briefID + "/campaigns/" + audienceID + "/shared-negative-lists", `{"attach":["customers/8666746580/sharedSets/11223344"]}`,
			http.StatusForbidden, "Forbidden", briefsvcsvr.NewChangeGoogleSharedNegativeListsForbiddenResponseBody(sharedNegativesForbidden)},
		{"audiences not found", http.MethodGet, "/projects/cncf/briefs/" + briefID + "/audiences/" + audienceID, "",
			http.StatusNotFound, "NotFound", audiencesvcsvr.NewGetAudienceNotFoundResponseBody(notFound)},
		{"campaign svc service unavailable", http.MethodGet, "/readyz", "",
			http.StatusServiceUnavailable, "ServiceUnavailable", svcsvr.NewReadyzServiceUnavailableResponseBody(readyUnavailable)},
		{"connections service unavailable", http.MethodGet, "/projects/cncf/connection-microsoft-ads", "",
			http.StatusServiceUnavailable, "ServiceUnavailable", connsvcsvr.NewGetMicrosoftAdsServiceUnavailableResponseBody(connUnavailable)},
		{"audience builder compose partial reconciliation fields", http.MethodPost, "/projects/cncf/audience-builder/compose-master", `{"compose":{"list_ids":["11"]}}`,
			http.StatusInternalServerError, "ComposePartial", exploresvcsvr.NewComposeAudienceMasterComposePartialResponseBody(composePartial)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.target, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer test-token")
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if got := rec.Header().Get("goa-error"); got != tc.wantGoaError {
				t.Errorf("goa-error header = %q, want %q", got, tc.wantGoaError)
			}
			want := httptest.NewRecorder()
			if err := goahttp.ResponseEncoder(context.Background(), want).Encode(tc.wantBody); err != nil {
				t.Fatalf("encode expected body: %v", err)
			}
			if rec.Body.String() != want.Body.String() {
				t.Errorf("body is not the generated named-error body\n got: %s\nwant: %s", rec.Body.String(), want.Body.String())
			}
		})
	}
}

// The X-Sync header reaches the payload through the real mux, absent means false, and a value
// that is not a boolean is refused before the write runs.
func TestXSyncHeader_IsDecodedAndValidated(t *testing.T) {
	var got []bool
	briefEndpoints := briefsvc.NewEndpoints(service.NewBriefService(nil, nil, nil, nil))
	briefEndpoints.ApproveBrief = func(_ context.Context, req any) (any, error) {
		got = append(got, req.(*briefsvc.ApproveBriefPayload).XSync)
		return nil, &briefsvc.IndexPendingError{Code: "504", Message: "m", ID: "b1"}
	}
	mux, err := buildMux(context.Background(), &config.Config{},
		svc.NewEndpoints(service.NewCampaignService(nil)), connsvc.NewEndpoints(service.NewConnectionService(nil, nil)),
		briefEndpoints, audiencesvc.NewEndpoints(service.NewAudienceService(nil)),
		exploresvc.NewEndpoints(service.NewAudienceExploreService(nil)), nil, nil)
	if err != nil {
		t.Fatalf("buildMux: %v", err)
	}
	approve := func(header string) int {
		req := httptest.NewRequest(http.MethodPost, "/projects/cncf/briefs/6f1c1c1e-3c55-4a8e-9a43-2f1d0f8b7a10/approve", nil)
		req.Header.Set("Authorization", "Bearer test-token")
		if header != "" {
			req.Header.Set("X-Sync", header)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code
	}

	for _, h := range []string{"true", "false", ""} {
		if code := approve(h); code != http.StatusGatewayTimeout {
			t.Fatalf("X-Sync %q: status %d, want the endpoint's 504", h, code)
		}
	}
	if want := []bool{true, false, false}; len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Errorf("decoded XSync = %v, want %v", got, want)
	}
	if code := approve("maybe"); code != http.StatusBadRequest {
		t.Errorf("X-Sync maybe: status %d, want 400", code)
	}
	if len(got) != 3 {
		t.Errorf("an invalid header must not reach the endpoint, got %v", got)
	}
}

// The X-Sync bodies carry the resource id, and the version only when the write left one, so a
// caller can tell a committed write from a failed one without reading the message.
func TestNamedErrorBodies_IndexWaitBodiesNameTheResource(t *testing.T) {
	version := int64(4)
	rec := httptest.NewRecorder()
	if err := goahttp.ResponseEncoder(context.Background(), rec).Encode(
		briefsvcsvr.NewApproveBriefIndexPendingResponseBody(&briefsvc.IndexPendingError{Code: "504", Message: "m", ID: "b1", Version: &version})); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.TrimSpace(rec.Body.String()), `{"code":"504","message":"m","id":"b1","version":4}`; got != want {
		t.Errorf("pending body = %s, want %s", got, want)
	}
	rec = httptest.NewRecorder()
	if err := goahttp.ResponseEncoder(context.Background(), rec).Encode(
		briefsvcsvr.NewDeleteCampaignIndexRejectedResponseBody(&briefsvc.IndexRejectedError{Code: "502", Message: "m", ID: "c1"})); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.TrimSpace(rec.Body.String()), `{"code":"502","message":"m","id":"c1"}`; got != want {
		t.Errorf("rejected body = %s, want %s", got, want)
	}
}
