// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// #1009: a custom window is read as given, with the rows' currency and the recorded event's
// conversions; a trailing window covers its days ending today (UTC).
func TestMeta_ReadDailyPerformance_ReadsTheCampaignsDays(t *testing.T) {
	t.Setenv(constants.EnvMetaConversionsMetricsEnabled, "true")
	row := adSetRow()
	row.Result = json.RawMessage(`{"AccountID":"act_777","CampaignID":"555","AdSetID":"888","ConversionEvent":"LEAD"}`)
	d, api := adSetDispatcher(t, map[string]settingsRoute{"GET /555/insights": {status: 200, body: `{"data":[` +
		`{"campaign_id":"555","account_id":"777","date_start":"2026-06-02","date_stop":"2026-06-02","account_currency":"EUR","impressions":"400","clicks":"8","spend":"9.50","actions":[{"action_type":"offsite_conversion.fb_pixel_lead","value":"2"}]}` +
		`],"paging":{}}`}})
	window := model.DateRange(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 6, 14, 0, 0, 0, 0, time.UTC))
	perf, err := d.ReadDailyPerformance(context.Background(), "proj", model.ProviderMetaAds, row, window)
	if err != nil {
		t.Fatalf("ReadDailyPerformance: %v", err)
	}
	if reqs := api.requests(); len(reqs) != 1 || reqs[0].Method != "GET" || reqs[0].Path != "/555/insights" {
		t.Fatalf("requests = %+v, want one insights GET", reqs)
	}
	if perf.CampaignID != "camp-1" || perf.PlatformCampaignID != "555" || perf.Platform != model.ProviderMetaAds || perf.Days != 14 ||
		!perf.WindowStart.Equal(window.Start) || !perf.WindowEnd.Equal(window.End) || perf.Currency != "EUR" {
		t.Errorf("envelope = %+v", perf)
	}
	if len(perf.Daily) != 1 {
		t.Fatalf("daily = %+v, want one day", perf.Daily)
	}
	got := perf.Daily[0]
	if got.Date.Day() != 2 || got.Impressions != 400 || got.Clicks != 8 || !got.SpendMeasured || got.Spend != 9.5 ||
		got.Conversions == nil || *got.Conversions != 2 || got.Leads != nil || got.LeadFormOpens != nil {
		t.Errorf("day = %+v", got)
	}

	d2, _ := adSetDispatcher(t, map[string]settingsRoute{"GET /555/insights": {status: 200, body: `{"data":[]}`}})
	trailing, err := d2.ReadDailyPerformance(context.Background(), "proj", model.ProviderMetaAds, adSetRow(), model.TrailingDays(30))
	if err != nil {
		t.Fatalf("trailing: %v", err)
	}
	now := pinnedSettingsClock().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	if trailing.Days != 30 || !trailing.WindowEnd.Equal(today) || !trailing.WindowStart.Equal(today.AddDate(0, 0, -29)) || trailing.Daily == nil || len(trailing.Daily) != 0 {
		t.Errorf("trailing = %+v, want 30 days ending %s and an empty non-nil list", trailing, today.Format(time.DateOnly))
	}
}

// Provenance is checked before Meta is contacted.
func TestMeta_ReadDailyPerformance_ProvenanceRefusedBeforeAnyRequest(t *testing.T) {
	unrecorded := adSetRow()
	unrecorded.Result = json.RawMessage(`{"CampaignID":"555"}`)
	otherAccount := adSetRow()
	otherAccount.Result = json.RawMessage(strings.Replace(string(otherAccount.Result), "act_777", "act_778", 1))
	badID := adSetRow()
	badID.PlatformCampaignID = "555/x"
	for name, tc := range map[string]struct {
		row  *model.Campaign
		want error
	}{
		"no recorded account": {unrecorded, domain.ErrCampaignProvenanceUnknown},
		"another account":     {otherAccount, domain.ErrCampaignAccountMismatch},
		"unusable stored id":  {badID, domain.ErrCampaignUpstreamIdentityMismatch},
	} {
		d, api := adSetDispatcher(t, nil)
		_, err := d.ReadDailyPerformance(context.Background(), "proj", model.ProviderMetaAds, tc.row, model.TrailingDays(30))
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
		if n := len(api.requests()); n != 0 {
			t.Errorf("%s: %d requests, want none", name, n)
		}
	}
}

// Meta reporting the campaign under another ad account is a 409 whose remedy is re-dispatch.
func TestMeta_ReadDailyPerformance_RefusesACampaignOfAnotherAccount(t *testing.T) {
	d, _ := adSetDispatcher(t, map[string]settingsRoute{"GET /555/insights": {status: 200, body: `{"data":[` +
		`{"campaign_id":"555","account_id":"778","date_start":"2026-06-02","date_stop":"2026-06-02","account_currency":"EUR","impressions":"400","clicks":"8","spend":"9.50"}` +
		`],"paging":{}}`}})
	window := model.DateRange(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 6, 14, 0, 0, 0, 0, time.UTC))
	perf, err := d.ReadDailyPerformance(context.Background(), "proj", model.ProviderMetaAds, adSetRow(), window)
	if !errors.Is(err, domain.ErrCampaignUpstreamIdentityMismatch) || perf != nil {
		t.Fatalf("got %+v, %v; want ErrCampaignUpstreamIdentityMismatch", perf, err)
	}
}
