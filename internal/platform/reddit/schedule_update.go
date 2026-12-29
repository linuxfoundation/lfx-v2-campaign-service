// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// ---------------------------------------------------------------------------
// Campaign and ad-group END TIME: read + write (#903)
//
// WHERE THE END LIVES. CreateCampaign sends the same end_time on the CAMPAIGN and on EVERY ad
// group it creates (00:00 UTC of the brief's end date — so the end date itself is not a day of
// the flight; budget_floor.go measures the flight the same way). Moving the end therefore means
// moving it on the campaign and on each recorded ad group: an ad group keeps its own end_time,
// so a campaign extended alone would still stop at the ad groups' old end. A create with ad-group
// budgets (campaign budget optimization off) sends the flight on the ad groups only (#1173); the
// dispatcher refuses to move the end of such a campaign.
//
// THE WRITE is PATCH /campaigns/{id} and PATCH /ad_groups/{id} (the top-level single-entity paths,
// cs#800) with {"data":{"end_time": "<YYYY-MM-DDT00:00:00+00:00>"}} — end_time ONLY, so start,
// status, budget, bidding and targeting are never sent. UNVERIFIED: that update-campaign and
// update-ad-group (https://ads-api.reddit.com/docs/v3/api/update-campaign, /update-ad-group)
// accept end_time is inferred from the create bodies carrying it; the reference could not be
// fetched from the authoring environment (bid_update.go records why), and no end_time PATCH has
// been sent to a live account. The dispatcher gates the write off by default until a paused probe
// passes. Each PATCH converges when repeated, so a 429 is retried as the bid write does, with any
// failure after a retried 429 UNCONFIRMED.
// ---------------------------------------------------------------------------

// ErrScheduleRefused marks an end_time PATCH Reddit answered with a definite 400 or 422: the
// entity is unchanged. Reddit's own text is never surfaced; the caller states a generic reason.
var ErrScheduleRefused = errors.New("reddit: the end time was refused")

// ErrInvalidEndDate marks an end date that is not a YYYY-MM-DD calendar date.
var ErrInvalidEndDate = errors.New("reddit: the end date is not a YYYY-MM-DD calendar date")

// ScheduleEndTime converts a YYYY-MM-DD end date to the end_time the create path sends for it:
// 00:00 UTC of that day (toISOTimestamp). It returns the instant and its wire form.
func ScheduleEndTime(endDate string) (time.Time, string, error) {
	t, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(endDate), time.UTC)
	if err != nil || t.Format("2006-01-02") != strings.TrimSpace(endDate) {
		return time.Time{}, "", ErrInvalidEndDate
	}
	return t, toRedditTimestamp(t), nil
}

// ParseTimestamp reads a Reddit start_time or end_time. It accepts the "+00:00" form the create
// path sends and any RFC 3339 form (a "Z" suffix, fractional seconds) a read may return.
func ParseTimestamp(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}

// AdGroupSchedule is one ad group's flight as GetAdGroupSchedule read it.
type AdGroupSchedule struct {
	AdGroupID string
	// CampaignID is the campaign Reddit reports the ad group under; "" when not reported.
	CampaignID string
	// StartTime and EndTime are the raw timestamps; nil when not reported or null.
	StartTime *string
	EndTime   *string
}

// adGroupScheduleWire is the subset of an ad group this path reads: strings only, so a decode
// error names a JSON kind and this struct's field, never an upstream value.
type adGroupScheduleWire struct {
	ID          string  `json:"id"`
	AdAccountID string  `json:"ad_account_id"`
	CampaignID  string  `json:"campaign_id"`
	StartTime   *string `json:"start_time"`
	EndTime     *string `json:"end_time"`
}

// GetAdGroupSchedule reads one ad group's flight via GET /ad_groups/{id}. A PURE READ: its failure
// is always definite. A 404 is (nil, nil) — Reddit holds no such ad group. A 2xx describing a
// DIFFERENT ad group, or an ad group not reported under the connection's ad account
// (EntityAccountError), is an error.
func (c *Client) GetAdGroupSchedule(ctx context.Context, adGroupID string) (*AdGroupSchedule, error) {
	path, adGroupID, err := c.entityPath("ad group schedule", entityAdGroups, adGroupID, ErrInvalidAdGroupID)
	if err != nil {
		return nil, err
	}
	resp, err := c.request(ctx, http.MethodGet, path, nil)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.StatusCode == http.StatusNotFound {
			return nil, nil
		}
		return nil, fmt.Errorf("reddit: read ad group %s schedule: %w", adGroupID, err)
	}
	if resp == nil || len(resp.Data) == 0 || string(resp.Data) == "null" {
		return nil, fmt.Errorf("reddit: read ad group %s schedule: the response carried no ad group", adGroupID)
	}
	if err := identityjson.Check(resp.raw); err != nil {
		return nil, fmt.Errorf("reddit: read ad group %s schedule: %w", adGroupID, err)
	}
	var wire adGroupScheduleWire
	if err := json.Unmarshal(resp.Data, &wire); err != nil {
		return nil, fmt.Errorf("reddit: read ad group %s schedule: the response is not an ad group object", adGroupID)
	}
	if got := strings.TrimSpace(wire.ID); got != adGroupID {
		return nil, fmt.Errorf("reddit: read ad group %s schedule: the response does not describe the requested ad group", adGroupID)
	}
	if err := c.checkEntityAccount(entityAdGroups, adGroupID, wire.AdAccountID); err != nil {
		return nil, fmt.Errorf("reddit: read ad group %s schedule: %w", adGroupID, err)
	}
	return &AdGroupSchedule{
		AdGroupID:  adGroupID,
		CampaignID: strings.TrimSpace(wire.CampaignID),
		StartTime:  wire.StartTime,
		EndTime:    wire.EndTime,
	}, nil
}

// UpdateCampaignEndTime sets an existing campaign's end_time via
// PATCH /campaigns/{id} with {"data":{"end_time": ...}}, after verifyEntityAccount has confirmed
// the campaign is in the connection's ad account. See updateEntityEndTime for the outcomes.
func (c *Client) UpdateCampaignEndTime(ctx context.Context, campaignID string, end time.Time) error {
	path, campaignID, err := c.campaignBudgetPath(campaignID)
	if err != nil {
		return err
	}
	return c.updateEntityEndTime(ctx, path, entityCampaigns, campaignID, end)
}

// UpdateAdGroupEndTime sets an existing ad group's end_time via
// PATCH /ad_groups/{id} with {"data":{"end_time": ...}}, after verifyEntityAccount has confirmed
// the ad group is in the connection's ad account. See updateEntityEndTime for the outcomes.
func (c *Client) UpdateAdGroupEndTime(ctx context.Context, adGroupID string, end time.Time) error {
	path, adGroupID, err := c.adGroupBidPath(adGroupID)
	if err != nil {
		return err
	}
	return c.updateEntityEndTime(ctx, path, entityAdGroups, adGroupID, end)
}

// entityScheduleWire is the part of a PATCH echo the end-time write checks.
type entityScheduleWire struct {
	ID          string `json:"id"`
	AdAccountID string `json:"ad_account_id"`
	// EndTime stays raw so an omitted member (len 0) is told apart from an explicit null.
	EndTime json.RawMessage `json:"end_time"`
}

// updateEntityEndTime is the end_time PATCH both entities share.
//
//   - A failed ownership read sends nothing and is definite (preWriteReadError).
//   - A definite 400 or 422 is ErrScheduleRefused: the entity is unchanged.
//   - A transport failure, 3xx, exhausted 429 or 5xx is UNCONFIRMED (IsOutcomeUnconfirmed), and so
//     is ANY failure after a retried 429 (retriedUnconfirmedError): the 429'd attempt may have
//     applied.
//   - A 2xx body that declares a key twice, or an echo naming another entity or account, or an
//     end_time at another instant or explicitly null, is UNCONFIRMED. An echo that names none of them is accepted: the 2xx is the confirmation.
func (c *Client) updateEntityEndTime(ctx context.Context, path, entity, id string, end time.Time) error {
	what := singularEntity(entity)
	ts := toRedditTimestamp(end)
	if err := c.verifyEntityAccount(ctx, path, entity, id); err != nil {
		return fmt.Errorf("reddit: update %s %s end_time: %w", what, id, err)
	}
	body := map[string]any{"data": map[string]any{"end_time": ts}}
	resp, retries, err := c.requestCounted(ctx, http.MethodPatch, path, body)
	if err != nil && retries > 0 && !IsOutcomeUnconfirmed(err) {
		return &retriedUnconfirmedError{what: what + " end time", retries: retries,
			err: fmt.Errorf("reddit: update %s %s end_time: %w", what, id, err)}
	}
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && (ae.StatusCode == http.StatusBadRequest || ae.StatusCode == http.StatusUnprocessableEntity) {
			return fmt.Errorf("reddit: update %s %s end_time: %w: %w", what, id, ErrScheduleRefused, err)
		}
		return fmt.Errorf("reddit: update %s %s end_time: %w", what, id, err)
	}
	if resp == nil {
		return nil
	}
	// The RAW body, before the empty-data shortcut, as the ownership reads check it: a duplicated
	// "data", id or end_time key would otherwise resolve last-wins and confirm a write the
	// response contradicts.
	if err := identityjson.Check(resp.raw); err != nil {
		return &transportError{Method: http.MethodPatch, Path: what + " end time", Err: fmt.Errorf("end time update response for %s %s: %w", what, id, err)}
	}
	if len(resp.Data) == 0 || string(resp.Data) == "null" {
		return nil
	}
	var echo entityScheduleWire
	if jerr := json.Unmarshal(resp.Data, &echo); jerr != nil {
		return &transportError{Method: http.MethodPatch, Path: what + " end time", Err: fmt.Errorf("decode 2xx end time update response for %s %s: not a %s object", what, id, what)}
	}
	if got := strings.TrimSpace(echo.ID); got != "" && got != id {
		return &transportError{Method: http.MethodPatch, Path: what + " end time", Err: fmt.Errorf("end time update for %s %s was acknowledged for %s %s", what, id, what, got)}
	}
	if got := strings.TrimSpace(echo.AdAccountID); got != "" && got != strings.TrimSpace(c.account.AccountID) {
		return &transportError{Method: http.MethodPatch, Path: what + " end time", Err: fmt.Errorf("end time update for %s %s was acknowledged under another ad account", what, id)}
	}
	// Omitted is no claim; an explicit null (or any non-string) contradicts the end just sent.
	if raw := bytes.TrimSpace(echo.EndTime); len(raw) > 0 {
		var endTime string
		if string(raw) == "null" || raw[0] != '"' || json.Unmarshal(raw, &endTime) != nil {
			return &transportError{Method: http.MethodPatch, Path: what + " end time", Err: fmt.Errorf("end time update for %s %s was acknowledged with an end_time other than the one sent", what, id)}
		}
		if got, ok := ParseTimestamp(endTime); !ok || !got.Equal(end) {
			return &transportError{Method: http.MethodPatch, Path: what + " end time", Err: fmt.Errorf("end time update for %s %s was acknowledged with an end_time other than the one sent", what, id)}
		}
	}
	return nil
}

// Now is the client's clock (WithNowFunc in tests), so a caller judges "past" and "ended" against
// the same instant the create path's horizon uses.
func (c *Client) Now() time.Time { return c.now() }
