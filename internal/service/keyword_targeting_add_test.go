// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	briefsserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/server"
	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// kwtAddDispatcher stands in for the X positive keyword add adapter (#564 gap 12).
type kwtAddDispatcher struct {
	kwtDispatcher
	gotKeywords []string
}

func (d *kwtAddDispatcher) AddKeywordTargeting(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, keywords []string) ([]model.KeywordTargetingOutcome, error) {
	d.reached = true
	d.gotKeywords = keywords
	if d.err != nil {
		return nil, d.err
	}
	return d.outcomes, nil
}

func kwtAddPayload(keywords ...string) *briefs.AddKeywordTargetingPayload {
	return &briefs.AddKeywordTargetingPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", Keywords: keywords}
}

// The add is X, Reddit and Google Ads (G28) only: every other platform is 400 before the
// dispatcher, and so is a Google campaign sent the X/Reddit `keywords` list.
func TestAddKeywordTargeting_OtherPlatformsAre400WithoutContactingTheDispatcher(t *testing.T) {
	for _, p := range []model.Provider{model.ProviderGoogleAds, model.ProviderMicrosoftAds, model.ProviderMetaAds, model.ProviderLinkedInAds} {
		d := &kwtAddDispatcher{}
		s := keywordActionService(t, p, d)
		_, err := s.AddKeywordTargeting(context.Background(), kwtAddPayload("kubernetes"))
		if _, ok := err.(*briefs.BadRequestError); !ok {
			t.Errorf("%s: want 400, got %T: %v", p, err, err)
		}
		if d.reached {
			t.Errorf("%s: the dispatcher was reached", p)
		}
	}
}

// The create-time keyword rules apply before anything is contacted, and the adapter receives the
// normalized list: trimmed, case-folded duplicates dropped.
func TestAddKeywordTargeting_NormalizesAndRefusesBeforeTheDispatcher(t *testing.T) {
	for name, kws := range map[string][]string{
		"blank":    {"  "},
		"too long": {strings.Repeat("k", 81)},
		"control":  {"a\tb"},
	} {
		d := &kwtAddDispatcher{}
		s := keywordActionService(t, model.ProviderTwitterAds, d)
		_, err := s.AddKeywordTargeting(context.Background(), kwtAddPayload(kws...))
		if br, ok := err.(*briefs.BadRequestError); !ok || !strings.Contains(br.Message, "keywords:") {
			t.Errorf("%s: want a 400 naming the keywords field, got %T: %v", name, err, err)
		}
		if d.reached {
			t.Errorf("%s: the dispatcher was reached", name)
		}
	}

	d := &kwtAddDispatcher{kwtDispatcher: kwtDispatcher{outcomes: []model.KeywordTargetingOutcome{
		{Keyword: "Kubernetes", CriterionID: "k1", Outcome: model.KeywordOutcomeAlreadyPresent},
		{Keyword: "ebpf", CriterionID: "k9", Outcome: model.KeywordOutcomeApplied},
	}}}
	s := keywordActionService(t, model.ProviderTwitterAds, d)
	res, err := s.AddKeywordTargeting(context.Background(), kwtAddPayload(" Kubernetes ", "kubernetes", "ebpf"))
	if err != nil {
		t.Fatalf("AddKeywordTargeting: %v", err)
	}
	if fmt.Sprint(d.gotKeywords) != "[Kubernetes ebpf]" {
		t.Errorf("adapter got %q, want the normalized list", d.gotKeywords)
	}
	body, _ := json.Marshal(briefsserver.NewAddKeywordTargetingResponseBody(res))
	want := `{"campaign_id":"c1","results":[{"keyword":"Kubernetes","criterion_id":"k1","outcome":"ALREADY_PRESENT"},{"keyword":"ebpf","criterion_id":"k9","outcome":"APPLIED"}],"applied_count":2}`
	if string(body) != want {
		t.Errorf("wire body = %s\nwant       %s", body, want)
	}
}

// Per-item outcomes render positionally; FAILED and UNCONFIRMED carry no criterion id and do not
// count, and an outcome the adapter did not name is UNCONFIRMED.
func TestAddKeywordTargeting_RendersOutcomes(t *testing.T) {
	d := &kwtAddDispatcher{kwtDispatcher: kwtDispatcher{outcomes: []model.KeywordTargetingOutcome{
		{Keyword: "a", CriterionID: "x1", Outcome: model.KeywordOutcomeApplied},
		{Keyword: "b", CriterionID: "x2", Outcome: model.KeywordOutcomeFailed, ErrorCode: model.KeywordTargetingErrRejected},
		{Keyword: "c", CriterionID: "x3", Outcome: "SOMETHING_ELSE"},
	}}}
	s := keywordActionService(t, model.ProviderTwitterAds, d)
	res, err := s.AddKeywordTargeting(context.Background(), kwtAddPayload("a", "b", "c"))
	if err != nil {
		t.Fatalf("AddKeywordTargeting: %v", err)
	}
	body, _ := json.Marshal(briefsserver.NewAddKeywordTargetingResponseBody(res))
	want := `{"campaign_id":"c1","results":[{"keyword":"a","criterion_id":"x1","outcome":"APPLIED"},{"keyword":"b","outcome":"FAILED","error_code":"REJECTED"},{"keyword":"c","outcome":"UNCONFIRMED"}],"applied_count":1}`
	if string(body) != want {
		t.Errorf("wire body = %s\nwant       %s", body, want)
	}
}

// The adapter's refusals map to fixed messages: the gate off and an invalid batch are 400, the
// criteria cap and a contended lock 409, an all-UNCONFIRMED add 503 worded as unconfirmed.
func TestAddKeywordTargeting_ClassifiesAdapterErrors(t *testing.T) {
	for _, tc := range []struct {
		err      error
		want     string
		contains string
	}{
		{fmt.Errorf("x: %w", domain.ErrKeywordTargetingUnsupported), "*lfxv2campaignservicebriefs.BadRequestError", "not enabled"},
		{fmt.Errorf("x: %w", domain.ErrKeywordTargetingInvalid), "*lfxv2campaignservicebriefs.BadRequestError", "additions are not valid"},
		{fmt.Errorf("x: %w", domain.ErrKeywordTargetingLimit), "*lfxv2campaignservicebriefs.ConflictError", "60 targeting criteria"},
		{fmt.Errorf("x: %w", domain.ErrKeywordTargetingWriteInProgress), "*lfxv2campaignservicebriefs.ConflictError", "nothing was added"},
		{&testUnconfirmed{}, "*lfxv2campaignservicebriefs.ConnServiceUnavailableError", "additions are unconfirmed"},
	} {
		d := &kwtAddDispatcher{kwtDispatcher: kwtDispatcher{err: tc.err}}
		s := keywordActionService(t, model.ProviderTwitterAds, d)
		_, err := s.AddKeywordTargeting(context.Background(), kwtAddPayload("ebpf"))
		if got := fmt.Sprintf("%T", err); got != tc.want || !strings.Contains(addErrMessage(err), tc.contains) {
			t.Errorf("%v: got %s %q, want %s containing %q", tc.err, got, addErrMessage(err), tc.want, tc.contains)
		}
	}
}

// Reddit (#891) reaches its dispatcher, and its refusals name the ad group: the 1000-keyword cap,
// a campaign with no keyword ad group, and a contended lock are 409.
func TestAddKeywordTargeting_RedditReachesTheDispatcherAndNamesTheAdGroup(t *testing.T) {
	d := &kwtAddDispatcher{kwtDispatcher: kwtDispatcher{outcomes: []model.KeywordTargetingOutcome{
		{Keyword: "ebpf", Outcome: model.KeywordOutcomeApplied},
	}}}
	s := keywordActionService(t, model.ProviderRedditAds, d)
	res, err := s.AddKeywordTargeting(context.Background(), kwtAddPayload("ebpf"))
	if err != nil || !d.reached {
		t.Fatalf("AddKeywordTargeting = %v (dispatcher reached: %v)", err, d.reached)
	}
	body, _ := json.Marshal(briefsserver.NewAddKeywordTargetingResponseBody(res))
	if want := `{"campaign_id":"c1","results":[{"keyword":"ebpf","outcome":"APPLIED"}],"applied_count":1}`; string(body) != want {
		t.Errorf("wire body = %s\nwant       %s", body, want)
	}
	for _, tc := range []struct {
		err      error
		contains string
	}{
		{fmt.Errorf("x: %w", domain.ErrKeywordTargetingLimit), "more than 1000 keywords"},
		{fmt.Errorf("x: %w: %w", domain.ErrNoKeywordAdGroup, domain.ErrKeywordTargetingUnaddressable), "no keyword-targeted ad group"},
		{fmt.Errorf("x: %w", domain.ErrKeywordTargetingWriteInProgress), "this ad group"},
	} {
		d := &kwtAddDispatcher{kwtDispatcher: kwtDispatcher{err: tc.err}}
		s := keywordActionService(t, model.ProviderRedditAds, d)
		_, err := s.AddKeywordTargeting(context.Background(), kwtAddPayload("ebpf"))
		if _, ok := err.(*briefs.ConflictError); !ok || !strings.Contains(addErrMessage(err), tc.contains) {
			t.Errorf("%v: got %T %q, want 409 containing %q", tc.err, err, addErrMessage(err), tc.contains)
		}
	}
}

type testUnconfirmed struct{}

func (*testUnconfirmed) Error() string     { return "unconfirmed" }
func (*testUnconfirmed) Unconfirmed() bool { return true }

// addErrMessage is the caller-facing message of a briefs service error.
func addErrMessage(err error) string {
	switch e := err.(type) {
	case *briefs.BadRequestError:
		return e.Message
	case *briefs.ConflictError:
		return e.Message
	case *briefs.ConnServiceUnavailableError:
		return e.Message
	}
	return ""
}

// gkwAddDispatcher stands in for the Google Ads keyword add adapter (G28).
type gkwAddDispatcher struct {
	kwtDispatcher
	gotAdGroup  string
	gotKeywords []model.KeywordAddition
	adGroup     string
}

func (d *gkwAddDispatcher) AddGoogleKeywords(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, adGroupID string, keywords []model.KeywordAddition) (string, []model.KeywordTargetingOutcome, error) {
	d.reached, d.gotAdGroup, d.gotKeywords = true, adGroupID, keywords
	if d.err != nil {
		return "", nil, d.err
	}
	return d.adGroup, d.outcomes, nil
}

func gkwAddPayload(adGroup *string, entries ...*briefs.KeywordAdditionInput) *briefs.AddKeywordTargetingPayload {
	return &briefs.AddKeywordTargetingPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", KeywordEntries: entries, AdGroupID: adGroup}
}

func gkwEntry(text, matchType string, bid ...float64) *briefs.KeywordAdditionInput {
	e := &briefs.KeywordAdditionInput{Text: text, MatchType: matchType}
	if len(bid) > 0 {
		e.CpcBid = &bid[0]
	}
	return e
}

// Google Ads reaches its adapter with the entries and the named ad group, and the answer carries
// the validated text, the match type and the ad group written to; a duplicate entry is answered once.
func TestAddKeywordTargeting_GoogleReachesItsAdapter(t *testing.T) {
	d := &gkwAddDispatcher{adGroup: "654", kwtDispatcher: kwtDispatcher{outcomes: []model.KeywordTargetingOutcome{
		{Outcome: model.KeywordOutcomeApplied, CriterionID: "21"},
		{Outcome: model.KeywordOutcomeFailed, ErrorCode: model.KeywordTargetingErrRejected},
	}}}
	s := keywordActionService(t, model.ProviderGoogleAds, d)
	ag := "654"
	res, err := s.AddKeywordTargeting(context.Background(), gkwAddPayload(&ag, gkwEntry(" ebpf ", "Exact", 1.5), gkwEntry("EBPF", "Exact", 1.5), gkwEntry("cloud native", "Phrase")))
	if err != nil || !d.reached || d.gotAdGroup != "654" || len(d.gotKeywords) != 3 || d.gotKeywords[0].CPCBid != 1.5 {
		t.Fatalf("AddKeywordTargeting = %v (reached %v, ad group %q, keywords %+v)", err, d.reached, d.gotAdGroup, d.gotKeywords)
	}
	body, _ := json.Marshal(briefsserver.NewAddKeywordTargetingResponseBody(res))
	want := `{"campaign_id":"c1","ad_group_id":"654","results":[{"keyword":"ebpf","criterion_id":"21","outcome":"APPLIED","match_type":"Exact"},` +
		`{"keyword":"cloud native","outcome":"FAILED","error_code":"REJECTED","match_type":"Phrase"}],"applied_count":1}`
	if string(body) != want {
		t.Errorf("wire body = %s\nwant       %s", body, want)
	}
}

// What is refused before the adapter: X/Reddit's `keywords` on Google, Google's fields on X, and
// a malformed entry list.
func TestAddKeywordTargeting_GoogleRefusesBeforeTheAdapter(t *testing.T) {
	ag := "654"
	for name, tc := range map[string]struct {
		platform model.Provider
		p        *briefs.AddKeywordTargetingPayload
	}{
		"keywords on google":       {model.ProviderGoogleAds, kwtAddPayload("ebpf")},
		"no entries":               {model.ProviderGoogleAds, gkwAddPayload(nil)},
		"invalid character":        {model.ProviderGoogleAds, gkwAddPayload(nil, gkwEntry("c++", "Broad"))},
		"two bids for one keyword": {model.ProviderGoogleAds, gkwAddPayload(nil, gkwEntry("a", "Exact", 1), gkwEntry("a", "Exact", 2))},
		"entries on x":             {model.ProviderTwitterAds, &briefs.AddKeywordTargetingPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", Keywords: []string{"a"}, KeywordEntries: []*briefs.KeywordAdditionInput{gkwEntry("a", "Exact")}}},
		"ad group on reddit":       {model.ProviderRedditAds, &briefs.AddKeywordTargetingPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", Keywords: []string{"a"}, AdGroupID: &ag}},
	} {
		d := &gkwAddDispatcher{}
		s := keywordActionService(t, tc.platform, d)
		_, err := s.AddKeywordTargeting(context.Background(), tc.p)
		if _, ok := err.(*briefs.BadRequestError); !ok || d.reached {
			t.Errorf("%s: want 400 without the adapter, got %T %v (reached %v)", name, err, err, d.reached)
		}
	}
}

// The Google refusals each get their own answer.
func TestAddKeywordTargeting_GoogleClassifiesAdapterErrors(t *testing.T) {
	for _, tc := range []struct {
		err      error
		status   string
		contains string
	}{
		{fmt.Errorf("x: %w", domain.ErrKeywordAddAdGroupNotOwned), "400", "ad_group_id"},
		{fmt.Errorf("x: %w", domain.ErrKeywordAddNotSearch), "409", "Search campaign only"},
		{fmt.Errorf("x: %w", domain.ErrKeywordAddBidNotManualCPC), "409", "Manual CPC"},
		{fmt.Errorf("x: %w: %w", domain.ErrCampaignSeveralAdGroups, domain.ErrKeywordTargetingUnaddressable), "409", "name one with ad_group_id"},
		{fmt.Errorf("x: %w", domain.ErrPlatformCampaignAbsent), "404", "no longer exists"},
		{fmt.Errorf("x: %w", domain.ErrKeywordTargetingUnsupported), "400", "not enabled"},
		{&testUnconfirmed{}, "503", "campaign's keywords"},
	} {
		d := &gkwAddDispatcher{kwtDispatcher: kwtDispatcher{err: tc.err}}
		s := keywordActionService(t, model.ProviderGoogleAds, d)
		_, err := s.AddKeywordTargeting(context.Background(), gkwAddPayload(nil, gkwEntry("ebpf", "Exact")))
		status, msg := "", ""
		switch e := err.(type) {
		case *briefs.BadRequestError:
			status, msg = "400", e.Message
		case *briefs.ConflictError:
			status, msg = "409", e.Message
		case *briefs.NotFoundError:
			status, msg = "404", e.Message
		case *briefs.ConnServiceUnavailableError:
			status, msg = "503", e.Message
		}
		if status != tc.status || !strings.Contains(msg, tc.contains) {
			t.Errorf("%v: got %s %q, want %s containing %q", tc.err, status, msg, tc.status, tc.contains)
		}
	}
}
