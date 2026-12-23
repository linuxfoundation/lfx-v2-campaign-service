// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// ---------------------------------------------------------------------------
// Add ONE creative to a live campaign (cs#1035, LinkedIn brief item LC2)
//
// LinkedIn cannot change an existing creative's content: "Create and Manage Creatives"
// (li-lms-2026-11) lists intendedStatus, name and the lead gen call to action as the only fields a
// PARTIAL_UPDATE may set. New copy or a new image therefore means a NEW creative:
// https://learn.microsoft.com/en-us/linkedin/marketing/integrations/ads/account-structure/create-and-manage-creatives
//
// AddCreative builds it exactly as CreateCampaign builds one variant, with the same helpers:
// validateVariantContent and ValidateVariantFields before anything is sent, uploadVariantImages or
// uploadVariantVideos for a stored asset, createDarkPost or createVideoDarkPost, then createCreative,
// which POSTs it as DRAFT with the campaign's lead gen button when it has one. It never activates the
// creative; the caller decides that (SetCreativeIntendedStatus).
//
// WHICH CREATIVE A CAMPAIGN TAKES is the caller's decision (it reads the campaign and the row); this
// file only builds a single image / article creative or, with Video, a video one.
//
// EVERY WRITE IS SENT ONCE (withSendOnce). A dark post and a creative have no name-based lookup, so
// an outcome that may have committed is UNCONFIRMED and is never retried: a retry would leave a
// duplicate that cannot be found by name. A failure after the dark post exists names it.
//
// NOT PROBED LIVE. The dispatcher offers it only behind LINKEDIN_ADS_CREATIVE_ADD_ENABLED; this
// package does not read the flag.
// ---------------------------------------------------------------------------

// CreativeAddInput is one creative to add to an existing campaign.
type CreativeAddInput struct {
	// CampaignID is the numeric id of the campaign the creative is added to.
	CampaignID string
	// CampaignName is the campaign's name, the UTM term (utm.CampaignNameTerm) as at create.
	CampaignName string
	// EventName names a creative left unnamed: "<event> | variant-<VariantIndex>".
	EventName string
	// RegistrationURL and HSToken build the landing page, BuildUTMURL with VariantIndex.
	RegistrationURL string
	HSToken         string
	// VariantIndex is the 1-based variant number of the new creative (its utm_content and default
	// name); the caller counts the campaign's creatives.
	VariantIndex int
	// Variant is the new creative's copy and its one image or video source.
	Variant CreativeVariant
	// Images and Videos are the stored assets Variant names, as CampaignInput carries them.
	Images map[string]ImageUpload
	Videos map[string]VideoUpload
	// VideoThumbnails holds the stored image Variant.ThumbnailAssetID names (#1059), keyed by that
	// id, as CampaignInput.VideoThumbnails does at create.
	VideoThumbnails map[string]ImageUpload
	// VideoCaptions holds the stored SRT file Variant.CaptionsAssetID names (#1068), keyed by that
	// id, as CampaignInput.VideoCaptions does at create.
	VideoCaptions map[string]CaptionsUpload
	// Video is true for a SINGLE_VIDEO campaign, which takes only a video creative.
	Video bool
	// LeadGen is the campaign's lead gen form and button, nil for a campaign that is not lead gen.
	LeadGen *LeadGen
}

// CreativeAddResult is a creative LinkedIn confirmed.
type CreativeAddResult struct {
	// CreativeID is the numeric id of the new DRAFT creative.
	CreativeID string
	// PostURN is the dark post it sponsors.
	PostURN string
	// MediaURN is the image or video URN uploaded for it, "" when none was.
	MediaURN string
}

// CreativeAddError is an add that failed AFTER something may exist on LinkedIn: PostURN names a
// dark post that exists ("" when its own creation is what failed), and Unconfirmed reports that the
// failed write may have committed (a dark post, or a creative, may exist that this service cannot
// name). The upstream failure is unexported and reachable only through Unwrap, so a reflecting
// or JSON logger cannot walk into an apiError's body.
type CreativeAddError struct {
	PostURN     string
	Unconfirmed bool
	err         error
}

func (e *CreativeAddError) Error() string {
	switch {
	case e.PostURN != "" && e.Unconfirmed:
		return fmt.Sprintf("linkedin: dark post %s was created, but the creative's outcome is unconfirmed (it may exist): %v", e.PostURN, e.err)
	case e.PostURN != "":
		return fmt.Sprintf("linkedin: dark post %s was created, but LinkedIn refused the creative: %v", e.PostURN, e.err)
	default:
		return fmt.Sprintf("linkedin: the dark post's outcome is unconfirmed (it may exist): %v", e.err)
	}
}

func (e *CreativeAddError) Unwrap() error { return e.err }

// CreativeAddWriteReserve is the least time AddCreative must have left on its context's deadline
// when the media is ready, to send the dark post and the creative. Below it nothing is written.
const CreativeAddWriteReserve = 20 * time.Second

// ErrCreativeAddNoTime marks an add refused after its uploads because too little of the deadline
// remained for the writes. No dark post or creative was created.
var ErrCreativeAddNoTime = errors.New("linkedin: the media took too long to process; no dark post or creative was created")

// ErrCreativeAddInvalid marks a new creative refused before anything was sent.
var ErrCreativeAddInvalid = errors.New("linkedin: the new creative is not valid")

// ValidateCreativeAdd checks in before any request, with the create's rules for one variant: the
// copy survives normalisation, the image or video is the campaign's kind and was supplied, the call
// to action is a label (and absent on lead gen, whose button is the form's), the name does not
// repeat the default another variant would take, and a named video thumbnail (#1059) has a video
// and was supplied as a PNG or JPEG LinkedIn accepts. Every refusal wraps ErrCreativeAddInvalid and a
// domain.PreflightRefusal whose message is safe to show.
func ValidateCreativeAdd(in CreativeAddInput) error {
	if ValidateCampaignID(in.CampaignID) != nil {
		return fmt.Errorf("%w: %w", ErrCreativeAddInvalid, domain.PreflightRefusalf("the campaign id is not a LinkedIn campaign id"))
	}
	if in.VariantIndex < 1 {
		return fmt.Errorf("%w: variant index %d is not positive", ErrCreativeAddInvalid, in.VariantIndex)
	}
	v := in.Variant
	ci := CampaignInput{Images: in.Images, Videos: in.Videos}
	if err := validateVariantContent(in.VariantIndex-1, v, ci); err != nil {
		return fmt.Errorf("%w: %w", ErrCreativeAddInvalid, err)
	}
	switch {
	case in.Video && v.VideoAssetID == "":
		return fmt.Errorf("%w: %w", ErrCreativeAddInvalid, domain.PreflightRefusalf("this is a video campaign (format SINGLE_VIDEO), which takes only a video creative; supply video_asset_id"))
	case !in.Video && v.VideoAssetID != "":
		return fmt.Errorf("%w: %w", ErrCreativeAddInvalid, domain.PreflightRefusalf("this campaign is not a video campaign, so it cannot take a video creative; supply an image instead"))
	}
	if err := ValidateVariantFields([]CreativeVariant{v}); err != nil {
		return fmt.Errorf("%w: %w", ErrCreativeAddInvalid, domain.WrapPreflightRefusal(err))
	}
	// A stored thumbnail (#1059, as #1044 at create) belongs to the video upload: it needs a video
	// and must have been supplied; it is refused, never dropped.
	if v.ThumbnailAssetID != "" {
		if v.VideoAssetID == "" {
			return fmt.Errorf("%w: %w", ErrCreativeAddInvalid, domain.PreflightRefusalf("thumbnail_asset_id is only for a video creative; supply video_asset_id with it"))
		}
		img, ok := in.VideoThumbnails[v.ThumbnailAssetID]
		if !ok {
			return fmt.Errorf("%w: %w", ErrCreativeAddInvalid, domain.PreflightRefusalf("stored thumbnail asset %s was not supplied", domain.CallerValue(v.ThumbnailAssetID)))
		}
		if err := ValidateVideoThumbnail(img); err != nil {
			return fmt.Errorf("%w: %w", ErrCreativeAddInvalid, domain.WrapPreflightRefusal(fmt.Errorf("thumbnail asset %s: %w", domain.CallerValue(v.ThumbnailAssetID), err)))
		}
	}
	// Stored captions (#1068) likewise: a video is needed, and they are refused, never dropped.
	if v.CaptionsAssetID != "" {
		if v.VideoAssetID == "" {
			return fmt.Errorf("%w: %w", ErrCreativeAddInvalid, domain.PreflightRefusalf("captions_asset_id is only for a video creative; supply video_asset_id with it"))
		}
		capt, ok := in.VideoCaptions[v.CaptionsAssetID]
		if !ok {
			return fmt.Errorf("%w: %w", ErrCreativeAddInvalid, domain.PreflightRefusalf("stored captions asset %s was not supplied", domain.CallerValue(v.CaptionsAssetID)))
		}
		if err := ValidateCaptionsSRT(capt.Data); err != nil {
			return fmt.Errorf("%w: %w", ErrCreativeAddInvalid, domain.WrapPreflightRefusal(fmt.Errorf("captions asset %s: %w", domain.CallerValue(v.CaptionsAssetID), err)))
		}
	}
	if in.LeadGen != nil && v.CallToAction != "" {
		return fmt.Errorf("%w: %w", ErrCreativeAddInvalid, domain.PreflightRefusalf("call_to_action is not used on a lead generation campaign; its button opens the campaign's Lead Gen Form"))
	}
	return nil
}

// AddCreative builds ONE creative under in.CampaignID as CreateCampaign builds a variant, and
// returns it DRAFT. Errors:
//   - before any request: ValidateCreativeAdd's (ErrCreativeAddInvalid) or a client setup error;
//   - an image or video upload failure: an ordinary error (an unreferenced upload serves nothing);
//   - a definite refusal of the dark post: an ordinary error, nothing exists;
//   - anything after that may have created something: *CreativeAddError.
func (c *Client) AddCreative(ctx context.Context, in CreativeAddInput) (*CreativeAddResult, error) {
	if err := c.validateCredentialShape(); err != nil {
		return nil, err
	}
	if err := ValidateCreativeAdd(in); err != nil {
		return nil, err
	}
	accountID, err := c.resolveAccountID("")
	if err != nil {
		return nil, fmt.Errorf("linkedin: %w", err)
	}
	if !ValidAccountID(accountID) {
		return nil, fmt.Errorf("linkedin: ad account id %q is not a positive 64-bit integer", accountID)
	}
	if _, err := c.orgURN(accountID); err != nil {
		return nil, fmt.Errorf("linkedin: the dark post needs the connection's organization: %w", err)
	}
	v := in.Variant
	ci := CampaignInput{Variants: []CreativeVariant{v}, Images: in.Images, Videos: in.Videos, VideoThumbnails: in.VideoThumbnails, VideoCaptions: in.VideoCaptions}
	out := &CreativeAddResult{}

	imageURN := v.ImageURN
	if v.ImageAssetID != "" {
		urns, _, uerr := c.uploadVariantImages(ctx, accountID, ci)
		if uerr != nil {
			return nil, fmt.Errorf("linkedin: image upload for the new creative failed (no dark post or creative was created): %w", uerr)
		}
		imageURN = urns[v.ImageAssetID]
		out.MediaURN = imageURN
	}
	var videoURN string
	if v.VideoAssetID != "" {
		urns, _, uerr := c.uploadVariantVideos(ctx, accountID, ci)
		if uerr != nil {
			return nil, fmt.Errorf("linkedin: video upload for the new creative failed (no dark post or creative was created): %w", uerr)
		}
		videoURN = urns[v.VideoAssetID]
		out.MediaURN = videoURN
	}

	// Uploads and their processing wait spend the caller's deadline; a write started with too little
	// of it left would be cancelled mid-flight and leave an UNCONFIRMED dark post or creative. Refuse
	// before the first write instead (an uploaded asset nobody references is harmless).
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < CreativeAddWriteReserve {
		return nil, fmt.Errorf("%w: %s left after the media was processed", ErrCreativeAddNoTime, time.Until(dl).Round(time.Second))
	}
	once := withSendOnce(ctx)
	destURL := BuildUTMURL(in.RegistrationURL, in.HSToken, in.CampaignName, in.VariantIndex)
	var postURN string
	if v.VideoAssetID != "" {
		postURN, err = c.createVideoDarkPost(once, accountID, v.IntroText, v.Headline, destURL, videoURN, v.CallToAction)
	} else {
		postURN, err = c.createDarkPost(once, accountID, v.IntroText, v.Headline, destURL, imageURN, v.Description, v.CallToAction)
	}
	if err != nil {
		if createOutcomeAmbiguous(err) {
			return nil, &CreativeAddError{Unconfirmed: true, err: err}
		}
		return nil, fmt.Errorf("linkedin: LinkedIn refused the new creative's dark post (nothing was created): %w", err)
	}
	out.PostURN = postURN

	name := creativeName(normalizeEventName(in.EventName), in.VariantIndex-1, v)
	urn, err := c.createCreative(once, accountID, in.CampaignID, postURN, name, in.LeadGen)
	if err != nil {
		return nil, &CreativeAddError{PostURN: postURN, Unconfirmed: createOutcomeAmbiguous(err), err: err}
	}
	id := trailingID(urn)
	if ValidateCreativeID(id) != nil {
		return nil, &CreativeAddError{PostURN: postURN, Unconfirmed: true, err: fmt.Errorf("creative creation returned an id %q that is not a creative id", urn)}
	}
	out.CreativeID = id
	return out, nil
}

// CountCampaignCreatives lists the campaign's creatives with every finder page held to
// identityjson (the held-creative resume's strict read) and returns how many there are. A failed
// read is returned as-is. It writes nothing.
func (c *Client) CountCampaignCreatives(ctx context.Context, campaignID string) (int, error) {
	if err := c.validateCredentialShape(); err != nil {
		return 0, err
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return 0, err
	}
	accountID, err := c.resolveAccountID("")
	if err != nil {
		return 0, fmt.Errorf("linkedin: %w", err)
	}
	urns, err := c.queryCreativeURNs(ctx, accountID, campaignID, "", true)
	if err != nil {
		return 0, fmt.Errorf("linkedin: list creatives of campaign %s: %w", campaignID, err)
	}
	return len(urns), nil
}

// ErrCreativeAddUnfit marks a campaign that cannot take the new creative, whatever its content.
// The sentence after the sentinel is safe to show.
var ErrCreativeAddUnfit = errors.New("linkedin: the campaign cannot take this creative")

// CheckCreativeAddFit decides, from the campaign as GetCampaignSettings read it, whether it can
// take a single image / article creative (video false) or a video creative (video true), with or
// without a Lead Gen Form. It makes no request. A value LinkedIn did not report is not held
// against the campaign (the caller's row decides the format then); a reported one must match:
//   - the status must not be ARCHIVED, COMPLETED or terminal;
//   - the type, when reported, must be SPONSORED_UPDATES (a TEXT_AD campaign takes text ads);
//   - the format, when reported, must be SINGLE_VIDEO for a video and neither SINGLE_VIDEO,
//     CAROUSEL nor a document format otherwise;
//   - the objective, when reported, must be LEAD_GENERATION exactly when leadGen is.
func CheckCreativeAddFit(s *CampaignSettings, video, leadGen bool) error {
	if s == nil {
		return fmt.Errorf("%w: the campaign could not be read", ErrCreativeAddUnfit)
	}
	if s.Status != nil {
		switch st := *s.Status; {
		case s.Terminal(), st == StatusArchived, st == StatusCompleted:
			return fmt.Errorf("%w: the campaign is %s on LinkedIn, so it cannot take a new creative", ErrCreativeAddUnfit, st)
		}
	}
	if s.Type != nil && *s.Type != campaignTypeSponsoredUpdates {
		return fmt.Errorf("%w: the campaign is a %s campaign; only a Sponsored Content (single image, article or video) campaign can take a creative here", ErrCreativeAddUnfit, enumOrUnknown(*s.Type))
	}
	if s.Format != nil && *s.Format != "" && *s.Format != campaignFormatUnsupported {
		kind := sponsoredFormatKind(*s.Format)
		switch {
		case kind == campaignFormatCarousel || kind == campaignFormatDocument:
			return fmt.Errorf("%w: the campaign's format is %s; only a single image, article or video creative can be added here", ErrCreativeAddUnfit, kind)
		case video && kind != campaignFormatSingleVideo:
			return fmt.Errorf("%w: LinkedIn reports the campaign's format as %s, not SINGLE_VIDEO, so it cannot take a video creative", ErrCreativeAddUnfit, enumOrUnknown(*s.Format))
		case !video && kind == campaignFormatSingleVideo:
			return fmt.Errorf("%w: LinkedIn reports the campaign's format as SINGLE_VIDEO, so it takes only a video creative", ErrCreativeAddUnfit)
		}
	}
	if s.ObjectiveType != nil && (*s.ObjectiveType == ObjectiveLeadGeneration) != leadGen {
		if leadGen {
			return fmt.Errorf("%w: the campaign was created for lead generation, but LinkedIn reports its objective as %s", ErrCreativeAddUnfit, enumOrUnknown(*s.ObjectiveType))
		}
		return fmt.Errorf("%w: LinkedIn reports a lead generation objective, but the campaign's record names no Lead Gen Form for the new creative's button", ErrCreativeAddUnfit)
	}
	return nil
}

// enumOrUnknown is v when it has an enum token's shape, else "an unrecognised" — so a reported value
// that is not one never reaches a caller verbatim.
func enumOrUnknown(v string) string {
	if linkedinEnumToken.MatchString(v) {
		return v
	}
	return "an unrecognised"
}
