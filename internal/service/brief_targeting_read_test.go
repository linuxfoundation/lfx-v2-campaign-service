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
)

// targetingReaderDispatcher implements ONLY TargetingReader.
type targetingReaderDispatcher struct {
	rb    *model.CampaignTargetingReadback
	err   error
	calls int
}

func (d *targetingReaderDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *targetingReaderDispatcher) ReadTargeting(context.Context, string, model.Provider, *model.Campaign) (*model.CampaignTargetingReadback, error) {
	d.calls++
	return d.rb, d.err
}

func targetingReadPayload() *briefs.GetCampaignTargetingPayload {
	return &briefs.GetCampaignTargetingPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"}
}

func opsCtx() context.Context { return ctxWithActor(&model.Actor{Username: "ops"}) }

func TestGetCampaignTargeting_ReturnsTheReadbackWithTheRowVersion(t *testing.T) {
	d := &targetingReaderDispatcher{rb: &model.CampaignTargetingReadback{
		PlatformCampaignID: "777", GeoTargets: []string{"urn:li:geo:1"}, LocationFacet: "locations",
		Include:          []map[string][]string{{"skills": {"urn:li:skill:17"}}},
		Exclude:          map[string][]string{"seniorities": {"urn:li:seniority:1"}},
		InterfaceLocales: []string{"urn:li:locale:en_US"}, CampaignLocale: "en_US",
		EmployerExclusions: []string{"urn:li:organization:208777"}, Editable: true,
	}}
	s, _ := budgetService(t, targetingCampaign(), d)
	s.SetMarketingOpsChecker(&fakeMarketingOps{allow: true})
	res, err := s.GetCampaignTargeting(opsCtx(), targetingReadPayload())
	if err != nil {
		t.Fatalf("GetCampaignTargeting: %v", err)
	}
	if res.Version != 3 || res.Etag == nil || *res.Etag != `"3"` || res.CampaignID != "c1" || res.PlatformCampaignID != "777" {
		t.Errorf("identity/version = %+v", res)
	}
	if res.LocationFacet == nil || *res.LocationFacet != "locations" || res.GeoTargets[0] != "urn:li:geo:1" || res.Targeting.Include[0]["skills"][0] != "urn:li:skill:17" ||
		res.Targeting.Exclude["seniorities"][0] != "urn:li:seniority:1" || res.InterfaceLocales[0] != "urn:li:locale:en_US" ||
		res.CampaignLocale == nil || *res.CampaignLocale != "en_US" || res.EmployerExclusions[0] != "urn:li:organization:208777" ||
		!res.Editable || res.NotEditableReason != nil {
		t.Errorf("readback = %+v", res)
	}
}

// Marketing-ops only on every row but a Reddit one: a LinkedIn row (and any unsupported platform's)
// is refused after the row loads and before the platform is read; a Reddit row is read without the
// check, as update-campaign-targeting applies none to reddit_targeting.
func TestGetCampaignTargeting_RequiresMarketingOps(t *testing.T) {
	forbidden := func(e error) bool { var f *briefs.ForbiddenError; return errors.As(e, &f) }
	googleRow := targetingCampaign()
	googleRow.Platform = model.ProviderGoogleAds
	metaRow := metaTargetingRow()
	for _, tc := range []struct {
		name    string
		row     *model.Campaign
		checker *fakeMarketingOps
		want    func(error) bool
	}{
		{"LinkedIn denied", targetingCampaign(), &fakeMarketingOps{}, forbidden},
		{"LinkedIn check failed", targetingCampaign(), &fakeMarketingOps{err: errors.New("nats down")}, func(e error) bool {
			var u *briefs.ConnServiceUnavailableError
			return errors.As(e, &u)
		}},
		{"unsupported platform denied", googleRow, &fakeMarketingOps{}, forbidden},
		{"Meta denied", metaRow, &fakeMarketingOps{}, forbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &targetingReaderDispatcher{rb: &model.CampaignTargetingReadback{}}
			s, _ := budgetService(t, tc.row, d)
			s.SetMarketingOpsChecker(tc.checker)
			if _, err := s.GetCampaignTargeting(opsCtx(), targetingReadPayload()); !tc.want(err) {
				t.Fatalf("err = %T %v", err, err)
			}
			if d.calls != 0 {
				t.Errorf("dispatcher called %d times, want 0", d.calls)
			}
		})
	}

	t.Run("Reddit read without the role", func(t *testing.T) {
		checker := &fakeMarketingOps{}
		d := &targetingReaderDispatcher{rb: &model.CampaignTargetingReadback{PlatformCampaignID: "t3_c", Editable: true, Reddit: &model.RedditTargetingReadback{}}}
		s, _ := budgetService(t, redditTargetingRow(), d)
		s.SetMarketingOpsChecker(checker)
		res, err := s.GetCampaignTargeting(opsCtx(), targetingReadPayload())
		if err != nil || res.RedditTargeting == nil || d.calls != 1 || len(checker.calls) != 0 {
			t.Fatalf("res = %+v, err = %v, reads = %d, role checks = %v", res, err, d.calls, checker.calls)
		}
	})
}

func TestGetCampaignTargeting_NotEditableCarriesTheReason(t *testing.T) {
	d := &targetingReaderDispatcher{rb: &model.CampaignTargetingReadback{LocationFacet: "locations", NotEditableReason: "adopted"}}
	s, _ := budgetService(t, targetingCampaign(), d)
	s.SetMarketingOpsChecker(&fakeMarketingOps{allow: true})
	res, err := s.GetCampaignTargeting(opsCtx(), targetingReadPayload())
	if err != nil {
		t.Fatal(err)
	}
	if res.Editable || res.NotEditableReason == nil || *res.NotEditableReason != "adopted" || res.Targeting.Include == nil || res.GeoTargets == nil {
		t.Errorf("readback = %+v", res)
	}
}

func TestGetCampaignTargeting_ErrorsMapToStatuses(t *testing.T) {
	var (
		bad      *briefs.BadRequestError
		conflict *briefs.ConflictError
		notFound *briefs.NotFoundError
		internal *briefs.InternalServerError
		unavail  *briefs.ConnServiceUnavailableError
	)
	for _, tc := range []struct {
		name   string
		err    error
		target any
	}{
		{"unreadable shape", fmt.Errorf("x: %w", domain.ErrTargetingUnreadable), &conflict},
		{"absent upstream", fmt.Errorf("x: %w", domain.ErrPlatformCampaignAbsent), &notFound},
		{"provenance", errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch), &conflict},
		{"identity", domain.ErrCampaignUpstreamIdentityMismatch, &conflict},
		{"no connection", domain.ErrNotFound, &notFound},
		{"system connection", errors.Join(domain.ErrSystemConnectionMissing, domain.ErrNotFound), &internal},
		{"decrypt", domain.ErrCredentialDecryptionFailed, &internal},
		{"read failed", errors.New("linkedin: 502"), &unavail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := budgetService(t, targetingCampaign(), &targetingReaderDispatcher{err: tc.err})
			s.SetMarketingOpsChecker(&fakeMarketingOps{allow: true})
			_, err := s.GetCampaignTargeting(opsCtx(), targetingReadPayload())
			if !errors.As(err, tc.target) {
				t.Errorf("err = %T %v", err, err)
			}
		})
	}
	// A platform without the capability is a 400, and an unprovisioned row a 409, without a read.
	s, _ := budgetService(t, budgetCampaign(), &targetingWriterDispatcher{})
	s.SetMarketingOpsChecker(&fakeMarketingOps{allow: true})
	if _, err := s.GetCampaignTargeting(opsCtx(), targetingReadPayload()); !errors.As(err, &bad) {
		t.Errorf("unsupported platform: err = %T %v", err, err)
	}
	row := targetingCampaign()
	row.PlatformCampaignID = ""
	d := &targetingReaderDispatcher{}
	s, _ = budgetService(t, row, d)
	s.SetMarketingOpsChecker(&fakeMarketingOps{allow: true})
	if _, err := s.GetCampaignTargeting(opsCtx(), targetingReadPayload()); !errors.As(err, &conflict) || d.calls != 0 {
		t.Errorf("unprovisioned: err = %T %v, calls = %d", err, err, d.calls)
	}
}

// A row the update would refuse for its own status is not editable, whatever the platform says.
func TestGetCampaignTargeting_RowStatusTheUpdateRefusesIsNotEditable(t *testing.T) {
	row := targetingCampaign()
	row.Status = model.CampaignStatusPending
	d := &targetingReaderDispatcher{rb: &model.CampaignTargetingReadback{LocationFacet: "locations", Editable: true}}
	s, _ := budgetService(t, row, d)
	s.SetMarketingOpsChecker(&fakeMarketingOps{allow: true})
	res, err := s.GetCampaignTargeting(opsCtx(), targetingReadPayload())
	if err != nil {
		t.Fatal(err)
	}
	if res.Editable || res.NotEditableReason == nil || !strings.Contains(*res.NotEditableReason, "provisioning") {
		t.Errorf("readback = %+v", res)
	}
}

type fakeTargetingRefusal struct{ reason string }

func (e *fakeTargetingRefusal) Error() string                   { return "dispatch: " + e.reason }
func (e *fakeTargetingRefusal) TargetingRejectedReason() string { return e.reason }

type fakeTargetingUnwritable struct{ reason string }

func (e *fakeTargetingUnwritable) Error() string                     { return "dispatch: " + e.reason }
func (e *fakeTargetingUnwritable) TargetingUnwritableReason() string { return e.reason }

func redditTargetingRow() *model.Campaign {
	row := targetingCampaign()
	row.Platform = model.ProviderRedditAds
	return row
}

// A Reddit readback (#912) answers reddit_targeting with each member's editable flag, and none of
// LinkedIn's members.
func TestGetCampaignTargeting_RedditReadback(t *testing.T) {
	d := &targetingReaderDispatcher{rb: &model.CampaignTargetingReadback{PlatformCampaignID: "t3_c", Editable: true, Reddit: &model.RedditTargetingReadback{
		Communities: []string{"kubernetes"}, Interests: []string{"technology_v3"}, Geolocations: []string{"US"},
		NotEditable: map[string]string{"excluded_geolocations": "gate"},
	}}}
	s, _ := budgetService(t, redditTargetingRow(), d)
	s.SetMarketingOpsChecker(&fakeMarketingOps{allow: true})
	res, err := s.GetCampaignTargeting(opsCtx(), targetingReadPayload())
	if err != nil {
		t.Fatal(err)
	}
	r := res.RedditTargeting
	if r == nil || res.Targeting != nil || res.GeoTargets != nil || res.LocationFacet != nil || !res.Editable || res.NotEditableReason != nil ||
		res.Version != 3 || res.Etag == nil || *res.Etag != `"3"` || res.PlatformCampaignID != "t3_c" {
		t.Fatalf("readback = %+v", res)
	}
	if r.Communities[0] != "kubernetes" || r.Interests[0] != "technology_v3" || r.ExcludedGeolocations == nil ||
		!r.CommunitiesEditable || !r.InterestsEditable || !r.GeolocationsEditable || r.ExcludedGeolocationsEditable ||
		r.NotEditableReasons["excluded_geolocations"] != "gate" {
		t.Errorf("reddit_targeting = %+v", r)
	}

	// A row the update refuses for its status makes every member not editable.
	row := redditTargetingRow()
	row.Status = model.CampaignStatusPending
	s, _ = budgetService(t, row, d)
	s.SetMarketingOpsChecker(&fakeMarketingOps{allow: true})
	res, err = s.GetCampaignTargeting(opsCtx(), targetingReadPayload())
	if err != nil {
		t.Fatal(err)
	}
	r = res.RedditTargeting
	if res.Editable || res.NotEditableReason == nil || !strings.Contains(*res.NotEditableReason, "provisioning") ||
		r.CommunitiesEditable || r.InterestsEditable || r.GeolocationsEditable || r.ExcludedGeolocationsEditable || len(r.NotEditableReasons) != 4 {
		t.Errorf("pending row: %+v / %+v", res, r)
	}
}

// Reddit's refusals keep their service-authored sentence: the gate is a 400, an adopted campaign
// a 409, and a failed read names Reddit.
func TestGetCampaignTargeting_RedditErrors(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		check func(error) bool
	}{
		{"gate off", &fakeTargetingRefusal{reason: "Reddit targeting updates are disabled"}, func(e error) bool {
			var b *briefs.BadRequestError
			return errors.As(e, &b) && strings.Contains(b.Message, "Reddit targeting updates are disabled")
		}},
		{"adopted", &fakeTargetingUnwritable{reason: "this campaign records no ad group"}, func(e error) bool {
			var c *briefs.ConflictError
			return errors.As(e, &c) && c.Message == "this campaign's targeting cannot be changed here: this campaign records no ad group"
		}},
		{"read failed", errors.New("reddit: 502"), func(e error) bool {
			var u *briefs.ConnServiceUnavailableError
			return errors.As(e, &u) && strings.Contains(u.Message, "from Reddit")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := budgetService(t, redditTargetingRow(), &targetingReaderDispatcher{err: tc.err})
			s.SetMarketingOpsChecker(&fakeMarketingOps{allow: true})
			if _, err := s.GetCampaignTargeting(opsCtx(), targetingReadPayload()); !tc.check(err) {
				t.Errorf("err = %T %v", err, err)
			}
		})
	}
}

func metaTargetingRow() *model.Campaign {
	row := targetingCampaign()
	row.Platform = model.ProviderMetaAds
	return row
}

// A Meta row (#1248) takes the row check too, and a failed read names Meta.
func TestGetCampaignTargeting_MetaRowCheckAndFailure(t *testing.T) {
	row := metaTargetingRow()
	row.Status = model.CampaignStatusPending
	s, _ := budgetService(t, row, &targetingReaderDispatcher{rb: &model.CampaignTargetingReadback{Editable: true, Meta: &model.MetaTargetingReadback{}}})
	s.SetMarketingOpsChecker(&fakeMarketingOps{allow: true})
	res, err := s.GetCampaignTargeting(opsCtx(), targetingReadPayload())
	if err != nil {
		t.Fatal(err)
	}
	if res.MetaTargeting == nil || res.Editable || res.NotEditableReason == nil || !strings.Contains(*res.NotEditableReason, "provisioning") {
		t.Errorf("pending row: %+v", res)
	}

	s, _ = budgetService(t, metaTargetingRow(), &targetingReaderDispatcher{err: errors.New("meta: 502")})
	s.SetMarketingOpsChecker(&fakeMarketingOps{allow: true})
	var unavailable *briefs.ConnServiceUnavailableError
	if _, err = s.GetCampaignTargeting(opsCtx(), targetingReadPayload()); !errors.As(err, &unavailable) || !strings.Contains(unavailable.Message, "from Meta") {
		t.Errorf("failed read: %T %v", err, err)
	}
}
