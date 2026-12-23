// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

type mockMetaSpendingLimitDispatcher struct {
	res       *model.MetaSpendingLimit
	err       error
	notCalled bool
	calls     int
	deadline  time.Time
}

func (m *mockMetaSpendingLimitDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

func (m *mockMetaSpendingLimitDispatcher) ReadMetaSpendingLimit(ctx context.Context, _ string, _ model.Provider) (*model.MetaSpendingLimit, bool, error) {
	m.calls++
	m.deadline, _ = ctx.Deadline()
	return m.res, !m.notCalled, m.err
}

func TestGetMetaAccountSpendingLimit(t *testing.T) {
	limit, left := 5000.0, 4000.0
	payload := &conn.GetMetaAccountSpendingLimitPayload{ProjectID: "cncf"}
	d := &mockMetaSpendingLimitDispatcher{res: &model.MetaSpendingLimit{AccountID: "act_777", Currency: "USD", Limit: &limit, Spent: 1000, Remaining: &left}}
	res, err := metaLookupService(d).GetMetaAccountSpendingLimit(context.Background(), payload)
	if err != nil {
		t.Fatalf("GetMetaAccountSpendingLimit: %v", err)
	}
	if res.AccountID != "act_777" || res.Currency != "USD" || res.AmountSpent != 1000 ||
		res.SpendingLimit == nil || *res.SpendingLimit != limit || res.AmountRemaining == nil || *res.AmountRemaining != left {
		t.Fatalf("res = %+v", res)
	}

	// The reserved LF scope is refused before the dispatcher is asked.
	d.calls = 0
	if _, err := metaLookupService(d).GetMetaAccountSpendingLimit(context.Background(), &conn.GetMetaAccountSpendingLimitPayload{ProjectID: model.SystemProjectID}); err == nil || d.calls != 0 {
		t.Errorf("system scope: err=%v calls=%d, want a refusal and no call", err, d.calls)
	}

	// Failures are classified as for the other Meta account reads; a nil result is a failure.
	var nf *conn.NotFoundError
	if _, err := metaLookupService(&mockMetaSpendingLimitDispatcher{err: domain.ErrNotFound}).GetMetaAccountSpendingLimit(context.Background(), payload); !errors.As(err, &nf) {
		t.Errorf("no connection: err = %T %v, want a 404", err, err)
	}
	var su *conn.ConnServiceUnavailableError
	for _, d := range []*mockMetaSpendingLimitDispatcher{{err: errors.New("meta: 500")}, {}} {
		if _, err := metaLookupService(d).GetMetaAccountSpendingLimit(context.Background(), payload); !errors.As(err, &su) {
			t.Errorf("err = %T %v, want a 503", err, err)
		}
	}
}

// The read runs under its own budget, and only a call that reached Meta is recorded.
func TestReadMetaSpendingLimit_BudgetAndMetric(t *testing.T) {
	for _, tc := range []struct {
		name string
		d    *mockMetaSpendingLimitDispatcher
		want int
	}{
		{"read", &mockMetaSpendingLimitDispatcher{res: &model.MetaSpendingLimit{}}, 1},
		{"upstream failure", &mockMetaSpendingLimitDispatcher{err: errors.New("meta: 500")}, 1},
		{"no connection", &mockMetaSpendingLimitDispatcher{err: domain.ErrNotFound, notCalled: true}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recordingMetrics{}
			o := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{model.ProviderMetaAds: tc.d})
			o.SetMetrics(rec)
			before := time.Now()
			_, _ = o.ReadMetaSpendingLimit(context.Background(), "cncf", model.ProviderMetaAds)
			if lo, hi := before.Add(metaSpendingLimitCallTimeout), time.Now().Add(metaSpendingLimitCallTimeout); tc.d.deadline.Before(lo) || tc.d.deadline.After(hi) {
				t.Errorf("deadline %v not within [%v, %v]", tc.d.deadline, lo, hi)
			}
			if got := len(rec.upstreamCalls()); got != tc.want {
				t.Errorf("%d upstream calls recorded, want %d", got, tc.want)
			}
		})
	}
}
