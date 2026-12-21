// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// bidStrategyDispatcher stands in for the Google Ads adapter's BidStrategyReader and Writer.
type bidStrategyDispatcher struct {
	err     error
	state   *model.GoogleBidStrategy
	reached bool
	change  model.BidStrategyChange
}

func (d *bidStrategyDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *bidStrategyDispatcher) ReadBidStrategy(context.Context, string, model.Provider, *model.Campaign) (*model.GoogleBidStrategy, error) {
	d.reached = true
	return d.state, d.err
}

func (d *bidStrategyDispatcher) WriteBidStrategy(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, change model.BidStrategyChange) (*model.GoogleBidStrategy, error) {
	d.reached = true
	d.change = change
	return d.state, d.err
}

// refusedBidStrategy carries a service-authored reason, as the adapter's refusal does.
type refusedBidStrategy struct {
	reason string
	err    error
}

func (e *refusedBidStrategy) Error() string                    { return e.err.Error() }
func (e *refusedBidStrategy) Unwrap() error                    { return e.err }
func (e *refusedBidStrategy) BidStrategyRefusalReason() string { return e.reason }

type unconfirmedBidStrategy struct{}

func (unconfirmedBidStrategy) Error() string     { return "maybe applied" }
func (unconfirmedBidStrategy) Unconfirmed() bool { return true }

func bidStrategyUpdatePayload(strategy string, cpa *float64) *briefs.UpdateGoogleBidStrategyPayload {
	return &briefs.UpdateGoogleBidStrategyPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", Strategy: strategy, TargetCpa: cpa}
}

func TestGetGoogleBidStrategy_RendersTheRead(t *testing.T) {
	d := &bidStrategyDispatcher{state: &model.GoogleBidStrategy{
		ChannelType: "SEARCH", GoogleType: "MAXIMIZE_CONVERSIONS", Strategy: "target-cpa", TargetCPA: 25,
		AllowedStrategies: []string{"manual-cpc", "target-cpa"},
	}}
	res, err := keywordActionService(t, model.ProviderGoogleAds, d).GetGoogleBidStrategy(context.Background(),
		&briefs.GetGoogleBidStrategyPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"})
	if err != nil {
		t.Fatalf("GetGoogleBidStrategy: %v", err)
	}
	if res.PlatformCampaignID != "555" || *res.Strategy != "target-cpa" || *res.TargetCpa != 25 || res.TargetRoas != nil || len(res.AllowedStrategies) != 2 {
		t.Fatalf("result = %+v", res)
	}
}

func TestUpdateGoogleBidStrategy_RefusesBeforeTheDispatcher(t *testing.T) {
	nan := math.NaN()
	d := &bidStrategyDispatcher{}
	_, err := keywordActionService(t, model.ProviderGoogleAds, d).UpdateGoogleBidStrategy(context.Background(), bidStrategyUpdatePayload("target-cpa", &nan))
	var bad *briefs.BadRequestError
	if !errors.As(err, &bad) || d.reached {
		t.Fatalf("NaN target: err = %v, reached = %v; want 400 before the dispatcher", err, d.reached)
	}
	_, err = keywordActionService(t, model.ProviderLinkedInAds, d).UpdateGoogleBidStrategy(context.Background(), bidStrategyUpdatePayload("manual-cpc", nil))
	if !errors.As(err, &bad) || d.reached {
		t.Fatalf("LinkedIn campaign: err = %v; want 400 before the dispatcher", err)
	}
}

// classifyBidStrategyError is the endpoint's status contract.
func TestUpdateGoogleBidStrategy_ClassifiesFailures(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantType string
		wantIn   string
	}{
		{"rejected with reason", &refusedBidStrategy{reason: "choose one of: target-cpa", err: fmt.Errorf("x: %w", domain.ErrBidStrategyRejected)}, "400", "choose one of: target-cpa"},
		{"unwritable with reason", &refusedBidStrategy{reason: "the campaign is removed", err: fmt.Errorf("x: %w", domain.ErrBidStrategyUnwritable)}, "409", "removed"},
		{"absent", fmt.Errorf("%w: c", domain.ErrPlatformCampaignAbsent), "404", ""},
		{"account mismatch", fmt.Errorf("%w", domain.ErrCampaignAccountMismatch), "409", "different ad account"},
		{"system connection unusable", fmt.Errorf("%w", domain.ErrSystemConnectionNotUsable), "500", ""},
		{"unconfirmed", unconfirmedBidStrategy{}, "503", "unconfirmed"},
		{"upstream failure", errors.New("boom"), "503", "not modified"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &bidStrategyDispatcher{err: tc.err}
			_, err := keywordActionService(t, model.ProviderGoogleAds, d).UpdateGoogleBidStrategy(context.Background(), bidStrategyUpdatePayload("manual-cpc", nil))
			var (
				bad      *briefs.BadRequestError
				conflict *briefs.ConflictError
				notFound *briefs.NotFoundError
				internal *briefs.InternalServerError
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
			case errors.As(err, &internal):
				got, msg = "500", internal.Message
			case errors.As(err, &unavail):
				got, msg = "503", unavail.Message
			}
			if got != tc.wantType || !strings.Contains(msg, tc.wantIn) {
				t.Fatalf("err = %v (%s %q), want %s containing %q", err, got, msg, tc.wantType, tc.wantIn)
			}
		})
	}
}
