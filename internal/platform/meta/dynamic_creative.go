// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// Dynamic creative (#1154): ONE ad that carries several images, primary texts, headlines and
// descriptions, from which Meta picks the combination each person sees. Meta's pages, read 2026-12-24:
//
//   - Dynamic Creative
//     (https://developers.facebook.com/documentation/ads-commerce/marketing-api/ad-creative/asset-feed-spec/dynamic-creative):
//     the ad set has is_dynamic_creative true, OUTCOME_SALES and OUTCOME_LEADS need the
//     OFFSITE_CONVERSIONS goal, and an ad set holds one such ad. That ad cannot be deleted or archived;
//     its ad set can.
//   - Asset Feed Spec options (the same path, ending in /asset-feed-spec/options): the asset_feed_spec
//     fields and limits below, 30 assets in all. One create sends at most 27 (10 images, 5 of each text,
//     one link and one button), so the total needs no check. An image is named by hash or by url. The page
//     also says images "should be included in the ad account's image library", which an imageUrl may not be.
//
// The pages do not mention Instant Forms or degrees_of_freedom_spec. Not verified against a live ad account.

// Limits of a dynamic creative. Texts are counted in characters.
const (
	MaxDynamicImages        = 10
	MaxDynamicTexts         = 5
	maxDynamicPrimaryText   = 1024
	maxDynamicHeadlineChars = 255 // descriptions too
)

// DynamicCreative is metaConfig.dynamicCreative. It takes the place of metaConfig.variants.
type DynamicCreative struct {
	Images       []DynamicImage `json:"images"`
	PrimaryTexts []string       `json:"primaryTexts"`
	Headlines    []string       `json:"headlines"`
	// Descriptions may be empty; Meta then takes the text from the linked page.
	Descriptions []string `json:"descriptions,omitempty"`
}

// DynamicImage is one image, by exactly one of the two ways AdVariant takes one. The dispatcher sets
// ImageBytes and ImageMIME from ImageAssetID.
type DynamicImage struct {
	ImageURL     string `json:"imageUrl,omitempty"`
	ImageAssetID string `json:"imageAssetId,omitempty"`
	ImageBytes   []byte `json:"-"`
	ImageMIME    string `json:"-"`
}

// ImageVariants returns the images as variants, for the dispatcher's stored-asset resolver.
func (d *DynamicCreative) ImageVariants() []AdVariant {
	out := make([]AdVariant, len(d.Images))
	for i, img := range d.Images {
		out[i] = AdVariant{ImageURL: img.ImageURL, ImageAssetID: img.ImageAssetID}
	}
	return out
}

// WithResolvedImages returns a copy of d carrying the bytes of resolved, ImageVariants' result after
// resolution.
func (d *DynamicCreative) WithResolvedImages(resolved []AdVariant) *DynamicCreative {
	out := *d
	out.Images = make([]DynamicImage, len(d.Images))
	for i, img := range d.Images {
		img.ImageBytes, img.ImageMIME = resolved[i].ImageBytes, resolved[i].ImageMIME
		out.Images[i] = img
	}
	return &out
}

func dynamicInvalid(field, format string, args ...any) error {
	return creativeOptionInvalid("dynamicCreative"+field, format, args...)
}

// NormalizeDynamicCreative returns in.DynamicCreative with its values trimmed, nil when there is none.
// It refuses, before any request, one on a campaign that does not optimize for website conversions,
// beside an input that makes another kind of ad, or outside Meta's limits.
func NormalizeDynamicCreative(in CampaignInput) (*DynamicCreative, error) {
	d := in.DynamicCreative
	if d == nil {
		return nil, nil
	}
	objective := defaultObjective(strings.ToLower(strings.TrimSpace(in.Objective)))
	format, goal := strings.TrimSpace(in.Format), strings.TrimSpace(in.OptimizationGoal)
	for _, r := range []struct {
		set  bool
		text string
	}{
		{len(in.Variants) > 0, "cannot be combined with variants: its one ad takes every image and text from dynamicCreative, and Meta allows one such ad per ad set; omit variants"},
		{format != "" && !strings.EqualFold(format, FormatSingle), "makes one single-image ad; omit format"},
		{in.BoostPost != "", "cannot be combined with boostPost; an existing post keeps its own content"},
		{in.BoostInstagramMedia != "", "cannot be combined with boostInstagramMedia; an existing post keeps its own content"},
		{strings.TrimSpace(in.LeadFormID) != "", "cannot be combined with leadFormId; Meta does not document an Instant Form on such an ad"},
		{strings.EqualFold(strings.TrimSpace(in.CreativeEnrollment), EnrollOptIn), "cannot be combined with advantageCreative; omit it"},
		{objective != "conversions" && !IsWebsiteLeads(objective, in.ConversionEvent, in.CustomConversionID),
			"needs the conversions objective, or leads with a conversionEvent or customConversionId"},
		{goal != "" && !strings.EqualFold(goal, "OFFSITE_CONVERSIONS"), "needs the OFFSITE_CONVERSIONS optimization goal; omit optimizationGoal"},
	} {
		if r.set {
			return nil, dynamicInvalid("", "%s", r.text)
		}
	}
	out := &DynamicCreative{}
	var err error
	if out.Images, err = normalizeDynamicImages(d.Images); err != nil {
		return nil, err
	}
	if out.PrimaryTexts, err = normalizeDynamicTexts("primaryTexts", d.PrimaryTexts, 1, maxDynamicPrimaryText); err != nil {
		return nil, err
	}
	if out.Headlines, err = normalizeDynamicTexts("headlines", d.Headlines, 1, maxDynamicHeadlineChars); err != nil {
		return nil, err
	}
	if out.Descriptions, err = normalizeDynamicTexts("descriptions", d.Descriptions, 0, maxDynamicHeadlineChars); err != nil {
		return nil, err
	}
	return out, nil
}

func normalizeDynamicImages(images []DynamicImage) ([]DynamicImage, error) {
	if n := len(images); n < 1 || n > MaxDynamicImages {
		return nil, dynamicInvalid(".images", "needs 1 to %d images; got %d", MaxDynamicImages, n)
	}
	out := make([]DynamicImage, len(images))
	seen := make(map[string]int, len(images))
	for i, img := range images {
		field := fmt.Sprintf(".images[%d]", i)
		img.ImageURL, img.ImageAssetID = strings.TrimSpace(img.ImageURL), strings.TrimSpace(img.ImageAssetID)
		if (img.ImageURL == "") == (img.ImageAssetID == "") {
			return nil, dynamicInvalid(field, "needs exactly one of imageAssetId and imageUrl")
		}
		if err := validateVariantImageURL(img.ImageURL); err != nil {
			return nil, dynamicInvalid(field, "%s", err)
		}
		key := img.ImageURL
		if img.ImageAssetID != "" {
			id, err := uuid.Parse(img.ImageAssetID)
			if err != nil {
				return nil, dynamicInvalid(field+".imageAssetId", "%s is not a valid asset id", domain.CallerValue(img.ImageAssetID))
			}
			key = id.String() // one asset can be spelled in several ways
		}
		if first, dup := seen[key]; dup {
			return nil, dynamicInvalid(field, "is the same image as images[%d]", first)
		}
		seen[key], out[i] = i, img
	}
	return out, nil
}

func normalizeDynamicTexts(name string, texts []string, atLeast, maxChars int) ([]string, error) {
	if n := len(texts); n < atLeast || n > MaxDynamicTexts {
		return nil, dynamicInvalid("."+name, "needs %d to %d entries; got %d", atLeast, MaxDynamicTexts, n)
	}
	out := make([]string, len(texts))
	seen := make(map[string]int, len(texts))
	for i, t := range texts {
		field := fmt.Sprintf(".%s[%d]", name, i)
		t = strings.TrimSpace(t)
		if t == "" {
			return nil, dynamicInvalid(field, "is blank")
		}
		if n := utf8.RuneCountInString(t); n > maxChars {
			return nil, dynamicInvalid(field, "is %d characters; Meta allows at most %d", n, maxChars)
		}
		if first, dup := seen[t]; dup {
			return nil, dynamicInvalid(field, "is the same text as %s[%d]", name, first)
		}
		seen[t], out[i] = i, t
	}
	return out, nil
}

// checkDynamicCreativeResolved is the client's own check of a normalized d, before any request: every
// stored image has its bytes, no two are the same file, and the creative's name fits.
func checkDynamicCreativeResolved(d *DynamicCreative, eventName string) error {
	if d == nil {
		return nil
	}
	seen := make(map[[sha256.Size]byte]int, len(d.Images))
	for i, img := range d.Images {
		if img.ImageAssetID == "" {
			continue
		}
		field := fmt.Sprintf(".images[%d]", i)
		if len(img.ImageBytes) == 0 {
			return dynamicInvalid(field, "the image was not resolved to stored bytes")
		}
		sum := sha256.Sum256(img.ImageBytes)
		if first, dup := seen[sum]; dup {
			return dynamicInvalid(field, "is the same image as images[%d]", first)
		}
		seen[sum] = i
	}
	if n := utf8.RuneCountInString(dynamicCreativeName(eventName)); n > maxCreativeNameChars {
		return domain.PreflightRefusalf("dynamic ad-creative name is %d characters; Meta allows at most %d (shorten the event name)", n, maxCreativeNameChars)
	}
	return nil
}

func dynamicCreativeName(eventName string) string {
	return strings.TrimSpace(eventName) + " - Dynamic Creative"
}

// dynamicCreativeBody is the adcreative of in.DynamicCreative. hashes are the uploaded images' in image
// order, "" for one sent by URL. As for a boost, a deployment that sets the Advantage+ creative features
// (#831) opts this creative out of them.
func dynamicCreativeBody(in CampaignInput, pageID string, hashes []string) map[string]any {
	d := in.DynamicCreative
	texts := func(list []string) []map[string]any {
		out := make([]map[string]any, len(list))
		for i, t := range list {
			out[i] = map[string]any{"text": t}
		}
		return out
	}
	images := make([]map[string]any, len(d.Images))
	for i, img := range d.Images {
		if hashes[i] != "" {
			images[i] = map[string]any{"hash": hashes[i]}
		} else {
			images[i] = map[string]any{"url": img.ImageURL}
		}
	}
	feed := map[string]any{
		"images":               images,
		"bodies":               texts(d.PrimaryTexts),
		"titles":               texts(d.Headlines),
		"link_urls":            []map[string]any{{"website_url": buildUTMURL(in, 0)}},
		"call_to_action_types": []string{in.CallToAction},
		"ad_formats":           []string{"SINGLE_IMAGE"},
	}
	if len(d.Descriptions) > 0 {
		feed["descriptions"] = texts(d.Descriptions)
	}
	story := map[string]any{"page_id": pageID}
	if in.InstagramUserID != "" {
		story["instagram_user_id"] = in.InstagramUserID
	}
	body := map[string]any{
		"name":              dynamicCreativeName(in.EventName),
		"object_story_spec": story,
		"asset_feed_spec":   feed,
	}
	applyCreativeEnrollment(body, in.CreativeEnrollment, true, false)
	applyPartner(body, in)
	return body
}

// createDynamicAd uploads the stored images through the per-campaign cache, then creates the one
// creative and its PAUSED ad. A failed upload is an *uploadStageError numbering the image: no creative
// or ad was sent. A creative created before the ad failed is returned with the error.
func (c *Client) createDynamicAd(ctx context.Context, in CampaignInput, adSetID string, uploads *uploadCache) (ad AdResult, err error) {
	ad.Variant = 1
	ad.DynamicImageHashes = make([]string, len(in.DynamicCreative.Images))
	for i, img := range in.DynamicCreative.Images {
		if len(img.ImageBytes) == 0 {
			continue
		}
		if ad.DynamicImageHashes[i], err = uploads.upload(ctx, c, img.ImageBytes, img.ImageMIME); err != nil {
			return ad, &uploadStageError{variant: i + 1, err: err}
		}
	}
	path := "/" + c.account.AccountID + "/adcreatives"
	body := dynamicCreativeBody(in, c.account.PageID, ad.DynamicImageHashes)
	c.optOutCatalogProducts(body)
	if ad.CreativeID, err = c.createForID(ctx, path, body); err != nil {
		return ad, err
	}
	if ad.CreativeID == "" {
		return ad, &transportError{Method: http.MethodPost, Path: path, Err: errors.New("creative creation returned no ID")}
	}
	ad.AdID, err = c.createCreativeAd(ctx, in, adSetID, ad.CreativeID, 0)
	return ad, err
}

// dynamicFailureSteps records a failed dynamic creative ad, worded as a variant's failure is. The
// instruction to create it by hand is given only when no ad can exist.
func dynamicFailureSteps(err error, ad AdResult, images []DynamicImage) []string {
	const byHand = "No ads could be created — create the ad manually in Meta Ads Manager"
	var up *uploadStageError
	if errors.As(err, &up) {
		return []string{fmt.Sprintf("Dynamic creative ad failed: the upload of image %d did not complete, so no creative or ad was created: %s", up.variant, scrubDynamicErr(up.err, images)), byHand}
	}
	detail := scrubDynamicErr(err, images)
	orphan := ""
	if ad.CreativeID != "" {
		orphan = fmt.Sprintf(" (orphaned creative: %s)", ad.CreativeID)
	}
	if adOutcomeUnclear(err) {
		return []string{fmt.Sprintf("Dynamic creative ad/creative creation outcome UNCONFIRMED; it may have been created — verify in Meta Ads Manager before recreating%s: %s", orphan, detail)}
	}
	return []string{fmt.Sprintf("Dynamic creative ad failed%s: %s", orphan, detail), byHand}
}

// scrubDynamicErr is scrubURLFromErr over every image sent by URL.
func scrubDynamicErr(err error, images []DynamicImage) string {
	msg := stepSafeErrText(err, len(err.Error()))
	for _, img := range images {
		if img.ImageURL != "" && urlHasSecretMaterial(img.ImageURL) {
			return "(message withheld: an image URL carries credentials that upstream text may echo)"
		}
		msg = scrubURLFromErr(errors.New(msg), img.ImageURL, math.MaxInt)
	}
	return truncate(msg, 300)
}
