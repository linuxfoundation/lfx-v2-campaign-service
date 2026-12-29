// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

type leadTestDispatcher struct {
	adToggleDispatcher
	err   error
	calls int
	r     meta.LeadRange
}

func (d *leadTestDispatcher) ReadMetaLeads(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, r meta.LeadRange) ([]model.MetaLead, error) {
	d.calls++
	d.r = r
	if d.err != nil {
		return nil, d.err
	}
	return []model.MetaLead{{ID: "1", CreatedAt: time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC), AdID: "901",
		Answers: []model.MetaLeadAnswer{{Name: "email", Values: []string{"person@example.com"}}}}}, nil
}

func leadService(d PlatformDispatcher, ops MarketingOpsChecker) *BriefService {
	repo := &adSetRepo{toggleCampaignRepo: &toggleCampaignRepo{got: recordedMetaRow()}}
	jobs := newFakeJobRepo()
	s := NewBriefService(newFakeBriefRepo(), repo, jobs, NewOrchestrator(repo, jobs, map[model.Provider]PlatformDispatcher{model.ProviderMetaAds: d}))
	s.SetMarketingOpsChecker(ops)
	s.SetPlatformActionRepo(&fakePlatformActions{})
	return s
}

func leadPayload(from, before string) *briefs.ListMetaLeadsPayload {
	return &briefs.ListMetaLeadsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", CreatedFrom: optionalString(from), CreatedBefore: optionalString(before)}
}

func TestListMetaLeads(t *testing.T) {
	t.Setenv(constants.EnvMetaLeadsEnabled, "true")
	d := &leadTestDispatcher{}
	out, err := leadService(d, &fakeMarketingOps{allow: true}).ListMetaLeads(ctxWithActor(testActor), leadPayload("2026-12-01T00:00:00+01:00", ""))
	if err != nil || out.CacheControl != "no-store" || len(out.Leads) != 1 {
		t.Fatalf("leads = %+v, %v", out, err)
	}
	l := out.Leads[0]
	if l.CreatedAt != "2026-12-02T10:00:00Z" || l.FormID != nil || l.Consents == nil || l.Answers[0].Values[0] != "person@example.com" {
		t.Errorf("lead = %+v", l)
	}
	if !d.r.From.Equal(time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC)) || !d.r.To.IsZero() {
		t.Errorf("range = %+v", d.r)
	}
}

// Nothing is read for a caller, a deployment or a range that is refused.
func TestListMetaLeads_RefusedBeforeAnyRead(t *testing.T) {
	ops := &fakeMarketingOps{allow: true}
	for name, tc := range map[string]struct {
		flag         string
		ops          MarketingOpsChecker
		from, before string
		code         int
	}{
		"flag unset":     {"", ops, "", "", 400},
		"flag not exact": {"TRUE", ops, "", "", 400},
		"not ops":        {"true", &fakeMarketingOps{}, "", "", 403},
		"check failed":   {"true", &fakeMarketingOps{err: errors.New("nats")}, "", "", 503},
		"no checker":     {"true", nil, "", "", 503},
		"bad time":       {"true", ops, "yesterday", "", 400},
		"empty range":    {"true", ops, "2026-12-02T00:00:00Z", "2026-12-02T00:00:00Z", 400},
	} {
		t.Setenv(constants.EnvMetaLeadsEnabled, tc.flag)
		d := &leadTestDispatcher{}
		out, err := leadService(d, tc.ops).ListMetaLeads(ctxWithActor(testActor), leadPayload(tc.from, tc.before))
		var forbidden *briefs.ForbiddenError
		if out != nil || d.calls != 0 || (tc.code == 403 && !errors.As(err, &forbidden)) || (tc.code != 403 && !isStatus(err, tc.code)) {
			t.Errorf("%s: %+v, %v, %d reads, want %d", name, out, err, d.calls, tc.code)
		}
	}
}

// Every read records who asked before Meta is called, then how it ended. A read that cannot be recorded is not made.
func TestListMetaLeads_RecordsWhoRead(t *testing.T) {
	t.Setenv(constants.EnvMetaLeadsEnabled, "true")
	want := []model.PlatformAction{{ProjectID: "cncf", CampaignID: "c1", Platform: model.ProviderMetaAds, Action: opReadMetaLeads, ActorUsername: testActor.Username}}
	for outcome, readErr := range map[string]error{"done": nil, "failed": errors.New("x")} {
		d := &leadTestDispatcher{err: readErr}
		s := leadService(d, &fakeMarketingOps{allow: true})
		f := &fakePlatformActions{onBegin: func() {
			if d.calls != 0 {
				t.Error("Meta was called before the read was recorded")
			}
		}}
		s.SetPlatformActionRepo(f)
		if _, err := s.ListMetaLeads(ctxWithActor(testActor), leadPayload("", "")); (err == nil) != (readErr == nil) {
			t.Errorf("%s: %v", outcome, err)
		}
		if !reflect.DeepEqual(f.begun, want) || !reflect.DeepEqual(f.finished, []string{"row-1 " + outcome + ` "" <nil>`}) {
			t.Errorf("%s: begun %+v, finished %v", outcome, f.begun, f.finished)
		}
	}
	d := &leadTestDispatcher{}
	s := leadService(d, &fakeMarketingOps{allow: true})
	s.SetPlatformActionRepo(&fakePlatformActions{beginErr: errors.New("x")})
	if out, err := s.ListMetaLeads(ctxWithActor(testActor), leadPayload("", "")); out != nil || !isStatus(err, 503) || d.calls != 0 {
		t.Errorf("unrecorded: %+v, %v, %d calls", out, err, d.calls)
	}
}

func TestListMetaLeads_Errors(t *testing.T) {
	t.Setenv(constants.EnvMetaLeadsEnabled, "true")
	for _, tc := range []struct {
		err  error
		code int
		want string
	}{
		{meta.ErrTooManyLeads, 409, "shorter range"},
		{meta.ErrTooManyLeadAds, 409, "more ads"},
		{meta.ErrTooManyLeadRows, 409, "download its leads in Meta"},
		{domain.ErrCampaignUpstreamIdentityMismatch, 409, "an ad of this campaign"},
		{errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch), 409, "does not record"},
		{domain.ErrStoredPlatformIDInvalid, 409, "stored Meta id"},
		{fmt.Errorf("read: %w", context.DeadlineExceeded), 503, "too long"},
		{domain.ErrCampaignAccountMismatch, 409, "different ad account"},
		{domain.ErrConnectionAbsent, 404, "reading its leads"},
		{errors.New("graph said person@example.com"), 503, "leads_retrieval"},
	} {
		_, err := leadService(&leadTestDispatcher{err: tc.err}, &fakeMarketingOps{allow: true}).ListMetaLeads(ctxWithActor(testActor), leadPayload("", ""))
		if !isStatus(err, tc.code) || !strings.Contains(errMessage(err), tc.want) || strings.Contains(errMessage(err), "person@") || strings.Contains(errMessage(err), "ad set") {
			t.Errorf("%v: %v (%s)", tc.err, err, errMessage(err))
		}
	}
	_, err := leadService(&adToggleDispatcher{}, &fakeMarketingOps{allow: true}).ListMetaLeads(ctxWithActor(testActor), leadPayload("", ""))
	if !isStatus(err, 400) {
		t.Errorf("a platform without leads: %v", err)
	}
}
