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
)

// googleAdTextDispatcher stands in for the Google Ads adapter's GoogleAdTextReader and Writer.
type googleAdTextDispatcher struct {
	err     error
	state   *model.GoogleAdText
	reached bool
	change  model.GoogleAdTextChange
}

func (d *googleAdTextDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *googleAdTextDispatcher) ReadGoogleAdText(context.Context, string, model.Provider, *model.Campaign, string, string) (*model.GoogleAdText, error) {
	d.reached = true
	return d.state, d.err
}

func (d *googleAdTextDispatcher) WriteGoogleAdText(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, change model.GoogleAdTextChange) (*model.GoogleAdText, error) {
	d.reached = true
	d.change = change
	if d.err != nil {
		return nil, d.err
	}
	if d.state != nil {
		return d.state, nil
	}
	return &model.GoogleAdText{AdGroupID: change.AdGroupID, AdID: change.AdID, AdType: "RESPONSIVE_SEARCH_AD",
		EditableFields: []string{"headlines", "descriptions", "path1", "path2"}, UpdatedFields: []string{"path1"}}, nil
}

// refusedAdText carries a service-authored reason, as the adapter's refusal does.
type refusedAdText struct {
	reason string
	err    error
}

func (e *refusedAdText) Error() string               { return e.err.Error() }
func (e *refusedAdText) Unwrap() error               { return e.err }
func (e *refusedAdText) AdTextRefusalReason() string { return e.reason }

func adTextPayload() *briefs.UpdateGoogleAdTextPayload {
	p1 := "kubecon"
	return &briefs.UpdateGoogleAdTextPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", AdGroupID: "55", AdID: "66", Path1: &p1}
}

func TestGetGoogleAdText_RendersTheRead(t *testing.T) {
	pin := "HEADLINE_1"
	d := &googleAdTextDispatcher{state: &model.GoogleAdText{AdGroupID: "55", AdID: "66", AdType: "RESPONSIVE_DISPLAY_AD", Editable: true,
		EditableFields: []string{"headlines", "long_headline", "descriptions", "business_name"},
		Headlines:      []model.GoogleAdTextLine{{Text: "H", PinnedField: pin}}, LongHeadline: "Long", BusinessName: "LF"}}
	svc, _ := adSchedulesService(t, d, nil)
	res, err := svc.GetGoogleAdText(context.Background(), &briefs.GetGoogleAdTextPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", AdGroupID: "55", AdID: "66"})
	if err != nil {
		t.Fatalf("GetGoogleAdText: %v", err)
	}
	// A scalar the type lacks (path1) is absent; lists are never null; no warning on a read.
	if res.PlatformCampaignID != "555" || res.LongHeadline == nil || *res.LongHeadline != "Long" || res.Path1 != nil ||
		res.Descriptions == nil || res.UpdatedFields == nil || res.Warning != nil || res.Headlines[0].PinnedField == nil {
		t.Fatalf("result = %+v", res)
	}
}

func TestUpdateGoogleAdText_PassesTheChangeAndWarns(t *testing.T) {
	d := &googleAdTextDispatcher{}
	svc, _ := adSchedulesService(t, d, nil)
	p := adTextPayload()
	pin := "HEADLINE_2"
	p.Headlines = []*briefs.GoogleAdTextLine{{Text: "A"}, {Text: "B", PinnedField: &pin}}
	res, err := svc.UpdateGoogleAdText(context.Background(), p)
	if err != nil {
		t.Fatalf("UpdateGoogleAdText: %v", err)
	}
	c := d.change
	if c.AdGroupID != "55" || c.AdID != "66" || c.Path1 == nil || *c.Path1 != "kubecon" || len(c.Headlines) != 2 ||
		c.Headlines[1].PinnedField != "HEADLINE_2" || c.Descriptions != nil || c.Path2 != nil {
		t.Fatalf("change = %+v", c)
	}
	if res.Warning == nil || !strings.Contains(*res.Warning, "reviews") {
		t.Fatalf("warning = %v", res.Warning)
	}
	// Nothing sent: no warning.
	d.state = &model.GoogleAdText{AdGroupID: "55", AdID: "66", UpdatedFields: []string{}}
	if res, err = svc.UpdateGoogleAdText(context.Background(), adTextPayload()); err != nil || res.Warning != nil {
		t.Fatalf("unchanged: res %+v err %v", res, err)
	}
}

func TestUpdateGoogleAdText_RefusesBeforeTheDispatcher(t *testing.T) {
	for name, p := range map[string]*briefs.UpdateGoogleAdTextPayload{
		"no field": {ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", AdGroupID: "55", AdID: "66"},
		"null line": func() *briefs.UpdateGoogleAdTextPayload {
			p := adTextPayload()
			p.Headlines = []*briefs.GoogleAdTextLine{nil}
			return p
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			d := &googleAdTextDispatcher{}
			svc, camps := adSchedulesService(t, d, nil)
			_, err := svc.UpdateGoogleAdText(context.Background(), p)
			var bad *briefs.BadRequestError
			if !errors.As(err, &bad) || d.reached || camps.released != 0 {
				t.Fatalf("err = %v reached = %v released = %d, want a 400 before the claim", err, d.reached, camps.released)
			}
		})
	}
}

func TestUpdateGoogleAdText_ClaimsTheCampaignFirst(t *testing.T) {
	d := &googleAdTextDispatcher{}
	svc, _ := adSchedulesService(t, d, domain.ErrPreconditionFailed)
	_, err := svc.UpdateGoogleAdText(context.Background(), adTextPayload())
	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) || d.reached {
		t.Fatalf("err = %v reached = %v, want a 409 before the dispatcher", err, d.reached)
	}
}

// An unconfirmed write keeps the claim for the cooldown; any other outcome releases it at once.
func TestUpdateGoogleAdText_UnconfirmedHoldsTheClaim(t *testing.T) {
	for name, tc := range map[string]struct {
		err          error
		wantCooldown bool
	}{
		"unconfirmed": {unconfirmedBidStrategy{}, true},
		"refused":     {&refusedAdText{reason: "no", err: fmt.Errorf("x: %w", domain.ErrGoogleAdTextRejected)}, false},
		"success":     {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			svc, camps := adSchedulesService(t, &googleAdTextDispatcher{err: tc.err}, nil)
			_, _ = svc.UpdateGoogleAdText(context.Background(), adTextPayload())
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

// classifyGoogleAdTextError is the endpoint's status contract.
func TestUpdateGoogleAdText_ClassifiesFailures(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantType string
		wantIn   string
	}{
		{"rejected with reason", &refusedAdText{reason: "headline \"x\" is listed more than once", err: fmt.Errorf("x: %w", domain.ErrGoogleAdTextRejected)}, "400", "more than once"},
		{"unwritable with reason", &refusedAdText{reason: "this service does not change the text of a video ad", err: fmt.Errorf("x: %w", domain.ErrGoogleAdTextUnwritable)}, "409", "video ad"},
		{"unsupported", fmt.Errorf("%w: x", domain.ErrGoogleAdTextUnsupported), "400", "Google Ads campaigns only"},
		{"campaign absent", fmt.Errorf("%w: c", domain.ErrPlatformCampaignAbsent), "404", "campaign"},
		{"account mismatch", fmt.Errorf("%w", domain.ErrCampaignAccountMismatch), "409", "different ad account"},
		{"unconfirmed", unconfirmedBidStrategy{}, "503", "read the ad again"},
		{"upstream failure", errors.New("boom"), "503", "not modified"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, _ := adSchedulesService(t, &googleAdTextDispatcher{err: tc.err}, nil)
			_, err := svc.UpdateGoogleAdText(context.Background(), adTextPayload())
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
