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

// cs#911: list-reddit-campaign-entities' service half — the flag, the platform gate, the ETag and
// the rendering of each entry.

type redditListDispatcher struct {
	out     *model.RedditCampaignEntities
	err     error
	reached int
}

func (d *redditListDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *redditListDispatcher) ListRedditCampaignEntities(context.Context, string, model.Provider, *model.Campaign) (*model.RedditCampaignEntities, error) {
	d.reached++
	return d.out, d.err
}

func redditListPayload() *briefs.ListRedditCampaignEntitiesPayload {
	return &briefs.ListRedditCampaignEntitiesPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"}
}

func TestListRedditCampaignEntities_Gates(t *testing.T) {
	cases := []struct {
		name     string
		flag     string
		platform model.Provider
		d        PlatformDispatcher
		row      func() *model.Campaign
		wantCode int
		wantMsg  string
	}{
		{name: "flag off", flag: "TRUE", platform: model.ProviderRedditAds, d: &redditListDispatcher{}, wantCode: 400, wantMsg: constants.EnvRedditEntityStatusEnabled},
		{name: "not reddit", flag: "true", platform: model.ProviderMetaAds, d: &adSetDispatcher{}, wantCode: 400, wantMsg: "Reddit campaigns only"},
		{name: "not provisioned", flag: "true", platform: model.ProviderRedditAds, d: &redditListDispatcher{},
			row: func() *model.Campaign { c := redditEntityRow(); c.PlatformCampaignID = ""; return c }, wantCode: 409, wantMsg: "no platform campaign id"},
		{name: "provenance", flag: "true", platform: model.ProviderRedditAds, d: &redditListDispatcher{err: fmt.Errorf("x: %w", domain.ErrCampaignAccountMismatch)},
			wantCode: 409, wantMsg: "different ad account"},
		{name: "invalid stored id", flag: "true", platform: model.ProviderRedditAds, d: &redditListDispatcher{err: fmt.Errorf("x: %w", domain.ErrStoredPlatformIDInvalid)},
			wantCode: 409, wantMsg: "stored Reddit id"},
		{name: "no connection", flag: "true", platform: model.ProviderRedditAds, d: &redditListDispatcher{err: fmt.Errorf("x: %w", domain.ErrConnectionAbsent)},
			wantCode: 404, wantMsg: "connect Reddit"},
		{name: "upstream text is not returned", flag: "true", platform: model.ProviderRedditAds, d: &redditListDispatcher{err: errors.New("secret upstream body")},
			wantCode: 503, wantMsg: "could not be read"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditEntityStatusEnabled, tc.flag)
			row := redditEntityRow()
			if tc.row != nil {
				row = tc.row()
			}
			row.Platform = tc.platform
			s, repo := adSetService(row, tc.platform, tc.d)
			_, err := s.ListRedditCampaignEntities(context.Background(), redditListPayload())
			if !isStatus(err, tc.wantCode) || !strings.Contains(errMessage(err), tc.wantMsg) || strings.Contains(errMessage(err), "secret") {
				t.Fatalf("got %T %q, want %d containing %q", err, errMessage(err), tc.wantCode, tc.wantMsg)
			}
			if repo.replaces != 0 {
				t.Fatalf("a read wrote the row %d times", repo.replaces)
			}
			if d, ok := tc.d.(*redditListDispatcher); ok && tc.flag != "true" && d.reached != 0 {
				t.Fatalf("flag off reached the dispatcher")
			}
		})
	}
}

func TestListRedditCampaignEntities_RendersTheWireBody(t *testing.T) {
	t.Setenv(constants.EnvRedditEntityStatusEnabled, "true")
	at := time.Date(2026, 12, 19, 9, 30, 0, 0, time.UTC)
	d := &redditListDispatcher{out: &model.RedditCampaignEntities{PlatformCampaignID: "t3_c", ReadAt: at, Entities: []model.RedditEntityListEntry{
		{ID: "ag1", Kind: model.RedditEntityAdGroup, Targeting: "communities", Name: "Communities", ReadState: model.RedditEntityReadOK, ConfiguredStatus: "ACTIVE"},
		{ID: "ad1", Kind: model.RedditEntityAd, ParentAdGroupID: "ag1", ReadState: model.RedditEntityReadOK, ConfiguredStatus: "PAUSED", DeliberatelyPaused: true},
		{ID: "ag2", Kind: model.RedditEntityAdGroup, Targeting: "odd", Name: "leak", ReadState: model.RedditEntityReadConflict, ConfiguredStatus: "ACTIVE", Reason: "elsewhere"},
	}}}
	s, _ := adSetService(redditEntityRow(), model.ProviderRedditAds, d)
	got, err := s.ListRedditCampaignEntities(context.Background(), redditListPayload())
	if err != nil {
		t.Fatal(err)
	}
	if got.Etag == nil || *got.Etag != `"3"` || got.ReadAt != "2026-12-19T09:30:00Z" || got.EntityCount != 3 || got.Reason != nil || got.PlatformCampaignID != "t3_c" {
		t.Fatalf("got %+v", got)
	}
	ag1, ad1, ag2 := got.Entities[0], got.Entities[1], got.Entities[2]
	if *ag1.Targeting != "communities" || *ag1.Name != "Communities" || *ag1.ConfiguredStatus != "ACTIVE" || ag1.Reason != nil {
		t.Fatalf("ag1 = %+v", ag1)
	}
	if *ad1.ParentAdGroupID != "ag1" || !ad1.DeliberatelyPaused || *ad1.ConfiguredStatus != "PAUSED" {
		t.Fatalf("ad1 = %+v", ad1)
	}
	if ag2.ReadState != "conflict" || ag2.Name != nil || ag2.ConfiguredStatus != nil || ag2.Targeting != nil || *ag2.Reason != "elsewhere" {
		t.Fatalf("a conflict entry carries Reddit's fields: %+v", ag2)
	}
}

func TestListRedditCampaignEntities_EmptyCarriesTheReason(t *testing.T) {
	t.Setenv(constants.EnvRedditEntityStatusEnabled, "true")
	d := &redditListDispatcher{out: &model.RedditCampaignEntities{PlatformCampaignID: "t3_c", Reason: "adopted"}}
	s, _ := adSetService(redditEntityRow(), model.ProviderRedditAds, d)
	got, err := s.ListRedditCampaignEntities(context.Background(), redditListPayload())
	if err != nil {
		t.Fatal(err)
	}
	if got.Entities == nil || got.EntityCount != 0 || got.Reason == nil || *got.Reason != "adopted" || got.Etag == nil {
		t.Fatalf("got %+v", got)
	}
}

// A full Reddit outage answers 200 with every entry unknown, so the call itself must record an
// error outcome (and log each entry); a conflict is Reddit answering, so conflict-only stays ok.
func TestListRedditCampaignEntities_SoftFailuresAreRecorded(t *testing.T) {
	t.Setenv(constants.EnvRedditEntityStatusEnabled, "true")
	boom := errors.New("reddit 503")
	for _, tc := range []struct {
		name        string
		entries     []model.RedditEntityListEntry
		wantOutcome string
	}{
		{name: "every read failed", wantOutcome: callOutcomeError, entries: []model.RedditEntityListEntry{
			{ID: "ag1", Kind: model.RedditEntityAdGroup, ReadState: model.RedditEntityReadUnknown, Reason: "r", Err: boom},
			{ID: "ad1", Kind: model.RedditEntityAd, ReadState: model.RedditEntityReadUnknown, Reason: "r", Err: boom},
		}},
		{name: "one entity naming no ad account is unknown, so the call is an error", wantOutcome: callOutcomeError, entries: []model.RedditEntityListEntry{
			{ID: "ag1", Kind: model.RedditEntityAdGroup, ReadState: model.RedditEntityReadUnknown, Reason: "no account", Err: boom},
			{ID: "ad1", Kind: model.RedditEntityAd, ReadState: model.RedditEntityReadConflict, Reason: "no campaign"},
		}},
		{name: "conflicts only", wantOutcome: callOutcomeOK, entries: []model.RedditEntityListEntry{
			{ID: "ag1", Kind: model.RedditEntityAdGroup, ReadState: model.RedditEntityReadConflict, Reason: "r"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &redditListDispatcher{out: &model.RedditCampaignEntities{PlatformCampaignID: "t3_c", Entities: tc.entries}}
			s, _ := adSetService(redditEntityRow(), model.ProviderRedditAds, d)
			rec := &recordingMetrics{}
			s.orch.SetMetrics(rec)
			got, err := s.ListRedditCampaignEntities(context.Background(), redditListPayload())
			if err != nil {
				t.Fatalf("a soft failure failed the read: %v", err)
			}
			for _, e := range got.Entities {
				if e.ReadState == model.RedditEntityReadOK || e.ConfiguredStatus != nil {
					t.Fatalf("entry %+v", e)
				}
			}
			calls := rec.upstreamCalls()
			if len(calls) != 1 || calls[0].operation != opListRedditEntities || calls[0].outcome != tc.wantOutcome {
				t.Fatalf("recorded %+v, want one %s %s", calls, opListRedditEntities, tc.wantOutcome)
			}
		})
	}
}

// An unknown entry whose only fault is an unrecognised status keeps Reddit's name, but no status.
func TestRedditCampaignEntity_UnknownKeepsTheName(t *testing.T) {
	got := redditCampaignEntity(model.RedditEntityListEntry{ID: "ad1", Kind: model.RedditEntityAd, Name: "Ad A",
		ReadState: model.RedditEntityReadUnknown, ConfiguredStatus: "WEIRD", Reason: "unrecognised"})
	if got.Name == nil || *got.Name != "Ad A" || got.ConfiguredStatus != nil || got.Reason == nil {
		t.Fatalf("got %+v", got)
	}
}
