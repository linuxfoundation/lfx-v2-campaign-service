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

	briefsserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/server"
	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// googleRecommendationDispatcher stands in for the Google Ads adapter's GoogleRecommendationWriter.
type googleRecommendationDispatcher struct {
	err     error
	res     *model.GoogleRecommendationChangeResult
	reached bool
	change  model.GoogleRecommendationChange
}

func (d *googleRecommendationDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *googleRecommendationDispatcher) WriteGoogleRecommendation(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, change model.GoogleRecommendationChange) (*model.GoogleRecommendationChangeResult, error) {
	d.reached = true
	d.change = change
	if d.err != nil {
		return nil, d.err
	}
	if d.res != nil {
		return d.res, nil
	}
	return &model.GoogleRecommendationChangeResult{ResourceName: change.ResourceName, Type: "CAMPAIGN_BUDGET", Action: change.Action, Outcome: model.RecommendationOutcomeDismissed}, nil
}

// refusedRecommendation carries a service-authored reason, as the adapter's refusal does.
type refusedRecommendation struct {
	reason string
	err    error
}

func (e *refusedRecommendation) Error() string                       { return e.err.Error() }
func (e *refusedRecommendation) Unwrap() error                       { return e.err }
func (e *refusedRecommendation) RecommendationRefusalReason() string { return e.reason }

func recChangePayload(action string) *briefs.ChangeGoogleRecommendationPayload {
	return &briefs.ChangeGoogleRecommendationPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
		RecommendationResourceName: " customers/1/recommendations/r1 ", Action: action}
}

func TestChangeGoogleRecommendation_RendersTheResult(t *testing.T) {
	d := &googleRecommendationDispatcher{res: &model.GoogleRecommendationChangeResult{ResourceName: "customers/1/recommendations/r1", Type: "KEYWORD",
		Action: "apply", Outcome: model.RecommendationOutcomeApplied,
		Keyword: &model.RecommendationKeyword{Text: "ebpf", MatchType: "Phrase", AdGroupID: "11", CriterionID: "4000"}}}
	svc, _ := adSchedulesService(t, d, nil)
	res, err := svc.ChangeGoogleRecommendation(context.Background(), recChangePayload("apply"))
	if err != nil {
		t.Fatalf("ChangeGoogleRecommendation: %v", err)
	}
	if d.change.ResourceName != "customers/1/recommendations/r1" || d.change.Action != "apply" {
		t.Errorf("change = %+v, want the trimmed resource name", d.change)
	}
	body, _ := json.Marshal(briefsserver.NewChangeGoogleRecommendationResponseBody(res))
	want := `{"campaign_id":"c1","platform_campaign_id":"555","resource_name":"customers/1/recommendations/r1","type":"KEYWORD",` +
		`"action":"apply","outcome":"APPLIED","keyword":{"text":"ebpf","match_type":"Phrase","ad_group_id":"11","criterion_id":"4000"}}`
	if string(body) != want {
		t.Errorf("wire body = %s\nwant        %s", body, want)
	}
}

func TestChangeGoogleRecommendation_ClaimsTheCampaignFirst(t *testing.T) {
	d := &googleRecommendationDispatcher{}
	svc, _ := adSchedulesService(t, d, domain.ErrPreconditionFailed)
	_, err := svc.ChangeGoogleRecommendation(context.Background(), recChangePayload("dismiss"))
	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) || d.reached {
		t.Fatalf("err = %v reached = %v, want a 409 before the dispatcher", err, d.reached)
	}
}

func TestChangeGoogleRecommendation_OtherPlatformsAre400WithoutContactingTheDispatcher(t *testing.T) {
	d := &googleRecommendationDispatcher{}
	_, err := keywordActionService(t, model.ProviderLinkedInAds, d).ChangeGoogleRecommendation(context.Background(), recChangePayload("dismiss"))
	if _, ok := err.(*briefs.BadRequestError); !ok || d.reached {
		t.Fatalf("got %T (reached %v), want 400 without the dispatcher", err, d.reached)
	}
}

// An unconfirmed change keeps the claim for the cooldown; any other outcome releases it at once.
func TestChangeGoogleRecommendation_UnconfirmedHoldsTheClaim(t *testing.T) {
	for name, tc := range map[string]struct {
		err          error
		wantCooldown bool
	}{
		"unconfirmed": {unconfirmedBidStrategy{}, true},
		"refused":     {&refusedRecommendation{reason: "no", err: fmt.Errorf("x: %w", domain.ErrGoogleRecommendationRejected)}, false},
		"success":     {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			svc, camps := adSchedulesService(t, &googleRecommendationDispatcher{err: tc.err}, nil)
			_, _ = svc.ChangeGoogleRecommendation(context.Background(), recChangePayload("dismiss"))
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

func TestChangeGoogleRecommendation_ClassifiesFailures(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantType string
		wantIn   string
	}{
		{"rejected with reason", &refusedRecommendation{reason: "this service does not apply CAMPAIGN_BUDGET recommendations", err: fmt.Errorf("x: %w", domain.ErrGoogleRecommendationRejected)}, "400", "CAMPAIGN_BUDGET"},
		{"unwritable with reason", &refusedRecommendation{reason: "the recommendation is dismissed", err: fmt.Errorf("x: %w", domain.ErrGoogleRecommendationUnwritable)}, "409", "dismissed"},
		{"gone", fmt.Errorf("%w: r1", domain.ErrGoogleRecommendationGone), "404", "no such recommendation"},
		{"campaign absent", fmt.Errorf("%w: c", domain.ErrPlatformCampaignAbsent), "404", "campaign"},
		{"account mismatch", domain.ErrCampaignAccountMismatch, "409", "different ad account"},
		{"unconfirmed", unconfirmedBidStrategy{}, "503", "read the recommendations again"},
		{"upstream failure", errors.New("boom"), "503", "not modified"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, _ := adSchedulesService(t, &googleRecommendationDispatcher{err: tc.err}, nil)
			_, err := svc.ChangeGoogleRecommendation(context.Background(), recChangePayload("dismiss"))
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
