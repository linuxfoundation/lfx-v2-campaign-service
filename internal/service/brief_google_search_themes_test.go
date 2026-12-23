// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	briefsclient "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/client"
	briefsserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/server"
	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// googleSearchThemesDispatcher stands in for the Google Ads adapter's GoogleSearchThemesReader and Writer.
type googleSearchThemesDispatcher struct {
	err     error
	state   *model.GoogleSearchThemes
	result  *model.GoogleSearchThemesResult
	reached bool
	change  model.GoogleSearchThemesChange
}

func (d *googleSearchThemesDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *googleSearchThemesDispatcher) ReadGoogleSearchThemes(context.Context, string, model.Provider, *model.Campaign) (*model.GoogleSearchThemes, error) {
	d.reached = true
	return d.state, d.err
}

func (d *googleSearchThemesDispatcher) WriteGoogleSearchThemes(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, change model.GoogleSearchThemesChange) (*model.GoogleSearchThemesResult, error) {
	d.reached = true
	d.change = change
	if d.err != nil {
		return nil, d.err
	}
	if d.result == nil {
		return &model.GoogleSearchThemesResult{AssetGroup: model.GoogleSearchThemeAssetGroup{ID: change.AssetGroupID, Themes: []string{}}}, nil
	}
	return d.result, nil
}

// refusedSearchThemes carries a service-authored reason, as the adapter's refusal does.
type refusedSearchThemes struct {
	reason string
	err    error
}

func (e *refusedSearchThemes) Error() string                     { return e.err.Error() }
func (e *refusedSearchThemes) Unwrap() error                     { return e.err }
func (e *refusedSearchThemes) SearchThemesRefusalReason() string { return e.reason }

func themesPayload(themes []string) *briefs.UpdateGoogleSearchThemesPayload {
	return &briefs.UpdateGoogleSearchThemesPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", AssetGroupID: "55", SearchThemes: themes}
}

func TestGetGoogleSearchThemes_RendersTheRead(t *testing.T) {
	d := &googleSearchThemesDispatcher{state: &model.GoogleSearchThemes{ChannelType: "PERFORMANCE_MAX", Editable: true,
		AssetGroups: []model.GoogleSearchThemeAssetGroup{{ID: "55", Name: "KubeCon", Status: "ENABLED", Themes: []string{"kubecon"}, AudienceSignals: 1}}}}
	res, err := keywordActionService(t, model.ProviderGoogleAds, d).GetGoogleSearchThemes(context.Background(),
		&briefs.GetGoogleSearchThemesPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"})
	if err != nil {
		t.Fatalf("GetGoogleSearchThemes: %v", err)
	}
	if res.PlatformCampaignID != "555" || !res.Editable || res.MaxSearchThemes != 50 || len(res.AssetGroups) != 1 ||
		res.AssetGroups[0].AssetGroupID != "55" || !reflect.DeepEqual(res.AssetGroups[0].SearchThemes, []string{"kubecon"}) {
		t.Fatalf("result = %+v", res)
	}
}

// A read of a campaign that is not Performance Max says it cannot be read, not changed.
func TestGetGoogleSearchThemes_UnwritableReadSaysRead(t *testing.T) {
	d := &googleSearchThemesDispatcher{err: &refusedSearchThemes{reason: "this campaign is not Performance Max", err: fmt.Errorf("x: %w", domain.ErrGoogleSearchThemesUnwritable)}}
	_, err := keywordActionService(t, model.ProviderGoogleAds, d).GetGoogleSearchThemes(context.Background(),
		&briefs.GetGoogleSearchThemesPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"})
	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) || !strings.Contains(conflict.Message, "cannot be read") {
		t.Fatalf("err = %v, want a 409 saying the search themes cannot be read", err)
	}
}

func TestUpdateGoogleSearchThemes_PassesTheGroupAndThemes(t *testing.T) {
	d := &googleSearchThemesDispatcher{result: &model.GoogleSearchThemesResult{
		AssetGroup: model.GoogleSearchThemeAssetGroup{ID: "55", Themes: []string{"k8s"}}, Added: 1, Removed: 2}}
	res, err := keywordActionService(t, model.ProviderGoogleAds, d).UpdateGoogleSearchThemes(context.Background(), themesPayload([]string{"k8s"}))
	if err != nil {
		t.Fatalf("UpdateGoogleSearchThemes: %v", err)
	}
	if d.change.AssetGroupID != "55" || !reflect.DeepEqual(d.change.Themes, []string{"k8s"}) || res.Added != 1 || res.Removed != 2 ||
		res.AssetGroup.AssetGroupID != "55" {
		t.Fatalf("change = %+v res = %+v", d.change, res)
	}
}

func TestUpdateGoogleSearchThemes_RefusesBeforeTheDispatcher(t *testing.T) {
	for name, tc := range map[string]struct {
		platform model.Provider
		payload  *briefs.UpdateGoogleSearchThemesPayload
	}{
		"other platform": {model.ProviderLinkedInAds, themesPayload([]string{"k"})},
		"absent list":    {model.ProviderGoogleAds, themesPayload(nil)},
		"list and clear": {model.ProviderGoogleAds, func() *briefs.UpdateGoogleSearchThemesPayload {
			p := themesPayload([]string{"k"})
			p.ClearSearchThemes = true
			return p
		}()},
	} {
		t.Run(name, func(t *testing.T) {
			d := &googleSearchThemesDispatcher{}
			_, err := keywordActionService(t, tc.platform, d).UpdateGoogleSearchThemes(context.Background(), tc.payload)
			var bad *briefs.BadRequestError
			if !errors.As(err, &bad) || d.reached {
				t.Fatalf("err = %v reached = %v; want 400 before the dispatcher", err, d.reached)
			}
		})
	}
}

// The generated client drops an empty search_themes (omitempty), so clearing goes through
// clear_search_themes. This sends each request through the generated client body and server
// decoder, as the CLI and MCP tools do.
func TestUpdateGoogleSearchThemes_ClearingSurvivesTheGeneratedClient(t *testing.T) {
	cases := []struct {
		name      string
		payload   briefs.UpdateGoogleSearchThemesPayload
		wantErr   bool
		wantClear bool
	}{
		{"a list is sent", briefs.UpdateGoogleSearchThemesPayload{SearchThemes: []string{"k8s"}}, false, false},
		{"an empty list over the client is refused, not read as clear", briefs.UpdateGoogleSearchThemesPayload{SearchThemes: []string{}}, true, false},
		{"the clear flag clears", briefs.UpdateGoogleSearchThemesPayload{ClearSearchThemes: true}, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wire, err := json.Marshal(briefsclient.NewUpdateGoogleSearchThemesRequestBody(&tc.payload))
			if err != nil {
				t.Fatal(err)
			}
			var body briefsserver.UpdateGoogleSearchThemesRequestBody
			if err := json.Unmarshal(wire, &body); err != nil {
				t.Fatal(err)
			}
			p := briefsserver.NewUpdateGoogleSearchThemesPayload(&body, "cncf", "b1", "c1", "55", nil)
			d := &googleSearchThemesDispatcher{}
			_, err = keywordActionService(t, model.ProviderGoogleAds, d).UpdateGoogleSearchThemes(context.Background(), p)
			if (err != nil) != tc.wantErr {
				t.Fatalf("wire %s: err = %v, want error %v", wire, err, tc.wantErr)
			}
			if tc.wantClear && (!d.reached || d.change.Themes == nil || len(d.change.Themes) != 0) {
				t.Fatalf("wire %s: change = %+v, want an empty (clearing) list", wire, d.change)
			}
		})
	}
}

// classifyGoogleSearchThemesError is the endpoint's status contract.
func TestUpdateGoogleSearchThemes_ClassifiesFailures(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantType string
		wantIn   string
	}{
		{"rejected with reason", &refusedSearchThemes{reason: "a Performance Max asset group accepts at most 50 search themes, got 51", err: fmt.Errorf("x: %w", domain.ErrGoogleSearchThemesRejected)}, "400", "at most 50"},
		{"unwritable with reason", &refusedSearchThemes{reason: "this campaign is not Performance Max", err: fmt.Errorf("x: %w", domain.ErrGoogleSearchThemesUnwritable)}, "409", "not Performance Max"},
		{"asset group absent", &refusedSearchThemes{reason: "no group", err: fmt.Errorf("x: %w", domain.ErrGoogleAssetGroupAbsent)}, "404", "asset group"},
		{"campaign absent", fmt.Errorf("%w: c", domain.ErrPlatformCampaignAbsent), "404", "campaign"},
		{"account mismatch", fmt.Errorf("%w", domain.ErrCampaignAccountMismatch), "409", "different ad account"},
		{"unconfirmed", unconfirmedBidStrategy{}, "503", "read the search themes again"},
		{"upstream failure", errors.New("boom"), "503", "not modified"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &googleSearchThemesDispatcher{err: tc.err}
			_, err := keywordActionService(t, model.ProviderGoogleAds, d).UpdateGoogleSearchThemes(context.Background(), themesPayload([]string{"k"}))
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

// The change holds the campaign's write claim across its read, write and re-read, so a second
// change that cannot claim is refused before the dispatcher.
func TestUpdateGoogleSearchThemes_ClaimsTheCampaignFirst(t *testing.T) {
	for name, tc := range map[string]struct {
		claimErr error
		wantIn   string
	}{
		"another write in progress": {domain.ErrCampaignWriteInProgress, ""},
		"row moved since the read":  {domain.ErrPreconditionFailed, "retry the search theme change"},
	} {
		t.Run(name, func(t *testing.T) {
			camps := &fakeCampaignRepo{byID: map[string]*model.Campaign{
				"c1": {ID: "c1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "555"},
			}, claimVersionErr: tc.claimErr}
			d := &googleSearchThemesDispatcher{}
			jobs := newFakeJobRepo()
			svc := NewBriefService(newFakeBriefRepo(), camps, jobs, NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: d}))
			_, err := svc.UpdateGoogleSearchThemes(context.Background(), themesPayload([]string{"k"}))
			var conflict *briefs.ConflictError
			if !errors.As(err, &conflict) || d.reached || !strings.Contains(conflict.Message, tc.wantIn) {
				t.Fatalf("err = %v reached = %v; want a 409 before the dispatcher", err, d.reached)
			}
		})
	}
}

// An unconfirmed write keeps the claim for the cooldown, so a following change cannot plan
// against a read taken before the write lands; any other outcome releases it at once.
func TestUpdateGoogleSearchThemes_UnconfirmedHoldsTheClaim(t *testing.T) {
	for name, tc := range map[string]struct {
		err          error
		wantCooldown bool
	}{
		"unconfirmed": {unconfirmedBidStrategy{}, true},
		"refused":     {&refusedSearchThemes{reason: "no", err: fmt.Errorf("x: %w", domain.ErrGoogleSearchThemesRejected)}, false},
		"success":     {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			d := &googleSearchThemesDispatcher{err: tc.err}
			camps := &releaseRecordingRepo{fakeCampaignRepo: &fakeCampaignRepo{byID: map[string]*model.Campaign{
				"c1": {ID: "c1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "555"},
			}}}
			jobs := newFakeJobRepo()
			svc := NewBriefService(newFakeBriefRepo(), camps, jobs, NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: d}))
			_, _ = svc.UpdateGoogleSearchThemes(context.Background(), themesPayload([]string{"k"}))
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
