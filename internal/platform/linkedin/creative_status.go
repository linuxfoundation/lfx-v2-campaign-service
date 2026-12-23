// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// ---------------------------------------------------------------------------
// Pause or resume ONE creative (cs#982, LinkedIn brief item LC1)
//
// THE READ is the single-entity GET /adAccounts/{account}/creatives/{urn} (the creative URN
// percent-encoded), the read the boost path already makes (judgeBoostCreative). Of its fields this
// lever uses `id`, `campaign` (urn:li:sponsoredCampaign:{id}), `account` when reported
// (urn:li:sponsoredAccount:{id}) and `intendedStatus` (ACTIVE | PAUSED | DRAFT | ARCHIVED |
// CANCELED | PENDING_DELETION | REMOVED). Source: LinkedIn Marketing API, "Create and Manage
// Creatives" (li-lms-2026-11):
// https://learn.microsoft.com/en-us/linkedin/marketing/integrations/ads/account-structure/create-and-manage-creatives
//
// THE WRITE is a Rest.li PARTIAL_UPDATE {"patch":{"$set":{"intendedStatus": ...}}}, the write the
// campaign cascade already sends to each creative (updateCreativesStatus), sent ONCE here
// (withSendOnce): a 2xx is the confirmation, a mutating transport failure, 3xx, 429 or 5xx is
// UNCONFIRMED, and a 400 or 422 is LinkedIn's definite refusal. The page says "You can't pause an
// ad creative in review. This endpoint returns a 400 error if you attempt to change the status of
// an in-review ad creative to paused"; that 400 (isInReviewPauseRejection) is ErrCreativeInReview,
// so the caller can say why.
//
// NOT PROBED LIVE. The dispatcher offers the lever only behind LINKEDIN_ADS_CREATIVE_STATUS_ENABLED;
// this package does not read the flag.
// ---------------------------------------------------------------------------

// ErrInvalidCreativeID marks a creative id this client refuses before any request.
var ErrInvalidCreativeID = errors.New("linkedin: creative id must be a positive 64-bit integer without a leading zero")

// ErrCreativeInReview marks LinkedIn's 400 for pausing a creative it is still reviewing. Nothing
// was changed.
var ErrCreativeInReview = errors.New("linkedin: the creative is in review and cannot be paused")

// ErrCreativeStatusRefused marks any other definite refusal (400 or 422) of the intendedStatus
// write. Nothing was changed.
var ErrCreativeStatusRefused = errors.New("linkedin: LinkedIn refused the creative status change")

// ErrCreativeUnreadable marks a creative read whose answer could not be trusted or decoded, or that
// describes another creative. Nothing was changed.
var ErrCreativeUnreadable = errors.New("linkedin: the creative could not be read")

// ErrHeldCreativeActive refuses a campaign ACTIVATE because a creative the row holds as
// deliberately paused is ACTIVE on LinkedIn: activating the campaign would let it serve. Decided by
// a read before any write.
var ErrHeldCreativeActive = errors.New("linkedin: a deliberately paused creative of the campaign is ACTIVE on LinkedIn")

// ErrAllCreativesHeld refuses a campaign ACTIVATE whose every creative is held as deliberately
// paused: the campaign would be ACTIVE with nothing to serve. Decided before any write.
var ErrAllCreativesHeld = errors.New("linkedin: every creative of the campaign is deliberately paused")

// ValidateCreativeID reports whether id is a usable LinkedIn creative id: a positive int64 with no
// leading zero, the tail of urn:li:sponsoredCreative:{id}. Nothing is trimmed. It contacts nothing.
func ValidateCreativeID(id string) error {
	if !isPositiveLong(id) {
		return fmt.Errorf("validate creative id: %w", ErrInvalidCreativeID)
	}
	return nil
}

// CreativeState is one creative as GetCreativeState read it.
type CreativeState struct {
	// CreativeID is the numeric id asked for (the answer is checked to describe it).
	CreativeID string
	// CampaignID is the numeric id of the campaign LinkedIn reports the creative under; never empty
	// (an answer without a usable one is ErrCreativeUnreadable).
	CampaignID string
	// AccountID is the numeric id of the ad account LinkedIn reports, "" when it reported none.
	AccountID string
	// IntendedStatus is LinkedIn's intendedStatus when it has an enum token's shape, else "".
	IntendedStatus string
}

// creativeStatusRead is the part of a single-creative answer the lever reads.
type creativeStatusRead struct {
	ID             flexibleID      `json:"id"`
	Campaign       string          `json:"campaign"`
	Account        string          `json:"account"`
	IntendedStatus json.RawMessage `json:"intendedStatus"`
}

// GetCreativeState reads ONE creative under this client's ad account. A failed GET is returned
// as-is (a 401 keeps ErrCredentialsExpired); an answer that cannot be trusted, decoded, or that
// describes another creative is ErrCreativeUnreadable. It writes nothing.
func (c *Client) GetCreativeState(ctx context.Context, creativeID string) (*CreativeState, error) {
	if err := c.validateCredentialShape(); err != nil {
		return nil, err
	}
	if err := ValidateCreativeID(creativeID); err != nil {
		return nil, err
	}
	accountID, err := c.resolveAccountID("")
	if err != nil {
		return nil, fmt.Errorf("linkedin: %w", err)
	}
	if !ValidAccountID(accountID) {
		return nil, fmt.Errorf("linkedin: ad account id %q is not a positive 64-bit integer", accountID)
	}
	return c.readCreativeState(ctx, accountID, creativeID)
}

func (c *Client) readCreativeState(ctx context.Context, accountID, creativeID string) (*CreativeState, error) {
	urn := creativeURNPrefix + creativeID
	raw, err := c.doEntityGET(ctx, fmt.Sprintf("adAccounts/%s/creatives/%s", accountID, encodeURNForPath(urn)))
	if err != nil {
		return nil, fmt.Errorf("linkedin: read creative %s: %w", creativeID, err)
	}
	if identityjson.Check(raw) != nil {
		return nil, fmt.Errorf("%w: creative %s: the answer could not be trusted", ErrCreativeUnreadable, creativeID)
	}
	var read creativeStatusRead
	if json.Unmarshal(raw, &read) != nil {
		return nil, fmt.Errorf("%w: creative %s: the answer is not a creative", ErrCreativeUnreadable, creativeID)
	}
	if canonicalCreativeURN(read.ID.String()) != urn {
		return nil, fmt.Errorf("%w: creative %s: the answer describes another creative", ErrCreativeUnreadable, creativeID)
	}
	st := &CreativeState{CreativeID: creativeID, IntendedStatus: enumToken(read.IntendedStatus)}
	// A campaign that is absent, null or not a sponsoredCampaign URN leaves the creative's owner
	// unknown, which is never read as "another campaign": it is refused as unreadable.
	id, ok := strings.CutPrefix(read.Campaign, "urn:li:sponsoredCampaign:")
	if !ok || !isPositiveLong(id) {
		return nil, fmt.Errorf("%w: creative %s: the answer names no usable campaign", ErrCreativeUnreadable, creativeID)
	}
	st.CampaignID = id
	if id, ok := strings.CutPrefix(read.Account, "urn:li:sponsoredAccount:"); ok && isPositiveLong(id) {
		st.AccountID = id
	}
	return st, nil
}

// SetCreativeIntendedStatus sends ONE PARTIAL_UPDATE of the creative's intendedStatus (ACTIVE or
// PAUSED), never retried. The caller is responsible for having read the creative and established
// that it is the campaign's. Errors, for the caller to classify in this order: IsOutcomeUnconfirmed
// (it may have applied), ErrCreativeInReview and ErrCreativeStatusRefused (definite refusals);
// anything else is a failure before or without a write.
func (c *Client) SetCreativeIntendedStatus(ctx context.Context, creativeID, status string) error {
	if err := c.validateCredentialShape(); err != nil {
		return err
	}
	if err := ValidateCreativeID(creativeID); err != nil {
		return err
	}
	if status != StatusActive && status != StatusPaused {
		return fmt.Errorf("linkedin: creative status must be %q or %q, got %q", StatusActive, StatusPaused, status)
	}
	accountID, err := c.resolveAccountID("")
	if err != nil {
		return fmt.Errorf("linkedin: %w", err)
	}
	if !ValidAccountID(accountID) {
		return fmt.Errorf("linkedin: ad account id %q is not a positive 64-bit integer", accountID)
	}
	path := fmt.Sprintf("adAccounts/%s/creatives/%s", accountID, encodeURNForPath(creativeURNPrefix+creativeID))
	body := map[string]any{"patch": map[string]any{"$set": map[string]any{"intendedStatus": status}}}
	headers := map[string]string{"X-Restli-Method": "PARTIAL_UPDATE"}
	if _, err := c.doRequest(withSendOnce(ctx), http.MethodPost, path, body, nil, headers, true); err != nil {
		var ae *apiError
		if errors.As(err, &ae) && isMutatingMethod(ae.Method) {
			switch {
			case status == StatusPaused && isInReviewPauseRejection(err):
				return fmt.Errorf("linkedin: update creative %s intendedStatus: %w (HTTP %d)", creativeID, ErrCreativeInReview, ae.StatusCode)
			case ae.StatusCode == http.StatusBadRequest || ae.StatusCode == http.StatusUnprocessableEntity:
				return fmt.Errorf("linkedin: update creative %s intendedStatus: %w (HTTP %d)", creativeID, ErrCreativeStatusRefused, ae.StatusCode)
			}
		}
		return fmt.Errorf("linkedin: update creative %s intendedStatus: %w", creativeID, err)
	}
	return nil
}

// heldCreativeCanStay reports whether a held creative's intendedStatus keeps it from serving, so a
// campaign ACTIVATE may leave it as it is: PAUSED, a DRAFT (never serves), or any state that can
// never serve again.
func heldCreativeCanStay(status string) bool {
	switch status {
	case StatusPaused, StatusDraft, StatusArchived, StatusCanceled, StatusPendingDeletion, StatusRemoved:
		return true
	}
	return false
}

// ActivateCampaignAndCreativesHolding is UpdateCampaignAndCreativesStatus(ACTIVE) for a campaign
// whose row holds deliberately paused creatives (held, numeric creative ids): every OTHER creative
// is lifted to ACTIVE and the campaign last, exactly as the full cascade does, while each held
// creative is left as it is. A held id the finder does not list under the campaign is ignored: the
// cascade never addresses it.
//
// The record is this service's, not LinkedIn's, so before ANY write each held creative the finder
// lists is READ: one ACTIVE on LinkedIn (its pause never applied, or it was resumed in Campaign
// Manager) is ErrHeldCreativeActive, and a failed read or an unrecognised status is an ordinary
// error. One whose own read reports another campaign is left as it is and not checked further, as
// a held id the finder does not list is: it is not lifted, and its read says it does not serve
// under this campaign. Refusing instead would leave the record impossible to clear, since the
// creative lever refuses a creative reported under another campaign too. A campaign whose every creative
// is held is ErrAllCreativesHeld. All of those are decided with nothing written.
func (c *Client) ActivateCampaignAndCreativesHolding(ctx context.Context, campaignID string, held []string) error {
	campaignID, err := c.validateToggleInput(campaignID, StatusActive)
	if err != nil {
		return err
	}
	accountID, err := c.resolveAccountID("")
	if err != nil {
		return fmt.Errorf("linkedin: %w", err)
	}
	// STRICT enumeration (every page held to identityjson, as the boost check reads it): a page
	// whose duplicate keys hid a held creative would leave it unchecked, and ACTIVE, while the
	// campaign it serves under is activated.
	urns, err := c.queryCreativeURNs(ctx, accountID, campaignID, "", true)
	if err != nil {
		return fmt.Errorf("linkedin: creative discovery for campaign %s: %w", campaignID, err)
	}
	holdSet := make(map[string]bool, len(held))
	for _, id := range held {
		if ValidateCreativeID(id) == nil {
			holdSet[creativeURNPrefix+id] = true
		}
	}
	var lift, keep []string
	for _, urn := range urns {
		if holdSet[urn] {
			keep = append(keep, urn)
		} else {
			lift = append(lift, urn)
		}
	}
	if len(urns) == 0 {
		return fmt.Errorf("%w: linkedin campaign %s has no creatives", ErrCampaignNotServable, campaignID)
	}
	if len(lift) == 0 {
		return fmt.Errorf("%w: linkedin campaign %s holds %d creatives, all deliberately paused", ErrAllCreativesHeld, campaignID, len(keep))
	}
	for _, urn := range keep {
		id := strings.TrimPrefix(urn, creativeURNPrefix)
		st, rerr := c.readCreativeState(ctx, accountID, id)
		if rerr != nil {
			return fmt.Errorf("linkedin: verify held creative %s before activating campaign %s (nothing was changed): %w", id, campaignID, rerr)
		}
		if st.CampaignID != campaignID {
			continue // not this campaign's by its own read: left as it is, never lifted
		}
		switch {
		case heldCreativeCanStay(st.IntendedStatus):
		case st.IntendedStatus == StatusActive:
			return fmt.Errorf("%w: creative %s; nothing was changed", ErrHeldCreativeActive, id)
		default:
			return fmt.Errorf("linkedin: held creative %s reports an intendedStatus this service does not recognise; nothing was changed", id)
		}
	}
	if err := c.applyCreativesStatus(ctx, accountID, lift, StatusActive, false); err != nil {
		return err
	}
	if err := c.UpdateCampaignStatus(ctx, campaignID, StatusActive); err != nil {
		return &partialCascadeError{stage: "campaign activate", err: err}
	}
	return nil
}
