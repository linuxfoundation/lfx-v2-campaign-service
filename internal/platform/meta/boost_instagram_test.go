// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

const (
	boostTestMedia    = "18000000000000555"
	boostTestIGUser   = "17840000000000001"
	boostGoodMedia    = `{"id":"18000000000000555","owner":{"id":"17840000000000001"},"media_product_type":"FEED","boost_eligibility_info":{"eligible_to_boost":true}}`
	boostMediaRequest = "GET " + boostTestMedia
)

func boostInstagramInput() CampaignInput {
	in := boostInput()
	in.BoostPost, in.BoostInstagramMedia, in.InstagramUserID = "", boostTestMedia, boostTestIGUser
	return in
}

func boostInstagramReplies() map[string]reply {
	r := boostReplies()
	delete(r, "GET 987654321_555")
	r[boostMediaRequest] = reply{body: boostGoodMedia}
	r["GET 120300000000789"] = reply{body: `{"id":"120300000000789","source_instagram_media_id":"18000000000000555","url_tags":"` + boostTestTags + `"}`}
	return r
}

// TestCreateCampaign_BoostPromotesTheInstagramPost pins the creative of an Instagram post boost, that the
// post is read before the first write, and that everything else is a Page post boost's.
func TestCreateCampaign_BoostPromotesTheInstagramPost(t *testing.T) {
	s, c := startBoostServer(t, boostInstagramReplies())
	res, err := c.CreateCampaign(context.Background(), boostInstagramInput())
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	reqs, bodies := s.sent()
	if want := []string{"GET act_777", boostMediaRequest, "POST campaigns", "POST adsets", "POST adcreatives", "GET 120300000000789", "POST ads"}; !slices.Equal(reqs, want) {
		t.Errorf("requests = %v, want %v", reqs, want)
	}
	s.asked(t, boostMediaRequest, "id,owner,media_product_type,boost_eligibility_info")
	s.asked(t, "GET 120300000000789", "id,source_instagram_media_id,url_tags")
	page, pc := startBoostServer(t, boostReplies())
	if _, err := pc.CreateCampaign(context.Background(), boostInput()); err != nil {
		t.Fatalf("CreateCampaign of a Page post: %v", err)
	}
	page.asked(t, "GET 120300000000789", "id,object_story_id,url_tags")
	_, want := page.sent()
	want[2] = `{"instagram_user_id":"17840000000000001","name":"KubeCon - Boost 18000000000000555","object_id":"987654321","source_instagram_media_id":"18000000000000555","url_tags":"` + strings.ReplaceAll(boostTestTags, "&", `\u0026`) + `"}`
	if !slices.Equal(bodies, want) {
		t.Errorf("bodies =\n%s\nwant\n%s", strings.Join(bodies, "\n"), strings.Join(want, "\n"))
	}
	if res.Format != FormatBoost || res.BoostedInstagramMediaID != boostTestMedia || res.BoostedPostID != "" || res.AdCount != 1 {
		t.Errorf("result = %+v", res)
	}
	if steps := strings.Join(res.Steps, "\n"); strings.Contains(steps, "Warning: ") {
		t.Errorf("steps = %s", steps)
	}
}

// TestCreateCampaign_BoostInstagramRefusedBeforeAnyRequest: what the input alone shows is refused with no
// request at all.
func TestCreateCampaign_BoostInstagramRefusedBeforeAnyRequest(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		name, want string
		mut        func(*CampaignInput)
	}{
		{"both posts", "cannot be combined with boostPost", func(in *CampaignInput) { in.BoostPost = boostTestPost }},
		{"a link", "must be the numeric id", func(in *CampaignInput) { in.BoostInstagramMedia = "https://www.instagram.com/p/abc/" }},
		{"path in the id", "must be the numeric id", func(in *CampaignInput) { in.BoostInstagramMedia += "/comments" }},
		{"newline after the id", "must be the numeric id", func(in *CampaignInput) { in.BoostInstagramMedia += "\n" }},
		{"too long", "must be the numeric id", func(in *CampaignInput) { in.BoostInstagramMedia = strings.Repeat("1", maxMetaIDDigits+1) }},
		{"no account", "instagramUserId", func(in *CampaignInput) { in.InstagramUserID = " " }},
		{"no Instagram placement", "placement on Instagram", func(in *CampaignInput) {
			in.Placements = Placement{FacebookFeed: &yes, InstagramFeed: &no}
		}},
		{"without the format", "applies only to format boost", func(in *CampaignInput) { in.Format, in.Variants = "", metaFieldInput().Variants }},
		{"variants", "variants", func(in *CampaignInput) { in.Variants = metaFieldInput().Variants }},
		{"conversions", "cannot be used with format boost", func(in *CampaignInput) { in.Objective = "conversions" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, c := startBoostServer(t, nil)
			in := boostInstagramInput()
			tc.mut(&in)
			res, err := c.CreateCampaign(context.Background(), in)
			if res != nil || !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CreateCampaign = %v, %v; want an invalid config containing %q", res, err, tc.want)
			}
			if reqs, _ := s.sent(); len(reqs) != 0 {
				t.Errorf("requests = %v, want none", reqs)
			}
		})
	}
}

// TestCreateCampaign_BoostInstagramReadRefusals: a post that is another account's, not a feed post or
// reel, not eligible or not readable stops the create after one read, with no POST and nothing Meta wrote
// in the error. refusal tells what the caller can act on from an answer that proves nothing.
func TestCreateCampaign_BoostInstagramReadRefusals(t *testing.T) {
	const secret = "SECRET-UPSTREAM-TEXT"
	swap := func(old, repl string) reply {
		if !strings.Contains(boostGoodMedia, old) {
			t.Fatalf("the good post has no %s", old)
		}
		return reply{body: strings.Replace(boostGoodMedia, old, repl, 1)}
	}
	for _, tc := range []struct {
		name    string
		rep     reply
		want    string
		refusal bool
	}{
		{"another post", swap(boostTestMedia, "18000000000000556"), "did not describe that post", false},
		{"no owner", swap(`"owner":{"id":"17840000000000001"},`, ""), "did not say which account published it", false},
		{"another account", swap(boostTestIGUser, "17840000000000002"), "was not published by the account", true},
		{"no product type", swap(`"media_product_type":"FEED",`, ""), "did not say whether it is a feed post", false},
		{"a story", swap("FEED", "STORY"), "is not a feed post or a reel", true},
		{"an ad's media", swap("FEED", "AD"), "is not a feed post or a reel", true},
		{"no eligibility", swap(`,"boost_eligibility_info":{"eligible_to_boost":true}`, ""), "did not say whether it can be boosted", false},
		{"eligibility without an answer", swap(`"eligible_to_boost":true`, `"id":"1"`), "did not say whether it can be boosted", false},
		{"null answer", swap(`"eligible_to_boost":true`, `"eligible_to_boost":null`), "did not say whether it can be boosted", false},
		{"not eligible", swap(`"eligible_to_boost":true`, `"eligible_to_boost":false,"boost_ineligible_reason":"`+secret+`"`), "not eligible to be boosted", true},
		{"a repeated key", swap(`"eligible_to_boost":true`, `"eligible_to_boost":false,"eligible_to_boost":true`), "could not be read", false},
		{"no permission", reply{403, `{"error":{"message":"` + secret + `","code":10}}`}, "instagram_basic and pages_read_engagement", true},
		{"no such post", reply{400, `{"error":{"message":"` + secret + `","code":100,"error_subcode":33}}`}, "does not exist", true},
		{"server error", reply{500, `{"error":{"message":"` + secret + `","code":2}}`}, "could not be read", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replies := boostInstagramReplies()
			replies[boostMediaRequest] = tc.rep
			s, c := startBoostServer(t, replies)
			res, err := c.CreateCampaign(context.Background(), boostInstagramInput())
			if res != nil || err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), secret) {
				t.Fatalf("CreateCampaign = %v, %v; want an error containing %q and no upstream text", res, err, tc.want)
			}
			if _, ok := domain.AsPreflightRefusal(err); ok != tc.refusal {
				t.Errorf("refusal = %v, want %v: %v", ok, tc.refusal, err)
			}
			if s.posts() != 0 {
				t.Errorf("%d POSTs, want none", s.posts())
			}
		})
	}
	t.Run("a reel", func(t *testing.T) {
		replies := boostInstagramReplies()
		replies[boostMediaRequest] = swap("FEED", "REELS")
		_, c := startBoostServer(t, replies)
		if res, err := c.CreateCampaign(context.Background(), boostInstagramInput()); err != nil || res.AdCount != 1 {
			t.Errorf("CreateCampaign = %+v, %v", res, err)
		}
	})
}

// TestCreateCampaign_BoostInstagramCreativeReadBack: only a creative that names this Instagram post gets
// an ad, and other UTM parameters are a warning.
func TestCreateCampaign_BoostInstagramCreativeReadBack(t *testing.T) {
	for _, tc := range []struct {
		name, body, step string
		ads              int
	}{
		{"numeric id", `{"id":"120300000000789","source_instagram_media_id":18000000000000555,"url_tags":"` + boostTestTags + `"}`, "Boost ad created", 1},
		{"another post", `{"id":"120300000000789","source_instagram_media_id":"18000000000000556"}`, "promotes another post", 0},
		{"names no Instagram post", `{"id":"120300000000789","object_story_id":"987654321_555"}`, "could not be read back", 0},
		{"no UTM parameters", `{"id":"120300000000789","source_instagram_media_id":"18000000000000555"}`, "Warning: ", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replies := boostInstagramReplies()
			replies["GET 120300000000789"] = reply{body: tc.body}
			s, c := startBoostServer(t, replies)
			res, err := c.CreateCampaign(context.Background(), boostInstagramInput())
			if err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			if steps := strings.Join(res.Steps, "\n"); res.AdCount != tc.ads || s.count("POST ads") != tc.ads || !strings.Contains(steps, tc.step) {
				t.Errorf("AdCount %d, %d ad POSTs, steps:\n%s", res.AdCount, s.count("POST ads"), steps)
			}
		})
	}
}

// TestFindBoostAd_Instagram: a reused ad set's ad counts only when its creative names this Instagram post.
func TestFindBoostAd_Instagram(t *testing.T) {
	for media, want := range map[string]error{boostTestMedia: nil, "18000000000000556": errLookupConflict} {
		s, c := startBoostServer(t, map[string]reply{"GET ads": {body: `{"data":[{"id":"120400000000321","status":"PAUSED","creative":{"id":"120300000000789","source_instagram_media_id":"` + media + `"}}]}`}})
		ad, err := c.findBoostAd(context.Background(), "120200000000456", boostRefOf(boostInstagramInput()))
		if !errors.Is(err, want) || (ad != nil) != (want == nil) {
			t.Errorf("media %s: findBoostAd = %+v, %v; want error %v", media, ad, err, want)
		}
		s.asked(t, "GET ads", "id,status,creative{id,source_instagram_media_id}")
	}
}
