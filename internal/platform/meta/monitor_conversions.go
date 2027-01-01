// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

// adSetResultFields is the field set the monitor's conversions read asks of the account's ad sets.
const adSetResultFields = "id,campaign_id,account_id,optimization_goal,promoted_object"

type adSetResultWire struct {
	ID               *string         `json:"id"`
	CampaignID       *string         `json:"campaign_id"`
	AccountID        *string         `json:"account_id"`
	OptimizationGoal json.RawMessage `json:"optimization_goal"`
	PromotedObject   json.RawMessage `json:"promoted_object"`
}

// adSetResultAction is the Insights action_type that counts the result an ad set is optimized for.
// wants is false only for the listed goals that are not conversions (clicks, reach, ...). wants with an
// empty action is a result this client cannot name: any other goal, an event outside
// conversionActionTypes, a custom pixel rule or event string, an app or offline event, or a value it
// cannot read.
func adSetResultAction(goal, promoted json.RawMessage) (action string, wants bool) {
	switch g := rawString(goal); g {
	case "LEAD_GENERATION", "QUALITY_LEAD":
		return actionOnFacebookLead, true
	case "OFFSITE_CONVERSIONS", "VALUE":
	case OptimizationLinkClicks, OptimizationLandingPageViews, OptimizationReach, OptimizationImpressions,
		OptimizationAdRecallLift, OptimizationThruPlay, "POST_ENGAGEMENT", "PAGE_LIKES", "ENGAGED_USERS",
		"EVENT_RESPONSES", "PROFILE_VISIT", "VISIT_INSTAGRAM_PROFILE", "PROFILE_AND_PAGE_ENGAGEMENT", "REMINDERS_SET",
		"ENGAGED_PAGE_VIEWS", "CLICKS", "NONE": // the last two are read-only values of old ad sets
		return "", false
	default:
		// Unreadable, or a result not counted here (installs, purchases in a chat, calls, or a goal Meta
		// adds later). Leaving it out would publish the campaign's other result as its only one.
		return "", true
	}
	var po struct {
		CustomConversionID json.RawMessage `json:"custom_conversion_id"`
		CustomEventType    json.RawMessage `json:"custom_event_type"`
		CustomEventStr     json.RawMessage `json:"custom_event_str"`
		PixelRule          json.RawMessage `json:"pixel_rule"`
		ApplicationID      json.RawMessage `json:"application_id"`
		OfflineDataSetID   json.RawMessage `json:"offline_conversion_data_set_id"`
	}
	if len(promoted) == 0 || json.Unmarshal(promoted, &po) != nil {
		return "", true
	}
	// First, because an ad set made with only a custom conversion is reported to read back with
	// pixel_id and custom_event_type added (customConversionPromotedObject).
	if len(po.CustomConversionID) > 0 {
		action, _ = CustomConversionActionType(rawString(po.CustomConversionID))
		return action, true
	}
	// The mapped actions count website pixel events, so an app's or an offline data set's event would
	// read as a false zero.
	if len(po.CustomEventStr) > 0 || len(po.PixelRule) > 0 || len(po.ApplicationID) > 0 || len(po.OfflineDataSetID) > 0 {
		return "", true
	}
	action, _ = ConversionActionType(rawString(po.CustomEventType))
	return action, true
}

// ReadAccountConversions reads, account-wide, each campaign's conversions over since..until
// (YYYY-MM-DD, inclusive), by campaign id. Two paged GETs:
//
//	GET /{accountID}/adsets?fields=id,campaign_id,account_id,optimization_goal,promoted_object&limit=500
//	GET /{accountID}/insights?level=campaign&fields=campaign_id,actions&time_range=…&limit=500
//
// The ad sets name the result a campaign is optimized for (adSetResultAction) and its `actions` entry
// is the count, with no attribution parameter sent, as on the campaign metrics read. The Insights
// request is skipped when no campaign has a countable result.
//
// A campaign is absent when it has no conversion ad set, when its ad sets want different results or
// one this client cannot name, or when its own `actions` cannot be read or list no such entry (Meta
// does not say whether that is a zero). One with a countable result and no Insights row had no
// delivery, a measured zero. Everything else that is malformed, and
// a page past the cap, fails the read: a partial answer would report false zeros. The default ad set
// listing may leave out ARCHIVED and DELETED ad sets; a campaign with none listed is absent.
func (c *Client) ReadAccountConversions(ctx context.Context, accountID, since, until string) (map[string]float64, error) {
	if err := ValidateAccountID(accountID); err != nil {
		return nil, fmt.Errorf("read meta account conversions: %w", err)
	}
	actions, err := c.accountResultActions(ctx, accountID)
	if err != nil {
		return nil, fmt.Errorf("read meta account conversions: %w", err)
	}
	out := make(map[string]float64, len(actions))
	if len(actions) == 0 {
		return out, nil
	}
	for cid := range actions {
		out[cid] = 0
	}
	timeRange, err := json.Marshal(map[string]string{"since": since, "until": until})
	if err != nil {
		return nil, fmt.Errorf("read meta account conversions: %w", err)
	}
	seen := map[string]struct{}{}
	err = c.walkRows(ctx, "/"+accountID+"/insights?level=campaign&fields=campaign_id,actions&time_range="+url.QueryEscape(string(timeRange))+
		"&limit="+strconv.Itoa(monitorPageSize), monitorMaxPages, func(row json.RawMessage) error {
		var w struct {
			CampaignID *string         `json:"campaign_id"`
			Actions    json.RawMessage `json:"actions"`
		}
		if json.Unmarshal(row, &w) != nil || w.CampaignID == nil || ValidateCampaignID(*w.CampaignID) != nil {
			return errors.New("row has no canonical campaign_id")
		}
		cid := *w.CampaignID
		if _, dup := seen[cid]; dup {
			return errors.New("the same campaign is reported twice")
		}
		seen[cid] = struct{}{}
		action, ok := actions[cid]
		if !ok {
			return nil
		}
		n, cerr := countAction(w.Actions, action)
		if cerr != nil || n == nil {
			delete(out, cid) // unknown for this campaign only
			return nil
		}
		out[cid] = *n
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read meta account conversions: %w", err)
	}
	return out, nil
}

// accountResultActions maps each campaign whose ad sets agree on one countable result to the
// Insights action_type that counts it. Ad sets with a goal known not to be a conversion do not take part.
func (c *Client) accountResultActions(ctx context.Context, accountID string) (map[string]string, error) {
	out := map[string]string{} // "" marks a campaign with no single countable result
	ids := map[string]struct{}{}
	err := c.walkRows(ctx, "/"+accountID+"/adsets?fields="+adSetResultFields+"&limit="+strconv.Itoa(monitorAdSetPageSize), monitorAdSetMaxPages, func(row json.RawMessage) error {
		var w adSetResultWire
		switch {
		case json.Unmarshal(row, &w) != nil:
			return errors.New("row is not an ad set object of the expected shape")
		case w.ID == nil || ValidateAdSetID(*w.ID) != nil:
			return errors.New("row has no canonical ad set id")
		case w.CampaignID == nil || ValidateCampaignID(*w.CampaignID) != nil:
			return errors.New("row has no canonical campaign_id")
		case w.AccountID == nil || canonicalAccountID(*w.AccountID) != accountID:
			return errors.New("row is not reported under the requested ad account")
		}
		if _, dup := ids[*w.ID]; dup {
			return errors.New("the same ad set is listed twice")
		}
		ids[*w.ID] = struct{}{}
		action, wants := adSetResultAction(w.OptimizationGoal, w.PromotedObject)
		if !wants {
			return nil
		}
		if prev, ok := out[*w.CampaignID]; ok && prev != action {
			action = ""
		}
		out[*w.CampaignID] = action
		return nil
	})
	if err != nil {
		return nil, err
	}
	for cid, action := range out {
		if action == "" {
			delete(out, cid)
		}
	}
	return out, nil
}

// walkRows follows a paged edge to its end and gives each row to visit. A body identityjson refuses,
// an unusable cursor, an error from visit, or a page past maxPages fails the walk. base must already
// carry a query string.
func (c *Client) walkRows(ctx context.Context, base string, maxPages int, visit func(json.RawMessage) error) error {
	cursors := map[string]struct{}{}
	after := ""
	for page := 0; page < maxPages; page++ {
		path := base
		if after != "" {
			path += "&after=" + url.QueryEscape(after)
		}
		raw, err := c.getChecked(ctx, path)
		if err != nil {
			return err
		}
		p, err := decodePage(raw, path)
		if err != nil {
			return err
		}
		malformed := func(err error) error {
			return &transportError{Method: http.MethodGet, Path: path, Err: err}
		}
		for i, row := range *p.Data {
			if bytes.Equal(bytes.TrimSpace(row), []byte("null")) {
				return malformed(fmt.Errorf("page %d row %d is null", page, i))
			}
			if err := visit(row); err != nil {
				return malformed(fmt.Errorf("page %d row %d: %w", page, i, err))
			}
		}
		next, done, err := nextCursor(p, cursors)
		if err != nil {
			return malformed(err)
		}
		if done {
			return nil
		}
		after = next
	}
	return fmt.Errorf("more than %d pages; refusing a partial answer", maxPages)
}
