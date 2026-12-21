// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// googleNegativesDispatcher stands in for the Google Ads adapter's GoogleNegativesEditor.
type googleNegativesDispatcher struct {
	err     error
	out     []model.GoogleNegativeEditOutcome
	reached bool
}

func (d *googleNegativesDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *googleNegativesDispatcher) ReadGoogleNegatives(context.Context, string, model.Provider, *model.Campaign) (*model.GoogleCampaignNegatives, error) {
	d.reached = true
	if d.err != nil {
		return nil, d.err
	}
	return &model.GoogleCampaignNegatives{PlatformCampaignID: "555",
		NegativeKeywords:    []model.GoogleNegativeKeyword{{CriterionID: "11", Text: "free", MatchType: "Broad"}},
		SharedNegativeLists: []model.GoogleSharedNegativeList{{ResourceName: "customers/1/sharedSets/5", ID: "5", Name: "Brand"}}}, nil
}

func (d *googleNegativesDispatcher) RemoveGoogleNegativeKeywords(context.Context, string, model.Provider, *model.Campaign, []string) ([]model.GoogleNegativeEditOutcome, error) {
	d.reached = true
	return d.out, d.err
}

func (d *googleNegativesDispatcher) ChangeGoogleSharedNegativeLists(context.Context, string, model.Provider, *model.Campaign, []string, []string) ([]model.GoogleNegativeEditOutcome, error) {
	d.reached = true
	return d.out, d.err
}

func TestGetGoogleCampaignNegatives_MapsTheRead(t *testing.T) {
	d := &googleNegativesDispatcher{}
	res, err := keywordActionService(t, model.ProviderGoogleAds, d).GetGoogleCampaignNegatives(context.Background(),
		&briefs.GetGoogleCampaignNegativesPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"})
	if err != nil {
		t.Fatalf("GetGoogleCampaignNegatives: %v", err)
	}
	if res.CampaignID != "c1" || len(res.NegativeKeywords) != 1 || res.NegativeKeywords[0].CriterionID != "11" ||
		len(res.SharedNegativeLists) != 1 || res.SharedNegativeLists[0].Name != "Brand" {
		t.Errorf("res = %+v", res)
	}
}

func TestGoogleNegatives_OtherPlatformIs400BeforeTheDispatcher(t *testing.T) {
	d := &googleNegativesDispatcher{}
	_, err := keywordActionService(t, model.ProviderMicrosoftAds, d).RemoveGoogleNegativeKeywords(context.Background(),
		&briefs.RemoveGoogleNegativeKeywordsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", CriterionIds: []string{"11"}})
	var bad *briefs.BadRequestError
	if !errors.As(err, &bad) || d.reached {
		t.Fatalf("err = %v, reached = %t; want 400 before the dispatcher", err, d.reached)
	}
}

func TestRemoveGoogleNegativeKeywords_CountsAndClassifies(t *testing.T) {
	d := &googleNegativesDispatcher{out: []model.GoogleNegativeEditOutcome{{ID: "11", Outcome: model.KeywordOutcomeApplied}}}
	s := keywordActionService(t, model.ProviderGoogleAds, d)
	p := &briefs.RemoveGoogleNegativeKeywordsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", CriterionIds: []string{"11"}}
	res, err := s.RemoveGoogleNegativeKeywords(context.Background(), p)
	if err != nil || res.RemovedCount != 1 || res.Results[0].ErrorCode != nil {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{domain.ErrGoogleNegativesUnsupported, "400"},
		{domain.ErrGoogleNegativesInvalid, "400"},
		{domain.ErrCampaignProvenanceUnknown, "409"},
		{&unconfirmedOutcomeCountError{platform: "google-ads", got: 0, want: 1}, "503"},
		{unconfirmedErr{}, "503"},
		{domain.ErrGoogleSharedNegativeListLimit, "409"},
	} {
		d.err = tc.err
		_, err := s.RemoveGoogleNegativeKeywords(context.Background(), p)
		if got := briefErrorCode(err); got != tc.want {
			t.Errorf("%v → %s, want %s", tc.err, got, tc.want)
		}
	}
}

func TestChangeGoogleSharedNegativeLists_GateOffIs400BeforeTheRoleCheck(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsNegativeKeywordRemoveEnabled, "")
	p := &briefs.ChangeGoogleSharedNegativeListsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", Attach: []string{"customers/1/sharedSets/5"}}
	d := &googleNegativesDispatcher{}
	s := keywordActionService(t, model.ProviderGoogleAds, d)
	ops := &fakeMarketingOps{allow: true}
	s.SetMarketingOpsChecker(ops)
	_, err := s.ChangeGoogleSharedNegativeLists(ctxWithActor(testActor), p)
	if briefErrorCode(err) != "400" || d.reached || len(ops.calls) != 0 {
		t.Fatalf("err = %v, reached = %t, role checks = %d; want 400 before the role check", err, d.reached, len(ops.calls))
	}
}

func TestChangeGoogleSharedNegativeLists_RequiresMarketingOps(t *testing.T) {
	p := &briefs.ChangeGoogleSharedNegativeListsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", Attach: []string{"customers/1/sharedSets/5"}}
	t.Setenv(constants.EnvGoogleAdsNegativeKeywordRemoveEnabled, "true")

	d := &googleNegativesDispatcher{}
	s := keywordActionService(t, model.ProviderGoogleAds, d)
	s.SetMarketingOpsChecker(&fakeMarketingOps{})
	_, err := s.ChangeGoogleSharedNegativeLists(ctxWithActor(testActor), p)
	var forbidden *briefs.ForbiddenError
	if !errors.As(err, &forbidden) || d.reached {
		t.Fatalf("err = %v, reached = %t; want 403 before the dispatcher", err, d.reached)
	}

	d = &googleNegativesDispatcher{out: []model.GoogleNegativeEditOutcome{{ID: "customers/1/sharedSets/5", Action: model.SharedNegativeListAttach, Outcome: model.KeywordOutcomeAlreadyPresent}}}
	s = keywordActionService(t, model.ProviderGoogleAds, d)
	s.SetMarketingOpsChecker(&fakeMarketingOps{allow: true})
	res, err := s.ChangeGoogleSharedNegativeLists(ctxWithActor(testActor), p)
	if err != nil || res.AppliedCount != 1 || res.Results[0].Action != "attach" {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
}

// briefErrorCode is the HTTP status code a briefs error carries.
func briefErrorCode(err error) string {
	var (
		bad  *briefs.BadRequestError
		conf *briefs.ConflictError
		una  *briefs.ConnServiceUnavailableError
	)
	switch {
	case errors.As(err, &bad):
		return bad.Code
	case errors.As(err, &conf):
		return conf.Code
	case errors.As(err, &una):
		return una.Code
	}
	return ""
}
