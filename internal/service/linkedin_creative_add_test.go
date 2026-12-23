// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// cs#1035: the LinkedIn creative add's service half — the flags, the replace preconditions, what a
// failed write says, and that a replace pauses through the creative status lever.

type liAddDispatcher struct {
	liCreativeDispatcher
	add      *model.LinkedInCreativeAddResult
	addErr   error
	added    int
	gotAdd   model.LinkedInCreativeAdd
	gotBrief *model.CampaignBrief
}

func (d *liAddDispatcher) AddLinkedInCreative(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, brief *model.CampaignBrief, add model.LinkedInCreativeAdd) (*model.LinkedInCreativeAddResult, error) {
	d.added++
	d.gotAdd, d.gotBrief = add, brief
	return d.add, d.addErr
}

func liAddService(d *liAddDispatcher) (*BriefService, *adSetRepo) {
	row := liCreativeRow()
	repo := &adSetRepo{toggleCampaignRepo: &toggleCampaignRepo{got: row}}
	jobs := newFakeJobRepo()
	orch := NewOrchestrator(repo, jobs, map[model.Provider]PlatformDispatcher{model.ProviderLinkedInAds: d})
	br := newFakeBriefRepo()
	br.briefs[briefKey("cncf", "b1")] = &model.CampaignBrief{ID: "b1", ProjectID: "cncf", URL: "https://events.example.org"}
	return NewBriefService(br, repo, jobs, orch), repo
}

func liAddPayload(mut ...func(*briefs.AddLinkedinCreativePayload)) *briefs.AddLinkedinCreativePayload {
	v := "3"
	p := &briefs.AddLinkedinCreativePayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &v, IntroText: "Join", Headline: "Register"}
	for _, m := range mut {
		m(p)
	}
	return p
}

func replacing(p *briefs.AddLinkedinCreativePayload) {
	id := "901"
	p.ReplacesCreativeID = &id
	p.Activate = true
}

func liAdded(status string) *model.LinkedInCreativeAddResult {
	return &model.LinkedInCreativeAddResult{CreativeID: "950", PostURN: "urn:li:share:555", IntendedStatus: status}
}

func TestAddLinkedinCreative_Gates(t *testing.T) {
	for name, tc := range map[string]struct {
		add, status string
		mut         func(*briefs.AddLinkedinCreativePayload)
		want        string
	}{
		"flag off":                      {add: "", want: constants.EnvLinkedInAdsCreativeAddEnabled},
		"flag not exactly true":         {add: "TRUE", want: constants.EnvLinkedInAdsCreativeAddEnabled},
		"replace without activate":      {add: "true", status: "true", mut: func(p *briefs.AddLinkedinCreativePayload) { id := "901"; p.ReplacesCreativeID = &id }, want: "activate true"},
		"replace with status lever off": {add: "true", mut: replacing, want: constants.EnvLinkedInAdsCreativeStatusEnabled},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsCreativeAddEnabled, tc.add)
			t.Setenv(constants.EnvLinkedInAdsCreativeStatusEnabled, tc.status)
			d := &liAddDispatcher{add: liAdded("ACTIVE")}
			s, repo := liAddService(d)
			p := liAddPayload()
			if tc.mut != nil {
				tc.mut(p)
			}
			_, err := s.AddLinkedinCreative(context.Background(), p)
			if !isStatus(err, 400) || !strings.Contains(errMessage(err), tc.want) {
				t.Fatalf("%T %q, want a 400 naming %q", err, errMessage(err), tc.want)
			}
			if d.added != 0 || d.reached != 0 || repo.claims != 0 {
				t.Fatalf("reached the dispatcher (%d adds, %d toggles) or claimed (%d)", d.added, d.reached, repo.claims)
			}
		})
	}
}

func TestAddLinkedinCreative_AddRecordsNothing(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsCreativeAddEnabled, "true")
	d := &liAddDispatcher{add: liAdded("DRAFT")}
	s, repo := liAddService(d)
	got, err := s.AddLinkedinCreative(context.Background(), liAddPayload())
	if err != nil {
		t.Fatalf("AddLinkedinCreative: %v", err)
	}
	if got.CreativeID != "950" || got.IntendedStatus != "DRAFT" || got.ReplacedCreativeID != nil || derefString(got.Etag) != `"3"` {
		t.Fatalf("result = %+v", got)
	}
	if d.gotBrief == nil || d.gotBrief.URL != "https://events.example.org" {
		t.Fatalf("the dispatcher was not handed the brief: %+v", d.gotBrief)
	}
	if repo.replaces != 0 || d.reached != 0 {
		t.Fatalf("an add without replace wrote the row (%d) or toggled (%d)", repo.replaces, d.reached)
	}
}

func TestAddLinkedinCreative_ReplacePausesThroughTheStatusLever(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsCreativeAddEnabled, "true")
	t.Setenv(constants.EnvLinkedInAdsCreativeStatusEnabled, "true")
	d := &liAddDispatcher{add: liAdded("ACTIVE")}
	d.sends = true
	d.toggle = &model.LinkedInCreativeStatusResult{CreativeID: "901", PreviousStatus: "ACTIVE", Outcome: model.MetaAdSetApplied}
	s, repo := liAddService(d)
	got, err := s.AddLinkedinCreative(context.Background(), liAddPayload(replacing))
	if err != nil {
		t.Fatalf("AddLinkedinCreative: %v", err)
	}
	if d.gotAdd.ReplacesCreativeID != "901" || !d.gotAdd.Activate {
		t.Fatalf("dispatcher add = %+v", d.gotAdd)
	}
	if d.reached != 1 || d.gotID != "901" {
		t.Fatalf("toggles = %d on %q, want one pause of 901", d.reached, d.gotID)
	}
	if !liCreativeHeld(repo) || got.DeliberatelyPaused == nil || !*got.DeliberatelyPaused {
		t.Fatal("the replaced creative's pause was not recorded on the row")
	}
	if derefString(got.ReplacedOutcome) != model.MetaAdSetApplied || derefString(got.Etag) != `"4"` {
		t.Fatalf("result = %+v", got)
	}
}

func TestAddLinkedinCreative_ReplacePauseFailureSaysTheCreativeWasAdded(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsCreativeAddEnabled, "true")
	t.Setenv(constants.EnvLinkedInAdsCreativeStatusEnabled, "true")
	d := &liAddDispatcher{add: liAdded("ACTIVE")}
	d.toggleErr = domain.ErrLinkedInCreativeInReview
	s, _ := liAddService(d)
	_, err := s.AddLinkedinCreative(context.Background(), liAddPayload(replacing))
	if !isStatus(err, 409) || !strings.Contains(errMessage(err), "950 WAS added") || !strings.Contains(errMessage(err), "do not repeat this call") {
		t.Fatalf("%T %q", err, errMessage(err))
	}
}

func TestAddLinkedinCreative_WriteErrors(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsCreativeAddEnabled, "true")
	for name, tc := range map[string]struct {
		err      *model.LinkedInCreativeAddWriteError
		want     string
		cooldown int
	}{
		"activation unconfirmed": {err: &model.LinkedInCreativeAddWriteError{PostURN: "urn:li:share:555", CreativeID: "950", ActivateUnconfirmed: true}, want: "950 was added as a draft", cooldown: 1},
		"activation refused":     {err: &model.LinkedInCreativeAddWriteError{PostURN: "urn:li:share:555", CreativeID: "950"}, want: "still a DRAFT"},
		"creative unconfirmed":   {err: &model.LinkedInCreativeAddWriteError{PostURN: "urn:li:share:555", CreativeUnconfirmed: true}, want: "UNCONFIRMED", cooldown: 1},
		"creative refused":       {err: &model.LinkedInCreativeAddWriteError{PostURN: "urn:li:share:555"}, want: "nothing was added"},
		"dark post unconfirmed":  {err: &model.LinkedInCreativeAddWriteError{}, want: "dark post is UNCONFIRMED", cooldown: 1},
	} {
		t.Run(name, func(t *testing.T) {
			d := &liAddDispatcher{addErr: tc.err}
			s, repo := liAddService(d)
			_, err := s.AddLinkedinCreative(context.Background(), liAddPayload())
			if !isStatus(err, 503) || !strings.Contains(errMessage(err), tc.want) {
				t.Fatalf("%T %q, want a 503 containing %q", err, errMessage(err), tc.want)
			}
			if repo.cooldowns != tc.cooldown {
				t.Fatalf("cooldowns = %d, want %d", repo.cooldowns, tc.cooldown)
			}
		})
	}
}

func TestAddLinkedinCreative_RefusalsAreTheRequestsOrTheCampaigns(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsCreativeAddEnabled, "true")
	for name, tc := range map[string]struct {
		err  error
		code int
		want string
	}{
		"invalid":        {err: errors.Join(domain.ErrLinkedInCreativeAddInvalid, domain.PreflightRefusalf("variant-1 headline is required")), code: 400, want: "headline is required — nothing was added"},
		"unfit":          {err: errors.Join(domain.ErrLinkedInCreativeAddUnfit, domain.PreflightRefusalf("the campaign is a TEXT_AD campaign")), code: 409, want: "TEXT_AD"},
		"adopted":        {err: domain.ErrLinkedInCreativeAdopted, code: 409, want: "adopted"},
		"not ours":       {err: domain.ErrLinkedInCreativeNotInCampaign, code: 409, want: "creative to replace"},
		"upstream":       {err: context.DeadlineExceeded, code: 503, want: "could not be added"},
		"media too slow": {err: errors.Join(domain.ErrLinkedInCreativeAddNoTime, context.DeadlineExceeded), code: 503, want: "took too long to process"},
	} {
		t.Run(name, func(t *testing.T) {
			d := &liAddDispatcher{addErr: tc.err}
			s, repo := liAddService(d)
			_, err := s.AddLinkedinCreative(context.Background(), liAddPayload())
			if !isStatus(err, tc.code) || !strings.Contains(errMessage(err), tc.want) {
				t.Fatalf("%T %q, want %d containing %q", err, errMessage(err), tc.code, tc.want)
			}
			if repo.cooldowns != 0 {
				t.Fatalf("a refusal held the claim for a cooldown")
			}
		})
	}
}

// The video and its custom thumbnail (#1059) reach the dispatcher as sent.
func TestAddLinkedinCreative_PassesTheVideoThumbnail(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsCreativeAddEnabled, "true")
	d := &liAddDispatcher{add: liAdded("DRAFT")}
	s, _ := liAddService(d)
	video, thumb := "6f1c2a3b-4d5e-4f60-8a7b-9c0d1e2f3a4b", "0b9e8d7c-6a5b-4c3d-8e2f-1a0b9c8d7e6f"
	if _, err := s.AddLinkedinCreative(context.Background(), liAddPayload(func(p *briefs.AddLinkedinCreativePayload) {
		p.VideoAssetID, p.ThumbnailAssetID = &video, &thumb
	})); err != nil {
		t.Fatalf("AddLinkedinCreative: %v", err)
	}
	if d.gotAdd.VideoAssetID != video || d.gotAdd.ThumbnailAssetID != thumb {
		t.Fatalf("dispatcher add = %+v, want the video and its thumbnail", d.gotAdd)
	}
}
