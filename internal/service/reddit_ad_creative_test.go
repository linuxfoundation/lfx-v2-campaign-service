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

// cs#945: the Reddit ad creative lever's service half — the flag, the error mapping and the
// variantAds record.

type redditCreativeDispatcher struct {
	res     *model.RedditAdCreativeResult
	err     error
	reached int
	got     model.RedditAdCreativeChange
}

func (d *redditCreativeDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *redditCreativeDispatcher) ChangeRedditAdCreative(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, _ string, change model.RedditAdCreativeChange) (*model.RedditAdCreativeResult, error) {
	d.reached++
	d.got = change
	return d.res, d.err
}

func redditCreativePayload() *briefs.ChangeRedditAdCreativePayload {
	v, img := "3", "https://cdn.example.org/a.png"
	return &briefs.ChangeRedditAdCreativePayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", AdID: "ad1", IfMatch: &v, Headline: "New", ImageURL: &img}
}

func TestChangeRedditAdCreative_FlagOffIs400BeforeAnything(t *testing.T) {
	for _, v := range []string{"", "TRUE", "1"} {
		t.Setenv(constants.EnvRedditAdCreativeUpdateEnabled, v)
		d := &redditCreativeDispatcher{}
		s, repo := adSetService(redditEntityRow(), model.ProviderRedditAds, d)
		_, err := s.ChangeRedditAdCreative(context.Background(), redditCreativePayload())
		if !isStatus(err, 400) || !strings.Contains(errMessage(err), constants.EnvRedditAdCreativeUpdateEnabled) {
			t.Fatalf("flag %q: %T %q", v, err, errMessage(err))
		}
		if d.reached != 0 || repo.replaces != 0 || repo.claims != 0 {
			t.Fatalf("flag %q: reached %d, writes %d, claims %d", v, d.reached, repo.replaces, repo.claims)
		}
	}
}

func TestChangeRedditAdCreative(t *testing.T) {
	applied := &model.RedditAdCreativeResult{AdID: "ad1", PostID: "t3_new", PreviousPostID: "t3_old"}
	variantRow := func() *model.Campaign {
		c := redditEntityRow()
		c.Result = json.RawMessage(`{"accountId":"t2_acct","campaignId":"t3_c","adGroups":[{"id":"ag1","adIds":["ad1","ad2"]}],"adIds":["ad1","ad2"],` +
			`"variantAds":[{"variant":1,"postId":"t3_old","adId":"ad1"},{"variant":2,"postId":"t3_b","adId":"ad2"}]}`)
		return c
	}
	cases := []struct {
		name       string
		row        func() *model.Campaign
		d          *redditCreativeDispatcher
		wantCode   int
		wantMsg    string
		wantWrites int
		wantEtag   string
		wantCool   int
	}{
		{name: "applied, nothing recorded", row: redditEntityRow, d: &redditCreativeDispatcher{res: applied}, wantEtag: `"3"`},
		{name: "applied, the variant record follows", row: variantRow, d: &redditCreativeDispatcher{res: applied}, wantWrites: 1, wantEtag: `"4"`},
		{name: "an invalid creative is 400 with its reason", row: redditEntityRow,
			d:        &redditCreativeDispatcher{err: errors.Join(domain.ErrRedditAdCreativeInvalid, domain.PreflightRefusalf("headline is required: it is the new promoted post's headline"))},
			wantCode: 400, wantMsg: "headline is required: it is the new promoted post's headline — nothing was changed"},
		{name: "an ad not recorded is 409", row: redditEntityRow, d: &redditCreativeDispatcher{err: fmt.Errorf("x: %w", domain.ErrRedditEntityNotRecorded)}, wantCode: 409},
		{name: "a post refused is 503, nothing changed", row: redditEntityRow, d: &redditCreativeDispatcher{err: errors.New("reddit refused")},
			wantCode: 503, wantMsg: "the ad's creative could not be changed; nothing was changed on Reddit"},
		{name: "a post unconfirmed", row: redditEntityRow, d: &redditCreativeDispatcher{err: &model.RedditAdCreativeWriteError{Err: errors.New("502")}},
			wantCode: 503, wantMsg: "creating the new promoted post is UNCONFIRMED — a post may exist on the ad account's profile, attached to no ad; the ad was not changed (a retry creates another post)"},
		{name: "a patch refused names the post and the old creative", row: variantRow,
			d:        &redditCreativeDispatcher{err: &model.RedditAdCreativeWriteError{PostID: "t3_new", Err: errors.New("400")}},
			wantCode: 503, wantMsg: "the new promoted post t3_new was created, but Reddit refused to point the ad at it, so the ad STILL SHOWS ITS OLD POST; the new post is attached to no ad (a retry creates another post)"},
		{name: "a patch unconfirmed holds the claim", row: redditEntityRow,
			d:        &redditCreativeDispatcher{err: &model.RedditAdCreativeWriteError{PostID: "t3_new", AdUnconfirmed: true, Err: errors.New("502")}},
			wantCode: 503, wantCool: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditAdCreativeUpdateEnabled, "true")
			s, repo := adSetService(tc.row(), model.ProviderRedditAds, tc.d)
			res, err := s.ChangeRedditAdCreative(context.Background(), redditCreativePayload())
			if tc.wantCode != 0 {
				if !isStatus(err, tc.wantCode) || (tc.wantMsg != "" && errMessage(err) != tc.wantMsg) {
					t.Fatalf("err = %T %q", err, errMessage(err))
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if res.AdID != "ad1" || res.PostID != "t3_new" || *res.PreviousPostID != "t3_old" || *res.Etag != tc.wantEtag {
					t.Fatalf("got %+v (etag %v)", res, *res.Etag)
				}
				if tc.d.got.Headline != "New" || tc.d.got.ImageURL != "https://cdn.example.org/a.png" {
					t.Fatalf("the dispatcher got %+v", tc.d.got)
				}
			}
			if repo.replaces != tc.wantWrites || repo.cooldowns != tc.wantCool {
				t.Fatalf("writes %d, cooldowns %d", repo.replaces, repo.cooldowns)
			}
			// The variant record moves only on a confirmed change.
			repo.dataMu.Lock()
			post, _ := model.RedditVariantAdPostID(repo.got.Result, "ad1")
			repo.dataMu.Unlock()
			want := "t3_old"
			if tc.wantWrites == 1 {
				want = "t3_new"
			}
			if strings.Contains(string(tc.row().Result), "variantAds") && post != want {
				t.Fatalf("variant record = %q, want %q", post, want)
			}
		})
	}
}

func TestChangeRedditAdCreative_OtherPlatformsAre400(t *testing.T) {
	t.Setenv(constants.EnvRedditAdCreativeUpdateEnabled, "true")
	d := &adToggleDispatcher{}
	s, _ := adSetService(recordedMetaRow(), model.ProviderMetaAds, d)
	if _, err := s.ChangeRedditAdCreative(context.Background(), redditCreativePayload()); !isStatus(err, 400) {
		t.Fatalf("err = %T %q", err, errMessage(err))
	}
}
