// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

type mockMetaSpendingLimitDispatcher struct {
	res   *model.MetaSpendingLimit
	err   error
	calls int
}

func (m *mockMetaSpendingLimitDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

func (m *mockMetaSpendingLimitDispatcher) ReadMetaSpendingLimit(context.Context, string, model.Provider) (*model.MetaSpendingLimit, bool, error) {
	m.calls++
	return m.res, true, m.err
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
