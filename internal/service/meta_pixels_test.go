// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
)

type mockMetaPixelDispatcher struct {
	deadline  time.Time
	res       *model.MetaPixels
	err       error
	notCalled bool
	calls     int
}

func (m *mockMetaPixelDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

func (m *mockMetaPixelDispatcher) ListMetaPixels(ctx context.Context, _ string, _ model.Provider) (*model.MetaPixels, bool, error) {
	m.calls++
	m.deadline, _ = ctx.Deadline()
	return m.res, !m.notCalled, m.err
}

// Every field is mapped, last_fired_time as RFC 3339 UTC (absent when Meta sent none), and the
// pixels are sorted by name ignoring case, then id.
func TestListMetaPixels_MapsAndSorts(t *testing.T) {
	fired := time.Date(2026, 12, 1, 9, 30, 0, 0, time.FixedZone("PST", -8*3600))
	d := &mockMetaPixelDispatcher{res: &model.MetaPixels{AccountID: "act_777", Pixels: []model.MetaPixel{
		{ID: "9", Name: "zeta"}, {ID: "3", Name: "Alpha", LastFiredTime: &fired}, {ID: "2", Name: "alpha"},
	}}}
	res, err := metaLookupService(d).ListMetaPixels(context.Background(), &conn.ListMetaPixelsPayload{ProjectID: "cncf"})
	if err != nil {
		t.Fatalf("ListMetaPixels: %v", err)
	}
	if res.AccountID != "act_777" || res.PixelCount != 3 || len(res.Pixels) != 3 {
		t.Fatalf("res = %+v", res)
	}
	if res.Pixels[0].ID != "2" || res.Pixels[1].ID != "3" || res.Pixels[2].ID != "9" {
		t.Fatalf("order = %s,%s,%s; want 2,3,9", res.Pixels[0].ID, res.Pixels[1].ID, res.Pixels[2].ID)
	}
	if res.Pixels[0].LastFiredTime != nil {
		t.Fatalf("a pixel with no last fire must leave last_fired_time absent, got %q", *res.Pixels[0].LastFiredTime)
	}
	if got := res.Pixels[1].LastFiredTime; got == nil || *got != "2026-12-01T17:30:00Z" || res.Pixels[1].Name != "Alpha" {
		t.Fatalf("row = %+v", res.Pixels[1])
	}
}

// An account with no pixel is an empty array, never null.
func TestListMetaPixels_EmptyIsAnEmptyArray(t *testing.T) {
	d := &mockMetaPixelDispatcher{res: &model.MetaPixels{AccountID: "act_1", Pixels: []model.MetaPixel{}}}
	res, err := metaLookupService(d).ListMetaPixels(context.Background(), &conn.ListMetaPixelsPayload{ProjectID: "cncf"})
	if err != nil || res.Pixels == nil || res.PixelCount != 0 {
		t.Fatalf("= %+v, %v; want an empty, non-nil list", res, err)
	}
}

// The reserved LF scope is refused before the dispatcher is asked.
func TestListMetaPixels_RefusesTheSystemScope(t *testing.T) {
	d := &mockMetaPixelDispatcher{}
	if _, err := metaLookupService(d).ListMetaPixels(context.Background(), &conn.ListMetaPixelsPayload{ProjectID: model.SystemProjectID}); err == nil || d.calls != 0 {
		t.Fatalf("err=%v calls=%d, want a refusal and no call", err, d.calls)
	}
}

// The connection-state arms are the custom-audience read's: no connection 404, unusable 400, an
// upstream failure (the too-large bound included) 503, the LF system row 500.
func TestListMetaPixels_ClassifiesFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"no connection", domain.ErrNotFound, "404"},
		{"unusable", fmt.Errorf("%w: no ad account", domain.ErrConnectionNotUsable), "400"},
		{"upstream", errors.New("meta: 500"), "503"},
		{"more pixels than the read lists", fmt.Errorf("list: %w", meta.ErrPixelListTooLarge), "503"},
		{"the LF system row is unusable", fmt.Errorf("%w: no ad account", domain.ErrSystemConnectionNotUsable), "500"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &mockMetaPixelDispatcher{err: tc.err, notCalled: tc.want == "404" || tc.want == "400"}
			_, err := metaLookupService(d).ListMetaPixels(context.Background(), &conn.ListMetaPixelsPayload{ProjectID: "cncf"})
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

// A platform whose dispatcher cannot list pixels is a 400, not a 503.
func TestListMetaPixels_UnsupportedPlatform(t *testing.T) {
	_, err := metaLookupService(&mockLookupDispatcher{}).ListMetaPixels(context.Background(), &conn.ListMetaPixelsPayload{ProjectID: "cncf"})
	var bad *conn.BadRequestError
	if !errors.As(err, &bad) {
		t.Fatalf("err = %T %v, want a 400", err, err)
	}
}

// The read runs under its own budget, and a nil result with no error is an error.
func TestReadMetaPixels_TimeoutAndNilResult(t *testing.T) {
	d := &mockMetaPixelDispatcher{res: &model.MetaPixels{AccountID: "act_1", Pixels: []model.MetaPixel{}}}
	o := &Orchestrator{dispatchers: map[model.Provider]PlatformDispatcher{model.ProviderMetaAds: d}}
	before := time.Now()
	if _, err := o.ReadMetaPixels(context.Background(), "cncf", model.ProviderMetaAds); err != nil {
		t.Fatalf("ReadMetaPixels: %v", err)
	}
	if lo, hi := before.Add(metaPixelsCallTimeout), time.Now().Add(metaPixelsCallTimeout); d.deadline.Before(lo) || d.deadline.After(hi) {
		t.Fatalf("deadline %v not within [%v, %v]", d.deadline, lo, hi)
	}
	d.res = &model.MetaPixels{AccountID: "act_1"}
	if _, err := o.ReadMetaPixels(context.Background(), "cncf", model.ProviderMetaAds); err == nil {
		t.Fatal("a nil Pixels slice with no error must fail the read")
	}
}
