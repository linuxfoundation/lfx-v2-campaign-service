// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	connserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_connections/server"
	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// linkedInNamesUpstream answers the audience read's adAnalytics requests like
// linkedInAudienceUpstream (one element per pivot: industry urn:li:industry:4, country
// urn:li:geo:103644278) and serves adTargetingEntities?q=urns with namesStatus/namesBody,
// counting those calls apart.
type linkedInNamesUpstream struct {
	mu          sync.Mutex
	namesStatus int
	namesBody   string
	namesDelay  time.Duration
	nameCalls   int
	nameQueries []string
}

func (u *linkedInNamesUpstream) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if id, ok := strings.CutPrefix(r.URL.Path, "/adAccounts/"); ok {
			_, _ = fmt.Fprintf(w, `{"id":%s,"currency":"USD"}`, id)
			return
		}
		if r.URL.Path == "/adTargetingEntities" {
			u.mu.Lock()
			u.nameCalls++
			u.nameQueries = append(u.nameQueries, r.URL.RawQuery)
			status, body, delay := u.namesStatus, u.namesBody, u.namesDelay
			u.mu.Unlock()
			if delay > 0 {
				select {
				case <-time.After(delay):
				case <-r.Context().Done():
					return
				}
			}
			if status != 0 {
				w.WriteHeader(status)
			}
			_, _ = io.WriteString(w, body)
			return
		}
		value := "urn:li:function:8"
		switch {
		case strings.Contains(r.URL.RawQuery, "MEMBER_SENIORITY"):
			value = "urn:li:seniority:5"
		case strings.Contains(r.URL.RawQuery, "MEMBER_INDUSTRY"):
			value = "urn:li:industry:4"
		case strings.Contains(r.URL.RawQuery, "MEMBER_COMPANY_SIZE"):
			value = "SIZE_11_TO_50"
		case strings.Contains(r.URL.RawQuery, "MEMBER_COUNTRY_V2"):
			value = "urn:li:geo:103644278"
		}
		_, _ = fmt.Fprintf(w, `{"elements":[{"pivotValues":[%q],"impressions":100,"clicks":5,"costInLocalCurrency":"2.5"}]}`, value)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (u *linkedInNamesUpstream) calls() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.nameCalls
}

const linkedInNamesOK = `{"elements":[
	{"urn":"urn:li:industry:4","facetUrn":"urn:li:adTargetingFacet:industries","name":"Software Development"},
	{"urn":"urn:li:geo:103644278","facetUrn":"urn:li:adTargetingFacet:locations","name":"United States"}
]}`

func readNamedAudience(t *testing.T, d *LinkedInDispatcher) map[string]model.LinkedInAudienceBucket {
	t.Helper()
	ai, err := d.ReadLinkedInAudienceInsights(context.Background(), "proj", model.ProviderLinkedInAds,
		model.MetricsWindowLast30Days, ownScope(`{"campaignId":"555","accountId":"123456789"}`))
	if err != nil {
		t.Fatalf("ReadLinkedInAudienceInsights: %v (a name lookup must never fail the read)", err)
	}
	if len(ai.Buckets) != 5 {
		t.Fatalf("buckets = %+v, want 5", ai.Buckets)
	}
	out := map[string]model.LinkedInAudienceBucket{}
	for _, b := range ai.Buckets {
		out[b.Dimension] = b
	}
	return out
}

// With the flag on, industry and country buckets carry LinkedIn's names from ONE q=urns request,
// the other three dimensions carry none, and a second read is served from the cache.
func TestLinkedIn_ReadAudience_NamesIndustryAndCountry(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsAudienceValueNamesEnabled, "true")
	up := &linkedInNamesUpstream{namesBody: linkedInNamesOK}
	d := linkedInAudienceDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, up.server(t).URL)

	got := readNamedAudience(t, d)
	if got["industry"].ValueName != "Software Development" || got["country"].ValueName != "United States" {
		t.Errorf("industry/country names = %q / %q", got["industry"].ValueName, got["country"].ValueName)
	}
	for _, dim := range []string{"job_function", "seniority", "company_size"} {
		if got[dim].ValueName != "" {
			t.Errorf("%s bucket named %q; only industry and country are looked up", dim, got[dim].ValueName)
		}
	}
	if up.calls() != 1 {
		t.Fatalf("name lookups = %d, want 1", up.calls())
	}
	want := "q=urns&queryVersion=QUERY_USES_URNS&urns=List(urn%3Ali%3Aindustry%3A4,urn%3Ali%3Ageo%3A103644278)"
	if up.nameQueries[0] != want {
		t.Errorf("lookup query\n got %s\nwant %s", up.nameQueries[0], want)
	}

	again := readNamedAudience(t, d)
	if again["industry"].ValueName != "Software Development" || up.calls() != 1 {
		t.Errorf("second read: industry %q after %d lookups, want the cached name and no new lookup", again["industry"].ValueName, up.calls())
	}
}

// Flag off (unset or anything but "true"): no lookup and no names, the read as it was.
func TestLinkedIn_ReadAudience_NamesOffByDefault(t *testing.T) {
	for _, flag := range []string{"", "false", "TRUE", "1"} {
		t.Run("flag="+flag, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsAudienceValueNamesEnabled, flag)
			up := &linkedInNamesUpstream{namesBody: linkedInNamesOK}
			d := linkedInAudienceDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, up.server(t).URL)
			got := readNamedAudience(t, d)
			for dim, b := range got {
				if b.ValueName != "" {
					t.Errorf("%s bucket named %q with the flag %q", dim, b.ValueName, flag)
				}
			}
			if up.calls() != 0 {
				t.Errorf("name lookups = %d with the flag %q, want 0", up.calls(), flag)
			}
		})
	}
}

// A failed or slow lookup leaves the values unnamed and the read whole, and is not cached: the
// next read asks again.
func TestLinkedIn_ReadAudience_FailedNameLookupNeverFailsTheRead(t *testing.T) {
	old := linkedInAudienceNamesTimeout
	linkedInAudienceNamesTimeout = 50 * time.Millisecond
	t.Cleanup(func() { linkedInAudienceNamesTimeout = old })
	t.Setenv(constants.EnvLinkedInAdsAudienceValueNamesEnabled, "true")

	cases := map[string]*linkedInNamesUpstream{
		"429":         {namesStatus: http.StatusTooManyRequests, namesBody: `{"message":"throttled"}`},
		"500":         {namesStatus: http.StatusInternalServerError, namesBody: `{}`},
		"no elements": {namesBody: `{}`},
		"not json":    {namesBody: `<html>`},
		"slow":        {namesBody: linkedInNamesOK, namesDelay: 2 * time.Second},
	}
	for name, up := range cases {
		t.Run(name, func(t *testing.T) {
			d := linkedInAudienceDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, up.server(t).URL)
			got := readNamedAudience(t, d)
			if got["industry"].ValueName != "" || got["country"].ValueName != "" {
				t.Errorf("names = %q / %q after a failed lookup, want none", got["industry"].ValueName, got["country"].ValueName)
			}
			if got["industry"].Value != "urn:li:industry:4" || got["industry"].Impressions != 100 {
				t.Errorf("industry bucket = %+v, want the read's own counters", got["industry"])
			}
			before := up.calls()
			readNamedAudience(t, d)
			if up.calls() != before+1 {
				t.Errorf("lookups %d -> %d; a failure must not be cached", before, up.calls())
			}
		})
	}
}

// A URN LinkedIn does not name stays unnamed and is cached as such, so it is not asked for again.
func TestLinkedIn_ReadAudience_UnnamedURNIsCached(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsAudienceValueNamesEnabled, "true")
	up := &linkedInNamesUpstream{namesBody: `{"elements":[
		{"urn":"urn:li:industry:4","name":"Software Development"},
		{"urn":"urn:li:geo:999","name":"Not asked for"}
	]}`}
	d := linkedInAudienceDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, up.server(t).URL)

	got := readNamedAudience(t, d)
	if got["industry"].ValueName != "Software Development" || got["country"].ValueName != "" {
		t.Errorf("names = %q / %q", got["industry"].ValueName, got["country"].ValueName)
	}
	readNamedAudience(t, d)
	if up.calls() != 1 {
		t.Errorf("lookups = %d, want 1: the unnamed country is cached", up.calls())
	}
}

func TestTargetingNameCache_ExpiresAndBounds(t *testing.T) {
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	c := newTargetingNameCache()
	c.now = func() time.Time { return now }
	c.put("urn:li:industry:4", "Software Development")
	if name, ok := c.get("urn:li:industry:4"); !ok || name != "Software Development" {
		t.Fatalf("get = %q, %v", name, ok)
	}
	c.put("urn:li:geo:7", "")
	now = now.Add(targetingUnnamedTTL)
	if _, ok := c.get("urn:li:geo:7"); ok {
		t.Error("an unnamed entry is still served at targetingUnnamedTTL")
	}
	if _, ok := c.get("urn:li:industry:4"); !ok {
		t.Error("a name expired at targetingUnnamedTTL; it lives for targetingNameTTL")
	}
	now = now.Add(targetingNameTTL)
	if _, ok := c.get("urn:li:industry:4"); ok {
		t.Error("an entry at its TTL is still served")
	}
	for i := range targetingNameMaxEntries + 10 {
		c.put(fmt.Sprintf("urn:li:geo:%d", i+1), "x")
	}
	if n := len(c.entries); n > targetingNameMaxEntries {
		t.Errorf("entries = %d, want at most %d", n, targetingNameMaxEntries)
	}
	var nilCache *targetingNameCache
	nilCache.put("urn:li:geo:1", "x")
	if _, ok := nilCache.get("urn:li:geo:1"); ok {
		t.Error("a nil cache served an entry")
	}
}

// End to end through the service and the generated HTTP response body: with the flag on, the
// wire JSON carries value_name on the industry and country buckets and nowhere else.
func TestLinkedIn_ReadAudience_ValueNameOnTheWire(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsAudienceValueNamesEnabled, "true")
	up := &linkedInNamesUpstream{namesBody: linkedInNamesOK}
	d := linkedInAudienceDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, up.server(t).URL)
	o := service.NewOrchestrator(monitorScopeCampaigns{live: map[string][]model.ProjectCampaignScope{
		"proj": ownScope(`{"campaignId":"555","accountId":"123456789"}`),
	}}, nil, map[model.Provider]service.PlatformDispatcher{model.ProviderLinkedInAds: d})
	svc := linkedInMonitorService(o)

	res, err := svc.GetLinkedinAdsAudience(context.Background(), &conn.GetLinkedinAdsAudiencePayload{ProjectID: "proj"})
	if err != nil {
		t.Fatalf("GetLinkedinAdsAudience: %v", err)
	}
	raw, err := json.Marshal(connserver.NewGetLinkedinAdsAudienceResponseBody(res))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var body struct {
		Buckets []map[string]any `json:"buckets"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || len(body.Buckets) != 5 {
		t.Fatalf("body %s: %v", raw, err)
	}
	want := map[string]string{"industry": "Software Development", "country": "United States"}
	for _, b := range body.Buckets {
		dim, _ := b["dimension"].(string)
		name, has := b["value_name"]
		if w, ok := want[dim]; ok {
			if name != w {
				t.Errorf("%s value_name = %v, want %q", dim, name, w)
			}
		} else if has {
			t.Errorf("%s bucket carries value_name %v on the wire", dim, name)
		}
	}
}

// Concurrent reads that miss the same URNs share one lookup.
func TestLinkedIn_ReadAudience_ConcurrentMissesShareOneLookup(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsAudienceValueNamesEnabled, "true")
	up := &linkedInNamesUpstream{namesBody: linkedInNamesOK, namesDelay: 300 * time.Millisecond}
	d := linkedInAudienceDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, up.server(t).URL)

	var wg sync.WaitGroup
	got := make([]map[string]model.LinkedInAudienceBucket, 3)
	for i := range got {
		wg.Go(func() { got[i] = readNamedAudience(t, d) })
	}
	wg.Wait()
	for i, g := range got {
		if g["industry"].ValueName != "Software Development" {
			t.Errorf("read %d: industry %q", i, g["industry"].ValueName)
		}
	}
	if up.calls() != 1 {
		t.Errorf("name lookups = %d for 3 concurrent reads, want 1", up.calls())
	}
}

// The account currency is read before the optional names, so a slow lookup that runs the
// request out of time cannot cost the read its currency.
func TestLinkedIn_ReadAudience_SlowNamesDoNotCostTheCurrency(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsAudienceValueNamesEnabled, "true")
	up := &linkedInNamesUpstream{namesBody: linkedInNamesOK, namesDelay: 5 * time.Second}
	d := linkedInAudienceDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, up.server(t).URL)

	ctx, cancel := context.WithTimeout(context.Background(), 750*time.Millisecond)
	defer cancel()
	ai, err := d.ReadLinkedInAudienceInsights(ctx, "proj", model.ProviderLinkedInAds,
		model.MetricsWindowLast30Days, ownScope(`{"campaignId":"555","accountId":"123456789"}`))
	if err != nil {
		t.Fatalf("ReadLinkedInAudienceInsights: %v", err)
	}
	if ai.AccountCurrency != "USD" {
		t.Errorf("account currency = %q, want USD: the name lookup must not spend its budget", ai.AccountCurrency)
	}
	for _, b := range ai.Buckets {
		if b.ValueName != "" {
			t.Errorf("%s named %q by a lookup that never answered", b.Dimension, b.ValueName)
		}
	}
}
