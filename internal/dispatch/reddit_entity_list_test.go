// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// cs#911: the list of a Reddit campaign's recorded ad groups and ads.

// listed renders an entry as "kind id parent targeting state status name paused" for comparison.
func listed(e model.RedditEntityListEntry) string {
	return fmt.Sprintf("%s %s p=%s t=%s %s %s n=%s held=%v", e.Kind, e.ID, e.ParentAdGroupID, e.Targeting, e.ReadState, e.ConfiguredStatus, e.Name, e.DeliberatelyPaused)
}

func TestListRedditCampaignEntities(t *testing.T) {
	ad := func(group, status string) map[string]any {
		return map[string]any{"campaign_id": "t3_c", "ad_group_id": group, "configured_status": status}
	}
	cases := []struct {
		name       string
		row        *model.Campaign
		entities   map[string]map[string]any
		want       []string
		wantReason map[string]string
		wantGets   int
		wantErr    error
		wantEmpty  bool
		truncated  bool
	}{
		{name: "a split create, in creation order, with a deliberate pause",
			row: splitRedditRow(`,"adGroups":[{"id":"ag1","targeting":"communities","adIds":["ad1"]},{"id":"ag2","targeting":"keywords","adIds":["ad2"]}],"userPausedAdIds":["ad2"]`),
			entities: map[string]map[string]any{
				"ad_groups/ag1": {"campaign_id": "t3_c", "configured_status": "ACTIVE", "name": "Communities"},
				"ads/ad1":       ad("ag1", "ACTIVE"),
				"ad_groups/ag2": {"campaign_id": "t3_c", "configured_status": "ACTIVE"},
				"ads/ad2":       {"campaign_id": "t3_c", "ad_group_id": "ag2", "configured_status": "PAUSED", "name": "Ad B"},
			},
			want: []string{
				"ad_group ag1 p= t=communities read ACTIVE n=Communities held=false",
				"ad ad1 p=ag1 t= read ACTIVE n= held=false",
				"ad_group ag2 p= t=keywords read ACTIVE n= held=false",
				"ad ad2 p=ag2 t= read PAUSED n=Ad B held=true",
			},
			wantGets: 4},
		{name: "an adopted campaign records none and nothing is read",
			row:       &model.Campaign{PlatformCampaignID: "t3_c", Result: []byte(`{"accountId":"t2_acct","campaignId":"t3_c","adopted":true}`)},
			wantEmpty: true},
		{name: "another campaign, another ad group and another account are conflicts with nothing reported",
			row: splitRedditRow(""),
			entities: map[string]map[string]any{
				"ad_groups/ag1": {"campaign_id": "t3_other", "configured_status": "ACTIVE", "name": "leak"},
				"ads/ad1":       {"campaign_id": "t3_c", "ad_group_id": "ag2", "configured_status": "ACTIVE", "name": "leak"},
				"ad_groups/ag2": {"ad_account_id": "t2_other", "campaign_id": "t3_c", "configured_status": "ACTIVE", "name": "leak"},
				"ads/ad2":       ad("ag2", "ARCHIVED"),
			},
			want: []string{
				"ad_group ag1 p= t= conflict  n= held=false",
				"ad ad1 p=ag1 t= conflict  n= held=false",
				"ad_group ag2 p= t= conflict  n= held=false",
				"ad ad2 p=ag2 t= read ARCHIVED n= held=false",
			},
			wantReason: map[string]string{"ag1": "another campaign", "ad1": "an ad group this campaign does not record", "ag2": "another ad account"},
			wantGets:   4},
		{name: "no ad account is unknown, as its lever's 503; no campaign or ad group is a conflict, as its lever's 409",
			row: splitRedditRow(""),
			entities: map[string]map[string]any{
				"ad_groups/ag1": {"ad_account_id": "", "campaign_id": "t3_c", "configured_status": "ACTIVE", "name": "leak"},
				"ads/ad1":       {"campaign_id": "", "ad_group_id": "ag1", "configured_status": "ACTIVE", "name": "leak"},
				"ad_groups/ag2": {"campaign_id": "", "configured_status": "ACTIVE", "name": "leak"},
				"ads/ad2":       {"campaign_id": "t3_c", "ad_group_id": "", "configured_status": "ACTIVE", "name": "leak"},
			},
			want: []string{
				"ad_group ag1 p= t= unknown  n= held=false",
				"ad ad1 p=ag1 t= conflict  n= held=false",
				"ad_group ag2 p= t= conflict  n= held=false",
				"ad ad2 p=ag2 t= conflict  n= held=false",
			},
			wantReason: map[string]string{"ag1": "did not report which ad account", "ad1": "no campaign", "ag2": "no campaign", "ad2": "no ad group"},
			wantGets:   4},
		{name: "a failed read and an unrecognised status are unknown, the rest still read",
			row: splitRedditRow(""),
			entities: map[string]map[string]any{
				"ad_groups/ag1": {"id": "zz", "campaign_id": "t3_c", "configured_status": "ACTIVE"},
				"ads/ad1":       {"campaign_id": "t3_c", "ad_group_id": "ag1", "configured_status": "WEIRD", "name": "Ad A"},
				"ad_groups/ag2": {"campaign_id": "t3_c", "configured_status": "PAUSED"},
				"ads/ad2":       ad("ag2", "ACTIVE"),
			},
			want: []string{
				"ad_group ag1 p= t= unknown  n= held=false",
				"ad ad1 p=ag1 t= unknown  n=Ad A held=false",
				"ad_group ag2 p= t= read PAUSED n= held=false",
				"ad ad2 p=ag2 t= read ACTIVE n= held=false",
			},
			wantReason: map[string]string{"ag1": "could not be read", "ad1": "does not recognise"},
			wantGets:   4},
		{name: "an ad listed under no ad group takes the parent Reddit reports once it is a recorded one",
			row: &model.Campaign{PlatformCampaignID: "t3_c",
				Result: []byte(`{"accountId":"t2_acct","campaignId":"t3_c","adGroups":[{"id":"ag1"},{"id":"ag2"}],"adIds":["ad1","bad/id"]}`)},
			entities: map[string]map[string]any{"ads/ad1": ad("ag2", "PAUSED")},
			want: []string{
				"ad_group ag1 p= t= read PAUSED n= held=false",
				"ad_group ag2 p= t= read PAUSED n= held=false",
				"ad ad1 p=ag2 t= read PAUSED n= held=false",
				"ad bad/id p= t= unknown  n= held=false",
			},
			wantReason: map[string]string{"bad/id": "not a valid Reddit id"},
			wantGets:   3},
		{name: "a campaign created under another account is refused before any read",
			row:     &model.Campaign{PlatformCampaignID: "t3_c", Result: []byte(`{"accountId":"t2_elsewhere","adGroups":[{"id":"ag1"}]}`)},
			wantErr: domain.ErrCampaignAccountMismatch},
		{name: "an invalid stored campaign id",
			row:     &model.Campaign{PlatformCampaignID: "t3/c", Result: []byte(`{"adGroups":[{"id":"ag1"}]}`)},
			wantErr: domain.ErrStoredPlatformIDInvalid},
		{name: "a malformed row is capped",
			row: func() *model.Campaign {
				ids := make([]string, 40)
				for i := range ids {
					ids[i] = fmt.Sprintf(`"ad%d"`, i)
				}
				return &model.Campaign{PlatformCampaignID: "t3_c",
					Result: []byte(`{"accountId":"t2_acct","adGroups":[{"id":"ag1","adIds":[` + strings.Join(ids, ",") + `]}]}`)}
			}(),
			truncated: true, wantGets: maxRedditListedEntities},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &redditEntityStub{entities: tc.entities}
			d := redditEntityDispatcher(t, stub)
			got, err := d.ListRedditCampaignEntities(context.Background(), "p1", model.ProviderRedditAds, tc.row)
			if _, gets := stub.snapshot(); gets != tc.wantGets {
				t.Errorf("GETs = %d, want %d", gets, tc.wantGets)
			}
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if patches, _ := stub.snapshot(); len(patches) != 0 {
				t.Fatalf("a read sent writes: %v", patches)
			}
			if got.Truncated != tc.truncated || got.ReadAt.IsZero() {
				t.Fatalf("truncated = %v, read_at = %v", got.Truncated, got.ReadAt)
			}
			if tc.wantEmpty {
				if len(got.Entities) != 0 || !strings.Contains(got.Reason, "adopted") {
					t.Fatalf("want an empty list with a reason, got %+v", got)
				}
				return
			}
			if tc.truncated {
				if len(got.Entities) != maxRedditListedEntities {
					t.Fatalf("listed %d, want %d", len(got.Entities), maxRedditListedEntities)
				}
				return
			}
			var lines []string
			for _, e := range got.Entities {
				lines = append(lines, listed(e))
				want, needReason := tc.wantReason[e.ID]
				switch {
				case needReason && !strings.Contains(e.Reason, want):
					t.Errorf("%s reason = %q, want it to contain %q", e.ID, e.Reason, want)
				case !needReason && e.Reason != "":
					t.Errorf("%s has an unexpected reason %q", e.ID, e.Reason)
				}
			}
			if strings.Join(lines, "\n") != strings.Join(tc.want, "\n") {
				t.Fatalf("entities:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

// The deadline running out mid-loop: the entity read when it expired and every one after it are
// unknown with the out-of-time reason, the rest is still returned, and nothing more is requested.
func TestListRedditCampaignEntities_OutOfTime(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stub := &redditEntityStub{onGet: func(reqCtx context.Context, n int) {
		if n == 2 {
			cancel()
			// Answer only once the client is gone: an answer that arrives first is read normally.
			<-reqCtx.Done()
		}
	}}
	d := redditEntityDispatcher(t, stub)
	got, err := d.ListRedditCampaignEntities(ctx, "p1", model.ProviderRedditAds, splitRedditRow(""))
	if err != nil {
		t.Fatal(err)
	}
	if _, gets := stub.snapshot(); gets != 2 {
		t.Fatalf("GETs = %d, want 2", gets)
	}
	if len(got.Entities) != 4 || got.Entities[0].ReadState != model.RedditEntityReadOK {
		t.Fatalf("entities = %+v", got.Entities)
	}
	for _, e := range got.Entities[1:] {
		if e.ReadState != model.RedditEntityReadUnknown || e.Reason != redditListOutOfTime || e.ConfiguredStatus != "" {
			t.Errorf("%s: %+v", e.ID, e)
		}
	}
	if got.Entities[1].Err == nil {
		t.Errorf("the read cut short carries no error to log")
	}
}

// A malformed row of any size is planned only up to one entry past the cap, in creation order, and
// read no further than the cap: the planner never walks the rest of the row.
func TestListRedditCampaignEntities_OversizedRow(t *testing.T) {
	var groups []string
	for g := range 30 {
		var ads []string
		for a := range 20 {
			ads = append(ads, fmt.Sprintf(`"ad%d_%d"`, g, a))
		}
		groups = append(groups, fmt.Sprintf(`{"id":"ag%d","adIds":[%s]}`, g, strings.Join(ads, ",")))
	}
	row := &model.Campaign{PlatformCampaignID: "t3_c",
		Result: []byte(`{"accountId":"t2_acct","campaignId":"t3_c","adGroups":[` + strings.Join(groups, ",") + `],"userPausedAdIds":["ad0_3"]}`)}

	plan := redditListPlanFor(row, maxRedditListedEntities)
	if len(plan) != maxRedditListedEntities+1 {
		t.Fatalf("planned %d entries, want %d", len(plan), maxRedditListedEntities+1)
	}
	if e := plan[0].entry; e.Kind != model.RedditEntityAdGroup || e.ID != "ag0" {
		t.Fatalf("first entry = %+v, want ad group ag0", e)
	}
	if e := plan[1].entry; e.ID != "ad0_0" || e.ParentAdGroupID != "ag0" {
		t.Fatalf("second entry = %+v, want ad0_0 in ag0", e)
	}
	if e := plan[4].entry; e.ID != "ad0_3" || !e.DeliberatelyPaused {
		t.Fatalf("held ad = %+v, want ad0_3 deliberately paused", e)
	}
	if e := plan[21].entry; e.Kind != model.RedditEntityAdGroup || e.ID != "ag1" {
		t.Fatalf("entry 21 = %+v, want ad group ag1", e)
	}

	stub := &redditEntityStub{}
	d := redditEntityDispatcher(t, stub)
	got, err := d.ListRedditCampaignEntities(context.Background(), "p1", model.ProviderRedditAds, row)
	if err != nil {
		t.Fatal(err)
	}
	if _, gets := stub.snapshot(); gets != maxRedditListedEntities {
		t.Fatalf("GETs = %d, want %d", gets, maxRedditListedEntities)
	}
	if !got.Truncated || len(got.Entities) != maxRedditListedEntities {
		t.Fatalf("truncated = %v, listed %d, want true and %d", got.Truncated, len(got.Entities), maxRedditListedEntities)
	}
}

// A row recording exactly the cap is listed whole and not truncated.
func TestListRedditCampaignEntities_ExactlyCap(t *testing.T) {
	var ads []string
	for a := range maxRedditListedEntities - 1 {
		ads = append(ads, fmt.Sprintf(`"ad%d"`, a))
	}
	row := &model.Campaign{PlatformCampaignID: "t3_c",
		Result: []byte(`{"accountId":"t2_acct","adGroups":[{"id":"ag1","adIds":[` + strings.Join(ads, ",") + `]}]}`)}
	stub := &redditEntityStub{}
	got, err := redditEntityDispatcher(t, stub).ListRedditCampaignEntities(context.Background(), "p1", model.ProviderRedditAds, row)
	if err != nil {
		t.Fatal(err)
	}
	if got.Truncated || len(got.Entities) != maxRedditListedEntities {
		t.Fatalf("truncated = %v, listed %d", got.Truncated, len(got.Entities))
	}
}
