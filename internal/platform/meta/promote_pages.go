// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Bounds of the promotable Page walk (#1148): 100 per response page, at most 5 of them. An ad account
// with more fails the read (ErrPromotePageListTooLarge) rather than silently truncating it, as the
// pixel walk does.
const (
	// promotePageListFields must never include access_token: a Page node carries the Page's own.
	promotePageListFields   = "id,name,is_published"
	promotePageListPageSize = 100
	promotePageListMaxPages = 5
	maxPageNameBytes        = 1024
)

// ErrPromotePageListTooLarge reports an ad account with more Pages than the read walks. It does not
// clear on retry.
var ErrPromotePageListTooLarge = errors.New("meta: the ad account has more Pages than the read lists")

// PromotePage is one Facebook Page an ad account can advertise with. It has no access token field on
// purpose.
type PromotePage struct {
	ID          string
	Name        string // empty when Meta sent none
	IsPublished *bool  // nil when Meta sent none: unknown, not false
}

// ListPromotePages lists every Facebook Page Meta reports for accountID (act_<digits>), all or
// nothing: `GET /act_<id>/promote_pages?fields=id,name,is_published&limit=100`, following the opaque
// `after` cursor (never Meta's token-bearing paging.next URL) for at most promotePageListMaxPages
// response pages. Every response passes identityjson on its raw bytes; every row must carry a numeric
// id and appear once; a missing name is empty and a missing is_published is nil. A missing data field,
// a next page without a cursor, a repeated cursor, or more Pages than the bound fails the read. Errors
// never echo an upstream value.
//
// Meta's reference says the edge returns Page nodes, and documents no parameters, page size or limit:
// https://developers.facebook.com/docs/marketing-api/reference/ad-account/promote_pages/
// NOT live-verified. The reference does not say whether unpublished Pages are included.
func (c *Client) ListPromotePages(ctx context.Context, accountID string) ([]PromotePage, error) {
	if err := ValidateAccountID(accountID); err != nil {
		return nil, fmt.Errorf("list meta pages: %w", err)
	}
	out := []PromotePage{}
	ids := map[string]struct{}{}
	cursors := map[string]struct{}{}
	after := ""
	for page := 0; page < promotePageListMaxPages; page++ {
		path := "/" + accountID + "/promote_pages?fields=" + promotePageListFields + "&limit=" + strconv.Itoa(promotePageListPageSize)
		if after != "" {
			path += "&after=" + url.QueryEscape(after)
		}
		raw, err := c.getChecked(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list meta pages: %w", err)
		}
		p, err := decodePage(raw, path)
		if err != nil {
			return nil, fmt.Errorf("list meta pages: %w", err)
		}
		for i, rowRaw := range *p.Data {
			pg, rerr := decodePromotePage(rowRaw)
			if rerr != nil {
				return nil, &transportError{Method: http.MethodGet, Path: path, Err: fmt.Errorf("page %d row %d: %w", page, i, rerr)}
			}
			if _, dup := ids[pg.ID]; dup {
				return nil, &transportError{Method: http.MethodGet, Path: path, Err: fmt.Errorf("page %d row %d: the same Page is listed twice", page, i)}
			}
			// The bound is on rows too: a page may be larger than the requested limit.
			if len(out) == promotePageListPageSize*promotePageListMaxPages {
				return nil, fmt.Errorf("list meta pages: more than %d Pages: %w", promotePageListPageSize*promotePageListMaxPages, ErrPromotePageListTooLarge)
			}
			ids[pg.ID] = struct{}{}
			out = append(out, pg)
		}
		next, done, cerr := nextCursor(p, cursors)
		if cerr != nil {
			return nil, fmt.Errorf("list meta pages: %w", cerr)
		}
		if done {
			return out, nil
		}
		after = next
	}
	return nil, fmt.Errorf("list meta pages: more than %d response pages of %d: %w", promotePageListMaxPages, promotePageListPageSize, ErrPromotePageListTooLarge)
}

// decodePromotePage validates one listed Page. Errors never echo an upstream value.
func decodePromotePage(raw json.RawMessage) (PromotePage, error) {
	var w struct {
		ID          *graphID `json:"id"`
		Name        *string  `json:"name"`
		IsPublished *bool    `json:"is_published"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return PromotePage{}, errors.New("row is not a Page object of the expected shape")
	}
	if w.ID == nil || !numericIDRE.MatchString(string(*w.ID)) || len(*w.ID) > maxMetaIDDigits {
		return PromotePage{}, errors.New("row has no canonical Page id")
	}
	p := PromotePage{ID: string(*w.ID), IsPublished: w.IsPublished}
	if w.Name != nil {
		p.Name = strings.TrimSpace(*w.Name)
	}
	if len(p.Name) > maxPageNameBytes {
		return PromotePage{}, fmt.Errorf("name exceeds %d bytes", maxPageNameBytes)
	}
	return p, nil
}
