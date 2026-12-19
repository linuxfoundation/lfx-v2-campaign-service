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
	if res.LocationFacet != "locations" || res.GeoTargets[0] != "urn:li:geo:1" || res.Targeting.Include[0]["skills"][0] != "urn:li:skill:17" ||
		res.Targeting.Exclude["seniorities"][0] != "urn:li:seniority:1" || res.InterfaceLocales[0] != "urn:li:locale:en_US" ||
		res.CampaignLocale == nil || *res.CampaignLocale != "en_US" || res.EmployerExclusions[0] != "urn:li:organization:208777" ||
		!res.Editable || res.NotEditableReason != nil {
		t.Errorf("readback = %+v", res)
	}
}

// Marketing-ops only, on every call: refused before the row is loaded or LinkedIn read.
func TestGetCampaignTargeting_RequiresMarketingOps(t *testing.T) {
	for _, tc := range []struct {
		name    string
		checker *fakeMarketingOps
		want    func(error) bool
	}{
		{"denied", &fakeMarketingOps{}, func(e error) bool { var f *briefs.ForbiddenError; return errors.As(e, &f) }},
		{"check failed", &fakeMarketingOps{err: errors.New("nats down")}, func(e error) bool {
			var u *briefs.ConnServiceUnavailableError
			return errors.As(e, &u)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &targetingReaderDispatcher{rb: &model.CampaignTargetingReadback{}}
			s, _ := budgetService(t, targetingCampaign(), d)
			s.SetMarketingOpsChecker(tc.checker)
			if _, err := s.GetCampaignTargeting(opsCtx(), targetingReadPayload()); !tc.want(err) {
				t.Fatalf("err = %T %v", err, err)
			}
			if d.calls != 0 {
				t.Errorf("dispatcher called %d times, want 0", d.calls)
			}
		})
	}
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
