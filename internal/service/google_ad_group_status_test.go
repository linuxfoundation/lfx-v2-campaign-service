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

// #1111: the Google per-ad-group lever's service half — the flag, the degraded-resume refusal, the
// record (set, kept, withdrawn, cleared), the gate refusal and the warnings.

type gAdGroupServiceDispatcher struct {
	toggleErr error
	toggle    *model.GoogleAdGroupStatusResult
	reached   int
	sends     bool
}

func (d *gAdGroupServiceDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *gAdGroupServiceDispatcher) ToggleGoogleAdGroupStatus(ctx context.Context, _ string, _ model.Provider, _ *model.Campaign, _, _ string, beforeWrite MetaAdSetBeforeWrite) (*model.GoogleAdGroupStatusResult, error) {
	d.reached++
	if d.sends && beforeWrite != nil {
		if err := beforeWrite(ctx); err != nil {
			return nil, fmt.Errorf("nothing was sent: %w", err)
		}
	}
	return d.toggle, d.toggleErr
}

func gAdGroupHeldRow(t *testing.T) *model.Campaign {
	t.Helper()
	c := gAdRow()
	res, err := model.WithGoogleUserPausedAdGroup(c.Result, "333", true)
	if err != nil {
		t.Fatal(err)
	}
	c.Result = res
	return c
}

func gAdGroupHeld(repo *adSetRepo) bool {
	repo.dataMu.Lock()
	defer repo.dataMu.Unlock()
	return model.GoogleAdGroupHeldPaused(repo.got.Result, "333")
}

func gAdGroupPayload(status string) *briefs.ToggleGoogleAdGroupStatusPayload {
	v := "3"
	return &briefs.ToggleGoogleAdGroupStatusPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", AdGroupID: "333", Status: status, IfMatch: &v}
}

func TestToggleGoogleAdGroupStatus_FlagOffIs400BeforeAnything(t *testing.T) {
	for _, v := range []string{"", "TRUE", "1"} {
		t.Setenv(constants.EnvGoogleAdsAdGroupStatusEnabled, v)
		d := &gAdGroupServiceDispatcher{}
		s, repo := adSetService(gAdRow(), model.ProviderGoogleAds, d)
		_, err := s.ToggleGoogleAdGroupStatus(context.Background(), gAdGroupPayload("PAUSED"))
		if !isStatus(err, 400) || !strings.Contains(errMessage(err), "GOOGLE_ADS_AD_GROUP_STATUS_ENABLED") {
			t.Fatalf("flag %q: %T %q", v, err, errMessage(err))
		}
		if d.reached != 0 || repo.replaces != 0 {
			t.Fatalf("flag %q: reached %d, writes %d", v, d.reached, repo.replaces)
		}
	}
}

func TestToggleGoogleAdGroupStatus_DegradedCampaignMayOnlyPause(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAdGroupStatusEnabled, "true")
	row := gAdRow()
	row.Status = model.CampaignStatusCreatedDegraded
	d := &gAdGroupServiceDispatcher{toggle: &model.GoogleAdGroupStatusResult{AdGroupID: "333", Outcome: model.MetaAdSetApplied}}
	s, _ := adSetService(row, model.ProviderGoogleAds, d)
	if _, err := s.ToggleGoogleAdGroupStatus(context.Background(), gAdGroupPayload("ACTIVE")); !isStatus(err, 409) || d.reached != 0 {
		t.Fatalf("resume of a degraded campaign: %T %q, reached %d", err, errMessage(err), d.reached)
	}
	row = gAdRow()
	row.Status = model.CampaignStatusCreatedDegraded
	s, _ = adSetService(row, model.ProviderGoogleAds, d)
	if _, err := s.ToggleGoogleAdGroupStatus(context.Background(), gAdGroupPayload("PAUSED")); err != nil {
		t.Fatalf("pause of a degraded campaign: %v", err)
	}
}

func TestToggleGoogleAdGroupStatus_Record(t *testing.T) {
	applied := &model.GoogleAdGroupStatusResult{AdGroupID: "333", PreviousStatus: "ENABLED", Outcome: model.MetaAdSetApplied, EnabledAds: 1, OtherEnabledAdGroups: 1}
	fresh := func(*testing.T) *model.Campaign { return gAdRow() }
	cases := []struct {
		name       string
		row        func(t *testing.T) *model.Campaign
		status     string
		d          *gAdGroupServiceDispatcher
		wantCode   int
		wantHeld   bool
		wantWrites int
		wantEtag   string
		wantCool   int
	}{
		{name: "pause is recorded before the write", row: fresh, status: "PAUSED",
			d: &gAdGroupServiceDispatcher{sends: true, toggle: applied}, wantHeld: true, wantWrites: 1, wantEtag: `"4"`},
		{name: "already paused is still recorded", row: fresh, status: "PAUSED",
			d:        &gAdGroupServiceDispatcher{toggle: &model.GoogleAdGroupStatusResult{AdGroupID: "333", PreviousStatus: "PAUSED", Outcome: model.MetaAdSetAlreadyInState, EnabledAds: 1}},
			wantHeld: true, wantWrites: 1, wantEtag: `"4"`},
		{name: "confirmed resume clears the record", row: gAdGroupHeldRow, status: "ACTIVE",
			d: &gAdGroupServiceDispatcher{sends: true, toggle: applied}, wantWrites: 1, wantEtag: `"4"`},
		{name: "resume of a group not on record writes no record", row: fresh, status: "ACTIVE",
			d: &gAdGroupServiceDispatcher{sends: true, toggle: applied}, wantEtag: `"3"`},
		{name: "unconfirmed pause stays on record", row: fresh, status: "PAUSED",
			d:        &gAdGroupServiceDispatcher{sends: true, toggleErr: adSetUnconfirmedErr{msg: "google 502"}},
			wantCode: 503, wantHeld: true, wantWrites: 1, wantCool: 1},
		{name: "definitely refused pause withdraws the record", row: fresh, status: "PAUSED",
			d:        &gAdGroupServiceDispatcher{sends: true, toggleErr: errors.New("google refused")},
			wantCode: 503, wantWrites: 2},
		{name: "unconfirmed resume keeps the record", row: gAdGroupHeldRow, status: "ACTIVE",
			d:        &gAdGroupServiceDispatcher{sends: true, toggleErr: adSetUnconfirmedErr{msg: "re-read disagrees"}},
			wantCode: 503, wantHeld: true, wantCool: 1},
		{name: "a group of another campaign is 409", row: fresh, status: "PAUSED",
			d:        &gAdGroupServiceDispatcher{toggleErr: fmt.Errorf("x: %w", domain.ErrGoogleAdNotInCampaign)},
			wantCode: 409},
		{name: "a resume the activation gates refuse is 409", row: gAdGroupHeldRow, status: "ACTIVE",
			d:        &gAdGroupServiceDispatcher{toggleErr: fmt.Errorf("x: %w", domain.ErrGoogleAdGroupNotServable)},
			wantCode: 409, wantHeld: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvGoogleAdsAdGroupStatusEnabled, "true")
			s, repo := adSetService(tc.row(t), model.ProviderGoogleAds, tc.d)
			res, err := s.ToggleGoogleAdGroupStatus(context.Background(), gAdGroupPayload(tc.status))
			if tc.wantCode != 0 {
				if !isStatus(err, tc.wantCode) {
					t.Fatalf("err = %T %q", err, errMessage(err))
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if res.AdGroupID != "333" || res.DeliberatelyPaused != tc.wantHeld || *res.Etag != tc.wantEtag || res.Warning != nil {
					t.Fatalf("got %+v (etag %v)", res, *res.Etag)
				}
			}
			if gAdGroupHeld(repo) != tc.wantHeld || repo.replaces != tc.wantWrites || repo.cooldowns != tc.wantCool {
				t.Fatalf("held %v, writes %d, cooldowns %d", gAdGroupHeld(repo), repo.replaces, repo.cooldowns)
			}
		})
	}
}

func TestToggleGoogleAdGroupStatus_Warnings(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAdGroupStatusEnabled, "true")
	d := &gAdGroupServiceDispatcher{sends: true, toggle: &model.GoogleAdGroupStatusResult{AdGroupID: "333", PreviousStatus: "ENABLED", Outcome: model.MetaAdSetApplied, EnabledAds: 1, LeftWithoutActiveAdGroup: true}}
	s, _ := adSetService(gAdRow(), model.ProviderGoogleAds, d)
	res, err := s.ToggleGoogleAdGroupStatus(context.Background(), gAdGroupPayload("PAUSED"))
	if err != nil || !res.CampaignLeftWithoutActiveAdGroup || res.Warning == nil || !strings.Contains(*res.Warning, "no active ad group") {
		t.Fatalf("got %+v, %v; want the empty campaign reported", res, err)
	}
	d = &gAdGroupServiceDispatcher{sends: true, toggle: &model.GoogleAdGroupStatusResult{AdGroupID: "333", PreviousStatus: "PAUSED", Outcome: model.MetaAdSetApplied}}
	s, _ = adSetService(gAdRow(), model.ProviderGoogleAds, d)
	res, err = s.ToggleGoogleAdGroupStatus(context.Background(), gAdGroupPayload("ACTIVE"))
	if err != nil || res.Warning == nil || !strings.Contains(*res.Warning, "no enabled ad") {
		t.Fatalf("got %+v, %v; want a resumed group with no enabled ad reported", res, err)
	}
	// On a PAUSED campaign every ad is paused by its cascade and the next campaign resume enables
	// them, so there is nothing to warn about.
	d = &gAdGroupServiceDispatcher{sends: true, toggle: &model.GoogleAdGroupStatusResult{AdGroupID: "333", PreviousStatus: "PAUSED", Outcome: model.MetaAdSetApplied, CampaignStatus: "PAUSED"}}
	s, _ = adSetService(gAdRow(), model.ProviderGoogleAds, d)
	res, err = s.ToggleGoogleAdGroupStatus(context.Background(), gAdGroupPayload("ACTIVE"))
	if err != nil || res.Warning != nil {
		t.Fatalf("got %+v, %v; want no warning on a paused campaign", res, err)
	}
}

func TestListGoogleAds_ReportsTheAdGroupRecord(t *testing.T) {
	d := &gAdServiceDispatcher{list: &model.GoogleCampaignAds{Ads: []model.GoogleCampaignAd{
		{AdGroupID: "333", AdGroupStatus: "PAUSED", AdID: "21", Status: "ENABLED"},
		{AdGroupID: "334", AdGroupStatus: "ENABLED", AdID: "31", Status: "ENABLED"},
	}}}
	s, _ := adSetService(gAdGroupHeldRow(t), model.ProviderGoogleAds, d)
	res, err := s.ListGoogleAds(context.Background(), &briefs.ListGoogleAdsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"})
	if err != nil || len(res.Ads) != 2 || !res.Ads[0].AdGroupDeliberatelyPaused || res.Ads[1].AdGroupDeliberatelyPaused || res.Ads[0].DeliberatelyPaused {
		t.Fatalf("got %+v, %v", res, err)
	}
}
