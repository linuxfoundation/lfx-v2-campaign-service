// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/utm"
)

// Promoting an existing Page post (#1136).
//
// metaConfig.format "boost" makes the ordinary campaign and ad set and ONE ad, whose creative names
// metaConfig.boostPost (object_story_id) instead of writing a dark post (object_story_spec). Meta's
// pages, read 2026-12-24:
//
//   - Ad Creative (https://developers.facebook.com/docs/marketing-api/reference/ad-creative/):
//     object_story_id is the "ID of a Facebook Page post to use in an ad", in the form
//     postOwnerID_postID. url_tags are "query string parameters which will replace or be appended to
//     urls clicked from page post ads", and its example sends them with object_story_id.
//     call_to_action is for "an ad created from existing Instagram post".
//   - Ad Account Adcreatives
//     (https://developers.facebook.com/documentation/ads-commerce/marketing-api/reference/ad-account/adcreatives):
//     when a creative already uses the object_story_id, "the API will return the value of the existing
//     creative_id instead of creating a new one".
//   - Page Post (https://developers.facebook.com/docs/graph-api/reference/page-post/): from,
//     is_published, is_inline_created ("created inline when creating ads"), is_expired,
//     is_eligible_for_promotion and promotable_id ("ID of post to use for promotion for stories that
//     cannot be promoted directly"). Its error 283 names pages_read_engagement among the permissions.
//   - Campaign (https://developers.facebook.com/documentation/ads-commerce/marketing-api/reference/ad-campaign-group):
//     its creative-fields table lists object_story_id for LINK_CLICKS and POST_ENGAGEMENT (the traffic
//     and engagement objectives here), and requires call_to_action when LINK_CLICKS is both the
//     optimization goal and the billing event. It has no row for REACH (awareness).
//   - Multi-advertiser ads
//     (https://developers.facebook.com/documentation/ads-commerce/marketing-api/creative/multi-advertiser-ads):
//     a creative without contextual_multi_ads is opted in.
//
// No page says whether instagram_user_id, degrees_of_freedom_spec or contextual_multi_ads may
// accompany object_story_id. Nothing here has run against a live ad account.

// An existing Instagram post (#1202) is promoted the same way, by metaConfig.boostInstagramMedia. Meta's
// pages, read 2026-12-29 (v27.0):
//
//   - Use Posts as Instagram Ads
//     (https://developers.facebook.com/documentation/ads-commerce/instagram/ads-api/guides/use-posts-as-ads):
//     the creative takes object_id (the Page), instagram_user_id and source_instagram_media_id, and
//     boost_eligibility_info says "whether media is eligible to be boosted as an ad".
//   - IG Media (https://developers.facebook.com/docs/instagram-platform/reference/instagram-media/): owner is
//     "Only returned if the app user making the query also created the media", and media_product_type is AD,
//     FEED, STORY or REELS. It lists instagram_basic and pages_read_engagement. The two fields of
//     boost_eligibility_info are not on the page; they are from Meta's Business SDK
//     (IGMediaBoostEligibilityInfo: eligible_to_boost, boost_ineligible_reason).
//
// Ad Creative says url_tags apply to "urls clicked from page post ads" and nothing of an Instagram post.

// FormatBoost makes one ad from an existing post: CampaignInput.BoostPost, of the connection's Page, or
// CampaignInput.BoostInstagramMedia, of the Instagram account CampaignInput.InstagramUserID.
const FormatBoost = "boost"

// boostAdFormatSegment is the Ad Format segment of a boost campaign's name, which keeps it apart from a
// dark-post campaign of the same event.
const boostAdFormatSegment = "Boost"

// boostPostRE is a Page post id: the Page's id, an underscore and the post's id.
var boostPostRE = regexp.MustCompile(`^[1-9][0-9]{0,19}_[1-9][0-9]{0,19}$`)

// boostObjectives are the objectives a boost may have. leads and conversions are left out: both send
// people to the registration page or a form, and an existing post cannot be given either.
var boostObjectives = []string{"awareness", "engagement", "traffic"}

// boostRef is the post a boost promotes: the creative field that names it, and its id.
type boostRef struct{ field, id string }

const (
	boostFieldStory     = "object_story_id"
	boostFieldInstagram = "source_instagram_media_id"
)

func boostRefOf(in CampaignInput) boostRef {
	if in.BoostInstagramMedia != "" {
		return boostRef{boostFieldInstagram, in.BoostInstagramMedia}
	}
	return boostRef{boostFieldStory, in.BoostPost}
}

// boostCreativeNode is a creative as read back, with either field that can name its post.
type boostCreativeNode struct {
	ID      string  `json:"id"`
	StoryID string  `json:"object_story_id"`
	MediaID graphID `json:"source_instagram_media_id"`
	URLTags string  `json:"url_tags"`
}

// post is the id the creative carries in r's field, "" when it has none.
func (n boostCreativeNode) post(r boostRef) string {
	if r.field == boostFieldInstagram {
		return string(n.MediaID)
	}
	return n.StoryID
}

// IsBoostFormat reports whether format (metaConfig.format) is boost.
func IsBoostFormat(format string) bool {
	return strings.EqualFold(strings.TrimSpace(format), FormatBoost)
}

// CheckBoost refuses, before any request, a BoostPost or BoostInstagramMedia without the boost format,
// both together, and a boost with an input its one existing post cannot carry. Whether the post is the
// connected Page's, or the named Instagram account's, and can be promoted is checked later
// (checkBoostPage, checkBoostPost, checkBoostInstagramMedia).
func CheckBoost(in CampaignInput) error {
	if !IsBoostFormat(in.Format) {
		if in.BoostPost != "" {
			return creativeOptionInvalid("boostPost", "applies only to format %s; set it or omit boostPost", FormatBoost)
		}
		if in.BoostInstagramMedia != "" {
			return creativeOptionInvalid("boostInstagramMedia", "applies only to format %s; set it or omit boostInstagramMedia", FormatBoost)
		}
		return nil
	}
	if in.BoostInstagramMedia != "" {
		if err := checkBoostInstagramInput(in); err != nil {
			return err
		}
	} else if !boostPostRE.MatchString(in.BoostPost) {
		return creativeOptionInvalid("boostPost", "format %s needs the id of an existing Page post, <page id>_<post id>, both numeric", FormatBoost)
	}
	objective := defaultObjective(strings.ToLower(strings.TrimSpace(in.Objective)))
	for _, r := range []struct {
		set         bool
		field, text string
	}{
		{len(in.Variants) > 0, "variants", "a boost promotes the existing post as it is, with no copy, image or video of its own; omit variants"},
		{strings.TrimSpace(in.LeadFormID) != "", "leadFormId", "an existing post cannot be given an Instant Form; omit it"},
		{strings.TrimSpace(in.CallToAction) != "", "callToAction", "an existing post keeps its own button; omit it"},
		{strings.TrimSpace(in.ConversionEvent) != "", "conversionEvent", "a boost does not optimize for a conversion event; omit it"},
		{strings.TrimSpace(in.CustomConversionID) != "", "customConversionId", "a boost does not optimize for a custom conversion; omit it"},
		{strings.TrimSpace(in.PixelID) != "", "pixelId", "a boost does not optimize for a pixel's events; omit it"},
		{in.BidCap != 0, "bidding", "manual bidding pays per link click, which Meta allows only with a button, and an existing post cannot be given one; use automatic bidding"},
		{strings.EqualFold(strings.TrimSpace(in.CreativeEnrollment), EnrollOptIn), "advantageCreative", "a boost does not let Meta change an existing post; omit it"},
	} {
		if r.set {
			return creativeOptionInvalid(r.field, "%s", r.text)
		}
	}
	if !slices.Contains(boostObjectives, objective) {
		return creativeOptionInvalid("objective", "%s cannot be used with format %s (one of %s)", domain.CallerValue(objective), FormatBoost, strings.Join(boostObjectives, ", "))
	}
	if n := utf8.RuneCountInString(boostCreativeName(in)); n > maxCreativeNameChars {
		return domain.PreflightRefusalf("boost ad-creative name is %d characters; Meta allows at most %d (shorten the event name)", n, maxCreativeNameChars)
	}
	return nil
}

// boostCreativeName is the creative's name: the event and the promoted post's own id.
func boostCreativeName(in CampaignInput) string {
	post := in.BoostInstagramMedia
	if post == "" {
		_, post, _ = strings.Cut(in.BoostPost, "_")
	}
	return fmt.Sprintf("%s - Boost %s", strings.TrimSpace(in.EventName), post)
}

// checkBoostPage refuses, before any request, a post id that names another Page than pageID. An empty
// post is no boost.
func checkBoostPage(post, pageID string) error {
	if page, _, _ := strings.Cut(post, "_"); post != "" && page != pageID {
		return creativeOptionInvalid("boostPost", "%s is a post of another Page than this connection's; only the connected Page's posts can be promoted", domain.CallerValue(post))
	}
	return nil
}

// checkBoostInstagramInput is CheckBoost's part for an Instagram post.
func checkBoostInstagramInput(in CampaignInput) error {
	switch {
	case in.BoostPost != "":
		return creativeOptionInvalid("boostInstagramMedia", "cannot be combined with boostPost; a boost promotes one post")
	case !numericIDRE.MatchString(in.BoostInstagramMedia) || len(in.BoostInstagramMedia) > maxMetaIDDigits:
		return creativeOptionInvalid("boostInstagramMedia", "must be the numeric id of an existing Instagram post, not its link")
	case strings.TrimSpace(in.InstagramUserID) == "":
		return creativeOptionInvalid("instagramUserId", "boostInstagramMedia needs the Instagram account that published the post")
	case !UsesInstagram(in.Placements):
		return creativeOptionInvalid("placements", "an Instagram post needs a placement on Instagram")
	}
	return nil
}

// boostInstagramFields are the only fields read: none holds the post's content.
const boostInstagramFields = "id,owner,media_product_type,boost_eligibility_info"

// checkBoostInstagramMedia is checkBoostPost for an Instagram post: it reads media once, before the first
// write, and refuses it unless igUser published it, it is a feed post or a reel (a story expires and runs
// only in Stories, and an ad's own media is no post), and Meta reports it can be boosted. An answer that
// leaves one of those open is an error. An empty media reads nothing.
//
// No error carries Meta's message, its reason, or anything of the post but its id.
func (c *Client) checkBoostInstagramMedia(ctx context.Context, media, igUser string) error {
	if media == "" {
		return nil
	}
	shown := domain.CallerValue(media)
	raw, err := c.getChecked(ctx, "/"+media+"?fields="+url.QueryEscape(boostInstagramFields))
	if err != nil {
		return boostReadFailure(shown, "instagram_basic and pages_read_engagement", err)
	}
	refuse := func(why string) error {
		return domain.PreflightRefusalf("meta boost: Instagram post %s %s; nothing was created", shown, why)
	}
	unclear := func(what string) error {
		return fmt.Errorf("meta boost: the read of Instagram post %s %s, so nothing was created", shown, what)
	}
	var node struct {
		ID    graphID `json:"id"`
		Owner *struct {
			ID graphID `json:"id"`
		} `json:"owner"`
		Product     string `json:"media_product_type"`
		Eligibility *struct {
			Eligible *bool `json:"eligible_to_boost"`
		} `json:"boost_eligibility_info"`
	}
	switch err := json.Unmarshal(raw, &node); {
	case err != nil || string(node.ID) != media:
		return unclear("did not describe that post")
	case node.Owner == nil || node.Owner.ID == "":
		return unclear("did not say which account published it")
	case string(node.Owner.ID) != igUser:
		return refuse("was not published by the account in instagramUserId")
	case node.Product == "":
		return unclear("did not say whether it is a feed post or a reel")
	case node.Product != "FEED" && node.Product != "REELS":
		return refuse("is not a feed post or a reel")
	case node.Eligibility == nil || node.Eligibility.Eligible == nil:
		return unclear("did not say whether it can be boosted")
	case !*node.Eligibility.Eligible:
		return refuse("cannot be promoted: Meta reports it is not eligible to be boosted")
	}
	return nil
}

// boostPostFields are the only fields read: none holds the post's content.
const boostPostFields = "id,from{id},is_published,is_inline_created,is_expired,is_eligible_for_promotion,promotable_id"

// boostPostNode is the read of a Page post. Pointers tell an absent field from false.
type boostPostNode struct {
	ID   string `json:"id"`
	From *struct {
		ID string `json:"id"`
	} `json:"from"`
	IsPublished     *bool  `json:"is_published"`
	IsInlineCreated *bool  `json:"is_inline_created"`
	IsExpired       *bool  `json:"is_expired"`
	IsEligible      *bool  `json:"is_eligible_for_promotion"`
	PromotableID    string `json:"promotable_id"`
}

// checkBoostPost reads post once, before the first write, and refuses it unless the connected Page
// published it (a visitor's post on the Page carries the Page's id too), it is not an ad's own
// unpublished post, it has not expired, and Meta reports it can be promoted under this id. An answer
// that leaves one of those open is an error. An empty post reads nothing.
//
// A read this connection is not allowed to make stops the create. LinkedIn's boost goes on after one,
// because its creative names the post's author and is checked afterwards; Meta's creative names only
// the post id, so nothing later could show who published the post or that it is public.
//
// No error carries Meta's message or anything of the post but its id.
func (c *Client) checkBoostPost(ctx context.Context, post string) error {
	if post == "" {
		return nil
	}
	shown := domain.CallerValue(post)
	raw, err := c.getChecked(ctx, "/"+post+"?fields="+url.QueryEscape(boostPostFields))
	if err != nil {
		return boostReadFailure(shown, "pages_read_engagement", err)
	}
	refuse := func(why string) error {
		return domain.PreflightRefusalf("meta boost: post %s %s; nothing was created", shown, why)
	}
	unclear := func(what string) error {
		return fmt.Errorf("meta boost: the read of post %s %s, so nothing was created", shown, what)
	}
	var node boostPostNode
	switch err := json.Unmarshal(raw, &node); {
	case err != nil || node.ID != post:
		return unclear("did not describe that post")
	case node.From == nil || node.From.ID == "":
		return unclear("did not say who published it")
	case node.From.ID != c.account.PageID:
		return refuse("was not published by this connection's Page")
	case node.IsPublished == nil || node.IsInlineCreated == nil:
		return unclear("did not say whether it is published on the Page")
	case !*node.IsPublished || *node.IsInlineCreated:
		return refuse("is not published on the Page (it is unpublished, scheduled, or was made for an ad)")
	case node.IsExpired == nil:
		return unclear("did not say whether it has expired")
	case *node.IsExpired:
		return refuse("has expired")
	}
	if p := node.PromotableID; p != "" && p != post && c.account.PageID+"_"+p != post {
		if boostPostRE.MatchString(p) {
			return refuse("cannot be promoted under this id; Meta names " + domain.CallerValue(p) + " to promote instead")
		}
		return refuse("cannot be promoted under this id")
	}
	if node.IsEligible == nil {
		return unclear("did not say whether it can be promoted")
	}
	if !*node.IsEligible {
		return refuse("cannot be promoted: Meta reports it is not eligible for promotion")
	}
	return nil
}

// boostReadError is a failed read of the post, in this service's words. Unwrap keeps the chain, so the
// caller still classifies it.
type boostReadError struct {
	msg string
	err error
}

func (e *boostReadError) Error() string { return e.msg }
func (e *boostReadError) Unwrap() error { return e.err }

// boostReadFailure words a failed read; perms are the permissions Meta lists for it. Graph 10, 200-299 and a 403 without a Graph code are a missing permission,
// and 100/33 is a post that does not exist or that the token cannot see: both are refusals. Anything
// else, an expired token (190) included, is an ordinary error.
func boostReadFailure(shown, perms string, err error) error {
	var ae *APIError
	if !errors.As(err, &ae) {
		return &boostReadError{msg: "meta boost: post " + shown + " could not be read, so nothing was created", err: err}
	}
	switch {
	case ae.Code == graphCodeInvalidToken:
	case ae.Code == 10 || (ae.Code >= 200 && ae.Code <= 299) || ae.StatusCode == http.StatusForbidden && ae.Code == 0:
		return domain.PreflightRefusalf("meta boost: this connection is not allowed to read post %s (HTTP %d, Meta code %d), so it cannot be checked; its token may need %s on the Page; nothing was created", shown, ae.StatusCode, ae.Code, perms)
	case ae.StatusCode == http.StatusNotFound || (ae.Code == 100 && ae.ErrorSubcode == 33):
		return domain.PreflightRefusalf("meta boost: post %s does not exist, or this connection cannot see it; nothing was created", shown)
	}
	return &boostReadError{msg: fmt.Sprintf("meta boost: post %s could not be read (HTTP %d, Meta code %d), so nothing was created", shown, ae.StatusCode, ae.Code), err: err}
}

// boostURLTags are the create's UTM parameters as the creative's url_tags, which Meta adds to the links
// of the post.
func boostURLTags(in CampaignInput) string {
	q := url.Values{}
	for k, v := range metaUTMParams(in, 0) {
		q.Set(k, v)
	}
	return utm.EncodeQuery(q, in.HSToken)
}

// boostCreativeBody is the creative of a boost; an Instagram post's also names the Page, as Meta's guide does. While the deployment sets Advantage+ creative (#831)
// every feature is opted out, image and video ones alike, because the post's media is not read.
func boostCreativeBody(in CampaignInput, pageID string) map[string]any {
	ref := boostRefOf(in)
	body := map[string]any{
		"name":     boostCreativeName(in),
		ref.field:  ref.id,
		"url_tags": boostURLTags(in),
	}
	if ref.field == boostFieldInstagram {
		body["object_id"] = pageID
	}
	if in.InstagramUserID != "" {
		body["instagram_user_id"] = in.InstagramUserID
	}
	if in.CreativeEnrollment != "" {
		off := map[string]any{"enroll_status": EnrollOptOut}
		features := map[string]any{}
		for _, f := range slices.Concat(advantageCreativeCommonFeatures, advantageCreativeImageFeatures, advantageCreativeVideoFeatures) {
			features[f] = off
		}
		body["degrees_of_freedom_spec"] = map[string]any{"creative_features_spec": features}
		body["contextual_multi_ads"] = off
	}
	return body
}

// ensureBoostAd is CreateCampaign's ad step for a boost: the one PAUSED ad promoting the post. In a
// reused ad set an ad already promoting the post is returned instead, so a retry adds none.
//
// An error is fatal: errLookupConflict (the reused ad set holds something else, and this call created
// nothing), any other failed lookup, or the caller's context ending. A creative or ad Meta refused, or
// did not confirm, is recorded in steps with a nil ad, as a variant's is.
func (c *Client) ensureBoostAd(ctx context.Context, in CampaignInput, campaignID, adSetID string, adSetReused bool, steps *[]string) (*AdResult, error) {
	ref := boostRefOf(in)
	if adSetReused {
		ad, err := c.findBoostAd(ctx, adSetID, ref)
		if err != nil {
			return nil, fmt.Errorf("meta boost: looking for the ad of reused ad set %s (campaign %s) failed, so no ad was created: %w", adSetID, campaignID, err)
		}
		if ad != nil {
			*steps = append(*steps, fmt.Sprintf("Ad already promotes post %s: %s (not re-created)", ref.id, ad.AdID))
			return ad, nil
		}
	}
	creativeID, adID, warning, err := c.createBoostAd(ctx, in, adSetID)
	if err == nil {
		if warning != "" {
			*steps = append(*steps, warning)
		}
		*steps = append(*steps, fmt.Sprintf("Boost ad created: %s (creative: %s) promoting post %s", adID, creativeID, ref.id))
		return &AdResult{Variant: 1, AdID: adID, CreativeID: creativeID}, nil
	}
	orphan := ""
	if creativeID != "" {
		orphan = fmt.Sprintf(" (orphaned creative: %s)", creativeID)
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("meta campaign aborted while creating the boost ad (campaign %s created, PAUSED)%s: %w", campaignID, orphan, ctx.Err())
	}
	detail := stepSafeErrText(err, 300)
	if adOutcomeUnclear(err) {
		*steps = append(*steps, fmt.Sprintf("Boost ad/creative creation outcome UNCONFIRMED; it may have been created — verify in Meta Ads Manager before recreating%s: %s", orphan, detail))
		return nil, nil
	}
	*steps = append(*steps, fmt.Sprintf("Boost ad failed%s: %s", orphan, detail),
		"No ads could be created — create them manually in Meta Ads Manager")
	return nil, nil
}

// createBoostAd creates the creative and its ad. The creative is read back in between, since Meta may
// answer with an existing creative of the post: one that names another post, or cannot be shown to name
// this one, stops the ad, and one whose url_tags are not this campaign's is a warning.
func (c *Client) createBoostAd(ctx context.Context, in CampaignInput, adSetID string) (creativeID, adID, warning string, err error) {
	body := boostCreativeBody(in, c.account.PageID)
	path := "/" + c.account.AccountID + "/adcreatives"
	if creativeID, err = c.createForID(ctx, path, body); err != nil {
		return "", "", "", err
	}
	if validateGraphObjectID(creativeID) != nil {
		return "", "", "", &transportError{Method: http.MethodPost, Path: path, Err: errors.New("the answer has no canonical creative id")}
	}
	if warning, err = c.checkBoostCreative(ctx, creativeID, boostRefOf(in), boostURLTags(in)); err != nil {
		return creativeID, "", "", err
	}
	if adID, err = c.createCreativeAd(ctx, in, adSetID, creativeID, 0); err != nil {
		return creativeID, "", "", err
	}
	if ValidateAdID(adID) != nil {
		return creativeID, "", "", &transportError{Method: http.MethodPost, Path: "/" + c.account.AccountID + "/ads", Err: errors.New("the answer has no canonical ad id")}
	}
	return creativeID, adID, warning, nil
}

// checkBoostCreative reads creativeID back; see createBoostAd. Neither the warning nor the error quotes
// anything Meta sent.
func (c *Client) checkBoostCreative(ctx context.Context, creativeID string, ref boostRef, tags string) (warning string, err error) {
	raw, err := c.getChecked(ctx, "/"+creativeID+"?fields=id,"+ref.field+",url_tags")
	var node boostCreativeNode
	if err != nil || json.Unmarshal(raw, &node) != nil || node.ID != creativeID || node.post(ref) == "" {
		return "", errors.New("the creative could not be read back to confirm that it promotes the post, so no ad was created")
	}
	if node.post(ref) != ref.id {
		return "", errors.New("the creative Meta answered with promotes another post, so no ad was created")
	}
	got, gerr := url.ParseQuery(node.URLTags)
	want, werr := url.ParseQuery(tags)
	if node.URLTags != tags && (gerr != nil || werr != nil || got.Encode() != want.Encode()) {
		return fmt.Sprintf("Warning: Meta answered with creative %s, whose UTM parameters are not this campaign's — clicks would be attributed wrongly; correct its URL parameters in Meta Ads Manager before activating", creativeID), nil
	}
	return "", nil
}

// findBoostAd returns the ad of adSetID when it is the only one and promotes ref, nil when the ad set
// is empty, and errLookupConflict when it holds anything else.
func (c *Client) findBoostAd(ctx context.Context, adSetID string, ref boostRef) (*AdResult, error) {
	path := "/" + adSetID + "/ads?fields=" + url.QueryEscape("id,status,creative{id,"+ref.field+"}") + "&limit=2"
	raw, err := c.getChecked(ctx, path)
	if err != nil {
		return nil, errors.Join(errLookupAmbiguous, err)
	}
	page, err := decodePage(raw, path)
	if err != nil {
		return nil, errors.Join(errLookupAmbiguous, err)
	}
	rows := *page.Data
	switch {
	case len(rows) > 1:
		return nil, fmt.Errorf("it holds more than one ad: %w", errLookupConflict)
	case page.Paging.Next != "":
		return nil, fmt.Errorf("its ads were not all listed: %w", errLookupAmbiguous)
	case len(rows) == 0:
		return nil, nil
	}
	var ad struct {
		ID       string            `json:"id"`
		Status   string            `json:"status"`
		Creative boostCreativeNode `json:"creative"`
	}
	if json.Unmarshal(rows[0], &ad) != nil || ValidateAdID(ad.ID) != nil || validateGraphObjectID(ad.Creative.ID) != nil {
		return nil, fmt.Errorf("its ad is not of the expected shape: %w", errLookupAmbiguous)
	}
	if ad.Creative.post(ref) != ref.id {
		return nil, fmt.Errorf("its ad %s does not promote post %s: %w", ad.ID, ref.id, errLookupConflict)
	}
	if ad.Status != StatusPaused && ad.Status != StatusActive {
		return nil, fmt.Errorf("its ad %s is neither paused nor active: %w", ad.ID, errLookupConflict)
	}
	return &AdResult{Variant: 1, AdID: ad.ID, CreativeID: ad.Creative.ID}, nil
}
