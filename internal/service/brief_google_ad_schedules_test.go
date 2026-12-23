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

	briefsclient "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/client"
	briefsserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/server"
	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// googleAdSchedulesDispatcher stands in for the Google Ads adapter's GoogleAdSchedulesReader and Writer.
type googleAdSchedulesDispatcher struct {
	err     error
	state   *model.GoogleAdSchedules
	reached bool
	change  model.GoogleAdSchedulesChange
}

func (d *googleAdSchedulesDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *googleAdSchedulesDispatcher) ReadGoogleAdSchedules(context.Context, string, model.Provider, *model.Campaign) (*model.GoogleAdSchedules, error) {
	d.reached = true
	return d.state, d.err
}

func (d *googleAdSchedulesDispatcher) WriteGoogleAdSchedules(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, change model.GoogleAdSchedulesChange) (*model.GoogleAdSchedules, error) {
	d.reached = true
	d.change = change
	if d.err != nil {
		return nil, d.err
	}
	if d.state == nil {
		return &model.GoogleAdSchedules{ChannelType: "SEARCH", Schedules: change.Schedules}, nil
	}
	return d.state, nil
}

// refusedAdSchedules carries a service-authored reason, as the adapter's refusal does.
type refusedAdSchedules struct {
	reason string
	err    error
}

func (e *refusedAdSchedules) Error() string                    { return e.err.Error() }
func (e *refusedAdSchedules) Unwrap() error                    { return e.err }
func (e *refusedAdSchedules) AdSchedulesRefusalReason() string { return e.reason }

func schedulesPayload(items ...*briefs.GoogleAdScheduleInterval) *briefs.UpdateGoogleAdSchedulesPayload {
	return &briefs.UpdateGoogleAdSchedulesPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", AdSchedules: items}
}

func adSchedulesService(t *testing.T, d PlatformDispatcher, claimErr error) (*BriefService, *releaseRecordingRepo) {
	t.Helper()
	camps := &releaseRecordingRepo{fakeCampaignRepo: &fakeCampaignRepo{byID: map[string]*model.Campaign{
		"c1": {ID: "c1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "555"},
	}, claimVersionErr: claimErr}}
	jobs := newFakeJobRepo()
	return NewBriefService(newFakeBriefRepo(), camps, jobs, NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: d})), camps
}

func TestGetGoogleAdSchedules_RendersTheRead(t *testing.T) {
	b := 1.2
	d := &googleAdSchedulesDispatcher{state: &model.GoogleAdSchedules{ChannelType: "SEARCH", Editable: true, BidModifierAllowed: true,
		Schedules: []model.GoogleAdSchedule{{DayOfWeek: "MONDAY", StartHour: 9, EndHour: 17, BidModifier: &b}}}}
	svc, _ := adSchedulesService(t, d, nil)
	res, err := svc.GetGoogleAdSchedules(context.Background(), &briefs.GetGoogleAdSchedulesPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"})
	if err != nil {
		t.Fatalf("GetGoogleAdSchedules: %v", err)
	}
	if res.PlatformCampaignID != "555" || !res.Editable || !res.BidModifierAllowed || len(res.AdSchedules) != 1 ||
		res.AdSchedules[0].DayOfWeek != "MONDAY" || res.AdSchedules[0].BidModifier == nil || *res.AdSchedules[0].BidModifier != 1.2 {
		t.Fatalf("result = %+v", res)
	}
	// An empty schedule renders as [], never null.
	d.state = &model.GoogleAdSchedules{ChannelType: "SEARCH"}
	res, err = svc.GetGoogleAdSchedules(context.Background(), &briefs.GetGoogleAdSchedulesPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"})
	if err != nil || res.AdSchedules == nil {
		t.Fatalf("empty: res %+v err %v", res, err)
	}
}

func TestUpdateGoogleAdSchedules_PassesTheIntervals(t *testing.T) {
	d := &googleAdSchedulesDispatcher{}
	svc, _ := adSchedulesService(t, d, nil)
	b := 1.5
	_, err := svc.UpdateGoogleAdSchedules(context.Background(), schedulesPayload(
		&briefs.GoogleAdScheduleInterval{DayOfWeek: "friday", StartHour: 8, StartMinute: 30, EndHour: 10, EndMinute: 45, BidModifier: &b}))
	if err != nil {
		t.Fatalf("UpdateGoogleAdSchedules: %v", err)
	}
	got := d.change.Schedules
	if len(got) != 1 || got[0].DayOfWeek != "friday" || got[0].StartMinute != 30 || got[0].EndMinute != 45 || got[0].BidModifier == nil || *got[0].BidModifier != 1.5 {
		t.Fatalf("change = %+v", d.change)
	}
}

func TestUpdateGoogleAdSchedules_RefusesBeforeTheDispatcher(t *testing.T) {
	one := &briefs.GoogleAdScheduleInterval{DayOfWeek: "MONDAY", StartHour: 9, EndHour: 17}
	for name, p := range map[string]*briefs.UpdateGoogleAdSchedulesPayload{
		"absent list": {ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"},
		"clear with list": func() *briefs.UpdateGoogleAdSchedulesPayload {
			p := schedulesPayload(one)
			p.ClearAdSchedules = true
			return p
		}(),
		"null item": schedulesPayload(one, nil),
	} {
		t.Run(name, func(t *testing.T) {
			d := &googleAdSchedulesDispatcher{}
			svc, _ := adSchedulesService(t, d, nil)
			_, err := svc.UpdateGoogleAdSchedules(context.Background(), p)
			var bad *briefs.BadRequestError
			if !errors.As(err, &bad) || d.reached {
				t.Fatalf("err = %v reached = %v, want a 400 before the dispatcher", err, d.reached)
			}
		})
	}
}

// clear_ad_schedules survives the generated client, which drops an empty list; the service then
// sends an empty change.
func TestUpdateGoogleAdSchedules_ClearThroughTheGeneratedClient(t *testing.T) {
	cp := &briefs.UpdateGoogleAdSchedulesPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", AdSchedules: []*briefs.GoogleAdScheduleInterval{}, ClearAdSchedules: true}
	raw, err := json.Marshal(briefsclient.NewUpdateGoogleAdSchedulesRequestBody(cp))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "ad_schedules\":[") {
		t.Fatalf("body %s unexpectedly carries the empty list", raw)
	}
	var body briefsserver.UpdateGoogleAdSchedulesRequestBody
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	p := briefsserver.NewUpdateGoogleAdSchedulesPayload(&body, "cncf", "b1", "c1", nil)
	d := &googleAdSchedulesDispatcher{}
	svc, _ := adSchedulesService(t, d, nil)
	if _, err := svc.UpdateGoogleAdSchedules(context.Background(), p); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if !d.reached || d.change.Schedules == nil || len(d.change.Schedules) != 0 {
		t.Fatalf("change = %+v reached %v, want an empty, non-nil list", d.change, d.reached)
	}
}

func TestUpdateGoogleAdSchedules_ClaimsTheCampaignFirst(t *testing.T) {
	d := &googleAdSchedulesDispatcher{}
	svc, _ := adSchedulesService(t, d, domain.ErrPreconditionFailed)
	_, err := svc.UpdateGoogleAdSchedules(context.Background(), schedulesPayload(&briefs.GoogleAdScheduleInterval{DayOfWeek: "MONDAY", StartHour: 9, EndHour: 17}))
	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) || d.reached {
		t.Fatalf("err = %v reached = %v, want a 409 before the dispatcher", err, d.reached)
	}
}

// An unconfirmed write keeps the claim for the cooldown; any other outcome releases it at once.
func TestUpdateGoogleAdSchedules_UnconfirmedHoldsTheClaim(t *testing.T) {
	for name, tc := range map[string]struct {
		err          error
		wantCooldown bool
	}{
		"unconfirmed": {unconfirmedBidStrategy{}, true},
		"refused":     {&refusedAdSchedules{reason: "no", err: fmt.Errorf("x: %w", domain.ErrGoogleAdSchedulesRejected)}, false},
		"success":     {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			svc, camps := adSchedulesService(t, &googleAdSchedulesDispatcher{err: tc.err}, nil)
			_, _ = svc.UpdateGoogleAdSchedules(context.Background(), schedulesPayload(&briefs.GoogleAdScheduleInterval{DayOfWeek: "MONDAY", StartHour: 9, EndHour: 17}))
			if tc.wantCooldown {
				if len(camps.cooldowns) != 1 || camps.cooldowns[0] != unconfirmedLockCooldown || camps.released != 0 {
					t.Fatalf("cooldowns %v released %d, want one cooldown release and none at once", camps.cooldowns, camps.released)
				}
				return
			}
			if len(camps.cooldowns) != 0 || camps.released != 1 {
				t.Fatalf("cooldowns %v released %d, want one release at once", camps.cooldowns, camps.released)
			}
		})
	}
}

// classifyGoogleAdSchedulesError is the endpoint's status contract.
func TestUpdateGoogleAdSchedules_ClassifiesFailures(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantType string
		wantIn   string
	}{
		{"rejected with reason", &refusedAdSchedules{reason: "ad schedule 1 overlaps ad schedule 0", err: fmt.Errorf("x: %w", domain.ErrGoogleAdSchedulesRejected)}, "400", "overlaps"},
		{"unwritable with reason", &refusedAdSchedules{reason: "this campaign was not created by this service", err: fmt.Errorf("x: %w", domain.ErrGoogleAdSchedulesUnwritable)}, "409", "not created by this service"},
		{"campaign absent", fmt.Errorf("%w: c", domain.ErrPlatformCampaignAbsent), "404", "campaign"},
		{"account mismatch", fmt.Errorf("%w", domain.ErrCampaignAccountMismatch), "409", "different ad account"},
		{"unconfirmed", unconfirmedBidStrategy{}, "503", "read the ad schedule again"},
		{"upstream failure", errors.New("boom"), "503", "not modified"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, _ := adSchedulesService(t, &googleAdSchedulesDispatcher{err: tc.err}, nil)
			_, err := svc.UpdateGoogleAdSchedules(context.Background(), schedulesPayload(&briefs.GoogleAdScheduleInterval{DayOfWeek: "MONDAY", StartHour: 9, EndHour: 17}))
			var (
				bad      *briefs.BadRequestError
				conflict *briefs.ConflictError
				notFound *briefs.NotFoundError
				unavail  *briefs.ConnServiceUnavailableError
				got, msg string
			)
			switch {
			case errors.As(err, &bad):
				got, msg = "400", bad.Message
			case errors.As(err, &conflict):
				got, msg = "409", conflict.Message
			case errors.As(err, &notFound):
				got, msg = "404", notFound.Message
			case errors.As(err, &unavail):
				got, msg = "503", unavail.Message
			default:
				t.Fatalf("unexpected error %T %v", err, err)
			}
			if got != tc.wantType || !strings.Contains(msg, tc.wantIn) {
				t.Fatalf("got %s %q, want %s containing %q", got, msg, tc.wantType, tc.wantIn)
			}
		})
	}
}
