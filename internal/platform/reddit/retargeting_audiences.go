// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// Retargeting audience create (#947): website visitors (PIXEL_RETARGETING) and people who engaged
// with the account's earlier campaigns (ENGAGEMENT_RETARGETING), so an operator can make the
// audience a create's customAudienceIds then names without leaving LFX.
//
// VERIFICATION LEVEL — read before changing anything here. The operation is
// `POST /ad_accounts/{ad_account_id}/custom_audiences` (operationId create_custom_audience) from
// Reddit's public v3 OpenAPI document (https://ads-api.reddit.com/api/v3/openapi.json, fetched
// 2026-12-20). Its body is {"data": CustomAudienceCreate}, a oneOf whose two members used here are
// PixelRetargetingCustomAudienceCreate ({name, type, pixel_audience_config: {targetings,
// lookback_window_days 1-90, pixel_ids: exactly one}}) and
// EngagementRetargetingCustomAudienceCreate ({name, type, engagement_audience_config:
// {tracking_types, lookback_window_days 1-180, campaign_ids 1-500}}); its 200 is {"data":
// CustomAudience}. NONE of it has been exercised against a live account, which is why the create
// sits behind REDDIT_AUDIENCE_CREATE_ENABLED. CUSTOMER_LIST (hashed personal data) is
// customer_lists.go's. Out of scope is the CUSTOM conversion event, which needs custom_targetings event names.
//
// Nothing about the caller's input is trusted to Reddit's validation: every rule the document
// publishes is checked here first, and a request that fails one is never sent.

const (
	// RetargetingTypePixel is a website-visitor audience built from the connection's pixel.
	RetargetingTypePixel = "PIXEL_RETARGETING"
	// RetargetingTypeEngagement is an audience of people who engaged with the account's campaigns.
	RetargetingTypeEngagement = "ENGAGEMENT_RETARGETING"

	// MaxRetargetingAudienceNameLen bounds the name, in characters after trimming. Reddit's
	// document publishes no bound; the pixel name's 1-100 is the closest published one.
	MaxRetargetingAudienceNameLen = 100
	// MaxPixelLookbackDays and MaxEngagementLookbackDays are the document's lookback_window_days
	// maxima; both minima are 1.
	MaxPixelLookbackDays      = 90
	MaxEngagementLookbackDays = 180
	// MaxEngagementCampaignIDs is the document's maxItems on campaign_ids.
	MaxEngagementCampaignIDs = 500
)

// ErrRetargetingAudienceInvalid marks a create this client refuses to send. Its text names the
// rule and the field, never a caller value.
var ErrRetargetingAudienceInvalid = errors.New("reddit: invalid retargeting audience")

// ErrRetargetingAudienceUnconfirmed marks a 2xx create whose answer this client cannot believe: no
// data object, a duplicated key, or no usable id. Reddit answered success, so the audience MAY
// exist; the caller must check the list before trying again. Upstream text never appears in it.
var ErrRetargetingAudienceUnconfirmed = errors.New("reddit: the created audience could not be confirmed")

// RetargetingConversionEvents returns the conversion events a PIXEL_RETARGETING audience may
// target: the document's standard_tracking_type enum without CUSTOM. A new slice each call.
func RetargetingConversionEvents() []string {
	return []string{"PAGE_VISIT", "VIEW_CONTENT", "SEARCH", "ADD_TO_CART", "ADD_TO_WISHLIST", "PURCHASE", "LEAD", "SIGN_UP"}
}

// RetargetingTrackingTypes returns the engagement types an ENGAGEMENT_RETARGETING audience may
// track: the document's EngagementAudienceTrackingType enum. A new slice each call.
func RetargetingTrackingTypes() []string {
	return []string{"IMPRESSIONS", "CLICKS", "UPVOTES", "COMMENT_SUBMISSIONS", "VIDEO_WATCHED_50_PERCENT", "VIDEO_WATCHED_100_PERCENT", "VIDEO_STARTED"}
}

// RetargetingAudienceTypes returns the types CreateRetargetingAudience creates.
func RetargetingAudienceTypes() []string {
	return []string{RetargetingTypePixel, RetargetingTypeEngagement}
}

// RetargetingAudience is one create request. ConversionEvents belongs to PIXEL_RETARGETING;
// TrackingTypes and CampaignIDs to ENGAGEMENT_RETARGETING. The pixel is never the caller's: it is
// the connection's conversion pixel (AccountConfig.ConversionPixelID).
type RetargetingAudience struct {
	Name               string
	Type               string
	LookbackWindowDays int
	ConversionEvents   []string
	TrackingTypes      []string
	CampaignIDs        []string
}

// CreatedAudience is the audience Reddit reported creating. ID is in the form
// customAudienceIds accepts (ValidCustomAudienceID). Name, Type and Status are Reddit's values,
// trimmed; Name and Type fall back to what was sent when Reddit echoed none.
type CreatedAudience struct {
	ID     string
	Name   string
	Type   string
	Status string
}

func invalidRetargeting(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrRetargetingAudienceInvalid, fmt.Sprintf(format, args...))
}

// NormalizeRetargetingAudience checks a create against every rule Reddit's document publishes and
// returns it with the name trimmed. The service layer and the client share it, so they cannot
// disagree about what reaches Reddit. Lists are compared exactly, not trimmed or case-folded:
// normalizing would send a value the caller did not write.
func NormalizeRetargetingAudience(in RetargetingAudience) (RetargetingAudience, error) {
	out := in
	switch {
	case !utf8.ValidString(in.Name):
		return RetargetingAudience{}, invalidRetargeting("name is not valid UTF-8")
	case strings.IndexFunc(in.Name, unicode.IsControl) >= 0:
		return RetargetingAudience{}, invalidRetargeting("name holds a control character")
	}
	out.Name = strings.TrimSpace(in.Name)
	if out.Name == "" || utf8.RuneCountInString(out.Name) > MaxRetargetingAudienceNameLen {
		return RetargetingAudience{}, invalidRetargeting("name must be 1-%d characters after trimming", MaxRetargetingAudienceNameLen)
	}
	switch in.Type {
	case RetargetingTypePixel:
		if len(in.TrackingTypes) > 0 || len(in.CampaignIDs) > 0 {
			return RetargetingAudience{}, invalidRetargeting("tracking_types and campaign_ids are for %s only", RetargetingTypeEngagement)
		}
		if in.LookbackWindowDays < 1 || in.LookbackWindowDays > MaxPixelLookbackDays {
			return RetargetingAudience{}, invalidRetargeting("lookback_window_days must be 1-%d for %s", MaxPixelLookbackDays, RetargetingTypePixel)
		}
		if err := checkEnumList("conversion_events", in.ConversionEvents, RetargetingConversionEvents()); err != nil {
			return RetargetingAudience{}, err
		}
	case RetargetingTypeEngagement:
		if len(in.ConversionEvents) > 0 {
			return RetargetingAudience{}, invalidRetargeting("conversion_events is for %s only", RetargetingTypePixel)
		}
		if in.LookbackWindowDays < 1 || in.LookbackWindowDays > MaxEngagementLookbackDays {
			return RetargetingAudience{}, invalidRetargeting("lookback_window_days must be 1-%d for %s", MaxEngagementLookbackDays, RetargetingTypeEngagement)
		}
		if err := checkEnumList("tracking_types", in.TrackingTypes, RetargetingTrackingTypes()); err != nil {
			return RetargetingAudience{}, err
		}
		if len(in.CampaignIDs) == 0 || len(in.CampaignIDs) > MaxEngagementCampaignIDs {
			return RetargetingAudience{}, invalidRetargeting("campaign_ids must hold 1-%d campaign ids", MaxEngagementCampaignIDs)
		}
		seen := make(map[string]struct{}, len(in.CampaignIDs))
		for i, id := range in.CampaignIDs {
			if ValidateCampaignID(id) != nil {
				return RetargetingAudience{}, invalidRetargeting("campaign_ids entry %d is not a Reddit campaign id (1-%d letters, digits or underscores)", i+1, maxCampaignIDLen)
			}
			if _, dup := seen[id]; dup {
				return RetargetingAudience{}, invalidRetargeting("campaign_ids entry %d repeats an earlier id", i+1)
			}
			seen[id] = struct{}{}
		}
	default:
		return RetargetingAudience{}, invalidRetargeting("type must be one of %s", strings.Join(RetargetingAudienceTypes(), ", "))
	}
	return out, nil
}

// checkEnumList requires 1+ distinct values, each one of allowed.
func checkEnumList(field string, values, allowed []string) error {
	if len(values) == 0 {
		return invalidRetargeting("%s must hold at least one value", field)
	}
	seen := make(map[string]struct{}, len(values))
	for i, v := range values {
		if !slices.Contains(allowed, v) {
			return invalidRetargeting("%s entry %d must be one of %s", field, i+1, strings.Join(allowed, ", "))
		}
		if _, dup := seen[v]; dup {
			return invalidRetargeting("%s entry %d repeats an earlier value", field, i+1)
		}
		seen[v] = struct{}{}
	}
	return nil
}

type pixelAudienceConfigWire struct {
	Targetings         []string `json:"targetings"`
	LookbackWindowDays int      `json:"lookback_window_days"`
	PixelIDs           []string `json:"pixel_ids"`
}

type engagementAudienceConfigWire struct {
	TrackingTypes      []string `json:"tracking_types"`
	LookbackWindowDays int      `json:"lookback_window_days"`
	CampaignIDs        []string `json:"campaign_ids"`
}

type retargetingAudienceCreateWire struct {
	Name                     string                        `json:"name"`
	Type                     string                        `json:"type"`
	PixelAudienceConfig      *pixelAudienceConfigWire      `json:"pixel_audience_config,omitempty"`
	EngagementAudienceConfig *engagementAudienceConfigWire `json:"engagement_audience_config,omitempty"`
}

type createdAudienceWire struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Type   string `json:"type"`
	Status string `json:"status"`
}

// CreateRetargetingAudience creates one PIXEL_RETARGETING or ENGAGEMENT_RETARGETING custom audience
// on the client's ad account with ONE POST /ad_accounts/{ad_account_id}/custom_audiences. Nothing
// is sent when the input fails NormalizeRetargetingAudience, the account id is unusable, or (for a
// pixel audience) the connection has no usable conversion pixel.
//
// The POST creates a new audience each time it is sent, so it is NOT retried on a 429
// (requestNoThrottleRetry): the retry is what would make a second audience. A failure after the
// request may have reached Reddit (a transport error, a 5xx, a 429) is reported as is, and
// IsOutcomeUnconfirmed says so; a 2xx whose answer cannot be believed wraps
// ErrRetargetingAudienceUnconfirmed. Either way the audience may exist.
func (c *Client) CreateRetargetingAudience(ctx context.Context, in RetargetingAudience) (*CreatedAudience, error) {
	spec, err := NormalizeRetargetingAudience(in)
	if err != nil {
		return nil, fmt.Errorf("create reddit retargeting audience: %w", err)
	}
	accountID := c.account.AccountID
	if accountID == "" || !accountIDRe.MatchString(accountID) {
		return nil, fmt.Errorf("create reddit retargeting audience: the connection's ad account id is not usable: %w", domain.ErrConnectionNotUsable)
	}
	body := retargetingAudienceCreateWire{Name: spec.Name, Type: spec.Type}
	switch spec.Type {
	case RetargetingTypePixel:
		// The pixel is the connection's, never the caller's: one pixel per ad account connection,
		// the one every create through it reports conversions to.
		pixel := strings.TrimSpace(c.account.ConversionPixelID)
		if !ValidPixelID(pixel) {
			return nil, fmt.Errorf("create reddit retargeting audience: %w", ErrConnectionPixelMissing)
		}
		body.PixelAudienceConfig = &pixelAudienceConfigWire{
			Targetings: spec.ConversionEvents, LookbackWindowDays: spec.LookbackWindowDays, PixelIDs: []string{pixel},
		}
	case RetargetingTypeEngagement:
		body.EngagementAudienceConfig = &engagementAudienceConfigWire{
			TrackingTypes: spec.TrackingTypes, LookbackWindowDays: spec.LookbackWindowDays, CampaignIDs: spec.CampaignIDs,
		}
	}
	resp, err := c.requestNoThrottleRetry(ctx, http.MethodPost, "/ad_accounts/"+accountID+"/custom_audiences", map[string]any{"data": body})
	if err != nil {
		return nil, fmt.Errorf("create reddit retargeting audience: %w", err)
	}
	return parseCreatedAudience(resp, spec)
}

// ErrConnectionPixelMissing marks a pixel audience refused because the connection names no usable
// conversion_pixel_id. Nothing was sent.
var ErrConnectionPixelMissing = errors.New("reddit: the connection has no usable conversion_pixel_id")

// parseCreatedAudience reads the created audience out of a 2xx, as defensively as the list read:
// the raw body must hold no duplicated key, data must be an object, and its id must be one a create
// can send back (dotted ids like "ca.129482487242828" are real, #802).
func parseCreatedAudience(resp *apiResponse, sent RetargetingAudience) (*CreatedAudience, error) {
	if resp == nil || len(resp.Data) == 0 || string(resp.Data) == "null" {
		return nil, fmt.Errorf("%w: the response carried no audience", ErrRetargetingAudienceUnconfirmed)
	}
	if identityjson.Check(resp.raw) != nil {
		return nil, fmt.Errorf("%w: the response repeats a key", ErrRetargetingAudienceUnconfirmed)
	}
	var wire createdAudienceWire
	if json.Unmarshal(resp.Data, &wire) != nil {
		return nil, fmt.Errorf("%w: the response is not an audience object", ErrRetargetingAudienceUnconfirmed)
	}
	// Validated RAW, as the list validates it: the id is handed back to be sent verbatim.
	if !ValidCustomAudienceID(wire.ID) {
		return nil, fmt.Errorf("%w: the response has no usable audience id", ErrRetargetingAudienceUnconfirmed)
	}
	out := &CreatedAudience{
		ID:     wire.ID,
		Name:   strings.TrimSpace(wire.Name),
		Type:   strings.TrimSpace(wire.Type),
		Status: strings.TrimSpace(wire.Status),
	}
	if out.Name == "" {
		out.Name = sent.Name
	}
	if out.Type == "" {
		out.Type = sent.Type
	}
	return out, nil
}
