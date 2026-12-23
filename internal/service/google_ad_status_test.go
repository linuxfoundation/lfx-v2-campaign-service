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

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// #1021: the Google per-ad lever's service half — the flag, when the record is set, kept, withdrawn
// and cleared (the LinkedIn, Reddit and Meta levers' rules), the empty-ad-group warning, and the list.

type gAdServiceDispatcher struct {
	toggleErr error
	toggle    *model.GoogleAdStatusResult
	list      *model.GoogleCampaignAds
	reached   int
	sends     bool
}

func (d *gAdServiceDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *gAdServiceDispatcher) ToggleGoogleAdStatus(ctx context.Context, _ string, _ model.Provider, _ *model.Campaign, _, _, _ string, beforeWrite MetaAdSetBeforeWrite) (*model.GoogleAdStatusResult, error) {
	d.reached++
	if d.sends && beforeWrite != nil {
		if err := beforeWrite(ctx); err != nil {
			return nil, fmt.Errorf("nothing was sent: %w", err)
		}
	}
	return d.toggle, d.toggleErr
}

func (d *gAdServiceDispatcher) ListGoogleAds(context.Context, string, model.Provider, *model.Campaign) (*model.GoogleCampaignAds, error) {
	d.reached++
	return d.list, d.toggleErr
}

func gAdRow() *model.Campaign {
	return &model.Campaign{ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "777", Status: model.CampaignStatusCreated, Version: 3,
		Result: json.RawMessage(`{"customerId":"1234567890","campaignId":"777","campaignBudgetId":"5"}`)}
}

func gAdHeldRow(t *testing.T) *model.Campaign {
	t.Helper()
	c := gAdRow()
	res, err := model.WithGoogleUserPausedAd(c.Result, "333", "21", true)
	if err != nil {
		t.Fatal(err)
	}
	c.Result = res
	return c
}

func gAdHeld(repo *adSetRepo) bool {
	repo.dataMu.Lock()
	defer repo.dataMu.Unlock()
	return model.GoogleAdHeldPaused(repo.got.Result, "333", "21")
}

func gAdPayload(status string) *briefs.ToggleGoogleAdStatusPayload {
	v := "3"
	return &briefs.ToggleGoogleAdStatusPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", AdGroupID: "333", AdID: "21", Status: status, IfMatch: &v}
}

func TestToggleGoogleAdStatus_FlagOffIs400BeforeAnything(t *testing.T) {
	for _, v := range []string{"", "TRUE", "1"} {
		t.Setenv(constants.EnvGoogleAdsAdStatusEnabled, v)
		d := &gAdServiceDispatcher{}
		s, repo := adSetService(gAdRow(), model.ProviderGoogleAds, d)
		_, err := s.ToggleGoogleAdStatus(context.Background(), gAdPayload("PAUSED"))
		if !isStatus(err, 400) || !strings.Contains(errMessage(err), "GOOGLE_ADS_AD_STATUS_ENABLED") {
			t.Fatalf("flag %q: %T %q", v, err, errMessage(err))
		}
		if d.reached != 0 || repo.replaces != 0 {
			t.Fatalf("flag %q: reached %d, writes %d", v, d.reached, repo.replaces)
		}
	}
}

func TestToggleGoogleAdStatus_Record(t *testing.T) {
	applied := &model.GoogleAdStatusResult{AdGroupID: "333", AdID: "21", PreviousStatus: "ENABLED", AdGroupStatus: "ENABLED", Outcome: model.MetaAdSetApplied, OtherEnabledAds: 1}
	fresh := func(*testing.T) *model.Campaign { return gAdRow() }
	cases := []struct {
		name       string
		row        func(t *testing.T) *model.Campaign
		status     string
		d          *gAdServiceDispatcher
		wantCode   int
		wantHeld   bool
		wantWrites int
		wantEtag   string
		wantCool   int
	}{
		{name: "pause is recorded before the write", row: fresh, status: "PAUSED",
			d: &gAdServiceDispatcher{sends: true, toggle: applied}, wantHeld: true, wantWrites: 1, wantEtag: `"4"`},
		{name: "already paused is still recorded", row: fresh, status: "PAUSED",
			d:        &gAdServiceDispatcher{toggle: &model.GoogleAdStatusResult{AdGroupID: "333", AdID: "21", PreviousStatus: "PAUSED", Outcome: model.MetaAdSetAlreadyInState}},
			wantHeld: true, wantWrites: 1, wantEtag: `"4"`},
		{name: "confirmed resume clears the record", row: gAdHeldRow, status: "ACTIVE",
			d: &gAdServiceDispatcher{sends: true, toggle: applied}, wantWrites: 1, wantEtag: `"4"`},
		{name: "resume of an ad not on record writes no record", row: fresh, status: "ACTIVE",
			d: &gAdServiceDispatcher{sends: true, toggle: applied}, wantEtag: `"3"`},
		{name: "unconfirmed pause stays on record", row: fresh, status: "PAUSED",
			d:        &gAdServiceDispatcher{sends: true, toggleErr: adSetUnconfirmedErr{msg: "google 502"}},
			wantCode: 503, wantHeld: true, wantWrites: 1, wantCool: 1},
		{name: "definitely refused pause withdraws the record", row: fresh, status: "PAUSED",
			d:        &gAdServiceDispatcher{sends: true, toggleErr: errors.New("google refused")},
			wantCode: 503, wantWrites: 2},
		{name: "an ad of another campaign is 409", row: fresh, status: "PAUSED",
			d:        &gAdServiceDispatcher{toggleErr: fmt.Errorf("x: %w", domain.ErrGoogleAdNotInCampaign)},
			wantCode: 409},
		{name: "a campaign not created here is 409", row: fresh, status: "PAUSED",
			d:        &gAdServiceDispatcher{toggleErr: fmt.Errorf("x: %w", domain.ErrGoogleAdNotCreatedHere)},
			wantCode: 409},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvGoogleAdsAdStatusEnabled, "true")
			s, repo := adSetService(tc.row(t), model.ProviderGoogleAds, tc.d)
			res, err := s.ToggleGoogleAdStatus(context.Background(), gAdPayload(tc.status))
			if tc.wantCode != 0 {
				if !isStatus(err, tc.wantCode) {
					t.Fatalf("err = %T %q", err, errMessage(err))
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if res.AdID != "21" || res.AdGroupID != "333" || res.DeliberatelyPaused != tc.wantHeld || *res.Etag != tc.wantEtag || res.Warning != nil {
					t.Fatalf("got %+v (etag %v)", res, *res.Etag)
				}
			}
			if gAdHeld(repo) != tc.wantHeld || repo.replaces != tc.wantWrites || repo.cooldowns != tc.wantCool {
				t.Fatalf("held %v, writes %d, cooldowns %d", gAdHeld(repo), repo.replaces, repo.cooldowns)
			}
		})
	}
}

// TestToggleGoogleAdStatus_WarnsWhenTheGroupIsLeftWithoutAnActiveAd: the brief's "say so clearly".
func TestToggleGoogleAdStatus_WarnsWhenTheGroupIsLeftWithoutAnActiveAd(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAdStatusEnabled, "true")
	d := &gAdServiceDispatcher{sends: true, toggle: &model.GoogleAdStatusResult{AdGroupID: "333", AdID: "21", PreviousStatus: "ENABLED", Outcome: model.MetaAdSetApplied, LeftWithoutActiveAd: true}}
	s, _ := adSetService(gAdRow(), model.ProviderGoogleAds, d)
	res, err := s.ToggleGoogleAdStatus(context.Background(), gAdPayload("PAUSED"))
	if err != nil || !res.AdGroupLeftWithoutActiveAd || res.Warning == nil || !strings.Contains(*res.Warning, "no active ad") {
		t.Fatalf("got %+v, %v; want the empty ad group reported", res, err)
	}
}

func TestToggleGoogleAdStatus_OtherPlatformsAre400(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAdStatusEnabled, "true")
	d := &adToggleDispatcher{}
	s, _ := adSetService(recordedMetaRow(), model.ProviderMetaAds, d)
	_, err := s.ToggleGoogleAdStatus(context.Background(), gAdPayload("PAUSED"))
	if !isStatus(err, 400) || d.reached != 0 {
		t.Fatalf("err = %T %q, reached %d", err, errMessage(err), d.reached)
	}
}

func TestListGoogleAds_ReportsTheRecord(t *testing.T) {
	d := &gAdServiceDispatcher{list: &model.GoogleCampaignAds{Ads: []model.GoogleCampaignAd{
		{AdGroupID: "333", AdGroupStatus: "ENABLED", AdID: "21", Status: "PAUSED"},
		{AdGroupID: "333", AdGroupStatus: "ENABLED", AdID: "22", Status: "ENABLED"},
	}}}
	s, _ := adSetService(gAdHeldRow(t), model.ProviderGoogleAds, d)
	res, err := s.ListGoogleAds(context.Background(), &briefs.ListGoogleAdsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"})
	if err != nil || len(res.Ads) != 2 || !res.Ads[0].DeliberatelyPaused || res.Ads[1].DeliberatelyPaused || res.Etag == nil || *res.Etag != `"3"` {
		t.Fatalf("got %+v, %v", res, err)
	}
}
