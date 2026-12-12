// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	briefsserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/server"
	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// adStrengthDispatcher stands in for the Google Ads adapter's AdStrengthReader.
type adStrengthDispatcher struct {
	err     error
	read    *model.CampaignAdStrength
	reached bool
}

func (d *adStrengthDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *adStrengthDispatcher) ReadAdStrength(context.Context, string, model.Provider, *model.Campaign) (*model.CampaignAdStrength, error) {
	d.reached = true
	if d.err != nil {
		return nil, d.err
	}
	return d.read, nil
}

func adStrengthPayload() *briefs.GetCampaignAdStrengthPayload {
	return &briefs.GetCampaignAdStrengthPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"}
}

func TestGetCampaignAdStrength_RendersTheWireBody(t *testing.T) {
	avg := "AVERAGE"
	d := &adStrengthDispatcher{read: &model.CampaignAdStrength{
		CampaignID: "c1", PlatformCampaignID: "555", Platform: model.ProviderGoogleAds,
		ReadAt: time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC),
		Ads: []model.AdStrengthAd{
			{AdGroupID: "11", AdGroupName: "K8s", AdID: "101", AdType: "RESPONSIVE_SEARCH_AD", Status: "ENABLED", AdStrength: &avg, ActionItems: []string{"Add more headlines"}},
			// Unrated: the strength key must be ABSENT and action_items `[]`, never null.
			{AdGroupID: "12", AdGroupName: "eBPF", AdID: "102", AdType: "RESPONSIVE_SEARCH_AD", Status: "ENABLED"},
		},
	}}
	s := keywordActionService(t, model.ProviderGoogleAds, d)
	res, err := s.GetCampaignAdStrength(context.Background(), adStrengthPayload())
	if err != nil {
		t.Fatalf("GetCampaignAdStrength: %v", err)
	}
	body, _ := json.Marshal(briefsserver.NewGetCampaignAdStrengthResponseBody(res))
	want := `{"campaign_id":"c1","platform_campaign_id":"555","platform":"google-ads","read_at":"2026-12-12T10:00:00Z",` +
		`"ads":[{"ad_group_id":"11","ad_group_name":"K8s","ad_id":"101","ad_type":"RESPONSIVE_SEARCH_AD","status":"ENABLED","ad_strength":"AVERAGE","action_items":["Add more headlines"]},` +
		`{"ad_group_id":"12","ad_group_name":"eBPF","ad_id":"102","ad_type":"RESPONSIVE_SEARCH_AD","status":"ENABLED","action_items":[]}],` +
		`"asset_groups":[],"truncated":false}`
	if string(body) != want {
		t.Errorf("wire body = %s\nwant        %s", body, want)
	}
}

func TestGetCampaignAdStrength_OtherPlatformsAre400WithoutContactingTheDispatcher(t *testing.T) {
	for _, p := range []model.Provider{model.ProviderMicrosoftAds, model.ProviderMetaAds, model.ProviderRedditAds, model.ProviderLinkedInAds} {
		d := &adStrengthDispatcher{}
		_, err := keywordActionService(t, p, d).GetCampaignAdStrength(context.Background(), adStrengthPayload())
		if _, ok := err.(*briefs.BadRequestError); !ok {
			t.Errorf("%s: want 400, got %T: %v", p, err, err)
		}
		if d.reached {
			t.Errorf("%s: the dispatcher was reached", p)
		}
	}
}

func TestGetCampaignAdStrength_UnprovisionedIs409WithoutContactingTheDispatcher(t *testing.T) {
	d := &adStrengthDispatcher{}
	_, err := keywordActionServiceUnprovisioned(t, model.ProviderGoogleAds, d).GetCampaignAdStrength(context.Background(), adStrengthPayload())
	if _, ok := err.(*briefs.ConflictError); !ok {
		t.Fatalf("want 409, got %T: %v", err, err)
	}
	if d.reached {
		t.Error("the dispatcher was reached for an unprovisioned campaign")
	}
}

func TestGetCampaignAdStrength_ClassifiesFailures(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch), "409 re-dispatched"},
		{domain.ErrCampaignAccountMismatch, "409 reconnect"},
		{fmt.Errorf("%w: google-ads campaign 555", domain.ErrPlatformCampaignAbsent), "404"},
		{fmt.Errorf("%w: google-ads", domain.ErrAdStrengthUnsupported), "400"},
		{errors.Join(domain.ErrSystemConnectionNotUsable, domain.ErrConnectionNotUsable), "500"},
		{fmt.Errorf("wrapped: %w", domain.ErrNotFound), "404"},
		{errors.Join(domain.ErrAccountNotSelected, domain.ErrConnectionNotUsable), "409 no ad account"},
		{domain.ErrConnectionNotUsable, "409 not usable"},
		{errors.Join(domain.ErrSystemConnectionMissing, domain.ErrNotFound), "500"},
		{domain.ErrCredentialDecryptionFailed, "500"},
		{errors.New("gaql search: 502"), "503"},
	}
	for _, tc := range cases {
		_, err := keywordActionService(t, model.ProviderGoogleAds, &adStrengthDispatcher{err: tc.err}).
			GetCampaignAdStrength(context.Background(), adStrengthPayload())
		got := ""
		switch e := err.(type) {
		case *briefs.ConflictError:
			got = "409 " + e.Message
		case *briefs.NotFoundError:
			got = "404"
		case *briefs.BadRequestError:
			got = "400"
		case *briefs.InternalServerError:
			got = "500"
		case *briefs.ConnServiceUnavailableError:
			got = "503"
		default:
			got = fmt.Sprintf("%T", err)
		}
		if !matchesClass(got, tc.want) {
			t.Errorf("%v: got %q, want %q", tc.err, got, tc.want)
		}
	}
}

// matchesClass reports whether got is the status in want and, for a 409, carries want's
// distinguishing phrase.
func matchesClass(got, want string) bool {
	status, phrase, _ := strings.Cut(want, " ")
	return strings.HasPrefix(got, status) && strings.Contains(got, phrase)
}
