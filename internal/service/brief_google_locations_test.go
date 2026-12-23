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

// googleLocationsDispatcher stands in for the Google Ads adapter's GoogleLocationsReader and Writer.
type googleLocationsDispatcher struct {
	err     error
	state   *model.GoogleLocations
	reached bool
	change  model.GoogleLocationsChange
}

func (d *googleLocationsDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *googleLocationsDispatcher) ReadGoogleLocations(context.Context, string, model.Provider, *model.Campaign) (*model.GoogleLocations, error) {
	d.reached = true
	return d.state, d.err
}

func (d *googleLocationsDispatcher) WriteGoogleLocations(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, change model.GoogleLocationsChange) (*model.GoogleLocations, error) {
	d.reached = true
	d.change = change
	return d.state, d.err
}

// refusedLocations carries a service-authored reason, as the adapter's refusal does.
type refusedLocations struct {
	reason string
	err    error
}

func (e *refusedLocations) Error() string                  { return e.err.Error() }
func (e *refusedLocations) Unwrap() error                  { return e.err }
func (e *refusedLocations) LocationsRefusalReason() string { return e.reason }

func TestGetGoogleLocations_RendersTheRead(t *testing.T) {
	d := &googleLocationsDispatcher{state: &model.GoogleLocations{ChannelType: "SEARCH", Targeted: []string{"2840"}, Editable: true}}
	res, err := keywordActionService(t, model.ProviderGoogleAds, d).GetGoogleLocations(context.Background(),
		&briefs.GetGoogleLocationsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"})
	if err != nil {
		t.Fatalf("GetGoogleLocations: %v", err)
	}
	if res.PlatformCampaignID != "555" || len(res.GeoTargets) != 1 || res.ExcludedGeoTargets == nil || !res.Editable {
		t.Fatalf("result = %+v", res)
	}
}

// An absent excluded_geo_targets keeps the exclusions; an empty one clears them.
func TestUpdateGoogleLocations_AbsentExclusionsAreKept(t *testing.T) {
	d := &googleLocationsDispatcher{state: &model.GoogleLocations{ChannelType: "SEARCH"}}
	svc := keywordActionService(t, model.ProviderGoogleAds, d)
	p := &briefs.UpdateGoogleLocationsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", GeoTargets: []string{"US"}}
	if _, err := svc.UpdateGoogleLocations(context.Background(), p); err != nil {
		t.Fatalf("UpdateGoogleLocations: %v", err)
	}
	if !d.change.KeepExcluded {
		t.Fatal("absent excluded_geo_targets did not keep the exclusions")
	}
	p.ExcludedGeoTargets = []string{}
	if _, err := svc.UpdateGoogleLocations(context.Background(), p); err != nil {
		t.Fatalf("UpdateGoogleLocations: %v", err)
	}
	if d.change.KeepExcluded {
		t.Fatal("an empty excluded_geo_targets kept the exclusions instead of clearing them")
	}
}

func TestUpdateGoogleLocations_RefusesOtherPlatformsBeforeTheDispatcher(t *testing.T) {
	d := &googleLocationsDispatcher{}
	_, err := keywordActionService(t, model.ProviderLinkedInAds, d).UpdateGoogleLocations(context.Background(),
		&briefs.UpdateGoogleLocationsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", GeoTargets: []string{"US"}})
	var bad *briefs.BadRequestError
	if !errors.As(err, &bad) || d.reached {
		t.Fatalf("LinkedIn campaign: err = %v; want 400 before the dispatcher", err)
	}
}

// classifyGoogleLocationsError is the endpoint's status contract.
func TestUpdateGoogleLocations_ClassifiesFailures(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantType string
		wantIn   string
	}{
		{"rejected with reason", &refusedLocations{reason: "the change would leave the campaign with no location", err: fmt.Errorf("x: %w", domain.ErrGoogleLocationsRejected)}, "400", "no location"},
		{"unwritable with reason", &refusedLocations{reason: "Demand Gen campaigns keep their locations on each ad group", err: fmt.Errorf("x: %w", domain.ErrGoogleLocationsUnwritable)}, "409", "Demand Gen"},
		{"absent", fmt.Errorf("%w: c", domain.ErrPlatformCampaignAbsent), "404", ""},
		{"account mismatch", fmt.Errorf("%w", domain.ErrCampaignAccountMismatch), "409", "different ad account"},
		{"unconfirmed", unconfirmedBidStrategy{}, "503", "read the locations again"},
		{"upstream failure", errors.New("boom"), "503", "not modified"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &googleLocationsDispatcher{err: tc.err}
			_, err := keywordActionService(t, model.ProviderGoogleAds, d).UpdateGoogleLocations(context.Background(),
				&briefs.UpdateGoogleLocationsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", GeoTargets: []string{"US"}})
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
			}
			if got != tc.wantType || !strings.Contains(msg, tc.wantIn) {
				t.Fatalf("err = %v (%s %q), want %s containing %q", err, got, msg, tc.wantType, tc.wantIn)
			}
		})
	}
}

// The generated client drops an empty excluded_geo_targets (omitempty), so clearing goes through
// clear_excluded_geo_targets. This sends each request through the generated client body and
// server decoder, as the CLI and MCP tools do.
func TestUpdateGoogleLocations_ClearingSurvivesTheGeneratedClient(t *testing.T) {
	cases := []struct {
		name     string
		payload  briefs.UpdateGoogleLocationsPayload
		wantKeep bool
	}{
		{"absent keeps", briefs.UpdateGoogleLocationsPayload{GeoTargets: []string{"US"}}, true},
		{"empty list over the client keeps (dropped on the wire)", briefs.UpdateGoogleLocationsPayload{GeoTargets: []string{"US"}, ExcludedGeoTargets: []string{}}, true},
		{"clear flag clears", briefs.UpdateGoogleLocationsPayload{GeoTargets: []string{"US"}, ClearExcludedGeoTargets: true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wire, err := json.Marshal(briefsclient.NewUpdateGoogleLocationsRequestBody(&tc.payload))
			if err != nil {
				t.Fatal(err)
			}
			var body briefsserver.UpdateGoogleLocationsRequestBody
			if err := json.Unmarshal(wire, &body); err != nil {
				t.Fatal(err)
			}
			p := briefsserver.NewUpdateGoogleLocationsPayload(&body, "cncf", "b1", "c1", nil)
			d := &googleLocationsDispatcher{state: &model.GoogleLocations{ChannelType: "SEARCH"}}
			if _, err := keywordActionService(t, model.ProviderGoogleAds, d).UpdateGoogleLocations(context.Background(), p); err != nil {
				t.Fatalf("UpdateGoogleLocations: %v", err)
			}
			if d.change.KeepExcluded != tc.wantKeep {
				t.Fatalf("wire %s: KeepExcluded = %v, want %v", wire, d.change.KeepExcluded, tc.wantKeep)
			}
		})
	}
	// The flag with a non-empty list is a contradiction, refused before the dispatcher.
	d := &googleLocationsDispatcher{}
	_, err := keywordActionService(t, model.ProviderGoogleAds, d).UpdateGoogleLocations(context.Background(),
		&briefs.UpdateGoogleLocationsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", GeoTargets: []string{"US"},
			ExcludedGeoTargets: []string{"FR"}, ClearExcludedGeoTargets: true})
	var bad *briefs.BadRequestError
	if !errors.As(err, &bad) || d.reached {
		t.Fatalf("err = %v reached = %v, want 400 before the dispatcher", err, d.reached)
	}
}

// The change holds the campaign's write claim across its read, write and re-read, so a second
// change that cannot claim is refused before the dispatcher (two changes planned against the same
// read could otherwise remove every location between them).
func TestUpdateGoogleLocations_ClaimsTheCampaignFirst(t *testing.T) {
	for name, tc := range map[string]struct {
		claimErr error
		wantIn   string
	}{
		"another write in progress": {domain.ErrCampaignWriteInProgress, ""},
		"row moved since the read":  {domain.ErrPreconditionFailed, "retry the location change"},
	} {
		t.Run(name, func(t *testing.T) {
			camps := &fakeCampaignRepo{byID: map[string]*model.Campaign{
				"c1": {ID: "c1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "555"},
			}, claimVersionErr: tc.claimErr}
			d := &googleLocationsDispatcher{state: &model.GoogleLocations{ChannelType: "SEARCH"}}
			jobs := newFakeJobRepo()
			svc := NewBriefService(newFakeBriefRepo(), camps, jobs, NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: d}))
			_, err := svc.UpdateGoogleLocations(context.Background(),
				&briefs.UpdateGoogleLocationsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", GeoTargets: []string{"US"}})
			var conflict *briefs.ConflictError
			if !errors.As(err, &conflict) || d.reached || !strings.Contains(conflict.Message, tc.wantIn) {
				t.Fatalf("err = %v reached = %v; want a 409 before the dispatcher", err, d.reached)
			}
		})
	}
}
