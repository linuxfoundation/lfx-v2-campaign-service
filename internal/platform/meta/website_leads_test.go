// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// rawPosts answers a create and an Instant Form read, and returns the raw body last POSTed to each
// edge (campaigns, adsets, adcreatives, ads).
func rawPosts(t *testing.T) (*httptest.Server, func() map[string]string) {
	t.Helper()
	var mu sync.Mutex
	bodies := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch {
		case r.URL.Path == "/5550001":
			_, _ = io.WriteString(w, activeFormOfThePage)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
		default:
			mu.Lock()
			bodies[r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]] = string(raw)
			mu.Unlock()
			_, _ = io.WriteString(w, `{"id":"120100000000123"}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() map[string]string {
		mu.Lock()
		defer mu.Unlock()
		return maps.Clone(bodies)
	}
}

// Bodies a create sent before #1134 for metaFieldInput with the leads or conversions objective.
const (
	postTargeting = `"targeting":{"facebook_positions":["feed"],"geo_locations":{"countries":["US"]},"instagram_positions":["stream"],"publisher_platforms":["facebook","instagram"]}}`

	campaignPost = `{"is_adset_budget_sharing_enabled":false,"name":"Events | KubeCon | NA | %s | Intent | Social | tlf | MoFU","objective":"%s","special_ad_categories":[],"status":"PAUSED"}`
	adSetPost    = `{"bid_strategy":"LOWEST_COST_WITHOUT_CAP","billing_event":"IMPRESSIONS","campaign_id":"120100000000123","daily_budget":50000,%s"start_time":"2026-08-01T00:00:00+0000","status":"PAUSED",` + postTargeting

	eventLink = `https://events.example.org/kubecon?utm_campaign=kubecon\u0026utm_content=variant-1\u0026utm_medium=paid-social\u0026utm_source=meta\u0026utm_term=kubecon`
	linkValue = `{"link":"` + eventLink + `"}`
	formValue = `{"lead_gen_form_id":"5550001"}`

	creativePost = `{"name":"KubeCon - Variant 1","object_story_spec":{"link_data":{"call_to_action":{"type":"LEARN_MORE","value":%s},"link":"` + eventLink + `","message":"Join us","name":"KubeCon 2026"},"page_id":"987654321"}}`
	adPost       = `{"adset_id":"120100000000123","creative":{"creative_id":"120100000000123"},"name":"KubeCon - Ad 1","status":"PAUSED"}`
)

// Without a conversion event on leads, every body is byte for byte what it was before #1134: leads
// with and without a pixel, leads with an Instant Form, and conversions with and without an event.
// With one, the campaign is OUTCOME_LEADS and the ad set optimizes for the event on the website.
func TestCreateCampaign_WebsiteLeadsBodies(t *testing.T) {
	const (
		end     = `"end_time":"2026-08-31T23:59:59+0000",`
		traffic = end + `"name":"KubeCon - Leads","optimization_goal":"LINK_CLICKS",`
		sales   = end + `"name":"KubeCon - Conversions","optimization_goal":"OFFSITE_CONVERSIONS","promoted_object":{"custom_event_type":"%s","pixel_id":"4242"},`
		website = `"destination_type":"WEBSITE",` + end + `"name":"KubeCon - Leads","optimization_goal":"OFFSITE_CONVERSIONS","promoted_object":{"custom_event_type":"%s","pixel_id":"4242"},`
	)
	for _, tc := range []struct {
		name, objective, pixel, form, event string
		label, odax, adSet, value, recorded string
	}{
		{"leads", "leads", "", "", "", "Leads", "OUTCOME_TRAFFIC", traffic, linkValue, ""},
		{"leads with a pixel", "leads", "4242", "", "", "Leads", "OUTCOME_TRAFFIC", traffic, linkValue, ""},
		{"leads with a pixel and a blank event", "leads", "4242", "", "  ", "Leads", "OUTCOME_TRAFFIC", traffic, linkValue, ""},
		{"leads with a form", "leads", "4242", "5550001", "", "Leads", "OUTCOME_LEADS",
			`"destination_type":"ON_AD",` + end + `"name":"KubeCon - Leads","optimization_goal":"LEAD_GENERATION","promoted_object":{"page_id":"987654321"},`, formValue, ""},
		{"conversions", "conversions", "4242", "", "", "Conversions", "OUTCOME_SALES", fmt.Sprintf(sales, "PURCHASE"), linkValue, "PURCHASE"},
		{"conversions with an event", "conversions", "4242", "", "LEAD", "Conversions", "OUTCOME_SALES", fmt.Sprintf(sales, "LEAD"), linkValue, "LEAD"},
		{"website leads", " Leads ", " 4242 ", "", " lead ", "Leads", "OUTCOME_LEADS", fmt.Sprintf(website, "LEAD"), linkValue, "LEAD"},
		{"website leads on a registration", "leads", "4242", "", "COMPLETE_REGISTRATION", "Leads", "OUTCOME_LEADS", fmt.Sprintf(website, "COMPLETE_REGISTRATION"), linkValue, "COMPLETE_REGISTRATION"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, sent := rawPosts(t)
			in := metaFieldInput()
			in.Objective, in.PixelID, in.LeadFormID, in.ConversionEvent = tc.objective, tc.pixel, tc.form, tc.event
			res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
			if err != nil || res.ConversionEvent != tc.recorded || res.LeadFormID != tc.form {
				t.Fatalf("CreateCampaign = %+v, %v; want event %q and form %q recorded", res, err, tc.recorded, tc.form)
			}
			got := sent()
			for edge, want := range map[string]string{
				"campaigns":   fmt.Sprintf(campaignPost, tc.label, tc.odax),
				"adsets":      fmt.Sprintf(adSetPost, tc.adSet),
				"adcreatives": fmt.Sprintf(creativePost, tc.value),
				"ads":         adPost,
			} {
				if got[edge] != want {
					t.Errorf("%s body = %s\nwant %s", edge, got[edge], want)
				}
			}
		})
	}
}

// A cost cap is the one bid setting a website leads campaign takes.
func TestCreateCampaign_WebsiteLeadsCostCap(t *testing.T) {
	srv, sent := rawPosts(t)
	in, costCap := metaFieldInput(), 12.5
	in.Objective, in.PixelID, in.ConversionEvent, in.CostCap = "leads", "4242", "LEAD", &costCap
	if _, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	if body := sent()["adsets"]; !strings.Contains(body, `"bid_amount":1250,"bid_strategy":"COST_CAP","billing_event":"IMPRESSIONS"`) {
		t.Errorf("ad set = %s, want a 12.50 cost cap billed on impressions", body)
	}
}

func TestCreateCampaign_WebsiteLeadsRefusalsWriteNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(*CampaignInput)
		want string
	}{
		"no pixel":           {func(in *CampaignInput) { in.PixelID = "  " }, "metaConfig.conversionEvent: needs pixelId on the leads objective"},
		"malformed pixel":    {func(in *CampaignInput) { in.PixelID = "PIX9" }, "metaConfig.pixelId: is not a Meta Pixel id"},
		"an Instant Form":    {func(in *CampaignInput) { in.LeadFormID = "5550001" }, "metaConfig.conversionEvent: cannot be combined with leadFormId"},
		"a purchase":         {func(in *CampaignInput) { in.ConversionEvent = "PURCHASE" }, `metaConfig.conversionEvent: "PURCHASE" is not one of LEAD, COMPLETE_REGISTRATION, SUBMIT_APPLICATION, SUBSCRIBE`},
		"optimization goal":  {func(in *CampaignInput) { in.OptimizationGoal = "LANDING_PAGE_VIEWS" }, "metaConfig.optimizationGoal: applies only to the traffic, awareness and conversions objectives"},
		"attribution window": {func(in *CampaignInput) { in.AttributionSetting = &AttributionSetting{ClickThroughDays: 7} }, "metaConfig.attributionSetting: applies only to the conversions objective"},
		"frequency cap":      {func(in *CampaignInput) { in.FrequencyCap = &FrequencyCap{MaxImpressions: 2, IntervalDays: 7} }, "metaConfig.frequencyCap: applies only to the awareness objective"},
		"manual bid":         {func(in *CampaignInput) { in.BidCap = 1 }, `"leads" optimizes for OFFSITE_CONVERSIONS`},
	} {
		t.Run(name, func(t *testing.T) {
			srv, sent := rawPosts(t)
			in := metaFieldInput()
			in.Objective, in.PixelID, in.ConversionEvent = "leads", "4242", "LEAD"
			tc.edit(&in)
			res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
			if res != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CreateCampaign = %+v, %v; want an error containing %q", res, err, tc.want)
			}
			if got := sent(); len(got) != 0 {
				t.Errorf("a refusal wrote %v", got)
			}
		})
	}
}
