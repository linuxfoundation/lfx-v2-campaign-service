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
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// #1116: the ad group add's service half — the flag, the record of a created group (whatever else
// happened), the unconfirmed answers and the refusal mapping.

type gAdGroupAddDispatcher struct {
	res     *model.GoogleAdGroupAddResult
	err     error
	reached int
	got     model.GoogleSearchAdGroupAdd
}

func (d *gAdGroupAddDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *gAdGroupAddDispatcher) AddGoogleSearchAdGroup(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, add model.GoogleSearchAdGroupAdd) (*model.GoogleAdGroupAddResult, error) {
	d.reached++
	d.got = add
	return d.res, d.err
}

func gAdGroupAddRow() *model.Campaign {
	c := gAdRow()
	c.Result = json.RawMessage(`{"customerId":"1234567890","campaignId":"777","campaignBudgetId":"5","adGroups":[{"name":"Event","id":"333","adIds":["21"]}],"keep":1}`)
	return c
}

func gAdGroupAddPayload() *briefs.AddGoogleAdGroupPayload {
	v, bid, p1 := "3", 1.25, "security"
	return &briefs.AddGoogleAdGroupPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &v,
		Name: "Security", CpcBid: &bid,
		Keywords: []*briefs.GoogleAdGroupKeywordInput{{Text: "kubernetes security", MatchType: "Phrase"}},
		Ads:      []*briefs.GoogleSearchAdInput{{Headlines: []string{"a", "b", "c"}, Descriptions: []string{"d", "e"}, Path1: &p1}}}
}

func addedGroup(id string) *model.GoogleAdGroupAddResult {
	return &model.GoogleAdGroupAddResult{AdGroupID: id, Name: "Security", AdIDs: []string{"801"}, KeywordCriteriaIDs: []string{"701"},
		FinalURL: "https://events.example.org/", Steps: []string{"Ad group created: " + id},
		Group: json.RawMessage(`{"name":"Security","id":"` + id + `","adIds":["801"],"keywordCriteriaIds":["701"]}`)}
}

type addUnconfirmed struct{}

func (addUnconfirmed) Error() string     { return "google 502" }
func (addUnconfirmed) Unconfirmed() bool { return true }

func TestAddGoogleAdGroup_FlagOffIs400BeforeAnything(t *testing.T) {
	for _, v := range []string{"", "TRUE", "1"} {
		t.Setenv(constants.EnvGoogleAdsAdGroupAddEnabled, v)
		d := &gAdGroupAddDispatcher{res: addedGroup("900")}
		s, repo := adSetService(gAdGroupAddRow(), model.ProviderGoogleAds, d)
		_, err := s.AddGoogleAdGroup(context.Background(), gAdGroupAddPayload())
		if !isStatus(err, 400) || !strings.Contains(errMessage(err), "GOOGLE_ADS_AD_GROUP_ADD_ENABLED") || d.reached != 0 || repo.replaces != 0 {
			t.Fatalf("flag %q: %T %q, reached %d, writes %d", v, err, errMessage(err), d.reached, repo.replaces)
		}
	}
}

func TestAddGoogleAdGroup_RecordsTheGroupAndHoldsItPaused(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAdGroupAddEnabled, "true")
	d := &gAdGroupAddDispatcher{res: addedGroup("900")}
	s, repo := adSetService(gAdGroupAddRow(), model.ProviderGoogleAds, d)
	res, err := s.AddGoogleAdGroup(context.Background(), gAdGroupAddPayload())
	if err != nil {
		t.Fatal(err)
	}
	if res.AdGroupID != "900" || res.Status != "PAUSED" || !res.DeliberatelyPaused || res.KeywordCount != 1 || *res.Etag != `"4"` || len(res.Steps) != 1 {
		t.Fatalf("got %+v", res)
	}
	if d.got.Name != "Security" || d.got.CPCBid != 1.25 || len(d.got.Keywords) != 1 || d.got.Keywords[0].MatchType != "Phrase" || d.got.Ads[0].Path1 != "security" {
		t.Fatalf("dispatcher got %+v", d.got)
	}
	repo.dataMu.Lock()
	result := repo.got.Result
	repo.dataMu.Unlock()
	if repo.replaces != 1 || !model.GoogleResultRecordsAdGroup(result, "900") || !model.GoogleResultRecordsAdGroup(result, "333") ||
		!model.GoogleAdGroupHeldPaused(result, "900") || !strings.Contains(string(result), `"keep":1`) {
		t.Fatalf("writes %d, row %s", repo.replaces, result)
	}
	if repo.cooldowns != 0 {
		t.Fatalf("cooldowns %d", repo.cooldowns)
	}
}

func TestAddGoogleAdGroup_Outcomes(t *testing.T) {
	cases := []struct {
		name       string
		d          *gAdGroupAddDispatcher
		replaceErr error
		wantCode   int
		wantMsg    string
		wantRecord bool
		wantCool   int
	}{
		{name: "group unconfirmed: nothing recorded, cooldown", d: &gAdGroupAddDispatcher{res: &model.GoogleAdGroupAddResult{}, err: addUnconfirmed{}},
			wantCode: 503, wantMsg: "may or may not have created", wantCool: 1},
		{name: "group created, ads unconfirmed: recorded, cooldown", d: &gAdGroupAddDispatcher{res: addedGroup("900"), err: addUnconfirmed{}},
			wantCode: 503, wantMsg: "900 was created", wantRecord: true, wantCool: 1},
		{name: "created but the record fails: 503 naming it", d: &gAdGroupAddDispatcher{res: addedGroup("900")}, replaceErr: errors.New("db down"),
			wantCode: 503, wantMsg: "recording it on the campaign failed"},
		{name: "a refused plan is 400 with its reason", d: &gAdGroupAddDispatcher{err: fmt.Errorf("x: %w", refusedAdd{"four ads, limit 3", domain.ErrGoogleAdGroupAddRejected})},
			wantCode: 400, wantMsg: "four ads, limit 3"},
		{name: "an unwritable campaign is 409 with its reason", d: &gAdGroupAddDispatcher{err: refusedAdd{"Search campaigns only", domain.ErrGoogleAdGroupAddUnwritable}},
			wantCode: 409, wantMsg: "Search campaigns only"},
		{name: "a create never sent is a definite 503, no cooldown", d: &gAdGroupAddDispatcher{err: fmt.Errorf("x: %w", context.Canceled)},
			wantCode: 503, wantMsg: "nothing was created"},
		{name: "a missing campaign is 404", d: &gAdGroupAddDispatcher{err: fmt.Errorf("x: %w", domain.ErrPlatformCampaignAbsent)},
			wantCode: 404},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvGoogleAdsAdGroupAddEnabled, "true")
			s, repo := adSetService(gAdGroupAddRow(), model.ProviderGoogleAds, tc.d)
			if tc.replaceErr != nil {
				repo.replaceErrs = []error{tc.replaceErr}
			}
			_, err := s.AddGoogleAdGroup(context.Background(), gAdGroupAddPayload())
			if !isStatus(err, tc.wantCode) || !strings.Contains(errMessage(err), tc.wantMsg) {
				t.Fatalf("err = %T %q", err, errMessage(err))
			}
			repo.dataMu.Lock()
			recorded := model.GoogleResultRecordsAdGroup(repo.got.Result, "900")
			repo.dataMu.Unlock()
			if recorded != tc.wantRecord || repo.cooldowns != tc.wantCool {
				t.Fatalf("recorded %v, cooldowns %d", recorded, repo.cooldowns)
			}
		})
	}
}

func TestAddGoogleAdGroup_RefusesBeforeTheDispatcher(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAdGroupAddEnabled, "true")
	for name, tc := range map[string]struct {
		row  func() *model.Campaign
		p    func(*briefs.AddGoogleAdGroupPayload)
		code int
	}{
		"stale etag":   {row: gAdGroupAddRow, p: func(p *briefs.AddGoogleAdGroupPayload) { v := "2"; p.IfMatch = &v }, code: 412},
		"missing etag": {row: gAdGroupAddRow, p: func(p *briefs.AddGoogleAdGroupPayload) { p.IfMatch = nil }, code: 428},
		"degraded": {row: func() *model.Campaign {
			c := gAdGroupAddRow()
			c.Status = model.CampaignStatusCreatedDegraded
			return c
		}, code: 409},
		"not provisioned": {row: func() *model.Campaign { c := gAdGroupAddRow(); c.PlatformCampaignID = ""; return c }, code: 409},
	} {
		t.Run(name, func(t *testing.T) {
			d := &gAdGroupAddDispatcher{res: addedGroup("900")}
			s, _ := adSetService(tc.row(), model.ProviderGoogleAds, d)
			p := gAdGroupAddPayload()
			if tc.p != nil {
				tc.p(p)
			}
			if _, err := s.AddGoogleAdGroup(context.Background(), p); !isStatus(err, tc.code) || d.reached != 0 {
				t.Fatalf("err %T %q, reached %d", err, errMessage(err), d.reached)
			}
		})
	}
}

// refusedAdd stands in for the dispatcher's refusal, which carries a client-safe reason.
type refusedAdd struct {
	reason   string
	sentinel error
}

func (r refusedAdd) Error() string                   { return "refused: " + r.reason }
func (r refusedAdd) Unwrap() error                   { return r.sentinel }
func (r refusedAdd) AdGroupAddRefusalReason() string { return r.reason }
