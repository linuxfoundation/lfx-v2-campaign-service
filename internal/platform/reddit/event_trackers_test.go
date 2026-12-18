// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

func TestValidateEventTrackers(t *testing.T) {
	long := "https://t.example/" + strings.Repeat("a", MaxEventTrackerURLRunes)
	many := make([]EventTracker, MaxEventTrackers+1)
	for i := range many {
		many[i] = EventTracker{Type: "CLICK", URL: "https://t.example/"}
	}
	for _, tc := range []struct {
		name     string
		in       []EventTracker
		wantType string
		errHas   string
	}{
		{"none", nil, "", ""},
		{"a click tracker", []EventTracker{{Type: "click", URL: "https://ad.doubleclick.net/x?a=1"}}, "CLICK", ""},
		{"a view tracker", []EventTracker{{Type: " VIEW ", URL: "https://pixel.example/i"}}, "VIEW", ""},
		{"an unknown type", []EventTracker{{Type: "IMPRESSION", URL: "https://t.example/"}}, "", "CLICK or VIEW"},
		{"no URL", []EventTracker{{Type: "CLICK"}}, "", "required"},
		{"http", []EventTracker{{Type: "CLICK", URL: "http://t.example/"}}, "", "https"},
		{"relative", []EventTracker{{Type: "CLICK", URL: "/t"}}, "", "https"},
		{"credentials", []EventTracker{{Type: "CLICK", URL: "https://u:p@t.example/"}}, "", "credentials"},
		{"too long", []EventTracker{{Type: "CLICK", URL: long}}, "", "longer than"},
		{"too many", many, "", "at most"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateEventTrackers(tc.in)
			if tc.errHas != "" {
				if err == nil || !strings.Contains(err.Error(), tc.errHas) {
					t.Fatalf("err = %v, want one naming %q", err, tc.errHas)
				}
				if strings.Contains(err.Error(), "u:p") {
					t.Fatalf("err %q quotes the URL", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if tc.wantType != "" && got[0].Type != tc.wantType {
				t.Fatalf("type = %q, want %q", got[0].Type, tc.wantType)
			}
		})
	}
}

func TestHostInDomains(t *testing.T) {
	domains := []string{"doubleclick.net", "*.flashtalking.com", "Pixel.Example."}
	for host, want := range map[string]bool{
		"doubleclick.net": true, "ad.doubleclick.net": true, "AD.DOUBLECLICK.NET": true,
		"evildoubleclick.net": false, "doubleclick.net.evil.com": false,
		"servedby.flashtalking.com": true, "pixel.example": true, "other.example": false,
	} {
		if got := hostInDomains(host, domains); got != want {
			t.Errorf("hostInDomains(%q) = %v, want %v", host, got, want)
		}
	}
}

// trackerCreateServer answers a whole PostURL create plus GET /third_party_trackers, recording
// every request and the ad bodies.
func trackerCreateServer(t *testing.T) (*Client, func() ([]string, []map[string]any)) {
	t.Helper()
	return trackerCreateServerWith(t, http.StatusOK, `{"data":{"click_tracker_domains":["doubleclick.net"],"impression_tracker_domains":["pixel.example"]}}`)
}

// trackerCreateServerWith is trackerCreateServer answering /third_party_trackers with status and body.
func trackerCreateServerWith(t *testing.T, domainsStatus int, domainsBody string) (*Client, func() ([]string, []map[string]any)) {
	t.Helper()
	var mu sync.Mutex
	var calls []string
	var ads []map[string]any
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
	}))
	t.Cleanup(tok.Close)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		mu.Unlock()
		var env struct {
			Data map[string]any `json:"data"`
		}
		_ = json.NewDecoder(r.Body).Decode(&env)
		switch {
		case strings.HasSuffix(r.URL.Path, "/third_party_trackers"):
			w.WriteHeader(domainsStatus)
			_, _ = w.Write([]byte(domainsBody))
		case strings.HasSuffix(r.URL.Path, "/ad_accounts/t2_test") && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "t2_test"}})
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "camp_1"}})
		case strings.HasSuffix(r.URL.Path, "/ad_groups"):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "ag_1"}})
		case strings.HasSuffix(r.URL.Path, "/ads"):
			mu.Lock()
			ads = append(ads, env.Data)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "ad_1"}})
		default:
			http.Error(w, "unexpected", http.StatusNotFound)
		}
	}))
	t.Cleanup(api.Close)
	c := NewClient(testCreds, testAccount, WithBaseURL(api.URL+"/api/v3"), WithTokenURL(tok.URL), WithNowFunc(fixedRedditClock()))
	return c, func() ([]string, []map[string]any) {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), calls...), append([]map[string]any(nil), ads...)
	}
}

func TestCreateCampaign_SendsEventTrackersOnTheAd(t *testing.T) {
	c, got := trackerCreateServer(t)
	in := validRedditInput()
	in.PostURL = "https://www.reddit.com/r/kubernetes/comments/abc123/post/"
	in.EventTrackers = []EventTracker{{Type: "click", URL: "https://ad.doubleclick.net/c?x=1"}, {Type: "VIEW", URL: "https://pixel.example/v"}}
	if _, err := c.CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	_, ads := got()
	if len(ads) != 1 {
		t.Fatalf("ads = %v, want one", ads)
	}
	trackers, _ := json.Marshal(ads[0]["event_trackers"])
	if want := `[{"type":"CLICK","url":"https://ad.doubleclick.net/c?x=1"},{"type":"VIEW","url":"https://pixel.example/v"}]`; string(trackers) != want {
		t.Fatalf("event_trackers = %s, want %s", trackers, want)
	}
}

func TestCreateCampaign_NoEventTrackersSendsNone(t *testing.T) {
	c, got := trackerCreateServer(t)
	in := validRedditInput()
	in.PostURL = "https://www.reddit.com/r/kubernetes/comments/abc123/post/"
	if _, err := c.CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	calls, ads := got()
	if _, present := ads[0]["event_trackers"]; present {
		t.Fatalf("ad = %v, want no event_trackers", ads[0])
	}
	for _, call := range calls {
		if strings.HasSuffix(call, "/third_party_trackers") {
			t.Fatal("read the tracker domains for a create with no trackers")
		}
	}
}

// A tracker Reddit would refuse is refused after the domains read and before any write; a bad
// shape before any request at all.
func TestCreateCampaign_RefusesTrackersBeforeAnyWrite(t *testing.T) {
	for _, tc := range []struct {
		name      string
		trackers  []EventTracker
		wantCalls int
	}{
		{"a bad shape", []EventTracker{{Type: "CLICK", URL: "http://ad.doubleclick.net/"}}, 0},
		{"a click tracker off the click domains", []EventTracker{{Type: "CLICK", URL: "https://pixel.example/c"}}, 1},
		{"a view tracker off the impression domains", []EventTracker{{Type: "VIEW", URL: "https://evil.example/v"}}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, got := trackerCreateServer(t)
			in := validRedditInput()
			in.PostURL = "https://www.reddit.com/r/kubernetes/comments/abc123/post/"
			in.EventTrackers = tc.trackers
			_, err := c.CreateCampaign(context.Background(), in)
			var refusal *domain.PreflightRefusal
			if !errors.As(err, &refusal) {
				t.Fatalf("err = %v, want a preflight refusal", err)
			}
			calls, _ := got()
			if len(calls) != tc.wantCalls {
				t.Fatalf("requests = %v, want %d (the domains read at most)", calls, tc.wantCalls)
			}
		})
	}
}

// One ad per variant (#549 gap 6) carries the trackers on every ad too.
func TestAdPerVariant_SendsEventTrackersOnEveryAd(t *testing.T) {
	a := &variantAPI{}
	in := variantInput(2)
	in.EventTrackers = []EventTracker{{Type: "CLICK", URL: "https://ad.doubleclick.net/c"}}
	if _, err := a.client(t).CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	a.lock(t)
	if len(a.ads) != 2 {
		t.Fatalf("ads = %d, want 2", len(a.ads))
	}
	for i, ad := range a.ads {
		trackers, _ := json.Marshal(ad["event_trackers"])
		if string(trackers) != `[{"type":"CLICK","url":"https://ad.doubleclick.net/c"}]` {
			t.Fatalf("ad %d event_trackers = %s", i, trackers)
		}
	}
}

// A domains read that fails or cannot be read fails the create with an error that is not a
// caller refusal, after that one read and before any write. A list Reddit leaves out is empty:
// it refuses only trackers of its type.
func TestCreateCampaign_TrackerDomainsReadFailure(t *testing.T) {
	click := []EventTracker{{Type: "CLICK", URL: "https://ad.doubleclick.net/c"}}
	for _, tc := range []struct {
		name        string
		status      int
		body        string
		wantRefusal bool
		wantOK      bool
	}{
		{"a server error", http.StatusInternalServerError, `{"error":"boom"}`, false, false},
		{"data not an object", http.StatusOK, `{"data":["doubleclick.net"]}`, false, false},
		{"data null", http.StatusOK, `{"data":null}`, false, false},
		{"no lists at all", http.StatusOK, `{"data":{}}`, true, false},
		{"only the click list", http.StatusOK, `{"data":{"click_tracker_domains":["doubleclick.net"]}}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, got := trackerCreateServerWith(t, tc.status, tc.body)
			in := validRedditInput()
			in.PostURL = "https://www.reddit.com/r/kubernetes/comments/abc123/post/"
			in.EventTrackers = click
			_, err := c.CreateCampaign(context.Background(), in)
			calls, _ := got()
			if tc.wantOK {
				if err != nil {
					t.Fatalf("CreateCampaign: %v", err)
				}
				return
			}
			var refusal *domain.PreflightRefusal
			if err == nil || errors.As(err, &refusal) != tc.wantRefusal {
				t.Fatalf("err = %v, want refusal=%v", err, tc.wantRefusal)
			}
			if len(calls) != 1 || !strings.HasSuffix(calls[0], "/third_party_trackers") {
				t.Fatalf("requests = %v, want only the domains read", calls)
			}
		})
	}
}
