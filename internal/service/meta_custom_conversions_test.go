// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
)

type mockMetaCustomConversionDispatcher struct {
	deadline  time.Time
	res       *model.MetaCustomConversions
	err       error
	notCalled bool
	calls     int
}

func (m *mockMetaCustomConversionDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

func (m *mockMetaCustomConversionDispatcher) ListMetaCustomConversions(ctx context.Context, _ string, _ model.Provider) (*model.MetaCustomConversions, bool, error) {
	m.calls++
	m.deadline, _ = ctx.Deadline()
	return m.res, !m.notCalled, m.err
}

// Every field is mapped, last_fired_time as RFC 3339 UTC, what Meta did not report stays absent
// (an unknown boolean included), archived rows are kept, and the rows are sorted by name ignoring
// case, then id.
func TestListMetaCustomConversions_MapsAndSorts(t *testing.T) {
	fired := time.Date(2026, 12, 1, 9, 30, 0, 0, time.FixedZone("PST", -8*3600))
	d := &mockMetaCustomConversionDispatcher{res: &model.MetaCustomConversions{AccountID: "act_777", CustomConversions: []model.MetaCustomConversion{
		{ID: "9", Name: "zeta", Archived: new(true)},
		{ID: "3", Name: "Alpha", EventType: new("LEAD"), PixelID: new("4242"), LastFiredTime: &fired, Archived: new(false), Unavailable: new(true)},
		{ID: "2", Name: "alpha"},
	}}}
	res, err := metaLookupService(d).ListMetaCustomConversions(context.Background(), &conn.ListMetaCustomConversionsPayload{ProjectID: "cncf"})
	if err != nil {
		t.Fatalf("ListMetaCustomConversions: %v", err)
	}
	want := &conn.MetaCustomConversions{AccountID: "act_777", CustomConversionCount: 3, CustomConversions: []*conn.MetaCustomConversion{
		{ID: "2", Name: "alpha"},
		{ID: "3", Name: "Alpha", CustomEventType: new("LEAD"), PixelID: new("4242"), LastFiredTime: new("2026-12-01T17:30:00Z"), IsArchived: new(false), IsUnavailable: new(true)},
		{ID: "9", Name: "zeta", IsArchived: new(true)},
	}}
	if !reflect.DeepEqual(res, want) {
		got, _ := json.Marshal(res)
		t.Fatalf("res = %s", got)
	}
}

// An account with no custom conversion is an empty array, never null.
func TestListMetaCustomConversions_EmptyIsAnEmptyArray(t *testing.T) {
	d := &mockMetaCustomConversionDispatcher{res: &model.MetaCustomConversions{AccountID: "act_1", CustomConversions: []model.MetaCustomConversion{}}}
	res, err := metaLookupService(d).ListMetaCustomConversions(context.Background(), &conn.ListMetaCustomConversionsPayload{ProjectID: "cncf"})
	if err != nil || res.CustomConversions == nil || res.CustomConversionCount != 0 {
		t.Fatalf("= %+v, %v; want an empty, non-nil list", res, err)
	}
}

// The reserved LF scope is refused before the dispatcher is asked.
func TestListMetaCustomConversions_RefusesTheSystemScope(t *testing.T) {
	d := &mockMetaCustomConversionDispatcher{}
	if _, err := metaLookupService(d).ListMetaCustomConversions(context.Background(), &conn.ListMetaCustomConversionsPayload{ProjectID: model.SystemProjectID}); err == nil || d.calls != 0 {
		t.Fatalf("err=%v calls=%d, want a refusal and no call", err, d.calls)
	}
}

// The connection-state arms are the custom-audience read's: no connection 404, unusable 400, an
// upstream failure (the too-large bound included) 503, the LF system row 500.
func TestListMetaCustomConversions_ClassifiesFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"no connection", domain.ErrNotFound, "404"},
		{"unusable", fmt.Errorf("%w: no ad account", domain.ErrConnectionNotUsable), "400"},
		{"upstream", errors.New("meta: 500"), "503"},
		{"more custom conversions than the read lists", fmt.Errorf("list: %w", meta.ErrCustomConversionListTooLarge), "503"},
		{"the LF system row is unusable", fmt.Errorf("%w: no ad account", domain.ErrSystemConnectionNotUsable), "500"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &mockMetaCustomConversionDispatcher{err: tc.err, notCalled: tc.want == "404" || tc.want == "400"}
			_, err := metaLookupService(d).ListMetaCustomConversions(context.Background(), &conn.ListMetaCustomConversionsPayload{ProjectID: "cncf"})
			var got string
			var nf *conn.NotFoundError
			var bad *conn.BadRequestError
			var su *conn.ConnServiceUnavailableError
			var ise *conn.InternalServerError
			switch {
			case errors.As(err, &ise):
				got = ise.Code
			case errors.As(err, &nf):
				got = nf.Code
			case errors.As(err, &bad):
				got = bad.Code
			case errors.As(err, &su):
				got = su.Code
			}
			if got != tc.want {
				t.Fatalf("err = %T %v, want %s", err, err, tc.want)
			}
		})
	}
}

// A platform whose dispatcher cannot list custom conversions is a 400, not a 503.
func TestListMetaCustomConversions_UnsupportedPlatform(t *testing.T) {
	_, err := metaLookupService(&mockLookupDispatcher{}).ListMetaCustomConversions(context.Background(), &conn.ListMetaCustomConversionsPayload{ProjectID: "cncf"})
	var bad *conn.BadRequestError
	if !errors.As(err, &bad) {
		t.Fatalf("err = %T %v, want a 400", err, err)
	}
}

// The read runs under its own budget, and only a read that reached Meta is recorded as an upstream
// call.
func TestReadMetaCustomConversions_BudgetAndMetric(t *testing.T) {
	for _, tc := range []struct {
		name string
		d    *mockMetaCustomConversionDispatcher
		want int
	}{
		{"read", &mockMetaCustomConversionDispatcher{res: &model.MetaCustomConversions{CustomConversions: []model.MetaCustomConversion{}}}, 1},
		{"upstream failure", &mockMetaCustomConversionDispatcher{err: errors.New("meta: 500")}, 1},
		{"no connection", &mockMetaCustomConversionDispatcher{err: domain.ErrNotFound, notCalled: true}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recordingMetrics{}
			o := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{model.ProviderMetaAds: tc.d})
			o.SetMetrics(rec)
			before := time.Now()
			if _, err := o.ReadMetaCustomConversions(context.Background(), "cncf", model.ProviderMetaAds); !errors.Is(err, tc.d.err) {
				t.Errorf("err = %v, want %v", err, tc.d.err)
			}
			if lo, hi := before.Add(metaCustomConversionsCallTimeout), time.Now().Add(metaCustomConversionsCallTimeout); tc.d.deadline.Before(lo) || tc.d.deadline.After(hi) {
				t.Errorf("deadline %v not within [%v, %v]", tc.d.deadline, lo, hi)
			}
			if got := len(rec.upstreamCalls()); got != tc.want {
				t.Errorf("%d upstream calls recorded, want %d", got, tc.want)
			}
		})
	}
}

// A nil slice with no error is an error.
func TestReadMetaCustomConversions_NilResult(t *testing.T) {
	d := &mockMetaCustomConversionDispatcher{res: &model.MetaCustomConversions{AccountID: "act_1"}}
	o := &Orchestrator{dispatchers: map[model.Provider]PlatformDispatcher{model.ProviderMetaAds: d}}
	if _, err := o.ReadMetaCustomConversions(context.Background(), "cncf", model.ProviderMetaAds); err == nil {
		t.Fatal("a nil CustomConversions slice with no error must fail the read")
	}
}
