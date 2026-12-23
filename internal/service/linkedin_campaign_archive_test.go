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

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// cs#1040: archive a LinkedIn campaign — the flag, the record on the row, and the answers.

type liArchiveDispatcher struct {
	res     *model.LinkedInCampaignArchiveResult
	err     error
	reached int
	// sends: the reads decided to write, so beforeWrite runs before res/err is returned.
	sends bool
	wrote int
}

func (d *liArchiveDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *liArchiveDispatcher) ArchiveLinkedInCampaign(ctx context.Context, _ string, _ model.Provider, _ *model.Campaign, beforeWrite MetaAdSetBeforeWrite) (*model.LinkedInCampaignArchiveResult, error) {
	d.reached++
	if d.sends && beforeWrite != nil {
		if err := beforeWrite(ctx); err != nil {
			return nil, fmt.Errorf("nothing was sent: %w", err)
		}
		d.wrote++
	}
	return d.res, d.err
}

func liArchivePayload() *briefs.ArchiveLinkedinCampaignPayload {
	v := "3"
	return &briefs.ArchiveLinkedinCampaignPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &v}
}

func liArchiveAt(t *testing.T) {
	t.Helper()
	prev := archiveNow
	archiveNow = func() time.Time { return time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { archiveNow = prev })
}

func TestArchiveLinkedinCampaign_FlagOffIs400BeforeAnything(t *testing.T) {
	for _, v := range []string{"", "TRUE", "1"} {
		t.Setenv(constants.EnvLinkedInAdsCampaignArchiveEnabled, v)
		d := &liArchiveDispatcher{}
		s, repo := adSetService(liCreativeRow(), model.ProviderLinkedInAds, d)
		_, err := s.ArchiveLinkedinCampaign(context.Background(), liArchivePayload())
		if !isStatus(err, 400) || !strings.Contains(errMessage(err), "LINKEDIN_ADS_CAMPAIGN_ARCHIVE_ENABLED") {
			t.Fatalf("flag %q: %T %q", v, err, errMessage(err))
		}
		if d.reached != 0 || repo.replaces != 0 || repo.claims != 0 {
			t.Fatalf("flag %q: reached %d, writes %d, claims %d", v, d.reached, repo.replaces, repo.claims)
		}
	}
}

func TestArchiveLinkedinCampaign_Record(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsCampaignArchiveEnabled, "true")
	recorded := func(t *testing.T) *model.Campaign {
		c := liCreativeRow()
		res, err := model.WithLinkedInArchivedAt(c.Result, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
		if err != nil {
			t.Fatal(err)
		}
		c.Result = res
		return c
	}
	for _, tc := range []struct {
		name       string
		row        func(*testing.T) *model.Campaign
		res        *model.LinkedInCampaignArchiveResult
		sends      bool
		wantWrites int
		wantAt     string
		wantEtag   string
	}{
		{name: "applied is recorded", row: func(*testing.T) *model.Campaign { return liCreativeRow() },
			res: &model.LinkedInCampaignArchiveResult{PreviousStatus: "PAUSED", Outcome: model.MetaAdSetApplied}, sends: true,
			wantWrites: 1, wantAt: "2026-12-23T10:00:00Z", wantEtag: `"4"`},
		{name: "already archived, not recorded yet, is recorded", row: func(*testing.T) *model.Campaign { return liCreativeRow() },
			res:        &model.LinkedInCampaignArchiveResult{PreviousStatus: "ARCHIVED", Outcome: model.MetaAdSetAlreadyInState},
			wantWrites: 1, wantAt: "2026-12-23T10:00:00Z", wantEtag: `"4"`},
		{name: "already archived and recorded writes nothing", row: recorded,
			res:    &model.LinkedInCampaignArchiveResult{PreviousStatus: "ARCHIVED", Outcome: model.MetaAdSetAlreadyInState},
			wantAt: "2026-12-01T00:00:00Z", wantEtag: `"3"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			liArchiveAt(t)
			s, repo := adSetService(tc.row(t), model.ProviderLinkedInAds, &liArchiveDispatcher{res: tc.res, sends: tc.sends})
			out, err := s.ArchiveLinkedinCampaign(context.Background(), liArchivePayload())
			if err != nil {
				t.Fatalf("ArchiveLinkedinCampaign: %v", err)
			}
			if repo.replaces != tc.wantWrites {
				t.Fatalf("row writes = %d, want %d", repo.replaces, tc.wantWrites)
			}
			if out.Outcome != tc.res.Outcome || out.ArchivedAt != tc.wantAt || out.Etag == nil || *out.Etag != tc.wantEtag {
				t.Fatalf("result = %+v (etag %v)", out, out.Etag)
			}
			repo.dataMu.Lock()
			got := model.LinkedInArchivedAt(repo.got.Result)
			status := repo.got.Status
			repo.dataMu.Unlock()
			if got != tc.wantAt || status != model.CampaignStatusCreated {
				t.Fatalf("row records %q with status %q, want %q and the status unchanged", got, status, tc.wantAt)
			}
		})
	}
}

func TestArchiveLinkedinCampaign_Answers(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsCampaignArchiveEnabled, "true")
	for name, tc := range map[string]struct {
		err      error
		code     int
		want     string
		cooldown int
		// sends: the error comes after the write (beforeWrite ran); otherwise it is a refusal the
		// reads decided, and the row is never touched.
		sends bool
	}{
		"active":          {err: domain.ErrLinkedInArchiveActive, code: 409, want: "pause it first"},
		"unwritable":      {err: domain.ErrLinkedInArchiveUnwritable, code: 409, want: "cannot be archived here"},
		"refused":         {err: domain.ErrLinkedInArchiveRefused, code: 409, want: "LinkedIn refused", sends: true},
		"absent":          {err: domain.ErrPlatformCampaignAbsent, code: 409, want: "no such campaign"},
		"unconfirmed":     {err: adSetUnconfirmedErr{msg: "linkedin 502"}, code: 503, want: "UNCONFIRMED", cooldown: 1, sends: true},
		"upstream":        {err: context.DeadlineExceeded, code: 503, want: "nothing was changed"},
		"connection":      {err: errors.Join(domain.ErrNotFound, domain.ErrConnectionAbsent), code: 404, want: "before archiving"},
		"bad stored id":   {err: domain.ErrStoredPlatformIDInvalid, code: 409, want: "cannot be archived from here"},
		"not provisioned": {err: ErrCampaignNotProvisioned, code: 409, want: "nothing to archive"},
	} {
		t.Run(name, func(t *testing.T) {
			s, repo := adSetService(liCreativeRow(), model.ProviderLinkedInAds, &liArchiveDispatcher{err: tc.err, sends: tc.sends})
			_, err := s.ArchiveLinkedinCampaign(context.Background(), liArchivePayload())
			if !isStatus(err, tc.code) || !strings.Contains(errMessage(err), tc.want) {
				t.Fatalf("%T %q, want %d containing %q", err, errMessage(err), tc.code, tc.want)
			}
			// The record is written just before the write; it stays when the archive MAY have
			// applied (unconfirmed) and is withdrawn when LinkedIn definitely refused. A refusal
			// the reads decided never touches the row, so the caller's ETag stays valid.
			repo.dataMu.Lock()
			recorded := model.LinkedInArchivedAt(repo.got.Result) != ""
			version := repo.got.Version
			repo.dataMu.Unlock()
			if repo.cooldowns != tc.cooldown || recorded != (tc.cooldown == 1) {
				t.Fatalf("cooldowns %d (want %d), record kept %v (want %v)", repo.cooldowns, tc.cooldown, recorded, tc.cooldown == 1)
			}
			wantWrites := 0
			if tc.sends {
				wantWrites = 1
				if tc.cooldown == 0 {
					wantWrites = 2 // record, then withdraw
				}
			}
			if repo.replaces != wantWrites || (!tc.sends && version != 3) {
				t.Fatalf("row writes = %d (want %d), version %d", repo.replaces, wantWrites, version)
			}
		})
	}
}

// The record is written BEFORE LinkedIn is: when that write fails, LinkedIn is never reached.
func TestArchiveLinkedinCampaign_RecordWriteFailureSendsNothing(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsCampaignArchiveEnabled, "true")
	for name, tc := range map[string]struct {
		err  error
		code int
	}{
		"modified meanwhile": {err: domain.ErrPreconditionFailed, code: 409},
		"store failure":      {err: errors.New("db down"), code: 503},
	} {
		t.Run(name, func(t *testing.T) {
			liArchiveAt(t)
			d := &liArchiveDispatcher{res: &model.LinkedInCampaignArchiveResult{PreviousStatus: "PAUSED", Outcome: model.MetaAdSetApplied}, sends: true}
			s, repo := adSetService(liCreativeRow(), model.ProviderLinkedInAds, d)
			repo.replaceErrs = []error{tc.err}
			_, err := s.ArchiveLinkedinCampaign(context.Background(), liArchivePayload())
			if !isStatus(err, tc.code) || !strings.Contains(errMessage(err), "nothing was changed on LinkedIn") && !strings.Contains(errMessage(err), "LinkedIn was not written") {
				t.Fatalf("%T %q, want %d saying LinkedIn was not written", err, errMessage(err), tc.code)
			}
			if d.wrote != 0 {
				t.Fatal("LinkedIn was written after the record failed")
			}
		})
	}
}

// The record exists while LinkedIn is written: the dispatcher sees the row that carries it.
func TestArchiveLinkedinCampaign_RecordsBeforeTheWrite(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsCampaignArchiveEnabled, "true")
	liArchiveAt(t)
	d := &recordSeeingArchiver{}
	s, repo := adSetService(liCreativeRow(), model.ProviderLinkedInAds, d)
	d.stored = func() string {
		repo.dataMu.Lock()
		defer repo.dataMu.Unlock()
		return model.LinkedInArchivedAt(repo.got.Result)
	}
	if _, err := s.ArchiveLinkedinCampaign(context.Background(), liArchivePayload()); err != nil {
		t.Fatal(err)
	}
	if d.sawRecord != "" || d.atWrite != "2026-12-23T10:00:00Z" {
		t.Fatalf("record at the reads %q, at the write %q; want none, then written before the write", d.sawRecord, d.atWrite)
	}
}

// A fresh archive still checks the row afterwards: the claim may have lapsed during the LinkedIn
// call, and a 200 must not carry an ETag for a row that changed.
func TestArchiveLinkedinCampaign_FreshArchiveIsVerified(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsCampaignArchiveEnabled, "true")
	liArchiveAt(t)
	d := &liArchiveDispatcher{res: &model.LinkedInCampaignArchiveResult{PreviousStatus: "PAUSED", Outcome: model.MetaAdSetApplied}, sends: true}
	s, repo := adSetService(liCreativeRow(), model.ProviderLinkedInAds, d)
	repo.verifyErr = domain.ErrPreconditionFailed
	_, err := s.ArchiveLinkedinCampaign(context.Background(), liArchivePayload())
	if !isStatus(err, 409) || !strings.Contains(errMessage(err), "modified meanwhile") {
		t.Fatalf("%T %q, want 409 saying the row was modified", err, errMessage(err))
	}
}

type recordSeeingArchiver struct {
	stored    func() string
	sawRecord string
	atWrite   string
}

func (d *recordSeeingArchiver) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *recordSeeingArchiver) ArchiveLinkedInCampaign(ctx context.Context, _ string, _ model.Provider, c *model.Campaign, beforeWrite MetaAdSetBeforeWrite) (*model.LinkedInCampaignArchiveResult, error) {
	d.sawRecord = model.LinkedInArchivedAt(c.Result)
	if beforeWrite != nil {
		if err := beforeWrite(ctx); err != nil {
			return nil, err
		}
	}
	d.atWrite = d.stored()
	return &model.LinkedInCampaignArchiveResult{PreviousStatus: "PAUSED", Outcome: model.MetaAdSetApplied}, nil
}

// ALREADY_IN_STATE on a row that records the archive writes nothing but verifies the claim: a row
// modified meanwhile is 409, a failed check is 503, never the other's message.
func TestArchiveLinkedinCampaign_VerifyFailureIsClassified(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsCampaignArchiveEnabled, "true")
	for name, tc := range map[string]struct {
		err  error
		code int
		want string
	}{
		"modified meanwhile": {err: domain.ErrPreconditionFailed, code: 409, want: "modified meanwhile"},
		"store failure":      {err: errors.New("db down"), code: 503, want: "verifying the campaign failed"},
	} {
		t.Run(name, func(t *testing.T) {
			row := liCreativeRow()
			res, err := model.WithLinkedInArchivedAt(row.Result, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
			if err != nil {
				t.Fatal(err)
			}
			row.Result = res
			s, repo := adSetService(row, model.ProviderLinkedInAds,
				&liArchiveDispatcher{res: &model.LinkedInCampaignArchiveResult{PreviousStatus: "ARCHIVED", Outcome: model.MetaAdSetAlreadyInState}})
			repo.verifyErr = tc.err
			_, err = s.ArchiveLinkedinCampaign(context.Background(), liArchivePayload())
			if !isStatus(err, tc.code) || !strings.Contains(errMessage(err), tc.want) {
				t.Fatalf("%T %q, want %d containing %q", err, errMessage(err), tc.code, tc.want)
			}
		})
	}
}

// The handler's own guards answer before the claim, and LinkedIn is never reached.
func TestArchiveLinkedinCampaign_GuardsBeforeTheClaim(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsCampaignArchiveEnabled, "true")
	for name, tc := range map[string]struct {
		row      func(*model.Campaign)
		ifMatch  *string
		platform model.Provider
		code     int
	}{
		"missing If-Match":   {ifMatch: new(string), code: 428},
		"stale If-Match":     {ifMatch: func() *string { v := "2"; return &v }(), code: 412},
		"not linkedin":       {row: func(c *model.Campaign) { c.Platform = model.ProviderMetaAds }, platform: model.ProviderMetaAds, code: 400},
		"still provisioning": {row: func(c *model.Campaign) { c.Status = model.CampaignStatusPending }, code: 409},
		"no platform id":     {row: func(c *model.Campaign) { c.PlatformCampaignID = "" }, code: 409},
	} {
		t.Run(name, func(t *testing.T) {
			row := liCreativeRow()
			if tc.row != nil {
				tc.row(row)
			}
			platform := tc.platform
			if platform == "" {
				platform = model.ProviderLinkedInAds
			}
			var d PlatformDispatcher = &liArchiveDispatcher{}
			if platform != model.ProviderLinkedInAds {
				d = &liCreativeDispatcher{}
			}
			s, repo := adSetService(row, platform, d)
			p := liArchivePayload()
			if tc.ifMatch != nil {
				p.IfMatch = tc.ifMatch
				if *tc.ifMatch == "" {
					p.IfMatch = nil
				}
			}
			_, err := s.ArchiveLinkedinCampaign(context.Background(), p)
			if !isStatus(err, tc.code) {
				t.Fatalf("%T %q, want %d", err, errMessage(err), tc.code)
			}
			if a, ok := d.(*liArchiveDispatcher); ok && a.reached != 0 {
				t.Fatal("the dispatcher was reached")
			}
			if repo.claims != 0 || repo.replaces != 0 {
				t.Fatalf("claims %d, writes %d; want none", repo.claims, repo.replaces)
			}
		})
	}
}
