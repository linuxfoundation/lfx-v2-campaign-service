// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// Meta carousel ads (#550 gap 10).
//
// metaConfig.format "carousel" replaces one ad per variant with ONE ad whose cards are the variants,
// in order: object_story_spec.link_data.child_attachments (Ad Creative Link Data
// `child_attachments`, "2-10 cards"). Each card carries its variant's image (`picture` for an
// imageUrl, `image_hash` for a stored asset uploaded through the same per-campaign /adimages
// cache), its headline as `name`, its description, its own UTM-tagged link (utm_content=variant-N)
// and the call-to-action button. That link opens the registration page, or the card's own linkUrl
// (#1032). The ad's message is variant 1's primaryText (a carousel has one),
// and link_data.link — the destination of the end card and of the message — is the registration page
// with card 1's UTM parameters, whatever card 1 opens.
// Meta's default card ordering (multi_share_optimized) is left as Meta sets it.
//
// A card may play a stored MP4 instead (#1144): `video_id` with one thumbnail, `image_hash` for its own
// stored image, else `picture` for the one Meta generates. prepareVideos uploads the videos and waits for
// them, after the ad set and before the creative, as for a video ad. The ad needs every card, so the
// stored images are uploaded first: one that fails leaves no video behind, as a video upload is not
// content-addressed.
//
// With an Instant Form (#1166) the form is on the ad's button and on every card's, in place of the links
// there (withCarouselLeadForm). Its cards are images and open no page of their own.
//
// The ad set, budget, targeting and objectives are unchanged; only the creative step differs, and
// the result records AdCount 1, Format "carousel" and the per-card image hashes and video ids.

// Creative formats of metaConfig.format.
const (
	FormatSingle   = "single"
	FormatCarousel = "carousel"
)

// Carousel card bounds (Ad Creative Link Data child_attachments: 2-10).
const (
	MinCarouselCards = 2
	MaxCarouselCards = 10
)

// NormalizeFormat returns the creative format to build: FormatSingle for an empty or blank value,
// else the lower-cased value when it is single, carousel or boost (boost.go). Anything else is a refusal
// raised before any request. It does not list boost, whose own flag may be off.
func NormalizeFormat(format string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(format))
	switch v {
	case "":
		return FormatSingle, nil
	case FormatSingle, FormatCarousel, FormatBoost:
		return v, nil
	}
	return "", creativeOptionInvalid("format", "%s is not one of %s, %s", domain.CallerValue(format), FormatSingle, FormatCarousel)
}

// carouselInvalid refuses a carousel config before any request (400, PreflightRefusal).
func carouselInvalid(field, format string, args ...any) error {
	return domain.WrapPreflightRefusal(fmt.Errorf("%w: metaConfig.%s: %s", domain.ErrCreateConfigInvalid, field, fmt.Sprintf(format, args...)))
}

// ValidateCarousel checks variants as the cards of one carousel ad: 2-10 cards, each with an image
// (imageUrl, or imageAssetId / resolved bytes) or a video (#1144), and one message — variant 1's
// primaryText, which every later card leaves empty or repeats verbatim (nothing is silently
// dropped). Copy limits, the image URL rules, the url/asset exclusion and the video rules
// (ValidateVideoVariant) are the per-variant checks CreateCampaign already applies.
func ValidateCarousel(variants []AdVariant) error {
	if n := len(variants); n < MinCarouselCards || n > MaxCarouselCards {
		return carouselInvalid("format", "a carousel needs %d to %d variants, one per card; got %d", MinCarouselCards, MaxCarouselCards, n)
	}
	message := strings.TrimSpace(variants[0].PrimaryText)
	if message == "" {
		return carouselInvalid("variants[0].primaryText", "a carousel's message is variant 1's primaryText, which is required")
	}
	for i, v := range variants {
		if !variantHasVideo(v) && strings.TrimSpace(v.ImageURL) == "" && strings.TrimSpace(v.ImageAssetID) == "" && len(v.ImageBytes) == 0 {
			return carouselInvalid(fmt.Sprintf("variants[%d]", i), "a carousel card needs an image (imageUrl or imageAssetId) or, where enabled, a video (videoAssetId)")
		}
		if i > 0 {
			if p := strings.TrimSpace(v.PrimaryText); p != "" && p != message {
				return carouselInvalid(fmt.Sprintf("variants[%d].primaryText", i), "a carousel has one message, variant 1's primaryText; leave the other cards' primaryText empty or identical")
			}
		}
	}
	return nil
}

// CheckCardLinks refuses a linkUrl (#1032) on a variant that is not a carousel card, and one that is
// not an absolute https URL without credentials: the rules of the registration URL it stands in for.
// The URL is never quoted, as it may carry a secret. A blank one is absent.
func CheckCardLinks(format string, variants []AdVariant) error {
	f, err := NormalizeFormat(format)
	if err != nil {
		return err
	}
	for i, v := range variants {
		if strings.TrimSpace(v.LinkURL) == "" {
			continue
		}
		field := fmt.Sprintf("variants[%d].linkUrl", i)
		if f != FormatCarousel {
			return carouselInvalid(field, "only a carousel card takes its own link; set format %s or omit it", FormatCarousel)
		}
		if err := validateRegistrationURL(v.LinkURL); err != nil {
			return carouselInvalid(field, "%s", strings.TrimPrefix(err.Error(), "registration URL "))
		}
	}
	return nil
}

// cardLink is the UTM-tagged link card i opens: its own linkUrl, else the registration page.
func cardLink(in CampaignInput, i int) string {
	if own := strings.TrimSpace(in.Variants[i].LinkURL); own != "" {
		in.RegistrationURL = own
	}
	return buildUTMURL(in, i)
}

// CheckCarouselLeadForm refuses a card that a carousel with an Instant Form cannot have (#1166): a
// video, or a page of its own. Meta's Lead Ads guide shows neither. Without a form it refuses nothing.
func CheckCarouselLeadForm(leadFormID string, variants []AdVariant) error {
	if strings.TrimSpace(leadFormID) == "" {
		return nil
	}
	for i, v := range variants {
		if variantHasVideo(v) {
			return carouselInvalid(fmt.Sprintf("variants[%d].videoAssetId", i), "a carousel with leadFormId takes only image cards; use an image or omit leadFormId")
		}
		if strings.TrimSpace(v.LinkURL) != "" {
			return carouselInvalid(fmt.Sprintf("variants[%d].linkUrl", i), "every card of a carousel with leadFormId opens the form; omit linkUrl or leadFormId")
		}
	}
	return nil
}

// checkCarouselCardsResolved is the client's own check that every card reaches the creative with
// an image, an imageUrl or the bytes the dispatcher resolved from its imageAssetId, or with a video's
// bytes and those of any thumbnail it names. It runs only in CreateCampaign, after resolution (ValidateCarousel also runs before it, in PreflightCreate).
func checkCarouselCardsResolved(variants []AdVariant) error {
	for i, v := range variants {
		if variantHasVideo(v) {
			if err := ValidateVideoVariant(i, v); err != nil {
				return err
			}
			continue
		}
		if strings.TrimSpace(v.ImageURL) == "" && len(v.ImageBytes) == 0 {
			return carouselInvalid(fmt.Sprintf("variants[%d].imageAssetId", i), "the card image was not resolved to stored bytes")
		}
	}
	return nil
}

// carouselCreativeName is the carousel creative's name; CreateCampaign bounds it up front.
func carouselCreativeName(eventName string) string {
	return fmt.Sprintf("%s - Carousel", strings.TrimSpace(eventName))
}

// carouselStorySpec builds the carousel ad's object_story_spec from its cards (each already carrying
// its image), the shared message and the ad link.
func carouselStorySpec(pageID, link, message string, cards []map[string]any) map[string]any {
	return map[string]any{
		"page_id": pageID,
		"link_data": map[string]any{
			"link":              link,
			"message":           message,
			"child_attachments": cards,
		},
	}
}

// carouselAd is what createCarouselAd made, as far as it got. The slices are in card order, with "" for a
// card that has none. videoIDs and thumbnails (the URLs of Meta's own) are nil without a video card.
type carouselAd struct {
	adID, creativeID             string
	hashes, videoIDs, thumbnails []string
}

// videosCutShortError marks a carousel whose caller went away while its videos were being prepared.
type videosCutShortError struct{ err error }

func (e *videosCutShortError) Error() string { return e.err.Error() }
func (e *videosCutShortError) Unwrap() error { return e.err }

// prepareCardVideos has prepareVideos upload the cards' videos and wait for them. One unusable video
// stops the ad, so every failed card is named in one *videoStageError; the other videos stay in the ad
// account, their ids in videoIDs, for the ad to be built by hand.
func (c *Client) prepareCardVideos(ctx context.Context, variants []AdVariant, uploads *uploadCache, steps *[]string, videoIDs map[string]string) (map[int]preparedVideo, error) {
	videos, err := c.prepareVideos(ctx, variants, uploads, steps, videoIDs)
	if err != nil {
		return nil, &videosCutShortError{err: err}
	}
	var failed []string
	ambiguous := false
	for i := range variants {
		verr := videos[i].err
		if verr == nil {
			continue
		}
		failed = append(failed, fmt.Sprintf("card %d: %s", i+1, verr.Error()))
		var stage *videoStageError
		ambiguous = ambiguous || (errors.As(verr, &stage) && stage.ambiguous)
	}
	if len(failed) > 0 {
		return nil, &videoStageError{msg: strings.Join(failed, "; "), ambiguous: ambiguous}
	}
	return videos, nil
}

// createCarouselAd uploads every stored card image (through the per-campaign cache), a video card's
// thumbnail included, then prepares the videos (prepareCardVideos), then creates the one carousel
// creative and its ad. An image upload failure is an *uploadStageError naming the card, and an unusable
// video a *videoStageError: no creative or ad request was sent. A creative created before the ad
// failed is returned with the error, as createVariantAd does.
func (c *Client) createCarouselAd(ctx context.Context, in CampaignInput, adSetID string, uploads *uploadCache, steps *[]string, videoIDs map[string]string) (ad carouselAd, err error) {
	cta := in.CallToAction
	if cta == "" {
		cta = DefaultCallToAction
	}
	ad.hashes = make([]string, len(in.Variants))
	hasImage, hasVideo := false, false
	for i, v := range in.Variants {
		hasImage, hasVideo = hasImage || !variantHasVideo(v), hasVideo || variantHasVideo(v)
		if len(v.ImageBytes) == 0 {
			continue
		}
		if ad.hashes[i], err = uploads.upload(ctx, c, v.ImageBytes, v.ImageMIME); err != nil {
			return ad, &uploadStageError{variant: i + 1, err: err}
		}
	}
	var videos map[int]preparedVideo
	if hasVideo {
		if videos, err = c.prepareCardVideos(ctx, in.Variants, uploads, steps, videoIDs); err != nil {
			return ad, err
		}
		ad.videoIDs, ad.thumbnails = make([]string, len(in.Variants)), make([]string, len(in.Variants))
	}
	cards := make([]map[string]any, 0, len(in.Variants))
	for i, v := range in.Variants {
		link := cardLink(in, i)
		card := map[string]any{
			"link": link,
			"name": v.Headline,
			"call_to_action": map[string]any{
				"type":  cta,
				"value": map[string]any{"link": link},
			},
		}
		if v.Description != "" {
			card["description"] = v.Description
		}
		picture := strings.TrimSpace(v.ImageURL)
		if variantHasVideo(v) {
			ad.videoIDs[i], ad.thumbnails[i] = videos[i].videoID, videos[i].thumbnail
			card["video_id"], picture = videos[i].videoID, videos[i].thumbnail
		}
		if ad.hashes[i] != "" {
			card["image_hash"] = ad.hashes[i]
		} else {
			card["picture"] = picture
		}
		cards = append(cards, card)
	}

	spec := carouselStorySpec(c.account.PageID, buildUTMURL(in, 0), strings.TrimSpace(in.Variants[0].PrimaryText), cards)
	if in.LeadFormID != "" {
		withCarouselLeadForm(spec, cta, in.LeadFormID)
	}
	creativeBody := map[string]any{
		"name":              carouselCreativeName(in.EventName),
		"object_story_spec": spec,
	}
	if in.InstagramUserID != "" {
		creativeBody["instagram_user_id"] = in.InstagramUserID
	}
	// The Advantage+ creative features and multi-advertiser ads (#831), for the media the cards carry.
	applyCreativeEnrollment(creativeBody, in.CreativeEnrollment, hasImage, hasVideo)
	c.optOutCatalogProducts(creativeBody)
	applyPartner(creativeBody, in)
	var creativeResp createResponse
	if err = c.doCreate(ctx, "/"+c.account.AccountID+"/adcreatives", creativeBody, &creativeResp); err != nil {
		return ad, err
	}
	if creativeResp.ID == "" {
		return ad, &transportError{Method: http.MethodPost, Path: "/" + c.account.AccountID + "/adcreatives", Err: fmt.Errorf("creative creation returned no ID")}
	}
	ad.creativeID = creativeResp.ID
	var adResp createResponse
	if err = c.doCreate(ctx, "/"+c.account.AccountID+"/ads", map[string]any{
		"name":     fmt.Sprintf("%s - Carousel Ad", in.EventName),
		"adset_id": adSetID,
		"creative": map[string]any{"creative_id": creativeResp.ID},
		"status":   "PAUSED",
	}, &adResp); err != nil {
		return ad, err
	}
	if adResp.ID == "" {
		return ad, &transportError{Method: http.MethodPost, Path: "/" + c.account.AccountID + "/ads", Err: fmt.Errorf("ad creation returned no ID")}
	}
	ad.adID = adResp.ID
	return ad, nil
}

// scrubCarouselErr renders err for a persisted Step with every card's image URL and own link, and each of
// thumbnails (the video thumbnail URLs Meta generated, which it signs), redacted,
// exactly as scrubURLFromErr does for one variant: when any card URL carries a query or fragment (where a
// pre-signed URL keeps its signature) the upstream text is withheld altogether.
func scrubCarouselErr(err error, variants []AdVariant, thumbnails []string) string {
	msg := stepSafeErrText(err, len(err.Error()))
	type cardURL struct{ what, raw string }
	var urls []cardURL
	for _, v := range variants {
		urls = append(urls, cardURL{"image URL", v.ImageURL}, cardURL{"link", v.LinkURL})
	}
	for _, t := range thumbnails {
		urls = append(urls, cardURL{"thumbnail URL", t})
	}
	for _, u := range urls {
		raw := strings.TrimSpace(u.raw)
		if raw == "" {
			continue
		}
		if urlHasSecretMaterial(raw) {
			return "(message withheld: a card " + u.what + " carries credentials that upstream text may echo)"
		}
		msg = strings.ReplaceAll(msg, raw, redactURL(raw))
	}
	return truncate(msg, 300)
}

// carouselFailureStep records the carousel ad's failure in Steps, worded as the per-variant loop
// words a variant's (video, upload stage, UNCONFIRMED, definite failure).
func carouselFailureStep(err error, ad carouselAd, variants []AdVariant) string {
	var vse *videoStageError
	if errors.As(err, &vse) {
		msg := fmt.Sprintf("Carousel ad failed, so no creative or ad was created: %s", vse.msg)
		if vse.ambiguous {
			msg += " (re-dispatching will NOT recreate this ad: the campaign persists as created_degraded and is reused as-is, so create it in Meta Ads Manager)"
		}
		return msg
	}
	detail := scrubCarouselErr(err, variants, ad.thumbnails)
	var upErr *uploadStageError
	if errors.As(err, &upErr) {
		msg := fmt.Sprintf("Carousel ad failed: card %d image upload did not complete, so no creative or ad was created: %s", upErr.variant, detail)
		if createOutcomeAmbiguous(upErr.err) {
			msg += " (the library image upload may have landed; it is content-addressed, so it needs no cleanup — but re-dispatching will NOT recreate this ad: the campaign persists as created_degraded and is reused as-is, so create it in Meta Ads Manager)"
		}
		return msg
	}
	orphan := ""
	if ad.creativeID != "" {
		orphan = fmt.Sprintf(" (orphaned creative: %s)", ad.creativeID)
	}
	if adOutcomeUnclear(err) {
		return fmt.Sprintf("Carousel ad/creative creation outcome UNCONFIRMED; it may have been created — verify in Meta Ads Manager before recreating%s: %s", orphan, detail)
	}
	return fmt.Sprintf("Carousel ad failed%s: %s", orphan, detail)
}
