// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// LinkedIn campaign group picker (#1066).

type mockLinkedInCampaignGroupDispatcher struct {
	res   *model.LinkedInCampaignGroups
	calls int
	acct  string
}

func (m *mockLinkedInCampaignGroupDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

func (m *mockLinkedInCampaignGroupDispatcher) ListLinkedInCampaignGroups(ctx context.Context, _ string, _ model.Provider) (*model.LinkedInCampaignGroups, bool, error) {
	m.calls++
	m.acct = model.PickerAccount(ctx)
	return m.res, true, nil
}

// TestListLinkedinAdsCampaignGroups pins the gate (off answers 400 before the dispatcher) and, on,
// every field mapped (the schedule as RFC 3339, absent when LinkedIn sent none) and the picker's
// account_id carried to the dispatcher.
func TestListLinkedinAdsCampaignGroups(t *testing.T) {
	start, end := int64(1798761600000), int64(1806451200000)
	d := &mockLinkedInCampaignGroupDispatcher{res: &model.LinkedInCampaignGroups{AccountID: "512", Groups: []model.LinkedInCampaignGroup{
		{ID: "42", URN: "urn:li:sponsoredCampaignGroup:42", Name: "Always on", Status: "ACTIVE", StartMs: &start, EndMs: &end},
		{ID: "43", URN: "urn:li:sponsoredCampaignGroup:43", Name: "Draft", Status: "DRAFT"},
	}}}
	acct := "512"
	p := &conn.ListLinkedinAdsCampaignGroupsPayload{ProjectID: "cncf", AccountID: &acct}

	t.Setenv(constants.EnvLinkedInAdsCampaignGroupSelectionEnabled, "TRUE")
	_, err := linkedInLookupService(d).ListLinkedinAdsCampaignGroups(context.Background(), p)
	var bad *conn.BadRequestError
	if !errors.As(err, &bad) || !strings.Contains(bad.Message, "LINKEDIN_ADS_CAMPAIGN_GROUP_SELECTION_ENABLED is not \"true\"") || d.calls != 0 {
		t.Fatalf("flag off: err %v calls %d, want a 400 naming the flag", err, d.calls)
	}

	t.Setenv(constants.EnvLinkedInAdsCampaignGroupSelectionEnabled, "true")
	res, err := linkedInLookupService(d).ListLinkedinAdsCampaignGroups(context.Background(), p)
	if err != nil {
		t.Fatalf("ListLinkedinAdsCampaignGroups: %v", err)
	}
	b, _ := json.Marshal(res)
	const want = `{"AccountID":"512","CampaignGroups":[` +
		`{"ID":"42","Urn":"urn:li:sponsoredCampaignGroup:42","Name":"Always on","Status":"ACTIVE","Start":"2027-01-01T00:00:00Z","End":"2027-03-31T00:00:00Z"},` +
		`{"ID":"43","Urn":"urn:li:sponsoredCampaignGroup:43","Name":"Draft","Status":"DRAFT","Start":null,"End":null}],"CampaignGroupCount":2}`
	if string(b) != want || d.acct != "512" {
		t.Errorf("res = %s (account %q)\nwant  %s (account 512)", b, d.acct, want)
	}
}
