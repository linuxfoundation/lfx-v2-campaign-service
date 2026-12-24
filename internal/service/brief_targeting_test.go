// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// targetingWriterDispatcher implements ONLY TargetingWriter; snapshot, when set, is recorded on
// the row the way the LinkedIn adapter records what it sent.
type targetingWriterDispatcher struct {
	err       error
	calls     int
	gotChange model.TargetingChange
	snapshot  json.RawMessage
}

func (d *targetingWriterDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *targetingWriterDispatcher) WriteTargeting(_ context.Context, _ string, _ model.Provider, c *model.Campaign, change model.TargetingChange) error {
	d.calls++
	d.gotChange = change
	if d.err == nil && d.snapshot != nil {
		c.ConfigSnapshot = d.snapshot
	}
	return d.err
}

func targetingCampaign() *model.Campaign {
	c := budgetCampaign()
	c.Platform = model.ProviderLinkedInAds
	return c
}

func targetingPayload(include []map[string][]string) *briefs.UpdateCampaignTargetingPayload {
	im := "3"
	return &briefs.UpdateCampaignTargetingPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im,
		Targeting:  &briefs.LinkedinTargetingUpdate{Include: include},
		GeoTargets: []string{"urn:li:geo:103644278"},
	}
}

var skillsClause = []map[string][]string{{"skills": {"urn:li:skill:17"}}}

func TestUpdateCampaignTargeting_HappyPathForwardsAndPersistsTheSnapshot(t *testing.T) {
	d := &targetingWriterDispatcher{snapshot: json.RawMessage(`{"targeting":{"include":[{"skills":["urn:li:skill:17"]}]}}`)}
	s, camps := budgetService(t, targetingCampaign(), d)
	ctx := ctxWithActor(&model.Actor{Username: "mrautela"})
	res, err := s.UpdateCampaignTargeting(ctx, targetingPayload(skillsClause))
	if err != nil {
		t.Fatalf("UpdateCampaignTargeting: %v", err)
	}
	if d.calls != 1 || len(d.gotChange.Include) != 1 || d.gotChange.GeoTargets[0] != "urn:li:geo:103644278" {
		t.Fatalf("dispatcher got %+v after %d call(s)", d.gotChange, d.calls)
	}
	if camps.got == nil || string(camps.got.ConfigSnapshot) != string(d.snapshot) {
		t.Fatalf("persisted snapshot = %v, want the adapter's", camps.got)
	}
	if camps.got.UpdatedBy == nil || camps.got.UpdatedBy.Username != "mrautela" || res.Version != 4 {
		t.Errorf("UpdatedBy = %+v, version = %d", camps.got.UpdatedBy, res.Version)
	}
}

// The segment facets name ad-account resources: a caller without global_marketing_ops is refused
// 403, an unanswerable check 503, both before the row is loaded or LinkedIn reached. Professional
// facets need no check at all.
func TestUpdateCampaignTargeting_SegmentFacetsRequireMarketingOps(t *testing.T) {
	segments := []map[string][]string{{"skills": {"urn:li:skill:17"}}, {"dynamicSegments": {"urn:li:adSegment:9"}}}
	for _, tc := range []struct {
		name    string
		checker *fakeMarketingOps
		include []map[string][]string
		exclude map[string][]string
		want    func(error) bool
		calls   int
	}{
		{"denied include", &fakeMarketingOps{}, segments, nil, func(e error) bool {
			var f *briefs.ForbiddenError
			return errors.As(e, &f) && strings.Contains(f.Message, "targeting.include[1].dynamicSegments")
		}, 0},
		{"denied exclude", &fakeMarketingOps{}, skillsClause, map[string][]string{"audienceMatchingSegments": {"urn:li:adSegment:9"}}, func(e error) bool { var f *briefs.ForbiddenError; return errors.As(e, &f) }, 0},
		{"check failed", &fakeMarketingOps{err: errors.New("nats down")}, segments, nil, func(e error) bool { var u *briefs.ConnServiceUnavailableError; return errors.As(e, &u) }, 0},
		{"granted", &fakeMarketingOps{allow: true}, segments, nil, func(e error) bool { return e == nil }, 1},
		{"no segments, no check", &fakeMarketingOps{}, skillsClause, nil, func(e error) bool { return e == nil }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &targetingWriterDispatcher{}
			s, _ := budgetService(t, targetingCampaign(), d)
			s.SetMarketingOpsChecker(tc.checker)
			p := targetingPayload(tc.include)
			p.Targeting.Exclude = tc.exclude
			_, err := s.UpdateCampaignTargeting(ctxWithActor(&model.Actor{Username: "ed"}), p)
			if !tc.want(err) {
				t.Fatalf("err = %T %v", err, err)
			}
			if d.calls != tc.calls {
				t.Errorf("dispatcher called %d times, want %d", d.calls, tc.calls)
			}
		})
	}
}

func TestUpdateCampaignTargeting_DispatcherErrorsMapToStatuses(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want func(error) bool
	}{
		{"unsupported", ErrTargetingUnsupported, isBadRequest},
		{"rejected", ErrTargetingRejected, isBadRequest},
		{"unwritable", ErrTargetingUnwritable, isConflict},
		{"unknown recorded location facet (#837)", fmt.Errorf("%w: %w", domain.ErrTargetingLocationFacetUnknown, ErrTargetingUnwritable), func(err error) bool {
			var ce *briefs.ConflictError
			return errors.As(err, &ce) && strings.Contains(ce.Message, "location facet")
		}},
		{"unknown provenance", domain.ErrCampaignProvenanceUnknown, isConflict},
		{"account mismatch", ErrCampaignAccountMismatch, isConflict},
		{"absent upstream", domain.ErrPlatformCampaignAbsent, isNotFound},
		{"system connection unusable", domain.ErrSystemConnectionNotUsable, isInternal},
		{"definite platform failure", errors.New("linkedin returned 403"), isUnavailable},
		// A bid sentinel is not this endpoint's and must not be dressed up as a targeting refusal.
		{"bid sentinel", ErrBidUnwritable, isUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &targetingWriterDispatcher{err: tc.err}
			s, camps := budgetService(t, targetingCampaign(), d)
			_, err := s.UpdateCampaignTargeting(context.Background(), targetingPayload(skillsClause))
			if err == nil || !tc.want(err) {
				t.Fatalf("unexpected error %T: %v", err, err)
			}
			if camps.got != nil {
				t.Error("the row must not be written when the platform change did not happen")
			}
			if camps.releases != 1 || len(camps.cooldowns) != 0 {
				t.Errorf("releases = %d, cooldowns = %v; want one release", camps.releases, camps.cooldowns)
			}
		})
	}
}

// The adapter's reason reaches the caller; nothing else from the chain does.
func TestUpdateCampaignTargeting_RejectionCarriesTheAdapterReasonOnly(t *testing.T) {
	d := &targetingWriterDispatcher{err: reasonedRejection{reason: "targeting: include[0] is empty"}}
	s, _ := budgetService(t, targetingCampaign(), d)
	_, err := s.UpdateCampaignTargeting(context.Background(), targetingPayload(skillsClause))
	var bad *briefs.BadRequestError
	if !errors.As(err, &bad) || !strings.Contains(bad.Message, "include[0] is empty") || strings.Contains(bad.Message, "upstream-secret") {
		t.Fatalf("err = %v", err)
	}
}

type reasonedRejection struct{ reason string }

func (r reasonedRejection) Error() string                   { return "upstream-secret " + r.reason }
func (r reasonedRejection) Unwrap() error                   { return ErrTargetingRejected }
func (r reasonedRejection) TargetingRejectedReason() string { return r.reason }

func TestUpdateCampaignTargeting_UnconfirmedHoldsTheLockAndDoesNotPersist(t *testing.T) {
	d := &targetingWriterDispatcher{err: unconfirmedErr{}}
	s, camps := budgetService(t, targetingCampaign(), d)
	_, err := s.UpdateCampaignTargeting(context.Background(), targetingPayload(skillsClause))
	var u *briefs.ConnServiceUnavailableError
	if !errors.As(err, &u) || !strings.Contains(u.Message, "verify the targeting") {
		t.Fatalf("err = %v", err)
	}
	if camps.got != nil || camps.releases != 0 || len(camps.cooldowns) != 1 {
		t.Errorf("got=%v releases=%d cooldowns=%v", camps.got, camps.releases, camps.cooldowns)
	}
}

func TestUpdateCampaignTargeting_UnsupportedPlatformIsBadRequest(t *testing.T) {
	camp := targetingCampaign()
	camp.Platform = model.ProviderMicrosoftAds
	s, camps := budgetService(t, camp, plainDispatcher{})
	_, err := s.UpdateCampaignTargeting(context.Background(), targetingPayload(skillsClause))
	var bad *briefs.BadRequestError
	if !errors.As(err, &bad) || !strings.Contains(bad.Message, "LinkedIn, Reddit and Meta campaigns only") || camps.got != nil {
		t.Fatalf("err = %v, written = %v", err, camps.got != nil)
	}
}

func TestUpdateCampaignTargeting_RefusedStatesBeforeTheClaim(t *testing.T) {
	stale := targetingPayload(skillsClause)
	s4 := "4"
	stale.IfMatch = &s4
	unprovisioned := targetingCampaign()
	unprovisioned.PlatformCampaignID = ""
	pending := targetingCampaign()
	pending.Status = model.CampaignStatusPending
	for _, tc := range []struct {
		name string
		camp *model.Campaign
		p    *briefs.UpdateCampaignTargetingPayload
	}{
		{"stale etag", targetingCampaign(), stale},
		{"unprovisioned", unprovisioned, targetingPayload(skillsClause)},
		{"pending", pending, targetingPayload(skillsClause)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &targetingWriterDispatcher{}
			s, _ := budgetService(t, tc.camp, d)
			if _, err := s.UpdateCampaignTargeting(context.Background(), tc.p); err == nil {
				t.Fatal("accepted")
			}
			if d.calls != 0 {
				t.Error("the platform was contacted for a refusal the row decides")
			}
		})
	}
}

// A decrypt failure of the LF system row is logged against that row, with the requester beside it,
// and without the error text (cs#688 review; the bid/budget/keyword convention).
func TestUpdateCampaignTargeting_SystemRowDecryptFailureIsAttributedToTheSystemRow(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	err := fmt.Errorf("%w: %w: encryptor-secret-detail", domain.ErrSystemConnectionOrigin, domain.ErrCredentialDecryptionFailed)
	s, _ := budgetService(t, targetingCampaign(), &targetingWriterDispatcher{err: err})
	if _, uerr := s.UpdateCampaignTargeting(context.Background(), targetingPayload(skillsClause)); !isInternal(uerr) {
		t.Fatalf("want 500, got %T: %v", uerr, uerr)
	}
	logged := buf.String()
	if !strings.Contains(logged, "project_id="+model.SystemProjectID) || !strings.Contains(logged, "requested_by_project_id=cncf") {
		t.Errorf("the log must name the failing system row and the requester.\nlog: %s", logged)
	}
	if strings.Contains(logged, "encryptor-secret-detail") {
		t.Errorf("the decrypt arm must not log the error text.\nlog: %s", logged)
	}
}

// redditTargetingPayload is update-campaign-targeting's Reddit shape (#903).
func redditTargetingPayload() *briefs.UpdateCampaignTargetingPayload {
	im := "3"
	return &briefs.UpdateCampaignTargetingPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im,
		RedditTargeting: &briefs.RedditTargetingUpdate{Communities: []string{"kubernetes"}, Interests: []string{}},
	}
}

// A Reddit campaign forwards reddit_targeting as the change's Reddit member (an empty interests
// list stays empty, which clears it) and persists the snapshot the adapter recorded.
func TestUpdateCampaignTargeting_RedditForwardsRedditTargeting(t *testing.T) {
	camp := targetingCampaign()
	camp.Platform = model.ProviderRedditAds
	d := &targetingWriterDispatcher{snapshot: json.RawMessage(`{"subreddits":["kubernetes"]}`)}
	s, camps := budgetService(t, camp, d)
	if _, err := s.UpdateCampaignTargeting(context.Background(), redditTargetingPayload()); err != nil {
		t.Fatalf("UpdateCampaignTargeting: %v", err)
	}
	r := d.gotChange.Reddit
	if d.calls != 1 || r == nil || len(r.Communities) != 1 || r.Interests == nil || len(r.Interests) != 0 || r.Geolocations != nil || d.gotChange.Include != nil {
		t.Fatalf("dispatcher got %+v (reddit %+v) after %d call(s)", d.gotChange, r, d.calls)
	}
	if camps.got == nil || string(camps.got.ConfigSnapshot) != string(d.snapshot) {
		t.Fatalf("persisted snapshot = %v, want the adapter's", camps.got)
	}
}

// The payload shape is refused before the row is loaded, and reddit_targeting on a non-Reddit
// campaign after; the dispatcher is never reached.
func TestUpdateCampaignTargeting_PayloadShapeRefusals(t *testing.T) {
	mixed := redditTargetingPayload()
	mixed.GeoTargets = []string{"urn:li:geo:103644278"}
	mixedEmpty := redditTargetingPayload()
	mixedEmpty.GeoTargets = []string{}
	none := targetingPayload(nil)
	none.Targeting, none.GeoTargets = nil, nil
	noGeo := targetingPayload(skillsClause)
	noGeo.GeoTargets = nil
	cases := []struct {
		name     string
		platform model.Provider
		p        *briefs.UpdateCampaignTargetingPayload
		want     string
	}{
		{"mixed", model.ProviderRedditAds, mixed, "send only one of"},
		{"mixed with an empty geo_targets", model.ProviderRedditAds, mixedEmpty, "send only one of"},
		{"neither", model.ProviderLinkedInAds, none, "is required"},
		{"targeting without geo_targets", model.ProviderLinkedInAds, noGeo, "geo_targets is required"},
		{"meta_targeting on reddit", model.ProviderRedditAds, metaTargetingPayload(), "Meta campaigns only"},
		{"reddit_targeting on linkedin", model.ProviderLinkedInAds, redditTargetingPayload(), "Reddit campaigns only"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			camp := targetingCampaign()
			camp.Platform = tc.platform
			d := &targetingWriterDispatcher{}
			s, camps := budgetService(t, camp, d)
			_, err := s.UpdateCampaignTargeting(context.Background(), tc.p)
			var bad *briefs.BadRequestError
			if !errors.As(err, &bad) || !strings.Contains(bad.Message, tc.want) || d.calls != 0 || camps.got != nil {
				t.Fatalf("err = %v, calls = %d, written = %v", err, d.calls, camps.got != nil)
			}
		})
	}
}

// A refusal carrying its own reason (the Reddit adapter's) is a 409 with that reason, and an
// unconfirmed Reddit write names Reddit Ads Manager.
func TestUpdateCampaignTargeting_RedditRefusalsCarryTheirWording(t *testing.T) {
	camp := targetingCampaign()
	camp.Platform = model.ProviderRedditAds
	d := &targetingWriterDispatcher{err: &reasonUnwritable{reason: "the campaign is archived or deleted on Reddit"}}
	s, _ := budgetService(t, camp, d)
	_, err := s.UpdateCampaignTargeting(context.Background(), redditTargetingPayload())
	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) || !strings.Contains(conflict.Message, "archived or deleted on Reddit") || strings.Contains(conflict.Message, "LinkedIn") {
		t.Fatalf("err = %v", err)
	}

	camp2 := targetingCampaign()
	camp2.Platform = model.ProviderRedditAds
	d2 := &targetingWriterDispatcher{err: unconfirmedErr{}}
	s2, _ := budgetService(t, camp2, d2)
	_, err = s2.UpdateCampaignTargeting(context.Background(), redditTargetingPayload())
	var unavailable *briefs.ConnServiceUnavailableError
	if !errors.As(err, &unavailable) || !strings.Contains(unavailable.Message, "Reddit Ads Manager") || !strings.Contains(unavailable.Message, "some ad groups") {
		t.Fatalf("err = %v", err)
	}
}

// LinkedIn's unconfirmed 503 is unchanged by the Reddit arm.
func TestUpdateCampaignTargeting_LinkedInUnconfirmedWordingUnchanged(t *testing.T) {
	d := &targetingWriterDispatcher{err: unconfirmedErr{}}
	s, _ := budgetService(t, targetingCampaign(), d)
	_, err := s.UpdateCampaignTargeting(context.Background(), targetingPayload(skillsClause))
	const want = "the campaign targeting change is unconfirmed — it may or may not have been applied on LinkedIn; verify the targeting in Campaign Manager before retrying"
	var unavailable *briefs.ConnServiceUnavailableError
	if !errors.As(err, &unavailable) || unavailable.Message != want {
		t.Fatalf("err = %v", err)
	}
}

type reasonUnwritable struct{ reason string }

func (e *reasonUnwritable) Error() string                     { return "unwritable: " + e.reason }
func (e *reasonUnwritable) Unwrap() error                     { return domain.ErrTargetingUnwritable }
func (e *reasonUnwritable) TargetingUnwritableReason() string { return e.reason }

func metaTargetingPayload() *briefs.UpdateCampaignTargetingPayload {
	im, age := "3", 30
	return &briefs.UpdateCampaignTargetingPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im,
		MetaTargeting: &briefs.MetaTargetingUpdate{AgeMin: &age, Interests: []string{}, Countries: []string{"US"}},
	}
}

// A Meta campaign forwards every meta_targeting member under its own name (an empty list stays empty,
// an absent one nil), and an unconfirmed write names Meta Ads Manager.
func TestUpdateCampaignTargeting_MetaForwardsMetaTargeting(t *testing.T) {
	lo, hi, on := 21, 54, true
	all := metaTargetingPayload()
	all.MetaTargeting = &briefs.MetaTargetingUpdate{
		AgeMin: &lo, AgeMax: &hi, Genders: []string{"female"}, CustomAudiences: []string{"1"}, ExcludedCustomAudiences: []string{"2"},
		AdvantageAudience: &on, Locales: []int{3}, Interests: []string{"4"}, Behaviors: []string{"5"}, WorkPositions: []string{"6"},
		Countries: []string{"US"}, Regions: []string{"7"}, Cities: []string{"8"},
	}
	some := metaTargetingPayload()
	for _, tc := range []struct {
		p    *briefs.UpdateCampaignTargetingPayload
		want model.MetaTargetingChange
	}{
		{all, model.MetaTargetingChange{
			AgeMin: &lo, AgeMax: &hi, Genders: []string{"female"}, CustomAudiences: []string{"1"}, ExcludedCustomAudiences: []string{"2"},
			AdvantageAudience: &on, Locales: []int{3}, Interests: []string{"4"}, Behaviors: []string{"5"}, WorkPositions: []string{"6"},
			Countries: []string{"US"}, Regions: []string{"7"}, Cities: []string{"8"},
		}},
		{some, model.MetaTargetingChange{AgeMin: some.MetaTargeting.AgeMin, Interests: []string{}, Countries: []string{"US"}}},
	} {
		camp := targetingCampaign()
		camp.Platform = model.ProviderMetaAds
		d := &targetingWriterDispatcher{}
		s, _ := budgetService(t, camp, d)
		s.SetMarketingOpsChecker(&fakeMarketingOps{allow: true})
		if _, err := s.UpdateCampaignTargeting(ctxWithActor(&model.Actor{Username: "ed"}), tc.p); err != nil {
			t.Fatalf("UpdateCampaignTargeting: %v", err)
		}
		if !reflect.DeepEqual(d.gotChange, model.TargetingChange{Meta: &tc.want}) {
			t.Errorf("dispatcher got %+v (meta %+v), want %+v", d.gotChange, d.gotChange.Meta, tc.want)
		}
	}

	camp2 := targetingCampaign()
	camp2.Platform = model.ProviderMetaAds
	s2, _ := budgetService(t, camp2, &targetingWriterDispatcher{err: unconfirmedErr{}})
	_, err := s2.UpdateCampaignTargeting(context.Background(), metaTargetingPayload())
	var unavailable *briefs.ConnServiceUnavailableError
	if !errors.As(err, &unavailable) || !strings.Contains(unavailable.Message, "Meta Ads Manager") {
		t.Fatalf("err = %v", err)
	}
}

// Naming a custom audience list, an empty one included, needs global_marketing_ops, also when the
// request names one of several ad sets; the rest does not.
func TestUpdateCampaignTargeting_MetaAudiencesRequireMarketingOps(t *testing.T) {
	for _, set := range []func(*briefs.MetaTargetingUpdate){
		func(m *briefs.MetaTargetingUpdate) { m.CustomAudiences = []string{"9"} },
		func(m *briefs.MetaTargetingUpdate) { m.ExcludedCustomAudiences = []string{} },
		func(m *briefs.MetaTargetingUpdate) {
			id := "902"
			m.AdSetID, m.CustomAudiences = &id, []string{"9"}
		},
	} {
		for _, allow := range []bool{false, true} {
			camp := targetingCampaign()
			camp.Platform = model.ProviderMetaAds
			d := &targetingWriterDispatcher{}
			s, _ := budgetService(t, camp, d)
			s.SetMarketingOpsChecker(&fakeMarketingOps{allow: allow})
			p := metaTargetingPayload()
			set(p.MetaTargeting)
			_, err := s.UpdateCampaignTargeting(ctxWithActor(&model.Actor{Username: "ed"}), p)
			var f *briefs.ForbiddenError
			if errors.As(err, &f) == allow || (d.calls == 1) != allow {
				t.Errorf("allow %v: err = %v, calls = %d", allow, err, d.calls)
			}
		}
	}
}
