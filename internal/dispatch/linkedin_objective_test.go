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

// linkedInObjectiveConfig is a full linkedInConfig with extra raw members (objective, bidding,
// conversions) spliced in, e.g. `"objective":"conversions","conversions":["104012"]`.
func linkedInObjectiveConfig(extra string) json.RawMessage {
	if extra != "" {
		extra = "," + extra
	}
	return json.RawMessage(`{"linkedInConfig":{
		"budgetUsd":100,"startDate":"2099-01-01","endDate":"2099-02-01",
		"geoTargets":[{"label":"United States","urn":"urn:li:geo:103644278"}],
		"targetingProfile":"cloud-native",
		"targetingProfiles":[{"id":"cloud-native","label":"Cloud Native","skills":["urn:li:skill:1"],"groups":["urn:li:group:100"]}],
		"variants":[{"introText":"Join us — it's great and long enough","headline":"KubeCon 2099"}]` + extra + `
	}}`)
}

// TestLinkedIn_ObjectivePreflight pins linkedInConfig.objective's synchronous 400s (#582), and
// that every accepted shape is "not applicable" (no refusal).
func TestLinkedIn_ObjectivePreflight(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsConversionsEnabled, "true")
	d := NewLinkedInDispatcher(fakeConnReader{}, identityEncryptor{})
	const manual = `"bidding":{"strategy":"manual","bidAmount":4.5}`
	for _, tc := range []struct{ name, extra, want string }{
		{"omitted", ``, ""},
		{"traffic automatic", `"objective":"traffic"`, ""},
		{"conversions automatic with conversions", `"objective":"conversions","conversions":["104012"]`, ""},
		{"conversions manual without conversions", `"objective":"conversions",` + manual, ""},
		{"conversions automatic without conversions", `"objective":"conversions"`, "requires linkedInConfig.conversions"},
		{"conversions explicit automatic without conversions", `"objective":"conversions","bidding":{"strategy":"automatic"}`, "requires linkedInConfig.conversions"},
		{"traffic manual, flag off", `"objective":"traffic",` + manual, "automatic bidding only"},
		{"unknown value", `"objective":"leads"`, `must be "traffic", "conversions", "lead_generation", "engagement", "brand_awareness" or "video_views"`},
		{"case variant value", `"objective":"Conversions","conversions":["104012"]`, `must be "traffic", "conversions", "lead_generation", "engagement", "brand_awareness" or "video_views"`},
		// #836: engagement for an image or video create, automatic only, no target, no text or boost.
		{"engagement automatic", `"objective":"engagement"`, ""},
		{"engagement manual", `"objective":"engagement",` + manual, "automatic bidding (MAX_CLICK) only"},
		{"engagement text ad", `"objective":"engagement","format":"text",` + manual, `not for format "text"`},
		{"engagement boost", `"objective":"engagement","format":"boost","boostPost":"urn:li:share:1"`, `not for format "boost"`},
		{"empty", `"objective":""`, "must be the string"},
		{"null", `"objective":null`, "must be the string"},
		{"number", `"objective":1`, "must be the string"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderLinkedInAds, linkedInObjectiveConfig(tc.extra))
			if tc.want == "" {
				if !errors.Is(err, domain.ErrPreflightNotApplicable) {
					t.Fatalf("PreflightCreate = %v, want not applicable", err)
				}
				return
			}
			msg, pre := domain.AsPreflightRefusal(err)
			if !errors.Is(err, domain.ErrCreateConfigInvalid) || !pre || !strings.Contains(msg, "linkedInConfig.objective") || !strings.Contains(msg, tc.want) {
				t.Fatalf("PreflightCreate = %v, want a pre-flight 400 containing %q", err, tc.want)
			}
		})
	}
}

// TestLinkedIn_ObjectiveTrafficManualFlag pins LINKEDIN_ADS_TRAFFIC_MANUAL_BID_ENABLED (#675):
// objective "traffic" with a manual bid is refused with the pre-#675 sentence unless the flag is
// exactly "true"; the flag changes nothing else (automatic traffic, manual conversions, and the
// automatic conversions requirement are the same either way).
func TestLinkedIn_ObjectiveTrafficManualFlag(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsConversionsEnabled, "true")
	const manual = `"bidding":{"strategy":"manual","bidAmount":45}`
	const refusal = `linkedInConfig.objective "traffic" is offered with automatic bidding only; a manual bid is created under the website conversions objective, so choose objective "conversions" (or omit it) for manual bidding`
	for _, tc := range []struct {
		name, flag, extra, want string
	}{
		{"unset refuses traffic manual", "", `"objective":"traffic",` + manual, refusal},
		{"false refuses traffic manual", "false", `"objective":"traffic",` + manual, refusal},
		{"TRUE (wrong case) refuses traffic manual", "TRUE", `"objective":"traffic",` + manual, refusal},
		{"true accepts traffic manual", "true", `"objective":"traffic",` + manual, ""},
		{"true leaves traffic automatic", "true", `"objective":"traffic"`, ""},
		{"true leaves conversions manual", "true", `"objective":"conversions",` + manual, ""},
		{"true leaves automatic conversions needing conversions", "true", `"objective":"conversions"`, "requires linkedInConfig.conversions"},
		{"true still refuses an unknown objective", "true", `"objective":"leads",` + manual, `must be "traffic", "conversions", "lead_generation", "engagement", "brand_awareness" or "video_views"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsTrafficManualBidEnabled, tc.flag)
			d := NewLinkedInDispatcher(fakeConnReader{}, identityEncryptor{})
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderLinkedInAds, linkedInObjectiveConfig(tc.extra))
			if tc.want == "" {
				if !errors.Is(err, domain.ErrPreflightNotApplicable) {
					t.Fatalf("PreflightCreate = %v, want not applicable", err)
				}
				return
			}
			msg, pre := domain.AsPreflightRefusal(err)
			if !errors.Is(err, domain.ErrCreateConfigInvalid) || !pre || !strings.Contains(msg, tc.want) {
				t.Fatalf("PreflightCreate = %v, want a pre-flight 400 containing %q", err, tc.want)
			}
		})
	}
}

// TestLinkedIn_ObjectiveConversionsNamesTheConversionsGate: with the conversions flag off, the
// refusal of automatic conversions says why conversions cannot simply be added.
func TestLinkedIn_ObjectiveConversionsNamesTheConversionsGate(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsConversionsEnabled, "")
	d := NewLinkedInDispatcher(fakeConnReader{}, identityEncryptor{})
	err := d.PreflightCreate(context.Background(), "cncf", model.ProviderLinkedInAds, linkedInObjectiveConfig(`"objective":"conversions"`))
	if !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), "requires linkedInConfig.conversions") ||
		!strings.Contains(err.Error(), constants.EnvLinkedInAdsConversionsEnabled) {
		t.Fatalf("PreflightCreate = %v, want a 400 naming the conversions requirement and %s", err, constants.EnvLinkedInAdsConversionsEnabled)
	}
}

// TestLinkedIn_ObjectiveRefusedByDispatchSendsNothing: the objective refusals, reached through
// Dispatch (a path that skipped the preflight), fail not-created with no LinkedIn request. The null
// and "" cases pin Dispatch's own checkObjectiveShape: without it both decode to "" — no objective —
// and would create a paid WEBSITE_VISIT campaign.
func TestLinkedIn_ObjectiveRefusedByDispatchSendsNothing(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsConversionsEnabled, "true")
	for _, tc := range []struct{ name, extra string }{
		{"conversions without conversions", `"objective":"conversions"`},
		{"null objective", `"objective":null`},
		{"empty objective", `"objective":""`},
		{"traffic manual with the flag off", `"objective":"traffic","bidding":{"strategy":"manual","bidAmount":45}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsTrafficManualBidEnabled, "")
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

// TestLinkedIn_ObjectiveReachesTheWire pins the dispatcher wiring end to end against an httptest
// LinkedIn (#582): each linkedInConfig shape produces the campaign POST body, name segment and
// recorded strategy it promises, and the snapshot keeps the objective the settings readback reads.
func TestLinkedIn_ObjectiveReachesTheWire(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsConversionsEnabled, "true")
	t.Setenv(constants.EnvLinkedInAdsTrafficManualBidEnabled, "true")
	t.Setenv(constants.EnvLinkedInAdsBrandAwarenessEnabled, "true")
	for _, tc := range []struct {
		name, extra                     string
		objective, target, costType     string
		nameSegment                     string
		wantStrategy                    model.BiddingStrategy
		wantConversionPuts              int
		wantRecordedObjectiveOnReadback string
	}{
		{"omitted automatic stays traffic", ``, "WEBSITE_VISIT", "MAX_CLICK", "CPM", "Traffic", model.BiddingAutomatic, 0, "WEBSITE_VISIT"},
		{"explicit traffic", `"objective":"traffic"`, "WEBSITE_VISIT", "MAX_CLICK", "CPM", "Traffic", model.BiddingAutomatic, 0, "WEBSITE_VISIT"},
		{"automatic conversions", `"objective":"conversions","conversions":["104012"]`, "WEBSITE_CONVERSION", "MAX_CONVERSION", "CPM", "Conversions", model.BiddingAutomatic, 1, "WEBSITE_CONVERSION"},
		{"manual conversions", `"objective":"conversions","bidding":{"strategy":"manual","bidAmount":4.5}`, "WEBSITE_CONVERSION", "NONE", "CPC", "Conversions", model.BiddingManual, 0, "WEBSITE_CONVERSION"},
		{"manual omitted objective stays conversions", `"bidding":{"strategy":"manual","bidAmount":4.5}`, "WEBSITE_CONVERSION", "NONE", "CPC", "Conversions", model.BiddingManual, 0, "WEBSITE_CONVERSION"},
		{"engagement (#836)", `"objective":"engagement"`, "ENGAGEMENT", "MAX_CLICK", "CPM", "Engagement", model.BiddingAutomatic, 0, "ENGAGEMENT"},
		{"brand awareness reach (#983)", `"objective":"brand_awareness","awarenessGoal":"reach"`, "BRAND_AWARENESS", "MAX_REACH", "CPM", "Awareness", model.BiddingAutomatic, 0, "BRAND_AWARENESS"},
		{"brand awareness impressions (#983)", `"objective":"brand_awareness","awarenessGoal":"impressions"`, "BRAND_AWARENESS", "MAX_IMPRESSION", "CPM", "Awareness", model.BiddingAutomatic, 0, "BRAND_AWARENESS"},
		{"manual traffic (#675)", `"objective":"traffic","bidding":{"strategy":"manual","bidAmount":45}`, "WEBSITE_VISIT", "NONE", "CPC", "Traffic", model.BiddingManual, 0, "WEBSITE_VISIT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var campaignBody map[string]any
			conversionPuts := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					_, _ = io.WriteString(w, `{"elements":[],"metadata":{}}`)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				switch {
				case strings.Contains(r.URL.Path, "campaignConversions"):
					conversionPuts++
					w.WriteHeader(http.StatusCreated)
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
			mu.Lock()
			b, puts := campaignBody, conversionPuts
			mu.Unlock()
			if b["objectiveType"] != tc.objective || b["optimizationTargetType"] != tc.target || b["costType"] != tc.costType {
				t.Fatalf("campaign POST objectiveType=%v optimizationTargetType=%v costType=%v, want %s/%s/%s",
					b["objectiveType"], b["optimizationTargetType"], b["costType"], tc.objective, tc.target, tc.costType)
			}
			if _, has := b["unitCost"]; has != (tc.wantStrategy == model.BiddingManual) {
				t.Errorf("unitCost present=%v for strategy %s", has, tc.wantStrategy)
			}
			if puts != tc.wantConversionPuts {
				t.Errorf("%d conversion associations, want %d", puts, tc.wantConversionPuts)
			}
			if !strings.Contains(camp.CampaignName, "| NA | "+tc.nameSegment+" |") {
				t.Errorf("campaign name %q lacks the %s segment", camp.CampaignName, tc.nameSegment)
			}
			if camp.BiddingStrategy == nil || *camp.BiddingStrategy != tc.wantStrategy {
				t.Fatalf("recorded strategy = %v, want %s", camp.BiddingStrategy, tc.wantStrategy)
			}
			if got := linkedinRecordedObjective(context.Background(), camp); got == nil || *got != tc.wantRecordedObjectiveOnReadback {
				t.Errorf("settings readback's recorded objective = %v, want %s (snapshot %s)", got, tc.wantRecordedObjectiveOnReadback, camp.ConfigSnapshot)
			}
		})
	}
}

// TestLinkedIn_RecordedObjectiveForManualRows (#675): a manual row reads WEBSITE_CONVERSION, as
// every manual create did before #675, unless its result blob records the manual traffic create
// (WEBSITE_VISIT with target NONE).
func TestLinkedIn_RecordedObjectiveForManualRows(t *testing.T) {
	manual := model.BiddingManual
	for _, tc := range []struct {
		name, result, want string
	}{
		{"no result", ``, linkedin.ObjectiveWebsiteConversion},
		{"result without objectiveType (pre-#582)", `{"bidApplied":true}`, linkedin.ObjectiveWebsiteConversion},
		{"recorded WEBSITE_CONVERSION", `{"objectiveType":"WEBSITE_CONVERSION"}`, linkedin.ObjectiveWebsiteConversion},
		{"recorded manual WEBSITE_VISIT", `{"objectiveType":"WEBSITE_VISIT","optimizationTarget":"NONE"}`, linkedin.ObjectiveWebsiteVisit},
		{"recorded WEBSITE_VISIT without a target", `{"objectiveType":"WEBSITE_VISIT"}`, linkedin.ObjectiveWebsiteConversion},
		{"recorded automatic WEBSITE_VISIT contradicts the strategy", `{"objectiveType":"WEBSITE_VISIT","optimizationTarget":"MAX_CLICK"}`, linkedin.ObjectiveWebsiteConversion},
		{"undecodable result", `{`, linkedin.ObjectiveWebsiteConversion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			camp := &model.Campaign{BiddingStrategy: &manual}
			if tc.result != "" {
				camp.Result = json.RawMessage(tc.result)
			}
			if got := linkedinRecordedObjective(context.Background(), camp); got == nil || *got != tc.want {
				t.Fatalf("linkedinRecordedObjective = %v, want %s", got, tc.want)
			}
		})
	}
}
