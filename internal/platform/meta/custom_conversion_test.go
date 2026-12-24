// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// The campaign and ad set of a custom conversion, byte for byte: the promoted object is the id alone,
// and leads is otherwise a website leads campaign. The bodies of a create without one are pinned by
// TestCreateCampaign_WebsiteLeadsBodies.
func TestCreateCampaign_CustomConversionBodies(t *testing.T) {
	const (
		end      = `"end_time":"2026-08-31T23:59:59+0000",`
		promoted = `"optimization_goal":"OFFSITE_CONVERSIONS","promoted_object":{"custom_conversion_id":"7788"},`
	)
	for _, tc := range []struct{ name, objective, label, odax, adSet string }{
		{"conversions", "conversions", "Conversions", "OUTCOME_SALES", end + `"name":"KubeCon - Conversions",` + promoted},
		{"leads", " Leads ", "Leads", "OUTCOME_LEADS", `"destination_type":"WEBSITE",` + end + `"name":"KubeCon - Leads",` + promoted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, sent := rawPosts(t)
			in := metaFieldInput()
			in.Objective, in.CustomConversionID, in.PixelID, in.ConversionEvent = tc.objective, " 7788 ", " ", " "
			res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
			if err != nil || res.CustomConversionID != "7788" || res.ConversionEvent != "" || res.LeadFormID != "" {
				t.Fatalf("CreateCampaign = %+v, %v; want only the custom conversion recorded", res, err)
			}
			got := sent()
			for edge, want := range map[string]string{
				"campaigns":   fmt.Sprintf(campaignPost, tc.label, tc.odax),
				"adsets":      fmt.Sprintf(adSetPost, tc.adSet),
				"adcreatives": fmt.Sprintf(creativePost, linkValue),
				"ads":         adPost,
			} {
				if got[edge] != want {
					t.Errorf("%s body = %s\nwant %s", edge, got[edge], want)
				}
			}
		})
	}
}

// A carousel records the custom conversion too, and a cost cap and, on conversions, an attribution
// window go with it.
func TestCreateCampaign_CustomConversionWithCarouselCostCapAndWindow(t *testing.T) {
	srv, sent := rawPosts(t)
	in, costCap := metaFieldInput(), 12.5
	in.Format, in.Variants = FormatCarousel, carouselInput().Variants
	in.Objective, in.CustomConversionID, in.CostCap = "conversions", "7788", &costCap
	in.AttributionSetting = &AttributionSetting{ClickThroughDays: 7}
	res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
	if err != nil || res.CustomConversionID != "7788" {
		t.Fatalf("CreateCampaign = %+v, %v; want the custom conversion recorded", res, err)
	}
	for _, want := range []string{`"bid_amount":1250,"bid_strategy":"COST_CAP","billing_event":"IMPRESSIONS"`,
		`"attribution_spec":[{"event_type":"CLICK_THROUGH","window_days":7}]`, `"promoted_object":{"custom_conversion_id":"7788"}`} {
		if body := sent()["adsets"]; !strings.Contains(body, want) {
			t.Errorf("ad set = %s, want %s", body, want)
		}
	}
}

// Every refusal is made before any request, on both objectives where it applies to both.
func TestCreateCampaign_CustomConversionRefusalsSendNothing(t *testing.T) {
	const field = "metaConfig.customConversionId: "
	for name, tc := range map[string]struct {
		edit func(*CampaignInput)
		want string
	}{
		"traffic":           {func(in *CampaignInput) { in.Objective = "" }, field + `applies only to the conversions and leads objectives (objective is "traffic")`},
		"awareness":         {func(in *CampaignInput) { in.Objective = "awareness" }, field + "applies only to the conversions and leads objectives"},
		"engagement":        {func(in *CampaignInput) { in.Objective = "engagement" }, field + "applies only to the conversions and leads objectives"},
		"not numeric":       {func(in *CampaignInput) { in.CustomConversionID = "CC1" }, field + `"CC1" is not a Meta custom conversion id`},
		"a path":            {func(in *CampaignInput) { in.CustomConversionID = "7788/ads" }, field},
		"too long":          {func(in *CampaignInput) { in.CustomConversionID = strings.Repeat("1", maxMetaIDDigits+1) }, "a numeric string of at most 20 digits"},
		"pixel":             {func(in *CampaignInput) { in.PixelID = "4242" }, field + "cannot be combined with pixelId"},
		"malformed pixel":   {func(in *CampaignInput) { in.PixelID = "PIX9" }, field + "cannot be combined with pixelId"},
		"event":             {func(in *CampaignInput) { in.ConversionEvent = "LEAD" }, field + "cannot be combined with conversionEvent"},
		"pixel and event":   {func(in *CampaignInput) { in.PixelID, in.ConversionEvent = "4242", "LEAD" }, field + "cannot be combined with pixelId"},
		"Instant Form":      {func(in *CampaignInput) { in.LeadFormID = "5550001" }, field + "cannot be combined with leadFormId"},
		"manual bid":        {func(in *CampaignInput) { in.BidCap = 1 }, field + "cannot be combined with manual bidding"},
		"boost":             {func(in *CampaignInput) { in.Format, in.BoostPost, in.Variants = FormatBoost, "987654321_555", nil }, field + "a boost does not optimize for a custom conversion"},
		"optimization goal": {func(in *CampaignInput) { in.OptimizationGoal = "LANDING_PAGE_VIEWS" }, "metaConfig.optimizationGoal: applies only to the traffic and awareness objectives"},
	} {
		for _, objective := range []string{"conversions", "leads"} {
			t.Run(name+" "+objective, func(t *testing.T) {
				var requests atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
				defer srv.Close()
				in := metaFieldInput()
				in.Objective, in.CustomConversionID = objective, "7788"
				tc.edit(&in)
				res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
				if res != nil || !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("CreateCampaign = %+v, %v; want a refusal containing %q", res, err, tc.want)
				}
				if _, ok := domain.AsPreflightRefusal(err); !ok || requests.Load() != 0 {
					t.Errorf("%v after %d requests; want a PreflightRefusal and none", err, requests.Load())
				}
			})
		}
	}
	// Meta's windows for OUTCOME_LEADS are not known, so leads takes none.
	in := metaFieldInput()
	in.Objective, in.CustomConversionID, in.AttributionSetting = "leads", "7788", &AttributionSetting{ClickThroughDays: 7}
	if _, err := biddingClient("http://meta.invalid", 100).CreateCampaign(context.Background(), in); err == nil || !strings.Contains(err.Error(), "metaConfig.attributionSetting") {
		t.Errorf("attribution window on leads = %v, want a refusal", err)
	}
}

// A retry that finds the campaign by name asks for the objective this create gives. An ad set it
// creates is recorded; one it reuses may optimize for something else, so nothing is recorded.
func TestCreateCampaign_CustomConversionRetry(t *testing.T) {
	for objective, odax := range map[string]string{"conversions": "OUTCOME_SALES", "leads": "OUTCOME_LEADS"} {
		for adSets, want := range map[string]string{`{"data":[{"id":"120300000000456","status":"PAUSED"}]}`: "", `{"data":[]}`: "7788"} {
			t.Run(objective+" recorded "+want, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body := `{"id":"120100000000012"}`
					switch path := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]; {
					case r.Method == http.MethodPost && (path == "campaigns" || path == "adsets" && want == ""):
						t.Errorf("unexpected create %s", r.URL.Path)
					case r.Method == http.MethodPost:
					case path == "campaigns":
						body = `{"data":[{"id":"120200000000123","status":"PAUSED","objective":"` + odax + `"}]}`
					case path == "adsets":
						body = adSets
					default:
						body = `{"name":"LF Core","account_status":1,"currency":"USD"}`
					}
					_, _ = io.WriteString(w, body)
				}))
				defer srv.Close()
				in := metaFieldInput()
				in.Objective, in.CustomConversionID, in.ReconcileByName = objective, "7788", true
				res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
				if err != nil || res.CampaignID != "120200000000123" || res.CustomConversionID != want {
					t.Fatalf("CreateCampaign = %+v, %v; want the reused campaign and %q recorded", res, err, want)
				}
			})
		}
	}
}

func TestCustomConversionActionType(t *testing.T) {
	for id, want := range map[string]string{
		"7788": "offsite_conversion.custom.7788", "": "", " 7788": "", "7788\n": "", "abc": "", strings.Repeat("1", maxMetaIDDigits+1): "",
	} {
		if got, ok := CustomConversionActionType(id); got != want || ok != (want != "") {
			t.Errorf("CustomConversionActionType(%q) = %q, %v; want %q", id, got, ok, want)
		}
	}
}
