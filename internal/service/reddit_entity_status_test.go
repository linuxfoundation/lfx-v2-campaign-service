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
	// reported, when set, is the configured_status the fake's pre-write read sees: an expected
	// status that differs is refused before the hook, as the Reddit dispatcher does (#910).
	reported    string
	gotExpected string
}

func (d *redditEntityDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *redditEntityDispatcher) ToggleRedditEntityStatus(ctx context.Context, _ string, _ model.Provider, _ *model.Campaign, kind, id, _, expected string, beforeWrite MetaAdSetBeforeWrite) (*model.RedditEntityStatusResult, error) {
	d.reached++
	d.gotKind, d.gotID, d.gotExpected = kind, id, expected
	if d.reported != "" && expected != "" && expected != d.reported {
		return nil, fmt.Errorf("nothing was sent: %w", domain.ErrRedditEntityStatusChanged)
	}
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

// #910: expected_status is a precondition the toggler checks against its pre-write read, BEFORE
// the deliberate-pause record is written: a mismatch is 409 with no record write and no version
// bump, in both directions and on both levers; a match, or no expected_status, is today's call.
func TestToggleRedditEntityStatus_ExpectedStatus(t *testing.T) {
	alreadyPaused := &model.RedditEntityStatusResult{PreviousStatus: "PAUSED", Outcome: model.MetaAdSetAlreadyInState}
	alreadyActive := &model.RedditEntityStatusResult{PreviousStatus: "ACTIVE", Outcome: model.MetaAdSetAlreadyInState}
	applied := &model.RedditEntityStatusResult{PreviousStatus: "ACTIVE", Outcome: model.MetaAdSetApplied}
	cases := []struct {
		name       string
		held       bool // the row holds the entity as deliberately paused before the call
		status     string
		expected   *string
		d          *redditEntityDispatcher
		wantCode   int
		wantHeld   bool
		wantWrites int
	}{
		{name: "hold paused, still PAUSED: the record is set", status: "PAUSED", expected: strPtr("PAUSED"),
			d: &redditEntityDispatcher{reported: "PAUSED", toggle: alreadyPaused}, wantHeld: true, wantWrites: 1},
		{name: "hold paused, now ACTIVE: 409, no record", status: "PAUSED", expected: strPtr("PAUSED"),
			d: &redditEntityDispatcher{sends: true, reported: "ACTIVE", toggle: applied}, wantCode: 409},
		{name: "clear pause, still ACTIVE: the record is cleared", held: true, status: "ACTIVE", expected: strPtr("ACTIVE"),
			d: &redditEntityDispatcher{reported: "ACTIVE", toggle: alreadyActive}, wantWrites: 1},
		{name: "clear pause, now PAUSED: 409, record kept", held: true, status: "ACTIVE", expected: strPtr("ACTIVE"),
			d: &redditEntityDispatcher{sends: true, reported: "PAUSED", toggle: applied}, wantCode: 409, wantHeld: true},
		{name: "a real pause that matches is sent and recorded", status: "PAUSED", expected: strPtr("ACTIVE"),
			d: &redditEntityDispatcher{sends: true, reported: "ACTIVE", toggle: applied}, wantHeld: true, wantWrites: 1},
		{name: "unreadable entity keeps its 503", status: "PAUSED", expected: strPtr("PAUSED"),
			d: &redditEntityDispatcher{toggleErr: errors.New("read failed (nothing was changed)")}, wantCode: 503},
		{name: "absent is unchanged", status: "PAUSED",
			d: &redditEntityDispatcher{sends: true, reported: "ACTIVE", toggle: applied}, wantHeld: true, wantWrites: 1},
		{name: "lower case is 400 before the dispatcher", status: "PAUSED", expected: strPtr("paused"),
			d: &redditEntityDispatcher{sends: true, reported: "PAUSED", toggle: alreadyPaused}, wantCode: 400},
		{name: "blank is 400 before the dispatcher", status: "PAUSED", expected: strPtr(""),
			d: &redditEntityDispatcher{sends: true, reported: "PAUSED", toggle: alreadyPaused}, wantCode: 400},
	}
	levers := []struct {
		kind, id string
		call     func(s *BriefService, status string, expected *string) (*briefs.RedditEntityStatusChange, error)
	}{
		{model.RedditEntityAdGroup, "ag1", func(s *BriefService, status string, expected *string) (*briefs.RedditEntityStatusChange, error) {
			p := redditAdGroupPayload(status)
			p.ExpectedStatus = expected
			return s.ToggleRedditAdGroupStatus(context.Background(), p)
		}},
		{model.RedditEntityAd, "ad1", func(s *BriefService, status string, expected *string) (*briefs.RedditEntityStatusChange, error) {
			p := redditAdPayload(status)
			p.ExpectedStatus = expected
			return s.ToggleRedditAdStatus(context.Background(), p)
		}},
	}
	for _, lv := range levers {
		for _, tc := range cases {
			t.Run(lv.kind+"/"+tc.name, func(t *testing.T) {
				t.Setenv(constants.EnvRedditEntityStatusEnabled, "true")
				row := redditEntityRow()
				if tc.held {
					row = redditHeldRow(t, lv.kind, lv.id)
				}
				d := *tc.d
				s, repo := adSetService(row, model.ProviderRedditAds, &d)
				res, err := lv.call(s, tc.status, tc.expected)
				if tc.wantCode != 0 {
					if !isStatus(err, tc.wantCode) {
						t.Fatalf("err = %T %q, want %d", err, errMessage(err), tc.wantCode)
					}
					if tc.wantCode == 409 && !strings.Contains(errMessage(err), "list-reddit-campaign-entities") {
						t.Errorf("409 message %q names no re-read", errMessage(err))
					}
				} else if err != nil || res.DeliberatelyPaused != tc.wantHeld {
					t.Fatalf("got %+v, %v", res, err)
				}
				if tc.wantCode == 400 && d.reached != 0 {
					t.Fatalf("a 400 reached the dispatcher")
				}
				want := ""
				if tc.expected != nil {
					want = *tc.expected
				}
				if tc.wantCode != 400 && d.gotExpected != want {
					t.Errorf("toggler got expected %q, want %q", d.gotExpected, want)
				}
				if tc.wantCode != 0 && d.hookCalls != 0 {
					t.Errorf("the record hook ran %d times on a refused call", d.hookCalls)
				}
				wantVersion := int64(3 + tc.wantWrites)
				if redditHeld(repo, lv.kind, lv.id) != tc.wantHeld || repo.replaces != tc.wantWrites || repo.got.Version != wantVersion {
					t.Fatalf("held %v, writes %d, version %d", redditHeld(repo, lv.kind, lv.id), repo.replaces, repo.got.Version)
				}
			})
		}
	}
}
