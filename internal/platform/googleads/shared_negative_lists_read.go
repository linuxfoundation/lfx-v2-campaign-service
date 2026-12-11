// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// The shared negative keyword list read (#714). Strictly read-only: one GAQL search
// (googleAds:search, POST but idempotent) and nothing here mutates anything.
//
// CampaignInput.SharedNegativeKeywordLists takes customers/<cid>/sharedSets/<id> resource names
// the caller has to get from somewhere; without a read, the only source is the Google Ads UI.
// Listing the account's enabled NEGATIVE_KEYWORDS sets lets a picker offer exactly the lists
// checkSharedNegativeKeywordListTypes would accept, in the spelling validateSharedNegativeKeywordLists
// accepts.

// MaxSharedNegativeKeywordListRows is the most lists a picker is offered. A caller asks
// ListSharedNegativeKeywordLists for one more than it will show, so it can tell a full page from
// a truncated one, as ListUserLists' callers do.
const MaxSharedNegativeKeywordListRows = 500

// SharedNegativeKeywordList is one ENABLED NEGATIVE_KEYWORDS shared set on the account.
type SharedNegativeKeywordList struct {
	// ResourceName is customers/<cid>/sharedSets/<id> on this client's account, exactly the
	// form CampaignInput.SharedNegativeKeywordLists accepts. ID is its <id>.
	ResourceName string
	ID           string
	Name         string
	// MemberCount is how many keywords the set holds, as Google reports it; nil when Google
	// sent none.
	MemberCount *int64
	// Status is always ENABLED: the query filters on it, and a row reporting anything else
	// fails the read.
	Status string
}

// sharedSetListRow is one googleAds:search row for sharedNegativeKeywordListQuery. Google
// returns int64 proto fields as JSON strings, so ID and MemberCount are strings here; ID stays
// one, and MemberCount is parsed as ListUserLists parses sizeForSearch.
type sharedSetListRow struct {
	SharedSet struct {
		ID           string `json:"id"`
		ResourceName string `json:"resourceName"`
		Name         string `json:"name"`
		MemberCount  string `json:"memberCount"`
		Type         string `json:"type"`
		Status       string `json:"status"`
	} `json:"sharedSet"`
}

// sharedNegativeKeywordListQuery selects the ENABLED NEGATIVE_KEYWORDS shared sets on the
// account, sorted by name, bounded by LIMIT (the caller's cap plus one) so a large account is not
// downloaded whole. Type and status are filtered in the WHERE clause, so a set of another type or
// a removed one never consumes a slot against the cap.
const sharedNegativeKeywordListQuery = "SELECT shared_set.id, shared_set.resource_name, shared_set.name, " +
	"shared_set.member_count, shared_set.type, shared_set.status FROM shared_set " +
	"WHERE shared_set.type = 'NEGATIVE_KEYWORDS' AND shared_set.status = 'ENABLED' " +
	"ORDER BY shared_set.name LIMIT %d"

// ListSharedNegativeKeywordLists returns at most limit ENABLED NEGATIVE_KEYWORDS shared sets on
// this client's account, in Google's name order. limit must be positive.
//
// A row that cannot be offered FAILS THE WHOLE RESPONSE rather than being skipped, as
// ListConversionActions does: a missing id or resource name, a resource name that is not
// customers/<this account>/sharedSets/<id> with that same canonical id, or a type or status the
// WHERE clause excluded. Each means the SELECT and this decoder have drifted apart, or the answer
// is not about this account, which is a fact about every row and not one of them.
func (c *Client) ListSharedNegativeKeywordLists(ctx context.Context, limit int) ([]SharedNegativeKeywordList, error) {
	if limit < 1 {
		return nil, fmt.Errorf("google-ads: shared negative keyword list limit must be positive, got %d", limit)
	}
	rows, err := c.gaqlSearch(ctx, fmt.Sprintf(sharedNegativeKeywordListQuery, limit))
	if err != nil {
		return nil, fmt.Errorf("list shared negative keyword lists: %w", err)
	}
	prefix := "customers/" + c.account.CustomerID + "/sharedSets/"
	// make, not var: an account with no enabled list is a real, empty answer.
	out := make([]SharedNegativeKeywordList, 0, len(rows))
	for i, raw := range rows {
		var row sharedSetListRow
		if uErr := json.Unmarshal(raw, &row); uErr != nil {
			return nil, &transportError{
				Method: http.MethodPost,
				Path:   c.customerPath("googleAds:search"),
				Err:    fmt.Errorf("decode shared set row at index %d: %w", i, uErr),
			}
		}
		s := row.SharedSet
		id, rn := strings.TrimSpace(s.ID), strings.TrimSpace(s.ResourceName)
		if id == "" || rn == "" {
			return nil, fmt.Errorf("list shared negative keyword lists: row %d is missing its id or resource name", i)
		}
		if canonicalCampaignID(id) == "" || rn != prefix+id {
			return nil, fmt.Errorf("list shared negative keyword lists: row %d is not a shared set of account %s with a canonical id", i, c.account.CustomerID)
		}
		if s.Type != sharedSetTypeNegativeKeywords || s.Status != sharedSetStatusEnabled {
			return nil, fmt.Errorf("list shared negative keyword lists: row %d is not an ENABLED %s shared set", i, sharedSetTypeNegativeKeywords)
		}
		var members *int64
		if v, perr := strconv.ParseInt(strings.TrimSpace(s.MemberCount), 10, 64); perr == nil && v >= 0 {
			members = &v
		}
		out = append(out, SharedNegativeKeywordList{
			ResourceName: rn,
			ID:           id,
			Name:         s.Name,
			MemberCount:  members,
			Status:       s.Status,
		})
	}
	return out, nil
}
