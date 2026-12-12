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
)

// abandonCampaignRepo records the AbandonCampaign call (#774) and answers with a fixed error.
type abandonCampaignRepo struct {
	fakeCampaignRepo
	err             error
	called          bool
	gotCampaign     string
	gotExpectedVers int64
	gotActor        *model.Actor
}

func (r *abandonCampaignRepo) AbandonCampaign(_ context.Context, _, _, id string, expectedVersion int64, by *model.Actor, _ domain.CampaignIndexPayloadFunc) error {
	r.called = true
	r.gotCampaign, r.gotExpectedVers, r.gotActor = id, expectedVersion, by
	return r.err
}

func newAbandonService(repoErr error, ops MarketingOpsChecker) (*BriefService, *abandonCampaignRepo) {
	camps := &abandonCampaignRepo{err: repoErr}
	jobs := newFakeJobRepo()
	s := NewBriefService(newFakeBriefRepo(), camps, jobs, NewOrchestrator(camps, jobs, nil))
	if ops != nil {
		s.SetMarketingOpsChecker(ops)
	}
	return s, camps
}

func abandonPayload() *briefs.AbandonCampaignPayload {
	im := "4"
	return &briefs.AbandonCampaignPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c2", IfMatch: &im}
}

// An ops caller's abandon reaches the repository with the If-Match version and the caller as
// the actor, so the audit trail names who gave the campaign up.
func TestBriefService_AbandonCampaign_ForwardsVersionAndActor(t *testing.T) {
	ops := &fakeMarketingOps{allow: true}
	s, camps := newAbandonService(nil, ops)
	if err := s.AbandonCampaign(ctxWithActor(testActor), abandonPayload()); err != nil {
		t.Fatalf("AbandonCampaign: %v", err)
	}
	if !camps.called || camps.gotCampaign != "c2" || camps.gotExpectedVers != 4 {
		t.Fatalf("repo got called=%v campaign=%q version=%d, want c2 at version 4", camps.called, camps.gotCampaign, camps.gotExpectedVers)
	}
	if camps.gotActor == nil || camps.gotActor.Username != "ada" {
		t.Errorf("actor = %+v, want the caller", camps.gotActor)
	}
	if len(ops.calls) != 1 || ops.calls[0] != "cncf|ada" {
		t.Errorf("ops checks = %v, want one for cncf|ada", ops.calls)
	}
}

// The role gate fails closed: a definite denial is 403, and no checker (or no answer) is 503.
// Neither reaches the repository.
func TestBriefService_AbandonCampaign_IsMarketingOpsOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		ops  MarketingOpsChecker
		want string
	}{
		{"denied", &fakeMarketingOps{allow: false}, "403"},
		{"check failed", &fakeMarketingOps{err: errors.New("nats down")}, "503"},
		{"no checker", nil, "503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, camps := newAbandonService(nil, tc.ops)
			err := s.AbandonCampaign(ctxWithActor(testActor), abandonPayload())
			var forbidden *briefs.ForbiddenError
			var unavailable *briefs.ConnServiceUnavailableError
			switch {
			case tc.want == "403" && !errors.As(err, &forbidden):
				t.Fatalf("got %T %v, want 403", err, err)
			case tc.want == "503" && !errors.As(err, &unavailable):
				t.Fatalf("got %T %v, want 503", err, err)
			}
			if camps.called {
				t.Error("a refused caller must not reach the repository")
			}
		})
	}
}

// A row the repository refuses (settled, or its create still running) is a 409 that says
// which rows can be abandoned and what to do instead, not a generic "already exists".
func TestBriefService_AbandonCampaign_ConflictSaysWhy(t *testing.T) {
	s, _ := newAbandonService(domain.ErrConflict, &fakeMarketingOps{allow: true})
	err := s.AbandonCampaign(ctxWithActor(testActor), abandonPayload())
	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("got %T %v, want 409", err, err)
	}
	for _, want := range []string{"left unresolved", "delete-campaign", "still running"} {
		if !strings.Contains(conflict.Message, want) {
			t.Errorf("409 message %q does not mention %q", conflict.Message, want)
		}
	}
}

// If-Match is required and checked before the role, as on delete-campaign.
func TestBriefService_AbandonCampaign_RequiresIfMatch(t *testing.T) {
	ops := &fakeMarketingOps{allow: true}
	s, camps := newAbandonService(nil, ops)
	p := abandonPayload()
	p.IfMatch = nil
	err := s.AbandonCampaign(ctxWithActor(testActor), p)
	var required *briefs.PreconditionRequiredError
	if !errors.As(err, &required) {
		t.Fatalf("got %T %v, want 428", err, err)
	}
	if camps.called || len(ops.calls) != 0 {
		t.Error("a request without If-Match must stop before the role check and the repository")
	}
}
