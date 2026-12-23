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
	"time"

	briefsclient "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/client"
	briefsserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/server"
	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// googleCampaignAssetsDispatcher stands in for the Google Ads adapter's GoogleCampaignAssetsReader
// and Writer.
type googleCampaignAssetsDispatcher struct {
	err     error
	state   *model.GoogleCampaignAssets
	reached bool
	brief   *model.CampaignBrief
	change  model.GoogleCampaignAssetsChange
}

func (d *googleCampaignAssetsDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *googleCampaignAssetsDispatcher) ReadGoogleCampaignAssets(context.Context, string, model.Provider, *model.Campaign) (*model.GoogleCampaignAssets, error) {
	d.reached = true
	return d.state, d.err
}

func (d *googleCampaignAssetsDispatcher) WriteGoogleCampaignAssets(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, brief *model.CampaignBrief, change model.GoogleCampaignAssetsChange) (*model.GoogleCampaignAssets, error) {
	d.reached = true
	d.brief = brief
	d.change = change
	return d.state, d.err
}

// refusedAssets carries a service-authored reason, as the adapter's refusal does.
type refusedAssets struct {
	reason string
	err    error
}

func (e *refusedAssets) Error() string               { return e.err.Error() }
func (e *refusedAssets) Unwrap() error               { return e.err }
func (e *refusedAssets) AssetsRefusalReason() string { return e.reason }

// campaignAssetsService is keywordActionService with brief b1 on file, which the change reads
// for the new sitelinks' URL tags.
func campaignAssetsService(t *testing.T, platform model.Provider, d PlatformDispatcher, claimErr error) (*BriefService, *releaseRecordingRepo) {
	t.Helper()
	repo := newFakeBriefRepo()
	repo.briefs[briefKey("cncf", "b1")] = &model.CampaignBrief{ID: "b1", ProjectID: "cncf", EventSlug: "kubecon"}
	camps := &releaseRecordingRepo{fakeCampaignRepo: &fakeCampaignRepo{byID: map[string]*model.Campaign{
		"c1": {ID: "c1", Platform: platform, PlatformCampaignID: "555"},
	}, claimVersionErr: claimErr}}
	jobs := newFakeJobRepo()
	return NewBriefService(repo, camps, jobs, NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{platform: d})), camps
}

// releaseRecordingRepo records how the claim was released: at once, or after a cooldown.
type releaseRecordingRepo struct {
	*fakeCampaignRepo
	released  int
	cooldowns []time.Duration
}

func (r *releaseRecordingRepo) ReleaseCampaignLock(context.Context, domain.CampaignLockToken) error {
	r.released++
	return nil
}

func (r *releaseRecordingRepo) ReleaseCampaignLockAfterCooldown(_ domain.CampaignLockToken, d time.Duration) {
	r.cooldowns = append(r.cooldowns, d)
}

// An unconfirmed write keeps the claim for the cooldown, so a following change cannot plan
// against a read taken before the write lands; any other outcome releases it at once.
func TestUpdateGoogleCampaignAssets_UnconfirmedHoldsTheClaim(t *testing.T) {
	for name, tc := range map[string]struct {
		err          error
		wantCooldown bool
	}{
		"unconfirmed": {unconfirmedBidStrategy{}, true},
		"refused":     {&refusedAssets{reason: "no", err: fmt.Errorf("x: %w", domain.ErrGoogleAssetsRejected)}, false},
		"success":     {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			d := &googleCampaignAssetsDispatcher{err: tc.err, state: &model.GoogleCampaignAssets{ChannelType: "SEARCH"}}
			svc, camps := campaignAssetsService(t, model.ProviderGoogleAds, d, nil)
			p := assetsPayload()
			p.Callouts = []string{"Free"}
			_, _ = svc.UpdateGoogleCampaignAssets(context.Background(), p)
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

func assetsPayload() *briefs.UpdateGoogleCampaignAssetsPayload {
	return &briefs.UpdateGoogleCampaignAssetsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"}
}

func TestGetGoogleCampaignAssets_RendersTheRead(t *testing.T) {
	d := &googleCampaignAssetsDispatcher{state: &model.GoogleCampaignAssets{ChannelType: "SEARCH", Editable: true, EditableTypes: []string{"callouts"},
		Callouts: []model.GoogleCallout{{AssetID: "9", Text: "Free", Status: "ENABLED"}}}}
	svc, _ := campaignAssetsService(t, model.ProviderGoogleAds, d, nil)
	res, err := svc.GetGoogleCampaignAssets(context.Background(), &briefs.GetGoogleCampaignAssetsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"})
	if err != nil {
		t.Fatalf("GetGoogleCampaignAssets: %v", err)
	}
	if res.PlatformCampaignID != "555" || len(res.Callouts) != 1 || res.Sitelinks == nil || res.StructuredSnippets == nil || !res.Editable {
		t.Fatalf("result = %+v", res)
	}
}

// A list left out keeps its type; a list sent or a type cleared sets it; the brief reaches the
// dispatcher for the URL tags.
func TestUpdateGoogleCampaignAssets_BuildsTheChange(t *testing.T) {
	d := &googleCampaignAssetsDispatcher{state: &model.GoogleCampaignAssets{ChannelType: "SEARCH"}}
	svc, _ := campaignAssetsService(t, model.ProviderGoogleAds, d, nil)
	p := assetsPayload()
	desc := "See every session"
	p.Sitelinks = []*briefs.GoogleSitelinkInput{{Text: "Agenda", Description1: &desc, Description2: &desc, FinalURL: "https://e.example.org"}}
	p.Clear = []string{"callouts"}
	if _, err := svc.UpdateGoogleCampaignAssets(context.Background(), p); err != nil {
		t.Fatalf("UpdateGoogleCampaignAssets: %v", err)
	}
	if !d.change.Set["sitelinks"] || !d.change.Set["callouts"] || d.change.Set["structured_snippets"] {
		t.Fatalf("set = %v", d.change.Set)
	}
	if len(d.change.Sitelinks) != 1 || d.change.Sitelinks[0].Description1 != desc || len(d.change.Callouts) != 0 {
		t.Fatalf("change = %+v", d.change)
	}
	if d.brief == nil || d.brief.EventSlug != "kubecon" {
		t.Fatalf("brief = %+v, want b1", d.brief)
	}
}

func TestUpdateGoogleCampaignAssets_RefusesBeforeTheDispatcher(t *testing.T) {
	for name, tc := range map[string]struct {
		platform model.Provider
		edit     func(*briefs.UpdateGoogleCampaignAssetsPayload)
	}{
		"nothing named": {model.ProviderGoogleAds, func(*briefs.UpdateGoogleCampaignAssetsPayload) {}},
		"sent and cleared": {model.ProviderGoogleAds, func(p *briefs.UpdateGoogleCampaignAssetsPayload) {
			p.Callouts = []string{"x"}
			p.Clear = []string{"callouts"}
		}},
		"linkedin": {model.ProviderLinkedInAds, func(p *briefs.UpdateGoogleCampaignAssetsPayload) { p.Callouts = []string{"x"} }},
	} {
		t.Run(name, func(t *testing.T) {
			d := &googleCampaignAssetsDispatcher{}
			svc, _ := campaignAssetsService(t, tc.platform, d, nil)
			p := assetsPayload()
			tc.edit(p)
			_, err := svc.UpdateGoogleCampaignAssets(context.Background(), p)
			var bad *briefs.BadRequestError
			if !errors.As(err, &bad) || d.reached {
				t.Fatalf("err = %v reached = %v; want 400 before the dispatcher", err, d.reached)
			}
		})
	}
}

// classifyGoogleCampaignAssetsError is the endpoint's status contract.
func TestUpdateGoogleCampaignAssets_ClassifiesFailures(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantType string
		wantIn   string
	}{
		{"rejected with reason", &refusedAssets{reason: "a demand_gen campaign takes only sitelinks", err: fmt.Errorf("x: %w", domain.ErrGoogleAssetsRejected)}, "400", "takes only sitelinks"},
		{"unwritable with reason", &refusedAssets{reason: "the campaign has callouts that are paused", err: fmt.Errorf("x: %w", domain.ErrGoogleAssetsUnwritable)}, "409", "paused"},
		{"absent", fmt.Errorf("%w: c", domain.ErrPlatformCampaignAbsent), "404", ""},
		{"account mismatch", fmt.Errorf("%w", domain.ErrCampaignAccountMismatch), "409", "different ad account"},
		{"unconfirmed", unconfirmedBidStrategy{}, "503", "read the assets again"},
		{"upstream failure", errors.New("boom"), "503", "not modified"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &googleCampaignAssetsDispatcher{err: tc.err}
			svc, _ := campaignAssetsService(t, model.ProviderGoogleAds, d, nil)
			p := assetsPayload()
			p.Callouts = []string{"Free"}
			_, err := svc.UpdateGoogleCampaignAssets(context.Background(), p)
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

// The generated client drops an empty list (omitempty), so clearing goes through clear. This
// sends each request through the generated client body and server decoder, as the CLI and MCP
// tools do.
func TestUpdateGoogleCampaignAssets_ClearingSurvivesTheGeneratedClient(t *testing.T) {
	cases := []struct {
		name    string
		payload briefs.UpdateGoogleCampaignAssetsPayload
		wantSet bool
	}{
		{"empty list over the client is dropped", briefs.UpdateGoogleCampaignAssetsPayload{Sitelinks: []*briefs.GoogleSitelinkInput{}, Clear: []string{"sitelinks"}}, false},
		{"clear sets callouts", briefs.UpdateGoogleCampaignAssetsPayload{Clear: []string{"callouts"}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wire, err := json.Marshal(briefsclient.NewUpdateGoogleCampaignAssetsRequestBody(&tc.payload))
			if err != nil {
				t.Fatal(err)
			}
			var body briefsserver.UpdateGoogleCampaignAssetsRequestBody
			if err := json.Unmarshal(wire, &body); err != nil {
				t.Fatal(err)
			}
			p := briefsserver.NewUpdateGoogleCampaignAssetsPayload(&body, "cncf", "b1", "c1", nil)
			d := &googleCampaignAssetsDispatcher{state: &model.GoogleCampaignAssets{ChannelType: "SEARCH"}}
			svc, _ := campaignAssetsService(t, model.ProviderGoogleAds, d, nil)
			if _, err := svc.UpdateGoogleCampaignAssets(context.Background(), p); err != nil {
				t.Fatalf("UpdateGoogleCampaignAssets: %v", err)
			}
			if d.change.Set["callouts"] != tc.wantSet {
				t.Fatalf("wire %s: callouts set = %v, want %v", wire, d.change.Set["callouts"], tc.wantSet)
			}
			if !d.change.Set["sitelinks"] && !d.change.Set["callouts"] {
				t.Fatalf("wire %s: nothing set", wire)
			}
		})
	}
}

// The change holds the campaign's write claim across its read, write and re-read, so a second
// change that cannot claim is refused before the dispatcher.
func TestUpdateGoogleCampaignAssets_ClaimsTheCampaignFirst(t *testing.T) {
	for name, tc := range map[string]struct {
		claimErr error
		wantIn   string
	}{
		"another write in progress": {domain.ErrCampaignWriteInProgress, ""},
		"row moved since the read":  {domain.ErrPreconditionFailed, "retry the asset change"},
	} {
		t.Run(name, func(t *testing.T) {
			d := &googleCampaignAssetsDispatcher{state: &model.GoogleCampaignAssets{ChannelType: "SEARCH"}}
			svc, _ := campaignAssetsService(t, model.ProviderGoogleAds, d, tc.claimErr)
			p := assetsPayload()
			p.Callouts = []string{"Free"}
			_, err := svc.UpdateGoogleCampaignAssets(context.Background(), p)
			var conflict *briefs.ConflictError
			if !errors.As(err, &conflict) || d.reached || !strings.Contains(conflict.Message, tc.wantIn) {
				t.Fatalf("err = %v reached = %v; want a 409 before the dispatcher", err, d.reached)
			}
		})
	}
}
