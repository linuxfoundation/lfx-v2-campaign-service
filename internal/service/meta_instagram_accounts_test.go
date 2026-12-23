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

type mockMetaInstagramAccountDispatcher struct {
	deadline  time.Time
	res       *model.MetaInstagramAccounts
	err       error
	notCalled bool
	calls     int
}

func (m *mockMetaInstagramAccountDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

func (m *mockMetaInstagramAccountDispatcher) ListMetaInstagramAccounts(ctx context.Context, _ string, _ model.Provider) (*model.MetaInstagramAccounts, bool, error) {
	m.calls++
	m.deadline, _ = ctx.Deadline()
	return m.res, !m.notCalled, m.err
}

// Every field is mapped, and the accounts are sorted by username ignoring case, then id.
func TestListMetaInstagramAccounts_MapsAndSorts(t *testing.T) {
	d := &mockMetaInstagramAccountDispatcher{res: &model.MetaInstagramAccounts{AccountID: "act_777", Accounts: []model.MetaInstagramAccount{
		{ID: "9", Username: "zeta"}, {ID: "3", Username: "Alpha"}, {ID: "2", Username: "alpha"},
	}}}
	res, err := metaLookupService(d).ListMetaInstagramAccounts(context.Background(), &conn.ListMetaInstagramAccountsPayload{ProjectID: "cncf"})
	if err != nil {
		t.Fatalf("ListMetaInstagramAccounts: %v", err)
	}
	if res.AccountID != "act_777" || res.InstagramAccountCount != 3 || len(res.InstagramAccounts) != 3 {
		t.Fatalf("res = %+v", res)
	}
	for i, want := range []conn.MetaInstagramAccount{{ID: "2", Username: "alpha"}, {ID: "3", Username: "Alpha"}, {ID: "9", Username: "zeta"}} {
		if *res.InstagramAccounts[i] != want {
			t.Fatalf("row %d = %+v, want %+v", i, *res.InstagramAccounts[i], want)
		}
	}
}

// An ad account with no Instagram account is an empty array, never null.
func TestListMetaInstagramAccounts_EmptyIsAnEmptyArray(t *testing.T) {
	d := &mockMetaInstagramAccountDispatcher{res: &model.MetaInstagramAccounts{AccountID: "act_1", Accounts: []model.MetaInstagramAccount{}}}
	res, err := metaLookupService(d).ListMetaInstagramAccounts(context.Background(), &conn.ListMetaInstagramAccountsPayload{ProjectID: "cncf"})
	if err != nil || res.InstagramAccounts == nil || res.InstagramAccountCount != 0 {
		t.Fatalf("= %+v, %v; want an empty, non-nil list", res, err)
	}
}

// The reserved LF scope is refused before the dispatcher is asked.
func TestListMetaInstagramAccounts_RefusesTheSystemScope(t *testing.T) {
	d := &mockMetaInstagramAccountDispatcher{}
	if _, err := metaLookupService(d).ListMetaInstagramAccounts(context.Background(), &conn.ListMetaInstagramAccountsPayload{ProjectID: model.SystemProjectID}); err == nil || d.calls != 0 {
		t.Fatalf("err=%v calls=%d, want a refusal and no call", err, d.calls)
	}
}

// The connection-state arms are the custom-audience read's: no connection 404, unusable 400, an
// upstream failure (the too-large bound included) 503, the LF system row 500.
func TestListMetaInstagramAccounts_ClassifiesFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"no connection", domain.ErrNotFound, "404"},
		{"unusable", fmt.Errorf("%w: no ad account", domain.ErrConnectionNotUsable), "400"},
		{"upstream", errors.New("meta: 500"), "503"},
		{"more accounts than the read lists", fmt.Errorf("list: %w", meta.ErrInstagramAccountListTooLarge), "503"},
		{"the LF system row is unusable", fmt.Errorf("%w: no ad account", domain.ErrSystemConnectionNotUsable), "500"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &mockMetaInstagramAccountDispatcher{err: tc.err, notCalled: tc.want == "404" || tc.want == "400"}
			_, err := metaLookupService(d).ListMetaInstagramAccounts(context.Background(), &conn.ListMetaInstagramAccountsPayload{ProjectID: "cncf"})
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

// A platform whose dispatcher cannot list Instagram accounts is a 400, not a 503.
func TestListMetaInstagramAccounts_UnsupportedPlatform(t *testing.T) {
	_, err := metaLookupService(&mockLookupDispatcher{}).ListMetaInstagramAccounts(context.Background(), &conn.ListMetaInstagramAccountsPayload{ProjectID: "cncf"})
	var bad *conn.BadRequestError
	if !errors.As(err, &bad) {
		t.Fatalf("err = %T %v, want a 400", err, err)
	}
}

// The read runs under its own budget, and a nil result with no error is an error.
func TestReadMetaInstagramAccounts_TimeoutAndNilResult(t *testing.T) {
	d := &mockMetaInstagramAccountDispatcher{res: &model.MetaInstagramAccounts{AccountID: "act_1", Accounts: []model.MetaInstagramAccount{}}}
	o := &Orchestrator{dispatchers: map[model.Provider]PlatformDispatcher{model.ProviderMetaAds: d}}
	before := time.Now()
	if _, err := o.ReadMetaInstagramAccounts(context.Background(), "cncf", model.ProviderMetaAds); err != nil {
		t.Fatalf("ReadMetaInstagramAccounts: %v", err)
	}
	if lo, hi := before.Add(metaInstagramAccountsCallTimeout), time.Now().Add(metaInstagramAccountsCallTimeout); d.deadline.Before(lo) || d.deadline.After(hi) {
		t.Fatalf("deadline %v not within [%v, %v]", d.deadline, lo, hi)
	}
	d.res = &model.MetaInstagramAccounts{AccountID: "act_1"}
	if _, err := o.ReadMetaInstagramAccounts(context.Background(), "cncf", model.ProviderMetaAds); err == nil {
		t.Fatal("a nil Accounts slice with no error must fail the read")
	}
}
