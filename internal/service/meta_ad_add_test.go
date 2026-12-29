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

// #1105: the Meta ad add's service half: the flags, the replace preconditions, what a failed write
// says, and that a replace pauses through the per-ad status lever.

type metaAddDispatcher struct {
	adToggleDispatcher
	add    *model.MetaAdAddResult
	addErr error
	added  int
	gotAdd model.MetaAdAdd
}

func (d *metaAddDispatcher) AddMetaAd(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, brief *model.CampaignBrief, add model.MetaAdAdd) (*model.MetaAdAddResult, error) {
	d.added++
	d.gotAdd = add
	if brief == nil || brief.URL != "https://events.example.org" {
		return nil, errors.New("the dispatcher was not handed the brief")
	}
	return d.add, d.addErr
}

func metaAddService(d *metaAddDispatcher) (*BriefService, *adSetRepo) {
	repo := &adSetRepo{toggleCampaignRepo: &toggleCampaignRepo{got: recordedMetaRow()}}
	jobs := newFakeJobRepo()
	orch := NewOrchestrator(repo, jobs, map[model.Provider]PlatformDispatcher{model.ProviderMetaAds: d})
	br := newFakeBriefRepo()
	br.briefs[briefKey("cncf", "b1")] = &model.CampaignBrief{ID: "b1", ProjectID: "cncf", URL: "https://events.example.org", Status: model.BriefApproved, Version: 1}
	repo.briefs = br
	return NewBriefService(br, repo, jobs, orch), repo
}

func metaAddPayload(mut ...func(*briefs.AddMetaAdPayload)) *briefs.AddMetaAdPayload {
	v := "3"
	p := &briefs.AddMetaAdPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &v, PrimaryText: "Join", Headline: "Register"}
	for _, m := range mut {
		m(p)
	}
	return p
}

func replacingAd(p *briefs.AddMetaAdPayload) {
	id := "901"
	p.ReplacesAdID = &id
	p.Activate = true
}

func metaAdded(status string) *model.MetaAdAddResult {
	return &model.MetaAdAddResult{AdSetID: "888", AdID: "903", CreativeID: "7001", Status: status}
}

func TestAddMetaAd_Gates(t *testing.T) {
	stale := "2"
	badID := "9/1"
	for name, tc := range map[string]struct {
		add, pause string
		mut        func(*briefs.AddMetaAdPayload)
		code       int
		want       string
	}{
		"flag off":                {code: 400, want: constants.EnvMetaAdAddEnabled},
		"flag not exactly true":   {add: "TRUE", code: 400, want: constants.EnvMetaAdAddEnabled},
		"replace, not activated":  {add: "true", pause: "true", mut: func(p *briefs.AddMetaAdPayload) { id := "901"; p.ReplacesAdID = &id }, code: 400, want: "activate true"},
		"replace, pause flag off": {add: "true", mut: replacingAd, code: 400, want: constants.EnvMetaAdPauseEnabled},
		"replace, bad id":         {add: "true", pause: "true", mut: func(p *briefs.AddMetaAdPayload) { p.Activate, p.ReplacesAdID = true, &badID }, code: 400, want: "replaces_ad_id"},
		"stale etag":              {add: "true", mut: func(p *briefs.AddMetaAdPayload) { p.IfMatch = &stale }, code: 412, want: "ETag"},
		"no etag":                 {add: "true", mut: func(p *briefs.AddMetaAdPayload) { p.IfMatch = nil }, code: 428},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(constants.EnvMetaAdAddEnabled, tc.add)
			t.Setenv(constants.EnvMetaAdPauseEnabled, tc.pause)
			d := &metaAddDispatcher{add: metaAdded("ACTIVE")}
			s, repo := metaAddService(d)
			p := metaAddPayload()
			if tc.mut != nil {
				tc.mut(p)
			}
			_, err := s.AddMetaAd(context.Background(), p)
			if !isStatus(err, tc.code) || !strings.Contains(errMessage(err), tc.want) {
				t.Fatalf("%T %q, want a %d naming %q", err, errMessage(err), tc.code, tc.want)
			}
			if d.added != 0 || d.reached != 0 || repo.claims != 0 {
				t.Fatalf("reached the dispatcher (%d adds, %d toggles) or claimed (%d)", d.added, d.reached, repo.claims)
			}
		})
	}
}

func TestAddMetaAd_AddRecordsNothing(t *testing.T) {
	t.Setenv(constants.EnvMetaAdAddEnabled, "true")
	d := &metaAddDispatcher{add: metaAdded("PAUSED")}
	s, repo := metaAddService(d)
	image := "0b9e8d7c-6a5b-4c3d-8e2f-1a0b9c8d7e6f"
	got, err := s.AddMetaAd(context.Background(), metaAddPayload(func(p *briefs.AddMetaAdPayload) { p.ImageAssetID = &image }))
	if err != nil {
		t.Fatalf("AddMetaAd: %v", err)
	}
	if got.AdID != "903" || got.AdSetID != "888" || got.CreativeID != "7001" || got.Status != "PAUSED" || got.ReplacedAdID != nil || got.VideoID != nil || derefString(got.Etag) != `"3"` {
		t.Fatalf("result = %+v", got)
	}
	if want := (model.MetaAdAdd{PrimaryText: "Join", Headline: "Register", ImageAssetID: image}); d.gotAdd != want {
		t.Fatalf("dispatcher add = %+v, want %+v", d.gotAdd, want)
	}
	if repo.replaces != 0 || d.reached != 0 || repo.claims != 1 || repo.verifies != 1 {
		t.Fatalf("row writes %d, toggles %d, claims %d, verifies %d", repo.replaces, d.reached, repo.claims, repo.verifies)
	}
}

func TestAddMetaAd_ReplacePausesThroughTheAdLever(t *testing.T) {
	t.Setenv(constants.EnvMetaAdAddEnabled, "true")
	t.Setenv(constants.EnvMetaAdPauseEnabled, "true")
	d := &metaAddDispatcher{add: metaAdded("ACTIVE")}
	d.sends = true
	d.toggle = &model.MetaAdStatusResult{AdID: "901", PreviousStatus: "ACTIVE", Outcome: model.MetaAdSetApplied}
	s, repo := metaAddService(d)
	got, err := s.AddMetaAd(context.Background(), metaAddPayload(replacingAd))
	if err != nil {
		t.Fatalf("AddMetaAd: %v", err)
	}
	if d.gotAdd.ReplacesAdID != "901" || !d.gotAdd.Activate || d.reached != 1 || d.gotAd != "901" || d.gotAdSet != "888" {
		t.Fatalf("add %+v, %d toggles on ad %q of %q; want one pause of 901 in 888", d.gotAdd, d.reached, d.gotAd, d.gotAdSet)
	}
	if !adHeld(repo, "901") || adHeld(repo, "903") {
		t.Fatal("the row must record the deliberate pause of the replaced ad only")
	}
	if derefString(got.ReplacedAdID) != "901" || derefString(got.ReplacedOutcome) != model.MetaAdSetApplied || derefString(got.Etag) != `"4"` {
		t.Fatalf("result = %+v", got)
	}
}

func TestAddMetaAd_ReplaceNeverPausesUnlessTheNewAdIsConfirmed(t *testing.T) {
	t.Setenv(constants.EnvMetaAdAddEnabled, "true")
	t.Setenv(constants.EnvMetaAdPauseEnabled, "true")
	d := &metaAddDispatcher{addErr: &model.MetaAdAddWriteError{Stage: model.MetaAdAddActivate, Unconfirmed: true, CreativeID: "7001", AdID: "903"}}
	s, _ := metaAddService(d)
	if _, err := s.AddMetaAd(context.Background(), metaAddPayload(replacingAd)); !isStatus(err, 503) || d.reached != 0 {
		t.Fatalf("%v with %d toggles, want a 503 and no pause", err, d.reached)
	}

	// The row moved while Meta was written: the old ad stays as it is, and the answer names the new one.
	d = &metaAddDispatcher{add: metaAdded("ACTIVE")}
	s, repo := metaAddService(d)
	repo.verifyErr = domain.ErrPreconditionFailed
	_, err := s.AddMetaAd(context.Background(), metaAddPayload(replacingAd))
	if !isStatus(err, 409) || !strings.Contains(errMessage(err), "903 WAS added") || !strings.Contains(errMessage(err), "901 was not paused") || d.reached != 0 {
		t.Fatalf("%T %q with %d toggles", err, errMessage(err), d.reached)
	}
}

func TestAddMetaAd_ReplacePauseFailureSaysTheAdWasAdded(t *testing.T) {
	t.Setenv(constants.EnvMetaAdAddEnabled, "true")
	t.Setenv(constants.EnvMetaAdPauseEnabled, "true")
	d := &metaAddDispatcher{add: metaAdded("ACTIVE")}
	d.toggleErr = domain.ErrMetaAdUnwritable
	s, _ := metaAddService(d)
	_, err := s.AddMetaAd(context.Background(), metaAddPayload(replacingAd))
	if !isStatus(err, 409) || !strings.Contains(errMessage(err), "903 WAS added") || !strings.Contains(errMessage(err), "do not repeat this call") {
		t.Fatalf("%T %q", err, errMessage(err))
	}
}

func TestAddMetaAd_WriteErrors(t *testing.T) {
	t.Setenv(constants.EnvMetaAdAddEnabled, "true")
	const secret = "upstream-secret"
	for name, tc := range map[string]struct {
		err  model.MetaAdAddWriteError
		want []string
	}{
		"media failed":           {model.MetaAdAddWriteError{Stage: model.MetaAdAddMedia, VideoID: "9100"}, []string{"no creative or ad was created", "video 9100"}},
		"media unconfirmed":      {model.MetaAdAddWriteError{Stage: model.MetaAdAddMedia, Unconfirmed: true}, []string{"no creative or ad was created", "UNCONFIRMED"}},
		"creative refused":       {model.MetaAdAddWriteError{Stage: model.MetaAdAddCreative, ImageUploaded: true}, []string{"creative was not created", "image is in the ad account's library"}},
		"creative unconfirmed":   {model.MetaAdAddWriteError{Stage: model.MetaAdAddCreative, Unconfirmed: true}, []string{"UNCONFIRMED", "no ad was created"}},
		"ad refused":             {model.MetaAdAddWriteError{Stage: model.MetaAdAddAd, CreativeID: "7001"}, []string{"creative 7001 was created", "nothing was added to the ad set"}},
		"ad unconfirmed":         {model.MetaAdAddWriteError{Stage: model.MetaAdAddAd, Unconfirmed: true, CreativeID: "7001"}, []string{"creative 7001", "UNCONFIRMED", "PAUSED ad may exist"}},
		"activation refused":     {model.MetaAdAddWriteError{Stage: model.MetaAdAddActivate, CreativeID: "7001", AdID: "903"}, []string{"ad 903", "still PAUSED"}},
		"activation unconfirmed": {model.MetaAdAddWriteError{Stage: model.MetaAdAddActivate, Unconfirmed: true, CreativeID: "7001", AdID: "903"}, []string{"ad 903", "UNCONFIRMED"}},
	} {
		t.Run(name, func(t *testing.T) {
			d := &metaAddDispatcher{addErr: model.NewMetaAdAddWriteError(tc.err, errors.New(secret))}
			s, repo := metaAddService(d)
			_, err := s.AddMetaAd(context.Background(), metaAddPayload())
			if !isStatus(err, 503) || strings.Contains(errMessage(err), secret) {
				t.Fatalf("%T %q, want a 503 without the upstream text", err, errMessage(err))
			}
			for _, w := range tc.want {
				if !strings.Contains(errMessage(err), w) {
					t.Errorf("message %q does not contain %q", errMessage(err), w)
				}
			}
			if want := map[bool]int{true: 1}[tc.err.Unconfirmed]; repo.cooldowns != want {
				t.Errorf("cooldowns = %d, want %d", repo.cooldowns, want)
			}
		})
	}
}

func TestAddMetaAd_RefusalsAreTheRequestsOrTheCampaigns(t *testing.T) {
	t.Setenv(constants.EnvMetaAdAddEnabled, "true")
	for name, tc := range map[string]struct {
		err  error
		code int
		want string
	}{
		"invalid":          {errors.Join(domain.ErrMetaAdAddInvalid, domain.PreflightRefusalf("the new ad headline is too long")), 400, "headline is too long — nothing was added"},
		"unfit":            {errors.Join(domain.ErrMetaAdAddUnfit, domain.PreflightRefusalf("this is a carousel campaign")), 409, "carousel campaign — nothing was added"},
		"replaced ad":      {domain.ErrMetaAdNotInAdSet, 409, "the ad to replace"},
		"replaced deleted": {domain.ErrMetaAdUnwritable, 409, "deleted or archived"},
		"no time":          {domain.ErrMetaAdAddNoTime, 503, "nothing was created"},
		"no asset memory":  {errors.Join(domain.ErrMetaAdAddBusy, domain.PreflightRefusalf("x")), 503, "nothing was created; retry"},
		"other account":    {domain.ErrCampaignAccountMismatch, 409, "nothing was added"},
		"no connection":    {domain.ErrConnectionAbsent, 404, "connection"},
		"upstream":         {errors.New("upstream-secret"), 503, "nothing was created on Meta"},
	} {
		t.Run(name, func(t *testing.T) {
			d := &metaAddDispatcher{addErr: tc.err}
			s, repo := metaAddService(d)
			_, err := s.AddMetaAd(context.Background(), metaAddPayload())
			if !isStatus(err, tc.code) || !strings.Contains(errMessage(err), tc.want) || strings.Contains(errMessage(err), "secret") {
				t.Fatalf("%T %q, want %d containing %q", err, errMessage(err), tc.code, tc.want)
			}
			if repo.cooldowns != 0 {
				t.Fatal("a refusal held the claim for a cooldown")
			}
		})
	}
}

// The brief supplies the landing page, so an unapproved one adds nothing: read before the claim, and
// confirmed again under it.
func TestAddMetaAd_BriefMustBeApproved(t *testing.T) {
	t.Setenv(constants.EnvMetaAdAddEnabled, "true")
	for name, tc := range map[string]struct {
		withdraw func(br *fakeBriefRepo, b *model.CampaignBrief)
		code     int
		claims   int
	}{
		"draft": {func(_ *fakeBriefRepo, b *model.CampaignBrief) { b.Status = model.BriefDraft }, 400, 0},
		"withdrawn during the call": {func(br *fakeBriefRepo, b *model.CampaignBrief) {
			br.onGet = func() { b.Status, b.Version = model.BriefDraft, 2 }
		}, 409, 1},
	} {
		t.Run(name, func(t *testing.T) {
			d := &metaAddDispatcher{add: metaAdded("PAUSED")}
			s, repo := metaAddService(d)
			br := s.briefs.(*fakeBriefRepo)
			tc.withdraw(br, br.briefs[briefKey("cncf", "b1")])
			_, err := s.AddMetaAd(context.Background(), metaAddPayload())
			if !isStatus(err, tc.code) || !strings.Contains(errMessage(err), "approved") || d.added != 0 || repo.claims != tc.claims {
				t.Fatalf("%T %q with %d adds and %d claims", err, errMessage(err), d.added, repo.claims)
			}
		})
	}
}

// An ad on a campaign whose create named a partner needs the create's role, before anything is claimed.
func TestAddMetaAd_PartnerCampaignNeedsTheRole(t *testing.T) {
	t.Setenv(constants.EnvMetaAdAddEnabled, "true")
	const page, instagram = `{"CampaignID":"555","AdSetID":"888","PartnerPageID":"4242"}`, `{"CampaignID":"555","AdSetID":"888","PartnerInstagramUserID":"1784"}`
	for name, tc := range map[string]struct {
		result  string
		checker *fakeMarketingOps
		code    int // 0 is success
		asked   int
	}{
		"no partner":             {`{"CampaignID":"555","AdSetID":"888"}`, &fakeMarketingOps{}, 0, 0},
		"Page, denied":           {page, &fakeMarketingOps{}, 403, 1},
		"Instagram, denied":      {instagram, &fakeMarketingOps{}, 403, 1},
		"Page, granted":          {page, &fakeMarketingOps{allow: true}, 0, 1},
		"Page, the check failed": {page, &fakeMarketingOps{allow: true, err: errors.New("nats: timeout")}, 503, 1},
	} {
		t.Run(name, func(t *testing.T) {
			d := &metaAddDispatcher{add: metaAdded("PAUSED")}
			s, repo := metaAddService(d)
			s.SetMarketingOpsChecker(tc.checker)
			repo.got.Result = []byte(tc.result)
			_, err := s.AddMetaAd(ctxWithActor(testActor), metaAddPayload())
			var forbidden *briefs.ForbiddenError
			if tc.code == 0 && err != nil || tc.code == 403 && !errors.As(err, &forbidden) || tc.code == 503 && !isStatus(err, 503) {
				t.Fatalf("AddMetaAd: %T %q, want %d", err, errMessage(err), tc.code)
			}
			if len(tc.checker.calls) != tc.asked {
				t.Errorf("role checks = %v, want %d", tc.checker.calls, tc.asked)
			}
			if tc.code != 0 && (d.added != 0 || repo.claims != 0) {
				t.Errorf("%d adds and %d claims after a refusal", d.added, repo.claims)
			}
		})
	}
}
