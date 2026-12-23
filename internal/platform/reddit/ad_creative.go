// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// ---------------------------------------------------------------------------
// Change one ad's creative after create (cs#945)
//
// Reddit Ads API v3 marks an ad's post_id and click_url writable on PATCH /ads/{id}
// (components_schema_ad_patch; the ad's type is immutable). An ad shows the post it points at, so
// its creative is changed by AUTHORING A NEW promoted post through the create's authorPromotedPost
// (headline, image, call to action, destination) and then pointing the ad at it with ONE PATCH
// {post_id[, click_url]}. The new post is ALWAYS an IMAGE post with comments off and no display
// URL, whatever the original create set (allowComments, displayUrl, a video or carousel post): those
// are not carried over. The old post is left as it is: it is not deleted, and other ads may still
// use it (a split create points the ads of every ad group at the same post).
//
// ORDER: every input is validated (ValidateAdCreative) before any request; the ad is read with the
// levers' top-level GET /ads/{id} and its account check (GetAdStatus) before anything is written;
// then the post is authored, then the ad is PATCHed. Nothing is retried that could author a second
// post. If the PATCH fails after the post was authored, AdCreativeError says the new post exists
// and the ad still shows (or, unconfirmed, may still show) the old one: never a success.
//
// UNVERIFIED LIVE: the PATCH shape is built from the published schema. REDDIT_AD_CREATIVE_UPDATE_ENABLED
// keeps the lever off until a probe on a paused test campaign (GET the ad, PATCH post_id, GET
// again) confirms Reddit applies it. The probe must include a video- or carousel-post ad, to learn
// whether Reddit lets such an ad point at an image post.
// ---------------------------------------------------------------------------

// Request field names an AdCreative refusal names.
const (
	FieldCreativeHeadline     = "headline"
	FieldCreativeCallToAction = "call_to_action"
	FieldCreativeImageURL     = "image_url"
	FieldCreativeImageAssetID = "image_asset_id"
	FieldCreativeClickURL     = "click_url"
)

// AdCreative is the new creative for one ad. Exactly one of ImageURL and ImageURLSource is set:
// ImageURLSource is a stored asset's late signed URL (the create's ImageURLSource contract: called
// immediately before the post request, never logged or persisted). CallToAction empty defaults to
// defaultRedditCTA. ClickURL empty keeps the ad's current click_url as the new post's destination
// and sends no click_url; set, it is the new post's destination AND the ad's new click_url, sent
// as given (no UTM parameters are added).
type AdCreative struct {
	Headline       string
	CallToAction   string
	ImageURL       string
	ImageURLSource func(ctx context.Context) (string, error)
	ClickURL       string
}

// ValidateAdCreative applies the create path's rules to a new creative and returns it normalized
// (trimmed, the call to action as Reddit's exact label). It sends nothing. The headline is
// required — there is no event name to fall back to — and at most maxRedditHeadlineRunes
// characters; the call to action is one of Reddit's labels; the image is a URL validateImageURL
// accepts or a source, never both; a click URL is one validateRegistrationURL accepts. Refusals
// are domain.PreflightRefusal with fixed sentences: no URL is echoed (it may carry a secret), and
// the call to action only through domain.CallerValue.
func ValidateAdCreative(cr AdCreative) (AdCreative, error) {
	out := AdCreative{ImageURLSource: cr.ImageURLSource}
	out.Headline = strings.TrimSpace(cr.Headline)
	if out.Headline == "" {
		return AdCreative{}, domain.PreflightRefusalf("%s is required: it is the new promoted post's headline", FieldCreativeHeadline)
	}
	if n := utf8.RuneCountInString(out.Headline); n > maxRedditHeadlineRunes {
		return AdCreative{}, domain.PreflightRefusalf("%s is too long: %d characters (max %d)", FieldCreativeHeadline, n, maxRedditHeadlineRunes)
	}
	cta := strings.TrimSpace(cr.CallToAction)
	switch canonical, ok := redditCTAs[strings.ToUpper(cta)]; {
	case cta == "":
		out.CallToAction = defaultRedditCTA
	case ok:
		out.CallToAction = canonical
	default:
		return AdCreative{}, domain.PreflightRefusalf("invalid Reddit %s %s: must be one of %s", FieldCreativeCallToAction, domain.CallerValue(cr.CallToAction), redditCTAList())
	}
	out.ImageURL = strings.TrimSpace(cr.ImageURL)
	switch {
	case out.ImageURL != "" && cr.ImageURLSource != nil:
		return AdCreative{}, domain.PreflightRefusalf("supply exactly one of %s or %s, not both", FieldCreativeImageURL, FieldCreativeImageAssetID)
	case out.ImageURL == "" && cr.ImageURLSource == nil:
		return AdCreative{}, domain.PreflightRefusalf("supply exactly one of %s or %s: the new promoted post needs an image", FieldCreativeImageURL, FieldCreativeImageAssetID)
	case out.ImageURL != "" && validateImageURL(out.ImageURL) != nil:
		return AdCreative{}, domain.PreflightRefusalf("%s must be a public absolute http or https URL with a host and no embedded credentials", FieldCreativeImageURL)
	}
	out.ClickURL = strings.TrimSpace(cr.ClickURL)
	if out.ClickURL != "" && validateRegistrationURL(out.ClickURL) != nil {
		return AdCreative{}, domain.PreflightRefusalf("%s must be an absolute http or https URL with a host, a well-formed query and no embedded credentials", FieldCreativeClickURL)
	}
	return out, nil
}

// AdCreativeResult is a creative change Reddit confirmed: the ad now points at PostID.
// PreviousPostID is the post_id the pre-write read observed (empty when Reddit reported none).
// ClickURLChanged is true when a new click_url was sent with the post.
type AdCreativeResult struct {
	PostID          string
	PreviousPostID  string
	ClickURLChanged bool
}

// AdCreativeError is a ChangeAdCreative failure at or after its first WRITE, so something may
// exist that the caller must be told about:
//
//   - PostID set: the new post WAS authored and the ad's PATCH failed. The post exists, attached to
//     no ad; AdUnconfirmed false means Reddit refused the PATCH and the ad still shows its old post,
//     true means the PATCH's outcome is unknown and the ad may show either.
//   - PostID empty, PostUnconfirmed true: authoring the post had an unknown outcome, so a post may
//     exist; the ad was not touched.
//
// A definite refusal of the post itself is NOT an AdCreativeError: nothing exists and nothing was
// changed.
type AdCreativeError struct {
	PostID          string
	PostUnconfirmed bool
	AdUnconfirmed   bool
	err             error
}

func (e *AdCreativeError) Error() string {
	switch {
	case e.PostID != "" && e.AdUnconfirmed:
		return fmt.Sprintf("reddit: the new post %s exists, but pointing the ad at it is UNCONFIRMED (the ad may still show the old one): %v", e.PostID, e.err)
	case e.PostID != "":
		return fmt.Sprintf("reddit: the new post %s exists, but Reddit refused to point the ad at it, so the ad still shows the old one: %v", e.PostID, e.err)
	default:
		return fmt.Sprintf("reddit: authoring the new post is UNCONFIRMED (a post may exist); the ad was not changed: %v", e.err)
	}
}

func (e *AdCreativeError) Unwrap() error { return e.err }

// errAdNotRead refuses a ChangeAdCreative whose ad was not read by GetAdStatus on this client:
// without that read the ad's account was never checked.
var errAdNotRead = errors.New("reddit: the ad must be read before its creative is changed")

// ChangeAdCreative points the ad that st was read from at a NEW promoted post authored from cr,
// and moves its click_url when cr.ClickURL is set. st must come from GetAdStatus on this client —
// its account check is this write's — or nothing is sent. cr must already have passed
// ValidateAdCreative (it is checked again; nothing is sent when it fails).
//
// The new post's destination is cr.ClickURL, or else the ad's current click_url, so post and ad
// agree on the destination as the create makes them; an ad reporting no usable click_url with no
// cr.ClickURL is refused (domain.PreflightRefusal) before any write. A stored asset's late URL is
// obtained here, immediately before the post request.
//
// Outcomes: (*AdCreativeResult, nil) when Reddit confirmed the PATCH; a plain error when nothing
// was written or the post was definitely refused (nothing exists, nothing changed); an
// *AdCreativeError otherwise (see its documentation). The PATCH converges when repeated, so a 429
// on it is retried, and any failure after a retried 429 is UNCONFIRMED (retriedUnconfirmedError).
func (c *Client) ChangeAdCreative(ctx context.Context, st *EntityStatus, cr AdCreative) (*AdCreativeResult, error) {
	if st == nil || st.path == "" || st.entity != entityAds {
		return nil, errAdNotRead
	}
	cr, err := ValidateAdCreative(cr)
	if err != nil {
		return nil, err
	}
	accountID := strings.TrimSpace(c.account.AccountID)
	if accountID == "" || !accountIDRe.MatchString(accountID) {
		return nil, fmt.Errorf("reddit: change ad %s creative: %w", st.ID, ErrInvalidAccountID)
	}
	destination := cr.ClickURL
	if destination == "" {
		destination = st.clickURL
		if destination == "" || validateRegistrationURL(destination) != nil {
			return nil, domain.PreflightRefusalf("Reddit reports no usable click URL on this ad for the new post to point at; supply %s", FieldCreativeClickURL)
		}
	}
	imageURL := cr.ImageURL
	if cr.ImageURLSource != nil {
		late, lerr := cr.ImageURLSource(ctx)
		if lerr != nil {
			return nil, fmt.Errorf("obtain the promoted-post image URL: %w", lerr)
		}
		late = strings.TrimSpace(late)
		if err := validateImageURL(late); err != nil {
			return nil, err
		}
		imageURL = late
	}

	postID, err := c.authorPromotedPost(ctx, accountID, promotedPostSpec{
		Headline:       cr.Headline,
		CallToAction:   cr.CallToAction,
		DestinationURL: destination,
		Media:          promotedPostMedia{Type: postTypeImage, MediaURL: imageURL},
	})
	if err != nil {
		err = fmt.Errorf("reddit: author the new post for ad %s: %w", st.ID, err)
		if IsOutcomeUnconfirmed(err) {
			return nil, &AdCreativeError{PostUnconfirmed: true, err: err}
		}
		return nil, err
	}
	if !accountIDRe.MatchString(postID) {
		// A 2xx naming an id no Reddit post id looks like: the post MAY exist, but it cannot be
		// addressed or reported, so the ad is not pointed at it.
		return nil, &AdCreativeError{PostUnconfirmed: true, err: fmt.Errorf("reddit: author the new post for ad %s: the response named a malformed post id (%d bytes)", st.ID, len(postID))}
	}

	data := map[string]any{"post_id": postID}
	if cr.ClickURL != "" {
		data["click_url"] = cr.ClickURL
	}
	_, retries, perr := c.requestCounted(ctx, http.MethodPatch, st.path, map[string]any{"data": data})
	if perr != nil {
		perr = fmt.Errorf("reddit: point ad %s at the new post: %w", st.ID, perr)
		unconfirmed := IsOutcomeUnconfirmed(perr)
		if retries > 0 && !unconfirmed {
			perr = &retriedUnconfirmedError{what: "ad creative", retries: retries, err: perr}
			unconfirmed = true
		}
		return nil, &AdCreativeError{PostID: postID, AdUnconfirmed: unconfirmed, err: perr}
	}
	return &AdCreativeResult{PostID: postID, PreviousPostID: st.PostID, ClickURLChanged: cr.ClickURL != ""}, nil
}
