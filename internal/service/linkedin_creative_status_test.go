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

// cs#982: the LinkedIn per-creative lever's service half — the flag, and when the record is set,
// kept, withdrawn and cleared (the Reddit and Meta levers' rules).

type liCreativeDispatcher struct {
	toggleErr error
	toggle    *model.LinkedInCreativeStatusResult
	reached   int
	gotID     string
	sends     bool
}

func (d *liCreativeDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *liCreativeDispatcher) ToggleLinkedInCreativeStatus(ctx context.Context, _ string, _ model.Provider, _ *model.Campaign, id, _ string, beforeWrite MetaAdSetBeforeWrite) (*model.LinkedInCreativeStatusResult, error) {
	d.reached++
	d.gotID = id
	if d.sends && beforeWrite != nil {
		if err := beforeWrite(ctx); err != nil {
			return nil, fmt.Errorf("nothing was sent: %w", err)
		}
	}
	return d.toggle, d.toggleErr
}

func liCreativeRow() *model.Campaign {
	return &model.Campaign{ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderLinkedInAds,
		PlatformCampaignID: "777", Status: model.CampaignStatusCreated, Version: 3,
		Result: json.RawMessage(`{"accountId":"123456789","campaignId":"777"}`)}
}

func liCreativeHeldRow(t *testing.T) *model.Campaign {
	t.Helper()
	c := liCreativeRow()
	res, err := model.WithLinkedInUserPausedCreative(c.Result, "901", true)
	if err != nil {
		t.Fatal(err)
	}
	c.Result = res
	return c
}

func liCreativeHeld(repo *adSetRepo) bool {
	repo.dataMu.Lock()
	defer repo.dataMu.Unlock()
	return model.LinkedInCreativeHeldPaused(repo.got.Result, "901")
}

func liCreativePayload(status string) *briefs.ToggleLinkedinCreativeStatusPayload {
	v := "3"
	return &briefs.ToggleLinkedinCreativeStatusPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", CreativeID: "901", Status: status, IfMatch: &v}
}

func TestToggleLinkedInCreativeStatus_FlagOffIs400BeforeAnything(t *testing.T) {
	for _, v := range []string{"", "TRUE", "1"} {
		t.Setenv(constants.EnvLinkedInAdsCreativeStatusEnabled, v)
		d := &liCreativeDispatcher{}
		s, repo := adSetService(liCreativeRow(), model.ProviderLinkedInAds, d)
		_, err := s.ToggleLinkedinCreativeStatus(context.Background(), liCreativePayload("PAUSED"))
		if !isStatus(err, 400) || !strings.Contains(errMessage(err), "LINKEDIN_ADS_CREATIVE_STATUS_ENABLED") {
			t.Fatalf("flag %q: %T %q", v, err, errMessage(err))
		}
		if d.reached != 0 || repo.replaces != 0 {
			t.Fatalf("flag %q: reached %d, writes %d", v, d.reached, repo.replaces)
		}
	}
}

func TestToggleLinkedInCreativeStatus_Record(t *testing.T) {
	applied := &model.LinkedInCreativeStatusResult{CreativeID: "901", PreviousStatus: "ACTIVE", Outcome: model.MetaAdSetApplied}
	cases := []struct {
		name       string
		row        func(t *testing.T) *model.Campaign
		status     string
		d          *liCreativeDispatcher
		wantCode   int
		wantMsg    string
		wantHeld   bool
		wantWrites int
		wantEtag   string
		wantCool   int
	}{
		{name: "pause is recorded before the write", row: func(*testing.T) *model.Campaign { return liCreativeRow() }, status: "PAUSED",
			d: &liCreativeDispatcher{sends: true, toggle: applied}, wantHeld: true, wantWrites: 1, wantEtag: `"4"`},
		{name: "already paused is still recorded", row: func(*testing.T) *model.Campaign { return liCreativeRow() }, status: "PAUSED",
			d:        &liCreativeDispatcher{toggle: &model.LinkedInCreativeStatusResult{CreativeID: "901", PreviousStatus: "PAUSED", Outcome: model.MetaAdSetAlreadyInState}},
			wantHeld: true, wantWrites: 1, wantEtag: `"4"`},
		{name: "confirmed resume clears the record", row: liCreativeHeldRow, status: "ACTIVE",
			d: &liCreativeDispatcher{sends: true, toggle: applied}, wantWrites: 1, wantEtag: `"4"`},
		{name: "resume of a creative not on record writes no record", row: func(*testing.T) *model.Campaign { return liCreativeRow() }, status: "ACTIVE",
			d: &liCreativeDispatcher{sends: true, toggle: applied}, wantEtag: `"3"`},
		{name: "unconfirmed pause stays on record", row: func(*testing.T) *model.Campaign { return liCreativeRow() }, status: "PAUSED",
			d:        &liCreativeDispatcher{sends: true, toggleErr: adSetUnconfirmedErr{msg: "linkedin 502"}},
			wantCode: 503, wantMsg: "the creative status change is unconfirmed — it may or may not have been applied on LinkedIn; " + repeatCallAdvice,
			wantHeld: true, wantWrites: 1, wantCool: 1},
		{name: "unconfirmed resume keeps the record", row: liCreativeHeldRow, status: "ACTIVE",
			d:        &liCreativeDispatcher{sends: true, toggleErr: adSetUnconfirmedErr{msg: "linkedin 502"}},
			wantCode: 503, wantHeld: true, wantCool: 1},
		{name: "definitely refused pause withdraws the record", row: func(*testing.T) *model.Campaign { return liCreativeRow() }, status: "PAUSED",
			d:        &liCreativeDispatcher{sends: true, toggleErr: errors.New("linkedin refused")},
			wantCode: 503, wantMsg: "the creative's status could not be changed; nothing was changed on LinkedIn", wantWrites: 2},
		{name: "in review is a clear 409 and withdraws the record", row: func(*testing.T) *model.Campaign { return liCreativeRow() }, status: "PAUSED",
			d:        &liCreativeDispatcher{sends: true, toggleErr: fmt.Errorf("x: %w", domain.ErrLinkedInCreativeInReview)},
			wantCode: 409, wantMsg: "LinkedIn is still reviewing this ad, and an ad in review cannot be paused — nothing was changed; wait for the review to finish and try again, or pause the whole campaign", wantWrites: 2},
		{name: "a creative of another campaign is 409", row: func(*testing.T) *model.Campaign { return liCreativeRow() }, status: "ACTIVE",
			d:        &liCreativeDispatcher{toggleErr: fmt.Errorf("x: %w", domain.ErrLinkedInCreativeNotInCampaign)},
			wantCode: 409},
		{name: "an adopted campaign is 409", row: func(*testing.T) *model.Campaign { return liCreativeRow() }, status: "ACTIVE",
			d:        &liCreativeDispatcher{toggleErr: fmt.Errorf("x: %w", domain.ErrLinkedInCreativeAdopted)},
			wantCode: 409},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsCreativeStatusEnabled, "true")
			s, repo := adSetService(tc.row(t), model.ProviderLinkedInAds, tc.d)
			res, err := s.ToggleLinkedinCreativeStatus(context.Background(), liCreativePayload(tc.status))
			if tc.wantCode != 0 {
				if !isStatus(err, tc.wantCode) || (tc.wantMsg != "" && errMessage(err) != tc.wantMsg) {
					t.Fatalf("err = %T %q", err, errMessage(err))
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if res.CreativeID != "901" || res.DeliberatelyPaused != tc.wantHeld || *res.Etag != tc.wantEtag {
					t.Fatalf("got %+v (etag %v)", res, *res.Etag)
				}
			}
			if liCreativeHeld(repo) != tc.wantHeld || repo.replaces != tc.wantWrites || repo.cooldowns != tc.wantCool {
				t.Fatalf("held %v, writes %d, cooldowns %d", liCreativeHeld(repo), repo.replaces, repo.cooldowns)
			}
		})
	}
}

func TestToggleLinkedInCreativeStatus_OtherPlatformsAre400(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsCreativeStatusEnabled, "true")
	d := &adToggleDispatcher{}
	s, _ := adSetService(recordedMetaRow(), model.ProviderMetaAds, d)
	_, err := s.ToggleLinkedinCreativeStatus(context.Background(), liCreativePayload("PAUSED"))
	if !isStatus(err, 400) || d.reached != 0 {
		t.Fatalf("err = %T %q, reached %d", err, errMessage(err), d.reached)
	}
}

// The LinkedIn lever's recovery advice names the repeated call and no Reddit read (cs#982).
func TestLinkedInCreativeLeverAdvice_NamesNoRedditRead(t *testing.T) {
	n := linkedInCreativeLeverNoun
	for _, m := range []string{
		n.recordAdvice("paused"), n.recordAdvice("resumed"),
		errMessage(n.errClaimLost()), errMessage(n.errUnconfirmed()),
		errMessage(pauseRecordErr(n, errMetaAdSetRecordUnknown, true, "paused")),
	} {
		if !strings.Contains(m, repeatCallAdvice) || strings.Contains(m, "reddit") || strings.Contains(m, "Reddit") || strings.Contains(m, "Meta") {
			t.Errorf("advice %q", m)
		}
	}
}
