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
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

type mockMetaBlockListDispatcher struct {
	deadline  time.Time
	res       *model.MetaPublisherBlockLists
	err       error
	notCalled bool
	calls     int
}

func (m *mockMetaBlockListDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

func (m *mockMetaBlockListDispatcher) ListMetaPublisherBlockLists(ctx context.Context, _ string, _ model.Provider) (*model.MetaPublisherBlockLists, bool, error) {
	m.calls++
	m.deadline, _ = ctx.Deadline()
	return m.res, !m.notCalled, m.err
}

// Every field is mapped and the lists are sorted by name ignoring case, then id.
func TestListMetaPublisherBlockLists_MapsAndSorts(t *testing.T) {
	t.Setenv(constants.EnvMetaBrandSafetyEnabled, "true")
	d := &mockMetaBlockListDispatcher{res: &model.MetaPublisherBlockLists{AccountID: "act_777", BlockLists: []model.MetaPublisherBlockList{
		{ID: "9", Name: "zeta"}, {ID: "3", Name: "Alpha"}, {ID: "2", Name: "alpha"},
	}}}
	res, err := metaLookupService(d).ListMetaPublisherBlockLists(context.Background(), &conn.ListMetaPublisherBlockListsPayload{ProjectID: "cncf"})
	if err != nil {
		t.Fatalf("ListMetaPublisherBlockLists: %v", err)
	}
	if res.AccountID != "act_777" || res.BlockListCount != 3 || len(res.BlockLists) != 3 {
		t.Fatalf("res = %+v", res)
	}
	if res.BlockLists[0].ID != "2" || res.BlockLists[1].ID != "3" || res.BlockLists[1].Name != "Alpha" || res.BlockLists[2].ID != "9" {
		t.Fatalf("order = %+v %+v %+v; want 2,3,9", *res.BlockLists[0], *res.BlockLists[1], *res.BlockLists[2])
	}
}

// Off unless META_BRAND_SAFETY_ENABLED is exactly "true": a 400 before the dispatcher is asked.
// The reserved LF scope is refused too.
func TestListMetaPublisherBlockLists_RefusedWhileOffAndOnTheSystemScope(t *testing.T) {
	for _, v := range []string{"", "false", "TRUE"} {
		t.Setenv(constants.EnvMetaBrandSafetyEnabled, v)
		d := &mockMetaBlockListDispatcher{}
		_, err := metaLookupService(d).ListMetaPublisherBlockLists(context.Background(), &conn.ListMetaPublisherBlockListsPayload{ProjectID: "cncf"})
		var bad *conn.BadRequestError
		if !errors.As(err, &bad) || d.calls != 0 {
			t.Errorf("flag %q: err=%v calls=%d, want a 400 and no call", v, err, d.calls)
		}
	}
	t.Setenv(constants.EnvMetaBrandSafetyEnabled, "true")
	d := &mockMetaBlockListDispatcher{}
	if _, err := metaLookupService(d).ListMetaPublisherBlockLists(context.Background(), &conn.ListMetaPublisherBlockListsPayload{ProjectID: model.SystemProjectID}); err == nil || d.calls != 0 {
		t.Fatalf("err=%v calls=%d, want a refusal and no call", err, d.calls)
	}
}

// The connection-state arms are the custom-audience read's.
func TestListMetaPublisherBlockLists_ClassifiesFailures(t *testing.T) {
	t.Setenv(constants.EnvMetaBrandSafetyEnabled, "true")
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"no connection", domain.ErrNotFound, "404"},
		{"unusable", fmt.Errorf("%w: no ad account", domain.ErrConnectionNotUsable), "400"},
		{"upstream", errors.New("meta: 500"), "503"},
		{"more lists than the read lists", fmt.Errorf("list: %w", meta.ErrPublisherBlockListTooLarge), "503"},
		{"the LF system row is unusable", fmt.Errorf("%w: no ad account", domain.ErrSystemConnectionNotUsable), "500"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &mockMetaBlockListDispatcher{err: tc.err, notCalled: tc.want == "404" || tc.want == "400"}
			_, err := metaLookupService(d).ListMetaPublisherBlockLists(context.Background(), &conn.ListMetaPublisherBlockListsPayload{ProjectID: "cncf"})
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

// The read runs under its own budget, and a nil result with no error is an error.
func TestReadMetaPublisherBlockLists_TimeoutAndNilResult(t *testing.T) {
	d := &mockMetaBlockListDispatcher{res: &model.MetaPublisherBlockLists{AccountID: "act_1", BlockLists: []model.MetaPublisherBlockList{}}}
	o := &Orchestrator{dispatchers: map[model.Provider]PlatformDispatcher{model.ProviderMetaAds: d}}
	before := time.Now()
	if _, err := o.ReadMetaPublisherBlockLists(context.Background(), "cncf", model.ProviderMetaAds); err != nil {
		t.Fatalf("ReadMetaPublisherBlockLists: %v", err)
	}
	if lo, hi := before.Add(metaPublisherBlockListsCallTimeout), time.Now().Add(metaPublisherBlockListsCallTimeout); d.deadline.Before(lo) || d.deadline.After(hi) {
		t.Fatalf("deadline %v not within [%v, %v]", d.deadline, lo, hi)
	}
	d.res = &model.MetaPublisherBlockLists{AccountID: "act_1"}
	if _, err := o.ReadMetaPublisherBlockLists(context.Background(), "cncf", model.ProviderMetaAds); err == nil {
		t.Fatal("a nil BlockLists slice with no error must fail the read")
	}
}
