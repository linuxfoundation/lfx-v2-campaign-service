// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
)

type mockRedditTargetingDispatcher struct {
	res       *model.RedditTargetingOptions
	err       error
	notCalled bool
	calls     int
	got       model.RedditTargetingQuery
}

func (m *mockRedditTargetingDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

func (m *mockRedditTargetingDispatcher) SearchRedditTargeting(_ context.Context, _ string, _ model.Provider, q model.RedditTargetingQuery) (*model.RedditTargetingOptions, bool, error) {
	m.calls++
	m.got = q
	return m.res, !m.notCalled, m.err
}

// The design's kind enum mirrors reddit.TargetingSearchKinds.
func TestRedditTargetingSearchKindsMatchTheDesign(t *testing.T) {
	if got := reddit.TargetingSearchKinds(); !slices.Equal(got, []string{"location", "interest"}) {
		t.Fatalf("reddit.TargetingSearchKinds() = %v; update design/reddit_ads_lookups.go with it", got)
	}
}

// A bad search is a 400 before the dispatcher (and so Reddit) is reached.
func TestSearchRedditAdsTargeting_BadParamsAre400BeforeAnyCall(t *testing.T) {
	for _, tc := range []struct {
		name string
		p    conn.SearchRedditAdsTargetingPayload
	}{
		{"unknown type", conn.SearchRedditAdsTargetingPayload{Type: "community", Limit: 25}},
		{"location without country", conn.SearchRedditAdsTargetingPayload{Type: "location", Limit: 25}},
		{"location, unassigned country", conn.SearchRedditAdsTargetingPayload{Type: "location", Country: strp("ZZ"), Limit: 25}},
		{"interest with country", conn.SearchRedditAdsTargetingPayload{Type: "interest", Country: strp("US"), Limit: 25}},
		{"blank query", conn.SearchRedditAdsTargetingPayload{Type: "interest", Query: strp("  "), Limit: 25}},
		{"control character in query", conn.SearchRedditAdsTargetingPayload{Type: "interest", Query: strp("a\tb"), Limit: 25}},
		{"limit over 100", conn.SearchRedditAdsTargetingPayload{Type: "interest", Limit: 101}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &mockRedditTargetingDispatcher{}
			p := tc.p
			p.ProjectID = "cncf"
			_, err := redditLookupService(d).SearchRedditAdsTargeting(context.Background(), &p)
			if errCode(err) != "400" || d.calls != 0 {
				t.Fatalf("err = %T %v (calls %d), want 400 and no dispatcher call", err, err, d.calls)
			}
		})
	}
}

func TestSearchRedditAdsTargeting_MapsEveryField(t *testing.T) {
	d := &mockRedditTargetingDispatcher{res: &model.RedditTargetingOptions{Truncated: true, Options: []model.RedditTargetingOption{
		{ID: "US-VA", Name: "Virginia", Kind: "region", Country: "US", Region: "VA"},
		{ID: "US:4791259", Name: "Virginia Beach, Virginia, United States", Kind: "city", Country: "US", Region: "VA", DMA: i64(544)},
	}}}
	p := &conn.SearchRedditAdsTargetingPayload{ProjectID: "cncf", Type: "location", Country: strp("us"), Query: strp("virginia"), Limit: 2}
	res, err := redditLookupService(d).SearchRedditAdsTargeting(context.Background(), p)
	if err != nil {
		t.Fatalf("SearchRedditAdsTargeting: %v", err)
	}
	if res.Type != "location" || res.OptionCount != 2 || !res.Truncated {
		t.Fatalf("res = %+v", res)
	}
	if o := res.Options[0]; o.ID != "US-VA" || *o.Kind != "region" || *o.Country != "US" || *o.Region != "VA" || o.Dma != nil {
		t.Errorf("first = %+v", o)
	}
	if o := res.Options[1]; o.Dma == nil || *o.Dma != 544 {
		t.Errorf("second = %+v", o)
	}
	if d.got.Kind != "location" || *d.got.Country != "us" || *d.got.Query != "virginia" || d.got.Limit != 2 {
		t.Errorf("dispatcher got %+v", d.got)
	}
}

// An interest answer carries no location fields, and an empty answer is an empty array.
func TestSearchRedditAdsTargeting_InterestHasNoLocationFields(t *testing.T) {
	d := &mockRedditTargetingDispatcher{res: &model.RedditTargetingOptions{Options: []model.RedditTargetingOption{{ID: "technology_v3", Name: "Technology"}}}}
	res, err := redditLookupService(d).SearchRedditAdsTargeting(context.Background(), &conn.SearchRedditAdsTargetingPayload{ProjectID: "cncf", Type: "interest", Limit: 25})
	if err != nil || res.OptionCount != 1 {
		t.Fatalf("(%+v, %v)", res, err)
	}
	if o := res.Options[0]; o.Kind != nil || o.Country != nil || o.Region != nil || o.Dma != nil {
		t.Errorf("interest option = %+v, want no location fields", o)
	}
	d.res = &model.RedditTargetingOptions{Options: []model.RedditTargetingOption{}}
	res, err = redditLookupService(d).SearchRedditAdsTargeting(context.Background(), &conn.SearchRedditAdsTargetingPayload{ProjectID: "cncf", Type: "interest", Limit: 25})
	if err != nil || res.Options == nil || res.OptionCount != 0 {
		t.Fatalf("got (%+v, %v), want an empty, non-nil list", res, err)
	}
}

// The deployment gate and a missing capability are 400; a refused search from the dispatcher is
// 400; an untrustworthy answer is 503 with no upstream text.
func TestSearchRedditAdsTargeting_ErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"flag off", fmt.Errorf("disabled: %w", domain.ErrTargetingLookupUnsupported), "400"},
		{"refused search", fmt.Errorf("%w: x", domain.ErrTargetingQueryInvalid), "400"},
		{"malformed upstream", fmt.Errorf("list reddit interests: %w", reddit.ErrTargetingListMalformed), "503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &mockRedditTargetingDispatcher{err: tc.err, notCalled: true}
			_, err := redditLookupService(d).SearchRedditAdsTargeting(context.Background(), &conn.SearchRedditAdsTargetingPayload{ProjectID: "cncf", Type: "interest", Limit: 25})
			if errCode(err) != tc.want || d.calls != 1 {
				t.Fatalf("err = %T %v (calls %d), want %s", err, err, d.calls, tc.want)
			}
		})
	}
	_, err := lookupService(&mockLookupDispatcher{}).SearchRedditAdsTargeting(context.Background(), &conn.SearchRedditAdsTargetingPayload{ProjectID: "cncf", Type: "interest", Limit: 25})
	if errCode(err) != "400" {
		t.Fatalf("err = %T %v, want 400 for a platform with no targeting search", err, err)
	}
}

func TestReadRedditTargeting_NilResultIsAnError(t *testing.T) {
	for name, res := range map[string]*model.RedditTargetingOptions{"nil result": nil, "nil options": {}} {
		o := &Orchestrator{dispatchers: map[model.Provider]PlatformDispatcher{model.ProviderRedditAds: &mockRedditTargetingDispatcher{res: res}}}
		if _, err := o.ReadRedditTargeting(context.Background(), "cncf", model.ProviderRedditAds, model.RedditTargetingQuery{Kind: "interest"}); err == nil {
			t.Errorf("%s: must not be reported as an empty answer", name)
		}
	}
}

// Only a search that reached Reddit is recorded: not the gate, not a cache hit.
func TestReadRedditTargeting_RecordsOnlyCallsThatReachedReddit(t *testing.T) {
	empty := &model.RedditTargetingOptions{Options: []model.RedditTargetingOption{}}
	for _, tc := range []struct {
		name string
		d    *mockRedditTargetingDispatcher
		want int
	}{
		{"flag off", &mockRedditTargetingDispatcher{err: domain.ErrTargetingLookupUnsupported, notCalled: true}, 0},
		{"cache hit", &mockRedditTargetingDispatcher{res: empty, notCalled: true}, 0},
		{"success", &mockRedditTargetingDispatcher{res: empty}, 1},
		{"upstream failure", &mockRedditTargetingDispatcher{err: errors.New("reddit 500")}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recordingMetrics{}
			o := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{model.ProviderRedditAds: tc.d})
			o.SetMetrics(rec)
			_, _ = o.ReadRedditTargeting(context.Background(), "cncf", model.ProviderRedditAds, model.RedditTargetingQuery{Kind: "interest"})
			if got := len(rec.upstream); got != tc.want {
				t.Errorf("recorded %d upstream call(s), want %d", got, tc.want)
			}
		})
	}
}
