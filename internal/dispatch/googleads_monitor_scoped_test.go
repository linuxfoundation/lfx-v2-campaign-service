// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
)

// The project-scoped Google monitor reads only the recorded campaigns, and one that has not served
// (PAUSED since create) comes back as a zero-metric row rather than not at all (#744).
func TestGoogleAds_ReadAccountMonitorIn_ReturnsUnservedRecordedCampaign(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`)
	}))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "segments.date") {
			_, _ = io.WriteString(w, `{"results":[]}`)
			return
		}
		_, _ = io.WriteString(w, `{"results":[{"customer":{"currencyCode":"USD"},
			"campaign":{"id":"24624422089","name":"Events | KubeCon","status":"PAUSED","advertisingChannelType":"SEARCH"},
			"campaignBudget":{"amountMicros":"59880000"}}]}`)
	}))
	t.Cleanup(apiSrv.Close)
	d := NewGoogleAdsDispatcher(
		fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{},
		googleads.WithTokenURL(tokenSrv.URL), googleads.WithBaseURL(apiSrv.URL),
	)

	read, err := d.ReadAccountMonitorIn(context.Background(), "cncf", model.ProviderGoogleAds, "1234567890", 30,
		map[string]bool{"24624422089": true})
	if err != nil {
		t.Fatalf("ReadAccountMonitorIn: %v", err)
	}
	if len(read.Rows) != 1 {
		t.Fatalf("rows = %+v, want the one recorded campaign", read.Rows)
	}
	// #789: the scoped read reports its window too, so pacing reads the days it covered.
	if read.Window == nil || int(read.Window.End.Sub(read.Window.Start).Hours()/24)+1 != 30 {
		t.Fatalf("window = %+v, want the 30-day window the read covered", read.Window)
	}
	row := read.Rows[0]
	if row.PlatformCampaignID != "24624422089" || row.Status != "PAUSED" || row.Impressions != 0 || row.Spend != 0 || row.FetchFailed {
		t.Errorf("row = %+v, want campaign 24624422089, PAUSED, with zero metrics", row)
	}
	if row.CampaignURL == "" || read.Currency != "USD" {
		t.Errorf("read = %+v, want a campaign URL and the USD currency", read)
	}
}

// A nil scope reads none, as the interface says, rather than every campaign on the customer.
func TestGoogleAds_ReadAccountMonitorIn_NilScopeReadsNone(t *testing.T) {
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{},
		googleads.WithTokenURL("http://127.0.0.1:1"), googleads.WithBaseURL("http://127.0.0.1:1"))
	read, err := d.ReadAccountMonitorIn(context.Background(), "cncf", model.ProviderGoogleAds, "1234567890", 30, nil)
	if err != nil {
		t.Fatalf("ReadAccountMonitorIn: %v", err)
	}
	if read == nil || read.Rows == nil || len(read.Rows) != 0 {
		t.Errorf("read = %+v, want an empty non-nil read", read)
	}
}
