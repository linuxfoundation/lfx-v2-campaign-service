// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// advantagePlusInput is a sales campaign Meta would count as Advantage+. With several ad sets only the last
// one has the Advantage+ audience, which is all Meta asks for.
func advantagePlusInput(adSets int) CampaignInput {
	in := campaignBudgetInput(adSets)
	on := true
	audience := &AudienceTargeting{AdvantageAudience: &on}
	in.AdvantagePlus, in.Objective, in.PixelID, in.Placements = true, "conversions", "123456", Placement{Automatic: true}
	if adSets == 0 {
		in.Targeting = audience
	} else {
		in.AdSets[adSets-1].Targeting = audience
	}
	return in
}

// advantageServer answers the state read with status and body, and counts the ad sets and creatives made
// before it.
func advantageServer(t *testing.T, status int, body string) (s *adSetsServer, url string, seen func() [][2]int) {
	t.Helper()
	s = newAdSetsServer(t, nil)
	var mu sync.Mutex
	var reads [][2]int
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Query().Get("fields"), "advantage_state_info") {
			s.Config.Handler.ServeHTTP(w, r)
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != "/101" {
			t.Errorf("state request = %s %s", r.Method, r.URL.Path)
		}
		made := [2]int{len(s.bodies("adsets")), len(s.bodies("adcreatives"))}
		mu.Lock()
		reads = append(reads, made)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(front.Close)
	return s, front.URL, func() [][2]int {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(reads)
	}
}

// The state is read once, after the last ad set and before the ads. No answer to it stops the create, and
// the request bodies are those of the same create without the field.
func TestCreateCampaign_AdvantagePlus(t *testing.T) {
	for _, tc := range []struct {
		name, body, state, step string
		status, adSets          int
	}{
		{"sales", `{"id":"101","advantage_state_info":{"advantage_state":"ADVANTAGE_PLUS_SALES"}}`, AdvantageStateSales, "Meta counts the campaign", 200, 0},
		{"several ad sets", `{"id":"101","advantage_state_info":{"advantage_state":"ADVANTAGE_PLUS_LEADS"}}`, AdvantageStateLeads, "Meta counts the campaign", 200, 3},
		{"off", `{"id":"101","advantage_state_info":{"advantage_state":"DISABLED"}}`, AdvantageStateDisabled, "Warning: Meta does not count", 200, 2},
		{"no state", `{"id":"101"}`, "", "Warning: could not read", 200, 0},
		{"another campaign", `{"id":"9","advantage_state_info":{"advantage_state":"ADVANTAGE_PLUS_SALES"}}`, "", "Warning: could not read", 200, 0},
		{"not a state", `{"id":"101","advantage_state_info":{"advantage_state":"<b>on</b>"}}`, "", "Warning: could not read", 200, 0},
		{"not from Graph", `<html>proxy-marker</html>`, "", "502", 502, 0},
		{"refused", `{"error":{"message":"bad","code":100}}`, "", "Warning: could not read", 400, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, url, reads := advantageServer(t, tc.status, tc.body)
			r, err := biddingClient(url, 100).CreateCampaign(context.Background(), advantagePlusInput(tc.adSets))
			if err != nil {
				t.Fatal(err)
			}
			if steps := strings.Join(r.Steps, "\n"); r.AdvantageState != tc.state || !strings.Contains(steps, tc.step) || strings.Contains(steps, "<b>") || strings.Contains(steps, "proxy-marker") || r.AdCount == 0 {
				t.Errorf("state %q, %d ads, steps %s", r.AdvantageState, r.AdCount, steps)
			}
			if got, want := reads(), [][2]int{{max(tc.adSets, 1), 0}}; !reflect.DeepEqual(got, want) {
				t.Errorf("reads after ad sets and creatives %v, want %v", got, want)
			}

			plain := advantagePlusInput(tc.adSets)
			plain.AdvantagePlus = false
			without, url, reads := advantageServer(t, 500, `{}`)
			if r, err := biddingClient(url, 100).CreateCampaign(context.Background(), plain); err != nil || r.AdvantageState != "" || len(reads()) != 0 {
				t.Fatalf("without the field: %+v, %v, %d reads", r, err, len(reads()))
			}
			for _, edge := range []string{"campaigns", "adsets", "adcreatives", "ads"} {
				if got, want := s.bodies(edge), without.bodies(edge); !reflect.DeepEqual(got, want) {
					t.Errorf("%s = %v, want %v", edge, got, want)
				}
			}
			for i, body := range s.bodies("adsets") {
				targeting, _ := body["targeting"].(map[string]any)
				for _, k := range []string{"publisher_platforms", "facebook_positions", "instagram_positions", "device_platforms"} {
					if v, sent := targeting[k]; sent {
						t.Errorf("ad set %d targets %s = %v", i+1, k, v)
					}
				}
				for _, k := range []string{"daily_budget", "lifetime_budget", "bid_strategy"} {
					if v, sent := body[k]; sent {
						t.Errorf("ad set %d %s = %v", i+1, k, v)
					}
				}
			}
			if campaign := s.bodies("campaigns")[0]; campaign["objective"] != "OUTCOME_SALES" || campaign["daily_budget"] != 5000.0 {
				t.Errorf("campaign = %v", campaign)
			}
		})
	}
}

// stateReadDeadlines records how long each state read may still take when it is sent.
type stateReadDeadlines struct {
	mu   sync.Mutex
	left []time.Duration
}

func (d *stateReadDeadlines) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.Contains(r.URL.Query().Get("fields"), "advantage_state_info") {
		left := time.Duration(-1)
		if deadline, ok := r.Context().Deadline(); ok {
			left = time.Until(deadline)
		}
		d.mu.Lock()
		d.left = append(d.left, left)
		d.mu.Unlock()
	}
	return http.DefaultTransport.RoundTrip(r)
}

// A throttled state read, its retries included, has its own short limit instead of the time the create has
// left, and the ads are still created after it fails.
func TestCreateCampaign_AdvantagePlus_ThrottledReadIsBounded(t *testing.T) {
	_, url, _ := advantageServer(t, http.StatusTooManyRequests, `{"error":{"message":"slow down","code":17}}`)
	c := biddingClient(url, 100)
	c.retryBaseDelay = time.Millisecond
	deadlines := &stateReadDeadlines{}
	c.httpClient.Transport = deadlines
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	r, err := c.CreateCampaign(ctx, advantagePlusInput(2))
	if err != nil {
		t.Fatal(err)
	}
	deadlines.mu.Lock()
	defer deadlines.mu.Unlock()
	if len(deadlines.left) != retryMax+1 {
		t.Errorf("%d reads, want %d", len(deadlines.left), retryMax+1)
	}
	for i, left := range deadlines.left {
		if left < 0 || left > advantageStateTimeout {
			t.Errorf("read %d may take %v, want at most %v", i+1, left, advantageStateTimeout)
		}
	}
	if r.AdCount == 0 || r.AdvantageState != "" || !strings.Contains(strings.Join(r.Steps, "\n"), "Warning: could not read whether Meta counts") {
		t.Errorf("%d ads, state %q, steps %v", r.AdCount, r.AdvantageState, r.Steps)
	}
}

func TestCreateCampaign_AdvantagePlus_RefusalsSendNothing(t *testing.T) {
	off := false
	for name, tc := range map[string]struct {
		change func(*CampaignInput)
		want   string
	}{
		"traffic":             {func(in *CampaignInput) { in.Objective = "traffic" }, "needs the conversions or leads objective"},
		"no objective":        {func(in *CampaignInput) { in.Objective = "" }, "needs the conversions or leads objective"},
		"plain leads":         {func(in *CampaignInput) { in.Objective = "leads" }, "needs leadFormId, conversionEvent or customConversionId"},
		"phone calls":         {func(in *CampaignInput) { in.Objective, in.CallPhoneNumber = "leads", "+14155550100" }, "cannot be combined with callPhoneNumber"},
		"special ad category": {func(in *CampaignInput) { in.SpecialAdCategories = []string{"HOUSING"} }, "cannot be combined with specialAdCategories"},
		"ad set budgets":      {func(in *CampaignInput) { in.CampaignBudget = false }, "needs campaignBudget true"},
		"chosen placements":   {func(in *CampaignInput) { in.Placements = Placement{} }, "needs advantagePlacements true"},
		"no targeting":        {func(in *CampaignInput) { in.Targeting = nil }, "needs targeting.advantageAudience true"},
		"audience off":        {func(in *CampaignInput) { in.Targeting.AdvantageAudience = &off }, "needs targeting.advantageAudience true"},
		"device":              {func(in *CampaignInput) { in.Targeting.DevicePlatforms = []string{"mobile"} }, "cannot be combined with targeting.devicePlatforms"},
		"operating system":    {func(in *CampaignInput) { in.Targeting.UserOS = []string{"iOS"} }, "cannot be combined with targeting.devicePlatforms"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newAdSetsServer(t, nil)
			in := advantagePlusInput(0)
			tc.change(&in)
			r, err := biddingClient(s.URL, 100).CreateCampaign(context.Background(), in)
			var refusal *domain.PreflightRefusal
			if r != nil || !errors.As(err, &refusal) || !strings.Contains(err.Error(), "metaConfig.advantagePlus: ") || !strings.Contains(err.Error(), tc.want) || len(s.sent("")) != 0 {
				t.Errorf("result %v, error %v, requests %v", r, err, s.sent(""))
			}
		})
	}
	// With several ad sets their audiences count, not the campaign-level one, and any of them is checked.
	in := advantagePlusInput(3)
	in.AdSets[2].Targeting = nil
	if err := CheckAdvantagePlus(in); err == nil || !strings.Contains(err.Error(), "on at least one ad set") {
		t.Errorf("no ad set with the audience: %v", err)
	}
	in = advantagePlusInput(3)
	in.AdSets[0].Targeting = &AudienceTargeting{DevicePlatforms: []string{"mobile"}}
	if err := CheckAdvantagePlus(in); err == nil || !strings.Contains(err.Error(), "limit the placements") {
		t.Errorf("a device on another ad set: %v", err)
	}
}

// Leads count through a form, a website conversion event or a custom conversion.
func TestCheckAdvantagePlus_Leads(t *testing.T) {
	for name, change := range map[string]func(*CampaignInput){
		"form":              func(in *CampaignInput) { in.LeadFormID = "5550001" },
		"event":             func(in *CampaignInput) { in.ConversionEvent = "LEAD" },
		"custom conversion": func(in *CampaignInput) { in.CustomConversionID = "42" },
	} {
		in := advantagePlusInput(0)
		in.Objective = " Leads "
		change(&in)
		if err := CheckAdvantagePlus(in); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestGetAdvantageState_InvalidIDSendsNothing(t *testing.T) {
	s := newAdSetsServer(t, nil)
	for _, id := range []string{"", "12/34", "12?fields=x"} {
		if _, err := biddingClient(s.URL, 100).GetAdvantageState(context.Background(), id); !errors.Is(err, ErrInvalidCampaignID) {
			t.Errorf("%q: %v", id, err)
		}
	}
	if got := s.sent(""); len(got) != 0 {
		t.Errorf("requests: %v", got)
	}
}
