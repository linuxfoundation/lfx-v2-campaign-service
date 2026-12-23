// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// Choosing an existing campaign group (#1066, LC10 part 1). By default every create of an event
// finds or creates the event's own campaign group (findOrCreateCampaignGroup). A create naming
// CampaignInput.CampaignGroupID instead puts its campaign in that group: no group is found by name
// and none is created. The group is read before anything is created and refused unless it belongs
// to the create's ad account, has a status a campaign can be added under, and starts no later
// than the campaign. After that it is a reused group like any other: its end date is checked and
// widened by ensureCampaignGroupCoversEnd, with group_capped.go's daily-capped guards, because the
// group's end limits every campaign in it.
//
// SOURCES. LinkedIn Marketing API, li-lms-2026-11, "Create and Manage Campaign Groups":
//
//   - GET /rest/adAccounts/{adAccountId}/adCampaignGroups/{campaignGroupId} reads one group: id,
//     account (urn:li:sponsoredAccount), name, status, runSchedule {start, end}, totalBudget.
//   - GET /rest/adAccounts/{adAccountId}/adCampaignGroups?q=search&search=(status:(values:List(...)))
//     searches them, paged by pageSize and pageToken (metadata.nextPageToken).
//   - Statuses: ACTIVE, ARCHIVED, CANCELED, DRAFT, PAUSED, PENDING_DELETION, REMOVED.
//
// Neither read has been made against a live account yet; the probe is listed on #1066.

// FieldCampaignGroupID is the option's name, as linkedInConfig spells it.
const FieldCampaignGroupID = "campaignGroupId"

// selectableGroupStatuses are the campaign group statuses a create may add a campaign under, and
// the ones the picker lists. ARCHIVED, CANCELED, REMOVED and PENDING_DELETION groups are refused,
// and so is a status LinkedIn adds later, until it is known to hold new campaigns.
var selectableGroupStatuses = []string{"ACTIVE", "PAUSED", "DRAFT"}

func selectableGroupStatus(status string) bool {
	for _, s := range selectableGroupStatuses {
		if status == s {
			return true
		}
	}
	return false
}

// ErrCampaignGroupUnusable marks a chosen campaign group a create refuses: not found in the ad
// account, of another account, in a status no campaign can be added under, or starting after the
// campaign. CreateCampaign raises it before anything is created, as a domain.PreflightRefusal.
var ErrCampaignGroupUnusable = errors.New("linkedin: the chosen campaign group cannot hold this campaign")

// NormalizeCampaignGroupID returns the bare numeric id of a campaign group named either by its id
// or by exactly urn:li:sponsoredCampaignGroup:<id>, after trimming spaces. Anything else is an
// error naming the field.
func NormalizeCampaignGroupID(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if id, ok := urnTrailingID(v, "sponsoredCampaignGroup"); ok {
		v = id
	}
	if !isPositiveLong(v) {
		return "", fmt.Errorf("%s %q: must be a campaign group id (digits) or urn:li:sponsoredCampaignGroup:<id>", FieldCampaignGroupID, raw)
	}
	return v, nil
}

// CampaignGroup is one campaign group of the ad account, as the picker lists it. StartMs and EndMs
// are the group's runSchedule in epoch milliseconds; EndMs is nil for a group with no end.
type CampaignGroup struct {
	ID      string
	Name    string
	Status  string
	StartMs *int64
	EndMs   *int64
}

// URN is the group's urn:li:sponsoredCampaignGroup form; linkedInConfig.campaignGroupId takes
// either.
func (g CampaignGroup) URN() string { return "urn:li:sponsoredCampaignGroup:" + g.ID }

// campaignGroupWire is the part of a campaign group the picker and the create's check read.
type campaignGroupWire struct {
	ID          flexibleID `json:"id"`
	Account     string     `json:"account"`
	Name        string     `json:"name"`
	Status      string     `json:"status"`
	RunSchedule *struct {
		Start *int64 `json:"start"`
		End   *int64 `json:"end"`
	} `json:"runSchedule"`
}

// groupID returns the wire id as a bare id: the id itself, or the trailing id of exactly its
// sponsoredCampaignGroup URN.
func (w campaignGroupWire) groupID() string {
	got := strings.TrimSpace(w.ID.String())
	if id, ok := urnTrailingID(got, "sponsoredCampaignGroup"); ok {
		return id
	}
	return got
}

// ListCampaignGroups lists the client's ad account's campaign groups a create may choose: ACTIVE,
// PAUSED and DRAFT, sorted by name (ignoring case), then id. Like the other picker reads it never
// truncates: more than MaxLookupRows groups, a repeated page token, a group listed twice, a page
// with a repeated key, or a group without a valid id, a name, a selectable status or this
// account fails the read, because a picker shown a partial or wrong list reads it as the account.
func (c *Client) ListCampaignGroups(ctx context.Context) ([]CampaignGroup, error) {
	accountID, err := c.resolveAccountID("")
	if err != nil {
		return nil, err
	}
	path := fmt.Sprintf("adAccounts/%s/adCampaignGroups", accountID)
	out := []CampaignGroup{}
	seen := map[string]struct{}{}
	seenTokens := map[string]struct{}{}
	pageToken := ""
	for {
		params := map[string]string{
			"q":        "search",
			"search":   "(status:(values:List(" + strings.Join(selectableGroupStatuses, ",") + ")))",
			"pageSize": strconv.Itoa(lookupPageSize),
		}
		if pageToken != "" {
			params["pageToken"] = pageToken
		}
		var page json.RawMessage
		if err := c.doMonitorGET(ctx, path, params, &page); err != nil {
			return nil, fmt.Errorf("list linkedin campaign groups: %w", err)
		}
		// A repeated key would make a decoded id, account or status merely the last of two.
		if identityjson.Check(page) != nil {
			return nil, fmt.Errorf("list linkedin campaign groups: a page repeats a key")
		}
		var resp struct {
			Elements *[]campaignGroupWire `json:"elements"`
			Metadata *linkedInMetadata    `json:"metadata"`
		}
		if json.Unmarshal(page, &resp) != nil || resp.Elements == nil {
			return nil, fmt.Errorf("list linkedin campaign groups: the response is not a campaign group page")
		}
		for _, el := range *resp.Elements {
			id := el.groupID()
			if !isPositiveLong(id) {
				return nil, fmt.Errorf("list linkedin campaign groups: a group with an unusable id")
			}
			if _, dup := seen[id]; dup {
				return nil, fmt.Errorf("list linkedin campaign groups: group %s listed twice", id)
			}
			seen[id] = struct{}{}
			if el.Account != "" && el.Account != accountURN(accountID) {
				return nil, fmt.Errorf("list linkedin campaign groups: group %s belongs to another ad account", id)
			}
			if !selectableGroupStatus(el.Status) {
				return nil, fmt.Errorf("list linkedin campaign groups: group %s has status %q, which the search did not ask for", id, el.Status)
			}
			name := strings.TrimSpace(el.Name)
			if name == "" {
				return nil, fmt.Errorf("list linkedin campaign groups: group %s has no name", id)
			}
			if len(out) == MaxLookupRows {
				return nil, fmt.Errorf("%w: more than %d campaign groups", ErrLookupTooLarge, MaxLookupRows)
			}
			g := CampaignGroup{ID: id, Name: name, Status: el.Status}
			if el.RunSchedule != nil {
				g.StartMs, g.EndMs = el.RunSchedule.Start, el.RunSchedule.End
			}
			out = append(out, g)
		}
		// Only a metadata block can say the cursor is exhausted; without one the list cannot be
		// confirmed complete, as in the other cursor walks.
		if resp.Metadata == nil {
			return nil, fmt.Errorf("list linkedin campaign groups: a page carried no metadata block, so the list cannot be confirmed complete")
		}
		next := strings.TrimSpace(resp.Metadata.NextPageToken)
		if next == "" {
			break
		}
		if _, dup := seenTokens[next]; dup {
			return nil, fmt.Errorf("list linkedin campaign groups: the next page token repeats; the list may be incomplete")
		}
		seenTokens[next] = struct{}{}
		pageToken = next
	}
	sort.SliceStable(out, func(i, j int) bool {
		li, lj := strings.ToLower(out[i].Name), strings.ToLower(out[j].Name)
		if li != lj {
			return li < lj
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// checkChosenCampaignGroup reads campaign group groupID of accountID before anything is created
// and returns its name. It is refused with ErrCampaignGroupUnusable when LinkedIn reports it
// missing (404), when the read names no account or another one, when its status is not one a
// campaign may be added under, or when it starts after startMs, the campaign's start: LinkedIn
// refuses a campaign whose run window falls outside its group's, and the group's start is not
// moved for a campaign. Any other read failure is a plain error; nothing was written either way.
func (c *Client) checkChosenCampaignGroup(ctx context.Context, accountID, groupID string, startMs int64) (string, error) {
	path := fmt.Sprintf("adAccounts/%s/adCampaignGroups/%s", accountID, groupID)
	raw, err := c.doEntityGET(ctx, path)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.StatusCode == http.StatusNotFound {
			return "", fmt.Errorf("%w: campaign group %s was not found in ad account %s", ErrCampaignGroupUnusable, groupID, accountID)
		}
		return "", fmt.Errorf("read campaign group %s: %w", groupID, err)
	}
	if err := identityjson.Check(raw); err != nil {
		return "", fmt.Errorf("read campaign group %s: %w", groupID, err)
	}
	var wire campaignGroupWire
	if json.Unmarshal(raw, &wire) != nil {
		return "", fmt.Errorf("read campaign group %s: the response is not a campaign group object", groupID)
	}
	if wire.groupID() != groupID {
		return "", fmt.Errorf("read campaign group %s: the response does not describe the requested group", groupID)
	}
	if wire.Account != accountURN(accountID) {
		return "", fmt.Errorf("%w: campaign group %s does not belong to ad account %s", ErrCampaignGroupUnusable, groupID, accountID)
	}
	if !selectableGroupStatus(wire.Status) {
		return "", fmt.Errorf("%w: campaign group %s has status %q; a campaign can be added only to an ACTIVE, PAUSED or DRAFT group", ErrCampaignGroupUnusable, groupID, wire.Status)
	}
	if wire.RunSchedule != nil && wire.RunSchedule.Start != nil && *wire.RunSchedule.Start > startMs {
		return "", fmt.Errorf("%w: campaign group %s starts %s, after this campaign starts (%s); choose a group that has started, or a later start date",
			ErrCampaignGroupUnusable, groupID,
			time.UnixMilli(*wire.RunSchedule.Start).UTC().Format(time.RFC3339), time.UnixMilli(startMs).UTC().Format(time.RFC3339))
	}
	// The name is returned as LinkedIn sent it, untrimmed: it is the eventGroupLocks key, and the
	// end-date update (#873) takes that lock on the untrimmed name readCampaignGroupSchedule reads.
	if strings.TrimSpace(wire.Name) == "" {
		return "", fmt.Errorf("read campaign group %s: the response carries no name", groupID)
	}
	return wire.Name, nil
}
