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

// cs#900: the Reddit per-entity levers' service half — the flag, and when the record is set,
// kept, withdrawn and cleared (the Meta levers' rules).

type redditEntityDispatcher struct {
	toggleErr error
	toggle    *model.RedditEntityStatusResult
	reached   int
	gotKind   string
	gotID     string
	sends     bool
	hookCalls int
}

func (d *redditEntityDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *redditEntityDispatcher) ToggleRedditEntityStatus(ctx context.Context, _ string, _ model.Provider, _ *model.Campaign, kind, id, _ string, beforeWrite MetaAdSetBeforeWrite) (*model.RedditEntityStatusResult, error) {
	d.reached++
	d.gotKind, d.gotID = kind, id
	if d.sends && beforeWrite != nil {
		d.hookCalls++
		if err := beforeWrite(ctx); err != nil {
			return nil, fmt.Errorf("nothing was sent: %w", err)
		}
	}
	return d.toggle, d.toggleErr
}

func redditEntityRow() *model.Campaign {
	return &model.Campaign{ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
		PlatformCampaignID: "t3_c", Status: model.CampaignStatusCreated, Version: 3,
		Result: json.RawMessage(`{"accountId":"t2_acct","campaignId":"t3_c","adGroups":[{"id":"ag1","adIds":["ad1"]}]}`)}
}

func redditHeldRow(t *testing.T, kind, id string) *model.Campaign {
	t.Helper()
	c := redditEntityRow()
	res, err := model.WithRedditUserPausedEntity(c.Result, kind, id, true)
	if err != nil {
		t.Fatal(err)
	}
	c.Result = res
	return c
}

func redditHeld(repo *adSetRepo, kind, id string) bool {
	repo.dataMu.Lock()
	defer repo.dataMu.Unlock()
	return model.RedditEntityHeldPaused(repo.got.Result, kind, id)
}

func redditAdGroupPayload(status string) *briefs.ToggleRedditAdGroupStatusPayload {
	v := "3"
	return &briefs.ToggleRedditAdGroupStatusPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", AdGroupID: "ag1", Status: status, IfMatch: &v}
}

func redditAdPayload(status string) *briefs.ToggleRedditAdStatusPayload {
	v := "3"
	return &briefs.ToggleRedditAdStatusPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", AdID: "ad1", Status: status, IfMatch: &v}
}

func TestToggleRedditEntityStatus_FlagOffIs400BeforeAnything(t *testing.T) {
	for _, v := range []string{"", "TRUE", "1"} {
		t.Setenv(constants.EnvRedditEntityStatusEnabled, v)
		d := &redditEntityDispatcher{}
		s, repo := adSetService(redditEntityRow(), model.ProviderRedditAds, d)
		_, err := s.ToggleRedditAdGroupStatus(context.Background(), redditAdGroupPayload("PAUSED"))
		_, err2 := s.ToggleRedditAdStatus(context.Background(), redditAdPayload("PAUSED"))
		for _, e := range []error{err, err2} {
			if !isStatus(e, 400) || !strings.Contains(errMessage(e), "REDDIT_ENTITY_STATUS_ENABLED") {
				t.Fatalf("flag %q: %T %q", v, e, errMessage(e))
			}
		}
		if d.reached != 0 || repo.replaces != 0 {
			t.Fatalf("flag %q: reached %d, writes %d", v, d.reached, repo.replaces)
		}
	}
}

func TestToggleRedditEntityStatus_Record(t *testing.T) {
	applied := &model.RedditEntityStatusResult{ID: "ag1", PreviousStatus: "ACTIVE", Outcome: model.MetaAdSetApplied}
	cases := []struct {
		name       string
		row        func(t *testing.T) *model.Campaign
		status     string
		d          *redditEntityDispatcher
		wantCode   int
		wantMsg    string
		wantHeld   bool
		wantWrites int
		wantEtag   string
		wantCool   int
	}{
		{name: "pause is recorded before the write", row: func(*testing.T) *model.Campaign { return redditEntityRow() }, status: "PAUSED",
			d: &redditEntityDispatcher{sends: true, toggle: applied}, wantHeld: true, wantWrites: 1, wantEtag: `"4"`},
		{name: "already paused is still recorded", row: func(*testing.T) *model.Campaign { return redditEntityRow() }, status: "PAUSED",
			d:        &redditEntityDispatcher{toggle: &model.RedditEntityStatusResult{ID: "ag1", PreviousStatus: "PAUSED", Outcome: model.MetaAdSetAlreadyInState}},
			wantHeld: true, wantWrites: 1, wantEtag: `"4"`},
		{name: "confirmed resume clears the record", row: func(t *testing.T) *model.Campaign { return redditHeldRow(t, model.RedditEntityAdGroup, "ag1") }, status: "ACTIVE",
			d: &redditEntityDispatcher{sends: true, toggle: applied}, wantWrites: 1, wantEtag: `"4"`},
		{name: "resume of an entity not on record writes no record", row: func(*testing.T) *model.Campaign { return redditEntityRow() }, status: "ACTIVE",
			d: &redditEntityDispatcher{sends: true, toggle: applied}, wantEtag: `"3"`},
		{name: "unconfirmed pause stays on record", row: func(*testing.T) *model.Campaign { return redditEntityRow() }, status: "PAUSED",
			d:        &redditEntityDispatcher{sends: true, toggleErr: adSetUnconfirmedErr{msg: "reddit 502"}},
			wantCode: 503, wantMsg: "the ad group status change is unconfirmed — it may or may not have been applied on Reddit; read the campaign for a fresh ETag and repeat this call: its 200 reports deliberately_paused (a call already in the requested state sends nothing); or read list-reddit-campaign-entities, which reports deliberately_paused with an ETag",
			wantHeld: true, wantWrites: 1, wantCool: 1},
		{name: "unconfirmed resume keeps the record", row: func(t *testing.T) *model.Campaign { return redditHeldRow(t, model.RedditEntityAdGroup, "ag1") }, status: "ACTIVE",
			d:        &redditEntityDispatcher{sends: true, toggleErr: adSetUnconfirmedErr{msg: "reddit 502"}},
			wantCode: 503, wantHeld: true, wantCool: 1},
		{name: "definitely refused pause withdraws the record", row: func(*testing.T) *model.Campaign { return redditEntityRow() }, status: "PAUSED",
			d:        &redditEntityDispatcher{sends: true, toggleErr: errors.New("reddit refused")},
			wantCode: 503, wantMsg: "the ad group's status could not be changed; nothing was changed on Reddit", wantWrites: 2},
		{name: "an id not recorded is 409", row: func(*testing.T) *model.Campaign { return redditEntityRow() }, status: "PAUSED",
			d:        &redditEntityDispatcher{sends: true, toggleErr: fmt.Errorf("x: %w", domain.ErrRedditEntityNotRecorded)},
			wantCode: 409, wantWrites: 2},
		{name: "held active elsewhere is 409", row: func(*testing.T) *model.Campaign { return redditEntityRow() }, status: "ACTIVE",
			d:        &redditEntityDispatcher{toggleErr: fmt.Errorf("x: %w", domain.ErrRedditEntityNotInCampaign)},
			wantCode: 409},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditEntityStatusEnabled, "true")
			s, repo := adSetService(tc.row(t), model.ProviderRedditAds, tc.d)
			res, err := s.ToggleRedditAdGroupStatus(context.Background(), redditAdGroupPayload(tc.status))
			if tc.wantCode != 0 {
				if !isStatus(err, tc.wantCode) || (tc.wantMsg != "" && errMessage(err) != tc.wantMsg) {
					t.Fatalf("err = %T %q", err, errMessage(err))
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if res.Entity != model.RedditEntityAdGroup || res.EntityID != "ag1" || res.DeliberatelyPaused != tc.wantHeld || *res.Etag != tc.wantEtag {
					t.Fatalf("got %+v (etag %v)", res, *res.Etag)
				}
			}
			if redditHeld(repo, model.RedditEntityAdGroup, "ag1") != tc.wantHeld || repo.replaces != tc.wantWrites || repo.cooldowns != tc.wantCool {
				t.Fatalf("held %v, writes %d, cooldowns %d", redditHeld(repo, model.RedditEntityAdGroup, "ag1"), repo.replaces, repo.cooldowns)
			}
		})
	}
}

func TestToggleRedditAdStatus_RecordsTheAd(t *testing.T) {
	t.Setenv(constants.EnvRedditEntityStatusEnabled, "true")
	d := &redditEntityDispatcher{sends: true, toggle: &model.RedditEntityStatusResult{ID: "ad1", PreviousStatus: "ACTIVE", Outcome: model.MetaAdSetApplied}}
	s, repo := adSetService(redditEntityRow(), model.ProviderRedditAds, d)
	res, err := s.ToggleRedditAdStatus(context.Background(), redditAdPayload("PAUSED"))
	if err != nil || res.Entity != model.RedditEntityAd || !res.DeliberatelyPaused {
		t.Fatalf("got %+v, %v", res, err)
	}
	if d.gotKind != model.RedditEntityAd || d.gotID != "ad1" || !redditHeld(repo, model.RedditEntityAd, "ad1") || redditHeld(repo, model.RedditEntityAdGroup, "ad1") {
		t.Fatalf("kind %q id %q, result %s", d.gotKind, d.gotID, repo.got.Result)
	}
}

func TestToggleRedditEntityStatus_OtherPlatformsAre400(t *testing.T) {
	t.Setenv(constants.EnvRedditEntityStatusEnabled, "true")
	d := &adToggleDispatcher{}
	s, _ := adSetService(recordedMetaRow(), model.ProviderMetaAds, d)
	_, err := s.ToggleRedditAdGroupStatus(context.Background(), redditAdGroupPayload("PAUSED"))
	if !isStatus(err, 400) || d.reached != 0 {
		t.Fatalf("err = %T %q, reached %d", err, errMessage(err), d.reached)
	}
}

// Reddit's levers keep the repeat-the-call advice on purpose even though list-reddit-campaign-entities
// (cs#911) now reports deliberately_paused: every variant names the campaign re-read and the repeated
// call, names the list read as the alternative, and never says "read the <many>" (cs#900).
func TestRedditLeverAdvice_NamesNoListRead(t *testing.T) {
	for _, n := range []metaLeverNoun{redditAdGroupLever, redditAdLeverNoun} {
		msgs := []string{
			n.recordAdvice("paused"), n.recordAdvice("resumed"),
			errMessage(n.errClaimLost()), errMessage(n.errUnconfirmed()),
			errMessage(pauseRecordErr(n, errMetaAdSetRecordUnknown, true, "paused")),
		}
		for _, m := range msgs {
			if strings.Contains(m, "read the "+n.many) || !strings.Contains(m, repeatCallAdvice) || !strings.Contains(m, "list-reddit-campaign-entities") || strings.Contains(m, "Meta") {
				t.Errorf("%s advice %q", n.one, m)
			}
		}
	}
}
