// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// scheduleWriterDispatcher implements ONLY ScheduleWriter; on success it records the end on the row
// the way the LinkedIn adapter does.
type scheduleWriterDispatcher struct {
	err       error
	calls     int
	gotChange model.ScheduleChange
}

func (d *scheduleWriterDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *scheduleWriterDispatcher) WriteSchedule(_ context.Context, _ string, _ model.Provider, c *model.Campaign, change model.ScheduleChange) error {
	d.calls++
	d.gotChange = change
	if d.err == nil {
		end, _ := time.Parse("2006-01-02", change.EndDate)
		c.EndDate = &end
		c.ConfigSnapshot = json.RawMessage(`{"endDate":"` + change.EndDate + `"}`)
	}
	return d.err
}

func schedulePayload(endDate string) *briefs.UpdateCampaignSchedulePayload {
	im := "3"
	return &briefs.UpdateCampaignSchedulePayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, EndDate: endDate}
}

func TestUpdateCampaignSchedule_HappyPathForwardsAndPersistsTheEnd(t *testing.T) {
	d := &scheduleWriterDispatcher{}
	s, camps := budgetService(t, targetingCampaign(), d)
	res, err := s.UpdateCampaignSchedule(ctxWithActor(&model.Actor{Username: "mrautela"}), schedulePayload("2026-08-31"))
	if err != nil {
		t.Fatalf("UpdateCampaignSchedule: %v", err)
	}
	if d.calls != 1 || d.gotChange.EndDate != "2026-08-31" {
		t.Fatalf("dispatcher got %+v after %d call(s)", d.gotChange, d.calls)
	}
	if camps.got == nil || camps.got.EndDate == nil || camps.got.EndDate.Format("2006-01-02") != "2026-08-31" ||
		string(camps.got.ConfigSnapshot) != `{"endDate":"2026-08-31"}` {
		t.Fatalf("persisted row = %+v, want the adapter's end date and snapshot", camps.got)
	}
	if camps.got.UpdatedBy == nil || camps.got.UpdatedBy.Username != "mrautela" || res.Version != 4 {
		t.Errorf("UpdatedBy = %+v, version = %d", camps.got.UpdatedBy, res.Version)
	}
}

// scheduleRefusal is an adapter refusal carrying its own client-safe reason.
type scheduleRefusal struct {
	sentinel error
	reason   string
}

func (r scheduleRefusal) Error() string                 { return "upstream-secret " + r.reason }
func (r scheduleRefusal) Unwrap() error                 { return r.sentinel }
func (r scheduleRefusal) ScheduleRefusalReason() string { return r.reason }

func TestUpdateCampaignSchedule_DispatcherErrorsMapToStatuses(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want func(error) bool
	}{
		{"unsupported", ErrScheduleUnsupported, isBadRequest},
		{"rejected", ErrScheduleRejected, isBadRequest},
		{"rejected with a reason", scheduleRefusal{ErrScheduleRejected, "end_date 2026-08-01 is in the past"}, func(err error) bool {
			var bad *briefs.BadRequestError
			return errors.As(err, &bad) && strings.Contains(bad.Message, "is in the past") && !strings.Contains(bad.Message, "upstream-secret")
		}},
		{"unwritable", ErrScheduleUnwritable, isConflict},
		{"unwritable with a reason", scheduleRefusal{ErrScheduleUnwritable, "the campaign is ARCHIVED on LinkedIn"}, func(err error) bool {
			var ce *briefs.ConflictError
			return errors.As(err, &ce) && strings.Contains(ce.Message, "ARCHIVED") && !strings.Contains(ce.Message, "upstream-secret")
		}},
		{"unknown provenance", domain.ErrCampaignProvenanceUnknown, isConflict},
		{"account mismatch", ErrCampaignAccountMismatch, isConflict},
		{"absent upstream", domain.ErrPlatformCampaignAbsent, isNotFound},
		{"system connection unusable", domain.ErrSystemConnectionNotUsable, isInternal},
		{"definite platform failure", errors.New("linkedin returned 403"), isUnavailable},
		// A targeting sentinel is not this endpoint's and must not be dressed up as a schedule refusal.
		{"targeting sentinel", ErrTargetingUnwritable, isUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &scheduleWriterDispatcher{err: tc.err}
			s, camps := budgetService(t, targetingCampaign(), d)
			_, err := s.UpdateCampaignSchedule(context.Background(), schedulePayload("2026-08-31"))
			if err == nil || !tc.want(err) {
				t.Fatalf("unexpected error %T: %v", err, err)
			}
			if camps.got != nil {
				t.Error("the row must not be written when the platform change did not happen")
			}
			if camps.releases != 1 || len(camps.cooldowns) != 0 {
				t.Errorf("releases = %d, cooldowns = %v; want one release", camps.releases, camps.cooldowns)
			}
		})
	}
}

func TestUpdateCampaignSchedule_UnconfirmedHoldsTheLockAndDoesNotPersist(t *testing.T) {
	d := &scheduleWriterDispatcher{err: unconfirmedErr{}}
	s, camps := budgetService(t, targetingCampaign(), d)
	_, err := s.UpdateCampaignSchedule(context.Background(), schedulePayload("2026-08-31"))
	var u *briefs.ConnServiceUnavailableError
	if !errors.As(err, &u) || !strings.Contains(u.Message, "verify the end date") {
		t.Fatalf("err = %v", err)
	}
	if camps.got != nil || camps.releases != 0 || len(camps.cooldowns) != 1 {
		t.Errorf("got=%v releases=%d cooldowns=%v", camps.got, camps.releases, camps.cooldowns)
	}
}

func TestUpdateCampaignSchedule_UnsupportedPlatformIsBadRequest(t *testing.T) {
	camp := targetingCampaign()
	camp.Platform = model.ProviderMicrosoftAds
	s, camps := budgetService(t, camp, plainDispatcher{})
	_, err := s.UpdateCampaignSchedule(context.Background(), schedulePayload("2026-08-31"))
	var bad *briefs.BadRequestError
	if !errors.As(err, &bad) || !strings.Contains(bad.Message, "date changes are supported for LinkedIn, Reddit, Google Ads and Meta campaigns only") || camps.got != nil {
		t.Fatalf("err = %v, written = %v", err, camps.got != nil)
	}
}

func TestUpdateCampaignSchedule_RefusedStatesBeforeTheClaim(t *testing.T) {
	stale := schedulePayload("2026-08-31")
	s4 := "4"
	stale.IfMatch = &s4
	noIfMatch := schedulePayload("2026-08-31")
	noIfMatch.IfMatch = nil
	unprovisioned := targetingCampaign()
	unprovisioned.PlatformCampaignID = ""
	pending := targetingCampaign()
	pending.Status = model.CampaignStatusPending
	for _, tc := range []struct {
		name string
		camp *model.Campaign
		p    *briefs.UpdateCampaignSchedulePayload
	}{
		{"stale etag", targetingCampaign(), stale},
		{"no If-Match", targetingCampaign(), noIfMatch},
		{"empty end date", targetingCampaign(), schedulePayload("")},
		{"unprovisioned", unprovisioned, schedulePayload("2026-08-31")},
		{"pending", pending, schedulePayload("2026-08-31")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &scheduleWriterDispatcher{}
			s, camps := budgetService(t, tc.camp, d)
			if _, err := s.UpdateCampaignSchedule(context.Background(), tc.p); err == nil {
				t.Fatal("accepted")
			}
			if d.calls != 0 || camps.got != nil {
				t.Error("the platform was contacted, or the row written, for a refusal the row decides")
			}
		})
	}
}

// A start_date moves only a Google Ads campaign (#925); LinkedIn and Reddit would drop it silently.
func TestUpdateCampaignSchedule_StartDateIsGoogleAdsOnly(t *testing.T) {
	start := "2026-08-01"
	t.Run("refused for LinkedIn before the claim", func(t *testing.T) {
		d := &scheduleWriterDispatcher{}
		s, camps := budgetService(t, targetingCampaign(), d)
		p := schedulePayload("2026-08-31")
		p.StartDate = &start
		_, err := s.UpdateCampaignSchedule(context.Background(), p)
		var bad *briefs.BadRequestError
		if !errors.As(err, &bad) || !strings.Contains(bad.Message, "Google Ads campaigns only") || d.calls != 0 || camps.got != nil || camps.releases != 0 {
			t.Fatalf("err = %v, calls = %d, releases = %d", err, d.calls, camps.releases)
		}
	})
	t.Run("forwarded for Google Ads", func(t *testing.T) {
		d := &scheduleWriterDispatcher{}
		c := targetingCampaign()
		c.Platform = model.ProviderGoogleAds
		s, _ := budgetService(t, c, d)
		p := schedulePayload("2026-08-31")
		p.StartDate = &start
		if _, err := s.UpdateCampaignSchedule(context.Background(), p); err != nil {
			t.Fatalf("UpdateCampaignSchedule: %v", err)
		}
		if d.gotChange != (model.ScheduleChange{StartDate: "2026-08-01", EndDate: "2026-08-31"}) {
			t.Fatalf("dispatcher got %+v", d.gotChange)
		}
	})
}
