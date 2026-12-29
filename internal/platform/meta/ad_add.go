// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// One ad added to the ad set of a campaign this service created (#1105). The creative and the ad are
// built by the create's own code (createVariantAd, prepareVideos, uploadCache, buildUTMURL) from a
// CampaignInput holding the settings that shape a creative; what is new here is the order around
// them. Nothing in this file has run against a live Meta ad account.

var (
	// ErrAdAddInvalid marks a refusal of the new ad itself (its copy, image or video, or the brief's
	// event name or registration URL). The chain also holds a domain.PreflightRefusal.
	ErrAdAddInvalid = errors.New("meta: the new ad is not valid")

	// ErrAdAddUnfit marks a refusal of the campaign's recorded creative settings (its button, lead
	// form, Instagram identity). The chain also holds a domain.PreflightRefusal.
	ErrAdAddUnfit = errors.New("meta: the campaign's recorded settings cannot be used for a new ad")

	// ErrAdAddNoTime marks an add refused before its first write because too little of the caller's
	// deadline was left for it.
	ErrAdAddNoTime = errors.New("meta: too little time is left to add the ad")
)

// WithSingleImageUpload sends each image upload once. The create repeats a throttled one (the upload
// is content-addressed, so a repeat adds no second image).
func WithSingleImageUpload() Option {
	return func(c *Client) { c.imageUploadRetries = 0 }
}

// AdAddInput is one new ad for an existing ad set.
type AdAddInput struct {
	// Campaign holds the settings the create applied to every creative: EventName, EventSlug,
	// RegistrationURL, HSToken, Objective, Placements, InstagramUserID, LeadFormID, CallPhoneNumber, MessageApp, CallToAction and
	// CreativeEnrollment. The rest is ignored.
	Campaign CampaignInput
	Variant  AdVariant
	AdSetID  string
	// VariantNumber is 1-based: it names the creative and the ad and is utm_content's variant-<n>.
	VariantNumber int
}

// AdAddResult is an ad Meta confirmed, PAUSED.
type AdAddResult struct {
	AdID       string
	CreativeID string
	VideoID    string
}

// AdAddStage is the write an AdAddError stopped at.
type AdAddStage string

const (
	// AdAddMedia: the image or video upload, or the video's processing. No creative or ad was sent.
	AdAddMedia AdAddStage = "media"
	// AdAddCreative: POST /adcreatives. No ad was sent.
	AdAddCreative AdAddStage = "creative"
	// AdAddAd: POST /ads.
	AdAddAd AdAddStage = "ad"
)

// AdAddError is an add that failed at or after its first write. Unconfirmed is true when the write
// of Stage may have been applied. VideoID, ImageUploaded and CreativeID are what is known to exist.
// The cause is text only, already scrubbed of the thumbnail URL and of unparsed response bodies.
type AdAddError struct {
	Stage         AdAddStage
	Unconfirmed   bool
	VideoID       string
	ImageUploaded bool
	CreativeID    string
	detail        string
}

func (e *AdAddError) Error() string {
	outcome := "failed"
	if e.Unconfirmed {
		outcome = "is unconfirmed"
	}
	return fmt.Sprintf("meta ad add: the %s step %s (video %q, creative %q): %s", e.Stage, outcome, e.VideoID, e.CreativeID, e.detail)
}

// CampaignObjectiveOf is the ODAX objective the create gives a campaign of objective (as the config
// carries it), with or without an Instant Form, a phone number, a conversion event or a custom
// conversion. ok is false
// for an objective the create refuses.
func CampaignObjectiveOf(objective, leadFormID, callPhoneNumber, conversionEvent, customConversionID string) (odax string, ok bool) {
	p, ok := objectiveParams[defaultObjective(strings.ToLower(strings.TrimSpace(objective)))]
	if !ok {
		return "", false
	}
	if strings.TrimSpace(leadFormID) != "" {
		return leadFormObjectiveParams.CampaignObjective, true
	}
	if strings.TrimSpace(callPhoneNumber) != "" {
		return callObjectiveParams.CampaignObjective, true
	}
	if IsWebsiteLeads(objective, conversionEvent, customConversionID) {
		return websiteLeadObjectiveParams.CampaignObjective, true
	}
	return p.CampaignObjective, true
}

// ValidatePageID reports whether id can be sent as object_story_spec.page_id.
func ValidatePageID(id string) error {
	if !numericIDRE.MatchString(id) {
		return errors.New("meta: the Page id is not numeric")
	}
	return nil
}

// NormalizeAdAddCampaign applies the create's rules to the settings a creative takes from its
// campaign and returns them as the create would send them. A refusal is ErrAdAddUnfit, or
// ErrAdAddInvalid for the event name and registration URL, which come from the brief.
func NormalizeAdAddCampaign(in CampaignInput) (CampaignInput, error) {
	invalid := func(err error) (CampaignInput, error) {
		return in, errors.Join(ErrAdAddInvalid, domain.WrapPreflightRefusal(err))
	}
	unfit := func(err error) (CampaignInput, error) { return in, errors.Join(ErrAdAddUnfit, err) }

	in.EventName = strings.TrimSpace(in.EventName)
	if in.EventName == "" {
		return invalid(errors.New("the brief has no event name, which names the new ad"))
	}
	in.RegistrationURL = strings.TrimSpace(in.RegistrationURL)
	if in.RegistrationURL == "" {
		return invalid(errors.New("the brief has no registration URL, which is the new ad's landing page"))
	}
	if err := validateRegistrationURL(in.RegistrationURL); err != nil {
		return invalid(err)
	}
	// Only the Instagram identity: the DSA disclosures are on the ad set, not the creative.
	var err error
	pid := PublishIdentity{InstagramUserID: in.InstagramUserID}
	if err := CheckPublishIdentity(&pid); err != nil {
		return unfit(err)
	}
	in.InstagramUserID = pid.InstagramUserID
	if in.PartnerPageID, in.PartnerInstagramUserID, err = NormalizePartner(in, ""); err != nil {
		return unfit(err)
	}
	if !UsesInstagram(in.Placements) {
		in.InstagramUserID = ""
	}
	in.Objective = strings.ToLower(strings.TrimSpace(in.Objective))
	if in.LeadFormID, err = NormalizeLeadForm(in.Objective, in.LeadFormID); err != nil {
		return unfit(err)
	}
	if in.LeadFormID != "" {
		if err := CheckLeadFormCallToAction(in.CallToAction); err != nil {
			return unfit(err)
		}
	}
	if in.CallPhoneNumber, err = NormalizeCallAd(in); err != nil {
		return unfit(err)
	}
	if in.MessageApp, err = NormalizeMessageAd(in); err != nil {
		return unfit(err)
	}
	// Only the account: a replaced snapshot can keep the app and lose it. The caller checks the new ad.
	if err := CheckMessageCreatives(in.MessageApp, in.InstagramUserID, nil); err != nil {
		return unfit(err)
	}
	// The button of a phone call or message ad is its own, and the result must pass this function again (AddAd).
	if in.CallPhoneNumber == "" && in.MessageApp == "" {
		if in.CallToAction, err = NormalizeCallToAction(in.CallToAction); err != nil {
			return unfit(err)
		}
	}
	if in.CreativeEnrollment, err = NormalizeCreativeEnrollment(in.CreativeEnrollment); err != nil {
		return unfit(err)
	}
	return in, nil
}

// ValidateAdAddVariant applies the create's per-variant rules to the new ad (number is 1-based). A
// refusal is ErrAdAddInvalid.
func ValidateAdAddVariant(v AdVariant, number int, eventName string) error {
	if StoryImageField(v) != "" {
		return errors.Join(ErrAdAddInvalid, domain.PreflightRefusalf("a separate Stories image can only be set when the campaign is created"))
	}
	err := checkVariantText(number-1, v, true)
	if err == nil {
		err = checkVariantLimits(number-1, v, eventName)
	}
	if err != nil {
		return errors.Join(ErrAdAddInvalid, err)
	}
	return nil
}

// CheckAdAddLeadForm is the create's read of the campaign's Instant Form (checkLeadForm): it must be
// the connection's Page's and ACTIVE. A form that is not is ErrAdAddUnfit; a failed read is an
// ordinary error. A blank id reads nothing.
func (c *Client) CheckAdAddLeadForm(ctx context.Context, formID string) error {
	err := c.checkLeadForm(ctx, formID)
	var refusal *domain.PreflightRefusal
	if errors.As(err, &refusal) {
		return errors.Join(ErrAdAddUnfit, err)
	}
	return err
}

// CountAdSetAds counts the ads GET /{ad_set}/ads lists, each proven to be this ad set's in this
// campaign and account. truncated is true when there are more than the listing reads.
func (c *Client) CountAdSetAds(ctx context.Context, adSetID, campaignID, accountID string) (n int, truncated bool, err error) {
	for _, verr := range []error{ValidateAdSetID(adSetID), ValidateCampaignID(campaignID), ValidateAccountID(accountID)} {
		if verr != nil {
			return 0, false, fmt.Errorf("count meta ads: %w", verr)
		}
	}
	ads, truncated, err := c.listAds(ctx, adSetID, campaignID, accountID)
	if err != nil {
		return 0, false, fmt.Errorf("count meta ads of ad set %s: %w", adSetID, err)
	}
	return len(ads), truncated, nil
}

// AddAd uploads the new ad's media, then creates its creative and its ad (PAUSED), each request sent
// once (build the client WithSingleImageUpload). in is checked again before the first request.
//
// ORDER: the time check; the video upload, its processing and its thumbnail, or the image upload; a
// second time check, so the creative is never started without videoAdReserve left; POST /adcreatives;
// POST /ads. A failure from the first upload on is an *AdAddError; any other error means nothing was
// sent. An ad or creative Meta answered for without a canonical id is unconfirmed, never a success.
func (c *Client) AddAd(ctx context.Context, in AdAddInput) (*AdAddResult, error) {
	if err := ValidateAdSetID(in.AdSetID); err != nil {
		return nil, fmt.Errorf("add meta ad: %w", err)
	}
	if err := ValidateAccountID(c.account.AccountID); err != nil {
		return nil, fmt.Errorf("add meta ad: %w", err)
	}
	if err := ValidatePageID(c.account.PageID); err != nil {
		return nil, fmt.Errorf("add meta ad: %w", err)
	}
	if in.VariantNumber < 1 {
		return nil, errors.New("add meta ad: the variant number must be positive")
	}
	campaign, err := NormalizeAdAddCampaign(in.Campaign)
	if err != nil {
		return nil, err
	}
	i, v := in.VariantNumber-1, in.Variant
	if err := ValidateAdAddVariant(v, in.VariantNumber, campaign.EventName); err != nil {
		return nil, err
	}

	need := c.videoAdReserve
	if len(v.VideoBytes) > 0 {
		// prepareVideos sends no upload with less than this left.
		need = c.videoWaitReserve + c.httpClient.Timeout
	}
	if !timeLeft(ctx, need) {
		return nil, ErrAdAddNoTime
	}

	uploads := newUploadCache()
	var video preparedVideo
	imageUploaded := false
	// Every err here is already free of raw response bodies: uploadImageAttempt withholds them and
	// prepareVideos redacts its own.
	media := func(err error, unconfirmed bool) error {
		return &AdAddError{Stage: AdAddMedia, Unconfirmed: unconfirmed, VideoID: video.videoID,
			ImageUploaded: imageUploaded, detail: truncateErr(err, 300)}
	}
	switch {
	case len(v.VideoBytes) > 0:
		var steps []string
		ids := map[string]string{}
		videos, perr := c.prepareVideos(ctx, []AdVariant{v}, uploads, &steps, ids)
		if perr != nil {
			// The caller's context ended. Without an id the video's upload itself was cut short; with
			// one, its thumbnail's may have been.
			video = videos[0]
			video.videoID = ids[videoLabel(v, 0)]
			imageUploaded = video.imageHash != ""
			return nil, media(perr, video.videoID == "" || ClassifyAdSetWrite(video.imageErr) == AdSetWriteUnconfirmed)
		}
		video = videos[0]
		if video.err != nil {
			var stage *videoStageError
			return nil, media(video.err, errors.As(video.err, &stage) && stage.ambiguous)
		}
		if video.imageErr != nil {
			return nil, media(video.imageErr, ClassifyAdSetWrite(video.imageErr) == AdSetWriteUnconfirmed)
		}
		imageUploaded = video.imageHash != ""
	case len(v.ImageBytes) > 0:
		upCtx, cancel := c.beforeAdReserve(ctx)
		_, uerr := uploads.upload(upCtx, c, v.ImageBytes, v.ImageMIME)
		cancel()
		if uerr != nil {
			return nil, media(uerr, ClassifyAdSetWrite(uerr) == AdSetWriteUnconfirmed)
		}
		imageUploaded = true
	}
	if !timeLeft(ctx, c.videoAdReserve) {
		if video.videoID == "" && !imageUploaded {
			return nil, ErrAdAddNoTime
		}
		return nil, media(ErrAdAddNoTime, false)
	}

	// createVariantAd's two halves, with the creative's id proven canonical in between: an ad must not
	// be sent for an unproven creative. The image is in uploads by now, so neither half uploads.
	adID := ""
	creativeID, _, err := c.createVariantCreative(ctx, campaign, v, buildUTMURL(campaign, i), i, uploads, video)
	if err == nil && ValidateCampaignID(creativeID) != nil {
		creativeID, err = "", &transportError{Method: http.MethodPost, Path: "/" + c.account.AccountID + "/adcreatives", Err: errors.New("the answer has no canonical creative id")}
	}
	if err == nil {
		adID, err = c.createCreativeAd(ctx, campaign, in.AdSetID, creativeID, i)
	}
	fail := func(stage AdAddStage, unconfirmed bool, detail string) error {
		return &AdAddError{Stage: stage, Unconfirmed: unconfirmed, VideoID: video.videoID,
			ImageUploaded: imageUploaded, CreativeID: creativeID, detail: detail}
	}
	if err != nil {
		stage := AdAddAd
		if creativeID == "" {
			stage = AdAddCreative
		}
		// A video creative carries Meta's signed thumbnail URL, which an error may echo.
		imageURL := v.ImageURL
		if video.thumbnail != "" {
			imageURL = video.thumbnail
		}
		safe := errors.New(stepSafeErrText(err, len(err.Error())))
		return nil, fail(stage, ClassifyAdSetWrite(err) == AdSetWriteUnconfirmed, scrubURLFromErr(safe, imageURL, 300))
	}
	if ValidateAdID(adID) != nil {
		return nil, fail(AdAddAd, true, "Meta answered without a canonical ad id")
	}
	return &AdAddResult{AdID: adID, CreativeID: creativeID, VideoID: video.videoID}, nil
}

// AdAddSafeError is err as text only, without an unparsed response body, as an AdAddError's cause is.
// Classify err first: the returned error matches nothing.
func AdAddSafeError(err error) error {
	return errors.New(stepSafeErrText(err, 300))
}

// timeLeft reports whether ctx is live and has at least need before its deadline (always, without
// one).
func timeLeft(ctx context.Context, need time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	dl, ok := ctx.Deadline()
	return !ok || time.Until(dl) >= need
}
