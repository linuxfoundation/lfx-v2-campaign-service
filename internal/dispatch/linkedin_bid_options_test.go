// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// TestLinkedIn_BidOptionsPreflight pins the synchronous 400s of #1014's bidding options, and that
// the accepted shapes are not refused.
func TestLinkedIn_BidOptionsPreflight(t *testing.T) {
	const manual = `"bidding":{"strategy":"manual","bidAmount":4.5}`
	t.Setenv(constants.EnvLinkedInAdsTrafficManualBidEnabled, "true")
	t.Setenv(constants.EnvLinkedInAdsTargetCostEnabled, "true")
	t.Setenv(constants.EnvLinkedInAdsBrandAwarenessEnabled, "true")
	t.Setenv(constants.EnvLinkedInAdsConversionsEnabled, "true")
	for _, tc := range []struct{ name, flag, extra, want string }{
		{"flag off cap", "", `"costCapUsd":10`, constants.EnvLinkedInAdsBidOptionsEnabled},
		{"flag off CPM", "", `"manualCostType":"CPM",` + manual, constants.EnvLinkedInAdsBidOptionsEnabled},
		{"flag TRUE (wrong case)", "TRUE", `"costCapUsd":10`, constants.EnvLinkedInAdsBidOptionsEnabled},
		{"qualified leads", "true", `"objective":"lead_generation","leadOptimization":"qualified_leads"`, "cannot confirm before the create"},
		{"qualified leads flag off", "", `"leadOptimization":"qualified_leads"`, constants.EnvLinkedInAdsBidOptionsEnabled},
		{"lead optimization other", "true", `"leadOptimization":"leads"`, `must be "qualified_leads"`},
		{"cap zero", "true", `"costCapUsd":0`, "greater than zero"},
		{"cap fractional cents", "true", `"costCapUsd":1.005`, "whole number of cents"},
		{"cap null", "true", `"costCapUsd":null`, "must be a number"},
		{"cap string", "true", `"costCapUsd":"10"`, "must be a number"},
		{"cap with manual", "true", `"costCapUsd":10,` + manual, "automatic bidding only"},
		{"cap with target", "true", `"costCapUsd":10,"bidding":{"targetAmount":5}`, "send one of them"},
		{"cap conversions", "true", `"costCapUsd":10,"objective":"conversions","conversions":["1"]`, "LinkedIn allows no cost cap there"},
		{"cap lead gen", "true", `"costCapUsd":10,"objective":"lead_generation"`, "LinkedIn allows no cost cap there"},
		{"cap awareness reach", "true", `"costCapUsd":10,"objective":"brand_awareness","awarenessGoal":"reach"`, `needs awarenessGoal "impressions"`},
		{"CPM automatic", "true", `"manualCostType":"CPM"`, "manual bidding only"},
		{"CPM other value", "true", `"manualCostType":"CPV",` + manual, `must be "CPM"`},
		{"CPM empty", "true", `"manualCostType":"",` + manual, "non-empty string"},
		{"CPM engagement", "true", `"manualCostType":"CPM","objective":"engagement",` + manual, "automatic bidding (MAX_CLICK) only"},
		{"CPM text", "true", `"manualCostType":"CPM","format":"text",` + manual, "text create"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsBidOptionsEnabled, tc.flag)
			d := NewLinkedInDispatcher(fakeConnReader{}, identityEncryptor{})
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderLinkedInAds, linkedInObjectiveConfig(tc.extra))
			msg, pre := domain.AsPreflightRefusal(err)
			if !errors.Is(err, domain.ErrCreateConfigInvalid) || !pre || !strings.Contains(msg, tc.want) {
				t.Fatalf("PreflightCreate = %v, want a pre-flight 400 containing %q", err, tc.want)
			}
		})
	}
	t.Setenv(constants.EnvLinkedInAdsBidOptionsEnabled, "true")
	for _, extra := range []string{
		`"costCapUsd":10`,
		`"costCapUsd":10,"objective":"traffic"`,
		`"costCapUsd":10,"objective":"brand_awareness","awarenessGoal":"impressions"`,
		`"manualCostType":"CPM",` + manual,
		`"manualCostType":"CPM","objective":"traffic",` + manual,
	} {
		d := NewLinkedInDispatcher(fakeConnReader{}, identityEncryptor{})
		if err := d.PreflightCreate(context.Background(), "cncf", model.ProviderLinkedInAds, linkedInObjectiveConfig(extra)); errors.Is(err, domain.ErrCreateConfigInvalid) {
			t.Errorf("%s: PreflightCreate = %v, want no config refusal", extra, err)
		}
	}
}

// TestLinkedIn_BidOptionsRefusedByDispatchSendsNothing: the refusals, reached through Dispatch,
// fail not-created with no LinkedIn request.
func TestLinkedIn_BidOptionsRefusedByDispatchSendsNothing(t *testing.T) {
	for _, tc := range []struct{ name, flag, extra string }{
		{"flag off", "", `"costCapUsd":10`},
		{"qualified leads", "true", `"objective":"lead_generation","leadOptimization":"qualified_leads"`},
		{"cap null", "true", `"costCapUsd":null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsBidOptionsEnabled, tc.flag)
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
			defer srv.Close()
			d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
			_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, linkedInObjectiveConfig(tc.extra))
			var nuc interface{ NoUpstreamCreate() bool }
			if !errors.Is(err, domain.ErrCreateConfigInvalid) || !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() {
				t.Fatalf("Dispatch = %v, want a not-created config refusal", err)
			}
			if n := calls.Load(); n != 0 {
				t.Errorf("%d LinkedIn requests for a refused create", n)
			}
		})
	}
}

// TestLinkedIn_BidOptionsReachTheWire: a cost cap and a manual CPM create send their bidding.
func TestLinkedIn_BidOptionsReachTheWire(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsBidOptionsEnabled, "true")
	t.Setenv(constants.EnvLinkedInAdsTrafficManualBidEnabled, "true")
	for _, tc := range []struct {
		name, extra                       string
		objective, target, costType, wire string
	}{
		{"cost cap traffic", `"costCapUsd":12.5`, "WEBSITE_VISIT", "CAP_COST_AND_MAXIMIZE_CLICKS", "CPM", "12.50"},
		{"manual CPM traffic", `"objective":"traffic","manualCostType":"CPM","bidding":{"strategy":"manual","bidAmount":6}`, "WEBSITE_VISIT", "NONE", "CPM", "6.00"},
		{"manual CPC unchanged", `"objective":"traffic","bidding":{"strategy":"manual","bidAmount":6}`, "WEBSITE_VISIT", "NONE", "CPC", "6.00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var campaignBody map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					_, _ = io.WriteString(w, `{"elements":[],"metadata":{}}`)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				switch {
				case strings.Contains(r.URL.Path, "adCampaignGroups"):
					_, _ = io.WriteString(w, `{"id":"urn:li:sponsoredCampaignGroup:100"}`)
				case strings.Contains(r.URL.Path, "adCampaigns"):
					raw, _ := io.ReadAll(r.Body)
					_ = json.Unmarshal(raw, &campaignBody)
					w.Header().Set("x-restli-id", "urn:li:sponsoredCampaign:200")
					_, _ = io.WriteString(w, `{}`)
				case strings.Contains(r.URL.Path, "posts"):
					_, _ = io.WriteString(w, `{"id":"urn:li:share:300"}`)
				case strings.Contains(r.URL.Path, "creatives"):
					_, _ = io.WriteString(w, `{"id":"urn:li:sponsoredCreative:400"}`)
				default:
					http.Error(w, "unexpected path "+r.URL.Path, http.StatusBadRequest)
				}
			}))
			defer srv.Close()
			clock := func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }
			d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
				linkedin.WithBaseURL(srv.URL), linkedin.WithClock(clock))
			camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, linkedInObjectiveConfig(tc.extra))
			if err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			// The row: a manual CPC bid is recorded as max_cpc_bid; a manual CPM bid is not one, and a
			// cost cap create is automatic.
			wantStrategy, wantMaxCPC := model.BiddingAutomatic, false
			if tc.target == "NONE" {
				wantStrategy, wantMaxCPC = model.BiddingManual, tc.costType == "CPC"
			}
			if camp.BiddingStrategy == nil || *camp.BiddingStrategy != wantStrategy || (camp.MaxCPCBid != nil) != wantMaxCPC {
				t.Fatalf("recorded strategy = %v, max CPC bid = %v; want %s and max CPC recorded = %v", camp.BiddingStrategy, camp.MaxCPCBid, wantStrategy, wantMaxCPC)
			}
			mu.Lock()
			b := campaignBody
			mu.Unlock()
			unit, _ := b["unitCost"].(map[string]any)
			if b["objectiveType"] != tc.objective || b["optimizationTargetType"] != tc.target || b["costType"] != tc.costType || unit["amount"] != tc.wire {
				t.Fatalf("campaign POST objectiveType=%v optimizationTargetType=%v costType=%v unitCost=%v, want %s/%s/%s/%s",
					b["objectiveType"], b["optimizationTargetType"], b["costType"], b["unitCost"], tc.objective, tc.target, tc.costType, tc.wire)
			}
		})
	}
}
