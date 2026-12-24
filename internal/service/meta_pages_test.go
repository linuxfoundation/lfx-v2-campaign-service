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

type mockMetaPageDispatcher struct {
	deadline  time.Time
	res       *model.MetaPages
	err       error
	notCalled bool
	calls     int
}

func (m *mockMetaPageDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

func (m *mockMetaPageDispatcher) ListMetaPages(ctx context.Context, _ string, _ model.Provider) (*model.MetaPages, bool, error) {
	m.calls++
	m.deadline, _ = ctx.Deadline()
	return m.res, !m.notCalled, m.err
}

// Every field is mapped, an unknown published state stays absent, and the Pages are sorted by name
// ignoring case, then id.
func TestListMetaPages_MapsAndSorts(t *testing.T) {
	yes, no := true, false
	d := &mockMetaPageDispatcher{res: &model.MetaPages{AccountID: "act_777", PageID: "3", Pages: []model.MetaPage{
		{ID: "9", Name: "zeta"}, {ID: "3", Name: "Alpha", IsPublished: &no, Connected: true}, {ID: "2", Name: "alpha", IsPublished: &yes},
	}}}
	res, err := metaLookupService(d).ListMetaPages(context.Background(), &conn.ListMetaPagesPayload{ProjectID: "cncf"})
	if err != nil {
		t.Fatalf("ListMetaPages: %v", err)
	}
	pageID := "3"
	want := &conn.MetaPages{AccountID: "act_777", PageID: &pageID, PageCount: 3, Pages: []*conn.MetaPage{
		{ID: "2", Name: "alpha", IsPublished: &yes}, {ID: "3", Name: "Alpha", IsPublished: &no, Connected: true}, {ID: "9", Name: "zeta"},
	}}
	if !reflect.DeepEqual(res, want) {
		t.Fatalf("res = %+v, want %+v", res, want)
	}
}

// An ad account with no Page is an empty array, never null, and a connection without a Page leaves
// page_id out.
func TestListMetaPages_EmptyIsAnEmptyArray(t *testing.T) {
	d := &mockMetaPageDispatcher{res: &model.MetaPages{AccountID: "act_1", Pages: []model.MetaPage{}}}
	res, err := metaLookupService(d).ListMetaPages(context.Background(), &conn.ListMetaPagesPayload{ProjectID: "cncf"})
	if err != nil || res.Pages == nil || res.PageCount != 0 || res.PageID != nil {
		t.Fatalf("= %+v, %v; want an empty, non-nil list and no page_id", res, err)
	}
}

// The reserved LF scope is refused before the dispatcher is asked.
func TestListMetaPages_RefusesTheSystemScope(t *testing.T) {
	d := &mockMetaPageDispatcher{}
	if _, err := metaLookupService(d).ListMetaPages(context.Background(), &conn.ListMetaPagesPayload{ProjectID: model.SystemProjectID}); err == nil || d.calls != 0 {
		t.Fatalf("err=%v calls=%d, want a refusal and no call", err, d.calls)
	}
}

// The connection-state arms are the custom-audience read's: no connection 404, unusable 400, an
// upstream failure (the too-large bound included) 503, the LF system row 500.
func TestListMetaPages_ClassifiesFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"no connection", domain.ErrNotFound, "404"},
		{"unusable", fmt.Errorf("%w: no ad account", domain.ErrConnectionNotUsable), "400"},
		{"upstream", errors.New("meta: 500"), "503"},
		{"more Pages than the read lists", fmt.Errorf("list: %w", meta.ErrPromotePageListTooLarge), "503"},
		{"the LF system row is unusable", fmt.Errorf("%w: no ad account", domain.ErrSystemConnectionNotUsable), "500"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &mockMetaPageDispatcher{err: tc.err, notCalled: tc.want == "404" || tc.want == "400"}
			_, err := metaLookupService(d).ListMetaPages(context.Background(), &conn.ListMetaPagesPayload{ProjectID: "cncf"})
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

// A platform whose dispatcher cannot list Pages is a 400, not a 503.
func TestListMetaPages_UnsupportedPlatform(t *testing.T) {
	_, err := metaLookupService(&mockLookupDispatcher{}).ListMetaPages(context.Background(), &conn.ListMetaPagesPayload{ProjectID: "cncf"})
	var bad *conn.BadRequestError
	if !errors.As(err, &bad) {
		t.Fatalf("err = %T %v, want a 400", err, err)
	}
}

// The read runs under its own budget, and only a read that reached Meta is recorded as an upstream
// call.
func TestReadMetaPages_BudgetAndMetric(t *testing.T) {
	for _, tc := range []struct {
		name string
		d    *mockMetaPageDispatcher
		want int
	}{
		{"read", &mockMetaPageDispatcher{res: &model.MetaPages{Pages: []model.MetaPage{}}}, 1},
		{"upstream failure", &mockMetaPageDispatcher{err: errors.New("meta: 500")}, 1},
		{"no connection", &mockMetaPageDispatcher{err: domain.ErrNotFound, notCalled: true}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recordingMetrics{}
			o := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{model.ProviderMetaAds: tc.d})
			o.SetMetrics(rec)
			before := time.Now()
			if _, err := o.ReadMetaPages(context.Background(), "cncf", model.ProviderMetaAds); !errors.Is(err, tc.d.err) {
				t.Errorf("err = %v, want %v", err, tc.d.err)
			}
			if lo, hi := before.Add(metaPagesCallTimeout), time.Now().Add(metaPagesCallTimeout); tc.d.deadline.Before(lo) || tc.d.deadline.After(hi) {
				t.Errorf("deadline %v not within [%v, %v]", tc.d.deadline, lo, hi)
			}
			if got := len(rec.upstreamCalls()); got != tc.want {
				t.Errorf("%d upstream calls recorded, want %d", got, tc.want)
			}
		})
	}
}

// A nil slice with no error is an error.
func TestReadMetaPages_NilResult(t *testing.T) {
	d := &mockMetaPageDispatcher{res: &model.MetaPages{AccountID: "act_1"}}
	o := &Orchestrator{dispatchers: map[model.Provider]PlatformDispatcher{model.ProviderMetaAds: d}}
	if _, err := o.ReadMetaPages(context.Background(), "cncf", model.ProviderMetaAds); err == nil {
		t.Fatal("a nil Pages slice with no error must fail the read")
	}
}
