// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

func TestNormalizeTextBody(t *testing.T) {
	most := strings.Repeat("é", MaxTextBodyRunes)
	for in, want := range map[string]string{" a\n\n\tb\r\n": "a\n\n\tb", most: most} {
		if got, err := NormalizeTextBody(in); err != nil || got != want {
			t.Errorf("%.20q: %.20q, %v", in, got, err)
		}
	}
	for in, want := range map[string]string{"": "must not be blank", " \n": "must not be blank", most + "é": "is 40001 characters (max 40000)",
		"canary\x00": "control characters", "canary\xff": "valid UTF-8"} {
		var refusal *domain.PreflightRefusal
		if _, err := NormalizeTextBody(in); !errors.As(err, &refusal) || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "canary") {
			t.Errorf("%.20q: err = %v, want %q", in, err, want)
		}
	}
}

// A TEXT post is authored before the campaign, carries the text and no media, and is one post and one ad even with one ad
// per variant on.
func TestCreateCampaign_AuthorsATextPost(t *testing.T) {
	v := &videoPostServer{}
	in := lateSourceInput()
	in.TextBody, in.CallToAction, in.AllowComments, in.AdPerVariant = " Join us.\n\nSee the schedule. ", "buy tickets", true, true
	in.DisplayURL = "https://events.linuxfoundation.org"
	in.Variants = []AdVariant{{Headline: "First"}, {Headline: "Second"}}
	res, err := newVideoPostClient(t, v).CreateCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	events := strings.Join(v.events, ",")
	if !strings.HasPrefix(events, "verify,post,campaign") || strings.Count(events, "post") != 1 || strings.Count(","+events+",", ",ad,") != 1 {
		t.Errorf("events = %s", events)
	}
	want := map[string]any{"type": "TEXT", "headline": "First", "body": "Join us.\n\nSee the schedule.", "is_richtext": false, "allow_comments": true,
		"content": []any{map[string]any{"call_to_action": "Buy Tickets", "destination_url": buildRedditUTMURL(in, 0), "display_url": "https://events.linuxfoundation.org"}}}
	if !reflect.DeepEqual(v.post, want) {
		t.Errorf("post = %v\nwant %v", v.post, want)
	}
	if steps := strings.Join(res.Steps, "\n"); !strings.Contains(steps, "Authored promoted text post: ") || strings.Contains(steps, "See the schedule") {
		t.Errorf("steps = %s", steps)
	}
}

// A refused post degrades; a campaign refused after the post, or after an unconfirmed one, keeps the post on record.
func TestCreateCampaign_TextPostOutcomes(t *testing.T) {
	for name, tc := range map[string]struct {
		postCode, campCode int
		step               string // "" is a campaign without an ad
	}{
		"post refused":                           {http.StatusBadRequest, 0, ""},
		"campaign refused":                       {0, http.StatusBadRequest, "promoted text post t3_video above exists and is not attached"},
		"campaign refused after an unclear post": {http.StatusInternalServerError, http.StatusBadRequest, "promoted text post above may exist"},
	} {
		in := lateSourceInput()
		in.TextBody = "Join us"
		res, err := newVideoPostClient(t, &videoPostServer{postCode: tc.postCode, campaignCode: tc.campCode}).CreateCampaign(context.Background(), in)
		if res == nil || (err == nil) != (tc.step == "") {
			t.Errorf("%s: %+v, %v", name, res, err)
			continue
		}
		if tc.step == "" && (res.CampaignID == "" || res.AdID != "" || res.AdWarning == "") || !strings.Contains(strings.Join(res.Steps, "\n"), tc.step) {
			t.Errorf("%s: %+v", name, res)
		}
	}
}

func TestCreateCampaign_TextPostRefusedBeforeAnyMutation(t *testing.T) {
	src := func(context.Context) (string, error) { return lateThumb, nil }
	for name, tc := range map[string]struct {
		mut  func(*CampaignInput)
		want string
	}{
		"a post URL":     {func(in *CampaignInput) { in.PostURL = "https://www.reddit.com/r/test/comments/abc123/x/" }, "cannot be combined"},
		"an image URL":   {func(in *CampaignInput) { in.ImageURL = "https://x.example/a.png" }, "cannot be combined"},
		"a stored image": {func(in *CampaignInput) { in.ImageURLSource = src }, "cannot be combined"},
		"a video":        {func(in *CampaignInput) { in.VideoURLSource, in.ThumbnailURLSource = src, src }, "cannot be combined"},
		"a carousel":     {func(in *CampaignInput) { in.CarouselCards = carouselCards(&videoPostServer{}, 2) }, "cannot be combined"},
		"video views":    {func(in *CampaignInput) { in.Objective, in.VideoGoal = "video_views", "VIDEO_VIEW_6S" }, "needs a video"},
		"a blank text":   {func(in *CampaignInput) { in.TextBody = " " }, "must not be blank"},
	} {
		v := &videoPostServer{}
		in := lateSourceInput()
		in.TextBody = "Join us"
		tc.mut(&in)
		res, err := newVideoPostClient(t, v).CreateCampaign(context.Background(), in)
		v.mu.Lock()
		if res != nil || err == nil || !strings.Contains(err.Error(), tc.want) || v.mutated {
			t.Errorf("%s: %+v, %v, mutated %v", name, res, err, v.mutated)
		}
		v.mu.Unlock()
	}
}
